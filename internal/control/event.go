package control

// EventKind discriminates Event. A tagged-union struct instead of an
// interface hierarchy: consumers dispatch with a switch the `exhaustive`
// linter can prove covers every case, and there is no dynamic dispatch on the
// hot path (the spirit of Power of Ten rule 9).
type EventKind int

const (
	// EventOutput carries bytes a pane emitted (%output), already decoded
	// from tmux's octal escaping back to raw bytes.
	EventOutput EventKind = iota
	// EventWindowAdd is %window-add: a window was created.
	EventWindowAdd
	// EventWindowClose covers %window-close and %unlinked-window-close: a
	// window is gone. There is no per-pane obituary — the mirror slice diffs
	// list-panes on this signal (design §4.2).
	EventWindowClose
	// EventLayoutChange is %layout-change; Text holds the raw layout args.
	EventLayoutChange
	// EventWindowPaneChanged is %window-pane-changed: active pane switched.
	EventWindowPaneChanged
	// EventSessionChanged is %session-changed; Text holds the session name.
	EventSessionChanged
	// EventSessionsChanged is %sessions-changed (a session list edit).
	EventSessionsChanged
	// EventPause is %pause: tmux paused this pane's output under flow
	// control (design §4.1); the pane must be marked stalled in the UI.
	EventPause
	// EventContinue is %continue: a paused pane's output resumed.
	EventContinue
	// EventExit is %exit: the control client is detaching; Text holds the
	// reason when tmux gives one. EOF and channel close follow.
	EventExit
	// EventUnknown is any %-notification this parser does not model yet;
	// Text holds the raw line so nothing is silently swallowed.
	EventUnknown
)

// Event is one parsed control-mode notification. Only the fields relevant to
// Kind are set; all others are zero values. (Field order is govet
// fieldalignment's: pointer-bearing fields first, Kind last.)
type Event struct {
	// PaneID is tmux's pane id including the sigil, e.g. "%5".
	PaneID string
	// WindowID is tmux's window id including the sigil, e.g. "@1".
	WindowID string
	// SessionID is tmux's session id including the sigil, e.g. "$0".
	SessionID string
	// Text is the trailing textual argument: layout string, session name,
	// exit reason, or the whole raw line for EventUnknown.
	Text string
	// Data is the decoded raw byte payload (EventOutput only).
	Data []byte
	// Kind says which notification this is and which fields are meaningful.
	Kind EventKind
}
