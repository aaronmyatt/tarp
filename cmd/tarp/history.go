package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/aaronmyatt/tarp/internal/assert"
	"github.com/aaronmyatt/tarp/internal/record"
)

const (
	// historyTimeout bounds a catalog-reading command.
	historyTimeout = 30 * time.Second
	// grepDefaultLimit is how many matches `tarp grep` prints by default.
	grepDefaultLimit = 50
	// tsLayout is how the CLI prints wall-clock times: sortable, no timezone
	// noise. Ref: https://pkg.go.dev/time#Layout
	tsLayout = "2006-01-02 15:04:05"
	// idWidth is how many uuid characters the CLI shows — enough to be a
	// unique prefix for `tarp replay`/`bake` in any realistic catalog.
	idWidth = 8
	// commandWidth is the column width for a pane's command in `tarp ls`.
	commandWidth = 12
	// replayMaxWaitDefault caps idle gaps during replay, so playing back a
	// pane that sat untouched overnight does not take overnight.
	replayMaxWaitDefault = 2.0
)

// openCatalog resolves the data dir and opens the catalog read-only-ish (the
// same Store the daemon writes through; SQLite handles the sharing via WAL).
func openCatalog(stderr io.Writer) (*record.Store, string, bool) {
	assert.Always(stderr != nil, "openCatalog requires a stderr")
	dir, ok := dataDir()
	if !ok {
		_, _ = fmt.Fprintln(stderr, "tarp: cannot resolve data dir (see `tarp doctor`)")
		return nil, "", false
	}
	store, err := record.Open(dir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "tarp: %v\n", err)
		return nil, "", false
	}
	return store, dir, true
}

// cmdLs prints live panes and ghosts (design §8). "Live" means the catalog
// has not recorded a death: with no daemon running, that is the last thing
// tarp knew, which is exactly what the archive can honestly claim.
func cmdLs(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ls", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ghostsOnly := fs.Bool("ghosts", false, "list only ghosts (dead panes)")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	store, _, ok := openCatalog(stderr)
	if !ok {
		return 1
	}
	defer store.Close() //nolint:errcheck // read-only use; nothing to salvage

	ctx, cancel := context.WithTimeout(context.Background(), historyTimeout)
	defer cancel()
	panes, err := store.Panes(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "tarp: %v\n", err)
		return 1
	}
	shown := 0
	for _, pane := range panes { // bounded by the catalog query's LIMIT
		if *ghostsOnly && pane.DiedAt == 0 {
			continue
		}
		_, _ = fmt.Fprintln(stdout, formatPaneLine(pane))
		shown++
	}
	if shown == 0 {
		_, _ = fmt.Fprintln(stdout, "no panes recorded yet")
	}
	return 0
}

// formatPaneLine renders one `tarp ls` row.
func formatPaneLine(pane record.PaneDetail) string {
	assert.Always(pane.UUID != "", "pane row needs a uuid")
	state := "live "
	when := pane.FirstSeen
	if pane.DiedAt != 0 {
		state = "ghost"
		when = pane.DiedAt
	}
	stamp := time.UnixMilli(when).Format(tsLayout)
	return fmt.Sprintf("%s  %s  %-5s  %-4s  %-12s  %s",
		shortID(pane.UUID), stamp, state, pane.TmuxID, truncate(pane.Command, commandWidth), pane.CWD)
}

// cmdGrep searches every recorded pane's text (design §8's sleeper feature).
func cmdGrep(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("grep", flag.ContinueOnError)
	fs.SetOutput(stderr)
	limit := fs.Int("limit", grepDefaultLimit, "maximum matches to print")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	query := strings.Join(fs.Args(), " ")
	if query == "" {
		_, _ = fmt.Fprintln(stderr, "usage: tarp grep [--limit n] <query>")
		return exitUsage
	}
	store, _, ok := openCatalog(stderr)
	if !ok {
		return 1
	}
	defer store.Close() //nolint:errcheck // read-only use

	ctx, cancel := context.WithTimeout(context.Background(), historyTimeout)
	defer cancel()
	hits, err := store.Search(ctx, query, *limit)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "tarp: %v\n", err)
		return 1
	}
	if len(hits) == 0 {
		_, _ = fmt.Fprintf(stdout, "no matches for %q\n", query)
		return 1 // grep convention: nothing found is a non-zero exit
	}
	for _, hit := range hits { // bounded by the search limit
		_, _ = fmt.Fprintln(stdout, formatHit(hit))
	}
	return 0
}

// formatHit renders one grep match: which pane, when, where in the cast, and
// the surrounding text — everything needed to jump to the moment.
func formatHit(hit record.SearchHit) string {
	assert.Always(hit.PaneUUID != "", "hit needs a pane uuid")
	state := "ghost"
	if hit.Alive {
		state = "live"
	}
	stamp := time.UnixMilli(hit.WallMS).Format(tsLayout)
	return fmt.Sprintf("%s  %s  %-5s  %-4s  +%.1fs\n    %s",
		shortID(hit.PaneUUID), stamp, state, hit.TmuxID, hit.TStart, hit.Snippet)
}

// cmdReplay plays a recorded pane back in the terminal. The cast is an
// ordinary asciicast, so `asciinema play` works on it too (design §6 ethos).
func cmdReplay(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	fs.SetOutput(stderr)
	speed := fs.Float64("speed", 1, "playback speed multiplier")
	maxWait := fs.Float64("max-wait", replayMaxWaitDefault, "cap idle gaps at this many seconds")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() != 1 || *speed <= 0 {
		_, _ = fmt.Fprintln(stderr, "usage: tarp replay [--speed x] [--max-wait s] <pane>")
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
	cast, err := record.ReadCast(store.CastPath(detail))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "tarp: %v\n", err)
		return 1
	}
	playCast(cast, *speed, *maxWait, stdout)
	return 0
}

// playCast writes a cast's events to stdout in their original rhythm, with
// idle gaps capped so replaying a day-long pane does not take a day.
func playCast(cast *record.Cast, speed, maxWait float64, stdout io.Writer) {
	assert.Always(cast != nil, "playCast requires a cast")
	assert.Always(speed > 0, "playback speed must be positive")
	previous := 0.0
	for _, event := range cast.Events { // bounded by ReadCast's event cap
		gap := (event.Elapsed - previous) / speed
		if gap > maxWait {
			gap = maxWait
		}
		if gap > 0 {
			time.Sleep(time.Duration(gap * float64(time.Second)))
		}
		previous = event.Elapsed
		_, _ = io.WriteString(stdout, event.Data) // best effort; rule 7 discard
	}
}

// shortID abbreviates a uuid for display.
func shortID(uuid string) string {
	if len(uuid) <= idWidth {
		return uuid
	}
	return uuid[:idWidth]
}

// truncate shortens s to n runes-ish (bytes are fine for command names).
func truncate(s string, n int) string {
	assert.Always(n > 1, "truncation width must leave room for content")
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}
