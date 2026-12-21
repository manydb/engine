import { useEffect } from 'react'
import { CURSOR, FRAMES, setFavicon } from '../../utils/logo'

// Mark is the manydb mark drawn in the theme: a hollow tube in the accent colour (the connection's own colour in a workspace),
// its core in the surface colour, so it follows light and dark and a red production database shows a red mark.
export function Mark({ size = 36, core = 'var(--canvas)', className = '' }: { size?: number; core?: string; className?: string }) {
  return (
    <svg width={size} height={size} viewBox="0 0 512 512" className={`flex-none ${className}`} aria-hidden>
      <g fill="none" strokeLinecap="round" strokeLinejoin="round">
        <g stroke="var(--accent)" strokeWidth={38}>{FRAMES.map((d) => <path key={d} d={d} />)}</g>
        <g stroke={core} strokeWidth={20}>{FRAMES.map((d) => <path key={d} d={d} />)}</g>
      </g>
      <rect {...CURSOR} fill="var(--accent)" />
    </svg>
  )
}

// Favicon keeps the tab icon in step with the page: a workspace passes its connection's colour, other pages pass nothing.
export function Favicon({ color }: { color?: string }) {
  useEffect(() => { setFavicon(color); return () => setFavicon() }, [color])
  return null
}
