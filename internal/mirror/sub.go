package mirror

import (
	"github.com/aaronmyatt/tarp/internal/assert"
)

// subscriberBufferChunks bounds each browser subscription. Browsers are the
// droppable consumers (design §10 rule 3): a slow tab loses its OLDEST
// chunks rather than stalling the hub or the recorder. Dropping can garble
// that tab's escape-sequence state; the M3 resync protocol repairs it.
const subscriberBufferChunks = 256

// Subscription is one browser connection's bounded view of one pane's bytes.
// C closes when the pane dies, the subscription is dropped, or the mirror
// stops.
type Subscription struct {
	// C delivers pane output chunks (shared read-only slices; do not mutate).
	C      <-chan []byte
	ch     chan []byte
	paneID string
}

// subRequest asks the hub to register a subscription; ok reports whether the
// pane exists (false → sub is nil).
type subRequest struct {
	reply  chan *Subscription
	paneID string
}

// panesRequest asks the hub for a registry snapshot.
type panesRequest struct {
	reply chan []PaneMeta
}

// NewTestSubscription fabricates a subscription over a caller-owned channel.
// It exists solely for other packages' fakes (the server's tmux-free tests);
// production subscriptions come only from Subscribe, and this constructor
// touches no mirror state — an inert seam, nothing to ship "enabled".
func NewTestSubscription(paneID string, ch chan []byte) *Subscription {
	assert.Always(paneID != "", "test subscription requires a pane id")
	assert.Always(ch != nil, "test subscription requires a channel")
	return &Subscription{C: ch, ch: ch, paneID: paneID}
}

// Subscribe registers for a pane's live bytes. Returns false if the pane is
// unknown or the mirror has stopped.
func (m *Mirror) Subscribe(paneID string) (*Subscription, bool) {
	assert.Always(paneID != "", "Subscribe requires a pane id")
	req := subRequest{paneID: paneID, reply: make(chan *Subscription, 1)}
	select {
	case m.subscribeCh <- req:
	case <-m.done:
		return nil, false
	}
	sub := <-req.reply
	return sub, sub != nil
}

// Unsubscribe detaches a subscription; its channel closes. Safe after the
// mirror has stopped (everything is closed by then anyway).
func (m *Mirror) Unsubscribe(sub *Subscription) {
	assert.Always(sub != nil, "Unsubscribe requires a subscription")
	select {
	case m.unsubCh <- sub:
	case <-m.done:
	}
}

// deliver hands one chunk to one subscription without ever blocking the hub:
// full buffer → drop the subscriber's oldest chunk, retry once.
func deliver(sub *Subscription, data []byte) {
	assert.Always(sub != nil, "deliver requires a subscription")
	assert.Always(len(data) > 0, "deliver requires bytes")
	select {
	case sub.ch <- data:
		return
	default:
	}
	select {
	case <-sub.ch: // sacrifice the oldest chunk, knowingly
	default:
	}
	select {
	case sub.ch <- data:
	default:
		// Reader raced the drain; the chunk is lost to THIS tab only. The
		// recorder path never comes through here.
	}
}
