import type { Terminal } from '@xterm/xterm'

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
