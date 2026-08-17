//go:build ui

// Package ui carries the browser app (React + Excalidraw + xterm.js) — the
// only non-Go code in tarp (design §4.6). It is a build-time input, not a
// runtime service: `make ui` builds dist/ with Vite, and this file bakes it
// into the binary. Without the `ui` build tag the stub in embed_stub.go
// serves instructions instead, so plain `go build ./...` never needs npm.
package ui

import (
	"embed"
	"io/fs"

	"github.com/aaronmyatt/tarp/internal/assert"
)

// all: includes dot-prefixed files Vite may emit.
// Ref: https://pkg.go.dev/embed
//
//go:embed all:dist
var dist embed.FS

// Dist returns the built UI rooted at its index.html.
func Dist() fs.FS {
	sub, err := fs.Sub(dist, "dist")
	assert.Always(err == nil, "embedded dist must contain its own root")
	assert.Always(sub != nil, "embedded UI filesystem must exist")
	return sub
}
