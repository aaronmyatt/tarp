// The tarp daemon's wire types and the canvas<->tmux binding helpers.

// PaneInfo mirrors internal/server's /api/panes JSON (snake_case wire — but
// these fields happen to be single words, so no mapping is needed).
export type PaneInfo = {
  id: string
  command?: string
  width: number
  height: number
}

// TarpBinding is the one-field canvas<->tmux link (design §4.5): it lives in
// each embeddable element's customData.tarp.
export type TarpBinding = {
  paneId: string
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
  if (typeof b['paneId'] !== 'string') return null
  if (typeof b['width'] !== 'number' || typeof b['height'] !== 'number') return null
  if (b['status'] !== 'live' && b['status'] !== 'ghost' && b['status'] !== 'baked') return null
  return {
    paneId: b['paneId'],
    status: b['status'],
    width: b['width'],
    height: b['height'],
  }
}
