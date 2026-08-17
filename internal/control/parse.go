package control

import (
	"strings"

	"github.com/aaronmyatt/tarp/internal/assert"
)

// replyMarker classifies the three lines that frame a command reply block.
type replyMarker int

const (
	// markerNone: not a block frame — a notification or a reply body line.
	markerNone replyMarker = iota
	// markerBegin opens a reply block (%begin <time> <cmdnum> <flags>).
	markerBegin
	// markerEnd closes a successful reply; args mirror the opening %begin.
	markerEnd
	// markerError closes a failed reply; the body lines carry the message.
	markerError
)

// trimLineEnding strips the trailing newline (and a carriage return, emitted
// when tmux's stdout is a tty) that bufio.Reader.ReadString('\n') keeps.
// Ref: https://pkg.go.dev/bufio#Reader.ReadString
func trimLineEnding(line string) string {
	line = strings.TrimSuffix(line, "\n")
	return strings.TrimSuffix(line, "\r")
}

// classifyReply returns the frame marker for line and its guard args (the
// "<time> <cmdnum> <flags>" tail). %begin/%end guard args match pairwise, and
// the reader uses that to tell a real %end apart from a reply body line that
// merely starts with the same word (e.g. capture-pane output of a pane that
// itself printed control-mode text).
func classifyReply(line string) (replyMarker, string) {
	word, rest, _ := strings.Cut(line, " ")
	switch word {
	case "%begin":
		return markerBegin, rest
	case "%end":
		return markerEnd, rest
	case "%error":
		return markerError, rest
	default:
		return markerNone, ""
	}
}

// parseNotification turns one control-mode notification line into a typed
// Event. Unmodeled notifications become EventUnknown carrying the raw line —
// the stream is never silently swallowed. Reply frames must be filtered out
// by the caller (classifyReply) before this runs.
// Grammar ref: https://man.openbsd.org/tmux#CONTROL_MODE
func parseNotification(line string) Event {
	assert.Always(line != "", "notification line must be non-empty")
	assert.Always(!strings.HasSuffix(line, "\n"), "line ending must be stripped first")

	word, rest, _ := strings.Cut(line, " ")
	switch word {
	case "%output":
		pane, data, ok := strings.Cut(rest, " ")
		if !ok {
			return Event{Kind: EventUnknown, Text: line}
		}
		return Event{Kind: EventOutput, PaneID: pane, Data: decodeOctal(data)}
	case "%window-add":
		return Event{Kind: EventWindowAdd, WindowID: rest}
	case "%window-close", "%unlinked-window-close":
		return Event{Kind: EventWindowClose, WindowID: rest}
	case "%layout-change":
		window, layout, _ := strings.Cut(rest, " ")
		return Event{Kind: EventLayoutChange, WindowID: window, Text: layout}
	case "%window-pane-changed":
		window, pane, ok := strings.Cut(rest, " ")
		if !ok {
			return Event{Kind: EventUnknown, Text: line}
		}
		return Event{Kind: EventWindowPaneChanged, WindowID: window, PaneID: pane}
	case "%session-changed":
		session, name, _ := strings.Cut(rest, " ")
		return Event{Kind: EventSessionChanged, SessionID: session, Text: name}
	case "%sessions-changed":
		return Event{Kind: EventSessionsChanged}
	case "%pause":
		return Event{Kind: EventPause, PaneID: rest}
	case "%continue":
		return Event{Kind: EventContinue, PaneID: rest}
	case "%exit":
		return Event{Kind: EventExit, Text: rest}
	default:
		return Event{Kind: EventUnknown, Text: line}
	}
}
