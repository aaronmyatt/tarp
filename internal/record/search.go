package record

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/aaronmyatt/tarp/internal/assert"
)

const (
	// maxSearchHits bounds one search; grep prints the best matches, not
	// every match in a lifetime of terminals.
	maxSearchHits = 200
	// maxQueryBytes bounds a search query.
	maxQueryBytes = 1024
	// uuidPrefixMin is the shortest pane-id prefix the CLI will resolve; any
	// shorter and "unique prefix" stops being a meaningful claim.
	uuidPrefixMin = 4
)

// ErrAmbiguousPane means a uuid prefix matched more than one pane.
var ErrAmbiguousPane = errors.New("record: ambiguous pane prefix")

// ErrNoPane means a uuid or prefix matched nothing.
var ErrNoPane = errors.New("record: no such pane")

// SearchHit is one FTS match, located in both wall-clock and cast time.
type SearchHit struct {
	PaneUUID string
	TmuxID   string
	Session  string
	Command  string
	Snippet  string
	// TStart/TEnd bound the match within the cast, in elapsed seconds — what
	// `tarp replay` needs to jump straight to the moment.
	TStart float64
	TEnd   float64
	// WallMS is when the match was recorded, unix ms.
	WallMS int64
	Alive  bool
}

// PaneDetail is one pane's catalog row, live or dead.
type PaneDetail struct {
	UUID      string
	TmuxID    string
	Session   string
	Command   string
	CWD       string
	CastPath  string
	FirstSeen int64
	DiedAt    int64 // 0 while alive
}

// Search runs an FTS5 query over every pane's recorded text (design §4.3's
// sleeper feature: `tarp grep ECONNRESET` across every terminal you have
// ever run). Safe from any goroutine.
func (s *Store) Search(ctx context.Context, query string, limit int) ([]SearchHit, error) {
	assert.Always(ctx != nil, "Search requires a context")
	assert.Always(s.db != nil, "Search requires an open catalog")
	if query == "" || len(query) > maxQueryBytes {
		return nil, fmt.Errorf("record: query must be 1..%d bytes", maxQueryBytes)
	}
	if limit <= 0 || limit > maxSearchHits {
		limit = maxSearchHits
	}
	// snippet() marks the match and elides around it; rank orders by
	// relevance. Ref: https://sqlite.org/fts5.html#the_snippet_function
	rows, err := s.db.QueryContext(ctx, `
		SELECT pt.pane_id, pt.t_start, pt.t_end, snippet(pane_text, 0, '', '', '…', 12),
		       p.tmux_id, p.session, COALESCE(p.command, ''), p.first_seen, p.died_at IS NULL
		FROM pane_text pt JOIN panes p ON p.id = pt.pane_id
		WHERE pane_text MATCH ? ORDER BY rank LIMIT ?`, ftsPhrase(query), limit)
	if err != nil {
		return nil, fmt.Errorf("record: search: %w", err)
	}
	defer rows.Close() //nolint:errcheck // read-only close; rows.Err checked below
	return scanHits(rows, limit)
}

// scanHits materializes search rows.
func scanHits(rows *sql.Rows, limit int) ([]SearchHit, error) {
	assert.Always(rows != nil, "scanHits requires rows")
	assert.Alwaysf(limit > 0 && limit <= maxSearchHits, "limit out of range: %d", limit)
	hits := make([]SearchHit, 0, limit)
	for range limit { // bounded by the query's own LIMIT
		if !rows.Next() {
			break
		}
		var h SearchHit
		var firstSeen int64
		err := rows.Scan(&h.PaneUUID, &h.TStart, &h.TEnd, &h.Snippet,
			&h.TmuxID, &h.Session, &h.Command, &firstSeen, &h.Alive)
		if err != nil {
			return nil, fmt.Errorf("record: scan hit: %w", err)
		}
		h.WallMS = firstSeen + int64(h.TStart*msPerSecond)
		h.Snippet = collapseWhitespace(h.Snippet)
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("record: iterate hits: %w", err)
	}
	return hits, nil
}

// ftsPhrase wraps a user query as a single FTS5 phrase. Quoting makes the
// whole query literal text, so a stray '*', '-', or 'OR' is searched for
// rather than reinterpreted as query syntax (or rejected as a syntax error).
// Ref: https://sqlite.org/fts5.html#fts5_strings
func ftsPhrase(query string) string {
	assert.Always(query != "", "phrase requires a query")
	return `"` + strings.ReplaceAll(query, `"`, `""`) + `"`
}

// collapseWhitespace squeezes runs of whitespace into single spaces so a
// snippet prints on one terminal line.
func collapseWhitespace(s string) string {
	out := make([]byte, 0, len(s))
	space := false
	for i := range len(s) { // bounded by len(s)
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			space = true
			continue
		}
		if space && len(out) > 0 {
			out = append(out, ' ')
		}
		space = false
		out = append(out, c)
	}
	return string(out)
}

// Lookup resolves a full uuid or an unambiguous prefix to one pane — the
// convenience that makes `tarp replay 3b86c88a` work. Safe from any
// goroutine.
func (s *Store) Lookup(ctx context.Context, prefix string) (PaneDetail, error) {
	assert.Always(ctx != nil, "Lookup requires a context")
	if len(prefix) < uuidPrefixMin || len(prefix) > len(uuidShapeLen) {
		return PaneDetail{}, fmt.Errorf("%w: %q", ErrNoPane, prefix)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, tmux_id, session, COALESCE(command, ''), COALESCE(cwd, ''),
		       cast_path, first_seen, COALESCE(died_at, 0)
		FROM panes WHERE id LIKE ? ESCAPE '\' ORDER BY first_seen LIMIT 2`, escapeLike(prefix)+"%")
	if err != nil {
		return PaneDetail{}, fmt.Errorf("record: lookup pane: %w", err)
	}
	defer rows.Close() //nolint:errcheck // read-only close; rows.Err checked below

	var found []PaneDetail
	for range 2 { // LIMIT 2: one match resolves, two means ambiguous
		if !rows.Next() {
			break
		}
		var p PaneDetail
		err := rows.Scan(&p.UUID, &p.TmuxID, &p.Session, &p.Command, &p.CWD,
			&p.CastPath, &p.FirstSeen, &p.DiedAt)
		if err != nil {
			return PaneDetail{}, fmt.Errorf("record: scan pane: %w", err)
		}
		found = append(found, p)
	}
	if err := rows.Err(); err != nil {
		return PaneDetail{}, fmt.Errorf("record: iterate panes: %w", err)
	}
	switch len(found) {
	case 0:
		return PaneDetail{}, fmt.Errorf("%w: %q", ErrNoPane, prefix)
	case 1:
		return found[0], nil
	default:
		return PaneDetail{}, fmt.Errorf("%w: %q", ErrAmbiguousPane, prefix)
	}
}

// uuidShapeLen is a canonical uuid, used only for its length.
const uuidShapeLen = "00000000-0000-0000-0000-000000000000"

// escapeLike neutralizes LIKE's wildcards so a prefix is matched literally.
func escapeLike(s string) string {
	out := make([]byte, 0, len(s))
	for i := range len(s) { // bounded by len(s)
		c := s[i]
		if c == '%' || c == '_' || c == '\\' {
			out = append(out, '\\')
		}
		out = append(out, c)
	}
	return string(out)
}

// CastPath returns the absolute path of a pane's cast file, which is where
// the CLI (`tarp replay`, asciinema) reads history from (design §6).
func (s *Store) CastPath(detail PaneDetail) string {
	assert.Always(detail.CastPath != "", "pane detail carries its cast path")
	assert.Always(s.dir != "", "store knows its data dir")
	return filepath.Join(s.dir, detail.CastPath)
}

// Panes lists every pane in the catalog, newest first — the data behind
// `tarp ls`. Safe from any goroutine.
func (s *Store) Panes(ctx context.Context) ([]PaneDetail, error) {
	assert.Always(ctx != nil, "Panes requires a context")
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, tmux_id, session, COALESCE(command, ''), COALESCE(cwd, ''),
		       cast_path, first_seen, COALESCE(died_at, 0)
		FROM panes ORDER BY first_seen DESC LIMIT ?`, maxGhostRows)
	if err != nil {
		return nil, fmt.Errorf("record: list panes: %w", err)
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
			return nil, fmt.Errorf("record: scan pane: %w", err)
		}
		panes = append(panes, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("record: iterate panes: %w", err)
	}
	return panes, nil
}
