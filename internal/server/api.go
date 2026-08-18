package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"

	"github.com/aaronmyatt/tarp/internal/assert"
	"github.com/aaronmyatt/tarp/internal/board"
	"github.com/aaronmyatt/tarp/internal/mirror"
	"github.com/aaronmyatt/tarp/internal/record"
)

const (
	// defaultSearchLimit is how many hits /api/search returns unless asked
	// for fewer.
	defaultSearchLimit = 50
	// maxSearchLimit caps what a caller may ask for.
	maxSearchLimit = 200
	// maxScenePutBytes bounds an autosave body. The board slice enforces its
	// own limit too; this one stops a huge body being read at all.
	maxScenePutBytes = 32 << 20
)

// SearchSource is the search half of the catalog. *record.Store implements it.
type SearchSource interface {
	Search(ctx context.Context, query string, limit int) ([]record.SearchHit, error)
	Lookup(ctx context.Context, prefix string) (record.PaneDetail, error)
	CastPath(detail record.PaneDetail) string
}

// BoardSource persists Excalidraw scenes. *board.Store implements it.
type BoardSource interface {
	Load(session string) ([]byte, error)
	Save(session string, scene []byte) error
}

// SearchHit is one match in the /api/search reply.
type SearchHit struct {
	UUID    string  `json:"uuid"`
	ID      string  `json:"id"`
	Session string  `json:"session"`
	Command string  `json:"command,omitempty"`
	Snippet string  `json:"snippet"`
	TStart  float64 `json:"t_start"`
	TEnd    float64 `json:"t_end"`
	WallMS  int64   `json:"wall_ms"`
	Alive   bool    `json:"alive"`
}

// handleSearch runs a full-text query across every recorded pane.
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	assert.Always(s.search != nil, "handleSearch requires a search source")
	query := r.URL.Query().Get("q")
	if query == "" {
		http.Error(w, "missing q parameter", http.StatusBadRequest)
		return
	}
	limit := defaultSearchLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 || parsed > maxSearchLimit {
			http.Error(w, "limit must be 1.."+strconv.Itoa(maxSearchLimit), http.StatusBadRequest)
			return
		}
		limit = parsed
	}
	found, err := s.search.Search(r.Context(), query, limit)
	if err != nil {
		http.Error(w, "search: "+err.Error(), http.StatusInternalServerError)
		return
	}
	hits := make([]SearchHit, 0, len(found))
	for _, h := range found { // bounded by the catalog's own hit cap
		hits = append(hits, SearchHit{
			UUID: h.PaneUUID, ID: h.TmuxID, Session: h.Session, Command: h.Command,
			Snippet: h.Snippet, TStart: h.TStart, TEnd: h.TEnd, WallMS: h.WallMS, Alive: h.Alive,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(hits); err != nil {
		return // client went away mid-write
	}
}

// handleCast streams a pane's asciicast file — what the ghost scrubber
// replays, and the same bytes `asciinema play` reads (design §4.3).
func (s *Server) handleCast(w http.ResponseWriter, r *http.Request) {
	assert.Always(s.search != nil, "handleCast requires a catalog")
	uuid := r.PathValue("uuid")
	if !validUUID(uuid) {
		http.Error(w, "invalid pane uuid", http.StatusBadRequest)
		return
	}
	detail, err := s.search.Lookup(r.Context(), uuid)
	if errors.Is(err, record.ErrNoPane) {
		http.Error(w, "no such pane", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "lookup: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// The catalog owns the path; it is never taken from the request.
	//nolint:gosec // G304: path comes from the catalog row, not from user input
	f, err := os.Open(s.search.CastPath(detail))
	if err != nil {
		// A gc'd cast is a normal state, not a server fault (design §4.3).
		http.Error(w, "cast is no longer on disk", http.StatusGone)
		return
	}
	defer f.Close() //nolint:errcheck // read-only close

	// NDJSON: one JSON header line then one line per event.
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = io.Copy(w, f) // best effort; a truncated stream is the client's problem
}

// handlePaneText serves a live pane's current screen as plain text.
//
// The board's PNG export needs a pane's content even when the browser has no
// terminal mounted for it — Excalidraw only mounts embeddables that pass
// validation and survive viewport culling, so anything scrolled out of view
// would otherwise export as an empty box. The daemon always knows.
func (s *Server) handlePaneText(w http.ResponseWriter, r *http.Request) {
	assert.Always(s.source != nil, "handlePaneText requires a pane source")
	if !validPanePathID(r.PathValue("id")) {
		http.Error(w, "invalid pane id", http.StatusBadRequest)
		return
	}
	screen, err := s.source.Capture(r.Context(), "%"+r.PathValue("id"))
	if err != nil {
		http.Error(w, "capture: "+err.Error(), http.StatusBadGateway)
		return
	}
	writePlainText(w, screen)
}

// handleGhostText is the same for a dead pane, read from its death snapshot.
func (s *Server) handleGhostText(w http.ResponseWriter, r *http.Request) {
	assert.Always(s.ghosts != nil, "handleGhostText requires a ghost source")
	uuid := r.PathValue("uuid")
	if !validUUID(uuid) {
		http.Error(w, "invalid ghost uuid", http.StatusBadRequest)
		return
	}
	snapshot, err := s.ghosts.DeathSnapshot(r.Context(), uuid)
	if errors.Is(err, record.ErrNoGhost) {
		http.Error(w, "no such ghost", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "snapshot: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writePlainText(w, snapshot)
}

// handlePaneKill closes a pane in tmux at the board's request — deleting a
// pane's shape on the canvas closes the pane behind it.
//
// POST, not GET: this destroys a running process, so it must never be
// reachable by a prefetch, a stray link, or a refresh. The pane id arrives
// from a browser, so it is checked for shape AND then confirmed against the
// mirror's registry: tarp will only kill a pane it is actually mirroring.
func (s *Server) handlePaneKill(w http.ResponseWriter, r *http.Request) {
	assert.Always(s.source != nil, "handlePaneKill requires a pane source")
	if !validPanePathID(r.PathValue("id")) {
		http.Error(w, "invalid pane id", http.StatusBadRequest)
		return
	}
	paneID := "%" + r.PathValue("id")
	metas, err := s.source.Panes(r.Context())
	if err != nil {
		http.Error(w, "panes: "+err.Error(), http.StatusBadGateway)
		return
	}
	if !mirrorsPane(metas, paneID) {
		// Already dead, or never ours. Either way there is nothing to kill,
		// and the board's shape is right to be gone.
		http.Error(w, "no such live pane", http.StatusNotFound)
		return
	}
	if err := s.source.Kill(r.Context(), paneID); err != nil {
		http.Error(w, "kill-pane: "+err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// mirrorsPane reports whether the mirror's registry holds this pane.
func mirrorsPane(metas []mirror.PaneMeta, paneID string) bool {
	assert.Always(paneID != "", "pane lookup requires an id")
	for _, meta := range metas { // bounded by the mirror's registry cap
		if meta.TmuxID == paneID {
			return true
		}
	}
	return false
}

// writePlainText strips terminal escapes and serves what is left. The same
// reduction the search index and `tarp bake` use, so an exported board reads
// exactly like a baked ghost.
func writePlainText(w http.ResponseWriter, ansi []byte) {
	assert.Always(w != nil, "writePlainText requires a response writer")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	//nolint:gosec // G705: tarp's own pane text, served as text/plain with nosniff, never rendered as HTML
	_, _ = io.WriteString(w, record.PlainText(ansi)) // best effort; rule 7 discard
}

// handleBoardGet returns a session's saved scene.
func (s *Server) handleBoardGet(w http.ResponseWriter, r *http.Request) {
	assert.Always(s.board != nil, "handleBoardGet requires a board source")
	session := r.PathValue("session")
	scene, err := s.board.Load(session)
	switch {
	case errors.Is(err, board.ErrNoBoard):
		// No board yet is not an error: the UI starts from an empty canvas.
		http.Error(w, "no board for session", http.StatusNotFound)
		return
	case errors.Is(err, board.ErrBadSession):
		http.Error(w, "invalid session name", http.StatusBadRequest)
		return
	case err != nil:
		http.Error(w, "board: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	//nolint:gosec // G705: scene JSON from tarp's own boards dir, served as JSON, never rendered as HTML
	_, _ = w.Write(scene) // best effort; rule 7 explicit discard
}

// handleBoardPut stores a session's scene (the UI's debounced autosave).
func (s *Server) handleBoardPut(w http.ResponseWriter, r *http.Request) {
	assert.Always(s.board != nil, "handleBoardPut requires a board source")
	session := r.PathValue("session")
	// MaxBytesReader caps the body before it is buffered.
	// Ref: https://pkg.go.dev/net/http#MaxBytesReader
	scene, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxScenePutBytes))
	if err != nil {
		http.Error(w, "read scene: "+err.Error(), http.StatusBadRequest)
		return
	}
	err = s.board.Save(session, scene)
	switch {
	case errors.Is(err, board.ErrBadScene), errors.Is(err, board.ErrBadSession):
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	case err != nil:
		http.Error(w, "board: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
