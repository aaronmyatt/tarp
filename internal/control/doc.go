// Package control is the tmux control-mode client (design §4.1, Milestone 0).
//
// Slice boundary: this is the ONLY package allowed to spawn tmux or speak the
// control-mode wire protocol. It owns one `tmux -C attach-session` process per
// mirrored session, parses the notification grammar (%output, %begin/%end/
// %error, %window-add, %window-close, %exit, %pause/%continue, ...) into typed
// events, decodes octal escapes back to raw bytes, and multiplexes outgoing
// tmux commands over the client's stdin with FIFO reply matching.
//
// Concurrency rule 1 (design §10): one goroutine owns stdin (command mux),
// one owns stdout (parser); they meet only through channels.
//
// Ref: https://man.openbsd.org/tmux#CONTROL_MODE
package control
