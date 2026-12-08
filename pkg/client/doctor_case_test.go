package client

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// caseInsensitive reports whether dir's file system finds a folder under another case.
func caseInsensitive(t *testing.T, dir string) bool {
	t.Helper()
	probe := filepath.Join(dir, "case-probe")
	if err := os.Mkdir(probe, 0o755); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(probe)
	_, err := os.Stat(filepath.Join(dir, "CASE-PROBE"))
	return err == nil
}

// The reported case (#2653): ~/Liferay existed, so the installer's ~/liferay/lfr-tunnel landed in
// it, and the client runs as ~/liferay/... (the PATH entry's spelling) while being stored, and
// matched by the EDR, as ~/Liferay/.... doctor called that PASS. Since #2655 the macOS rule is
// /Users/*/?iferay/..., which covers ~/Liferay but not ~/LIFERAY or an inner LFR-Tunnel.
func TestDoctorInstallPath_FolderStoredInAnotherCase(t *testing.T) {
	for _, tc := range []struct {
		outer, inner string
		passOnDarwin bool
	}{
		{"Liferay", "lfr-tunnel", true},
		{"LIFERAY", "lfr-tunnel", false},
		{"liferay", "LFR-Tunnel", false},
	} {
		t.Run(tc.outer+"/"+tc.inner, func(t *testing.T) {
			// Resolved, as doctor resolves the executable: /var -> /private/var on macOS, and
			// Windows' 8.3 short names (RUNNER~1) to long ones.
			home, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if !caseInsensitive(t, home) {
				t.Skip("needs a case-insensitive file system, where ~/Liferay is the folder ~/liferay")
			}
			if err := os.MkdirAll(filepath.Join(home, tc.outer, tc.inner), 0o755); err != nil {
				t.Fatal(err)
			}
			exe := filepath.Join(home, "liferay", "lfr-tunnel", canonicalExeName())
			if err := os.WriteFile(exe, nil, 0o600); err != nil { // an empty file, never executed
				t.Fatal(err)
			}
			stubInstall(t, exe, "", nil)
			doctorUserHomeDir = func() (string, error) { return home, nil }

			c := doctorInstallPathCheck(DoctorInput{ServerURL: "https://gw.example"})
			joined := strings.Join(c.Detail, " ")
			if runtime.GOOS == goosWindows || (runtime.GOOS == goosDarwin && tc.passOnDarwin) {
				if c.Status != DoctorPass {
					t.Errorf("status %s, want PASS\n%s", c.Status, joined)
				}
				return
			}
			if c.Status != DoctorFail {
				t.Fatalf("status %s, want FAIL for a folder stored as %s/%s\n%s", c.Status, tc.outer, tc.inner, joined)
			}
			if !strings.Contains(joined, filepath.Join(home, tc.outer, tc.inner, canonicalExeName())) {
				t.Errorf("the report should name the path as stored: %s", joined)
			}
			from, to := filepath.Join(home, tc.outer), filepath.Join(home, "liferay")
			if tc.outer == "liferay" {
				from, to = filepath.Join(home, "liferay", tc.inner), filepath.Join(home, "liferay", "lfr-tunnel")
			}
			if !strings.Contains(joined, "case-sensitively") || !strings.Contains(joined, fmt.Sprintf("mv %q %q", from, to)) {
				t.Errorf("the report should say the case is the problem and rename %s to %s: %s", from, to, joined)
			}
		})
	}
}

func TestCaseOnlyDifference(t *testing.T) {
	sep := string(filepath.Separator)
	join := func(p ...string) string { return sep + strings.Join(p, sep) }
	from, to, ok := caseOnlyDifference(join("h", "LIFERAY", "LFR-Tunnel"), join("h", "liferay", "lfr-tunnel"))
	if !ok || from != join("h", "LIFERAY") || to != join("h", "liferay") {
		t.Errorf("got %q %q %v, want the first differing folder", from, to, ok)
	}
	if _, _, ok := caseOnlyDifference(join("h", "other", "lfr-tunnel"), join("h", "liferay", "lfr-tunnel")); ok {
		t.Error("paths that differ beyond case were reported as a case-only difference")
	}
	if _, _, ok := caseOnlyDifference(join("h", "liferay"), join("h", "liferay")); ok {
		t.Error("identical paths were reported as differing")
	}
}

func TestSamePathAcceptsAnyFirstLetterOfLiferayOnMacOS(t *testing.T) {
	sep := string(filepath.Separator)
	join := func(p ...string) string { return sep + strings.Join(p, sep) }
	want := join("Users", "u", "liferay", "lfr-tunnel")
	for running, onDarwin := range map[string]bool{
		join("Users", "u", "liferay", "lfr-tunnel"): true,
		join("Users", "u", "Liferay", "lfr-tunnel"): true,  // the ?iferay rule (#2655)
		join("Users", "u", "LIFERAY", "lfr-tunnel"): false, // only the first letter is free
		join("Users", "u", "Liferay", "LFR-Tunnel"): false, // the inner folder is literal
		join("Users", "u", "Xiferay", "lfr-tunnel"): true,  // `?` is any one character
		join("Users", "u", "liferay"):               false,
	} {
		wantSame := onDarwin
		switch runtime.GOOS {
		case goosWindows:
			wantSame = strings.EqualFold(running, want)
		case goosDarwin:
		default:
			wantSame = running == want
		}
		if got := samePath(running, want); got != wantSame {
			t.Errorf("samePath(%s, %s) = %v, want %v on %s", running, want, got, wantSame, runtime.GOOS)
		}
	}
}

func TestDiskCasePath(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "Liferay", "lfr-tunnel"), 0o755); err != nil {
		t.Fatal(err)
	}
	asked := filepath.Join(root, "liferay", "lfr-tunnel", "missing-file")
	got := diskCasePath(asked)
	want := asked
	if caseInsensitive(t, root) {
		want = filepath.Join(root, "Liferay", "lfr-tunnel", "missing-file")
	}
	if got != want {
		t.Errorf("diskCasePath(%s) = %s, want %s", asked, got, want)
	}

	exact := filepath.Join(root, "Liferay", "lfr-tunnel")
	if got := diskCasePath(exact); got != exact {
		t.Errorf("an exactly spelled path changed: %s -> %s", exact, got)
	}
	rel := filepath.Join("relative", "path")
	if got := diskCasePath(rel); got != rel {
		t.Errorf("a relative path changed: %s -> %s", rel, got)
	}
}
