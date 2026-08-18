package record

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testPane(uuid string) PaneRecord {
	return PaneRecord{
		UUID: uuid, TmuxID: "%0", Session: "t", Command: "zsh", CWD: "/tmp",
		Width: 80, Height: 24, Born: time.Unix(1_700_000_000, 0),
	}
}

func TestSplitIncompleteRune(t *testing.T) {
	t.Parallel()
	eAcute := []byte("é") // 2 bytes: 0xc3 0xa9
	cases := []struct {
		name           string
		complete, tail string
		in             []byte
	}{
		{"ascii", "hello", "", []byte("hello")},
		{"complete rune", "café", "", []byte("café")},
		{"split 2-byte", "caf", "\xc3", append([]byte("caf"), eAcute[0])},
		{"split 3-byte after 2", "a", "\xe2\x82", []byte{'a', 0xe2, 0x82}},
		{"split 4-byte after 3", "", "\xf0\x9f\x8e", []byte{0xf0, 0x9f, 0x8e}},
		{"lone continuation", "a\xa9", "", []byte{'a', 0xa9}},
		{"empty", "", "", nil},
	}
	for _, c := range cases {
		complete, tail := splitIncompleteRune(c.in)
		if string(complete) != c.complete || string(tail) != c.tail {
			t.Errorf("%s: splitIncompleteRune(%q) = (%q, %q), want (%q, %q)",
				c.name, c.in, complete, tail, c.complete, c.tail)
		}
	}
}

func TestCastRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store, openErr := Open(dir)
	if openErr != nil {
		t.Fatalf("Open: %v", openErr)
	}
	pane := testPane("uuid-roundtrip")
	if err := store.PaneBorn(pane); err != nil {
		t.Fatalf("PaneBorn: %v", err)
	}
	base := pane.Born
	store.Output(pane.UUID, base.Add(10*time.Millisecond), []byte("hello "))
	// A rune split across two writes must reassemble, not become U+FFFD.
	store.Output(pane.UUID, base.Add(20*time.Millisecond), []byte("caf\xc3"))
	store.Output(pane.UUID, base.Add(30*time.Millisecond), []byte("\xa9 world\r\n"))
	if err := store.PaneDied(pane.UUID, base.Add(time.Second)); err != nil {
		t.Fatalf("PaneDied: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	cast, err := ReadCast(filepath.Join(dir, "casts", pane.UUID+".cast"))
	if err != nil {
		t.Fatalf("ReadCast: %v", err)
	}
	if cast.Width != 80 || cast.Height != 24 {
		t.Errorf("header = %dx%d, want 80x24", cast.Width, cast.Height)
	}
	var replay strings.Builder
	for _, ev := range cast.Events {
		replay.WriteString(ev.Data)
	}
	if replay.String() != "hello café world\r\n" {
		t.Errorf("replay = %q, want the exact byte stream", replay.String())
	}
	for i := 1; i < len(cast.Events); i++ {
		if cast.Events[i].Elapsed < cast.Events[i-1].Elapsed {
			t.Errorf("event %d goes backwards in time", i)
		}
	}
}

func TestCastToleratesTruncatedTail(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store, openErr := Open(dir)
	if openErr != nil {
		t.Fatalf("Open: %v", openErr)
	}
	pane := testPane("uuid-truncate")
	if err := store.PaneBorn(pane); err != nil {
		t.Fatalf("PaneBorn: %v", err)
	}
	store.Output(pane.UUID, pane.Born.Add(time.Millisecond), []byte("survives\r\n"))
	store.Output(pane.UUID, pane.Born.Add(2*time.Millisecond), []byte("also survives\r\n"))
	if err := store.PaneDied(pane.UUID, pane.Born.Add(time.Second)); err != nil {
		t.Fatalf("PaneDied: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Simulate kill -9 mid-append: chop the file mid-way through its last
	// line, leaving no trailing newline.
	path := filepath.Join(dir, "casts", pane.UUID+".cast")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read cast: %v", err)
	}
	cut := bytes.LastIndexByte(raw[:len(raw)-1], '\n') + 3 // into the final line
	if werr := os.WriteFile(path, raw[:cut], 0o600); werr != nil {
		t.Fatalf("truncate: %v", werr)
	}

	cast, err := ReadCast(path)
	if err != nil {
		t.Fatalf("ReadCast on truncated cast: %v", err)
	}
	if len(cast.Events) != 1 || cast.Events[0].Data != "survives\r\n" {
		t.Errorf("events = %+v, want exactly the intact first event", cast.Events)
	}
}

func TestCatalogRows(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store, openErr := Open(dir)
	if openErr != nil {
		t.Fatalf("Open: %v", openErr)
	}
	alive := testPane("uuid-alive")
	dead := testPane("uuid-dead")
	dead.TmuxID = "%1"
	if err := store.PaneBorn(alive); err != nil {
		t.Fatalf("PaneBorn alive: %v", err)
	}
	if err := store.PaneBorn(dead); err != nil {
		t.Fatalf("PaneBorn dead: %v", err)
	}
	if err := store.PaneDied(dead.UUID, dead.Born.Add(time.Minute)); err != nil {
		t.Fatalf("PaneDied: %v", err)
	}
	if err := store.Close(); err != nil { // alive pane's cast finalized, row left open
		t.Fatalf("Close: %v", err)
	}

	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "tarp.db"))
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer db.Close() //nolint:errcheck // test teardown
	var total, died, events int
	paneRow := db.QueryRowContext(t.Context(), `SELECT COUNT(*), COUNT(died_at) FROM panes`)
	if err := paneRow.Scan(&total, &died); err != nil {
		t.Fatalf("query panes: %v", err)
	}
	eventRow := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM events WHERE kind IN ('born','died')`)
	if err := eventRow.Scan(&events); err != nil {
		t.Fatalf("query events: %v", err)
	}
	if total != 2 || died != 1 || events != 3 {
		t.Errorf("catalog = %d panes, %d died, %d lifecycle events; want 2, 1, 3", total, died, events)
	}
}

// preM4Schema is the panes table exactly as tarp created it before M4 added
// pane_pid. Tests that only ever see a fresh temp dir cannot catch a missing
// migration — CREATE TABLE IF NOT EXISTS silently leaves an existing table
// alone — so this builds the old shape on purpose.
const preM4Schema = `
CREATE TABLE panes (
  id          TEXT PRIMARY KEY,
  tmux_id     TEXT NOT NULL,
  session     TEXT NOT NULL,
  window_name TEXT,
  cwd         TEXT,
  command     TEXT,
  first_seen  INTEGER NOT NULL,
  died_at     INTEGER,
  cast_path   TEXT NOT NULL
);`

func TestOpenUpgradesAnOlderCatalog(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "casts"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// Lay down a catalog written by a pre-M4 tarp, with a pane still open.
	old, openErr := sql.Open("sqlite", "file:"+filepath.Join(dir, "tarp.db"))
	if openErr != nil {
		t.Fatalf("open old db: %v", openErr)
	}
	if _, schemaErr := old.ExecContext(t.Context(), preM4Schema); schemaErr != nil {
		t.Fatalf("create old schema: %v", schemaErr)
	}
	insertOld := `INSERT INTO panes (id, tmux_id, session, first_seen, cast_path)
		VALUES ('old-uuid', '%0', 'legacy', 1, 'casts/old-uuid.cast')`
	if _, insertErr := old.ExecContext(t.Context(), insertOld); insertErr != nil {
		t.Fatalf("insert old row: %v", insertErr)
	}
	if closeErr := old.Close(); closeErr != nil {
		t.Fatalf("close old db: %v", closeErr)
	}

	// Opening with today's tarp must upgrade it in place and then work.
	store, upgradeErr := Open(dir)
	if upgradeErr != nil {
		t.Fatalf("Open on a pre-M4 catalog: %v", upgradeErr)
	}
	defer store.Close() //nolint:errcheck // test teardown

	pane := testPane("uuid-after-upgrade")
	pane.PID = 1234
	if err := store.PaneBorn(pane); err != nil {
		t.Fatalf("PaneBorn after upgrade: %v", err) // the panic this test exists for
	}
	if _, ok := store.Adopt(pane.Session, pane.TmuxID, pane.PID); !ok {
		t.Error("Adopt failed after upgrade; the migrated column is not being written")
	}
	// The pre-existing row survives the upgrade: history is never dropped.
	if _, err := store.Lookup(t.Context(), "old-uuid"); err != nil {
		t.Errorf("upgrade lost the old pane row: %v", err)
	}
	// Opening again is a no-op, not a second migration attempt.
	again, reopenErr := Open(dir)
	if reopenErr != nil {
		t.Fatalf("second Open: %v", reopenErr)
	}
	if err := again.Close(); err != nil {
		t.Fatalf("close second store: %v", err)
	}
}

func TestCloseAbsentBuriesPhantomLiveRows(t *testing.T) {
	t.Parallel()
	store, openErr := Open(t.TempDir())
	if openErr != nil {
		t.Fatalf("Open: %v", openErr)
	}
	defer store.Close() //nolint:errcheck // test teardown

	// Three rows left open by earlier daemon runs, of which only one pane
	// still exists — including one whose tmux id nobody sees any more.
	stale := testPane("uuid-stale")
	vanished := testPane("uuid-vanished")
	vanished.TmuxID = "%9"
	current := testPane("uuid-current")
	for _, p := range []PaneRecord{stale, vanished, current} {
		if err := store.PaneBorn(p); err != nil {
			t.Fatalf("PaneBorn: %v", err)
		}
	}
	// The first scan of a new daemon run finds only the current pane.
	if err := store.CloseAbsent(current.Session, []string{current.UUID}); err != nil {
		t.Fatalf("CloseAbsent: %v", err)
	}

	panes, err := store.Panes(t.Context())
	if err != nil {
		t.Fatalf("Panes: %v", err)
	}
	live := 0
	for _, p := range panes {
		if p.DiedAt == 0 {
			live++
			if p.UUID != current.UUID {
				t.Errorf("live row = %s, want only the current pane", p.UUID)
			}
		}
	}
	if live != 1 {
		t.Errorf("live rows = %d, want only the pane that still exists", live)
	}
	// Stale panes became ghosts rather than vanishing: history is kept.
	for _, uuid := range []string{stale.UUID, vanished.UUID} {
		found, lookErr := store.Lookup(t.Context(), uuid)
		if lookErr != nil {
			t.Errorf("stale pane %s was deleted instead of buried: %v", uuid, lookErr)
			continue
		}
		if found.DiedAt == 0 {
			t.Errorf("pane %s is still marked live", uuid)
		}
	}
	// A session with nothing alive buries everything it left open.
	if sweepErr := store.CloseAbsent(current.Session, nil); sweepErr != nil {
		t.Fatalf("CloseAbsent with an empty live set: %v", sweepErr)
	}
	after, panesErr := store.Panes(t.Context())
	if panesErr != nil {
		t.Fatalf("Panes: %v", panesErr)
	}
	for _, p := range after {
		if p.DiedAt == 0 {
			t.Errorf("pane %s survived a full sweep", p.UUID)
		}
	}
}

func TestAdoptContinuesOneCastAcrossRestarts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store, openErr := Open(dir)
	if openErr != nil {
		t.Fatalf("Open: %v", openErr)
	}
	pane := testPane("uuid-adopt")
	pane.PID = 4242
	if err := store.PaneBorn(pane); err != nil {
		t.Fatalf("PaneBorn: %v", err)
	}
	store.Output(pane.UUID, pane.Born.Add(time.Second), []byte("before restart\r\n"))
	if err := store.Close(); err != nil { // daemon stops; the pane lives on in tmux
		t.Fatalf("Close: %v", err)
	}

	// A new daemon run finds the same pane: same session, tmux id, and pid.
	restarted, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	adopted, ok := restarted.Adopt(pane.Session, pane.TmuxID, pane.PID)
	if !ok {
		t.Fatal("Adopt found nothing; a restart would fragment the pane")
	}
	if adopted.UUID != pane.UUID {
		t.Errorf("adopted uuid = %s, want the original %s", adopted.UUID, pane.UUID)
	}
	if !adopted.Born.Equal(pane.Born) {
		t.Errorf("adopted birth = %v, want the original %v", adopted.Born, pane.Born)
	}
	if resumeErr := restarted.Resume(adopted); resumeErr != nil {
		t.Fatalf("Resume: %v", resumeErr)
	}
	restarted.Output(adopted.UUID, adopted.Born.Add(2*time.Second), []byte("after restart\r\n"))
	if closeErr := restarted.Close(); closeErr != nil {
		t.Fatalf("Close after resume: %v", closeErr)
	}

	// One cast, one continuous timeline, both halves present.
	cast, err := ReadCast(filepath.Join(dir, "casts", pane.UUID+".cast"))
	if err != nil {
		t.Fatalf("ReadCast: %v", err)
	}
	var replay strings.Builder
	for _, ev := range cast.Events {
		replay.WriteString(ev.Data)
	}
	if replay.String() != "before restart\r\nafter restart\r\n" {
		t.Errorf("resumed cast = %q, want both halves in order", replay.String())
	}
	for i := 1; i < len(cast.Events); i++ {
		if cast.Events[i].Elapsed < cast.Events[i-1].Elapsed {
			t.Errorf("resumed cast goes backwards at event %d", i)
		}
	}
	// Exactly one catalog row: the pane had one life, not two.
	entries, err := os.ReadDir(filepath.Join(dir, "casts"))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 {
		t.Errorf("casts dir holds %d files, want 1", len(entries))
	}

	// A different process on the same pane id is a DIFFERENT pane.
	final, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen again: %v", err)
	}
	defer final.Close() //nolint:errcheck // test teardown
	if _, ok := final.Adopt(pane.Session, pane.TmuxID, 9999); ok {
		t.Error("Adopt matched a different pid; pane identity must include the process")
	}
}

func TestDuplicatePaneFailsLoudly(t *testing.T) {
	t.Parallel()
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close() //nolint:errcheck // test teardown
	pane := testPane("uuid-dup")
	if err := store.PaneBorn(pane); err != nil {
		t.Fatalf("first PaneBorn: %v", err)
	}
	if err := store.PaneBorn(pane); err == nil {
		t.Error("duplicate PaneBorn succeeded; two writers on one cast")
	}
}
