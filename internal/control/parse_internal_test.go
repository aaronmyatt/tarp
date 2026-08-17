package control

import (
	"bytes"
	"testing"
)

func TestClassifyReply(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in     string
		guard  string
		marker replyMarker
	}{
		{"%begin 1786974317 280 0", "1786974317 280 0", markerBegin},
		{"%end 1786974317 280 0", "1786974317 280 0", markerEnd},
		{"%error 1786974321 294 1", "1786974321 294 1", markerError},
		{"%output %0 data", "", markerNone},
		{"plain reply body", "", markerNone},
		{"", "", markerNone},
	}
	for _, c := range cases {
		marker, guard := classifyReply(c.in)
		if marker != c.marker || guard != c.guard {
			t.Errorf("classifyReply(%q) = (%v, %q), want (%v, %q)", c.in, marker, guard, c.marker, c.guard)
		}
	}
}

func TestParseNotification(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want Event
	}{
		{"output", `%output %0 hi\015`, Event{Kind: EventOutput, PaneID: "%0", Data: []byte("hi\r")}},
		{"output empty data", `%output %12 `, Event{Kind: EventOutput, PaneID: "%12", Data: []byte{}}},
		{"window add", "%window-add @3", Event{Kind: EventWindowAdd, WindowID: "@3"}},
		{"window close", "%window-close @3", Event{Kind: EventWindowClose, WindowID: "@3"}},
		{"unlinked close", "%unlinked-window-close @4", Event{Kind: EventWindowClose, WindowID: "@4"}},
		{
			// %layout-change legitimately repeats the layout (visible, full).
			"layout change", "%layout-change @0 b25d,80x24,0,0,0 b25d,80x24,0,0,0 *", //nolint:dupword // tmux wire format
			Event{
				Kind: EventLayoutChange, WindowID: "@0",
				//nolint:dupword // tmux wire format repeats the layout
				Text: "b25d,80x24,0,0,0 b25d,80x24,0,0,0 *",
			},
		},
		{
			"window pane changed", "%window-pane-changed @0 %1",
			Event{Kind: EventWindowPaneChanged, WindowID: "@0", PaneID: "%1"},
		},
		{
			"session changed", "%session-changed $0 golden",
			Event{Kind: EventSessionChanged, SessionID: "$0", Text: "golden"},
		},
		{"sessions changed", "%sessions-changed", Event{Kind: EventSessionsChanged}},
		{"pause", "%pause %5", Event{Kind: EventPause, PaneID: "%5"}},
		{"continue", "%continue %5", Event{Kind: EventContinue, PaneID: "%5"}},
		{"exit", "%exit", Event{Kind: EventExit}},
		{"exit with reason", "%exit detached", Event{Kind: EventExit, Text: "detached"}},
		{"unknown", "%subscription-changed x y z", Event{Kind: EventUnknown, Text: "%subscription-changed x y z"}},
		{"output missing pane", "%output", Event{Kind: EventUnknown, Text: "%output"}},
	}
	for _, c := range cases {
		got := parseNotification(c.in)
		if !eventsEqual(got, c.want) {
			t.Errorf("%s: parseNotification(%q) = %+v, want %+v", c.name, c.in, got, c.want)
		}
	}
}

// eventsEqual compares events including the byte payload (reflect-free so the
// comparison stays obvious).
func eventsEqual(a, b Event) bool {
	return a.Kind == b.Kind && a.PaneID == b.PaneID && a.WindowID == b.WindowID &&
		a.SessionID == b.SessionID && a.Text == b.Text && bytes.Equal(a.Data, b.Data)
}
