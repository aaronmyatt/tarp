import { useCallback, useEffect, useRef, useState } from 'react'
import { Excalidraw, convertToExcalidrawElements } from '@excalidraw/excalidraw'
import type { ExcalidrawElement } from '@excalidraw/excalidraw/element/types'
import type { ExcalidrawImperativeAPI } from '@excalidraw/excalidraw/types'
import { GhostPane } from './GhostPane'
import { LivePane } from './LivePane'
import { exportBoardPng } from './exportPng'
import {
  BOARD_BACKGROUND,
  CELL_HEIGHT,
  CELL_WIDTH,
  PANE_PADDING,
  bindingFromElement,
  fetchPanes,
  fetchSession,
  isTarpLink,
  loadBoard,
  saveBoard,
  tarpLink,
} from './tarp'
import type { PaneInfo } from './tarp'

// How often the board asks the daemon for newly appeared (and vanished)
// panes. A push channel can come later; polling is honest and cheap.
const PANE_POLL_MS = 2000
// Autosave debounce (design §4.5): the scene is written at most this often
// while you are drawing, and the server writes it atomically.
const SAVE_DEBOUNCE_MS = 1000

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

// reconcile folds the daemon's live-pane list into the scene: panes that are
// live but unrepresented get a shape appended, and shapes whose pane is gone
// become ghosts in place (design §5 — the shape STAYS, so annotations keep
// their anchors). Matching is by uuid: tmux reuses pane ids, uuids are for
// the pane's lifetime.
function reconcile(
  scene: readonly ExcalidrawElement[],
  panes: readonly PaneInfo[],
): { next: ExcalidrawElement[]; changed: boolean } {
  const liveUUIDs = new Set(panes.map((p) => p.uuid))
  const known = new Set<string>()
  let changed = false

  const next = scene.map((el) => {
    const binding = bindingFromElement(el)
    if (binding === null) return el
    known.add(binding.uuid)
    if (binding.status !== 'live' || liveUUIDs.has(binding.uuid)) return el
    changed = true
    return {
      ...el,
      version: el.version + 1,
      customData: { tarp: { ...binding, status: 'ghost' as const } },
    }
  })

  const fresh = panes.filter((p) => !known.has(p.uuid))
  const added = fresh.flatMap((pane, i) => buildElements(pane, known.size + i))
  return { next: [...next, ...added], changed: changed || added.length > 0 }
}

export default function App() {
  const [api, setApi] = useState<ExcalidrawImperativeAPI | null>(null)
  const [session, setSession] = useState<string | null>(null)
  const [restored, setRestored] = useState<readonly ExcalidrawElement[] | null>(null)
  // paneFocused: a pane is activated for typing, so terminals must come back
  // above the canvas to receive clicks and keys (see tarp.css).
  const [paneFocused, setPaneFocused] = useState(false)
  // background is the board's colour. Excalidraw would normally paint this on
  // its canvas, but that canvas must stay transparent for terminals to show
  // through, so tarp paints it and keeps the canvas clear.
  const [background, setBackground] = useState(BOARD_BACKGROUND)
  // exporting: the PNG pass fetches content for panes the browser has not
  // mounted, so it is not instantaneous; the button says so and refuses to
  // stack up overlapping exports.
  const [exporting, setExporting] = useState(false)
  const saveTimer = useRef<number | null>(null)

  // Learn the session, then load its saved board (design §4.5). Restoring
  // first is what lets yesterday's ghosts — and the ink around them — come
  // back after a restart.
  useEffect(() => {
    let stopped = false
    void (async () => {
      const name = await fetchSession().catch(() => 'default')
      if (stopped) return
      setSession(name)
      const board = await loadBoard(name).catch(() => null)
      if (stopped) return
      const saved = board?.appState?.viewBackgroundColor
      if (typeof saved === 'string' && saved !== 'transparent') setBackground(saved)
      setRestored((board?.elements as ExcalidrawElement[] | undefined) ?? [])
    })()
    return () => {
      stopped = true
    }
  }, [])

  // Pane discovery loop: append shapes for new panes, ghost the departed.
  useEffect(() => {
    if (api === null || restored === null) return
    let stopped = false
    const sync = async () => {
      let panes: PaneInfo[]
      try {
        panes = await fetchPanes()
      } catch {
        return // daemon briefly away; next tick retries
      }
      if (stopped) return
      const before = api.getSceneElements()
      const { next, changed } = reconcile(before, panes)
      if (!changed) return
      api.updateScene({ elements: next })
      if (before.length === 0 && next.length > 0) {
        api.scrollToContent(undefined, { fitToContent: true })
      }
    }
    void sync()
    const timer = setInterval(() => void sync(), PANE_POLL_MS)
    return () => {
      stopped = true
      clearInterval(timer)
    }
  }, [api, restored])

  // Debounced autosave. Excalidraw calls onChange on every pointer move, so
  // the timer is reset rather than queued.
  const scheduleSave = useCallback(
    (elements: readonly ExcalidrawElement[]) => {
      if (session === null) return
      if (saveTimer.current !== null) window.clearTimeout(saveTimer.current)
      saveTimer.current = window.setTimeout(() => {
        saveTimer.current = null
        // The scene is written as a standard Excalidraw document so vanilla
        // Excalidraw can open the file straight off disk.
        void saveBoard(session, {
          type: 'excalidraw',
          version: 2,
          source: 'tarp',
          elements,
          // Persist the board colour tarp is painting, so opening the file in
          // vanilla Excalidraw shows the same background it had here.
          appState: { viewBackgroundColor: background },
        }).catch(() => undefined)
      }, SAVE_DEBOUNCE_MS)
    },
    [session, background],
  )

  useEffect(
    () => () => {
      if (saveTimer.current !== null) window.clearTimeout(saveTimer.current)
    },
    [],
  )

  if (restored === null) {
    return (
      <div style={{ padding: '4rem', fontFamily: 'ui-monospace, monospace' }}>
        connecting to tarp daemon…
      </div>
    )
  }

  return (
    <div
      className={paneFocused ? 'tarp-pane-focused' : undefined}
      // tarp paints the board background itself: the Excalidraw canvas has to
      // stay transparent for terminals to show through it (see tarp.css).
      style={{ height: '100vh', background }}
    >
      <Excalidraw
        excalidrawAPI={(instance) => setApi(instance)}
        initialData={{
          elements: restored,
          scrollToContent: true,
          appState: { viewBackgroundColor: 'transparent' },
        }}
        onChange={(elements, appState) => {
          setPaneFocused(appState.activeEmbeddable?.state === 'active')
          // Excalidraw's background picker would paint an opaque canvas over
          // every terminal. Take the colour it chose, paint it ourselves, and
          // hand the canvas straight back to transparent — one extra onChange
          // that the equality guard then stops.
          if (appState.viewBackgroundColor !== 'transparent') {
            setBackground(appState.viewBackgroundColor)
            api?.updateScene({ appState: { viewBackgroundColor: 'transparent' } })
          }
          scheduleSave(elements)
        }}
        renderTopRightUI={() => (
          <button
            type="button"
            className="tarp-export"
            disabled={exporting}
            title="Export the board as a PNG, terminal text included"
            onClick={() => {
              if (api === null || session === null || exporting) return
              setExporting(true)
              void exportBoardPng(api.getSceneElements(), api.getAppState(), session, background)
                .finally(() => setExporting(false))
            }}
          >
            {exporting ? 'Exporting…' : 'Export PNG'}
          </button>
        )}
        UIOptions={{ canvasActions: { saveAsImage: false } }}
        validateEmbeddable={(link) => isTarpLink(link)}
        renderEmbeddable={(element) => {
          const binding = bindingFromElement(element)
          if (binding === null) return null
          switch (binding.status) {
            case 'live':
              return (
                <LivePane
                  paneId={binding.paneId}
                  uuid={binding.uuid}
                  cols={binding.width}
                  rows={binding.height}
                />
              )
            case 'ghost':
              return <GhostPane uuid={binding.uuid} cols={binding.width} rows={binding.height} />
            case 'baked':
              return null // baked ghosts are native text elements; nothing to mount
          }
        }}
      />
    </div>
  )
}
