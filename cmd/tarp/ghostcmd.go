package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/aaronmyatt/tarp/internal/assert"
	"github.com/aaronmyatt/tarp/internal/board"
	"github.com/aaronmyatt/tarp/internal/record"
)

const (
	// exhumeTimeout bounds the tmux call that respawns a pane.
	exhumeTimeout = 10 * time.Second
	// gcMinKeep refuses a suspiciously short retention window: `--keep 0s`
	// would compact everything including this morning's work.
	gcMinKeep = time.Hour
	// bytesPerMiB renders gc's freed-bytes figure.
	bytesPerMiB = 1 << 20
)

// cmdExhume respawns a ghost's working context: a new tmux pane in the same
// session and directory (design §5 — "exhume resurrects the work, not the
// corpse"). The ghost stays on the board, and the new pane gets its own
// fresh cast.
//
// The recorded command is PRINTED, never executed: `pane_current_command` is
// data tarp observed, and handing observed data to a shell is how command
// injection happens. The human decides whether to run it.
func cmdExhume(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("exhume", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintln(stderr, "usage: tarp exhume <ghost>")
		return exitUsage
	}
	store, _, ok := openCatalog(stderr)
	if !ok {
		return 1
	}
	defer store.Close() //nolint:errcheck // read-only use

	ctx, cancel := context.WithTimeout(context.Background(), historyTimeout)
	defer cancel()
	detail, err := store.Lookup(ctx, fs.Arg(0))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "tarp: %v\n", err)
		return 1
	}
	return exhumePane(detail, stdout, stderr)
}

// exhumePane opens the new pane and reports what the old one was doing.
func exhumePane(detail record.PaneDetail, stdout, stderr io.Writer) int {
	assert.Always(detail.UUID != "", "exhume requires a pane row")
	assert.Always(stdout != nil, "exhume requires a stdout")
	if detail.Session == "" {
		_, _ = fmt.Fprintln(stderr, "tarp: pane has no recorded session to respawn into")
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), exhumeTimeout)
	defer cancel()
	// A one-off exec, not the control mux: this is a CLI invocation that may
	// run with no daemon at all. -c sets the new pane's working directory.
	// Ref: https://man.openbsd.org/tmux#split-window
	cmdArgs := []string{"split-window", "-t", detail.Session}
	if detail.CWD != "" {
		cmdArgs = append(cmdArgs, "-c", detail.CWD)
	}
	//nolint:gosec // G204: fixed binary; args are a tmux target and a recorded path, never a shell string
	out, err := exec.CommandContext(ctx, "tmux", cmdArgs...).CombinedOutput()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "tarp: tmux split-window: %v: %s\n", err, strings.TrimSpace(string(out)))
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "exhumed %s into session %q at %s\n",
		shortID(detail.UUID), detail.Session, detail.CWD)
	if detail.Command != "" {
		_, _ = fmt.Fprintf(stdout, "it was last running: %s\n", detail.Command)
	}
	return 0
}

// cmdBake freezes a ghost into a native Excalidraw text element (design §5):
// the board keeps a permanent, tarp-free record of the final screen, and the
// cast is retained regardless.
func cmdBake(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("bake", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintln(stderr, "usage: tarp bake <ghost>")
		return exitUsage
	}
	store, dir, ok := openCatalog(stderr)
	if !ok {
		return 1
	}
	defer store.Close() //nolint:errcheck // read-only use of the catalog

	ctx, cancel := context.WithTimeout(context.Background(), historyTimeout)
	defer cancel()
	detail, err := store.Lookup(ctx, fs.Arg(0))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "tarp: %v\n", err)
		return 1
	}
	if detail.DiedAt == 0 {
		_, _ = fmt.Fprintf(stderr, "tarp: %s is still live; only ghosts can be baked\n", shortID(detail.UUID))
		return 1
	}
	return bakeGhost(ctx, store, dir, detail, stdout, stderr)
}

// bakeGhost renders the death snapshot to plaintext and writes it into the
// session's board.
func bakeGhost(
	ctx context.Context, store *record.Store, dir string,
	detail record.PaneDetail, stdout, stderr io.Writer,
) int {
	assert.Always(detail.DiedAt != 0, "only ghosts are baked")
	assert.Always(dir != "", "bake requires the data dir")
	snapshot, err := store.DeathSnapshot(ctx, detail.UUID)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "tarp: %v\n", err)
		return 1
	}
	boards, err := board.Open(dir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "tarp: %v\n", err)
		return 1
	}
	// The board holds text, not terminal bytes: an Excalidraw text element
	// cannot render escape sequences, so the snapshot is stripped first.
	text := record.PlainText(snapshot)
	if err := boards.Bake(detail.Session, detail.UUID, text); err != nil {
		switch {
		case errors.Is(err, board.ErrNoBoard):
			_, _ = fmt.Fprintf(stderr, "tarp: no board for session %q yet — open it once with `tarp %s`\n",
				detail.Session, detail.Session)
		case errors.Is(err, board.ErrNoElement):
			_, _ = fmt.Fprintf(stderr, "tarp: session %q has no shape for %s\n",
				detail.Session, shortID(detail.UUID))
		default:
			_, _ = fmt.Fprintf(stderr, "tarp: %v\n", err)
		}
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "baked %s into board %q (%d characters; cast retained)\n",
		shortID(detail.UUID), detail.Session, len(text))
	return 0
}

// cmdGC compacts old recordings (design §4.3). Nothing is implicit: --keep is
// required, and --dry-run is the recommended first move.
func cmdGC(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gc", flag.ContinueOnError)
	fs.SetOutput(stderr)
	keep := fs.Duration("keep", 0, "keep recordings of panes that died within this duration (e.g. 90d as 2160h)")
	purge := fs.Bool("purge", false, "also forget the panes entirely (drop catalog rows and snapshots)")
	dryRun := fs.Bool("dry-run", false, "report what would be removed, change nothing")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *keep < gcMinKeep {
		_, _ = fmt.Fprintf(stderr, "usage: tarp gc --keep <duration >= %v> [--purge] [--dry-run]\n", gcMinKeep)
		return exitUsage
	}
	store, _, ok := openCatalog(stderr)
	if !ok {
		return 1
	}
	defer store.Close() //nolint:errcheck // the gc writes are already committed

	ctx, cancel := context.WithTimeout(context.Background(), historyTimeout)
	defer cancel()
	cutoff := time.Now().Add(-*keep)
	stats, err := store.GC(ctx, cutoff, *purge, *dryRun)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "tarp: %v\n", err)
		return 1
	}
	verb := "removed"
	if *dryRun {
		verb = "would remove"
	}
	_, _ = fmt.Fprintf(stdout, "gc: %d ghost(s) died before %s\n", stats.Examined, cutoff.Format(tsLayout))
	_, _ = fmt.Fprintf(stdout, "gc: %s %d cast(s), freeing %.1f MiB\n",
		verb, stats.CastsRemoved, float64(stats.BytesFreed)/bytesPerMiB)
	if *purge {
		_, _ = fmt.Fprintf(stdout, "gc: %s %d catalog row(s)\n", verb, stats.RowsPurged)
	}
	return 0
}
