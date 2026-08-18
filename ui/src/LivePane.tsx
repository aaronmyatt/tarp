import { useEffect, useRef } from 'react'
import { Terminal } from '@xterm/xterm'
import { WebglAddon } from '@xterm/addon-webgl'
import '@xterm/xterm/css/xterm.css'
import { DEFAULT_FONT_SIZE, TERMINAL_INSET, observeFit } from './fit'
import { registerTerminal } from './panes'

// LivePane: one xterm.js terminal bridged to one tmux pane over the daemon's
// WebSocket (design §4.6). Geometry rule: the terminal keeps tmux's real
// cols x rows — resizing the canvas shape changes the FONT SIZE, never the
// grid, so tarp never fights tmux over pane size (`resize-pane` is not sent).
export function LivePane({
  paneId,
  uuid,
  cols,
  rows,
}: {
  paneId: string
  uuid: string
  cols: number
  rows: number
}) {
  const viewportRef = useRef<HTMLDivElement>(null)

  useEffect(() => {
    const viewport = viewportRef.current
    if (!viewport) return

    // Ref: https://xtermjs.org/docs/api/terminal/classes/terminal/
    const term = new Terminal({
      cols,
      rows,
      fontSize: DEFAULT_FONT_SIZE,
      fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Consolas, monospace',
      cursorBlink: true,
      scrollback: 5000,
      theme: { background: '#0b0e14' },
    })
    term.open(viewport)
    // Export reads the terminal's buffer straight out of this registry.
    const unregister = registerTerminal(uuid, term)
    try {
      // WebGL keeps up with output floods (design §12); DOM renderer is the
      // silent fallback where WebGL contexts are unavailable.
      term.loadAddon(new WebglAddon())
    } catch {
      /* DOM renderer fallback */
    }

    const proto = location.protocol === 'https:' ? 'wss:' : 'ws:'
    const ws = new WebSocket(`${proto}//${location.host}/ws/pane/${paneId.slice(1)}`)
    // Binary frames end-to-end; strings would re-encode.
    // Ref: https://developer.mozilla.org/en-US/docs/Web/API/WebSocket/binaryType
    ws.binaryType = 'arraybuffer'
    ws.onmessage = (ev: MessageEvent<ArrayBuffer | string>) => {
      if (typeof ev.data === 'string') term.write(ev.data)
      else term.write(new Uint8Array(ev.data))
    }
    ws.onclose = () => term.write('\r\n\x1b[2m[tarp: pane stream closed]\x1b[0m\r\n')

    // Keystrokes -> daemon -> `send-keys -H` -> pty, bytes verbatim.
    const encoder = new TextEncoder()
    const onData = term.onData((data) => {
      if (ws.readyState === WebSocket.OPEN) ws.send(encoder.encode(data))
    })

    // Keep the grid filling the shape by resizing the font, not by scaling
    // the pixels — see fit.ts for why that distinction decides whether mouse
    // selection lands on the right line.
    const stopFitting = observeFit(term, viewport)

    return () => {
      stopFitting()
      unregister()
      onData.dispose()
      ws.close()
      term.dispose()
    }
  }, [paneId, uuid, cols, rows])

  return (
    <div
      style={{
        width: '100%',
        height: '100%',
        overflow: 'hidden',
        background: '#0b0e14',
        borderRadius: 6,
        padding: TERMINAL_INSET,
        boxSizing: 'border-box',
      }}
    >
      <div ref={viewportRef} style={{ width: '100%', height: '100%', overflow: 'hidden' }} />
    </div>
  )
}
