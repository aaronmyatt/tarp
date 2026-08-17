// Command tarp — Terminal Archive & Replay Pad.
//
// CLI surface (design §8): stdlib flag parsing and a small switch-based
// dispatcher — no cobra; the surface is small and meaningful deps stay at
// three. Subcommands are stubs until their milestone lands; `doctor` is real
// because every milestone depends on its checks.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/aaronmyatt/tarp/internal/assert"
)

// maxVersionLen bounds every string scan in version parsing so all loops have
// a statically provable upper bound (Power of Ten rule 2).
const maxVersionLen = 64

// maxVersionComponent caps a parsed major/minor value; tmux versions are
// single digits today, and the cap keeps the arithmetic trivially
// overflow-free.
const maxVersionComponent = 999

// decimalBase is the radix for version-component digit accumulation.
const decimalBase = 10

// doctorTimeout bounds the `tmux -V` probe so a wedged tmux cannot hang
// doctor forever (every external wait has an upper bound, in the spirit of
// Power of Ten rule 2).
const doctorTimeout = 5 * time.Second

const usageText = `tarp — Terminal Archive & Replay Pad

Usage:
  tarp [session]          mirror session (default: current/only; create if
                          missing), serve on 127.0.0.1:7170, open browser
  tarp ls                 live panes + ghosts, with board positions
  tarp grep <query>       full-text search across all recorded history
  tarp replay <pane>      play a cast in the terminal
  tarp exhume <ghost>     respawn: new tmux pane with recorded cwd/command
  tarp bake <ghost>       freeze ghost into static Excalidraw text/SVG
  tarp gc --keep <dur>    compact old casts
  tarp doctor             check tmux version, data dir, board/db integrity
`

func main() {
	// os.Exit skips deferred functions, so all cleanup must complete inside
	// run before it returns. Ref: https://pkg.go.dev/os#Exit
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run dispatches the subcommand and returns the process exit code. It exists
// separately from main so tests can drive the CLI without exec'ing a binary.
func run(args []string, stdout, stderr io.Writer) int {
	assert.Always(stdout != nil, "run requires a non-nil stdout")
	assert.Always(stderr != nil, "run requires a non-nil stderr")

	cmd := ""
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "-h", "--help", "help":
		_, _ = fmt.Fprint(stdout, usageText) // best-effort write; rule 7 explicit discard
		return 0
	case "doctor":
		return cmdDoctor(stdout, stderr)
	case "ls", "grep", "replay", "exhume", "bake", "gc":
		_, _ = fmt.Fprintf(stderr, "tarp %s: not implemented yet (lands in M2-M4)\n", cmd)
		return 1
	default:
		// Bare `tarp [session]` mirrors a session (design §8); lands in M1.
		_, _ = fmt.Fprintln(stderr, "tarp: mirroring not implemented yet (lands in M1)")
		return 1
	}
}

// cmdDoctor verifies the environment tarp depends on: a runnable tmux at or
// above the 3.2 hard floor (pause-mode flow control, design §4.1/§12) and a
// resolvable data directory (design §6).
func cmdDoctor(stdout, stderr io.Writer) int {
	assert.Always(stdout != nil, "cmdDoctor requires a non-nil stdout")
	assert.Always(stderr != nil, "cmdDoctor requires a non-nil stderr")

	// Fixed binary name, resolved via $PATH — never a user-supplied path.
	// Ref: https://pkg.go.dev/os/exec#CommandContext
	ctx, cancel := context.WithTimeout(context.Background(), doctorTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tmux", "-V").Output()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "doctor: FAIL tmux not runnable: %v\n", err)
		return 1
	}
	version := strings.TrimSpace(string(out))
	major, minor, ok := parseTmuxVersion(version)
	if !ok {
		_, _ = fmt.Fprintf(stderr, "doctor: FAIL unparseable `tmux -V` output: %q\n", version)
		return 1
	}
	// Hard floor: pause mode (`refresh-client -f pause-after`) shipped in 3.2.
	// Ref: https://raw.githubusercontent.com/tmux/tmux/master/CHANGES
	if major < 3 || (major == 3 && minor < 2) {
		_, _ = fmt.Fprintf(stderr, "doctor: FAIL tmux %d.%d found, need >= 3.2\n", major, minor)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "doctor: OK   %s (>= 3.2)\n", version)

	dir, ok := dataDir()
	if !ok {
		_, _ = fmt.Fprintln(stderr, "doctor: FAIL cannot resolve data dir (no $TARP_DATA_DIR, $XDG_DATA_HOME, or home)")
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "doctor: OK   data dir %s\n", dir)
	return 0
}

// parseTmuxVersion extracts major/minor from `tmux -V` output, e.g.
// "tmux 3.7b" or "tmux next-3.8". Patch letters and suffixes are ignored.
// External input is validated with early returns (Power of Ten rule 7);
// assertions guard only internal invariants.
func parseTmuxVersion(v string) (int, int, bool) {
	if len(v) == 0 || len(v) > maxVersionLen {
		return 0, 0, false
	}
	// strings.Fields splits on any run of whitespace.
	// Ref: https://pkg.go.dev/strings#Fields
	fields := strings.Fields(v)
	if len(fields) < 2 || fields[0] != "tmux" {
		return 0, 0, false
	}
	ver := strings.TrimPrefix(fields[1], "next-")
	dot := strings.IndexByte(ver, '.')
	if dot <= 0 {
		return 0, 0, false
	}
	major, ok := parseLeadingInt(ver[:dot])
	if !ok {
		return 0, 0, false
	}
	minor, ok := parseLeadingInt(ver[dot+1:])
	if !ok {
		return 0, 0, false
	}
	assert.Always(major >= 0, "parsed major version is non-negative")
	assert.Always(minor >= 0, "parsed minor version is non-negative")
	return major, minor, true
}

// parseLeadingInt parses the leading run of ASCII digits in s (so "7b" is 7).
// Rejects empty input, a missing leading digit, and values above
// maxVersionComponent.
func parseLeadingInt(s string) (int, bool) {
	if len(s) == 0 || len(s) > maxVersionLen {
		return 0, false
	}
	n := 0
	i := 0
	// Bounded: len(s) <= maxVersionLen was checked above (Power of Ten rule 2).
	for ; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			break
		}
		n = n*decimalBase + int(c-'0')
		if n > maxVersionComponent {
			return 0, false
		}
	}
	if i == 0 {
		return 0, false
	}
	assert.Always(n >= 0, "parsed component is non-negative")
	assert.Alwaysf(i <= maxVersionLen, "digit scan exceeded bound: %d", i)
	return n, true
}

// dataDir resolves the storage root (design §6): $TARP_DATA_DIR overrides,
// else $XDG_DATA_HOME/tarp, else ~/.local/share/tarp.
// Ref: https://specifications.freedesktop.org/basedir-spec/latest/
func dataDir() (string, bool) {
	if dir := os.Getenv("TARP_DATA_DIR"); dir != "" {
		return dir, true
	}
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "tarp"), true
	}
	// Ref: https://pkg.go.dev/os#UserHomeDir
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}
	assert.Always(home != "", "UserHomeDir returned empty path without error")
	dir := filepath.Join(home, ".local", "share", "tarp")
	assert.Always(strings.HasSuffix(dir, "tarp"), "default data dir ends in tarp")
	return dir, true
}
