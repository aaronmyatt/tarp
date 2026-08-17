package record

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	// Pure-Go SQLite driver: keeps CGO_ENABLED=0 and ships FTS5 (design §2, §4.3).
	// Ref: https://pkg.go.dev/modernc.org/sqlite
	_ "modernc.org/sqlite"

	"github.com/aaronmyatt/tarp/internal/assert"
)

// maxOpenWriters bounds concurrent cast writers (= live panes); far above
// any real session, it exists so shutdown loops are provably bounded.
const maxOpenWriters = 1024

// dataDirPerm keeps recordings owner-only: casts are terminal history.
const dataDirPerm = 0o700

// schema is design §7 verbatim, plus indexes for the lookups tarp makes.
// pane_text stays empty until M4's FTS indexing lands with `tarp grep`.
const schema = `
CREATE TABLE IF NOT EXISTS panes (
  id          TEXT PRIMARY KEY,      -- uuid (pane lifetime, stable across tmux id reuse)
  tmux_id     TEXT NOT NULL,         -- e.g. "%5"
  session     TEXT NOT NULL,
  window_name TEXT,
  cwd         TEXT,
  command     TEXT,
  first_seen  INTEGER NOT NULL,      -- unix ms
  died_at     INTEGER,
  cast_path   TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS events (  -- lifecycle: born|died|exhumed|baked|checkpoint
  pane_id TEXT NOT NULL REFERENCES panes(id),
  ts      INTEGER NOT NULL,
  kind    TEXT NOT NULL,
  detail  TEXT
);
CREATE TABLE IF NOT EXISTS snapshots ( -- ANSI-full capture-pane checkpoints (M3)
  pane_id  TEXT NOT NULL REFERENCES panes(id),
  ts       INTEGER NOT NULL,
  ansi     BLOB NOT NULL,
  is_death INTEGER NOT NULL DEFAULT 0
);
CREATE VIRTUAL TABLE IF NOT EXISTS pane_text USING fts5( -- ANSI-stripped, chunked (M4)
  text, pane_id UNINDEXED, t_start UNINDEXED, t_end UNINDEXED
);
CREATE INDEX IF NOT EXISTS idx_panes_session ON panes(session);
CREATE INDEX IF NOT EXISTS idx_events_pane ON events(pane_id, ts);
`

// PaneRecord is the metadata the catalog keeps per pane lifetime. (Field
// order is govet fieldalignment's.)
type PaneRecord struct {
	Born    time.Time
	UUID    string
	TmuxID  string
	Session string
	Command string
	CWD     string
	Width   int
	Height  int
}

// Store owns the data directory: the SQLite catalog plus one append-only
// cast file per live pane (design §6 layout).
//
// Concurrency contract: PaneBorn, Output, and PaneDied are called from ONE
// goroutine — the mirror hub (design §4.2, single owner of pane state) — so
// the writers map needs no lock. Close runs after the hub has stopped.
type Store struct {
	db      *sql.DB
	writers map[string]*castWriter
	dir     string
}

// Open prepares <dir>/tarp.db and <dir>/casts/, creating both as needed.
func Open(dir string) (*Store, error) {
	assert.Always(dir != "", "store requires a data directory")
	if err := os.MkdirAll(filepath.Join(dir, "casts"), dataDirPerm); err != nil {
		return nil, fmt.Errorf("record: create data dir: %w", err)
	}
	// WAL keeps readers (sqlite3 CLI, design §6 ethos) from blocking writes.
	// DSN pragmas: https://pkg.go.dev/modernc.org/sqlite#Driver.Open
	dsn := "file:" + filepath.Join(dir, "tarp.db") + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("record: open catalog: %w", err)
	}
	// One connection: the store is single-writer by contract; this makes it
	// true at the database layer as well.
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(context.Background(), schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("record: apply schema: %w", err)
	}
	return &Store{db: db, dir: dir, writers: make(map[string]*castWriter)}, nil
}

// PaneBorn opens the pane's cast and writes its catalog row. Idempotence is
// the caller's job; a duplicate UUID fails loudly (O_EXCL + primary key).
func (s *Store) PaneBorn(pane PaneRecord) error {
	assert.Always(pane.UUID != "", "pane record requires a uuid")
	assert.Always(pane.TmuxID != "", "pane record requires a tmux id")
	assert.Alwaysf(len(s.writers) < maxOpenWriters, "writer table full: %d", len(s.writers))

	castPath := filepath.Join("casts", pane.UUID+".cast")
	writer, err := newCastWriter(filepath.Join(s.dir, castPath), pane.Width, pane.Height, pane.Born)
	if err != nil {
		return err
	}
	err = s.exec(
		`INSERT INTO panes (id, tmux_id, session, cwd, command, first_seen, cast_path) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		pane.UUID, pane.TmuxID, pane.Session, pane.CWD, pane.Command, pane.Born.UnixMilli(), castPath,
	)
	if err != nil {
		_ = writer.close()
		return fmt.Errorf("record: insert pane: %w", err)
	}
	bornEvent := `INSERT INTO events (pane_id, ts, kind) VALUES (?, ?, 'born')`
	if err := s.exec(bornEvent, pane.UUID, pane.Born.UnixMilli()); err != nil {
		return fmt.Errorf("record: insert born event: %w", err)
	}
	s.writers[pane.UUID] = writer
	return nil
}

// Output appends pane bytes to its cast. It blocks rather than drops (the
// §4.3 invariant); unknown UUIDs are caller bugs, asserted loudly.
func (s *Store) Output(uuid string, t time.Time, data []byte) {
	assert.Always(uuid != "", "output requires a pane uuid")
	if len(data) == 0 {
		return
	}
	writer := s.writers[uuid]
	assert.Alwaysf(writer != nil, "output for unregistered pane %s", uuid)
	writer.append(t, data)
}

// PaneDied finalizes the cast (flush + fsync) and closes out the catalog row.
func (s *Store) PaneDied(uuid string, t time.Time) error {
	assert.Always(uuid != "", "death requires a pane uuid")
	writer := s.writers[uuid]
	assert.Alwaysf(writer != nil, "death for unregistered pane %s", uuid)
	delete(s.writers, uuid)
	castErr := writer.close()
	if err := s.exec(`UPDATE panes SET died_at = ? WHERE id = ?`, t.UnixMilli(), uuid); err != nil {
		return fmt.Errorf("record: mark died: %w", err)
	}
	if err := s.exec(`INSERT INTO events (pane_id, ts, kind) VALUES (?, ?, 'died')`, uuid, t.UnixMilli()); err != nil {
		return fmt.Errorf("record: insert died event: %w", err)
	}
	// The freshest checkpoint becomes the death snapshot's base (design
	// §4.2: "the freshest checkpoint plus the cast tail is the death
	// snapshot"); flagging it protects it from live-checkpoint pruning.
	deathMark := `UPDATE snapshots SET is_death = 1
		WHERE pane_id = ? AND ts = (SELECT MAX(ts) FROM snapshots WHERE pane_id = ?)`
	if err := s.exec(deathMark, uuid, uuid); err != nil {
		return fmt.Errorf("record: mark death snapshot: %w", err)
	}
	return castErr
}

// Close finalizes every open cast (panes still alive in tmux keep their
// rows open — a daemon stopping is not a pane dying) and closes the catalog.
// Shutdown order: design §10 rule 5 — drain casts, then finalize the db.
func (s *Store) Close() error {
	assert.Always(s.db != nil, "close requires an open store")
	assert.Alwaysf(len(s.writers) <= maxOpenWriters, "writer table overflow: %d", len(s.writers))
	var firstErr error
	for uuid, writer := range s.writers { // bounded by maxOpenWriters (asserted)
		if err := writer.close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(s.writers, uuid)
	}
	if err := s.db.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// exec runs one catalog statement. Catalog writes are local disk work with
// no caller deadline to inherit, hence the explicit background context.
func (s *Store) exec(query string, args ...any) error {
	assert.Always(query != "", "exec requires a statement")
	assert.Always(s.db != nil, "exec requires an open catalog")
	_, err := s.db.ExecContext(context.Background(), query, args...)
	return err
}
