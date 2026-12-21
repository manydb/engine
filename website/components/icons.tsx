// manydb's icon set. Drawn on a 56 grid in thin ink lines (1.25px at any size), with the one part that says what
// the icon is about filled with the theme gradient (#wt-grad, in Gradients below: Tokyo Night blue, purple, pink,
// orange). The four feature icons loop a small motion that acts the feature out; the grid icons move on hover.
// The motion itself is CSS in globals.css (.ic-*), and stops under prefers-reduced-motion.
import type { CSSProperties, ReactNode } from 'react'

const G = 'url(#wt-grad)'

// One gradient for every icon, in each icon's own 56-unit space, so straight lines take it as well as shapes.
export function Gradients() {
  return (
    <svg width={0} height={0} className="absolute" aria-hidden="true">
      <defs>
        <linearGradient id="wt-grad" gradientUnits="userSpaceOnUse" x1={4} y1={52} x2={52} y2={4}>
          <stop offset={0} stopColor="#7aa2f7" /><stop offset={0.38} stopColor="#bb9af7" /><stop offset={0.72} stopColor="#f7768e" /><stop offset={1} stopColor="#ff9e64" />
        </linearGradient>
      </defs>
    </svg>
  )
}

function Icon({ children, className = 'size-14' }: { children: ReactNode; className?: string }) {
  return (
    <svg viewBox="0 0 56 56" fill="none" stroke="currentColor" strokeWidth={1.25} strokeLinecap="round" strokeLinejoin="round" className={`ic overflow-visible ${className}`} aria-hidden="true">
      {children}
    </svg>
  )
}
type P = { className?: string }
const delay = (s: number): CSSProperties => ({ animationDelay: `${s}s` })
const SHIELD = 'M28 6.5 46.5 13v14c0 11.5-8 19.5-18.5 23.5C17.5 46.5 9.5 38.5 9.5 27V13Z'

// The four feature icons: each loops while on the page.

/** A changeset in a window: a highlight reads down its statements, one at a time. */
export const PreviewSql = ({ className }: P) => (
  <Icon className={className}>
    <rect className="ic-scan" x={12.5} y={23.5} width={31} height={5} rx={2.5} fill={G} stroke="none" />
    <rect x={6.5} y={9.5} width={43} height={37} rx={7} />
    <path d="M6.5 17.5h43" />
    <rect x={12.5} y={23.5} width={31} height={5} rx={2.5} /><rect x={12.5} y={30.5} width={31} height={5} rx={2.5} /><rect x={12.5} y={37.5} width={31} height={5} rx={2.5} />
  </Icon>
)

/** A shield fills, then a check is drawn on it: the safe mode has looked before anything is sent. */
export const SafeMode = ({ className }: P) => (
  <Icon className={className}>
    <defs><clipPath id="ic-shield"><path d={SHIELD} /></clipPath></defs>
    <g clipPath="url(#ic-shield)"><rect className="ic-rise" x={0} y={5} width={56} height={47} fill={G} stroke="none" /></g>
    <path d={SHIELD} />
    <path className="ic-check" pathLength={1} d="m20.5 28.5 5 5 10-11" stroke="var(--color-page)" strokeWidth={2.6} />
  </Icon>
)

/** Two frames, each open toward the other, slide together and join: a connection URL taking hold. */
export const PasteUrl = ({ className }: P) => (
  <Icon className={className}>
    <rect className="ic-join" x={17} y={25} width={22} height={6} rx={3} fill={G} stroke="none" />
    <path className="ic-left" d="M25 17.5H15a6 6 0 0 0-6 6v9a6 6 0 0 0 6 6h10" />
    <path className="ic-right" d="M31 17.5h10a6 6 0 0 1 6 6v9a6 6 0 0 1-6 6H31" />
  </Icon>
)

/** Braces around a tree whose nodes appear one by one: a document opening in the Tree view. */
export const Documents = ({ className }: P) => (
  <Icon className={className}>
    <path d="M19 9.5c-4.5 0-6 2-6 6v7c0 3-1.5 5.5-4.5 5.5 3 0 4.5 2.5 4.5 5.5v7c0 4 1.5 6 6 6M37 9.5c4.5 0 6 2 6 6v7c0 3 1.5 5.5 4.5 5.5-3 0-4.5 2.5-4.5 5.5v7c0 4-1.5 6-6 6" />
    <path d="M24 22v13.5h5.5M24 28h5.5" />
    <circle className="ic-pop" cx={24} cy={19.5} r={3} fill={G} stroke="none" />
    <circle className="ic-pop" style={delay(0.3)} cx={33} cy={28} r={3} fill={G} stroke="none" />
    <circle className="ic-pop" style={delay(0.6)} cx={33} cy={35.5} r={3} fill={G} stroke="none" />
  </Icon>
)

// The grid icons: still until hovered (the list item is the hover group).

/** A grid with a funnel over its corner, which drips on hover. */
export const Filters = ({ className }: P) => (
  <Icon className={className}>
    <path d="M33 20v-6a4.5 4.5 0 0 0-4.5-4.5H12A4.5 4.5 0 0 0 7.5 14v24a4.5 4.5 0 0 0 4.5 4.5h12M7.5 17.5H33M17.5 17.5v25" />
    <path className="ic-h-drop" d="M27.5 27.5h21l-7.5 9v10l-6-3v-7Z" fill={G} />
  </Icon>
)

/** A table with one column picked out, which moves across on hover. */
export const Structure = ({ className }: P) => (
  <Icon className={className}>
    <rect className="ic-h-slide" x={21.5} y={11.5} width={13} height={33} fill={G} stroke="none" />
    <rect x={7.5} y={11.5} width={41} height={33} rx={5} />
    <path d="M7.5 19.5h41M21.5 11.5v33M34.5 11.5v33" />
  </Icon>
)

/** A database with rows coming in on one side and going out on the other, which push on hover. */
export const ImportExport = ({ className }: P) => (
  <Icon className={className}>
    <ellipse cx={28} cy={14.5} rx={12} ry={4.5} fill={G} />
    <path d="M16 14.5v27c0 2.5 5.4 4.5 12 4.5s12-2 12-4.5v-27M16 28c0 2.5 5.4 4.5 12 4.5s12-2 12-4.5" />
    <path className="ic-h-nudge" d="M3 24h8M8 21l3 3-3 3M45 34h8M50 31l3 3-3 3" stroke={G} strokeWidth={1.8} />
  </Icon>
)

/** A clock drawn as a frame left open where time came from; its hands go round on hover. */
export const History = ({ className }: P) => (
  <Icon className={className}>
    <path d="M13.2 16A18 18 0 1 1 10 28" />
    <path d="M8.5 13.5V20H15" />
    <g className="ic-h-spin"><path d="M28 18v10l6.5 4" stroke={G} strokeWidth={2} /></g>
    <circle cx={28} cy={28} r={2.6} fill={G} stroke="none" />
  </Icon>
)

/** Two tables side by side, a removed line and an added one, which trade places in weight on hover. */
export const Diff = ({ className }: P) => (
  <Icon className={className}>
    <rect x={6.5} y={10.5} width={19} height={35} rx={4} /><rect x={30.5} y={10.5} width={19} height={35} rx={4} />
    <path d="M11 19.5h10M11 36.5h10M35 19.5h10M35 36.5h10" />
    <rect className="ic-h-fade" x={10} y={26} width={12} height={4} rx={2} fill="var(--color-red)" stroke="none" />
    <rect className="ic-h-pop" x={34} y={26} width={12} height={4} rx={2} fill="var(--color-green)" stroke="none" />
  </Icon>
)

/** Three tables and the keys between them, which flow on hover. */
export const ErDiagram = ({ className }: P) => (
  <Icon className={className}>
    <rect x={5.5} y={7.5} width={18} height={14} rx={3.5} /><path d="M5.5 13h18" />
    <rect x={32.5} y={7.5} width={18} height={14} rx={3.5} /><path d="M32.5 13h18" />
    <rect x={19} y={34.5} width={18} height={14} rx={3.5} /><path d="M19 40h18" />
    <path className="ic-h-flow" d="M23.5 15h9M14.5 21.5V28H28v6.5" stroke={G} strokeWidth={2} />
  </Icon>
)

/** A frame open on one side with a block plugged into it, which is pulled and plugged back on hover. */
export const Plugins = ({ className }: P) => (
  <Icon className={className}>
    <path d="M37 11.5H13a5 5 0 0 0-5 5v23a5 5 0 0 0 5 5h24M14 21h8M14 28h6M14 35h8" />
    <g className="ic-h-plug"><rect x={29.5} y={20.5} width={16} height={15} rx={3.5} fill={G} /><path d="M45.5 25h5M45.5 31h5" /></g>
  </Icon>
)

/** A chat bubble writing a block, with the logo's cursor, which blinks on hover. */
export const Assistant = ({ className }: P) => (
  <Icon className={className}>
    <path d="M11 10.5h34a4.5 4.5 0 0 1 4.5 4.5v20a4.5 4.5 0 0 1-4.5 4.5H25l-9 8v-8h-5A4.5 4.5 0 0 1 6.5 35V15a4.5 4.5 0 0 1 4.5-4.5Z" />
    <path d="M14 20h22M14 28h11" />
    <rect className="ic-h-blink" x={29} y={23.5} width={5.5} height={9} rx={1.2} fill={G} stroke="none" />
  </Icon>
)

// Interface glyphs, 24 × 24.
function Glyph({ children, className, width = 2 }: { children: ReactNode; className: string; width?: number }) {
  return <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth={width} strokeLinecap="round" strokeLinejoin="round" className={className} aria-hidden="true">{children}</svg>
}
export const ArrowOut = ({ className = 'size-3.5' }: P) => <Glyph className={className}><path d="M7 17 17 7M9 7h8v8" /></Glyph>
export const Chevron = ({ className = 'size-4' }: P) => <Glyph className={className}><path d="m9 6 6 6-6 6" /></Glyph>
export const DownloadGlyph = ({ className = 'size-4.5' }: P) => <Glyph className={className} width={2.2}><path d="M12 4v11M7 10.5l5 5 5-5M5 20h14" /></Glyph>
export const CopyGlyph = ({ className = 'size-4' }: P) => <Glyph className={className} width={1.8}><rect x={8} y={8} width={12} height={12} rx={2.5} /><path d="M16 8V6.5A2.5 2.5 0 0 0 13.5 4h-7A2.5 2.5 0 0 0 4 6.5v7A2.5 2.5 0 0 0 6.5 16H8" /></Glyph>
export const CheckGlyph = ({ className = 'size-4' }: P) => <Glyph className={className} width={2.2}><path d="m5 12.5 5 4.5 9-10" /></Glyph>
export const PlayGlyph = ({ className = 'size-3.5' }: P) => <svg viewBox="0 0 24 24" className={className} aria-hidden="true"><path d="M8 5.2v13.6a1 1 0 0 0 1.5.86l11-6.8a1 1 0 0 0 0-1.72l-11-6.8A1 1 0 0 0 8 5.2Z" fill="currentColor" /></svg>
export const PauseGlyph = ({ className = 'size-3.5' }: P) => <svg viewBox="0 0 24 24" className={className} aria-hidden="true"><rect x={6} y={5} width={4} height={14} rx={1.2} fill="currentColor" /><rect x={14} y={5} width={4} height={14} rx={1.2} fill="currentColor" /></svg>
