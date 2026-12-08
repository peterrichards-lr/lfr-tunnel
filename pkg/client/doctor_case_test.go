package client

import (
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
// matched by the EDR, as ~/Liferay/.... doctor called that PASS.
func TestDoctorInstallPath_FolderStoredInAnotherCaseFails(t *testing.T) {
	// Resolved, as doctor resolves the executable: /var -> /private/var on macOS, and Windows'
	// 8.3 short names (RUNNER~1) to long ones.
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !caseInsensitive(t, home) {
		t.Skip("needs a case-insensitive file system, where ~/Liferay is the folder ~/liferay")
	}
	if err := os.MkdirAll(filepath.Join(home, "Liferay", "lfr-tunnel"), 0o755); err != nil {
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
	if runtime.GOOS == goosWindows {
		if c.Status != DoctorPass {
			t.Errorf("Windows paths compare case-insensitively; status %s\n%s", c.Status, joined)
		}
		return
	}
	if c.Status != DoctorFail {
		t.Fatalf("status %s, want FAIL for a folder stored as Liferay\n%s", c.Status, joined)
	}
	if !strings.Contains(joined, filepath.Join(home, "Liferay", "lfr-tunnel", canonicalExeName())) {
		t.Errorf("the report should name the path as stored, with Liferay: %s", joined)
	}
	if !strings.Contains(joined, "case-sensitively") || !strings.Contains(joined, "mv ~/Liferay ~/liferay") {
		t.Errorf("the report should say the case is the problem and how to fix it: %s", joined)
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
