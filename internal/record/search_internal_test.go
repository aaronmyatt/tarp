package record

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStripANSI(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "hello world\n", "hello world\n"},
		{"sgr colors", "\x1b[1m\x1b[31mred\x1b[0m text", "red text"},
		{"cursor move", "a\x1b[2Jb\x1b[10;20Hc", "abc"},
		{"osc title bel", "\x1b]0;my title\x07shell", "shell"},
		{"osc title st", "\x1b]7;file:///tmp\x1b\\shell", "shell"},
		{"charset select", "\x1b(Bplain", "plain"},
		{"two-byte escape", "\x1b=\x1b>text", "text"},
		{"carriage returns dropped", "progress\rdone\n", "progressdone\n"},
		{"tabs kept", "a\tb", "a\tb"},
		{"other controls dropped", "a\x07\x08b", "ab"},
		{"utf8 preserved", "café ☕", "café ☕"},
		{"dcs", "\x1bPtmux;\x1b\\after", "after"},
	}
	for _, c := range cases {
		var s ansiStripper
		got := string(s.strip(nil, []byte(c.in)))
		if got != c.want {
			t.Errorf("%s: strip(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

func TestStripANSIAcrossWrites(t *testing.T) {
	t.Parallel()
	// The whole reason for a state machine (design §4.3): sequences split
	// across pty writes must not leak their bytes into the text.
	var s ansiStripper
	var out []byte
	for _, piece := range []string{"before\x1b", "[1;3", "1mred\x1b", "[0mafter", "\x1b]0;ti", "tle\x07end"} {
		out = s.strip(out, []byte(piece))
	}
	if got := string(out); got != "beforeredafterend" {
		t.Errorf("split-sequence strip = %q, want %q", got, "beforeredafterend")
	}
}

func TestChunkerLineAlignsAndFlushes(t *testing.T) {
	t.Parallel()
	c := textChunker{paneUUID: "u"}
	line := strings.Repeat("x", 100) + "\n"
	var chunk textChunk
	ready := false
	// Feed past the target size; the chunk must cut on a line break.
	for i := 0; i < 60 && !ready; i++ {
		chunk, ready = c.add(float64(i), []byte(line))
	}
	if !ready {
		t.Fatal("chunker never emitted a chunk past the target size")
	}
	if !strings.HasSuffix(chunk.text, "\n") {
		t.Errorf("chunk does not end at a line break: %q", chunk.text[max(0, len(chunk.text)-20):])
	}
	if len(chunk.text) < ftsChunkTargetBytes {
		t.Errorf("chunk of %d bytes is below the %d target", len(chunk.text), ftsChunkTargetBytes)
	}
	if chunk.tEnd < chunk.tStart {
		t.Errorf("chunk time window runs backwards: %v..%v", chunk.tStart, chunk.tEnd)
	}
	// Whatever is left must come out on flush.
	c.add(99, []byte("trailing without newline"))
	rest, ok := c.flush()
	if !ok || !strings.Contains(rest.text, "trailing without newline") {
		t.Errorf("flush = (%q, %v), want the buffered remainder", rest.text, ok)
	}
}

func TestSearchFindsRecordedText(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store, openErr := Open(dir)
	if openErr != nil {
		t.Fatalf("Open: %v", openErr)
	}
	pane := testPane("uuid-search")
	if err := store.PaneBorn(pane); err != nil {
		t.Fatalf("PaneBorn: %v", err)
	}
	// Enough text to force a chunk, with the needle in ANSI-colored output.
	store.Output(pane.UUID, pane.Born.Add(time.Second),
		[]byte("\x1b[31mERROR\x1b[0m dial tcp: ECONNRESET while reading\n"))
	store.Output(pane.UUID, pane.Born.Add(2*time.Second),
		[]byte(strings.Repeat("filler line to reach the chunk target\n", 200)))
	if err := store.PaneDied(pane.UUID, pane.Born.Add(3*time.Second)); err != nil {
		t.Fatalf("PaneDied: %v", err)
	}
	if err := store.Close(); err != nil { // drains the indexer
		t.Fatalf("Close: %v", err)
	}

	store2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer store2.Close() //nolint:errcheck // test teardown

	hits, err := store2.Search(t.Context(), "ECONNRESET", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("Search found nothing; the indexer never stored the chunk")
	}
	hit := hits[0]
	if hit.PaneUUID != pane.UUID || hit.TmuxID != "%0" {
		t.Errorf("hit = %+v, want the recorded pane", hit)
	}
	if !strings.Contains(hit.Snippet, "ECONNRESET") {
		t.Errorf("snippet %q lacks the needle", hit.Snippet)
	}
	if strings.Contains(hit.Snippet, "\x1b") {
		t.Errorf("snippet %q still contains escape sequences", hit.Snippet)
	}
	if hit.Alive {
		t.Error("hit reports a dead pane as alive")
	}
	if hit.WallMS < pane.Born.UnixMilli() {
		t.Errorf("hit wall time %d precedes the pane's birth", hit.WallMS)
	}

	// A query full of FTS operators must be searched literally, not rejected.
	if _, err := store2.Search(t.Context(), `"OR -* NEAR(`, 10); err != nil {
		t.Errorf("Search with operator-ish query = %v, want it treated as a phrase", err)
	}
	if _, err := store2.Search(t.Context(), "", 10); err == nil {
		t.Error("empty query accepted")
	}
}

func TestLookupByPrefix(t *testing.T) {
	t.Parallel()
	store, openErr := Open(t.TempDir())
	if openErr != nil {
		t.Fatalf("Open: %v", openErr)
	}
	defer store.Close() //nolint:errcheck // test teardown

	a := testPane("aaaa1111-0000-0000-0000-000000000000")
	b := testPane("aaaa2222-0000-0000-0000-000000000000")
	b.TmuxID = "%1"
	for _, p := range []PaneRecord{a, b} {
		if err := store.PaneBorn(p); err != nil {
			t.Fatalf("PaneBorn: %v", err)
		}
	}

	got, err := store.Lookup(t.Context(), "aaaa1111")
	if err != nil || got.UUID != a.UUID {
		t.Errorf("Lookup(unique prefix) = (%+v, %v), want pane a", got, err)
	}
	if _, err := store.Lookup(t.Context(), "aaaa"); !errors.Is(err, ErrAmbiguousPane) {
		t.Errorf("Lookup(shared prefix) = %v, want ErrAmbiguousPane", err)
	}
	if _, err := store.Lookup(t.Context(), "zzzz"); !errors.Is(err, ErrNoPane) {
		t.Errorf("Lookup(unknown) = %v, want ErrNoPane", err)
	}
	if _, err := store.Lookup(t.Context(), "a"); !errors.Is(err, ErrNoPane) {
		t.Errorf("Lookup(too short) = %v, want ErrNoPane", err)
	}
	// LIKE wildcards in a prefix must match literally, not glob.
	if _, err := store.Lookup(t.Context(), "aaaa%"); !errors.Is(err, ErrNoPane) {
		t.Errorf("Lookup(wildcard) = %v, want ErrNoPane", err)
	}
}

func TestGCCompactsAndPurges(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store, openErr := Open(dir)
	if openErr != nil {
		t.Fatalf("Open: %v", openErr)
	}
	now := time.Now()
	old := testPane("uuid-old")
	old.Born = now.Add(-100 * 24 * time.Hour)
	recent := testPane("uuid-recent")
	recent.TmuxID = "%1"
	recent.Born = now.Add(-time.Hour)
	alive := testPane("uuid-alive-forever")
	alive.TmuxID = "%2"
	alive.Born = now.Add(-200 * 24 * time.Hour)

	for _, p := range []PaneRecord{old, recent, alive} {
		if err := store.PaneBorn(p); err != nil {
			t.Fatalf("PaneBorn: %v", err)
		}
		store.Output(p.UUID, p.Born.Add(time.Second), []byte("some output\n"))
	}
	if err := store.PaneDied(old.UUID, old.Born.Add(time.Minute)); err != nil {
		t.Fatalf("PaneDied old: %v", err)
	}
	if err := store.PaneDied(recent.UUID, recent.Born.Add(time.Minute)); err != nil {
		t.Fatalf("PaneDied recent: %v", err)
	}

	cutoff := now.Add(-90 * 24 * time.Hour)
	dry, err := store.GC(t.Context(), cutoff, false, true)
	if err != nil {
		t.Fatalf("GC dry run: %v", err)
	}
	if dry.Examined != 1 || dry.CastsRemoved != 1 || dry.BytesFreed == 0 {
		t.Errorf("dry run = %+v, want exactly the one old ghost", dry)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "casts", old.UUID+".cast")); statErr != nil {
		t.Errorf("dry run deleted a cast: %v", statErr)
	}

	stats, err := store.GC(t.Context(), cutoff, false, false)
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	if stats.CastsRemoved != 1 || stats.RowsPurged != 0 {
		t.Errorf("gc = %+v, want one cast removed and no rows purged", stats)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "casts", old.UUID+".cast")); !os.IsNotExist(statErr) {
		t.Errorf("old cast survived gc: %v", statErr)
	}
	// The ghost still exists in the catalog, just without its cast.
	if _, lookErr := store.Lookup(t.Context(), old.UUID); lookErr != nil {
		t.Errorf("compacted ghost lost its catalog row: %v", lookErr)
	}
	// The recent ghost and the living pane are untouched.
	for _, uuid := range []string{recent.UUID, alive.UUID} {
		if _, statErr := os.Stat(filepath.Join(dir, "casts", uuid+".cast")); statErr != nil {
			t.Errorf("gc removed a cast it should not have (%s): %v", uuid, statErr)
		}
	}

	purged, err := store.GC(t.Context(), cutoff, true, false)
	if err != nil {
		t.Fatalf("GC purge: %v", err)
	}
	if purged.RowsPurged != 1 {
		t.Errorf("purge = %+v, want one catalog row purged", purged)
	}
	if _, err := store.Lookup(t.Context(), old.UUID); !errors.Is(err, ErrNoPane) {
		t.Errorf("purged pane still in catalog: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
