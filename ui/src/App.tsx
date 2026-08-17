import { useEffect, useState } from 'react'
import { Excalidraw, convertToExcalidrawElements } from '@excalidraw/excalidraw'
import type { ExcalidrawElement } from '@excalidraw/excalidraw/element/types'
import type { ExcalidrawImperativeAPI } from '@excalidraw/excalidraw/types'
import { GhostPane } from './GhostPane'
import { LivePane } from './LivePane'
import { bindingFromElement, fetchPanes, isTarpLink, tarpLink } from './tarp'
import type { PaneInfo } from './tarp'

// Rough pixels-per-cell at fontSize 13, only used to give a shape a sensible
// initial size; after that the shape is the human's to resize.
const CELL_WIDTH = 8
const CELL_HEIGHT = 17
const PANE_PADDING = 8
// How often the board asks the daemon for newly appeared panes (M2). The
// push channel (and ghost transitions) arrive with M3.
const PANE_POLL_MS = 2000

// buildElements creates one embeddable shape for a pane, offset into a
// simple grid by placement index. tarp never moves an element the user has
// touched (design §4.5) — new shapes are only ever APPENDED to the scene.
// The skeleton converter only fills defaults for primitive shapes, so a
// rectangle skeleton supplies every base field and is then transmuted into
// an embeddable (the embeddable variant adds nothing but type + link).
// Ref: https://docs.excalidraw.com/docs/@excalidraw/excalidraw/api/excalidraw-element-skeleton
function buildElements(pane: PaneInfo, index: number): ExcalidrawElement[] {
  const width = pane.width * CELL_WIDTH + PANE_PADDING * 2
  const height = pane.height * CELL_HEIGHT + PANE_PADDING * 2
  const [base] = convertToExcalidrawElements([
    {
      type: 'rectangle',
      x: 160 + (index % 3) * (width + 48),
      y: 120 + Math.floor(index / 3) * (height + 64),
      width,
      height,
    },
  ])
  if (!base) return []
  return [
    {
      ...base,
      type: 'embeddable',
      link: tarpLink(pane.id),
      customData: {
        tarp: {
          paneId: pane.id,
          uuid: pane.uuid,
          status: 'live',
          width: pane.width,
          height: pane.height,
        },
      },
    },
  ]
}

// morphDeadToGhosts flips shapes whose pane vanished from the live registry
// to ghost status (design §5: live → dying → ghost — the shape STAYS). Only
// customData changes; geometry is untouched, so annotations keep their
// anchors. Bumping version tells Excalidraw the element really changed.
function morphDeadToGhosts(
  scene: readonly ExcalidrawElement[],
  liveIDs: ReadonlySet<string>,
): { next: ExcalidrawElement[]; changed: boolean } {
  let changed = false
  const next = scene.map((el) => {
    const binding = bindingFromElement(el)
    if (binding === null || binding.status !== 'live' || liveIDs.has(binding.paneId)) return el
    changed = true
    return {
      ...el,
      version: el.version + 1,
      customData: { tarp: { ...binding, status: 'ghost' as const } },
    }
  })
  return { next, changed }
}

export default function App() {
  const [api, setApi] = useState<ExcalidrawImperativeAPI | null>(null)

  // Pane discovery loop: any pane the daemon knows and the board doesn't
  // gets a shape appended. Vanished panes keep their shapes — that is the
  // seed of M3's ghosts (their WS stream ends and the terminal freezes).
  useEffect(() => {
    if (api === null) return
    const known = new Set<string>()
    let stopped = false
    const sync = async () => {
      let panes: PaneInfo[]
      try {
        panes = await fetchPanes()
      } catch {
        return // daemon briefly away; next tick retries
      }
      if (stopped) return
      const fresh = panes.filter((p) => !known.has(p.id))
      const added = fresh.flatMap((pane) => {
        const index = known.size
        known.add(pane.id)
        return buildElements(pane, index)
      })
      // Panes gone from the registry leave ghosts behind. A dead pane's id
      // leaves `known` too: if tmux ever reuses it, that is a NEW pane.
      const liveIDs = new Set(panes.map((p) => p.id))
      for (const id of known) {
        if (!liveIDs.has(id)) known.delete(id)
      }
      const { next, changed } = morphDeadToGhosts(api.getSceneElements(), liveIDs)
      if (added.length === 0 && !changed) return
      api.updateScene({ elements: [...next, ...added] })
      if (known.size === fresh.length && added.length > 0) {
        api.scrollToContent(undefined, { fitToContent: true })
      }
    }
    void sync()
    const timer = setInterval(() => void sync(), PANE_POLL_MS)
    return () => {
      stopped = true
      clearInterval(timer)
    }
  }, [api])

  return (
    <div style={{ height: '100vh' }}>
      <Excalidraw
        excalidrawAPI={(instance) => setApi(instance)}
        validateEmbeddable={(link) => isTarpLink(link)}
        renderEmbeddable={(element) => {
          const binding = bindingFromElement(element)
          if (binding === null) return null
          switch (binding.status) {
            case 'live':
              return <LivePane paneId={binding.paneId} cols={binding.width} rows={binding.height} />
            case 'ghost':
              return <GhostPane uuid={binding.uuid} cols={binding.width} rows={binding.height} />
            case 'baked':
              return null // baked ghosts become native elements in M4
          }
        }}
      />
    </div>
  )
}
