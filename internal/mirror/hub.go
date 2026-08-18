package mirror

import (
	"time"

	"github.com/google/uuid"

	"github.com/aaronmyatt/tarp/internal/assert"
	"github.com/aaronmyatt/tarp/internal/control"
	"github.com/aaronmyatt/tarp/internal/record"
)

// bufChunk is one timestamped output write held during seeding.
type bufChunk struct {
	t    time.Time
	data []byte
}

// pane is the hub's private state for one live pane. (Field order is govet
// fieldalignment's.)
type pane struct {
	subs map[*Subscription]struct{}
	// Seeding (design §4.2, "seeding without gaps"): live output is buffered
	// in seedBuf while capture-pane fetches scrollback; on arrival the cast
	// gets scrollback first, then the buffer. seedAbandoned marks a buffer
	// overflow: the buffer was flushed early and the capture, when it lands,
	// is discarded — live bytes always outrank pre-subscribe history.
	seedBuf []bufChunk
	// Undertaker-mode bookkeeping (design §4.2): dirty means output since
	// the last checkpoint; cpStartOutput freezes lastOutput at capture
	// launch so output racing the capture keeps the pane dirty.
	lastOutput     time.Time
	lastCheckpoint time.Time
	cpStartOutput  time.Time
	meta           PaneMeta
	seedBufBytes   int
	seeding        bool
	seedAbandoned  bool
	dirty          bool
	cpInFlight     bool
	// dying: death was detected while the capture was still in flight; the
	// recorder close-out waits for the seed to resolve so bytes stay ordered.
	dying bool
}

// hubState is everything the hub goroutine owns. No other goroutine touches
// any of it (design §10 rule 2).
type hubState struct {
	panes        map[string]*pane      // by tmux id
	pending      map[string][]bufChunk // output for panes no scan has named yet
	lastScan     time.Time
	pendingBytes int
	scanInFlight bool
	scanDirty    bool
	// catalogReconciled: the one-shot sweep of rows left open by an earlier
	// daemon run has already happened.
	catalogReconciled bool
}

// run is the hub: a process-lifetime loop (Power of Ten rule 2 exception)
// ending on Stop or on the control event stream closing.
func (m *Mirror) run() {
	st := &hubState{panes: make(map[string]*pane), pending: make(map[string][]bufChunk)}
	m.startScan(st)
	sweep := time.NewTicker(checkpointSweepEvery)
	defer sweep.Stop()
	for {
		select {
		case ev, open := <-m.client.Events():
			if !open {
				m.shutdown(st)
				return
			}
			m.handleEvent(st, ev)
		case res := <-m.scanCh:
			m.handleScan(st, res)
		case res := <-m.seedCh:
			m.handleSeed(st, res)
		case res := <-m.cpCh:
			m.handleCheckpoint(st, res)
		case <-sweep.C:
			m.sweepCheckpoints(st)
		case req := <-m.subscribeCh:
			m.handleSubscribe(st, req)
		case sub := <-m.unsubCh:
			m.handleUnsubscribe(st, sub)
		case req := <-m.panesCh:
			req.reply <- snapshot(st)
		case <-m.stopping:
			m.shutdown(st)
			return
		}
	}
}

// handleEvent routes one control notification.
func (m *Mirror) handleEvent(st *hubState, ev control.Event) {
	assert.Always(st != nil, "handleEvent requires hub state")
	switch ev.Kind {
	case control.EventOutput:
		m.handleOutput(st, ev)
	case control.EventWindowAdd, control.EventWindowClose, control.EventLayoutChange,
		control.EventWindowPaneChanged, control.EventSessionChanged, control.EventSessionsChanged:
		// Any topology hint → rescan; there is no reliable per-pane obituary
		// or birth announcement across tmux versions (design §4.2).
		m.startScan(st)
	case control.EventExit, control.EventPause, control.EventContinue, control.EventUnknown:
		// %exit is followed by the event stream closing, which is handled in
		// run; pause handling (flow control UI) is future work (design §4.1).
	default:
		assert.Never("unhandled event kind in mirror hub")
	}
}

// handleOutput is the hot path: every byte every pane emits comes through
// here exactly once, with the recorder as the priority consumer.
func (m *Mirror) handleOutput(st *hubState, ev control.Event) {
	assert.Always(ev.PaneID != "", "output events carry a pane id")
	if len(ev.Data) == 0 {
		return
	}
	now := time.Now()
	p := st.panes[ev.PaneID]
	if p == nil {
		m.stashPending(st, ev, now)
		return
	}
	p.lastOutput = now
	p.dirty = true
	if p.seeding {
		p.seedBuf = append(p.seedBuf, bufChunk{t: now, data: ev.Data})
		p.seedBufBytes += len(ev.Data)
		if p.seedBufBytes > maxSeedBufBytes {
			// Flood during capture: flush live bytes now, discard the
			// capture later. Loses pre-daemon scrollback, never live bytes.
			m.flushSeedBuf(p)
			p.seeding = false
			p.seedAbandoned = true
		}
	} else {
		m.recorder.Output(p.meta.UUID, now, ev.Data)
	}
	for sub := range p.subs {
		deliver(sub, ev.Data)
	}
}

// stashPending buffers output for a pane no scan has named yet (it will be
// inside the pane's capture too, so on birth it seeds the buffer — duplicate
// bytes are possible, lost bytes are not) and triggers discovery.
func (m *Mirror) stashPending(st *hubState, ev control.Event, now time.Time) {
	assert.Always(st.pending != nil, "hub state must carry the pending stash")
	if len(st.pending) >= maxPendingPanes || st.pendingBytes > maxSeedBufBytes {
		return // stash full: the capture at birth still covers these bytes
	}
	st.pending[ev.PaneID] = append(st.pending[ev.PaneID], bufChunk{t: now, data: ev.Data})
	st.pendingBytes += len(ev.Data)
	m.startScan(st)
}

// handleScan reconciles the registry against a fresh list-panes truth.
func (m *Mirror) handleScan(st *hubState, res scanResult) {
	assert.Always(st.scanInFlight, "scan result without a scan in flight")
	st.scanInFlight = false
	if res.err == nil {
		m.reconcile(st, res.panes)
		m.reconcileCatalog(st)
	}
	if st.scanDirty {
		st.scanDirty = false
		m.startScan(st)
	}
}

// reconcile births new panes and buries vanished ones.
func (m *Mirror) reconcile(st *hubState, scanned []scannedPane) {
	assert.Alwaysf(len(scanned) <= maxPanes, "scan returned %d panes", len(scanned))
	alive := make(map[string]scannedPane, len(scanned))
	for _, sp := range scanned {
		alive[sp.tmuxID] = sp
		p := st.panes[sp.tmuxID]
		if p == nil {
			m.birth(st, sp)
			continue
		}
		m.refresh(p, sp)
	}
	for tmuxID, p := range st.panes { // bounded: registry <= maxPanes
		if _, ok := alive[tmuxID]; !ok && !p.dying {
			m.bury(st, p)
		}
	}
}

// refresh updates a known pane's mutable facts from a scan. Size changes
// stay registry-only (the cast header records the size at birth); a changed
// command or cwd is persisted so the pane's ghost says what it was last
// doing. Panes are commonly first scanned mid-fork, still reporting the
// forking process, so this is the normal path to an accurate name.
func (m *Mirror) refresh(p *pane, sp scannedPane) {
	assert.Always(p != nil, "refresh requires a registered pane")
	assert.Always(p.meta.TmuxID == sp.tmuxID, "refresh must match the same pane")
	p.meta.Width = sp.width
	p.meta.Height = sp.height
	p.meta.PID = sp.pid
	if p.meta.Command == sp.command && p.meta.CWD == sp.cwd {
		return
	}
	p.meta.Command = sp.command
	p.meta.CWD = sp.cwd
	// Metadata is cosmetic next to the cast; a failed update dims a future
	// ghost's label without endangering any recorded byte.
	_ = m.recorder.PaneUpdated(p.meta.UUID, sp.command, sp.cwd)
}

// reconcileCatalog runs once, after the first scan has established what is
// actually alive: every row this session left open in an earlier daemon run
// belongs to a pane that has since died unwatched. Doing it here rather than
// at startup is deliberate — only a completed scan knows the live set.
func (m *Mirror) reconcileCatalog(st *hubState) {
	assert.Always(st != nil, "catalog reconciliation requires hub state")
	if st.catalogReconciled {
		return
	}
	st.catalogReconciled = true
	live := make([]string, 0, len(st.panes))
	for _, p := range st.panes { // bounded by maxPanes
		live = append(live, p.meta.UUID)
	}
	// A tidy catalog is worth an attempt, never a crash: the recordings
	// themselves are unaffected either way.
	_ = m.recorder.CloseAbsent(m.session, live)
}

// birth registers a pane: recorder row + cast first, then the gap-free seed
// dance — subscribe (we already are, hub sees all events), buffer, capture.
// A pane the catalog already knows (a daemon restart, not a new pane) is
// ADOPTED: same uuid, same cast, so its board shape and history continue.
func (m *Mirror) birth(st *hubState, sp scannedPane) {
	assert.Alwaysf(len(st.panes) < maxPanes, "registry full at %d panes", len(st.panes))
	now := time.Now()
	adopted, resumed := m.recorder.Adopt(m.session, sp.tmuxID, sp.pid)
	p := &pane{
		meta: PaneMeta{
			UUID: uuid.NewString(), TmuxID: sp.tmuxID, Session: m.session,
			Command: sp.command, CWD: sp.cwd, PID: sp.pid,
			Width: sp.width, Height: sp.height, FirstSeen: now,
		},
		subs:           make(map[*Subscription]struct{}),
		seeding:        true,
		seedBuf:        st.pending[sp.tmuxID], // output that beat the scan; also in the capture
		lastCheckpoint: now,                   // "since birth", so the periodic clock starts sane
	}
	if resumed {
		p.meta.UUID = adopted.UUID
		p.meta.FirstSeen = adopted.Born
	}
	for _, c := range p.seedBuf { // bounded by maxSeedBufBytes stash cap
		p.seedBufBytes += len(c.data)
		st.pendingBytes -= len(c.data)
	}
	delete(st.pending, sp.tmuxID)
	m.registerPane(p, sp, resumed, adopted, now)
	st.panes[sp.tmuxID] = p
	m.startSeedCapture(sp.tmuxID, p.meta.UUID)
}

// registerPane opens the pane's recording, resuming an existing cast when the
// pane was adopted. Recording is not optional (design §4.3): a pane tarp
// cannot record is a broken invariant, and tarp dies loudly rather than
// mirror without memory. The one tolerated failure is a resume whose cast has
// been gc'd out from under it — then the pane starts a fresh lifetime.
func (m *Mirror) registerPane(
	p *pane, sp scannedPane, resumed bool, adopted record.PaneRecord, now time.Time,
) {
	assert.Always(p != nil, "registerPane requires a pane")
	if resumed {
		if err := m.recorder.Resume(adopted); err == nil {
			return
		}
		p.meta.UUID = uuid.NewString() // the old cast is gone; this is a new life
		p.meta.FirstSeen = now
	}
	err := m.recorder.PaneBorn(record.PaneRecord{
		UUID: p.meta.UUID, TmuxID: sp.tmuxID, Session: m.session, Command: sp.command,
		CWD: sp.cwd, Width: sp.width, Height: sp.height, Born: p.meta.FirstSeen, PID: sp.pid,
	})
	assert.Alwaysf(err == nil, "recorder refused pane %s: %v", sp.tmuxID, err)
}

// bury finalizes a dead pane. If its seed capture is still in flight the
// recorder close-out is deferred to handleSeed so cast ordering holds;
// browser subscriptions end immediately either way.
func (m *Mirror) bury(st *hubState, p *pane) {
	assert.Always(p != nil, "bury requires a pane")
	for sub := range p.subs { // bounded by subscriber count
		close(sub.ch)
	}
	p.subs = make(map[*Subscription]struct{})
	if p.seeding {
		p.dying = true
		return
	}
	m.finalizeDeath(st, p)
}

// finalizeDeath closes the cast and drops the pane from the registry.
func (m *Mirror) finalizeDeath(st *hubState, p *pane) {
	assert.Always(!p.seeding, "finalize only after seeding resolved")
	if err := m.recorder.PaneDied(p.meta.UUID, time.Now()); err != nil {
		// The cast is still on disk (possibly missing its final fsync); the
		// registry must not wedge on a disk error at death.
		_ = err
	}
	delete(st.panes, p.meta.TmuxID)
}

// handleSeed splices a finished scrollback capture: scrollback first, then
// the buffered live bytes — the §4.2 ordering that cannot lose bytes.
func (m *Mirror) handleSeed(st *hubState, res seedResult) {
	p := st.panes[res.tmuxID]
	if p == nil || p.meta.UUID != res.uuid {
		return // pane already finalized (abandon+death race); capture is moot
	}
	if p.seeding {
		if res.err == nil && len(res.scrollback) > 0 {
			m.recorder.Output(p.meta.UUID, res.start, res.scrollback)
		}
		m.flushSeedBuf(p)
		p.seeding = false
	} else {
		assert.Always(p.seedAbandoned, "non-seeding pane got a seed it didn't abandon")
	}
	if p.dying {
		m.finalizeDeath(st, p)
	}
}

// flushSeedBuf hands the buffered live bytes to the recorder, in order.
func (m *Mirror) flushSeedBuf(p *pane) {
	assert.Always(p.seeding, "flush only while seeding")
	for _, chunk := range p.seedBuf { // bounded by maxSeedBufBytes
		m.recorder.Output(p.meta.UUID, chunk.t, chunk.data)
	}
	p.seedBuf = nil
	p.seedBufBytes = 0
}

// sweepCheckpoints launches undertaker-mode captures (design §4.2): a pane
// is checkpointed once its output has been silent for checkpointSilence
// (debounced — an unchanged screen is never re-captured) or has been running
// hot for checkpointEvery. Single-flight per pane.
func (m *Mirror) sweepCheckpoints(st *hubState) {
	assert.Always(st != nil, "sweep requires hub state")
	assert.Alwaysf(len(st.panes) <= maxPanes, "registry overflow: %d", len(st.panes))
	now := time.Now()
	if now.Sub(st.lastScan) >= scanEvery {
		m.startScan(st) // safety-net rescan; single-flight, so this coalesces
	}
	for _, p := range st.panes { // bounded by maxPanes (asserted)
		if !p.dirty || p.cpInFlight || p.seeding || p.dying {
			continue
		}
		silent := now.Sub(p.lastOutput) >= checkpointSilence
		overdue := now.Sub(p.lastCheckpoint) >= checkpointEvery
		if !silent && !overdue {
			continue
		}
		p.cpInFlight = true
		p.cpStartOutput = p.lastOutput
		m.startCheckpointCapture(p.meta.TmuxID, p.meta.UUID)
	}
}

// handleCheckpoint stores a finished capture. Results for panes that died or
// were reborn meanwhile are dropped: their death snapshot already settled.
func (m *Mirror) handleCheckpoint(st *hubState, res checkpointResult) {
	p := st.panes[res.tmuxID]
	if p == nil || p.meta.UUID != res.uuid {
		return
	}
	assert.Always(p.cpInFlight, "checkpoint result without a capture in flight")
	p.cpInFlight = false
	if res.err != nil {
		return // pane may be mid-death; the next sweep retries if it lives
	}
	// A checkpoint that fails to store only dims a future ghost; unlike the
	// cast path it does not break the never-lose-bytes invariant.
	_ = m.recorder.Checkpoint(p.meta.UUID, res.t, res.ansi)
	p.lastCheckpoint = res.t
	p.dirty = p.lastOutput.After(p.cpStartOutput)
}

// handleSubscribe attaches a browser to a pane's byte stream.
func (m *Mirror) handleSubscribe(st *hubState, req subRequest) {
	assert.Always(req.reply != nil, "subscribe request carries a reply channel")
	p := st.panes[req.paneID]
	if p == nil {
		req.reply <- nil
		return
	}
	ch := make(chan []byte, subscriberBufferChunks)
	sub := &Subscription{C: ch, ch: ch, paneID: req.paneID}
	p.subs[sub] = struct{}{}
	req.reply <- sub
}

// handleUnsubscribe detaches a subscription if it is still attached.
func (m *Mirror) handleUnsubscribe(st *hubState, sub *Subscription) {
	assert.Always(sub != nil, "unsubscribe requires a subscription")
	p := st.panes[sub.paneID]
	if p == nil {
		return // pane died; bury already closed the channel
	}
	if _, member := p.subs[sub]; member {
		delete(p.subs, sub)
		close(sub.ch)
	}
}

// shutdown ends every subscription and signals done. Cast finalization is
// NOT here: panes outliving the daemon are not dead (Store.Close flushes
// their casts without marking death).
func (m *Mirror) shutdown(st *hubState) {
	assert.Alwaysf(len(st.panes) <= maxPanes, "registry overflow: %d", len(st.panes))
	for _, p := range st.panes { // bounded by maxPanes (asserted)
		for sub := range p.subs {
			close(sub.ch)
		}
		p.subs = nil
	}
	close(m.done)
}

// snapshot copies the registry for Panes().
func snapshot(st *hubState) []PaneMeta {
	assert.Always(st != nil, "snapshot requires hub state")
	assert.Alwaysf(len(st.panes) <= maxPanes, "registry overflow: %d", len(st.panes))
	metas := make([]PaneMeta, 0, len(st.panes))
	for _, p := range st.panes {
		metas = append(metas, p.meta)
	}
	return metas
}
