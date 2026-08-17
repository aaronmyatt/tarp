//go:build !ui

// Package ui (stub build): the real package comment lives in embed.go, which
// this file replaces when the binary is built without the `ui` tag.
package ui

import (
	"io/fs"
	"testing/fstest"

	"github.com/aaronmyatt/tarp/internal/assert"
)

// stub is served when the binary was built without the `ui` tag: the API and
// WebSocket endpoints are fully live (that is what the Vite dev proxy talks
// to); only the baked-in page is missing.
const stub = `<!doctype html>
<meta charset="utf-8">
<title>tarp (UI not embedded)</title>
<style>body{font:16px/1.6 ui-monospace,monospace;max-width:42rem;margin:4rem auto;padding:0 1rem}</style>
<h1>tarp daemon is running</h1>
<p>This binary was built without the embedded UI. Either:</p>
<ul>
<li>build it in: <code>make build-full</code>
    (runs the Vite build, then <code>go build -tags ui</code>), or</li>
<li>develop against this daemon: <code>cd ui && npm install && npm run dev</code>,
    then open the printed Vite URL — <code>/api</code> and <code>/ws</code>
    are proxied here.</li>
</ul>
<p>The API is live either way: <a href="/api/panes">/api/panes</a></p>
`

// Dist returns a one-page filesystem explaining how to get the real UI.
// (testing/fstest is ordinary stdlib and legal outside tests; MapFS is the
// smallest correct fs.FS. Ref: https://pkg.go.dev/testing/fstest#MapFS)
func Dist() fs.FS {
	mapFS := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte(stub)}}
	assert.Always(len(mapFS) == 1, "stub serves exactly one page")
	assert.Always(len(stub) > 0, "stub page must not be empty")
	return mapFS
}
