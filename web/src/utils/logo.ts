// The manydb mark: two frames nested in each other, each open on a different side (a terminal inside a window),
// and a cursor block waiting in the middle. One drawing serves the favicon, the start page and the docs.
export const DEFAULT_ACCENT = '#7aa2f7' // the terminal UI's blue: what the workspace shows when a connection has no colour

export const FRAMES = [
  'M338 106H150Q106 106 106 150V362Q106 406 150 406H362Q406 406 406 362V186',
  'M166 316V198Q166 166 198 166H314Q346 166 346 198V314Q346 346 314 346H226',
]
export const CURSOR = { x: 236, y: 226, width: 40, height: 60, rx: 8 }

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

// markSvg: the mark on a rounded tile in `accent`, as an SVG document (for the favicon). Drawn as solid white glass, which
// stays readable at 16px; a hollow tube would turn to mush there.
export function markSvg(accent = DEFAULT_ACCENT): string {
  const c = HEX.test(accent) ? accent : DEFAULT_ACCENT
  const [a, b] = [shade(c, 0.22), shade(c, -0.28)]
  const d = FRAMES.map((p) => `<path d="${p}"/>`).join('')
  return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 512 512"><defs>` +
    `<linearGradient id="b" x1="0" y1="0" x2="1" y2="1"><stop offset="0" stop-color="${a}"/><stop offset="1" stop-color="${b}"/></linearGradient>` +
    `<linearGradient id="e" x1="0" y1="0" x2="0" y2="1"><stop offset="0" stop-color="#fff"/><stop offset="1" stop-color="#fff" stop-opacity=".72"/></linearGradient></defs>` +
    `<rect width="512" height="512" rx="112" fill="url(#b)"/>` +
    `<g fill="none" stroke="url(#e)" stroke-width="46" stroke-linecap="round" stroke-linejoin="round">${d}</g>` +
    `<rect x="${CURSOR.x - 4}" y="${CURSOR.y - 4}" width="${CURSOR.width + 8}" height="${CURSOR.height + 8}" rx="${CURSOR.rx}" fill="url(#e)"/></svg>`
}

// setFavicon points the tab icon at the mark in `accent`, so a workspace's tab wears its connection's colour.
export function setFavicon(accent?: string) {
  if (typeof document === 'undefined') return
  let l = document.querySelector<HTMLLinkElement>('link[rel="icon"]')
  if (!l) { l = document.createElement('link'); l.rel = 'icon'; document.head.appendChild(l) }
  l.type = 'image/svg+xml'
  l.href = 'data:image/svg+xml,' + encodeURIComponent(markSvg(accent))
}
