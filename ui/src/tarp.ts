// The tarp daemon's wire types and the canvas<->tmux binding helpers.

// Pane shape geometry, shared by the code that CREATES pane shapes and the
// code that RENDERS them into a PNG, so an exported image lines up with what
// the board shows.
export const CELL_WIDTH = 8
export const CELL_HEIGHT = 17
export const PANE_PADDING = 8
// MONO_ASPECT is a monospace glyph's width as a fraction of its font size —
// close enough for Excalidraw's code font to size exported text to its box.
export const MONO_ASPECT = 0.6
// LINE_HEIGHT is Excalidraw's unitless line height for text elements.
export const LINE_HEIGHT = 1.25
// BOARD_BACKGROUND is painted by tarp rather than by Excalidraw's canvas:
// the canvas has to stay transparent for terminals to show through it (see
// tarp.css), so this is also what an exported PNG gets as its background.
export const BOARD_BACKGROUND = '#ffffff'

// PaneInfo mirrors internal/server's /api/panes JSON (snake_case wire — but
// these fields happen to be single words, so no mapping is needed).
// id is the tmux pane id ("%5"), which tmux may reuse after death; uuid is
// the pane-lifetime identity the catalog and ghosts are keyed by.
export type PaneInfo = {
  id: string
  uuid: string
  command?: string
  width: number
  height: number
}

// The board learns about ghosts by watching panes DISAPPEAR from /api/panes,
// not by listing /api/ghosts: a ghost's shape is the live shape, left in
// place (design §5). /api/ghosts serves the CLI.

// CastEvent is one output event of an asciicast: [elapsed_seconds, "o", data].
// Ref: https://docs.asciinema.org/manual/asciicast/v2/
export type CastEvent = { at: number; data: string }

// fetchCast parses a pane's cast (NDJSON: header line, then event lines).
// A truncated final line is tolerated — that is the format's crash-safety
// property, not an error (design §4.3).
export async function fetchCast(uuid: string): Promise<CastEvent[]> {
  const res = await fetch(`/api/cast/${uuid}`)
  if (!res.ok) throw new Error(`GET /api/cast: HTTP ${res.status}`)
  const lines = (await res.text()).split('\n')
  const events: CastEvent[] = []
  for (const line of lines.slice(1)) {
    if (line === '') continue
    try {
      const parsed = JSON.parse(line) as [number, string, string]
      if (parsed[1] === 'o') events.push({ at: parsed[0], data: parsed[2] })
    } catch {
      break // truncated tail: everything before it is still good
    }
  }
  return events
}

// SavedBoard is the scene document on disk. Only the fields tarp reads back
// are modelled; the rest is Excalidraw's business and round-trips untouched.
export type SavedBoard = {
  elements?: unknown[]
  appState?: { viewBackgroundColor?: string }
}

// loadBoard fetches a session's saved scene, or null when it has none yet.
export async function loadBoard(session: string): Promise<SavedBoard | null> {
  const res = await fetch(`/api/board/${encodeURIComponent(session)}`)
  if (res.status === 404) return null
  if (!res.ok) throw new Error(`GET /api/board: HTTP ${res.status}`)
  return (await res.json()) as SavedBoard
}

// saveBoard persists a scene. Callers debounce; the server writes atomically.
export async function saveBoard(session: string, scene: unknown): Promise<void> {
  const res = await fetch(`/api/board/${encodeURIComponent(session)}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(scene),
  })
  if (!res.ok) throw new Error(`PUT /api/board: HTTP ${res.status}`)
}

// killPane closes a pane in tmux. Destructive and irreversible — the caller
// must have asked the human first. A 404 means the pane was already gone,
// which is the outcome the caller wanted anyway.
export async function killPane(paneId: string): Promise<void> {
  const res = await fetch(`/api/pane/${paneId.slice(1)}/kill`, { method: 'POST' })
  if (!res.ok && res.status !== 404) throw new Error(`POST kill: HTTP ${res.status}`)
}

// fetchSession asks the daemon which tmux session it is mirroring — that
// name is also the board's identity on disk (design §4.5: one board per
// session), so the UI never has to guess it.
export async function fetchSession(): Promise<string> {
  const res = await fetch('/api/session')
  if (!res.ok) throw new Error(`GET /api/session: HTTP ${res.status}`)
  const body = (await res.json()) as { session: string }
  return body.session
}

// TarpBinding is the one-field canvas<->tmux link (design §4.5): it lives in
// each embeddable element's customData.tarp. uuid is the pane-lifetime
// identity (stable across tmux id reuse) — it is what ghosts are looked up by.
export type TarpBinding = {
  paneId: string
  uuid: string
  status: 'live' | 'ghost' | 'baked'
  width: number
  height: number
}

export async function fetchPanes(): Promise<PaneInfo[]> {
  // Ref: https://developer.mozilla.org/en-US/docs/Web/API/Fetch_API
  const res = await fetch('/api/panes')
  if (!res.ok) throw new Error(`GET /api/panes: HTTP ${res.status}`)
  return (await res.json()) as PaneInfo[]
}

// tarpLink is the embeddable element's link. Excalidraw only calls
// renderEmbeddable for links that pass validateEmbeddable, so the scheme is
// effectively our namespace on the canvas.
export function tarpLink(paneId: string): string {
  return `tarp://pane/${paneId.slice(1)}`
}

export function isTarpLink(link: string | null | undefined): boolean {
  return typeof link === 'string' && link.startsWith('tarp://')
}

// bindingFromElement recovers the TarpBinding from an element's customData,
// verifying shape field by field — customData is untyped user-editable scene
// state, so nothing here is trusted.
export function bindingFromElement(element: {
  customData?: Record<string, unknown>
}): TarpBinding | null {
  const tarp = element.customData?.['tarp']
  if (typeof tarp !== 'object' || tarp === null) return null
  const b = tarp as Record<string, unknown>
  if (typeof b['paneId'] !== 'string' || typeof b['uuid'] !== 'string') return null
  if (typeof b['width'] !== 'number' || typeof b['height'] !== 'number') return null
  if (b['status'] !== 'live' && b['status'] !== 'ghost' && b['status'] !== 'baked') return null
  return {
    paneId: b['paneId'],
    uuid: b['uuid'],
    status: b['status'],
    width: b['width'],
    height: b['height'],
  }
}
