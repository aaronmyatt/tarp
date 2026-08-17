import { useEffect, useRef } from 'react'
import { Terminal } from '@xterm/xterm'
import '@xterm/xterm/css/xterm.css'

// GhostPane: the read-only terminal of a dead pane (design §5). It renders
// the death snapshot — freshest checkpoint plus cast tail — dimmed, with a
// subtle marker; still scrollable and selectable, and the canvas around it
// is free for annotation (that part is just Excalidraw being Excalidraw).
export function GhostPane({
  uuid,
  cols,
  rows,
}: {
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

    // disableStdin: a ghost cannot be typed into; its process is gone.
    // Ref: https://xtermjs.org/docs/api/terminal/interfaces/iterminaloptions/
    const term = new Terminal({
      cols,
      rows,
      fontSize: 13,
      fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Consolas, monospace',
      disableStdin: true,
      cursorBlink: false,
      scrollback: 10000,
      theme: { background: '#0b0e14' },
    })
    term.open(inner)

    let disposed = false
    fetch(`/api/ghost/${uuid}/snapshot`)
      .then((res) => {
        if (!res.ok) throw new Error(`HTTP ${res.status}`)
        return res.arrayBuffer()
      })
      .then((buf) => {
        if (!disposed) term.write(new Uint8Array(buf))
      })
      .catch(() => {
        if (!disposed) term.write('\x1b[2m[tarp: no snapshot for this ghost]\x1b[0m')
      })

    // Same zoom-not-resize rule as LivePane: fixed cols x rows, CSS scale.
    const rescale = () => {
      const el = term.element
      if (!el || el.offsetWidth === 0 || el.offsetHeight === 0) return
      const k = Math.min(outer.clientWidth / el.offsetWidth, outer.clientHeight / el.offsetHeight)
      inner.style.transform = `scale(${k})`
    }
    rescale()
    const resizeObserver = new ResizeObserver(rescale)
    resizeObserver.observe(outer)

    return () => {
      disposed = true
      resizeObserver.disconnect()
      term.dispose()
    }
  }, [uuid, cols, rows])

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
        position: 'relative',
        // Dimmed, per design §5: unmistakably dead, still readable.
        filter: 'grayscale(0.45) brightness(0.8)',
      }}
    >
      <div ref={innerRef} style={{ transformOrigin: '0 0', width: 'fit-content' }} />
      <div
        style={{
          position: 'absolute',
          top: 6,
          right: 10,
          fontSize: 12,
          fontFamily: 'ui-monospace, monospace',
          color: '#9aa4b2',
          opacity: 0.85,
          pointerEvents: 'none',
        }}
      >
        👻 ghost
      </div>
    </div>
  )
}
