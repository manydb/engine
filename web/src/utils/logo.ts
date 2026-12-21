// The manydb mark: a cursor block with database engines in orbit around it (many databases, one place to work).
// One drawing serves the favicon, the start page and the docs. The dots come in three groups, one colour each.
export const DEFAULT_ACCENT = '#7aa2f7' // the terminal UI's blue: what the workspace shows when a connection has no colour
export const TILE = '#1a1b26' // the icon's background: the terminal UI's panel colour
export const ORBIT = ['#7aa2f7', '#bb9af7', '#73daca'] // the three dot colours when no connection colour applies

export const DOT_R = 28
export const DOTS: { cx: number; cy: number; group: 0 | 1 | 2 }[] = [
  { cx: 256, cy: 102, group: 0 }, { cx: 365, cy: 147, group: 1 }, { cx: 410, cy: 256, group: 0 }, { cx: 365, cy: 365, group: 1 },
  { cx: 256, cy: 410, group: 2 }, { cx: 147, cy: 365, group: 0 }, { cx: 102, cy: 256, group: 1 }, { cx: 147, cy: 147, group: 2 },
]
export const CURSOR = { x: 218, y: 192, width: 76, height: 128, rx: 20 }

const HEX = /^#([0-9a-f]{3}|[0-9a-f]{6})$/i
const rgb = (hex: string): [number, number, number] => {
  const h = hex.length === 4 ? hex.slice(1).replace(/./g, '$&$&') : hex.slice(1)
  return [0, 2, 4].map((i) => parseInt(h.slice(i, i + 2), 16)) as [number, number, number]
}
// shade: mix a colour toward white (t > 0) or black (t < 0)
export function shade(hex: string, t: number): string {
  const to = t < 0 ? 0 : 255, k = Math.abs(t)
  return '#' + rgb(hex).map((c) => Math.round(c + (to - c) * k).toString(16).padStart(2, '0')).join('')
}

// markSvg: the mark on a dark rounded tile, as an SVG document (for the favicon). With no colour the dots are blue,
// violet and teal; a connection's colour replaces them with three shades of itself, so a red database shows a red orbit.
export function markSvg(accent = DEFAULT_ACCENT): string {
  const c = HEX.test(accent) ? accent : DEFAULT_ACCENT
  const cols = c.toLowerCase() === DEFAULT_ACCENT ? ORBIT : [c, shade(c, 0.3), shade(c, -0.25)]
  const dots = DOTS.map((d) => `<circle cx="${d.cx}" cy="${d.cy}" r="${DOT_R}" fill="${cols[d.group]}"/>`).join('')
  return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 512 512">` +
    `<rect width="512" height="512" rx="112" fill="${TILE}"/>${dots}` +
    `<rect x="${CURSOR.x}" y="${CURSOR.y}" width="${CURSOR.width}" height="${CURSOR.height}" rx="${CURSOR.rx}" fill="#fff"/></svg>`
}

// setFavicon points the tab icon at the mark in `accent`, so a workspace's tab wears its connection's colour.
export function setFavicon(accent?: string) {
  if (typeof document === 'undefined') return
  let l = document.querySelector<HTMLLinkElement>('link[rel="icon"]')
  if (!l) { l = document.createElement('link'); l.rel = 'icon'; document.head.appendChild(l) }
  l.type = 'image/svg+xml'
  l.href = 'data:image/svg+xml,' + encodeURIComponent(markSvg(accent))
}
