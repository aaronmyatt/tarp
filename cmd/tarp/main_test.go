package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestParseTmuxVersion(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in           string
		major, minor int
		ok           bool
	}{
		{"tmux 3.7b", 3, 7, true},
		{"tmux 3.2a", 3, 2, true},
		{"tmux 3.10", 3, 10, true},
		{"tmux next-3.8", 3, 8, true},
		{"tmux 3.4-rc2", 3, 4, true},
		{"", 0, 0, false},
		{"tmux", 0, 0, false},
		{"screen 4.9", 0, 0, false},
		{"tmux three.two", 0, 0, false},
		{"tmux .2", 0, 0, false},
		{"tmux 3.", 0, 0, false},
		{"tmux 1000.1", 0, 0, false},
		{"tmux " + strings.Repeat("9", 100) + ".0", 0, 0, false},
	}
	for _, c := range cases {
		major, minor, ok := parseTmuxVersion(c.in)
		if major != c.major || minor != c.minor || ok != c.ok {
			t.Errorf("parseTmuxVersion(%q) = (%d, %d, %v), want (%d, %d, %v)",
				c.in, major, minor, ok, c.major, c.minor, c.ok)
		}
	}
}

func TestDataDirPrecedence(t *testing.T) {
	// t.Setenv forbids t.Parallel in the same test.
	// Ref: https://pkg.go.dev/testing#T.Setenv
	t.Setenv("TARP_DATA_DIR", "/custom/tarp-data")
	t.Setenv("XDG_DATA_HOME", "/xdg/share")

	dir, ok := dataDir()
	if !ok || dir != "/custom/tarp-data" {
		t.Errorf("dataDir() with TARP_DATA_DIR = (%q, %v), want (/custom/tarp-data, true)", dir, ok)
	}

	t.Setenv("TARP_DATA_DIR", "")
	dir, ok = dataDir()
	want := filepath.Join("/xdg/share", "tarp")
	if !ok || dir != want {
		t.Errorf("dataDir() with XDG_DATA_HOME = (%q, %v), want (%q, true)", dir, ok, want)
	}
}

func TestRunHelpAndStubs(t *testing.T) {
	t.Parallel()
	var out, errOut strings.Builder
	if code := run([]string{"help"}, &out, &errOut); code != 0 {
		t.Errorf("run(help) = %d, want 0", code)
	}
	if !strings.Contains(out.String(), "Terminal Archive & Replay Pad") {
		t.Errorf("help output missing banner: %q", out.String())
	}

	var out2, errOut2 strings.Builder
	if code := run([]string{"grep", "ECONNRESET"}, &out2, &errOut2); code != 1 {
		t.Errorf("run(grep) = %d, want 1 while unimplemented", code)
	}
	if !strings.Contains(errOut2.String(), "not implemented") {
		t.Errorf("stub stderr missing notice: %q", errOut2.String())
	}
}
