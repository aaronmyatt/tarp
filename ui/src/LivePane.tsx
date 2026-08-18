import { useEffect, useRef } from 'react'
import { Terminal } from '@xterm/xterm'
import { WebglAddon } from '@xterm/addon-webgl'
import '@xterm/xterm/css/xterm.css'
import { registerTerminal } from './panes'

// LivePane: one xterm.js terminal bridged to one tmux pane over the daemon's
// WebSocket (design §4.6). Geometry rule: the terminal keeps tmux's real
// cols x rows — resizing the canvas shape zooms (CSS scale), it never fights
// tmux over pane size (`resize-pane` is explicitly not sent).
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
  const outerRef = useRef<HTMLDivElement>(null)
  const innerRef = useRef<HTMLDivElement>(null)

  useEffect(() => {
    const outer = outerRef.current
    const inner = innerRef.current
    if (!outer || !inner) return

    // Ref: https://xtermjs.org/docs/api/terminal/classes/terminal/
    const term = new Terminal({
      cols,
      rows,
      fontSize: 13,
      fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Consolas, monospace',
      cursorBlink: true,
      scrollback: 5000,
      theme: { background: '#0b0e14' },
    })
    term.open(inner)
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

    // Fit the fixed-geometry terminal to the (freely resizable) shape by
    // scaling, preserving aspect ratio.
    const rescale = () => {
      const el = term.element
      if (!el || el.offsetWidth === 0 || el.offsetHeight === 0) return
      const k = Math.min(outer.clientWidth / el.offsetWidth, outer.clientHeight / el.offsetHeight)
      inner.style.transform = `scale(${k})`
    }
    rescale()
    // Ref: https://developer.mozilla.org/en-US/docs/Web/API/ResizeObserver
    const resizeObserver = new ResizeObserver(rescale)
    resizeObserver.observe(outer)

    return () => {
      unregister()
      onData.dispose()
      resizeObserver.disconnect()
      ws.close()
      term.dispose()
    }
  }, [paneId, uuid, cols, rows])

  return (
    <div
      ref={outerRef}
      style={{
        width: '100%',
        height: '100%',
        overflow: 'hidden',
        background: '#0b0e14',
        borderRadius: 6,
        padding: 4,
        boxSizing: 'border-box',
      }}
    >
      <div ref={innerRef} style={{ transformOrigin: '0 0', width: 'fit-content' }} />
    </div>
  )
}
