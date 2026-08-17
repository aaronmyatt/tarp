import { useEffect, useState } from 'react'
import { Excalidraw, convertToExcalidrawElements } from '@excalidraw/excalidraw'
import type { ExcalidrawElement } from '@excalidraw/excalidraw/element/types'
import { LivePane } from './LivePane'
import { bindingFromElement, fetchPanes, isTarpLink, tarpLink } from './tarp'
import type { PaneInfo } from './tarp'

// Rough pixels-per-cell at fontSize 13, only used to give the shape a
// sensible initial size; after that the shape is the human's to resize.
const CELL_WIDTH = 8
const CELL_HEIGHT = 17
const PANE_PADDING = 8

// buildElements creates one embeddable shape for the mirrored pane. The
// canvas<->tmux binding is exactly one field: customData.tarp (design §4.5).
// The skeleton converter only fills defaults for primitive shapes, so a
// rectangle skeleton supplies every base field and is then transmuted into
// an embeddable (the embeddable variant adds nothing but type + link).
// Ref: https://docs.excalidraw.com/docs/@excalidraw/excalidraw/api/excalidraw-element-skeleton
function buildElements(pane: PaneInfo): ExcalidrawElement[] {
  const [base] = convertToExcalidrawElements([
    {
      type: 'rectangle',
      x: 160,
      y: 120,
      width: pane.width * CELL_WIDTH + PANE_PADDING * 2,
      height: pane.height * CELL_HEIGHT + PANE_PADDING * 2,
    },
  ])
  if (!base) return []
  return [
    {
      ...base,
      type: 'embeddable',
      link: tarpLink(pane.id),
      customData: {
        tarp: { paneId: pane.id, status: 'live', width: pane.width, height: pane.height },
      },
    },
  ]
}

export default function App() {
  const [elements, setElements] = useState<ExcalidrawElement[] | null>(null)
  const [error, setError] = useState<string | null>(null)

  useEffect(() => {
    fetchPanes()
      .then((panes) => {
        // M1: one hardcoded pane — the session's first (design §11).
        const pane = panes[0]
        if (!pane) setError('no live panes in the mirrored session')
        else setElements(buildElements(pane))
      })
      .catch((err: unknown) => setError(err instanceof Error ? err.message : String(err)))
  }, [])

  if (error !== null) {
    return <div style={{ padding: '4rem', fontFamily: 'ui-monospace, monospace' }}>tarp: {error}</div>
  }
  if (elements === null) {
    return <div style={{ padding: '4rem', fontFamily: 'ui-monospace, monospace' }}>connecting to tarp daemon…</div>
  }
  return (
    <div style={{ height: '100vh' }}>
      <Excalidraw
        initialData={{ elements, scrollToContent: true }}
        validateEmbeddable={(link) => isTarpLink(link)}
        renderEmbeddable={(element) => {
          const binding = bindingFromElement(element)
          if (binding === null || binding.status !== 'live') return null
          return <LivePane paneId={binding.paneId} cols={binding.width} rows={binding.height} />
        }}
      />
    </div>
  )
}
