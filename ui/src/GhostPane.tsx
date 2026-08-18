import { useCallback, useEffect, useRef, useState } from 'react'
import { Terminal } from '@xterm/xterm'
import '@xterm/xterm/css/xterm.css'
import { registerTerminal } from './panes'
import { fetchCast } from './tarp'
import type { CastEvent } from './tarp'

// GhostPane: the read-only terminal of a dead pane (design §5). By default it
// shows the death snapshot — freshest checkpoint plus cast tail — dimmed and
// marked, still scrollable and selectable. The scrubber replays the pane's
// whole recorded life instead, when its cast is still on disk.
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
  const termRef = useRef<Terminal | null>(null)
  const [events, setEvents] = useState<CastEvent[] | null>(null)
  const [position, setPosition] = useState(0)
  const [scrubbing, setScrubbing] = useState(false)

  // Mount the terminal once and paint the death snapshot into it.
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
    termRef.current = term
    // Export reads the terminal's buffer straight out of this registry.
    const unregister = registerTerminal(uuid, term)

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
      unregister()
      termRef.current = null
      resizeObserver.disconnect()
      term.dispose()
    }
  }, [uuid, cols, rows])

  // Repaint the terminal with everything the pane emitted up to `upTo`
  // seconds. Replaying from the start each time keeps the terminal's escape
  // state correct — scrubbing backwards cannot un-apply escape sequences.
  const renderUpTo = useCallback((all: CastEvent[], upTo: number) => {
    const term = termRef.current
    if (!term) return
    term.reset()
    for (const event of all) {
      if (event.at > upTo) break
      term.write(event.data)
    }
  }, [])

  const startScrubbing = async () => {
    if (events !== null) {
      setScrubbing(true)
      return
    }
    try {
      const loaded = await fetchCast(uuid)
      setEvents(loaded)
      setScrubbing(true)
      const end = loaded.length > 0 ? (loaded[loaded.length - 1]?.at ?? 0) : 0
      setPosition(end)
      renderUpTo(loaded, end)
    } catch {
      // A gc'd cast (410) or a missing one: the snapshot is all there is.
      setEvents([])
    }
  }

  const duration = events !== null && events.length > 0 ? (events[events.length - 1]?.at ?? 0) : 0
  const castMissing = events !== null && events.length === 0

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
        display: 'flex',
        flexDirection: 'column',
        // Dimmed, per design §5: unmistakably dead, still readable.
        filter: 'grayscale(0.45) brightness(0.8)',
      }}
    >
      <div style={{ flex: 1, minHeight: 0, overflow: 'hidden' }}>
        <div ref={innerRef} style={{ transformOrigin: '0 0', width: 'fit-content' }} />
      </div>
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
      <div
        style={{
          display: 'flex',
          alignItems: 'center',
          gap: 8,
          padding: '4px 6px',
          fontSize: 11,
          fontFamily: 'ui-monospace, monospace',
          color: '#9aa4b2',
        }}
      >
        {!scrubbing && (
          <button type="button" onClick={() => void startScrubbing()} style={buttonStyle}>
            {castMissing ? 'cast compacted' : '⏱ replay'}
          </button>
        )}
        {scrubbing && events !== null && (
          <>
            <input
              type="range"
              min={0}
              max={duration}
              step={duration / 500 || 0.01}
              value={position}
              onChange={(e) => {
                const next = Number(e.target.value)
                setPosition(next)
                renderUpTo(events, next)
              }}
              style={{ flex: 1 }}
              aria-label="replay position"
            />
            <span style={{ minWidth: '5.5em', textAlign: 'right' }}>
              {position.toFixed(1)}s / {duration.toFixed(1)}s
            </span>
          </>
        )}
      </div>
    </div>
  )
}

const buttonStyle = {
  background: 'transparent',
  border: '1px solid #3a4252',
  borderRadius: 4,
  color: '#9aa4b2',
  cursor: 'pointer',
  fontFamily: 'ui-monospace, monospace',
  fontSize: 11,
  padding: '2px 8px',
}
