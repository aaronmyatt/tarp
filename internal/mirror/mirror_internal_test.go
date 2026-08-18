package mirror

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aaronmyatt/tarp/internal/control"
	"github.com/aaronmyatt/tarp/internal/record"
)

// fakeClient scripts tmux: the test feeds scan/capture replies through
// channels, controlling exactly when discovery and seeding complete.
type fakeClient struct {
	events chan control.Event
	scans  chan []string
	caps   chan []string
}

func newFakeClient() *fakeClient {
	return &fakeClient{
		events: make(chan control.Event, 256),
		scans:  make(chan []string, 8),
		caps:   make(chan []string, 8),
	}
}

func (f *fakeClient) Command(ctx context.Context, command string) ([]string, error) {
	var source chan []string
	switch {
	case strings.HasPrefix(command, "list-panes"):
		source = f.scans
	case strings.HasPrefix(command, "capture-pane"):
		source = f.caps
	default:
		return nil, nil
	}
	select {
	case reply := <-source:
		return reply, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (f *fakeClient) SendKeys(_ context.Context, _ string, _ []byte) error { return nil }
func (f *fakeClient) Events() <-chan control.Event                         { return f.events }

// recorderOp is one recorded Recorder call, in call order.
type recorderOp struct {
	kind string // born | output | died
	uuid string
	data []byte
}

// fakeRecorder logs calls; the mutex is for test-side reads (the mirror
// itself calls from one goroutine, per the Recorder contract).
type fakeRecorder struct {
	ops []recorderOp
	mu  sync.Mutex
}

func (r *fakeRecorder) PaneBorn(p record.PaneRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ops = append(r.ops, recorderOp{kind: "born", uuid: p.UUID})
	return nil
}

func (r *fakeRecorder) Output(uuid string, _ time.Time, data []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ops = append(r.ops, recorderOp{kind: "output", uuid: uuid, data: data})
}

func (r *fakeRecorder) PaneDied(uuid string, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ops = append(r.ops, recorderOp{kind: "died", uuid: uuid})
	return nil
}

func (r *fakeRecorder) Checkpoint(uuid string, _ time.Time, ansi []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ops = append(r.ops, recorderOp{kind: "checkpoint", uuid: uuid, data: ansi})
	return nil
}

// Adopt/Resume: the fake never adopts, so unit tests exercise fresh births.
// Adoption itself is covered by the record slice and the integration test.
func (r *fakeRecorder) Adopt(_, _ string, _ int) (record.PaneRecord, bool) {
	return record.PaneRecord{}, false
}

func (r *fakeRecorder) Resume(pane record.PaneRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ops = append(r.ops, recorderOp{kind: "resumed", uuid: pane.UUID})
	return nil
}

func (r *fakeRecorder) CloseAbsent(_ string, liveUUIDs []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ops = append(r.ops, recorderOp{kind: "reconciled", data: []byte(strings.Join(liveUUIDs, ","))})
	return nil
}

func (r *fakeRecorder) PaneUpdated(uuid, command, _ string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ops = append(r.ops, recorderOp{kind: "updated", uuid: uuid, data: []byte(command)})
	return nil
}

func (r *fakeRecorder) snapshot() []recorderOp {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recorderOp(nil), r.ops...)
}

// eventually polls cond until it holds or the deadline passes.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	const maxPolls = 500
	for range maxPolls { // bounded wait (Power of Ten rule 2)
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

const scanLinePane0 = "%0 100 80 24 zsh /tmp"

func startMirror(t *testing.T) (*Mirror, *fakeClient, *fakeRecorder) {
	t.Helper()
	client := newFakeClient()
	rec := &fakeRecorder{}
	m := New(client, rec, "t")
	m.Start()
	t.Cleanup(m.Stop)
	return m, client, rec
}

func TestSeedSpliceOrdering(t *testing.T) {
	t.Parallel()
	m, client, rec := startMirror(t)

	client.scans <- []string{scanLinePane0}
	eventually(t, "pane registered", func() bool {
		metas, err := m.Panes(t.Context())
		return err == nil && len(metas) == 1
	})

	// Live output lands while the capture is still in flight (unanswered).
	client.events <- control.Event{Kind: control.EventOutput, PaneID: "%0", Data: []byte("live-1 ")}
	client.events <- control.Event{Kind: control.EventOutput, PaneID: "%0", Data: []byte("live-2")}
	client.caps <- []string{"old scrollback"}

	eventually(t, "splice complete", func() bool { return len(rec.snapshot()) >= 4 })
	ops := rec.snapshot()
	if ops[0].kind != "born" {
		t.Fatalf("ops[0] = %+v, want born", ops[0])
	}
	var stream bytes.Buffer
	for _, op := range ops[1:] {
		if op.kind == "output" {
			stream.Write(op.data)
		}
	}
	// The §4.2 contract: scrollback FIRST, then the buffered live bytes, in
	// arrival order. Nothing lost.
	want := "old scrollback\r\nlive-1 live-2"
	if stream.String() != want {
		t.Errorf("recorded stream = %q, want %q", stream.String(), want)
	}
}

func TestOutputBeforeScanIsNotLost(t *testing.T) {
	t.Parallel()
	m, client, rec := startMirror(t)

	// Bytes arrive before any scan names the pane: stashed, then spliced
	// after the scrollback once the pane is born.
	client.events <- control.Event{Kind: control.EventOutput, PaneID: "%0", Data: []byte("early-bytes")}
	client.scans <- []string{scanLinePane0}
	eventually(t, "pane registered", func() bool {
		metas, err := m.Panes(t.Context())
		return err == nil && len(metas) == 1
	})
	client.caps <- []string{"scrollback"}

	eventually(t, "early bytes recorded", func() bool {
		var stream bytes.Buffer
		for _, op := range rec.snapshot() {
			if op.kind == "output" {
				stream.Write(op.data)
			}
		}
		return stream.String() == "scrollback\r\nearly-bytes"
	})
}

func TestDeathFinalizesAndClosesSubscribers(t *testing.T) {
	t.Parallel()
	m, client, rec := startMirror(t)

	client.scans <- []string{scanLinePane0}
	eventually(t, "pane registered", func() bool {
		metas, err := m.Panes(t.Context())
		return err == nil && len(metas) == 1
	})
	client.caps <- []string{} // empty scrollback; seeding resolves
	eventually(t, "seeding resolved", func() bool {
		// Live output flows straight to the recorder only after seeding.
		client.events <- control.Event{Kind: control.EventOutput, PaneID: "%0", Data: []byte("x")}
		ops := rec.snapshot()
		return len(ops) > 0 && ops[len(ops)-1].kind == "output"
	})

	sub, ok := m.Subscribe("%0")
	if !ok {
		t.Fatal("Subscribe on a live pane failed")
	}

	// A topology event triggers a rescan; the empty scan is the obituary.
	client.events <- control.Event{Kind: control.EventWindowClose, WindowID: "@0"}
	client.scans <- []string{}

	eventually(t, "pane died", func() bool {
		ops := rec.snapshot()
		return len(ops) > 0 && ops[len(ops)-1].kind == "died"
	})
	eventually(t, "subscription closed", func() bool {
		select {
		case _, open := <-sub.C:
			return !open
		default:
			return false
		}
	})
	metas, err := m.Panes(t.Context())
	if err != nil || len(metas) != 0 {
		t.Errorf("registry after death = %v panes (err %v), want 0", len(metas), err)
	}
}

func TestSubscribeDeliversLiveBytes(t *testing.T) {
	t.Parallel()
	m, client, _ := startMirror(t)

	client.scans <- []string{scanLinePane0}
	eventually(t, "pane registered", func() bool {
		metas, err := m.Panes(t.Context())
		return err == nil && len(metas) == 1
	})
	client.caps <- []string{}

	sub, ok := m.Subscribe("%0")
	if !ok {
		t.Fatal("Subscribe failed")
	}
	client.events <- control.Event{Kind: control.EventOutput, PaneID: "%0", Data: []byte("to-browser")}
	select {
	case data := <-sub.C:
		if string(data) != "to-browser" {
			t.Errorf("subscription got %q, want to-browser", data)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("subscription never received bytes")
	}

	if _, ok := m.Subscribe("%99"); ok {
		t.Error("Subscribe on unknown pane succeeded")
	}
}

func TestCheckpointAfterSilence(t *testing.T) {
	t.Parallel()
	m, client, rec := startMirror(t)

	client.scans <- []string{scanLinePane0}
	eventually(t, "pane registered", func() bool {
		metas, err := m.Panes(t.Context())
		return err == nil && len(metas) == 1
	})
	client.caps <- []string{} // seed resolves with empty scrollback

	// Output makes the pane dirty; after checkpointSilence of quiet the
	// sweep must launch an undertaker capture (the next caps reply).
	client.events <- control.Event{Kind: control.EventOutput, PaneID: "%0", Data: []byte("activity")}
	client.caps <- []string{"CHECKPOINT-SCREEN"}

	eventually(t, "checkpoint recorded", func() bool {
		for _, op := range rec.snapshot() {
			if op.kind == "checkpoint" && strings.Contains(string(op.data), "CHECKPOINT-SCREEN") {
				return true
			}
		}
		return false
	})

	// A clean (non-dirty) pane must not be re-captured: no further capture
	// request should be consumed while the pane stays silent.
	client.caps <- []string{"MUST-NOT-BE-CONSUMED"}
	time.Sleep(2 * checkpointSweepEvery)
	for _, op := range rec.snapshot() {
		if op.kind == "checkpoint" && strings.Contains(string(op.data), "MUST-NOT-BE-CONSUMED") {
			t.Fatal("clean pane was re-checkpointed")
		}
	}
}

func TestMetadataRefreshOnRescan(t *testing.T) {
	t.Parallel()
	m, client, rec := startMirror(t)

	// First sight catches the pane mid-fork, still reporting "tmux".
	client.scans <- []string{"%0 100 80 24 tmux /tmp"}
	eventually(t, "pane registered", func() bool {
		metas, err := m.Panes(t.Context())
		return err == nil && len(metas) == 1 && metas[0].Command == "tmux"
	})
	client.caps <- []string{}

	// A later scan sees the real command; the registry and catalog follow.
	client.events <- control.Event{Kind: control.EventWindowAdd, WindowID: "@1"}
	client.scans <- []string{"%0 100 90 30 vim /work"}
	eventually(t, "metadata refreshed", func() bool {
		metas, err := m.Panes(t.Context())
		if err != nil || len(metas) != 1 {
			return false
		}
		return metas[0].Command == "vim" && metas[0].CWD == "/work" &&
			metas[0].Width == 90 && metas[0].Height == 30
	})
	eventually(t, "catalog told about the new command", func() bool {
		for _, op := range rec.snapshot() {
			if op.kind == "updated" && string(op.data) == "vim" {
				return true
			}
		}
		return false
	})

	// The pane must not be re-born by the rescan: one cast, not two.
	births := 0
	for _, op := range rec.snapshot() {
		if op.kind == "born" {
			births++
		}
	}
	if births != 1 {
		t.Errorf("births = %d, want exactly 1 across rescans", births)
	}
}

func TestParseScanLine(t *testing.T) {
	t.Parallel()
	sp, ok := parseScanLine("%3 4242 120 40 nvim /Users/oya/My Stuff")
	if !ok || sp.tmuxID != "%3" || sp.pid != 4242 || sp.width != 120 || sp.cwd != "/Users/oya/My Stuff" {
		t.Errorf("parseScanLine = (%+v, %v)", sp, ok)
	}
	for _, bad := range []string{"", "%3 x 80 24 zsh /", "@1 1 80 24 zsh /", "%3 1 80 24 zsh"} {
		if _, ok := parseScanLine(bad); ok {
			t.Errorf("parseScanLine(%q) accepted malformed line", bad)
		}
	}
}
