package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/aaronmyatt/tarp/internal/assert"
	"github.com/aaronmyatt/tarp/internal/control"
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
	// captureTimeout bounds the capture-pane seed on WS connect.
	captureTimeout = 5 * time.Second
	// maxKeystrokeBytes bounds one WS keystroke message; a human (or a paste)
	// never legitimately exceeds this in one frame.
	maxKeystrokeBytes = 8 << 10
	// maxPaneListLines bounds the list-panes reply walk.
	maxPaneListLines = 4096
)

// TmuxClient is the slice of the control client the server needs — an
// interface so tests can fake tmux without spawning it. *control.Client
// implements it.
type TmuxClient interface {
	Command(ctx context.Context, command string) ([]string, error)
	SendKeys(ctx context.Context, paneID string, data []byte) error
	Events() <-chan control.Event
	Done() <-chan struct{}
}

// PaneInfo is one live pane in the /api/panes reply (snake_case JSON is the
// jq-facing convention, as with doctor).
type PaneInfo struct {
	ID      string `json:"id"`
	Command string `json:"command,omitempty"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
}

// Server is the HTTP+WS daemon face of one mirrored session (design §4.4).
type Server struct {
	client   TmuxClient
	hub      *hub
	listener net.Listener
	handler  http.Handler
	session  string
}

// New builds the server and starts its fan-out hub. The hub goroutine ends
// when the control client's event stream closes.
func New(client TmuxClient, session string, uiFS fs.FS) *Server {
	assert.Always(client != nil, "server requires a control client")
	assert.Always(session != "", "server requires a session name")
	assert.Always(uiFS != nil, "server requires a UI filesystem")

	s := &Server{client: client, session: session, hub: newHub(client.Events())}
	go s.hub.run()

	// Method-qualified patterns: https://pkg.go.dev/net/http#ServeMux
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/panes", s.handlePanes)
	mux.HandleFunc("GET /ws/pane/{id}", s.handlePaneWS)
	mux.Handle("GET /", http.FileServerFS(uiFS))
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

// handlePanes lists the mirrored session's live panes.
func (s *Server) handlePanes(w http.ResponseWriter, r *http.Request) {
	assert.Always(s.client != nil, "handlePanes requires a client")
	// Ref: https://man.openbsd.org/tmux#list-panes
	command := "list-panes -t " + s.session + " -F '#{pane_id} #{pane_width} #{pane_height} #{pane_current_command}'"
	lines, err := s.client.Command(r.Context(), command)
	if err != nil {
		http.Error(w, "list-panes: "+err.Error(), http.StatusBadGateway)
		return
	}
	assert.Alwaysf(len(lines) <= maxPaneListLines, "list-panes returned %d lines", len(lines))
	panes := make([]PaneInfo, 0, len(lines))
	for _, line := range lines { // bounded: len asserted above
		if pane, ok := parsePaneLine(line); ok {
			panes = append(panes, pane)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(panes); err != nil {
		return // client went away mid-write; nothing sane to send anymore
	}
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

	sub, live := s.hub.subscribe(paneID)
	if !live {
		_ = conn.Close(websocket.StatusGoingAway, "tmux is gone") // socket teardown; nothing to salvage
		return
	}
	defer s.hub.unsubscribe(sub)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	s.seedPane(ctx, conn, paneID)
	go s.readKeystrokes(ctx, cancel, conn, paneID)
	s.writePaneBytes(ctx, conn, sub)
}

// seedPane sends the pane's current visible screen so the terminal isn't
// blank until new output arrives. Subscribe-first ordering means bytes can
// be duplicated across seed and stream but never lost; the gap-free splice
// is M2's seeding work (design §4.2).
func (s *Server) seedPane(ctx context.Context, conn *websocket.Conn, paneID string) {
	assert.Always(conn != nil, "seedPane requires a connection")
	assert.Always(strings.HasPrefix(paneID, "%"), "pane id must carry its sigil")
	captureCtx, cancel := context.WithTimeout(ctx, captureTimeout)
	defer cancel()
	// -e keeps escape sequences; -p prints to stdout (our reply block).
	// Ref: https://man.openbsd.org/tmux#capture-pane
	lines, err := s.client.Command(captureCtx, "capture-pane -e -p -t "+paneID)
	if err != nil {
		return // seed is best-effort; the live stream still flows
	}
	_ = conn.Write(ctx, websocket.MessageBinary, []byte(strings.Join(lines, "\r\n")+"\r\n"))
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
		err = s.client.SendKeys(sendCtx, paneID, data)
		sendCancel()
		if err != nil {
			return
		}
	}
}

// writePaneBytes is the WS write pump: hub chunks out to the socket until
// the subscriber channel closes or the connection dies.
func (s *Server) writePaneBytes(ctx context.Context, conn *websocket.Conn, sub *subscriber) {
	assert.Always(conn != nil, "writePaneBytes requires a connection")
	assert.Always(sub != nil, "writePaneBytes requires a subscriber")
	for {
		select {
		case data, open := <-sub.ch:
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

// list-panes format fields: id, width, height are required; command follows
// when the pane has one.
const (
	paneRequiredFields    = 3
	paneFieldsWithCommand = 4
)

// parsePaneLine parses one "%id width height command" list-panes line.
// External data: malformed lines are skipped, not asserted on.
func parsePaneLine(line string) (PaneInfo, bool) {
	fields := strings.Fields(line)
	if len(fields) < paneRequiredFields || !strings.HasPrefix(fields[0], "%") {
		return PaneInfo{}, false
	}
	width, werr := strconv.Atoi(fields[1])
	height, herr := strconv.Atoi(fields[2])
	if werr != nil || herr != nil || width <= 0 || height <= 0 {
		return PaneInfo{}, false
	}
	pane := PaneInfo{ID: fields[0], Width: width, Height: height}
	if len(fields) >= paneFieldsWithCommand {
		pane.Command = fields[3]
	}
	assert.Always(pane.ID != "", "parsed pane must have an id")
	assert.Always(pane.Width > 0 && pane.Height > 0, "parsed pane must have a size")
	return pane, true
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
