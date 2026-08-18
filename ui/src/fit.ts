import type { Terminal } from '@xterm/xterm'

// Fitting a terminal to its shape with `transform: scale()` looks right and
// silently breaks input.
//
// xterm maps a mouse event to a cell by taking getBoundingClientRect() — which
// reports the SCALED box — and dividing that offset by the cell size it
// measured from the UNSCALED font:
//
//   Math.ceil(l[1] / h)   // l[1] = clientY - rect.top, h = css.cell.height
//
// So every click resolves to (true row x scale), an error that grows with
// distance from the transform origin. Selecting a line near the bottom of a
// zoomed pane selects a different line entirely.
//
// Changing the font size instead keeps xterm's own measurements honest, and is
// what design §4.6 asks for in the first place: "canvas resize of a pane =
// font-size zoom". cols and rows are never touched, so tarp still does not
// fight tmux over pane geometry.
// Ref: https://github.com/xtermjs/xterm.js/blob/master/src/browser/services/MouseService.ts

// TERMINAL_INSET is the padding between a pane's frame and its terminal. The
// components style with it AND measure with it, so the two cannot drift.
export const TERMINAL_INSET = 4

const MIN_FONT_SIZE = 4
const MAX_FONT_SIZE = 48
// xterm's own starting size; also the fallback when options are unset.
export const DEFAULT_FONT_SIZE = 13
// Stop once the terminal is within this fraction of its box. Cell metrics are
// whole pixels, so an exact fit is not generally reachable — a few pixels of
// slack is the honest outcome.
const FIT_TOLERANCE = 0.02

// fitTerminalFont sizes a terminal's font so its full grid fills the space it
// has been given. Safe to call repeatedly: it returns early once the fit is
// close enough, so it cannot oscillate.
export function fitTerminalFont(term: Terminal, width: number, height: number): void {
  const element = term.element
  if (!element || width <= 0 || height <= 0) return
  // A detached or not-yet-laid-out terminal measures zero; there is nothing
  // to fit against yet.
  if (element.offsetWidth === 0 || element.offsetHeight === 0) return

  const ratio = Math.min(width / element.offsetWidth, height / element.offsetHeight)
  if (Math.abs(ratio - 1) <= FIT_TOLERANCE) return

  const current = term.options.fontSize ?? DEFAULT_FONT_SIZE
  // Cell size is linear in font size for a monospace face, so one
  // proportional step lands within a rounding error of the right size; the
  // caller's follow-up pass mops that up.
  const next = clampFontSize(current * ratio)
  if (next === current) return
  term.options.fontSize = next
}

// clampFontSize keeps the size sane and whole. Whole pixels matter: xterm
// rounds cell metrics anyway, and fractional sizes make the correction pass
// chase its own tail.
function clampFontSize(size: number): number {
  return Math.max(MIN_FONT_SIZE, Math.min(MAX_FONT_SIZE, Math.round(size)))
}

// observeFit keeps a terminal fitted to a container as the shape is resized,
// returning its own teardown.
//
// Each adjustment runs twice: once immediately, then once on the next frame,
// after the browser has laid out the new cell size — that second pass is what
// corrects the whole-pixel rounding of the first. Resizing the container is
// what drives this, and the container's size does not depend on the font, so
// there is no feedback loop.
// Ref: https://developer.mozilla.org/en-US/docs/Web/API/ResizeObserver
export function observeFit(term: Terminal, container: HTMLElement): () => void {
  let frame = 0
  const fit = () => {
    fitTerminalFont(term, container.clientWidth, container.clientHeight)
    window.cancelAnimationFrame(frame)
    frame = window.requestAnimationFrame(() => {
      fitTerminalFont(term, container.clientWidth, container.clientHeight)
    })
  }
  fit()
  const observer = new ResizeObserver(fit)
  observer.observe(container)
  return () => {
    window.cancelAnimationFrame(frame)
    observer.disconnect()
  }
}
