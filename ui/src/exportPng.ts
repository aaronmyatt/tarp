import { exportToBlob } from '@excalidraw/excalidraw'
import type { ExcalidrawElement } from '@excalidraw/excalidraw/element/types'
import type { AppState } from '@excalidraw/excalidraw/types'
import { paneLines } from './panes'
import { LINE_HEIGHT, MONO_ASPECT, PANE_PADDING, bindingFromElement } from './tarp'

// Excalidraw's monospace font family id (3 = code).
// Ref: https://docs.excalidraw.com/docs/codebase/json-schema
const MONO_FONT_FAMILY = 3
// Exported text is dark ink on the board background — monochrome for now,
// which reads well in a slide and matches Excalidraw's own aesthetic.
const TEXT_COLOR = '#1e1e1e'
// Floor on font size so a very small pane shape still exports readable text
// rather than collapsing to a smudge.
const MIN_FONT_SIZE = 4
// Export at 2x so terminal text stays crisp when dropped into a document.
const EXPORT_SCALE = 2

// substituteTerminals swaps each pane's shape for a text element holding what
// that terminal is showing.
//
// This is the whole trick behind exporting terminals: Excalidraw paints
// shapes onto a canvas but mounts embeddables as DOM, so it has no way to
// rasterize a terminal — an ordinary export leaves an empty box where the
// pane was. Supplying the text ourselves is the only way those pixels can
// exist in a PNG.
//
// Pane elements are emitted FIRST so they paint at the bottom, matching what
// the board shows (tarp.css keeps terminals under every drawn shape).
export async function substituteTerminals(
  scene: readonly ExcalidrawElement[],
): Promise<ExcalidrawElement[]> {
  const panes: ExcalidrawElement[] = []
  const rest: ExcalidrawElement[] = []
  const pending: Promise<void>[] = []
  for (const element of scene) {
    const binding = bindingFromElement(element)
    if (binding === null || binding.status === 'baked') {
      // A baked ghost is already a native text element; nothing to supply.
      rest.push(element)
      continue
    }
    // Reserve the slot now so panes keep their order while their content is
    // fetched in parallel.
    const slot = panes.length
    panes.push(element)
    pending.push(
      paneLines(binding).then((lines) => {
        if (lines.length === 0) return // keep the plain shape rather than lying
        panes[slot] = asTextElement(element, lines, binding.width, binding.height)
      }),
    )
  }
  await Promise.all(pending)
  return [...panes, ...rest]
}

// asTextElement rewrites one pane shape into a monospace text element,
// mutating type and text while keeping id, geometry and group membership —
// the same in-place conversion `tarp bake` performs server-side, so anything
// anchored to the pane still points at it.
function asTextElement(
  element: ExcalidrawElement,
  lines: string[],
  cols: number,
  rows: number,
): ExcalidrawElement {
  const text = lines.join('\n')
  const fontSize = fitFontSize(element.width, element.height, cols, rows)
  // The element union does not model a mid-flight type change, and this
  // object never enters the user's scene — it exists only for the export
  // pass — so a cast is the honest way to express it.
  return {
    ...element,
    type: 'text',
    text,
    originalText: text,
    fontSize,
    fontFamily: MONO_FONT_FAMILY,
    textAlign: 'left',
    verticalAlign: 'top',
    lineHeight: LINE_HEIGHT,
    containerId: null,
    strokeColor: TEXT_COLOR,
    backgroundColor: 'transparent',
    link: null,
    version: element.version + 1,
  } as unknown as ExcalidrawElement
}

// fitFontSize picks the size at which the pane's full grid fits its shape, in
// both directions — the same "scale to fit" the live terminal does with CSS,
// so the exported text lands at the size the screen showed.
function fitFontSize(width: number, height: number, cols: number, rows: number): number {
  const usableWidth = Math.max(width - PANE_PADDING * 2, 1)
  const usableHeight = Math.max(height - PANE_PADDING * 2, 1)
  const byWidth = usableWidth / (Math.max(cols, 1) * MONO_ASPECT)
  const byHeight = usableHeight / (Math.max(rows, 1) * LINE_HEIGHT)
  return Math.max(MIN_FONT_SIZE, Math.min(byWidth, byHeight))
}

// exportBoardPng renders the board — terminals included — and hands the
// browser a PNG to save.
export async function exportBoardPng(
  elements: readonly ExcalidrawElement[],
  appState: Readonly<AppState>,
  session: string,
  background: string,
): Promise<void> {
  // Ref: https://docs.excalidraw.com/docs/@excalidraw/excalidraw/api/utils/export
  const blob = await exportToBlob({
    elements: await substituteTerminals(elements),
    appState: {
      ...appState,
      // The board's canvas is transparent so terminals show through it, so
      // the export has to be told what the background actually looks like.
      exportBackground: true,
      viewBackgroundColor: background,
      exportEmbedScene: false,
    },
    files: null,
    getDimensions: (width: number, height: number) => ({
      width: width * EXPORT_SCALE,
      height: height * EXPORT_SCALE,
      scale: EXPORT_SCALE,
    }),
  })
  downloadBlob(blob, `tarp-${session}-${stamp()}.png`)
}

// downloadBlob saves a blob under a filename. Object URLs are revoked once
// the click has been dispatched, so the blob is not held for the session.
// Ref: https://developer.mozilla.org/en-US/docs/Web/API/URL/createObjectURL_static
function downloadBlob(blob: Blob, filename: string): void {
  const url = URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.href = url
  link.download = filename
  document.body.appendChild(link)
  link.click()
  link.remove()
  URL.revokeObjectURL(url)
}

// stamp is a filename-safe local timestamp, so successive exports sort in
// order and never overwrite one another.
function stamp(): string {
  const now = new Date()
  const pad = (n: number) => String(n).padStart(2, '0')
  return (
    `${now.getFullYear()}${pad(now.getMonth() + 1)}${pad(now.getDate())}` +
    `-${pad(now.getHours())}${pad(now.getMinutes())}${pad(now.getSeconds())}`
  )
}
