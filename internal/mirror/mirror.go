package mirror

import (
	"context"
	"strings"
	"time"

	"github.com/aaronmyatt/tarp/internal/assert"
	"github.com/aaronmyatt/tarp/internal/control"
	"github.com/aaronmyatt/tarp/internal/record"
)

const (
	// captureTimeout bounds seed/browser capture-pane round trips.
	captureTimeout = 15 * time.Second
	// killTimeout bounds a kill-pane round trip.
	killTimeout = 10 * time.Second
	// Undertaker mode (design §4.2): checkpoint a pane after this much
	// output silence (debounced) ...
	checkpointSilence = 2 * time.Second
	// ... and at least this often while output keeps flowing.
	checkpointEvery = 30 * time.Second
	// checkpointSweepEvery is the hub's scheduling tick; it bounds how stale
	// the silence/periodic checks can be, not how often captures run.
	checkpointSweepEvery = 1 * time.Second
	// scanEvery is a slow safety-net rescan on top of the event-driven ones:
	// it refreshes pane metadata (a pane that started running vim emits no
	// topology event) and catches a death whose event tarp somehow missed.
	scanEvery = 5 * time.Second
	// maxSeedBufBytes bounds bytes buffered per pane while its scrollback
	// capture is in flight. Overflow doesn't drop live bytes — it abandons
	// the capture (pre-subscribe scrollback) instead; see handleOutput.
	maxSeedBufBytes = 16 << 20
	// maxPendingPanes bounds the stash of output for panes seen before any
	// scan has named them.
	maxPendingPanes = 64
	// maxPanes bounds the registry; far above real sessions, it makes the
	// cleanup loops provably bounded (Power of Ten rule 2).
	maxPanes = 1024
)

// Client is the slice of the control client the mirror consumes. The mirror
// is the SOLE consumer of Events() — everything downstream (recorder,
// browsers) is fed by the hub (design §3).
type Client interface {
	Command(ctx context.Context, command string) ([]string, error)
	SendKeys(ctx context.Context, paneID string, data []byte) error
	Events() <-chan control.Event
}

// Recorder receives every byte and lifecycle transition. *record.Store
// implements it; the hub goroutine is the only caller (record's contract).
type Recorder interface {
	PaneBorn(pane record.PaneRecord) error
	Output(uuid string, t time.Time, data []byte)
	PaneDied(uuid string, t time.Time) error
	// Checkpoint stores an undertaker-mode capture (design §4.2); the
	// freshest one becomes a dead pane's snapshot base.
	Checkpoint(uuid string, t time.Time, ansi []byte) error
	// PaneUpdated refreshes mutable metadata (command, cwd) so a ghost
	// records what its pane was last doing.
	PaneUpdated(uuid, command, cwd string) error
	// Adopt/Resume re-attach to a pane this data dir already knows: a daemon
	// restart must not fragment one pane into a new lifetime (and a duplicate
	// board shape) per run.
	Adopt(session, tmuxID string, pid int) (record.PaneRecord, bool)
	Resume(pane record.PaneRecord) error
	// CloseAbsent buries catalog rows left open by an earlier daemon run for
	// panes that no longer exist, so tarp cannot accumulate phantom live
	// panes across restarts.
	CloseAbsent(session string, liveUUIDs []string) error
}

// PaneMeta is the registry's public view of one live pane. (Field order is
// govet fieldalignment's.)
type PaneMeta struct {
	// FirstSeen is when the mirror first learned of the pane — not when
	// tmux created it (that fact predates the daemon for adopted panes).
	FirstSeen time.Time
	UUID      string
	TmuxID    string
	Session   string
	Command   string
	CWD       string
	PID       int
	Width     int
	Height    int
}

// Mirror is the state hub (design §4.2): one goroutine owns the pane
// registry; discovery scans and scrollback captures run in helper goroutines
// that report back as messages, so the hub never blocks on tmux and the
// control reader never deadlocks behind a full event buffer.
type Mirror struct {
	client      Client
	recorder    Recorder
	subscribeCh chan subRequest
	unsubCh     chan *Subscription
	panesCh     chan panesRequest
	scanCh      chan scanResult
	seedCh      chan seedResult
	cpCh        chan checkpointResult
	stopping    chan struct{}
	done        chan struct{}
	session     string
}

// New wires a mirror; Start launches it.
func New(client Client, recorder Recorder, session string) *Mirror {
	assert.Always(client != nil, "mirror requires a control client")
	assert.Always(recorder != nil, "mirror requires a recorder")
	assert.Always(session != "", "mirror requires a session name")
	return &Mirror{
		client:      client,
		recorder:    recorder,
		session:     session,
		subscribeCh: make(chan subRequest),
		unsubCh:     make(chan *Subscription),
		panesCh:     make(chan panesRequest),
		scanCh:      make(chan scanResult, 1),
		seedCh:      make(chan seedResult, maxPanes),
		cpCh:        make(chan checkpointResult, maxPanes),
		stopping:    make(chan struct{}),
		done:        make(chan struct{}),
	}
}

// Start launches the hub and the initial pane discovery scan.
func (m *Mirror) Start() {
	assert.Always(m.client != nil, "Start requires a wired mirror")
	go m.run()
}

// Stop halts the hub: subscriptions close, no further recorder calls are
// made. The caller then finalizes the recorder (Store.Close) and the control
// client — design §10 rule 5's shutdown order. Idempotent via channel state.
func (m *Mirror) Stop() {
	select {
	case <-m.stopping:
	default:
		close(m.stopping)
	}
	<-m.done
}

// Done closes when the hub has exited (Stop, or tmux went away).
func (m *Mirror) Done() <-chan struct{} { return m.done }

// Session is the tmux session being mirrored. It never changes for the life
// of the mirror, so no hub round trip is needed.
func (m *Mirror) Session() string {
	assert.Always(m.session != "", "mirror always knows its session")
	return m.session
}

// Panes snapshots the registry.
func (m *Mirror) Panes(ctx context.Context) ([]PaneMeta, error) {
	assert.Always(ctx != nil, "Panes requires a context")
	req := panesRequest{reply: make(chan []PaneMeta, 1)}
	select {
	case m.panesCh <- req:
	case <-m.done:
		return nil, control.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case metas := <-req.reply:
		return metas, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// SendKeys types into a pane; a passthrough to the command mux, safe from
// any goroutine.
func (m *Mirror) SendKeys(ctx context.Context, paneID string, data []byte) error {
	assert.Always(len(data) > 0, "SendKeys requires bytes")
	return m.client.SendKeys(ctx, paneID, data)
}

// Kill closes a pane in tmux.
//
// This is the one place tarp reaches into process truth, which design §1
// otherwise reserves entirely for tmux. It earns its place by symmetry:
// `tarp exhume` already creates panes, and anything that can reach this
// daemon can already type `exit` into the shell. Killing is still strictly
// destructive and irreversible, so the board asks before calling it.
//
// Killing the last pane of a window closes that window too — that is tmux's
// own behaviour, and it is how closing a "window" on the canvas works.
// Ref: https://man.openbsd.org/tmux#kill-pane
func (m *Mirror) Kill(ctx context.Context, paneID string) error {
	assert.Always(paneID != "", "Kill requires a pane id")
	assert.Always(strings.HasPrefix(paneID, "%"), "pane id must carry its sigil")
	killCtx, cancel := context.WithTimeout(ctx, killTimeout)
	defer cancel()
	_, err := m.client.Command(killCtx, "kill-pane -t "+paneID)
	return err
}

// Capture returns the pane's current visible screen with escapes — the
// browser-connect seed (the recorder's gap-free seed is the hub's business).
func (m *Mirror) Capture(ctx context.Context, paneID string) ([]byte, error) {
	assert.Always(paneID != "", "Capture requires a pane id")
	captureCtx, cancel := context.WithTimeout(ctx, captureTimeout)
	defer cancel()
	// Ref: https://man.openbsd.org/tmux#capture-pane
	lines, err := m.client.Command(captureCtx, "capture-pane -e -p -t "+paneID)
	if err != nil {
		return nil, err
	}
	return joinCaptureLines(lines), nil
}

// joinCaptureLines rebuilds a byte stream from capture-pane's reply lines.
func joinCaptureLines(lines []string) []byte {
	if len(lines) == 0 {
		return nil
	}
	joined := strings.Join(lines, "\r\n")
	out := make([]byte, 0, len(joined)+len("\r\n"))
	out = append(out, joined...)
	out = append(out, '\r', '\n')
	assert.Always(len(out) > 0, "non-empty capture joins non-empty")
	assert.Always(len(out) >= len(joined), "join never shrinks")
	return out
}
