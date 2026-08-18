package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/aaronmyatt/tarp/internal/assert"
	"github.com/aaronmyatt/tarp/internal/mirror"
	"github.com/aaronmyatt/tarp/internal/record"
)

const (
	// DefaultAddr is the daemon's address (design §4.4): loopback IS the
	// security model — this socket types into your shells.
	DefaultAddr = "127.0.0.1:7170"
	// readHeaderTimeout guards against slow-header (slowloris) connections.
	readHeaderTimeout = 10 * time.Second
	// shutdownTimeout bounds graceful HTTP shutdown.
	shutdownTimeout = 5 * time.Second
	// sendKeysTimeout bounds one keystroke batch's trip through the mux.
	sendKeysTimeout = 5 * time.Second
	// maxKeystrokeBytes bounds one WS keystroke message; a human (or a paste)
	// never legitimately exceeds this in one frame.
	maxKeystrokeBytes = 8 << 10
)

// Source is the mirror-shaped dependency the server draws panes from — an
// interface so tests can fake the whole tmux stack. *mirror.Mirror
// implements it.
type Source interface {
	Panes(ctx context.Context) ([]mirror.PaneMeta, error)
	Subscribe(paneID string) (*mirror.Subscription, bool)
	Unsubscribe(sub *mirror.Subscription)
	SendKeys(ctx context.Context, paneID string, data []byte) error
	Capture(ctx context.Context, paneID string) ([]byte, error)
	// Kill closes a pane in tmux — the board's only destructive power over
	// process truth, and the reason the UI confirms before using it.
	Kill(ctx context.Context, paneID string) error
	// Session names the mirrored tmux session, which is also the board's
	// identity on disk (design §4.5: one board per session).
	Session() string
}

// GhostSource is the catalog-shaped dependency for dead panes (design §5).
// *record.Store implements it; both methods are safe from handler goroutines.
type GhostSource interface {
	Ghosts(ctx context.Context) ([]record.GhostInfo, error)
	DeathSnapshot(ctx context.Context, uuid string) ([]byte, error)
}

// GhostInfo is one dead pane in the /api/ghosts reply.
type GhostInfo struct {
	UUID      string `json:"uuid"`
	ID        string `json:"id"` // tmux id at time of death; may be reused by tmux
	Session   string `json:"session"`
	Command   string `json:"command,omitempty"`
	CWD       string `json:"cwd,omitempty"`
	FirstSeen int64  `json:"first_seen"` // unix ms
	DiedAt    int64  `json:"died_at"`    // unix ms
}

// PaneInfo is one live pane in the /api/panes reply (snake_case JSON is the
// jq-facing convention, as with doctor).
type PaneInfo struct {
	ID      string `json:"id"`
	UUID    string `json:"uuid"`
	Command string `json:"command,omitempty"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
}

// Deps are the slices the daemon serves from: the live mirror, plus the
// catalog and board stores. Grouped in a struct so adding a capability does
// not churn every call site.
type Deps struct {
	Panes  Source
	Ghosts GhostSource
	Search SearchSource
	Board  BoardSource
	UI     fs.FS
}

// Server is the HTTP+WS daemon face of one mirrored session (design §4.4).
type Server struct {
	source   Source
	ghosts   GhostSource
	search   SearchSource
	board    BoardSource
	listener net.Listener
	handler  http.Handler
}

// New builds the server over a running mirror and the on-disk stores.
func New(deps Deps) *Server {
	assert.Always(deps.Panes != nil, "server requires a pane source")
	assert.Always(deps.Ghosts != nil, "server requires a ghost source")
	assert.Always(deps.Search != nil, "server requires a search source")
	assert.Always(deps.Board != nil, "server requires a board source")
	assert.Always(deps.UI != nil, "server requires a UI filesystem")

	s := &Server{source: deps.Panes, ghosts: deps.Ghosts, search: deps.Search, board: deps.Board}
	// Method-qualified patterns: https://pkg.go.dev/net/http#ServeMux
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/session", s.handleSession)
	mux.HandleFunc("GET /api/panes", s.handlePanes)
	mux.HandleFunc("GET /api/ghosts", s.handleGhosts)
	mux.HandleFunc("GET /api/ghost/{uuid}/snapshot", s.handleGhostSnapshot)
	mux.HandleFunc("GET /api/ghost/{uuid}/text", s.handleGhostText)
	mux.HandleFunc("GET /api/pane/{id}/text", s.handlePaneText)
	mux.HandleFunc("POST /api/pane/{id}/kill", s.handlePaneKill)
	mux.HandleFunc("GET /api/search", s.handleSearch)
	mux.HandleFunc("GET /api/cast/{uuid}", s.handleCast)
	mux.HandleFunc("GET /api/board/{session}", s.handleBoardGet)
	mux.HandleFunc("PUT /api/board/{session}", s.handleBoardPut)
	mux.HandleFunc("GET /ws/pane/{id}", s.handlePaneWS)
	mux.Handle("GET /", http.FileServerFS(deps.UI))
	s.handler = mux
	return s
}

// Listen binds the address after enforcing loopback (design §4.4: a --bind
// escape hatch may come later; it will not come quietly).
func (s *Server) Listen(addr string) error {
	assert.Always(addr != "", "listen address must be non-empty")
	if err := validateLoopback(addr); err != nil {
		return err
	}
	// ListenConfig.Listen: the ctx only scopes address resolution.
	// Ref: https://pkg.go.dev/net#ListenConfig.Listen
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		return fmt.Errorf("server: listen %s: %w", addr, err)
	}
	s.listener = listener
	assert.Always(s.listener.Addr() != nil, "listener must report its address")
	return nil
}

// Addr reports the bound address (useful with a ":0" test listener).
func (s *Server) Addr() string {
	assert.Always(s.listener != nil, "Addr requires a successful Listen")
	return s.listener.Addr().String()
}

// Serve runs until ctx is canceled (graceful shutdown) or the listener dies.
func (s *Server) Serve(ctx context.Context) error {
	assert.Always(s.listener != nil, "Serve requires a successful Listen")
	assert.Always(s.handler != nil, "Serve requires routes")

	httpServer := &http.Server{Handler: s.handler, ReadHeaderTimeout: readHeaderTimeout}
	go func() {
		<-ctx.Done()
		// WithoutCancel: the shutdown grace period must outlive the very
		// cancellation that triggered it. Ref: https://pkg.go.dev/context#WithoutCancel
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx) // best effort; Serve returns ErrServerClosed
	}()
	err := httpServer.Serve(s.listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Handler exposes the routes for tests (httptest.NewServer(s.Handler())).
func (s *Server) Handler() http.Handler {
	assert.Always(s.handler != nil, "handler must be built by New")
	return s.handler
}

// handleSession tells the UI which session it is looking at, which is also
// the board it should load and autosave.
func (s *Server) handleSession(w http.ResponseWriter, _ *http.Request) {
	assert.Always(s.source != nil, "handleSession requires a source")
	session := s.source.Session()
	assert.Always(session != "", "the mirrored session always has a name")
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]string{"session": session}); err != nil {
		return // client went away mid-write
	}
}

// handlePanes lists the mirrored session's live panes from the registry —
// no tmux round trip; the mirror already owns this truth.
func (s *Server) handlePanes(w http.ResponseWriter, r *http.Request) {
	assert.Always(s.source != nil, "handlePanes requires a source")
	metas, err := s.source.Panes(r.Context())
	if err != nil {
		http.Error(w, "panes: "+err.Error(), http.StatusBadGateway)
		return
	}
	panes := make([]PaneInfo, 0, len(metas))
	for _, meta := range metas { // bounded by the mirror's registry cap
		panes = append(panes, PaneInfo{
			ID: meta.TmuxID, UUID: meta.UUID, Command: meta.Command,
			Width: meta.Width, Height: meta.Height,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(panes); err != nil {
		return // client went away mid-write; nothing sane to send anymore
	}
}

// handleGhosts lists dead panes from the catalog.
func (s *Server) handleGhosts(w http.ResponseWriter, r *http.Request) {
	assert.Always(s.ghosts != nil, "handleGhosts requires a ghost source")
	records, err := s.ghosts.Ghosts(r.Context())
	if err != nil {
		http.Error(w, "ghosts: "+err.Error(), http.StatusInternalServerError)
		return
	}
	ghosts := make([]GhostInfo, 0, len(records))
	for _, g := range records { // bounded by the catalog query's LIMIT
		ghosts = append(ghosts, GhostInfo{
			UUID: g.UUID, ID: g.TmuxID, Session: g.Session, Command: g.Command,
			CWD: g.CWD, FirstSeen: g.FirstSeen, DiedAt: g.DiedAt,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(ghosts); err != nil {
		return // client went away mid-write
	}
}

// handleGhostSnapshot serves a ghost's final screen (freshest checkpoint +
// cast tail) as raw ANSI bytes for a read-only terminal to render.
func (s *Server) handleGhostSnapshot(w http.ResponseWriter, r *http.Request) {
	assert.Always(s.ghosts != nil, "handleGhostSnapshot requires a ghost source")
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
	// Raw terminal bytes for xterm.js to interpret, never HTML: the
	// octet-stream type plus nosniff keeps browsers from guessing otherwise.
	// Ref: https://developer.mozilla.org/en-US/docs/Web/HTTP/Headers/X-Content-Type-Options
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	//nolint:gosec // G705: ANSI bytes from tarp's own catalog, served as octet-stream, never rendered as HTML
	_, _ = w.Write(snapshot) // best effort; rule 7 explicit discard
}

// handlePaneWS bridges one browser to one pane: write pump streams pane
// bytes out; read pump feeds keystrokes into the command mux.
func (s *Server) handlePaneWS(w http.ResponseWriter, r *http.Request) {
	paneID := "%" + r.PathValue("id")
	if !validPanePathID(r.PathValue("id")) {
		http.Error(w, "invalid pane id", http.StatusBadRequest)
		return
	}
	// Vite's dev server (another localhost origin) must be allowed; anything
	// non-local is rejected, matching the loopback bind.
	// Ref: https://pkg.go.dev/github.com/coder/websocket#AcceptOptions
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: []string{"localhost:*", "127.0.0.1:*"},
	})
	if err != nil {
		return // Accept already wrote the HTTP error
	}
	defer conn.CloseNow() //nolint:errcheck // teardown of an already-dying connection

	sub, live := s.source.Subscribe(paneID)
	if !live {
		_ = conn.Close(websocket.StatusGoingAway, "pane is gone") // socket teardown
		return
	}
	defer s.source.Unsubscribe(sub)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	s.seedPane(ctx, conn, paneID)
	go s.readKeystrokes(ctx, cancel, conn, paneID)
	s.writePaneBytes(ctx, conn, sub)
}

// seedPane sends the pane's current visible screen so the terminal isn't
// blank until new output arrives. Best-effort: the recorder's gap-free seed
// is the mirror's job; this one only feeds first paint.
func (s *Server) seedPane(ctx context.Context, conn *websocket.Conn, paneID string) {
	assert.Always(conn != nil, "seedPane requires a connection")
	assert.Always(strings.HasPrefix(paneID, "%"), "pane id must carry its sigil")
	screen, err := s.source.Capture(ctx, paneID)
	if err != nil || len(screen) == 0 {
		return
	}
	_ = conn.Write(ctx, websocket.MessageBinary, screen) // best effort; live stream follows
}

// readKeystrokes is the WS read pump. Non-terminating until the connection
// errors/closes (rule 2's connection-lifetime exception); cancel tears down
// the write pump too.
func (s *Server) readKeystrokes(ctx context.Context, cancel context.CancelFunc, conn *websocket.Conn, paneID string) {
	assert.Always(conn != nil, "readKeystrokes requires a connection")
	assert.Always(cancel != nil, "readKeystrokes requires a cancel func")
	defer cancel()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return // closed, gone, or ctx canceled — all final
		}
		if len(data) == 0 || len(data) > maxKeystrokeBytes {
			continue // ignore empty and absurd frames rather than trusting them
		}
		sendCtx, sendCancel := context.WithTimeout(ctx, sendKeysTimeout)
		err = s.source.SendKeys(sendCtx, paneID, data)
		sendCancel()
		if err != nil {
			return
		}
	}
}

// writePaneBytes is the WS write pump: mirror chunks out to the socket until
// the subscription closes (pane death, mirror stop) or the connection dies.
func (s *Server) writePaneBytes(ctx context.Context, conn *websocket.Conn, sub *mirror.Subscription) {
	assert.Always(conn != nil, "writePaneBytes requires a connection")
	assert.Always(sub != nil, "writePaneBytes requires a subscription")
	for {
		select {
		case data, open := <-sub.C:
			if !open {
				_ = conn.Close(websocket.StatusGoingAway, "pane stream ended") // teardown
				return
			}
			if err := conn.Write(ctx, websocket.MessageBinary, data); err != nil {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// validPanePathID accepts the {id} path segment: bare ASCII digits (the "%"
// sigil is added server-side; browsers shouldn't juggle %-escapes in URLs).
func validPanePathID(id string) bool {
	if id == "" || len(id) > 10 {
		return false
	}
	for i := range len(id) { // bounded by the length check above
		if id[i] < '0' || id[i] > '9' {
			return false
		}
	}
	return true
}

// uuidShape is the canonical 8-4-4-4-12 UUID layout: 'x' marks a lowercase
// hex digit, '-' marks a literal hyphen.
const uuidShape = "xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx"

// validUUID accepts only the canonical lowercase-hex UUID form that tarp
// itself generates, so nothing else can reach the catalog or filesystem.
func validUUID(s string) bool {
	if len(s) != len(uuidShape) {
		return false
	}
	for i := range len(uuidShape) { // bounded by the fixed shape
		c := s[i]
		if uuidShape[i] == '-' {
			if c != '-' {
				return false
			}
			continue
		}
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// validateLoopback rejects any bind address that is not unambiguously local.
func validateLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("server: bad listen address %q: %w", addr, err)
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("server: refusing non-loopback bind %q — this socket types into your shells", addr)
	}
	return nil
}
