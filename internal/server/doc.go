// Package server owns HTTP, WebSockets, and the embedded UI (design §4.4).
//
// Slice boundary: the only package that listens on a socket or serves bytes to
// a browser. Stdlib net/http (1.22+ mux patterns) for routes and the embedded
// UI; github.com/coder/websocket for WS. Per-connection read/write pumps;
// browser subscriber channels are bounded drop-oldest with client resync, so a
// slow tab can never stall the recorder (concurrency rule 3).
//
// Binds 127.0.0.1 only — this socket types into your shells; loopback IS the
// security model.
//
// Ref: https://pkg.go.dev/net/http#ServeMux
// Ref: https://pkg.go.dev/github.com/coder/websocket
package server
