// Pane sizes the user dragged: the sidebar's width (--sb-w), the right-hand drawers' width (--dr-w: history,
// saved queries, jobs, row details), the console's height (--con-h) and the staged-changes tray's (--tray-h), set on the root and kept in localStorage.
// Each pane reads its variable through clamp(), so a small window still keeps room for the main area, and on a
// phone (≤ 760px) the panes are overlays without handles, as before.
import type { KeyboardEvent, PointerEvent } from 'react'

export type Pane = 'sb' | 'dr' | 'con' | 'tray'
const KEY = 'manydb-panes'
const VAR: Record<Pane, string> = { sb: '--sb-w', dr: '--dr-w', con: '--con-h', tray: '--tray-h' }

function load(): Partial<Record<Pane, number>> {
  try { return JSON.parse(localStorage.getItem(KEY) ?? '{}') ?? {} } catch { return {} }
}

function put(p: Pane, px: number | null, keep = true) {
  const root = document.documentElement
  px === null ? root.style.removeProperty(VAR[p]) : root.style.setProperty(VAR[p], `${px}px`)
  if (!keep) return
  const s = load()
  if (px === null) delete s[p]; else s[p] = px
  try { localStorage.setItem(KEY, JSON.stringify(s)) } catch { /* storage blocked: the size lasts until reload */ }
}

/** applyPaneSizes puts the saved sizes back at start. */
export function applyPaneSizes() {
  const s = load()
  for (const p of Object.keys(VAR) as Pane[]) if (s[p]) put(p, s[p]!, false)
}

/**
 * Splitter is the drag handle on one edge of a pane (the pane needs `relative`): drag it, or focus it and use the
 * arrow keys (16px a step); a double click or Home puts the default size back.
 */
export function Splitter({ pane, edge, label }: { pane: Pane; edge: 'left' | 'right' | 'top'; label: string }) {
  const tall = edge === 'top'
  const size = (el: HTMLElement) => { const r = el.parentElement!.getBoundingClientRect(); return tall ? r.height : r.width }
  const down = (e: PointerEvent<HTMLDivElement>) => {
    if (e.button !== 0) return
    e.preventDefault() // no text selection while dragging
    const el = e.currentTarget, start = size(el), x0 = e.clientX, y0 = e.clientY
    el.setPointerCapture(e.pointerId)
    let last = start
    const move = (m: globalThis.PointerEvent) => {
      // the sidebar grows to the right, the drawers to the left, the console upward
      const d = tall ? y0 - m.clientY : edge === 'right' ? m.clientX - x0 : x0 - m.clientX
      last = Math.round(start + d); put(pane, last, false)
    }
    const up = () => {
      el.removeEventListener('pointermove', move); el.removeEventListener('pointerup', up); el.removeEventListener('pointercancel', up)
      if (last !== start) put(pane, Math.round(size(el))) // what clamp() let it be, so the next drag starts from there
    }
    el.addEventListener('pointermove', move); el.addEventListener('pointerup', up); el.addEventListener('pointercancel', up)
  }
  const key = (e: KeyboardEvent<HTMLDivElement>) => {
    const grow = tall ? 'ArrowUp' : edge === 'right' ? 'ArrowRight' : 'ArrowLeft'
    const shrink = tall ? 'ArrowDown' : edge === 'right' ? 'ArrowLeft' : 'ArrowRight'
    if (e.key === 'Home') put(pane, null)
    else if (e.key === grow || e.key === shrink) put(pane, Math.round(size(e.currentTarget) + (e.key === grow ? 16 : -16)))
    else return
    e.preventDefault(); e.stopPropagation()
  }
  const at = tall ? 'inset-x-0 -top-[3px] h-[6px] cursor-row-resize' : `inset-y-0 ${edge === 'right' ? '-right-[3px]' : '-left-[3px]'} w-[6px] cursor-col-resize`
  return (
    <div role="separator" aria-orientation={tall ? 'horizontal' : 'vertical'} aria-label={label} title={`${label}: drag, or arrow keys; double-click resets`} tabIndex={0}
      className={`absolute ${at} z-20 touch-none max-[760px]:hidden hover:bg-accent/50 focus-visible:bg-accent/70 focus-visible:outline-none motion-safe:transition-colors`}
      onPointerDown={down} onDoubleClick={() => put(pane, null)} onKeyDown={key} />
  )
}
