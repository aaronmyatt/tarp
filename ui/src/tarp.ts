// The tarp daemon's wire types and the canvas<->tmux binding helpers.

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

// The board learns about ghosts by watching panes DISAPPEAR from
// /api/panes, not by listing /api/ghosts: a ghost's shape is the live
// shape, left in place (design §5). GET /api/ghosts exists for the CLI and
// for restoring ghosts once board persistence lands (§4.5).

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
