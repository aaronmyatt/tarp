package record

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/aaronmyatt/tarp/internal/assert"
)

const (
	// maxGhostRows bounds a ghosts listing; gc (M4) is the real cap on
	// catalog growth, this bounds one query's walk (Power of Ten rule 2).
	maxGhostRows = 10000
	// maxSnapshotBytes bounds one assembled death snapshot (checkpoint blob
	// plus cast tail). A screen + scrollback beyond this is a broken invariant.
	maxSnapshotBytes = 64 << 20
	// msPerSecond converts catalog unix-ms timestamps to cast elapsed seconds.
	msPerSecond = 1000
	// ghostsPrealloc sizes the listing slice for a typical session's dead
	// panes; it grows if a long-lived data dir holds more.
	ghostsPrealloc = 16
)

// ErrNoGhost is returned when a uuid has no dead pane in the catalog.
var ErrNoGhost = errors.New("record: no such ghost")

// GhostInfo is one dead pane in the catalog (design §5: a ghost is a pane
// whose shape outlives its process).
type GhostInfo struct {
	UUID      string
	TmuxID    string
	Session   string
	Command   string
	CWD       string
	FirstSeen int64 // unix ms
	DiedAt    int64 // unix ms
}

// Checkpoint stores a fresh undertaker-mode capture (design §4.2), replacing
// the pane's previous live checkpoint — only the freshest matters for the
// death snapshot, and keeping one bounds storage between gc runs.
// Hub-goroutine only, like the other pane-lifecycle methods.
func (s *Store) Checkpoint(uuid string, t time.Time, ansi []byte) error {
	assert.Always(uuid != "", "checkpoint requires a pane uuid")
	assert.Alwaysf(len(ansi) <= maxSnapshotBytes, "checkpoint of %d bytes exceeds bound", len(ansi))
	if len(ansi) == 0 {
		return nil // an empty screen is not worth a row
	}
	if err := s.exec(`DELETE FROM snapshots WHERE pane_id = ? AND is_death = 0`, uuid); err != nil {
		return fmt.Errorf("record: prune checkpoints: %w", err)
	}
	insert := `INSERT INTO snapshots (pane_id, ts, ansi, is_death) VALUES (?, ?, ?, 0)`
	if err := s.exec(insert, uuid, t.UnixMilli(), ansi); err != nil {
		return fmt.Errorf("record: insert checkpoint: %w", err)
	}
	return nil
}

// PaneUpdated refreshes a live pane's mutable metadata so its eventual ghost
// carries what the pane was last doing, not what it happened to be running
// the instant tmux first revealed it (a pane scanned mid-fork reports the
// forking process). Hub-goroutine only, like the other lifecycle methods.
func (s *Store) PaneUpdated(uuid, command, cwd string) error {
	assert.Always(uuid != "", "update requires a pane uuid")
	assert.Always(s.db != nil, "update requires an open catalog")
	if err := s.exec(`UPDATE panes SET command = ?, cwd = ? WHERE id = ?`, command, cwd, uuid); err != nil {
		return fmt.Errorf("record: update pane: %w", err)
	}
	return nil
}

// Ghosts lists dead panes, freshest death first. Safe from any goroutine:
// it only touches the database, which serializes its single connection.
func (s *Store) Ghosts(ctx context.Context) ([]GhostInfo, error) {
	assert.Always(ctx != nil, "Ghosts requires a context")
	assert.Always(s.db != nil, "Ghosts requires an open catalog")
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, tmux_id, session, COALESCE(command, ''), COALESCE(cwd, ''), first_seen, died_at
		FROM panes WHERE died_at IS NOT NULL ORDER BY died_at DESC LIMIT ?`, maxGhostRows)
	if err != nil {
		return nil, fmt.Errorf("record: query ghosts: %w", err)
	}
	defer rows.Close() //nolint:errcheck // read-only close; rows.Err is checked below

	ghosts := make([]GhostInfo, 0, ghostsPrealloc)
	for range maxGhostRows { // bounded by the query's LIMIT anyway (rule 2)
		if !rows.Next() {
			break
		}
		var g GhostInfo
		if err := rows.Scan(&g.UUID, &g.TmuxID, &g.Session, &g.Command, &g.CWD, &g.FirstSeen, &g.DiedAt); err != nil {
			return nil, fmt.Errorf("record: scan ghost: %w", err)
		}
		ghosts = append(ghosts, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("record: iterate ghosts: %w", err)
	}
	return ghosts, nil
}

// DeathSnapshot assembles a ghost's final screen: the freshest checkpoint
// plus the cast tail recorded after it (design §4.2). A ghost that died
// before its first checkpoint gets its whole cast replayed instead — slower
// to render, never blank. Safe from any goroutine.
func (s *Store) DeathSnapshot(ctx context.Context, uuid string) ([]byte, error) {
	assert.Always(ctx != nil, "DeathSnapshot requires a context")
	assert.Always(uuid != "", "DeathSnapshot requires a uuid")

	var firstSeen int64
	var castPath string
	row := s.db.QueryRowContext(ctx,
		`SELECT first_seen, cast_path FROM panes WHERE id = ? AND died_at IS NOT NULL`, uuid)
	if err := row.Scan(&firstSeen, &castPath); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNoGhost
		}
		return nil, fmt.Errorf("record: look up ghost: %w", err)
	}

	var ansi []byte
	var snapTS int64
	snapRow := s.db.QueryRowContext(ctx,
		`SELECT ansi, ts FROM snapshots WHERE pane_id = ? ORDER BY ts DESC LIMIT 1`, uuid)
	if err := snapRow.Scan(&ansi, &snapTS); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("record: look up snapshot: %w", err)
		}
		ansi, snapTS = nil, firstSeen // no checkpoint: replay the whole cast
	}

	out := append(make([]byte, 0, len(ansi)), ansi...)
	out = appendCastTail(out, filepath.Join(s.dir, castPath), float64(snapTS-firstSeen)/msPerSecond)
	assert.Alwaysf(len(out) <= maxSnapshotBytes, "death snapshot of %d bytes exceeds bound", len(out))
	return out, nil
}

// appendCastTail appends cast events recorded after cutoffSeconds. A missing
// or corrupt cast degrades to the checkpoint alone — a dimmer ghost, not an
// error page.
func appendCastTail(out []byte, castPath string, cutoffSeconds float64) []byte {
	assert.Always(castPath != "", "cast tail requires a path")
	assert.Always(cutoffSeconds >= 0, "cutoff precedes the pane's birth")
	cast, err := ReadCast(castPath)
	if err != nil {
		return out
	}
	for _, ev := range cast.Events { // bounded by ReadCast's maxCastEvents
		if ev.Elapsed > cutoffSeconds {
			out = append(out, ev.Data...)
		}
	}
	return out
}
