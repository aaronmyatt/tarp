package server

import (
	"github.com/aaronmyatt/tarp/internal/assert"
	"github.com/aaronmyatt/tarp/internal/control"
)

// M1 NOTE: this hub is the minimal fan-out that lets one browser watch one
// pane. In M2 the mirror slice's registry becomes the single owner of pane
// state and event routing (design §4.2), and this shrinks to a thin adapter;
// the subscriber contract below (bounded, drop-oldest) is the part that stays.

const (
	// subscriberBufferChunks bounds each browser subscriber channel. A slow
	// tab drops its oldest chunks rather than stalling anything upstream
	// (design §10 rule 3); dropping mid-stream can garble that tab's escape
	// state, which the M2 resync-from-checkpoint protocol will repair.
	subscriberBufferChunks = 256
	// maxShutdownSubscribers bounds the close-out loop on hub exit.
	maxShutdownSubscribers = 1024
)

// subscriber is one browser connection's view of one pane's byte stream.
type subscriber struct {
	ch     chan []byte
	paneID string
}

// subRequest asks the hub to register sub; the hub replies on done.
type subRequest struct {
	sub  *subscriber
	done chan struct{}
}

// hub owns the paneID -> subscribers routing table. A single goroutine (run)
// owns the map; subscribe/unsubscribe/deliver all pass through its channels,
// so there is no shared-memory locking anywhere (design §10 rule 2 spirit).
type hub struct {
	events      <-chan control.Event
	subscribeCh chan subRequest
	unsubCh     chan *subscriber
	done        chan struct{} // closed when run exits (control client gone)
}

// newHub wires a hub over a control event stream; run must be started by the
// caller exactly once.
func newHub(events <-chan control.Event) *hub {
	assert.Always(events != nil, "hub requires an event stream")
	h := &hub{
		events:      events,
		subscribeCh: make(chan subRequest),
		unsubCh:     make(chan *subscriber),
		done:        make(chan struct{}),
	}
	assert.Always(h.done != nil, "hub channels must be initialized")
	return h
}

// subscribe registers a bounded drop-oldest byte stream for paneID. Returns
// false if the hub has already shut down (control client gone).
func (h *hub) subscribe(paneID string) (*subscriber, bool) {
	assert.Always(paneID != "", "subscribe requires a pane id")
	sub := &subscriber{ch: make(chan []byte, subscriberBufferChunks), paneID: paneID}
	req := subRequest{sub: sub, done: make(chan struct{})}
	select {
	case h.subscribeCh <- req:
		<-req.done
		return sub, true
	case <-h.done:
		return nil, false
	}
}

// unsubscribe removes sub; the hub closes sub.ch so the reader's range ends.
// Safe to call after hub shutdown (which already closed every channel).
func (h *hub) unsubscribe(sub *subscriber) {
	assert.Always(sub != nil, "unsubscribe requires a subscriber")
	select {
	case h.unsubCh <- sub:
	case <-h.done:
	}
}

// run is the routing loop and single owner of the subscriber table.
// Deliberately non-terminating until the event stream closes (Power of Ten
// rule 2's process-lifetime exception).
func (h *hub) run() {
	subs := make(map[string]map[*subscriber]struct{})
	total := 0
	for {
		select {
		case ev, open := <-h.events:
			if !open {
				h.shutdown(subs, total)
				return
			}
			route(subs, ev)
		case req := <-h.subscribeCh:
			addSubscriber(subs, req)
			total++
		case sub := <-h.unsubCh:
			if removeSubscriber(subs, sub) {
				total--
			}
		}
	}
}

// route fans one event's bytes out to the pane's subscribers.
func route(subs map[string]map[*subscriber]struct{}, ev control.Event) {
	assert.Always(subs != nil, "route requires the subscriber table")
	if ev.Kind != control.EventOutput {
		return // lifecycle events become mirror's business in M2
	}
	assert.Always(ev.PaneID != "", "output events carry a pane id")
	for sub := range subs[ev.PaneID] {
		deliver(sub, ev.Data)
	}
}

// addSubscriber registers req's subscriber and releases the caller.
func addSubscriber(subs map[string]map[*subscriber]struct{}, req subRequest) {
	assert.Always(req.sub != nil, "subscribe request carries a subscriber")
	assert.Always(req.done != nil, "subscribe request carries a done channel")
	if subs[req.sub.paneID] == nil {
		subs[req.sub.paneID] = make(map[*subscriber]struct{})
	}
	subs[req.sub.paneID][req.sub] = struct{}{}
	close(req.done)
}

// removeSubscriber drops sub and closes its channel; false if unknown
// (e.g. already closed out by shutdown).
func removeSubscriber(subs map[string]map[*subscriber]struct{}, sub *subscriber) bool {
	assert.Always(sub != nil, "removeSubscriber requires a subscriber")
	if _, member := subs[sub.paneID][sub]; !member {
		return false
	}
	delete(subs[sub.paneID], sub)
	close(sub.ch)
	return true
}

// shutdown closes every subscriber channel so their range loops end.
func (h *hub) shutdown(subs map[string]map[*subscriber]struct{}, total int) {
	assert.Always(subs != nil, "shutdown requires the subscriber table")
	assert.Alwaysf(total <= maxShutdownSubscribers, "subscriber count %d exceeds bound", total)
	closed := 0
	for _, paneSubs := range subs { // bounded: table size asserted above
		for sub := range paneSubs {
			close(sub.ch)
			closed++
		}
	}
	assert.Alwaysf(closed == total, "closed %d subscribers, tracked %d", closed, total)
	close(h.done)
}

// deliver hands one chunk to one subscriber without ever blocking the hub:
// on a full buffer it drops the subscriber's OLDEST chunk (design §10 rule
// 3) and retries once. The event's Data slice is shared read-only among
// subscribers; nothing downstream mutates it.
func deliver(sub *subscriber, data []byte) {
	assert.Always(sub != nil, "deliver requires a subscriber")
	assert.Always(data != nil, "deliver requires a payload")
	select {
	case sub.ch <- data:
		return
	default:
	}
	select {
	case <-sub.ch: // drop oldest; M2's resync marker will tell the client
	default:
	}
	select {
	case sub.ch <- data:
	default:
		// Only reachable if the reader raced a drain in between; either way
		// the hub must not block, and the chunk is sacrificed knowingly.
	}
}
