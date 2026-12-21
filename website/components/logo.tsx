'use client'
// The project's logo, drawn from the same geometry and colours as web/public/favicon.svg (the app's favicon), so
// it can move. live: the dots come in one after another around the orbit, and the cursor then blinks, as a terminal's would.
// layers: two plates under the tile, like disks in a database, the way the hero shows an app icon.
const ORBIT = ['#7aa2f7', '#bb9af7', '#73daca']
const DOTS: [number, number, number][] = [
  [256, 102, 0], [365, 147, 1], [410, 256, 0], [365, 365, 1], [256, 410, 2], [147, 365, 0], [102, 256, 1], [147, 147, 2],
]

export function Brand({ size = 64, live = false, layers = false, className = '' }: { size?: number; live?: boolean; layers?: boolean; className?: string }) {
  return (
    <span className={`relative inline-block shrink-0 ${className}`} style={{ width: size, height: size + (layers ? size * 0.2 : 0) }} aria-hidden="true">
      {layers && [2, 1].map((n) => (
        <span
          key={n}
          className="absolute inset-x-0 top-0 rounded-[21.9%]"
          style={{
            height: size,
            transform: `translateY(${n * size * 0.1}px) scale(${1 - n * 0.07})`,
            background: n === 2 ? 'linear-gradient(160deg,#41588f,#26335f)' : 'linear-gradient(160deg,#6681c4,#3b5190)',
            boxShadow: 'inset 0 1px 0 rgba(255,255,255,.22), 0 14px 28px -10px rgba(0,0,0,.7)',
          }}
        />
      ))}
      <svg viewBox="0 0 512 512" width={size} height={size} className={`absolute left-0 top-0 ${live ? 'logo-live' : ''} ${size >= 40 ? 'drop-shadow-[0_18px_30px_rgba(88,117,178,.45)]' : ''}`}>
        <rect x={3} y={3} width={506} height={506} rx={109} fill="#1a1b26" stroke="rgba(255,255,255,.14)" strokeWidth={6} />
        {DOTS.map(([cx, cy, g], i) => <circle key={i} cx={cx} cy={cy} r={28} fill={ORBIT[g]} className="logo-dot" style={live ? { animationDelay: `${0.2 + i * 0.12}s` } : undefined} />)}
        <rect x={218} y={192} width={76} height={128} rx={20} fill="#fff" className="logo-cursor" />
      </svg>
    </span>
  )
}
