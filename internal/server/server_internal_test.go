package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"github.com/aaronmyatt/tarp/internal/mirror"
	"github.com/aaronmyatt/tarp/internal/record"
)

// fakeSource fakes the mirror: fixed pane list, hand-fed subscription
// bytes, captured keystrokes — the seam that keeps these tests tmux-free.
type fakeSource struct {
	panes []mirror.PaneMeta
	feed  chan []byte // becomes the subscription channel
	sent  chan []byte
	seed  []byte
	mu    sync.Mutex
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

func testServer() *Server {
	return New(newFakeSource(), newFakeGhosts(), testUIFS())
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
	ts := httptest.NewServer(testServer().Handler())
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
	ts := httptest.NewServer(testServer().Handler())
	defer ts.Close()
	resp := testGet(t, ts.URL+"/")
	defer resp.Body.Close() //nolint:errcheck // test teardown
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
}

func TestGhostsEndpoint(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(testServer().Handler())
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
	ts := httptest.NewServer(testServer().Handler())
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

func TestPaneWSRoundTrip(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	ts := httptest.NewServer(New(source, newFakeGhosts(), testUIFS()).Handler())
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
	ts := httptest.NewServer(testServer().Handler())
	defer ts.Close()
	resp := testGet(t, ts.URL+"/ws/pane/abc")
	defer resp.Body.Close() //nolint:errcheck // test teardown
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
}

func TestPaneWSUnknownPaneCloses(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(testServer().Handler())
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
