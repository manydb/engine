import { useEffect } from 'react'
import { CURSOR, DOTS, DOT_R, setFavicon } from '../../utils/logo'

// Mark is the manydb mark drawn in the theme, without its tile: the cursor in the ink colour, and the orbiting dots in
// the accent (the connection's own colour in a workspace) and the two syntax colours, so it follows light and dark.
const FILL = ['var(--accent)', 'var(--syn-keyword)', 'var(--syn-type)']
export function Mark({ size = 36, className = '' }: { size?: number; className?: string }) {
  return (
    <svg width={size} height={size} viewBox="60 60 392 392" className={`flex-none ${className}`} aria-hidden>
      {DOTS.map((d) => <circle key={`${d.cx}-${d.cy}`} cx={d.cx} cy={d.cy} r={DOT_R} fill={FILL[d.group]} />)}
      <rect {...CURSOR} fill="var(--ink)" />
    </svg>
  )
}

// Favicon keeps the tab icon in step with the page: a workspace passes its connection's colour, other pages pass nothing.
export function Favicon({ color }: { color?: string }) {
  useEffect(() => { setFavicon(color); return () => setFavicon() }, [color])
  return null
}
