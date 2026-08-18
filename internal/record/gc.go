package record

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/aaronmyatt/tarp/internal/assert"
)

// GCStats reports what a gc run did (or, in dry-run mode, would do).
type GCStats struct {
	CastsRemoved int
	BytesFreed   int64
	RowsPurged   int
	Examined     int
}

// GC compacts recordings of panes that died before olderThan (design §4.3
// retention). Two modes, and nothing is ever implicit:
//
//   - default: delete the cast file and the pane's search-index rows, keeping
//     the catalog row and its death snapshot — the ghost still renders and
//     still says what it was, it just can no longer be replayed byte-for-byte.
//   - purge: delete those rows too, so the pane is forgotten entirely.
//
// Living panes are never touched, whatever their age.
func (s *Store) GC(ctx context.Context, olderThan time.Time, purge, dryRun bool) (GCStats, error) {
	assert.Always(ctx != nil, "GC requires a context")
	assert.Always(s.db != nil, "GC requires an open catalog")
	cutoff := olderThan.UnixMilli()

	candidates, err := s.gcCandidates(ctx, cutoff)
	if err != nil {
		return GCStats{}, err
	}
	stats := GCStats{Examined: len(candidates)}
	assert.Alwaysf(len(candidates) <= maxGhostRows, "gc found %d candidates", len(candidates))
	for _, pane := range candidates { // bounded by maxGhostRows (asserted)
		freed, removed := s.gcOneCast(pane, dryRun)
		stats.BytesFreed += freed
		if removed {
			stats.CastsRemoved++
		}
		purged, err := s.gcRows(ctx, pane.UUID, purge, dryRun)
		if err != nil {
			return stats, err
		}
		stats.RowsPurged += purged
	}
	assert.Always(stats.CastsRemoved <= stats.Examined, "cannot remove more casts than examined")
	return stats, nil
}

// gcCandidates lists dead panes older than the cutoff.
func (s *Store) gcCandidates(ctx context.Context, cutoff int64) ([]PaneDetail, error) {
	assert.Always(cutoff > 0, "gc cutoff must be a real timestamp")
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, tmux_id, session, COALESCE(command, ''), COALESCE(cwd, ''),
		       cast_path, first_seen, died_at
		FROM panes WHERE died_at IS NOT NULL AND died_at < ? ORDER BY died_at LIMIT ?`,
		cutoff, maxGhostRows)
	if err != nil {
		return nil, fmt.Errorf("record: gc query: %w", err)
	}
	defer rows.Close() //nolint:errcheck // read-only close; rows.Err checked below

	panes := make([]PaneDetail, 0, ghostsPrealloc)
	for range maxGhostRows { // bounded by the query's LIMIT
		if !rows.Next() {
			break
		}
		var p PaneDetail
		err := rows.Scan(&p.UUID, &p.TmuxID, &p.Session, &p.Command, &p.CWD,
			&p.CastPath, &p.FirstSeen, &p.DiedAt)
		if err != nil {
			return nil, fmt.Errorf("record: gc scan: %w", err)
		}
		panes = append(panes, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("record: gc iterate: %w", err)
	}
	return panes, nil
}

// gcOneCast removes a pane's cast file, reporting bytes freed. An already
// missing file is not an error: a previous gc run, or a human with rm, got
// there first.
func (s *Store) gcOneCast(pane PaneDetail, dryRun bool) (int64, bool) {
	assert.Always(pane.UUID != "", "gc candidate needs a uuid")
	path := s.CastPath(pane)
	info, err := os.Stat(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return 0, false
		}
		return 0, false
	}
	if dryRun {
		return info.Size(), true
	}
	if err := os.Remove(path); err != nil {
		return 0, false
	}
	return info.Size(), true
}

// gcRows drops a pane's derived data — always its search-index rows, and in
// purge mode its catalog row, lifecycle events, and snapshots too.
func (s *Store) gcRows(ctx context.Context, uuid string, purge, dryRun bool) (int, error) {
	assert.Always(uuid != "", "gc rows require a uuid")
	assert.Always(ctx != nil, "gc rows require a context")
	if dryRun {
		return 0, nil
	}
	// The index is derived from casts, so it goes whenever the cast does.
	if err := s.execCtx(ctx, `DELETE FROM pane_text WHERE pane_id = ?`, uuid); err != nil {
		return 0, fmt.Errorf("record: gc index: %w", err)
	}
	if !purge {
		return 0, nil
	}
	for _, stmt := range []string{
		`DELETE FROM snapshots WHERE pane_id = ?`,
		`DELETE FROM events WHERE pane_id = ?`,
		`DELETE FROM panes WHERE id = ?`,
	} { // bounded: fixed list
		if err := s.execCtx(ctx, stmt, uuid); err != nil {
			return 0, fmt.Errorf("record: gc purge: %w", err)
		}
	}
	return 1, nil
}
