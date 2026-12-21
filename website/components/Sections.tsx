'use client'
// The landing page: rounded panels on a dark page. Every moving picture is a recording of the real web UI
// against the docs demo databases (see website/README.md); the terminal UI appears once, near the end.
import { useEffect, useRef, useState, type CSSProperties } from 'react'
import { ArrowOut, Assistant, Chevron, Diff, Documents, DownloadGlyph, ErDiagram, Filters, History, ImportExport, PasteUrl, Plugins, PreviewSql, SafeMode, Structure } from './icons'
import { BREW, DOCS, ENGINES, GH } from '@/lib/site'
import { Capsules } from './Capsules'
import { Brand } from './logo'
import { Clip, CopyLine, EngineLogo, Feature, Lead, Pill, Window } from './ui'

const PAD = 'p-[clamp(28px,4.5vw,64px)]'
// Bump after re-recording, so browsers that kept the old clips fetch the new ones.
const CLIPS_V = 2
const PANEL = 'overflow-hidden rounded-[20px] ring-1 ring-white/[.06]'

export function Nav() {
  const [shown, setShown] = useState(false)
  useEffect(() => {
    const on = () => setShown(scrollY > 160)
    on(); addEventListener('scroll', on, { passive: true })
    return () => removeEventListener('scroll', on)
  }, [])
  return (
    <header className={`fixed inset-x-0 top-0 z-40 border-b border-white/6 bg-page/75 backdrop-blur-xl transition-transform duration-300 ${shown ? 'translate-y-0' : '-translate-y-full'}`}>
      <nav aria-label="Main" className="mx-auto flex h-14 items-center gap-7 px-[clamp(28px,4.5vw,70px)]">
        <a href="#top" className="flex items-center gap-2.5 text-[19px] font-medium no-underline"><Brand size={26} />manydb</a>
        <span className="flex-1" />
        <a href={DOCS} className="text-[15px] no-underline max-sm:hidden">Docs <ArrowOut className="inline size-3.5" /></a>
        <a href={GH} className="text-[15px] no-underline max-sm:hidden">GitHub <ArrowOut className="inline size-3.5" /></a>
        <a href="#install" className="rounded-full bg-blue px-4 py-1.5 text-[15px] font-medium text-page no-underline">Install</a>
      </nav>
    </header>
  )
}

export function Hero() {
  return (
    <section id="top" className="grid gap-1.5 lg:h-[min(100svh-12px,920px)] lg:min-h-[640px] lg:grid-cols-[27fr_46fr_27fr]">
      <div className={`${PANEL} flex flex-col justify-end bg-tile ${PAD} max-lg:pt-16`}>
        <Brand size={72} live layers />
        <h1 className="m-0 mt-8 text-[clamp(30px,2.3vw,36px)] font-medium leading-[1.08] tracking-[-.03em]">
          Meet manydb.<span className="block text-ink-2">Every database in a browser tab.</span>
        </h1>
        <div className="mt-8 flex flex-wrap gap-2">
          <Pill dark href="#install"><DownloadGlyph />Install</Pill>
          <Pill href={DOCS}>Docs</Pill>
        </div>
        <p className="sr-only">Works with {ENGINES.map((e) => e.name).join(', ')}.</p>
        <div aria-hidden="true" className="mt-10 overflow-hidden [mask-image:linear-gradient(90deg,transparent,black_10%,black_90%,transparent)]">
          <div className="flex w-max animate-marquee">
            {[...ENGINES, ...ENGINES].map((e, i) => (
              <span key={i} className="flex items-center gap-2 pr-7 text-[14px] text-ink-2">{e.slug ? <EngineLogo slug={e.slug} color={e.color} className="size-[18px]" /> : <span className="grid h-[18px] min-w-[18px] place-items-center rounded-[4px] px-[3px] text-[9px] font-bold leading-none text-page" style={{ background: e.color }}>{e.mark}</span>}{e.name}</span>
            ))}
          </div>
        </div>
      </div>

      <div className={`${PANEL} wallpaper relative animate-drift max-lg:aspect-[4/3.4]`}>
        <Window className="absolute left-[8%] top-[13%] w-[150%] animate-rise [animation-delay:.15s]">
          <Clip eager src={`/video/browse.mp4?v=${CLIPS_V}`} poster={`/video/browse.webp?v=${CLIPS_V}`} label="The web UI: opening the customers table, jumping to orders with Open anything, and filtering on paid" className="aspect-[1440/816]" button="bottom-3 left-3" />
        </Window>
        <div className="absolute bottom-[5%] left-1/2 flex -translate-x-1/2 max-sm:hidden items-center gap-2.5 whitespace-nowrap rounded-[18px] bg-black/35 px-4 py-2.5 font-mono text-[13.5px] shadow-[0_10px_30px_-10px_rgba(0,0,0,.6),inset_0_0_0_1px_rgba(255,255,255,.14)] backdrop-blur-xl">
          <span className="text-ink-2">$</span> manydb --frontend<i className="h-4 w-2 animate-blink bg-blue" />
        </div>
      </div>

      <div className={`${PANEL} wallpaper relative grid place-items-center [background-position:100%_80%] max-lg:py-14`}>
        <div className="w-[min(76%,290px)] animate-rise rounded-[48px] bg-[#0b0b0f] p-[9px] shadow-[0_40px_80px_-24px_rgba(30,20,60,.6),inset_0_0_0_1.5px_#3a3b44] [animation-delay:.3s]">
          <div className="relative overflow-hidden rounded-[40px] bg-[#16161e]">
            <div className="flex h-9 items-center justify-between px-7 pt-1 text-[12px] font-semibold text-white" aria-hidden="true">
              <span>9:41</span><i className="absolute left-1/2 top-[9px] h-[22px] w-[82px] -translate-x-1/2 rounded-full bg-black" /><span className="tracking-[2px]">•••</span>
            </div>
            <Clip src={`/video/phone.mp4?v=${CLIPS_V}`} poster={`/video/phone.webp?v=${CLIPS_V}`} label="The web UI on a phone: opening a connection, then tables from the object list" className="aspect-[390/800]" videoClass="object-top" button="bottom-3 right-3" />
          </div>
        </div>
      </div>
    </section>
  )
}

export function Intro() {
  return (
    <section className={`${PANEL} glow`}>
      <div className={`${PAD} max-w-[760px] pb-0!`}>
        <Lead dark title="manydb is a database client that runs on your machine and opens in your browser.">
          Run <code className="whitespace-nowrap font-mono text-[.9em] text-moon">manydb --frontend</code>, open the tab, and browse, edit and query with the keyboard or the mouse. It is one binary, with no account to make.
        </Lead>
      </div>
      <Clip
        src={`/video/query.mp4?v=${CLIPS_V}`} poster={`/video/query.webp?v=${CLIPS_V}`} label="The web UI: typing a query, running it, and turning the result into a bar chart"
        className="h-[clamp(300px,44vw,640px)] overflow-hidden [perspective:1700px] [mask-image:linear-gradient(to_bottom,transparent,black_22%,black_80%,transparent)]"
        videoClass="absolute! left-1/2 top-[14%] h-auto! w-[min(1320px,118%)]! max-w-none rounded-[14px] object-contain! shadow-[0_60px_120px_-30px_rgba(0,0,0,.9)] ring-1 ring-white/10 [transform:translateX(-50%)_rotateX(48deg)_rotateZ(-20deg)] origin-[50%_20%]"
        button="bottom-5 right-5"
      />
    </section>
  )
}

export function Changes() {
  return (
    <div className="grid gap-1.5 lg:grid-cols-2">
      <Clip src={`/video/edit.mp4?v=${CLIPS_V}`} poster={`/video/edit.webp?v=${CLIPS_V}`} label="The web UI: editing two cells, deleting a row, and previewing the SQL before it is sent" className={`${PANEL} aspect-square bg-night max-lg:aspect-[4/3]`} videoClass="scale-[1.12]" />
      <div className={`${PANEL} flex flex-col justify-center bg-tile ${PAD}`}>
        <Lead title="Nothing is sent until you choose Send changes.">Edits, new rows and deletions wait in a changeset. Undo one, discard them all, or read the SQL first.</Lead>
        <div className="mt-[clamp(40px,6vw,80px)] grid gap-10 sm:grid-cols-2">
          <Feature icon={<PreviewSql />} title="Preview SQL">See the exact statements before they run, and copy them if you would rather run them yourself.</Feature>
          <Feature icon={<SafeMode />} title="Safe modes">Each connection decides whether a write is sent, confirmed or needs a password. The server checks again, so the browser cannot skip it.</Feature>
        </div>
      </div>
    </div>
  )
}

type Cmd = { title: string; cmd: string; out?: string[]; note?: string }
const CMDS: Cmd[] = [
  { title: 'Print the MCP entry for your AI client.', cmd: 'manydb -mcp-config claude-code', out: ['# put this in .mcp.json (project) or ~/.claude.json', '{"mcpServers":{"manydb":{"command":"/usr/local/bin/manydb","args":["--mcp"]}}}'] },
  { title: 'Serve the tools over stdio.', cmd: 'manydb --mcp', note: 'Waits on stdin for the client, and exits when it closes.' },
  { title: 'Open the web UI for this machine.', cmd: 'manydb --frontend', out: ['manydb web UI: http://127.0.0.1:7788/'] },
  { title: 'Ask for a token as well.', cmd: 'manydb --frontend --secure', out: ['manydb web UI: http://127.0.0.1:7788/#token=4f0d9c2e7b1a8e35d6c0f9a2b7e41c58'] },
  { title: 'List every key binding.', cmd: 'manydb -keys', out: ['prefix: C-d   (every action below is: prefix, then the key)', '', '[global]', '  help                       ?          list key bindings', '  open_anything              p          open anything', '  open_connection            K          open connection', '  new_query_tab              e          new SQL editor tab', '  …'] },
]

export function Agents() {
  const [i, setI] = useState(0)
  const [typed, setTyped] = useState(0)
  const picked = useRef(false)
  const box = useRef<HTMLDivElement>(null)
  const c = CMDS[i]
  useEffect(() => { // type the command out, as a terminal would show it
    setTyped(0)
    if (matchMedia('(prefers-reduced-motion: reduce)').matches) { setTyped(c.cmd.length); return }
    const t = setInterval(() => setTyped((n) => (n >= c.cmd.length ? (clearInterval(t), n) : n + 1)), 32)
    return () => clearInterval(t)
  }, [c])
  useEffect(() => { // step through the list while it is on screen, until someone picks one
    let on = false
    const io = new IntersectionObserver(([e]) => { on = e.isIntersecting }, { threshold: 0.4 })
    io.observe(box.current!)
    const t = setInterval(() => { if (on && !picked.current && !matchMedia('(prefers-reduced-motion: reduce)').matches) setI((n) => (n + 1) % CMDS.length) }, 5200)
    return () => { io.disconnect(); clearInterval(t) }
  }, [])
  const done = typed >= c.cmd.length
  return (
    <section ref={box} className={`${PANEL} grid gap-12 glow text-moon lg:grid-cols-[5fr_6fr] ${PAD} lg:py-24`}>
      <div className="flex flex-col justify-center">
        <h2 className="m-0 max-w-[17ch] text-[clamp(26px,2.4vw,34px)] font-medium leading-[1.15] tracking-[-.02em]">An MCP server your AI client can drive</h2>
        <ul className="m-0 mt-9 list-none p-0">
          {CMDS.map((x, n) => (
            <li key={x.cmd}>
              <button type="button" aria-expanded={n === i} onClick={() => { picked.current = true; setI(n) }} className={`flex w-full cursor-pointer items-center gap-3 py-2.5 text-left text-[17px] transition-colors ${n === i ? 'text-moon' : 'text-moon-2 hover:text-moon'}`}>
                <Chevron className={`size-4 shrink-0 transition-transform duration-300 ${n === i ? 'rotate-90' : ''}`} />{x.title}
              </button>
              <div className={`grid transition-[grid-template-rows] duration-300 ${n === i ? 'grid-rows-[1fr]' : 'grid-rows-[0fr]'}`}>
                <div className="overflow-hidden"><code className="mb-2 ml-7 block w-fit max-w-[calc(100%-28px)] overflow-x-auto whitespace-nowrap rounded-[10px] bg-white/6 px-4 py-2.5 font-mono text-[13.5px]"><span className="text-moon-2">$ </span><span className="text-red">manydb</span>{x.cmd.slice(8)}</code></div>
              </div>
            </li>
          ))}
        </ul>
        <p className="m-0 mt-8 max-w-[46ch] text-[16px] text-moon-2">Each client gets a named token scoped to read-only, read-write or full access, limited to the connections you list.</p>
        <div className="mt-6 flex flex-wrap gap-2"><Pill onDark href={DOCS}>MCP docs <ArrowOut /></Pill><Pill onDark href={GH}>Source <ArrowOut /></Pill></div>
      </div>
      <div className="relative min-h-[360px] rounded-[16px] bg-[radial-gradient(rgba(255,255,255,.09)_1px,transparent_1px)] [background-size:18px_18px] lg:p-10">
        <div className="overflow-hidden rounded-[14px] bg-[#0a0b10] shadow-[0_40px_100px_-30px_rgba(0,0,0,.9)] ring-1 ring-white/10" aria-live="polite">
          <div className="flex items-center gap-2 border-b border-white/6 px-4 py-3 text-[12.5px] text-moon-2"><Brand size={16} /><b className="font-medium text-moon">manydb</b> ~/code/shop</div>
          <pre className="m-0 min-h-[300px] overflow-x-auto whitespace-pre-wrap break-all px-5 py-4 font-mono text-[13px] leading-[1.75]">
            <span className="text-green">❯ </span>{c.cmd.slice(0, typed)}{!done && <i className="inline-block h-[1em] w-[.55em] translate-y-[2px] animate-blink bg-moon" />}
            {done && (c.out ?? []).map((l, n) => <span key={c.cmd + n} className={`block animate-rise ${l.startsWith('#') ? 'text-moon-2' : l.startsWith('manydb web UI') ? 'text-blue' : 'text-moon/85'}`} style={{ animationDelay: `${n * 50}ms` }}>{l || ' '}</span>)}
            {done && c.note && <span className="block animate-rise text-moon-2">{c.note}</span>}
            {done && <span className="mt-1 block"><span className="text-green">❯ </span><i className="inline-block h-[1em] w-[.55em] translate-y-[2px] animate-blink bg-moon" /></span>}
          </pre>
        </div>
      </div>
    </section>
  )
}

export function Pair() {
  return (
    <div className="grid gap-1.5 lg:grid-cols-2">
      <div className={`${PANEL} flex flex-col bg-tile ${PAD}`}>
        <Window url="127.0.0.1:7788 — Shop prod replica" className="w-full">
          <Clip src={`/video/prod.mp4?v=${CLIPS_V}`} poster={`/video/prod.webp?v=${CLIPS_V}`} label="The web UI: picking a production connection turns the app red, and it is marked read only" className="aspect-[1440/816]" />
        </Window>
        <div className="mt-[clamp(32px,5vw,72px)]">
          <Lead title="Colour every connection.">Production turns red: the badge, the active tab, the selected row and the focus ring. A read-only connection says so in the top bar.</Lead>
          <ul className="m-0 mt-7 flex list-none flex-wrap gap-2 p-0">
            {[['Local', 'bg-blue'], ['Staging', 'bg-purple'], ['Production', 'bg-red']].map(([n, c]) => (
              <li key={n} className="flex items-center gap-2 rounded-full bg-white/7 px-4 py-1.5 text-[15px]"><i className={`size-2 rounded-full ${c}`} />{n}</li>
            ))}
          </ul>
        </div>
      </div>
      <div className={`${PANEL} flex flex-col bg-tile ${PAD}`}>
        <Window className="w-full">
          {/* eslint-disable-next-line @next/next/no-img-element */}
          <img src="/img/web-automation-mcp-approval.webp" width={1800} height={1125} loading="lazy" alt="The web UI asking whether to allow a write that an AI client sent over MCP." className="block h-auto w-full" />
        </Window>
        <div className="mt-[clamp(32px,5vw,72px)]">
          <Lead title="Keep the last word.">A write from an AI client can stop and wait for you to approve it, in whichever UI you have open. Every call is in the activity log.</Lead>
        </div>
      </div>
    </div>
  )
}

// The engines spill across the card the way Rex's capsules do: a field of glass capsules over the top and the right,
// running off the edges and overlapping, with the copy in the open corner at the bottom left. On a phone
// or a tablet the field sits above the copy.
export function Engines() {
  return (
    <section className={`${PANEL} relative glow text-moon lg:flex lg:min-h-[clamp(860px,62vw,940px)] lg:items-end`}>
      <Capsules />
      <div className={`relative z-10 ${PAD} lg:max-w-[min(640px,45%)] max-lg:pt-4`}>
        <Lead dark title="Twenty-five engines, one grid.">Relational, analytical, document, key-value and time-series databases, on your machine or in the cloud. Redshift, Greenplum and Vertica connect through the PostgreSQL driver, SingleStore through MySQL’s.</Lead>
        <div className="mt-14 grid gap-10 sm:grid-cols-2">
          <Feature dark icon={<PasteUrl />} title="Paste a URL">Paste a connection URL and you are in. SSH tunnels and TLS are there when you need them.</Feature>
          <Feature dark icon={<Documents />} title="Documents too">MongoDB, Redis, DynamoDB and Elasticsearch add Json and Tree views beside the grid.</Feature>
        </div>
      </div>
    </section>
  )
}

const FEATS = [
  [Filters, 'Filters and quick look', 'Filter, sort and find in any grid.'],
  [Structure, 'Structure editor', 'Change columns and indexes, with a SQL preview.'],
  [ImportExport, 'Import and export', 'Move data in and out, back up and restore.'],
  [History, 'History', 'Saved queries, history and metrics boards.'],
  [Diff, 'Diff', 'Compare two schemas, or the data in two tables.'],
  [ErDiagram, 'ER diagram', 'Drawn from your foreign keys.'],
  [Plugins, 'Plugins', 'Add your own, in JavaScript or SQL.'],
  [Assistant, 'AI assistant', 'Writes SQL blocks you can run.'],
] as const

export function Features() {
  return (
    <section className={`${PANEL} bg-tile ${PAD} lg:py-24`} aria-label="More features">
      <ul className="m-0 grid list-none grid-cols-2 gap-x-6 gap-y-12 p-0 lg:grid-cols-4 lg:gap-x-8 lg:gap-y-16">
        {FEATS.map(([Icon, t, d], n) => (
          <li key={t} className="group text-center" style={{ '--i': n } as CSSProperties}>
            <Icon className="mx-auto size-16" />
            <h3 className="m-0 mt-4 text-[19px] font-medium">{t}</h3>
            <p className="m-0 mx-auto mt-1 max-w-[22ch] text-[17px] leading-[1.45] text-ink-2">{d}</p>
          </li>
        ))}
      </ul>
    </section>
  )
}

export function Terminal() {
  return (
    <section className={`${PANEL} grid items-center gap-12 bg-tile ${PAD} lg:grid-cols-[4fr_7fr]`}>
      <div>
        <Lead title="Prefer the terminal?">Run manydb without <code className="font-mono text-[.9em]">--frontend</code> and the same app opens in your terminal, with the same keys and the same config. It works over SSH like any terminal program.</Lead>
        <CopyLine text="manydb" className="mt-8 w-fit" />
      </div>
      {/* eslint-disable-next-line @next/next/no-img-element */}
      <img src="/img/tui-browsing-grid-overview.webp" width={1800} height={1062} loading="lazy" alt="The terminal UI showing the orders table, with an overview of its columns, indexes and foreign keys." className="block h-auto w-full rounded-[12px] shadow-[0_30px_80px_-24px_rgba(0,0,0,.8)] ring-1 ring-white/8" />
    </section>
  )
}

export function Install() {
  return (
    <section id="install" className="scroll-mt-20 px-[clamp(28px,4.5vw,64px)] py-[clamp(56px,8vw,110px)]">
      <div className="flex flex-wrap items-center gap-x-7 gap-y-6">
        <Brand size={80} live layers />
        <h2 className="m-0 text-[clamp(28px,3vw,42px)] font-medium tracking-[-.03em]">Install manydb</h2>
        <span className="flex-1" />
        <div className="flex gap-2"><Pill href={DOCS} className="text-[18px]">Docs</Pill><Pill dark href={`${GH}/releases`} className="text-[18px]"><DownloadGlyph className="size-5" />Download</Pill></div>
      </div>
      <div className="mt-10 grid grid-cols-[minmax(0,1fr)] gap-6 text-[15px] text-ink-2 md:grid-cols-[1.5fr_1fr_1fr]">
        <div><p className="m-0 mb-3 text-ink">With Homebrew</p><CopyLine text={BREW} /></div>
        <div><p className="m-0 mb-3 text-ink">Release binaries</p>Linux, macOS and Windows on amd64 and arm64, from the <a href={`${GH}/releases`} className="text-ink underline decoration-blue underline-offset-4 hover:text-blue">Releases page</a>.</div>
        <div><p className="m-0 mb-3 text-ink">From source</p><code className="font-mono text-ink">make web build</code>, with Go, and Node 22.18 or later for the web app.</div>
      </div>
    </section>
  )
}

export function Footer() {
  return (
    <footer className="flex items-center gap-6 px-[clamp(28px,4.5vw,64px)] pb-10 font-mono text-[14px]">
      <a href="#top" className="flex items-center gap-2 text-[16px] font-medium no-underline"><Brand size={20} />manydb</a>
      <i className="h-px flex-1 bg-white/10" />
      <a href={GH} className="no-underline">GitHub</a><a href={DOCS} className="no-underline">Docs</a><a href={`${GH}/releases`} className="no-underline max-sm:hidden">Releases</a>
    </footer>
  )
}
