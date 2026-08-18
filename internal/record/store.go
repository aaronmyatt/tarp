package record

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// textQueueChunks buffers searchable chunks between the cast writers and the
// indexer. At ~4 KiB per chunk this absorbs a few megabytes of burst; beyond
// it, chunks are dropped rather than slowing the recording (see emitText).
const textQueueChunks = 1024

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
  cast_path   TEXT NOT NULL,
  pane_pid    INTEGER NOT NULL DEFAULT 0  -- identifies the pane across daemon restarts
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
	// PID is the pane's process, which is how Adopt recognizes the same pane
	// after a daemon restart.
	PID int
}

// Store owns the data directory: the SQLite catalog plus one append-only
// cast file per live pane (design §6 layout).
//
// Concurrency contract: the pane-lifecycle methods (PaneBorn, Output,
// PaneDied, Checkpoint, PaneUpdated) are called from ONE goroutine — the
// mirror hub (design §4.2, single owner of pane state) — so the writers map
// needs no lock. Read-only queries (Ghosts, Search, DeathSnapshot, Lookup)
// are safe from any goroutine: *sql.DB is a concurrency-safe pool, and this
// one is pinned to a single connection. Close runs after the hub has stopped.
type Store struct {
	db      *sql.DB
	writers map[string]*castWriter
	// text carries searchable chunks from the per-pane cast writers to the
	// single indexer goroutine, which owns every pane_text insert.
	text        chan textChunk
	indexerDone chan struct{}
	dir         string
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
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	s := &Store{
		db:          db,
		writers:     make(map[string]*castWriter),
		text:        make(chan textChunk, textQueueChunks),
		indexerDone: make(chan struct{}),
		dir:         dir,
	}
	go s.runIndexer()
	return s, nil
}

// migrate brings a catalog created by an older tarp up to the current
// schema. This is not optional bookkeeping: `CREATE TABLE IF NOT EXISTS`
// leaves an EXISTING table exactly as it was, so a column added to `schema`
// never reaches a data dir that already has the table — the writes just fail
// at runtime. Every column added after a release needs an entry here.
//
// Additive only: tarp never drops or rewrites a column, so an older tarp can
// still read a newer data dir (it simply ignores what it does not know).
func migrate(db *sql.DB) error {
	assert.Always(db != nil, "migrate requires an open catalog")
	// Added in M4 so a daemon restart can recognize a pane it already knows.
	adds := []struct{ table, column, ddl string }{
		{"panes", "pane_pid", `ALTER TABLE panes ADD COLUMN pane_pid INTEGER NOT NULL DEFAULT 0`},
	}
	for _, add := range adds { // bounded: a fixed list
		present, err := hasColumn(db, add.table, add.column)
		if err != nil {
			return err
		}
		if present {
			continue
		}
		if _, err := db.ExecContext(context.Background(), add.ddl); err != nil {
			return fmt.Errorf("record: migrate %s.%s: %w", add.table, add.column, err)
		}
	}
	return nil
}

// hasColumn reports whether a table already has a column.
// Ref: https://sqlite.org/pragma.html#pragfunc
func hasColumn(db *sql.DB, table, column string) (bool, error) {
	assert.Always(table != "" && column != "", "column check needs a table and column")
	var count int
	row := db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column)
	if err := row.Scan(&count); err != nil {
		return false, fmt.Errorf("record: inspect %s: %w", table, err)
	}
	return count > 0, nil
}

// CloseAbsent buries every pane in a session that the catalog still believes
// is alive but that is NOT in the given live set. It reconciles the catalog
// with reality once, at startup: a daemon that crashed, was killed, or simply
// stopped leaves rows open, and those panes have since died unwatched.
// Without this, `tarp ls` accumulates phantom "live" panes forever.
//
// died_at is now, not a guess at when it really happened: tarp records when
// it noticed, exactly as ordinary death detection does.
func (s *Store) CloseAbsent(session string, liveUUIDs []string) error {
	assert.Always(session != "", "reconciliation needs a session")
	assert.Alwaysf(len(liveUUIDs) <= maxOpenWriters, "live set of %d is implausible", len(liveUUIDs))
	// A NOT IN list needs one placeholder per uuid; the set is the live pane
	// count, which maxOpenWriters already bounds. The two leading args are
	// the timestamp and the session.
	const leadingArgs = 2
	placeholders := make([]string, 0, len(liveUUIDs))
	args := make([]any, 0, len(liveUUIDs)+leadingArgs)
	args = append(args, time.Now().UnixMilli(), session)
	for _, uuid := range liveUUIDs { // bounded (asserted above)
		placeholders = append(placeholders, "?")
		args = append(args, uuid)
	}
	query := `UPDATE panes SET died_at = ? WHERE session = ? AND died_at IS NULL`
	if len(placeholders) > 0 {
		query += ` AND id NOT IN (` + strings.Join(placeholders, ",") + `)`
	}
	if err := s.exec(query, args...); err != nil {
		return fmt.Errorf("record: reconcile live panes: %w", err)
	}
	return nil
}

// Adopt looks for a pane this data dir already knows and still believes is
// alive: same session, same tmux id, same process. That is what a daemon
// restart finds — the pane never died, only tarp looked away — so the pane
// keeps its uuid, its board shape, and one continuous cast instead of
// fragmenting into a new lifetime per daemon run.
//
// Returns the adopted record (Born set to the ORIGINAL birth, so the cast's
// elapsed times stay consistent) and whether anything was found.
func (s *Store) Adopt(session, tmuxID string, pid int) (PaneRecord, bool) {
	assert.Always(session != "", "adoption requires a session")
	assert.Always(tmuxID != "", "adoption requires a tmux id")
	var pane PaneRecord
	var firstSeen int64
	row := s.db.QueryRowContext(context.Background(), `
		SELECT id, COALESCE(command, ''), COALESCE(cwd, ''), first_seen
		FROM panes
		WHERE session = ? AND tmux_id = ? AND pane_pid = ? AND died_at IS NULL
		ORDER BY first_seen DESC LIMIT 1`, session, tmuxID, pid)
	if err := row.Scan(&pane.UUID, &pane.Command, &pane.CWD, &firstSeen); err != nil {
		return PaneRecord{}, false // no row, or the catalog is unreadable: start fresh
	}
	pane.Session, pane.TmuxID, pane.Born = session, tmuxID, time.UnixMilli(firstSeen)
	assert.Always(pane.UUID != "", "adopted pane must carry its uuid")
	return pane, true
}

// Resume reopens an adopted pane's cast for appending and re-registers it as
// a live writer. The cast is append-only NDJSON, so continuing it is just
// more appends — and rule 4 still holds: one writer at any instant, handed
// from the previous daemon run to this one.
func (s *Store) Resume(pane PaneRecord) error {
	assert.Always(pane.UUID != "", "resume requires a uuid")
	assert.Alwaysf(s.writers[pane.UUID] == nil, "pane %s is already open", pane.UUID)
	assert.Alwaysf(len(s.writers) < maxOpenWriters, "writer table full: %d", len(s.writers))

	castPath := filepath.Join(s.dir, "casts", pane.UUID+".cast")
	writer, err := resumeCastWriter(castPath, pane.UUID, pane.Born, s.text)
	if err != nil {
		return err
	}
	s.writers[pane.UUID] = writer
	if err := s.exec(`INSERT INTO events (pane_id, ts, kind) VALUES (?, ?, 'adopted')`,
		pane.UUID, time.Now().UnixMilli()); err != nil {
		return fmt.Errorf("record: insert adopted event: %w", err)
	}
	return nil
}

// PaneBorn opens the pane's cast and writes its catalog row. Idempotence is
// the caller's job; a duplicate UUID fails loudly (O_EXCL + primary key).
func (s *Store) PaneBorn(pane PaneRecord) error {
	assert.Always(pane.UUID != "", "pane record requires a uuid")
	assert.Always(pane.TmuxID != "", "pane record requires a tmux id")
	assert.Alwaysf(len(s.writers) < maxOpenWriters, "writer table full: %d", len(s.writers))

	castPath := filepath.Join("casts", pane.UUID+".cast")
	writer, err := newCastWriter(
		filepath.Join(s.dir, castPath), pane.UUID, pane.Width, pane.Height, pane.Born, s.text,
	)
	if err != nil {
		return err
	}
	err = s.exec(
		`INSERT INTO panes (id, tmux_id, session, cwd, command, first_seen, cast_path, pane_pid)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		pane.UUID, pane.TmuxID, pane.Session, pane.CWD, pane.Command,
		pane.Born.UnixMilli(), castPath, pane.PID,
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
// rows open — a daemon stopping is not a pane dying), drains the search
// indexer, then closes the catalog. Shutdown order: design §10 rule 5 —
// drain recorder, fsync casts, finalize the db, in that order.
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
	// Every writer has flushed its final chunk by now, so no send can race
	// this close; the indexer drains what is queued and then exits.
	close(s.text)
	<-s.indexerDone
	if err := s.db.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// runIndexer owns every pane_text insert. A store-lifetime loop (Power of Ten
// rule 2's sanctioned exception) ending when Close closes the channel.
func (s *Store) runIndexer() {
	assert.Always(s.text != nil, "indexer requires its channel")
	for chunk := range s.text {
		insert := `INSERT INTO pane_text (text, pane_id, t_start, t_end) VALUES (?, ?, ?, ?)`
		// A failed index insert costs searchability, never a recorded byte;
		// the index is rebuildable from the casts.
		_ = s.exec(insert, chunk.text, chunk.paneUUID, chunk.tStart, chunk.tEnd)
	}
	close(s.indexerDone)
}

// exec runs one catalog statement on behalf of the pane lifecycle. Those
// writes are local disk work with no caller deadline to inherit, hence the
// explicit background context.
func (s *Store) exec(query string, args ...any) error {
	return s.execCtx(context.Background(), query, args...)
}

// execCtx is exec for callers that DO have a deadline to honor — the CLI
// commands, which a human can Ctrl-C.
func (s *Store) execCtx(ctx context.Context, query string, args ...any) error {
	assert.Always(query != "", "exec requires a statement")
	assert.Always(s.db != nil, "exec requires an open catalog")
	_, err := s.db.ExecContext(ctx, query, args...)
	return err
}
