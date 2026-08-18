package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"github.com/aaronmyatt/tarp/internal/board"
	"github.com/aaronmyatt/tarp/internal/mirror"
	"github.com/aaronmyatt/tarp/internal/record"
)

// fakeSource fakes the mirror: fixed pane list, hand-fed subscription
// bytes, captured keystrokes — the seam that keeps these tests tmux-free.
type fakeSource struct {
	panes  []mirror.PaneMeta
	feed   chan []byte // becomes the subscription channel
	sent   chan []byte
	seed   []byte
	killed []string
	mu     sync.Mutex
}

func newFakeSource() *fakeSource {
	return &fakeSource{
		panes: []mirror.PaneMeta{{UUID: "u-0", TmuxID: "%0", Session: "t", Command: "zsh", Width: 80, Height: 24}},
		feed:  make(chan []byte, 64),
		sent:  make(chan []byte, 64),
		seed:  []byte("seeded screen\r\n"),
	}
}

func (f *fakeSource) Panes(_ context.Context) ([]mirror.PaneMeta, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]mirror.PaneMeta(nil), f.panes...), nil
}

func (f *fakeSource) Subscribe(paneID string) (*mirror.Subscription, bool) {
	if paneID != "%0" {
		return nil, false
	}
	return mirror.NewTestSubscription(paneID, f.feed), true
}

func (f *fakeSource) Unsubscribe(_ *mirror.Subscription) {}

func (f *fakeSource) SendKeys(_ context.Context, _ string, data []byte) error {
	f.sent <- data
	return nil
}

func (f *fakeSource) Capture(_ context.Context, _ string) ([]byte, error) {
	return f.seed, nil
}

func (f *fakeSource) Kill(_ context.Context, paneID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.killed = append(f.killed, paneID)
	return nil
}

func (f *fakeSource) Session() string { return "testsess" }

// fakeGhosts scripts the catalog side.
type fakeGhosts struct {
	ghosts   []record.GhostInfo
	snapshot []byte
}

func (f *fakeGhosts) Ghosts(_ context.Context) ([]record.GhostInfo, error) {
	return append([]record.GhostInfo(nil), f.ghosts...), nil
}

func (f *fakeGhosts) DeathSnapshot(_ context.Context, uuid string) ([]byte, error) {
	for _, g := range f.ghosts {
		if g.UUID == uuid {
			return f.snapshot, nil
		}
	}
	return nil, record.ErrNoGhost
}

const testGhostUUID = "0b7e7a67-9d3c-4a8e-9f21-3f6a1c2d4e5f"

func newFakeGhosts() *fakeGhosts {
	return &fakeGhosts{
		ghosts: []record.GhostInfo{{
			UUID: testGhostUUID, TmuxID: "%7", Session: "t", Command: "vim",
			CWD: "/tmp", FirstSeen: 1000, DiedAt: 9000,
		}},
		snapshot: []byte("GHOST-SCREEN\r\ntail"),
	}
}

// fakeSearch scripts the search/lookup half of the catalog.
type fakeSearch struct {
	castPath string
	hits     []record.SearchHit
	lookupOK bool
}

func (f *fakeSearch) Search(_ context.Context, query string, limit int) ([]record.SearchHit, error) {
	if query == "boom" {
		return nil, errors.New("scripted failure")
	}
	if limit < len(f.hits) {
		return f.hits[:limit], nil
	}
	return append([]record.SearchHit(nil), f.hits...), nil
}

func (f *fakeSearch) Lookup(_ context.Context, prefix string) (record.PaneDetail, error) {
	if !f.lookupOK || prefix != testGhostUUID {
		return record.PaneDetail{}, record.ErrNoPane
	}
	return record.PaneDetail{UUID: prefix, TmuxID: "%7", CastPath: "casts/x.cast"}, nil
}

func (f *fakeSearch) CastPath(_ record.PaneDetail) string { return f.castPath }

func newFakeSearch(t *testing.T) *fakeSearch {
	t.Helper()
	castPath := filepath.Join(t.TempDir(), "x.cast")
	body := "{\"version\":2,\"width\":80,\"height\":24}\n[0.5,\"o\",\"replayed\"]\n"
	if err := os.WriteFile(castPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write cast: %v", err)
	}
	return &fakeSearch{
		hits: []record.SearchHit{{
			PaneUUID: testGhostUUID, TmuxID: "%7", Session: "t", Command: "vim",
			Snippet: "dial tcp: ECONNRESET", TStart: 1.5, TEnd: 2, WallMS: 1700, Alive: false,
		}},
		castPath: castPath,
		lookupOK: true,
	}
}

// fakeBoard is an in-memory board store.
type fakeBoard struct {
	scenes map[string][]byte
	mu     sync.Mutex
}

func newFakeBoard() *fakeBoard {
	return &fakeBoard{scenes: map[string][]byte{}}
}

func (f *fakeBoard) Load(session string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if session == "bad/name" {
		return nil, board.ErrBadSession
	}
	scene, ok := f.scenes[session]
	if !ok {
		return nil, board.ErrNoBoard
	}
	return scene, nil
}

func (f *fakeBoard) Save(session string, scene []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if session == "bad/name" {
		return board.ErrBadSession
	}
	if !bytes.Contains(scene, []byte(`"elements"`)) {
		return board.ErrBadScene
	}
	f.scenes[session] = append([]byte(nil), scene...)
	return nil
}

func testServer(t *testing.T) *Server {
	t.Helper()
	return New(Deps{
		Panes: newFakeSource(), Ghosts: newFakeGhosts(), Search: newFakeSearch(t),
		Board: newFakeBoard(), UI: testUIFS(),
	})
}

func testUIFS() fstest.MapFS {
	return fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<div id=\"root\"></div>")}}
}

// testGet is http.Get with the test's context (noctx-clean).
func testGet(t *testing.T, url string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	return resp
}

func TestValidateLoopback(t *testing.T) {
	t.Parallel()
	for _, good := range []string{"127.0.0.1:7170", "localhost:0", "[::1]:7170"} {
		if err := validateLoopback(good); err != nil {
			t.Errorf("validateLoopback(%q) = %v, want nil", good, err)
		}
	}
	for _, bad := range []string{"0.0.0.0:7170", "192.168.1.4:7170", "example.com:80", "7170", ":7170:x"} {
		if err := validateLoopback(bad); err == nil {
			t.Errorf("validateLoopback(%q) = nil, want error", bad)
		}
	}
}

func TestValidPanePathID(t *testing.T) {
	t.Parallel()
	for _, good := range []string{"0", "42"} {
		if !validPanePathID(good) {
			t.Errorf("validPanePathID(%q) = false, want true", good)
		}
	}
	for _, bad := range []string{"", "%0", "1x", "123456789012"} {
		if validPanePathID(bad) {
			t.Errorf("validPanePathID(%q) = true, want false", bad)
		}
	}
}

func TestPanesEndpoint(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(testServer(t).Handler())
	defer ts.Close()

	resp := testGet(t, ts.URL+"/api/panes")
	defer resp.Body.Close() //nolint:errcheck // test teardown
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var panes []PaneInfo
	if err := json.NewDecoder(resp.Body).Decode(&panes); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(panes) != 1 || panes[0].ID != "%0" || panes[0].UUID != "u-0" || panes[0].Width != 80 {
		t.Errorf("panes = %+v, want the scripted %%0 with uuid", panes)
	}
}

func TestStaticUIServed(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(testServer(t).Handler())
	defer ts.Close()
	resp := testGet(t, ts.URL+"/")
	defer resp.Body.Close() //nolint:errcheck // test teardown
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
}

func TestGhostsEndpoint(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(testServer(t).Handler())
	defer ts.Close()

	resp := testGet(t, ts.URL+"/api/ghosts")
	defer resp.Body.Close() //nolint:errcheck // test teardown
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var ghosts []GhostInfo
	if err := json.NewDecoder(resp.Body).Decode(&ghosts); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(ghosts) != 1 || ghosts[0].UUID != testGhostUUID || ghosts[0].ID != "%7" || ghosts[0].DiedAt != 9000 {
		t.Errorf("ghosts = %+v, want the scripted dead vim pane", ghosts)
	}
}

func TestGhostSnapshotEndpoint(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(testServer(t).Handler())
	defer ts.Close()

	resp := testGet(t, ts.URL+"/api/ghost/"+testGhostUUID+"/snapshot")
	defer resp.Body.Close() //nolint:errcheck // test teardown
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body := make([]byte, 64)
	n, _ := resp.Body.Read(body)
	if !strings.Contains(string(body[:n]), "GHOST-SCREEN") {
		t.Errorf("snapshot body = %q, want the scripted screen", body[:n])
	}

	missing := testGet(t, ts.URL+"/api/ghost/00000000-0000-4000-8000-000000000000/snapshot")
	defer missing.Body.Close() //nolint:errcheck // test teardown
	if missing.StatusCode != http.StatusNotFound {
		t.Errorf("unknown ghost status = %d, want 404", missing.StatusCode)
	}

	invalid := testGet(t, ts.URL+"/api/ghost/../../etc/passwd/snapshot")
	defer invalid.Body.Close() //nolint:errcheck // test teardown
	if invalid.StatusCode != http.StatusBadRequest && invalid.StatusCode != http.StatusNotFound &&
		invalid.StatusCode != http.StatusMovedPermanently {
		t.Errorf("traversal uuid status = %d, want rejection", invalid.StatusCode)
	}
}

func TestValidUUID(t *testing.T) {
	t.Parallel()
	if !validUUID(testGhostUUID) {
		t.Errorf("validUUID(%q) = false, want true", testGhostUUID)
	}
	bad := []string{
		"", "short", strings.ToUpper(testGhostUUID), "0b7e7a67x9d3c-4a8e-9f21-3f6a1c2d4e5f",
		"../../../etc/passwd/x/y/z/aaaaaaaaaaaa",
	}
	for _, s := range bad {
		if validUUID(s) {
			t.Errorf("validUUID(%q) = true, want false", s)
		}
	}
}

func TestSessionEndpoint(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(testServer(t).Handler())
	defer ts.Close()
	resp := testGet(t, ts.URL+"/api/session")
	defer resp.Body.Close() //nolint:errcheck // test teardown
	var body struct {
		Session string `json:"session"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Session != "testsess" {
		t.Errorf("session = %q, want testsess", body.Session)
	}
}

func TestPlainTextEndpoints(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	// A screen as tmux really sends it: escape sequences around the text.
	source.seed = []byte("\x1b[1m\x1b[31mERROR\x1b[0m dial tcp\r\nsecond line\r\n")
	ghosts := newFakeGhosts()
	ghosts.snapshot = []byte("\x1b[32mghost screen\x1b[0m\r\nlast words\r\n")
	ts := httptest.NewServer(New(Deps{
		Panes: source, Ghosts: ghosts, Search: newFakeSearch(t),
		Board: newFakeBoard(), UI: testUIFS(),
	}).Handler())
	defer ts.Close()

	// The export path needs readable text, not terminal bytes.
	live := testGet(t, ts.URL+"/api/pane/0/text")
	defer live.Body.Close() //nolint:errcheck // test teardown
	body, err := io.ReadAll(live.Body)
	if err != nil {
		t.Fatalf("read pane text: %v", err)
	}
	if !strings.Contains(string(body), "ERROR dial tcp") || !strings.Contains(string(body), "second line") {
		t.Errorf("pane text = %q, want the stripped screen", body)
	}
	if bytes.Contains(body, []byte{0x1b}) {
		t.Errorf("pane text = %q still contains escape sequences", body)
	}

	ghost := testGet(t, ts.URL+"/api/ghost/"+testGhostUUID+"/text")
	defer ghost.Body.Close() //nolint:errcheck // test teardown
	ghostBody, err := io.ReadAll(ghost.Body)
	if err != nil {
		t.Fatalf("read ghost text: %v", err)
	}
	if !strings.Contains(string(ghostBody), "ghost screen") || bytes.Contains(ghostBody, []byte{0x1b}) {
		t.Errorf("ghost text = %q, want the stripped snapshot", ghostBody)
	}

	// Same validation as the other pane-addressed routes.
	for path, want := range map[string]int{
		"/api/pane/abc/text":                                   http.StatusBadRequest,
		"/api/ghost/not-a-uuid/text":                           http.StatusBadRequest,
		"/api/ghost/00000000-0000-4000-8000-000000000000/text": http.StatusNotFound,
	} {
		resp := testGet(t, ts.URL+path)
		if resp.StatusCode != want {
			t.Errorf("GET %s = %d, want %d", path, resp.StatusCode, want)
		}
		_ = resp.Body.Close()
	}
}

func TestPaneKillEndpoint(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	ts := httptest.NewServer(New(Deps{
		Panes: source, Ghosts: newFakeGhosts(), Search: newFakeSearch(t),
		Board: newFakeBoard(), UI: testUIFS(),
	}).Handler())
	defer ts.Close()

	if code := testPost(t, ts.URL+"/api/pane/0/kill"); code != http.StatusNoContent {
		t.Fatalf("POST kill = %d, want 204", code)
	}
	source.mu.Lock()
	killed := append([]string(nil), source.killed...)
	source.mu.Unlock()
	if len(killed) != 1 || killed[0] != "%0" {
		t.Errorf("killed = %v, want [%%0]", killed)
	}

	// A pane the mirror does not hold is never killed, whatever the caller
	// asks for — the id came from a browser.
	if code := testPost(t, ts.URL+"/api/pane/99/kill"); code != http.StatusNotFound {
		t.Errorf("POST kill for an unmirrored pane = %d, want 404", code)
	}
	if code := testPost(t, ts.URL+"/api/pane/abc/kill"); code != http.StatusBadRequest {
		t.Errorf("POST kill with a bad id = %d, want 400", code)
	}

	// Destroying a process must not be reachable by a GET: no prefetch, no
	// stray link, no refresh. The route is POST-only, so a GET falls through
	// to the static handler — the code matters less than the fact that it
	// does not succeed and does not kill.
	resp := testGet(t, ts.URL+"/api/pane/0/kill")
	defer resp.Body.Close() //nolint:errcheck // test teardown
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		t.Errorf("GET kill = %d, want a rejection", resp.StatusCode)
	}
	source.mu.Lock()
	total := len(source.killed)
	source.mu.Unlock()
	if total != 1 {
		t.Errorf("kills after rejected requests = %d, want 1", total)
	}
}

// testPost issues a bodyless POST and returns the status code.
func testPost(t *testing.T, url string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close() //nolint:errcheck // test teardown
	return resp.StatusCode
}

func TestSearchEndpoint(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(testServer(t).Handler())
	defer ts.Close()

	resp := testGet(t, ts.URL+"/api/search?q=ECONNRESET")
	defer resp.Body.Close() //nolint:errcheck // test teardown
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var hits []SearchHit
	if err := json.NewDecoder(resp.Body).Decode(&hits); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(hits) != 1 || hits[0].UUID != testGhostUUID || hits[0].TStart != 1.5 {
		t.Errorf("hits = %+v, want the scripted match with its cast offset", hits)
	}

	// A query is required; limits are validated; backend failures surface.
	for path, want := range map[string]int{
		"/api/search":                    http.StatusBadRequest,
		"/api/search?q=x&limit=0":        http.StatusBadRequest,
		"/api/search?q=x&limit=99999":    http.StatusBadRequest,
		"/api/search?q=x&limit=notanint": http.StatusBadRequest,
		"/api/search?q=boom":             http.StatusInternalServerError,
	} {
		bad := testGet(t, ts.URL+path)
		if bad.StatusCode != want {
			t.Errorf("GET %s = %d, want %d", path, bad.StatusCode, want)
		}
		_ = bad.Body.Close()
	}
}

func TestCastEndpoint(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(testServer(t).Handler())
	defer ts.Close()

	resp := testGet(t, ts.URL+"/api/cast/"+testGhostUUID)
	defer resp.Body.Close() //nolint:errcheck // test teardown
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read cast: %v", err)
	}
	if !bytes.Contains(body, []byte(`"version":2`)) || !bytes.Contains(body, []byte("replayed")) {
		t.Errorf("cast body = %q, want the asciicast header and events", body)
	}

	missing := testGet(t, ts.URL+"/api/cast/00000000-0000-4000-8000-000000000000")
	defer missing.Body.Close() //nolint:errcheck // test teardown
	if missing.StatusCode != http.StatusNotFound {
		t.Errorf("unknown pane status = %d, want 404", missing.StatusCode)
	}
	bad := testGet(t, ts.URL+"/api/cast/not-a-uuid")
	defer bad.Body.Close() //nolint:errcheck // test teardown
	if bad.StatusCode != http.StatusBadRequest {
		t.Errorf("bad uuid status = %d, want 400", bad.StatusCode)
	}
}

func TestCastGoneAfterGC(t *testing.T) {
	t.Parallel()
	search := newFakeSearch(t)
	if err := os.Remove(search.castPath); err != nil { // as `tarp gc` would
		t.Fatalf("remove cast: %v", err)
	}
	srv := New(Deps{
		Panes: newFakeSource(), Ghosts: newFakeGhosts(), Search: search,
		Board: newFakeBoard(), UI: testUIFS(),
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp := testGet(t, ts.URL+"/api/cast/"+testGhostUUID)
	defer resp.Body.Close() //nolint:errcheck // test teardown
	// A compacted cast is a normal state, distinguishable from "never existed".
	if resp.StatusCode != http.StatusGone {
		t.Errorf("gc'd cast status = %d, want 410", resp.StatusCode)
	}
}

func TestBoardRoundTrip(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(testServer(t).Handler())
	defer ts.Close()

	// No board yet.
	empty := testGet(t, ts.URL+"/api/board/main")
	if empty.StatusCode != http.StatusNotFound {
		t.Errorf("GET board before save = %d, want 404", empty.StatusCode)
	}
	_ = empty.Body.Close()

	scene := `{"type":"excalidraw","elements":[{"id":"a"}]}`
	if code := testPut(t, ts.URL+"/api/board/main", scene); code != http.StatusNoContent {
		t.Fatalf("PUT board = %d, want 204", code)
	}
	saved := testGet(t, ts.URL+"/api/board/main")
	defer saved.Body.Close() //nolint:errcheck // test teardown
	body, err := io.ReadAll(saved.Body)
	if err != nil {
		t.Fatalf("read board: %v", err)
	}
	if string(body) != scene {
		t.Errorf("board round trip = %q, want %q", body, scene)
	}

	// Garbage scenes and unusable session names are rejected, not stored.
	if code := testPut(t, ts.URL+"/api/board/main", `{"nope":true}`); code != http.StatusBadRequest {
		t.Errorf("PUT non-scene = %d, want 400", code)
	}
	if code := testPut(t, ts.URL+"/api/board/bad%2Fname", scene); code != http.StatusBadRequest {
		t.Errorf("PUT bad session = %d, want 400", code)
	}
}

// testPut PUTs a body and returns the status code.
func testPut(t *testing.T, url, body string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT %s: %v", url, err)
	}
	defer resp.Body.Close() //nolint:errcheck // test teardown
	return resp.StatusCode
}

func TestPaneWSRoundTrip(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	ts := httptest.NewServer(New(Deps{
		Panes: source, Ghosts: newFakeGhosts(), Search: newFakeSearch(t),
		Board: newFakeBoard(), UI: testUIFS(),
	}).Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/pane/0"
	conn, handshake, err := websocket.Dial(ctx, wsURL, nil)
	if handshake != nil && handshake.Body != nil {
		_ = handshake.Body.Close() // Dial's response body is safe to close either way
	}
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.CloseNow() //nolint:errcheck // test teardown

	// First frame is the capture seed.
	_, seed, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read seed: %v", err)
	}
	if !strings.Contains(string(seed), "seeded screen") {
		t.Errorf("seed frame = %q, want the scripted capture", seed)
	}

	// Live pane bytes flow subscription -> socket.
	source.feed <- []byte("live-bytes")
	_, live, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read live: %v", err)
	}
	if string(live) != "live-bytes" {
		t.Errorf("live frame = %q, want live-bytes", live)
	}

	// Keystrokes flow socket -> SendKeys.
	if writeErr := conn.Write(ctx, websocket.MessageBinary, []byte("ls\r")); writeErr != nil {
		t.Fatalf("write keystrokes: %v", writeErr)
	}
	select {
	case sent := <-source.sent:
		if string(sent) != "ls\r" {
			t.Errorf("SendKeys got %q, want ls\\r", sent)
		}
	case <-ctx.Done():
		t.Fatal("keystrokes never reached SendKeys")
	}

	// Subscription close (pane death / mirror stop) closes the socket.
	close(source.feed)
	_, _, err = conn.Read(ctx)
	if err == nil {
		t.Error("read after subscription close succeeded, want close")
	}
}

func TestPaneWSRejectsBadID(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(testServer(t).Handler())
	defer ts.Close()
	resp := testGet(t, ts.URL+"/ws/pane/abc")
	defer resp.Body.Close() //nolint:errcheck // test teardown
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
}

func TestPaneWSUnknownPaneCloses(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(testServer(t).Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/pane/99"
	conn, handshake, err := websocket.Dial(ctx, wsURL, nil)
	if handshake != nil && handshake.Body != nil {
		_ = handshake.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.CloseNow() //nolint:errcheck // test teardown
	if _, _, err := conn.Read(ctx); err == nil {
		t.Error("read on unknown pane succeeded, want immediate close")
	}
}
