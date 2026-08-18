// Command tarp — Terminal Archive & Replay Pad.
//
// CLI surface (design §8): stdlib flag parsing and a small switch-based
// dispatcher — no cobra; the surface is small and meaningful deps stay at
// three. Subcommands are stubs until their milestone lands; `doctor` is real
// because every milestone depends on its checks.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/aaronmyatt/tarp/internal/assert"
	"github.com/aaronmyatt/tarp/internal/board"
	"github.com/aaronmyatt/tarp/internal/control"
	"github.com/aaronmyatt/tarp/internal/mirror"
	"github.com/aaronmyatt/tarp/internal/record"
	"github.com/aaronmyatt/tarp/internal/server"
	"github.com/aaronmyatt/tarp/ui"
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

// exitUsage is the conventional exit code for bad command-line usage.
const exitUsage = 2

// echoTestTimeout bounds the whole M0 round-trip demo.
const echoTestTimeout = 20 * time.Second

// maxEchoEvents bounds echo-test's event loop (Power of Ten rule 2): a shell
// prompt plus one echoed command is nowhere near this many pty writes.
const maxEchoEvents = 10000

// echoMarker is the string echo-test types and then watches for in %output.
const echoMarker = "tarp-M0-roundtrip"

// defaultSession is mirrored when no session is named and none can be
// detected from $TMUX; new-session -A creates it on first use.
const defaultSession = "tarp"

// Subcommand names, so the dispatcher, the usage text, and the tests all
// refer to one spelling.
const (
	cmdNameLs       = "ls"
	cmdNameGrep     = "grep"
	cmdNameReplay   = "replay"
	cmdNameExhume   = "exhume"
	cmdNameBake     = "bake"
	cmdNameGC       = "gc"
	cmdNameDoctor   = "doctor"
	cmdNameEchoTest = "echo-test"
)

// version and commit are stamped by goreleaser's ldflags (see
// .goreleaser.yaml); they stay "dev"/"none" for local builds. Package-level
// vars are how -X works — there is no other injection point.
//
//nolint:gochecknoglobals // ldflags -X can only target package-level vars
var (
	version = "dev"
	commit  = "none"
)

const usageText = `tarp — Terminal Archive & Replay Pad

Usage:
  tarp [session]          mirror session (default: current/only; create if
                          missing), serve on 127.0.0.1:7170, open browser
  tarp ls [--ghosts]      live panes + ghosts
  tarp grep <query>       full-text search across all recorded history
  tarp replay <pane>      play a cast in the terminal
  tarp exhume <ghost>     respawn: new tmux pane in the recorded cwd
  tarp bake <ghost>       freeze ghost into a static Excalidraw text element
  tarp gc --keep <dur>    compact old casts (--purge, --dry-run)
  tarp doctor [--json]    check tmux version, data dir, board/db integrity
  tarp echo-test          control-mode round trip through a scratch tmux
                          session (created, typed into, then killed)

Panes are named by uuid prefix, as printed by ls and grep (e.g. 3b86c88a).
Casts are plain asciicast v2 files: asciinema play works on them too.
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
	case "-v", "--version", "version":
		_, _ = fmt.Fprintf(stdout, "tarp %s (%s)\n", version, commit)
		return 0
	case cmdNameDoctor:
		return cmdDoctor(args[1:], stdout, stderr)
	case cmdNameEchoTest:
		return cmdEchoTest(stdout, stderr)
	case cmdNameLs:
		return cmdLs(args[1:], stdout, stderr)
	case cmdNameGrep:
		return cmdGrep(args[1:], stdout, stderr)
	case cmdNameReplay:
		return cmdReplay(args[1:], stdout, stderr)
	case cmdNameExhume:
		return cmdExhume(args[1:], stdout, stderr)
	case cmdNameBake:
		return cmdBake(args[1:], stdout, stderr)
	case cmdNameGC:
		return cmdGC(args[1:], stdout, stderr)
	default:
		// Bare `tarp [flags] [session]` mirrors a session (design §8).
		return cmdMirror(args, stdout, stderr)
	}
}

// doctorReport is doctor's machine-readable result. CI asserts on it with
// `tarp doctor --json | jq -e '.ok'` (see .github/workflows/ci.yml), so field
// names are a stable interface.
type doctorReport struct {
	TmuxVersion string `json:"tmux_version,omitempty"`
	TmuxError   string `json:"tmux_error,omitempty"`
	DataDir     string `json:"data_dir,omitempty"`
	TmuxOK      bool   `json:"tmux_ok"`
	DataDirOK   bool   `json:"data_dir_ok"`
	OK          bool   `json:"ok"`
}

// cmdDoctor verifies the environment tarp depends on: a runnable tmux at or
// above the 3.2 hard floor (pause-mode flow control, design §4.1/§12) and a
// resolvable data directory (design §6). --json emits the report for scripts.
func cmdDoctor(args []string, stdout, stderr io.Writer) int {
	assert.Always(stdout != nil, "cmdDoctor requires a non-nil stdout")
	assert.Always(stderr != nil, "cmdDoctor requires a non-nil stderr")

	// Ref: https://pkg.go.dev/flag#NewFlagSet
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "emit a machine-readable JSON report")
	if err := fs.Parse(args); err != nil {
		return exitUsage // the flag package already printed the problem
	}

	report := gatherDoctorReport()
	if *jsonOut {
		// Encoder appends a newline — friendly to shell pipelines.
		// Ref: https://pkg.go.dev/encoding/json#Encoder.Encode
		if err := json.NewEncoder(stdout).Encode(report); err != nil {
			_, _ = fmt.Fprintf(stderr, "doctor: encode report: %v\n", err)
			return 1
		}
	} else {
		renderDoctorText(report, stdout)
	}
	if report.OK {
		return 0
	}
	return 1
}

// gatherDoctorReport runs the checks; rendering is the callers' concern.
func gatherDoctorReport() doctorReport {
	report := doctorReport{}

	// Fixed binary name, resolved via $PATH — never a user-supplied path.
	// Ref: https://pkg.go.dev/os/exec#CommandContext
	ctx, cancel := context.WithTimeout(context.Background(), doctorTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tmux", "-V").Output()
	switch {
	case err != nil:
		report.TmuxError = fmt.Sprintf("tmux not runnable: %v", err)
	default:
		report.TmuxVersion = strings.TrimSpace(string(out))
		major, minor, ok := parseTmuxVersion(report.TmuxVersion)
		switch {
		case !ok:
			report.TmuxError = fmt.Sprintf("unparseable `tmux -V` output: %q", report.TmuxVersion)
		// Hard floor: pause mode (`refresh-client -f pause-after`) shipped in 3.2.
		// Ref: https://raw.githubusercontent.com/tmux/tmux/master/CHANGES
		case major < 3 || (major == 3 && minor < 2):
			report.TmuxError = fmt.Sprintf("tmux %d.%d found, need >= 3.2", major, minor)
		default:
			report.TmuxOK = true
		}
	}

	dir, ok := dataDir()
	report.DataDir = dir
	report.DataDirOK = ok

	report.OK = report.TmuxOK && report.DataDirOK
	assert.Always(!report.OK || report.TmuxError == "", "an OK report cannot carry a tmux error")
	assert.Always(report.TmuxOK == (report.TmuxError == ""), "tmux_ok and tmux_error must agree")
	return report
}

// renderDoctorText prints the human-readable report.
func renderDoctorText(report doctorReport, stdout io.Writer) {
	assert.Always(stdout != nil, "renderDoctorText requires a non-nil stdout")
	assert.Always(report.TmuxOK || report.TmuxError != "", "a failed tmux check must carry a reason")
	if report.TmuxOK {
		_, _ = fmt.Fprintf(stdout, "doctor: OK   %s (>= 3.2)\n", report.TmuxVersion)
	} else {
		_, _ = fmt.Fprintf(stdout, "doctor: FAIL %s\n", report.TmuxError)
	}
	if report.DataDirOK {
		_, _ = fmt.Fprintf(stdout, "doctor: OK   data dir %s\n", report.DataDir)
	} else {
		_, _ = fmt.Fprintln(stdout, "doctor: FAIL cannot resolve data dir (no $TARP_DATA_DIR, $XDG_DATA_HOME, or home)")
	}
}

// cmdEchoTest is the M0 demo (design §11): create a throwaway tmux session,
// type into its pane via the control-mode command mux (`send-keys -H`), and
// print the `%output` notifications until the typed marker comes back.
// The session name embeds our pid, so it cannot collide with — and its
// cleanup cannot harm — any session the user already has.
func cmdEchoTest(stdout, stderr io.Writer) int {
	assert.Always(stdout != nil, "cmdEchoTest requires a non-nil stdout")
	assert.Always(stderr != nil, "cmdEchoTest requires a non-nil stderr")

	session := fmt.Sprintf("tarp-echo-%d", os.Getpid())
	client, err := control.NewSession(session, control.Options{})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "echo-test: %v\n", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), echoTestTimeout)
	defer cancel()

	code := runEchoRoundTrip(ctx, client, session, stdout, stderr)
	// Cleanup of our pid-unique session; best effort — the reply may race
	// the session's death, and the demo verdict is already decided.
	_, _ = client.Command(ctx, "kill-session -t "+session)
	_ = client.Close()
	return code
}

// runEchoRoundTrip does the typing and watching halves of the demo.
func runEchoRoundTrip(ctx context.Context, client *control.Client, session string, stdout, stderr io.Writer) int {
	assert.Always(client != nil, "runEchoRoundTrip requires a client")
	assert.Always(session != "", "runEchoRoundTrip requires a session name")

	panes, err := client.Command(ctx, "list-panes -t "+session+" -F '#{pane_id}'")
	if err != nil || len(panes) == 0 {
		_, _ = fmt.Fprintf(stderr, "echo-test: list-panes: %v (%d panes)\n", err, len(panes))
		return 1
	}
	pane := panes[0]
	_, _ = fmt.Fprintf(stdout, "echo-test: typing %q into pane %s of session %s\n", "echo "+echoMarker, pane, session)
	err = client.SendKeys(ctx, pane, []byte("echo "+echoMarker+"\r"))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "echo-test: send-keys: %v\n", err)
		return 1
	}
	return watchEchoMarker(ctx, client, pane, stdout, stderr)
}

// watchEchoMarker consumes events until the typed marker echoes back in
// %output. The pty echoes typed bytes back often one %output per byte, so the
// marker is searched in the accumulated stream, not per event.
func watchEchoMarker(ctx context.Context, client *control.Client, pane string, stdout, stderr io.Writer) int {
	assert.Always(client != nil, "watchEchoMarker requires a client")
	assert.Always(pane != "", "watchEchoMarker requires a pane id")

	var seen bytes.Buffer
	// Bounded event budget (Power of Ten rule 2); ctx bounds it in time too.
	for range maxEchoEvents {
		select {
		case ev, open := <-client.Events():
			if !open {
				_, _ = fmt.Fprintln(stderr, "echo-test: tmux went away before the marker came back")
				return 1
			}
			if ev.Kind != control.EventOutput || ev.PaneID != pane {
				continue
			}
			_, _ = fmt.Fprintf(stdout, "echo-test: %%output %s %q\n", ev.PaneID, ev.Data)
			seen.Write(ev.Data)
			if bytes.Contains(seen.Bytes(), []byte(echoMarker)) {
				_, _ = fmt.Fprintln(stdout, "echo-test: round trip confirmed")
				return 0
			}
		case <-ctx.Done():
			_, _ = fmt.Fprintf(stderr, "echo-test: timed out; saw %d output bytes\n", seen.Len())
			return 1
		}
	}
	_, _ = fmt.Fprintf(stderr, "echo-test: marker not seen within %d events\n", maxEchoEvents)
	return 1
}

// cmdMirror is M1's `tarp [flags] [session]`: attach a control client, serve
// the board on loopback, open the browser, run until Ctrl-C or tmux dies.
func cmdMirror(args []string, stdout, stderr io.Writer) int {
	assert.Always(stdout != nil, "cmdMirror requires a non-nil stdout")
	assert.Always(stderr != nil, "cmdMirror requires a non-nil stderr")

	fs := flag.NewFlagSet("mirror", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", server.DefaultAddr, "listen address (loopback only)")
	noOpen := fs.Bool("no-open", false, "do not open the browser")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	session := resolveSession(fs.Arg(0))
	assert.Always(session != "", "resolved session name must be non-empty")

	dir, ok := dataDir()
	if !ok {
		_, _ = fmt.Fprintln(stderr, "tarp: cannot resolve data dir (see `tarp doctor`)")
		return 1
	}
	store, err := record.Open(dir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "tarp: %v\n", err)
		return 1
	}
	boards, err := board.Open(dir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "tarp: %v\n", err)
		_ = store.Close()
		return 1
	}
	client, err := control.NewSession(session, control.Options{})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "tarp: %v\n", err)
		_ = store.Close()
		return 1
	}
	code := runMirror(mirrorDeps{
		client: client, store: store, boards: boards,
		session: session, addr: *addr, noOpen: *noOpen,
	}, stdout, stderr)
	// Shutdown order (design §10 rule 5): runMirror already stopped the WS
	// server and the mirror hub; now drain + fsync casts and finalize the
	// db, and only then detach the control client.
	if err := store.Close(); err != nil {
		_, _ = fmt.Fprintf(stderr, "tarp: finalize recordings: %v\n", err)
	}
	_ = client.Close() // reap; the exit story was already told
	return code
}

// mirrorDeps is what runMirror needs, grouped so the signature stays short.
type mirrorDeps struct {
	client  *control.Client
	store   *record.Store
	boards  *board.Store
	session string
	addr    string
	noOpen  bool
}

// runMirror assembles mirror + server and serves until interrupt or tmux
// death; split from cmdMirror to keep both inside the 60-line budget.
func runMirror(deps mirrorDeps, stdout, stderr io.Writer) int {
	assert.Always(deps.client != nil, "runMirror requires a client")
	assert.Always(deps.store != nil, "runMirror requires a store")

	mir := mirror.New(deps.client, deps.store, deps.session)
	mir.Start()
	defer mir.Stop() // before store.Close in cmdMirror: rule 5 ordering

	srv := server.New(server.Deps{
		Panes: mir, Ghosts: deps.store, Search: deps.store, Board: deps.boards, UI: ui.Dist(),
	})
	if err := srv.Listen(deps.addr); err != nil {
		_, _ = fmt.Fprintf(stderr, "tarp: %v\n", err)
		return 1
	}
	url := "http://" + srv.Addr()
	_, _ = fmt.Fprintf(stdout, "tarp: mirroring session %q, recording to casts\n", deps.session)
	_, _ = fmt.Fprintf(stdout, "tarp: board at %s (Ctrl-C to stop)\n", url)
	if !deps.noOpen {
		openBrowser(url, stderr)
	}

	// SIGINT/SIGTERM cancel the serve context for a graceful shutdown.
	// Ref: https://pkg.go.dev/os/signal#NotifyContext
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		select {
		case <-deps.client.Done(): // tmux went away; the mirror has nothing to show
			stop()
		case <-ctx.Done():
		}
	}()
	if err := srv.Serve(ctx); err != nil {
		_, _ = fmt.Fprintf(stderr, "tarp: serve: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "tarp: stopped")
	return 0
}

// resolveSession picks the session to mirror: the explicit argument, else —
// when run from inside tmux — the session the user is looking at, else the
// default "tarp" (created on attach by new-session -A). The one-off exec is
// bootstrap, before any control client exists; the no-per-command-exec rule
// (design §4.1) governs the streaming path, not this.
func resolveSession(arg string) string {
	if arg != "" {
		return arg
	}
	// $TMUX is set for processes inside a tmux client.
	// Ref: https://man.openbsd.org/tmux#ENVIRONMENT
	if os.Getenv("TMUX") == "" {
		return defaultSession
	}
	ctx, cancel := context.WithTimeout(context.Background(), doctorTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tmux", "display-message", "-p", "#S").Output()
	if err != nil {
		return defaultSession
	}
	name := strings.TrimSpace(string(out))
	if name == "" {
		return defaultSession
	}
	return name
}

// openBrowser best-effort opens url in the user's default browser; failures
// only cost the user a manual click on the printed URL.
func openBrowser(url string, stderr io.Writer) {
	assert.Always(strings.HasPrefix(url, "http://"), "openBrowser expects the printed loopback URL")
	assert.Always(stderr != nil, "openBrowser requires a stderr")
	var opener string
	switch runtime.GOOS {
	case "darwin":
		opener = "open" // https://ss64.com/mac/open.html
	case "linux":
		opener = "xdg-open" // https://www.freedesktop.org/wiki/Software/xdg-utils/
	default:
		return // the printed URL is the fallback UX
	}
	//nolint:gosec // G204: fixed opener binary; url is our own validated loopback address
	cmd := exec.CommandContext(context.Background(), opener, url)
	if err := cmd.Start(); err != nil {
		_, _ = fmt.Fprintf(stderr, "tarp: could not open browser: %v\n", err)
		return
	}
	go func() { _ = cmd.Wait() }() // reap; the opener's exit code changes nothing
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
