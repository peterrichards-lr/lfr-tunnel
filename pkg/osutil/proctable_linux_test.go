//go:build linux

package osutil

import "testing"

// A command name may hold spaces and parentheses; the fields are counted from the last ')'.
func TestParseProcStat_NameWithParentheses(t *testing.T) {
	line := "4242 (we (ird) name) S 17 4200 4200 0 -1 4194560 1 0 0 0 0 0 0 0 20 0 1 0 987654 0 0\n"
	p, err := parseProcStat(4242, []byte(line))
	if err != nil {
		t.Fatalf("parseProcStat: %v", err)
	}
	want := proc{pid: 4242, ppid: 17, pgid: 4200, start: 987654}
	if p != want {
		t.Fatalf("parsed %+v, want %+v", p, want)
	}
	z, err := parseProcStat(4243, []byte("4243 (x) Z 1 4243 4243 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 5 0 0\n"))
	if err != nil || !z.zombie {
		t.Fatalf("a Z state is not read as a zombie: %+v, %v", z, err)
	}
}
