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
