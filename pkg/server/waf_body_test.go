package server

import (
	"bytes"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestWAF_ScannedBodyReachesUpstreamWhole is #2686. The WAF reads at most 8 KB of a text-like body
// to scan it, and used to put back only those 8 KB: every JSON/XML/form/text POST larger than that
// reached the reverse proxy short of its Content-Length, and the visitor got a 502 ("ContentLength=
// 829971 with Body length 8192"). The scan limit is deliberate; losing the rest of the body was not.
func TestWAF_ScannedBodyReachesUpstreamWhole(t *testing.T) {
	for _, size := range []int{100, 8191, 8192, 8193, 12000, 829971} {
		body := []byte(`{"data":"` + strings.Repeat("a", size) + `"}`)
		r := httptest.NewRequest("POST", "/o/c/objects", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")

		// The body check, which is the one that reads and restores the body (#2688 made it opt-in).
		if blocked, category, _ := IsMaliciousRequestBody(r); blocked {
			t.Fatalf("size %d: a clean body was blocked as %s", size, category)
		}
		got, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("size %d: reading the restored body: %v", size, err)
		}
		if !bytes.Equal(got, body) {
			t.Fatalf("size %d: upstream would receive %d of %d body bytes", size, len(got), len(body))
		}
		if r.ContentLength != int64(len(body)) {
			t.Fatalf("size %d: Content-Length changed to %d", size, r.ContentLength)
		}
	}
}

// The scan itself must be unchanged: a payload inside the first 8 KB of a large body is still caught.
func TestWAF_LargeBodyStillScansItsPrefix(t *testing.T) {
	body := `{"q":"<script>alert(1)</script>","pad":"` + strings.Repeat("a", 20000) + `"}`
	r := httptest.NewRequest("POST", "/o/c/objects", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if blocked, _, _ := IsMaliciousRequestBody(r); !blocked {
		t.Fatal("with the body rules on, an XSS payload in the first 8 KB of a 20 KB body was not blocked")
	}
}
