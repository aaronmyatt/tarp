package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"github.com/aaronmyatt/tarp/internal/control"
)

// fakeClient is a scripted TmuxClient: canned replies, captured keystrokes,
// and a hand-fed event stream — the seam that keeps these tests tmux-free.
type fakeClient struct {
	events chan control.Event
	done   chan struct{}
	sent   chan []byte
	panes  []string
	seed   []string
}

func newFakeClient() *fakeClient {
	return &fakeClient{
		events: make(chan control.Event, 64),
		done:   make(chan struct{}),
		sent:   make(chan []byte, 64),
		panes:  []string{"%0 80 24 zsh"},
		seed:   []string{"seeded line"},
	}
}

func (f *fakeClient) Command(_ context.Context, command string) ([]string, error) {
	switch {
	case strings.HasPrefix(command, "list-panes"):
		return f.panes, nil
	case strings.HasPrefix(command, "capture-pane"):
		return f.seed, nil
	default:
		return nil, fmt.Errorf("fake: unscripted command %q", command)
	}
}

func (f *fakeClient) SendKeys(_ context.Context, _ string, data []byte) error {
	f.sent <- data
	return nil
}

func (f *fakeClient) Events() <-chan control.Event { return f.events }
func (f *fakeClient) Done() <-chan struct{}        { return f.done }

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

func TestParsePaneLine(t *testing.T) {
	t.Parallel()
	pane, ok := parsePaneLine("%3 80 24 vim")
	if !ok || pane.ID != "%3" || pane.Width != 80 || pane.Height != 24 || pane.Command != "vim" {
		t.Errorf("parsePaneLine full = (%+v, %v)", pane, ok)
	}
	if _, ok := parsePaneLine("%3 80"); ok {
		t.Error("parsePaneLine accepted a truncated line")
	}
	if _, ok := parsePaneLine("@1 80 24 zsh"); ok {
		t.Error("parsePaneLine accepted a window id")
	}
	if _, ok := parsePaneLine("%3 eighty 24 zsh"); ok {
		t.Error("parsePaneLine accepted a non-numeric width")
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

func TestHubDropOldestNeverBlocks(t *testing.T) {
	t.Parallel()
	events := make(chan control.Event)
	h := newHub(events)
	go h.run()
	sub, live := h.subscribe("%0")
	if !live {
		t.Fatal("subscribe reported dead hub")
	}
	// Overfill an undrained subscriber; the hub must survive and keep the
	// NEWEST chunks (oldest sacrificed).
	overflow := subscriberBufferChunks + 10
	for i := range overflow {
		events <- control.Event{Kind: control.EventOutput, PaneID: "%0", Data: []byte{byte(i & 0xff)}}
	}
	close(events) // hub shutdown closes sub.ch, ending the drain below
	last := byte(0)
	for chunk := range sub.ch {
		last = chunk[0]
	}
	want := byte((overflow - 1) & 0xff)
	if last != want {
		t.Errorf("newest surviving chunk = %d, want %d", last, want)
	}
}

func TestHubSubscribeAfterShutdown(t *testing.T) {
	t.Parallel()
	events := make(chan control.Event)
	h := newHub(events)
	go h.run()
	close(events)
	<-h.done
	if _, live := h.subscribe("%0"); live {
		t.Error("subscribe succeeded on a dead hub")
	}
	h.unsubscribe(&subscriber{ch: make(chan []byte), paneID: "%0"}) // must not hang
}

func TestPanesEndpoint(t *testing.T) {
	t.Parallel()
	fake := newFakeClient()
	ts := httptest.NewServer(New(fake, "testsess", testUIFS()).Handler())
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
	if len(panes) != 1 || panes[0].ID != "%0" || panes[0].Width != 80 {
		t.Errorf("panes = %+v, want the scripted %%0", panes)
	}
}

func TestStaticUIServed(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(New(newFakeClient(), "testsess", testUIFS()).Handler())
	defer ts.Close()
	resp := testGet(t, ts.URL+"/")
	defer resp.Body.Close() //nolint:errcheck // test teardown
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
}

func TestPaneWSRoundTrip(t *testing.T) {
	t.Parallel()
	fake := newFakeClient()
	ts := httptest.NewServer(New(fake, "testsess", testUIFS()).Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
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

	// First frame is the capture-pane seed.
	_, seed, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read seed: %v", err)
	}
	if !strings.Contains(string(seed), "seeded line") {
		t.Errorf("seed frame = %q, want the scripted capture", seed)
	}

	// Live pane bytes flow hub -> socket.
	fake.events <- control.Event{Kind: control.EventOutput, PaneID: "%0", Data: []byte("live-bytes")}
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
	case sent := <-fake.sent:
		if string(sent) != "ls\r" {
			t.Errorf("SendKeys got %q, want ls\\r", sent)
		}
	case <-ctx.Done():
		t.Fatal("keystrokes never reached SendKeys")
	}

	// Hub shutdown (tmux gone) closes the socket.
	close(fake.events)
	_, _, err = conn.Read(ctx)
	if err == nil {
		t.Error("read after hub shutdown succeeded, want close")
	}
}

func TestPaneWSRejectsBadID(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(New(newFakeClient(), "testsess", testUIFS()).Handler())
	defer ts.Close()
	resp := testGet(t, ts.URL+"/ws/pane/abc")
	defer resp.Body.Close() //nolint:errcheck // test teardown
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
}
