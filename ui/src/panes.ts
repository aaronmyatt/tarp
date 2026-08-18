import type { Terminal } from '@xterm/xterm'
import type { TarpBinding } from './tarp'

// Excalidraw mounts and unmounts embeddables as they scroll in and out of
// view, so the export path cannot reach a pane's terminal through React
// state. A module-level registry keyed by pane uuid is the smallest thing
// that works, and the uuid is the pane's lifetime identity — unlike the tmux
// id, which tmux recycles.
const terminals = new Map<string, Terminal>()

// registerTerminal records a mounted terminal and returns its deregister
// function, so a component can hand it straight to useEffect's cleanup.
export function registerTerminal(uuid: string, term: Terminal): () => void {
  terminals.set(uuid, term)
  return () => {
    // Only drop the entry if it is still ours: a remount can register the
    // replacement before React runs the old cleanup.
    if (terminals.get(uuid) === term) terminals.delete(uuid)
  }
}

// visibleLines returns exactly what a pane is showing right now — the rows in
// the terminal's viewport, honouring how far back the user has scrolled — or
// null when that pane has no mounted terminal.
//
// Ref: https://xtermjs.org/docs/api/terminal/interfaces/ibuffer/
export function visibleLines(uuid: string): string[] | null {
  const term = terminals.get(uuid)
  if (!term) return null
  const buffer = term.buffer.active
  const lines: string[] = []
  for (let row = 0; row < term.rows; row++) {
    const line = buffer.getLine(buffer.viewportY + row)
    // translateToString(true) trims the trailing blanks a terminal pads
    // every row with.
    lines.push(line ? line.translateToString(true) : '')
  }
  while (lines.length > 0 && lines[lines.length - 1] === '') lines.pop()
  return lines
}

// paneLines returns a pane's content for export, preferring the terminal on
// screen and falling back to the daemon.
//
// The fallback is not a nicety: Excalidraw only mounts an embeddable once it
// has passed validation AND survives viewport culling, so any pane scrolled
// out of view has no terminal to read — which is precisely how an export ends
// up full of empty boxes. The daemon knows every pane's content either way,
// and strips the escape sequences with the same code `tarp bake` uses.
export async function paneLines(binding: TarpBinding): Promise<string[]> {
  const mounted = visibleLines(binding.uuid)
  if (mounted !== null) return mounted
  const url =
    binding.status === 'ghost'
      ? `/api/ghost/${binding.uuid}/text`
      : `/api/pane/${binding.paneId.slice(1)}/text`
  try {
    const res = await fetch(url)
    if (!res.ok) return []
    const lines = (await res.text()).split('\n')
    while (lines.length > 0 && lines[lines.length - 1] === '') lines.pop()
    return lines
  } catch {
    return [] // a pane the daemon cannot reach exports as its plain shape
  }
}
