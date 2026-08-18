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

func TestRunHelp(t *testing.T) {
	t.Parallel()
	var out, errOut strings.Builder
	if code := run([]string{"help"}, &out, &errOut); code != 0 {
		t.Errorf("run(help) = %d, want 0", code)
	}
	if !strings.Contains(out.String(), "Terminal Archive & Replay Pad") {
		t.Errorf("help output missing banner: %q", out.String())
	}
	// Every subcommand the dispatcher accepts must be documented.
	for _, cmd := range []string{"ls", "grep", "replay", "exhume", "bake", "gc", "doctor", "echo-test"} {
		if !strings.Contains(out.String(), "tarp "+cmd) {
			t.Errorf("usage text does not document %q", cmd)
		}
	}
}

func TestSubcommandUsageErrors(t *testing.T) {
	// A temp data dir keeps these from touching the real catalog; the usage
	// checks below fail before any of them opens it anyway.
	t.Setenv("TARP_DATA_DIR", t.TempDir())
	cases := []struct {
		args []string
		want int
	}{
		{[]string{"grep"}, exitUsage},                     // no query
		{[]string{"replay"}, exitUsage},                   // no pane
		{[]string{"replay", "a", "b"}, exitUsage},         // too many panes
		{[]string{"replay", "--speed=0", "x"}, exitUsage}, // nonsense speed
		{[]string{"exhume"}, exitUsage},                   // no ghost
		{[]string{"bake"}, exitUsage},                     // no ghost
		{[]string{"gc"}, exitUsage},                       // --keep is required
		{[]string{"gc", "--keep=1s"}, exitUsage},          // too short to be meant
		{[]string{"ls", "--nope"}, exitUsage},             // unknown flag
	}
	for _, c := range cases {
		var out, errOut strings.Builder
		if code := run(c.args, &out, &errOut); code != c.want {
			t.Errorf("run(%v) = %d, want %d (stderr %q)", c.args, code, c.want, errOut.String())
		}
	}
}

func TestLsAndGrepOnEmptyCatalog(t *testing.T) {
	t.Setenv("TARP_DATA_DIR", t.TempDir())

	var out, errOut strings.Builder
	if code := run([]string{"ls"}, &out, &errOut); code != 0 {
		t.Errorf("run(ls) on an empty catalog = %d, want 0 (stderr %q)", code, errOut.String())
	}
	if !strings.Contains(out.String(), "no panes recorded yet") {
		t.Errorf("ls output = %q, want the empty-catalog notice", out.String())
	}

	var grepOut, grepErr strings.Builder
	// grep follows the grep convention: no matches is a non-zero exit.
	if code := run([]string{"grep", "nothing-here"}, &grepOut, &grepErr); code != 1 {
		t.Errorf("run(grep) with no matches = %d, want 1", code)
	}
	if !strings.Contains(grepOut.String(), "no matches") {
		t.Errorf("grep output = %q, want the no-matches notice", grepOut.String())
	}
}
