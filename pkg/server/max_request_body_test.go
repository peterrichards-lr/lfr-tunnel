package server

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"lfr-tunnel/pkg/config"

	chserver "github.com/jpillora/chisel/server"
)

// capHandler is a proxy whose request-body cap is `limit`, with one lease pointing at a backend that
// records whether it was called and what body reached it.
func capHandler(t *testing.T, limit int64) (*ProxyHandler, *bool, *[]byte) {
	t.Helper()
	chiselServer, err := chserver.NewServer(&chserver.Config{Reverse: true})
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(chiselServer)
	called, got := new(bool), new([]byte)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*called = true
		b, err := io.ReadAll(r.Body)
		if err != nil {
			// The cap firing mid-stream reaches the backend as a truncated body; say so and stop.
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		*got = b
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(backend.Close)
	u, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	reg.Lock()
	reg.leases["capped.lfr-demo.se"] = &TunnelLease{SubdomainPrefix: "capped", FullHost: "capped.lfr-demo.se", LocalPort: port, CreatedAt: time.Now()}
	reg.Unlock()

	cfg := config.DefaultServerConfig()
	cfg.EnableWAF = false
	cfg.MaxRequestBodyBytes = limit
	return NewProxyHandler(reg, cfg), called, got
}

func send(h *ProxyHandler, body io.Reader) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "http://capped.lfr-demo.se/upload", body)
	r.Host = "capped.lfr-demo.se"
	r.Header.Set("Content-Type", "application/octet-stream")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// TestMaxRequestBody covers #2689: the gateway enforces max_request_body_bytes itself, so the cap
// holds where nothing fronts its listener.
func TestMaxRequestBody(t *testing.T) {
	const limit = 1024

	t.Run("a declared length over the cap is refused before the app is called", func(t *testing.T) {
		h, called, _ := capHandler(t, limit)
		rec := send(h, bytes.NewReader(make([]byte, limit+1))) // bytes.Reader: Content-Length is set
		if rec.Code != http.StatusRequestEntityTooLarge || *called {
			t.Fatalf("got %d (app called: %v), want 413 without reaching the app", rec.Code, *called)
		}
	})

	t.Run("a body that streams past the cap is answered 413, not the offline page", func(t *testing.T) {
		h, _, _ := capHandler(t, limit)
		// A MultiReader hides the length, so the request goes out with no Content-Length -- the
		// chunked upload a declared-length check alone would wave through.
		rec := send(h, io.MultiReader(strings.NewReader(strings.Repeat("a", 2*limit))))
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("got %d, want 413 for an unannounced body over the cap", rec.Code)
		}
	})

	t.Run("a body within the cap reaches the app intact", func(t *testing.T) {
		h, called, got := capHandler(t, limit)
		body := []byte(strings.Repeat("b", limit))
		rec := send(h, bytes.NewReader(body))
		if rec.Code != http.StatusOK || !*called || !bytes.Equal(*got, body) {
			t.Fatalf("got %d (app called: %v, %d of %d bytes), want 200 with the body unchanged", rec.Code, *called, len(*got), len(body))
		}
	})
}
