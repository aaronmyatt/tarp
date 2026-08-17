package control

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/aaronmyatt/tarp/internal/assert"
)

// newWireClient builds a Client with the protocol state machine wired but no
// tmux process behind it, for driving handleLine/shutdown directly.
func newWireClient() *Client {
	return &Client{
		events:   make(chan Event, eventBufferSize),
		requests: make(chan cmdRequest),
		pending:  make(chan chan cmdResult, maxPendingCommands),
		closing:  make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// feed pushes transcript lines through the reader's line handler.
func feed(c *Client, rs *replyState, lines ...string) {
	for _, line := range lines {
		c.handleLine(trimLineEnding(line), rs)
	}
}

func TestReplyMuxFIFO(t *testing.T) {
	t.Parallel()
	c := newWireClient()
	rs := replyState{}

	// The greeting block (reply to the implicit attach command) must go to
	// the first pending entry — exactly how start() enqueues it.
	greeting := make(chan cmdResult, 1)
	first := make(chan cmdResult, 1)
	second := make(chan cmdResult, 1)
	c.pending <- greeting
	c.pending <- first
	c.pending <- second

	feed(c, &rs,
		"%begin 100 1 0", "%end 100 1 0",
		"%begin 101 2 1", "%0 1234 zsh", "%1 1235 vim", "%end 101 2 1",
		"%begin 102 3 1", "unknown command: nope", "%error 102 3 1",
	)

	if res := <-greeting; res.err != nil || len(res.lines) != 0 {
		t.Errorf("greeting reply = %+v, want empty success", res)
	}
	res := <-first
	if res.err != nil || len(res.lines) != 2 || res.lines[0] != "%0 1234 zsh" {
		t.Errorf("first reply = %+v, want two body lines", res)
	}
	res = <-second
	if res.err == nil || !strings.Contains(res.err.Error(), "unknown command: nope") {
		t.Errorf("second reply error = %v, want tmux message", res.err)
	}
}

func TestReplyGuardRejectsLookalikeFrames(t *testing.T) {
	t.Parallel()
	c := newWireClient()
	rs := replyState{}
	dest := make(chan cmdResult, 1)
	c.pending <- dest

	// Body lines that resemble frames (e.g. capture-pane of a pane showing
	// control-mode text) must not close the block: only matching guard args do.
	feed(c, &rs,
		"%begin 200 7 1",
		"%end 999 999 1",
		"%begin 888 888 1",
		"real body",
		"%end 200 7 1",
	)

	res := <-dest
	if res.err != nil {
		t.Fatalf("reply err = %v, want success", res.err)
	}
	want := []string{"%end 999 999 1", "%begin 888 888 1", "real body"}
	if len(res.lines) != len(want) || res.lines[0] != want[0] || res.lines[1] != want[1] || res.lines[2] != want[2] {
		t.Errorf("reply body = %q, want %q", res.lines, want)
	}
}

func TestShutdownFailsOutstandingCommands(t *testing.T) {
	t.Parallel()
	c := newWireClient()
	rs := replyState{}
	inflight := make(chan cmdResult, 1)
	queued := make(chan cmdResult, 1)
	c.pending <- inflight
	c.pending <- queued

	feed(c, &rs, "%begin 300 9 1", "half a reply") // stream dies mid-block
	c.shutdown(&rs)

	if res := <-inflight; !errors.Is(res.err, ErrClosed) {
		t.Errorf("in-flight command err = %v, want ErrClosed", res.err)
	}
	if res := <-queued; !errors.Is(res.err, ErrClosed) {
		t.Errorf("queued command err = %v, want ErrClosed", res.err)
	}
	if _, open := <-c.events; open {
		t.Error("events channel still open after shutdown")
	}
	select {
	case <-c.done:
	default:
		t.Error("done channel not closed after shutdown")
	}
}

// TestGoldenTranscript replays a real tmux 3.7b control-mode session
// (recorded by scripting `tmux -C new-session` — see the transcript header
// comment for the commands) and asserts the exact event stream. Regenerate
// the .golden after deliberate parser changes with:
//
//	UPDATE_GOLDEN=1 go test ./internal/control -run TestGoldenTranscript
func TestGoldenTranscript(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("testdata/tmux-3.7b-session.txt")
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}

	c := newWireClient()
	rs := replyState{}
	greeting := make(chan cmdResult, 1)
	c.pending <- greeting // matches start(): the first block is the attach reply
	feed(c, &rs, strings.Split(string(raw), "\n")...)
	close(c.events)

	var b strings.Builder
	for ev := range c.events {
		b.WriteString(formatEvent(ev))
		b.WriteByte('\n')
	}
	got := b.String()

	goldenPath := "testdata/tmux-3.7b-session.golden"
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if werr := os.WriteFile(goldenPath, []byte(got), 0o600); werr != nil {
			t.Fatalf("update golden: %v", werr)
		}
	}
	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read golden (run with UPDATE_GOLDEN=1 to create): %v", err)
	}
	if got != string(want) {
		t.Errorf("event stream diverges from golden:\n--- got ---\n%s--- want ---\n%s", got, want)
	}
}

// formatEvent renders an event as one stable golden-file line.
func formatEvent(ev Event) string {
	switch ev.Kind {
	case EventOutput:
		return fmt.Sprintf("output %s %q", ev.PaneID, ev.Data)
	case EventWindowAdd:
		return "window-add " + ev.WindowID
	case EventWindowClose:
		return "window-close " + ev.WindowID
	case EventLayoutChange:
		return fmt.Sprintf("layout-change %s %q", ev.WindowID, ev.Text)
	case EventWindowPaneChanged:
		return fmt.Sprintf("window-pane-changed %s %s", ev.WindowID, ev.PaneID)
	case EventSessionChanged:
		return fmt.Sprintf("session-changed %s %q", ev.SessionID, ev.Text)
	case EventSessionsChanged:
		return "sessions-changed"
	case EventPause:
		return "pause " + ev.PaneID
	case EventContinue:
		return "continue " + ev.PaneID
	case EventExit:
		return fmt.Sprintf("exit %q", ev.Text)
	case EventUnknown:
		return fmt.Sprintf("unknown %q", ev.Text)
	default:
		assert.Never("unhandled event kind in formatEvent")
		return ""
	}
}

func TestValidateSessionName(t *testing.T) {
	t.Parallel()
	for _, good := range []string{"main", "tarp-echo-123", "work_2"} {
		if err := validateSessionName(good); err != nil {
			t.Errorf("validateSessionName(%q) = %v, want nil", good, err)
		}
	}
	bad := []string{"", "-flag", "has space", "a:b", "a.b", "ctrl\nname", strings.Repeat("x", 300)}
	for _, name := range bad {
		if err := validateSessionName(name); err == nil {
			t.Errorf("validateSessionName(%q) = nil, want error", name)
		}
	}
}

func TestValidatePaneID(t *testing.T) {
	t.Parallel()
	for _, good := range []string{"%0", "%12"} {
		if err := validatePaneID(good); err != nil {
			t.Errorf("validatePaneID(%q) = %v, want nil", good, err)
		}
	}
	for _, badID := range []string{"", "%", "5", "%x", "%1 2", "@1"} {
		if err := validatePaneID(badID); err == nil {
			t.Errorf("validatePaneID(%q) = nil, want error", badID)
		}
	}
}
