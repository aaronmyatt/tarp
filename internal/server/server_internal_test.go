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
	ts := httptest.NewServer(New(newFakeSource(), testUIFS()).Handler())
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
	ts := httptest.NewServer(New(newFakeSource(), testUIFS()).Handler())
	defer ts.Close()
	resp := testGet(t, ts.URL+"/")
	defer resp.Body.Close() //nolint:errcheck // test teardown
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
}

func TestPaneWSRoundTrip(t *testing.T) {
	t.Parallel()
	source := newFakeSource()
	ts := httptest.NewServer(New(source, testUIFS()).Handler())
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
	ts := httptest.NewServer(New(newFakeSource(), testUIFS()).Handler())
	defer ts.Close()
	resp := testGet(t, ts.URL+"/ws/pane/abc")
	defer resp.Body.Close() //nolint:errcheck // test teardown
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
}

func TestPaneWSUnknownPaneCloses(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(New(newFakeSource(), testUIFS()).Handler())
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
