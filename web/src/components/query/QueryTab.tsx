import { JsonView } from '../grid/JsonView'
import { useEffect, useId, useMemo, useRef, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import CodeMirror from '@uiw/react-codemirror'
import { MySQL, PostgreSQL, StandardSQL } from '@codemirror/lang-sql'
import { EditorSelection, EditorState, Prec } from '@codemirror/state'
import { LanguageSupport, foldEffect, foldedRanges, unfoldEffect } from '@codemirror/language'
import { EditorView as View, crosshairCursor, highlightWhitespace, keymap, rectangularSelection, type EditorView } from '@codemirror/view'
import { SearchQuery, findNext, findPrevious, getSearchQuery, openSearchPanel, selectNextOccurrence, selectSelectionMatches, setSearchQuery } from '@codemirror/search'
import { autocompletion, closeCompletion, startCompletion } from '@codemirror/autocomplete'
import { selectAll, toggleBlockComment, toggleComment } from '@codemirror/commands'
import { Vim, vim } from '@replit/codemirror-vim'
import { api, ApiError, beacon, download, postQuery, qs, saveBlob, stream, type Column, type DbObject, type ExecItem, type Gate, type Meta, type Plan, type SessionInfo, type Sort, type Val } from '../../utils/api'
import { contextOf } from '../../utils/keys'
import { copyText, formatRows, type CopyFormat } from '../../utils/copy'
import { ChartView } from './Chart'
import { CopyAsDialog } from './CopyAsDialog'
import { ExportDialog } from '../tools/ExportDialog'
import { VariablesDialog } from './VariablesDialog'
import { Dialog, GateFields, PlanDialog, ask, confirm } from '../shell/Dialogs'
import { Select, type SelectHandle } from '../shell/Select'
import { Grid, isNumeric, show, type GridRow, type Range } from '../grid/Grid'
import { FindBar, newFind, type FindState } from '../grid/GridFind'
import { SetValueDialog } from '../grid/SetValueDialog'
import { SortDialog } from '../grid/SortDialog'
import { cellsAs, columnText, rectOf, rectSize } from '../../utils/selection'
import { listOf, menuItems } from '../../utils/contextmenu'
import { cfg } from '../../utils/config'
import { foldedIndexes, loadHashes, saveHashes, stmtHash } from '../../utils/folds'
import { ItemMenu } from '../grid/ItemMenu'
import { cellMatches, findNext as findCell, replaceIn } from '../../utils/gridfind'
import { dupVals, editedMap, emptyPend, pendCount, planBody, setEdit, toggleDelete, type Pend } from '../../utils/pending'
import { CellEditor, type CellTarget } from '../grid/CellEditor'
import { ExplainDialog } from './ExplainDialog'
import { completionKeys, completionSource, type Env } from './Completion'
import { cmTheme } from './cmtheme'
import { normItem, stmtAt } from '../../utils/results'

// parameter values are remembered per session, so running a statement again pre-fills the dialog
const savedVars: Record<string, Record<string, string>> = {}

type Pending = { body: Record<string, unknown>; gate: Gate; statements: string[]; label: string; error?: string }

// editor toggles are remembered for the browser, not per tab
// vim ex commands: the engine ships :<n> (go to line), :noh and visual mode / counts; :w :wq :q :q! are ours and reach the visible query tab through this event.
// shortcut: the ex commands are global to the vim engine, so they are registered once and the tab that is shown answers.
let vimEx = false
function defineVimEx() {
  if (vimEx) return
  vimEx = true
  const go = (name: string) => window.dispatchEvent(new CustomEvent('webtuidb:vim-ex', { detail: { name } }))
  Vim.defineEx('write', 'w', () => go('w'))
  Vim.defineEx('wq', undefined, () => go('wq'))
  Vim.defineEx('xit', 'x', () => go('wq'))
  Vim.defineEx('quit', 'q', (_cm, p) => go(String(p?.argString ?? '').trim().startsWith('!') ? 'q!' : 'q'))
}

const flag = (k: string) => { try { return localStorage.getItem(k) === '1' } catch { return false } }
const setFlag = (k: string, v: boolean) => { try { localStorage.setItem(k, v ? '1' : '0') } catch { /* private mode */ } }

// the modifier of the run keys, by its name on this machine's keyboard (the symbols ⌘ and ⇧ are not in the mono face and came out too small to read)
const MOD = typeof navigator !== 'undefined' && /Mac|iPhone|iPad/.test(navigator.platform) ? 'Cmd' : 'Ctrl'

// the text of a result tab: the statement on one line, without the comments in front of it (a chart directive or a
// note is not what tells two results apart)
const tabText = (stmt: string) => { const code = stmt.replace(/^(?:\s*(?:--[^\n]*(?:\n|$)|\/\*[\s\S]*?\*\/))+/, '').trim(); return (code || stmt).replace(/\s+/g, ' ') }

export function QueryTab({ sid, info, meta, initial, notify, shown, autorun, tabKey, savedName, onText, onCancel, onDirty, onTx, onClose, onSaved }: { sid: string; info: SessionInfo; meta: Meta; initial: string; tabKey: string; notify: (m: string) => void; shown?: boolean; autorun?: boolean; savedName?: string; onText?: (t: string) => void; onCancel?: () => void; onDirty?: (dirty: boolean) => void; onTx?: (open: boolean) => void; onClose?: () => void; onSaved?: (name: string) => void }) {
  const [vimOn, setVimOn] = useState(() => flag('webtuidb-vim'))
  const [invis, setInvis] = useState(() => flag('webtuidb-invisibles'))
  const ed = meta.config.editor
  const [edH, setEdH] = useState(() => { try { return Math.max(80, Math.min(900, Number(localStorage.getItem('webtuidb-editor-h')) || 220)) } catch { return 220 } })
  const dragH = (e: React.MouseEvent) => {
    e.preventDefault()
    const y0 = e.clientY, h0 = edH
    let h = h0
    const move = (m: MouseEvent) => { h = Math.max(80, Math.min(900, h0 + m.clientY - y0)); setEdH(h) }
    const off = () => { window.removeEventListener('mousemove', move); window.removeEventListener('mouseup', up); dragOff.current = null }
    const up = () => { off(); try { localStorage.setItem('webtuidb-editor-h', String(h)) } catch { /* private mode */ } }
    window.addEventListener('mousemove', move); window.addEventListener('mouseup', up)
    dragOff.current = off
  }
  const dragOff = useRef<(() => void) | null>(null) // a tab closed mid-drag takes its window listeners with it
  useEffect(() => () => dragOff.current?.(), [])
  const [wrap, setWrap] = useState(() => { try { const v = localStorage.getItem('webtuidb-wrap'); return v === null ? !!ed.Wrap : v === '1' } catch { return !!ed.Wrap } })
  const [text, setTextState] = useState(initial)
  const setText = (t: string) => { setTextState(t); onText?.(t) }
  const [showRes, setShowRes] = useState(true)
  const [msgView, setMsgView] = useState(false)
  const uid = useId() // ties each result tab to the result panel for screen readers
  const [results, setResults] = useState<ExecItem[]>([])
  const [active, setActive] = useState(0)
  useEffect(() => { setMsgView(false); setChart(false); setJson(false) }, [active]) // the view toggles belong to one result: another tab starts on its rows
  const [error, setError] = useState('')
  const [running, setRunning] = useState(false)
  const [limit, setLimit] = useState(0)
  const [gate, setGate] = useState<Pending | null>(null)
  const [password, setPassword] = useState('')
  const [json, setJson] = useState(false)
  const [sel, setSel] = useState<string | null>(null)
  const [cell, setCell] = useState<CellTarget | null>(null)
  const [vars, setVars] = useState<{ names: string[]; body: Record<string, unknown> } | null>(null)
  const [dlg, setDlg] = useState<'' | 'export' | 'copyas' | 'cellsas' | 'setvalue' | 'sort'>('')
  const [cmenu, setCmenu] = useState<{ x: number; y: number } | null>(null) // the result cell menu
  const [hmenu, setHmenu] = useState<{ x: number; y: number; col: string } | null>(null) // the column header menu
  const [cursor, setCursor] = useState<{ col: number; range: Range | null }>({ col: 0, range: null })
  const [rsort, setRsort] = useState<Sort[]>([]) // client-side sort of the loaded rows
  const root = useRef<HTMLDivElement>(null)
  const savedAs = useRef(savedName ?? '') // the saved query this tab writes to: [editor] auto_save_queries saves on every change
  const lastSaved = useRef(initial)
  const [chart, setChart] = useState(false)
  const [syntax, setSyntaxState] = useState(() => { try { return localStorage.getItem('webtuidb-mongo-syntax') === 'command' ? 'command' : 'shell' } catch { return 'shell' } }) // Mongo: shell JavaScript or a command document
  const setSyntax = (v: string) => { setSyntaxState(v); try { localStorage.setItem('webtuidb-mongo-syntax', v) } catch { /* private mode */ } }
  const [slow, setSlow] = useState(false) // the query ran past [general] query_timeout_secs: keep waiting or cancel
  const [slowTick, setSlowTick] = useState(0)
  const timeoutSecs = Number(meta.config.general.QueryTimeoutSecs) || 0
  const [find, setFind] = useState<FindState | null>(null) // the results find / replace bar; null = closed
  const [focusCell, setFocusCell] = useState<{ row: string; col: number; n: number } | null>(null)
  const focusN = useRef(0)
  // pending changes of the editable results, by resultId (a re-run gets a new id). hist is the undo stack: the state before each change.
  const [pends, setPends] = useState<Record<string, Pend>>({})
  const hist = useRef<{ id: string; p: Pend }[]>([])
  const nextId = useRef(1)
  const [plan, setPlan] = useState<Plan | null>(null)
  const busy = useRef(false)
  const pendingTotal = Object.values(pends).reduce((n, p) => n + pendCount(p), 0)
  useEffect(() => { onDirty?.(pendingTotal > 0) }, [pendingTotal]) // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(() => () => onDirty?.(false), []) // eslint-disable-line react-hooks/exhaustive-deps
  const [explain, setExplain] = useState<{ Text: string; Current?: boolean; Offset?: number } | null>(null)
  const pinId = tabKey.replace(/[^A-Za-z0-9_-]/g, '_')
  const [pinned, setPinned] = useState(false) // this tab keeps one dedicated connection (BEGIN, SET and temp tables carry over)
  const pinnedRef = useRef(false); pinnedRef.current = pinned
  const [inTx, setInTx] = useState(false) // a transaction is open on the pinned connection (the server says, after each run)
  useEffect(() => { onTx?.(inTx) }, [inTx]) // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(() => () => onTx?.(false), []) // eslint-disable-line react-hooks/exhaustive-deps
  // the server pins a tab whose run starts with BEGIN and releases that pin at COMMIT / ROLLBACK (session.autoPin)
  const txState = (d: { pinned?: boolean; inTx?: boolean; autoPinned?: boolean }) => {
    if (d.pinned === undefined) return
    if (d.autoPinned && !pinnedRef.current) notify('This tab now keeps one connection until COMMIT or ROLLBACK')
    setPinned(!!d.pinned); setInTx(!!d.inTx)
  }
  useEffect(() => {
    const gone = () => { if (pinnedRef.current) beacon(`/sessions/${sid}/pin/${pinId}`) } // the server also sweeps pins idle for 10 minutes
    window.addEventListener('pagehide', gone)
    return () => { window.removeEventListener('pagehide', gone); if (pinnedRef.current) api('DELETE', `/sessions/${sid}/pin/${pinId}`).catch(() => {}) }
  }, [])
  const colCache = useRef(new Map<string, Promise<string[]>>())
  const objs = useQuery({ queryKey: ['acobjects', sid, info.database, info.schema], queryFn: () => api<DbObject[]>('GET', `/sessions/${sid}/objects` + (info.schema ? `?schema=${encodeURIComponent(info.schema)}` : '')), gcTime: 0 })
  const saved = useQuery({ queryKey: ['acqueries'], queryFn: () => api<{ Name: string; SQL: string; Keywords: string[] | null }[]>('GET', '/queries'), gcTime: 0 })
  const colRef = useRef(0)
  const view = useRef<EditorView | null>(null) // the editor that has the focus
  // split_down: a second editor stacked under the first. shortcut: its text is not saved with the tab, and a run sends the focused editor's text
  const [second, setSecond] = useState<string | null>(null)
  const views = useRef<(EditorView | null)[]>([null, null])
  const [pane, setPane] = useState(0)
  // block_select: a rectangle grown from the cursor with the arrows (or Shift-Alt-arrows at any time)
  const [blockOn, setBlockOn] = useState(false)
  const blockOnRef = useRef(false); blockOnRef.current = blockOn
  const blk = useRef<{ a: { line: number; col: number }; h: { line: number; col: number }; head: number } | null>(null)
  const ctrl = useRef<AbortController | null>(null)

  const send = async (body: Record<string, unknown>) => {
    if (running) return
    if (pendingTotal > 0 && !(await confirm('Discard pending changes in the result tabs?', undefined, 'Discard'))) return
    setPends({}); hist.current = []
    // like the terminal: with [editor] query_params off, variables the Variables dialog knows are sent unbound, so say how to bind them
    if (!ed.QueryParams && body.vars === undefined && Object.keys(savedVars[sid] ?? {}).some((k) => new RegExp(`:${k.replace(/\W/g, '')}\\b`).test(String(body.text ?? '')))) notify('Parameters are off: set [editor] query_params = true to bind :name on every run')
    const mine = ctrl.current = new AbortController()
    setRunning(true); setError(''); setGate(null)
    const t0 = performance.now()
    try {
      const keep = meta.config.editor.ResultMode === 'append' ? results : results.filter((r) => r.pinned) // append: earlier result tabs stay; a pinned one always does
      const req = { ...body, limit, pin: pinned ? pinId : undefined, tab: info.pinnable ? pinId : undefined, syntax: info.caps.Editor === 'mongo' ? syntax : undefined }
      // a big result streams in, so the first rows show while the rest arrives; small ones keep the one-shot path
      let items: ExecItem[]
      if (limit < 0 || (limit || info.rowLimit || -1) > 1000) items = await runStream(req, mine.signal, keep)
      else { const r = await api<{ results: ExecItem[]; pinned?: boolean; inTx?: boolean; autoPinned?: boolean }>('POST', `/sessions/${sid}/exec`, req, mine.signal); txState(r); items = r.results.map(normItem) }
      const at = items.findIndex((x) => x.error)
      setResults([...keep, ...items]); setJson(false); setChart(false); setFind(null); setFocusCell(null); setActive(items.length ? keep.length + Math.max(0, at) : Math.max(0, keep.length - 1)); setPassword('')
      if (!items.length) setError('Nothing ran. Type a statement first.')
    } catch (e) {
      if (e instanceof DOMException && e.name === 'AbortError') setError(`Cancelled after ${Math.round(performance.now() - t0)} ms.`)
      else if (e instanceof ApiError && e.status === 422 && e.body.params) {
        setVars({ names: e.body.params, body })
      } else if (e instanceof ApiError && e.status === 409 && e.body.gate) {
        setGate({ body, gate: e.body.gate, statements: e.body.statements ?? [], label: e.body.level ?? '', error: password ? e.message : undefined })
      } else setError(e instanceof Error ? e.message : String(e))
    } finally { setRunning(false) }
  }
  // POST .../exec/stream: columns, then rows in batches, then done per statement. A cancel keeps the rows that arrived.
  const runStream = async (req: Record<string, unknown>, signal: AbortSignal, keep: ExecItem[]) => {
    const items: ExecItem[] = []
    let last = 0
    const show = (force = false) => { if (force || performance.now() - last > 120) { last = performance.now(); setResults([...keep, ...items.map((x) => ({ ...x }))]) } }
    try {
      await stream('POST', `/sessions/${sid}/exec/stream`, req, (ev, d) => {
        if (ev === 'columns') { items[d.i] = { stmt: d.stmt, label: d.label || undefined, columns: d.columns ?? [], cells: [], affected: 0, hasRows: true, durationMs: 0, truncated: false, editable: false }; if (d.i === 0) setActive(keep.length); show(true) }
        else if (ev === 'rows') { items[d.i].cells.push(...d.cells); show() }
        else if (ev === 'done') {
          const it = items[d.i] ?? { stmt: d.stmt, columns: [], cells: [], affected: 0, hasRows: false, durationMs: 0, truncated: false, editable: false }
          items[d.i] = { ...it, label: d.label || it.label, error: d.error || undefined, affected: d.affected, message: d.message, noticeId: d.noticeId || undefined, durationMs: d.durationMs, truncated: d.truncated, hasRows: d.hasRows, docs: d.docs ?? undefined, editable: !!d.editable, table: d.table ?? undefined, resultId: d.resultId || undefined }
          show(true)
        } else if (ev === 'end') txState(d)
      }, signal)
    } catch (e) { show(true); throw e }
    return items
  }
  useEffect(() => {
    if (!running) return setSlow(false)
    if (!timeoutSecs) return
    const t = setTimeout(() => setSlow(true), timeoutSecs * 1000)
    return () => clearTimeout(t)
  }, [running, timeoutSecs, slowTick])
  const cancel = () => { if (running) { ctrl.current?.abort(); onCancel?.() } }
  const togglePin = async () => {
    if (pinned && inTx && !(await confirm('This tab has an open transaction. Release the connection and roll back?', 'Everything since BEGIN is rolled back. COMMIT first to keep it.', 'Roll back and release'))) return
    try {
      if (pinned) await api('DELETE', `/sessions/${sid}/pin/${pinId}`)
      else await api('POST', `/sessions/${sid}/pin/${pinId}`)
      setPinned(!pinned); setInTx(false); notify(pinned ? 'Connection released' : 'This tab now keeps one connection: BEGIN and SET carry over. Pin again to release it.')
    } catch (e) { notify(e instanceof Error ? e.message : String(e)) }
  }
  useEffect(() => () => ctrl.current?.abort(), [])
  useEffect(() => { if (autorun) setTimeout(() => runRef.current(true)) }, []) // the assistant's Run: through the normal path, so safe mode applies

  const run = (all: boolean) => {
    const v = view.current; if (!v) return
    const doc = v.state.doc.toString(), sel = v.state.selection.main
    if (!sel.empty) return send({ text: v.state.sliceDoc(sel.from, sel.to) })
    if (all) return send({ text: doc })
    // the server cuts statements at byte offsets, so convert the cursor from UTF-16 units
    send({ text: doc, current: true, offset: new TextEncoder().encode(doc.slice(0, sel.head)).length })
  }
  const runRef = useRef(run); runRef.current = run
  const limitBox = useRef<SelectHandle>(null)
  // Fold by statement: statement offsets come from the server's db.Split so indexes match the terminal's. The hidden part starts at the end of the statement's first line.
  // The server keeps the folded indexes ([]int, /api/state/folds); the client also keeps the FNV-1a hash of each folded statement's trimmed text (folds.ts),
  // so after an edit above, or when the tab opens again, the fold goes back on the same statement. Identical statements share a hash, like the terminal's.
  // shortcut: a gutter click is saved by the next edit or fold command, not at once.
  const stmtRanges = async (v: EditorView) => {
    const doc = v.state.doc
    return (await api<[number, number][]>('POST', '/split', { text: doc.toString(), dialect: info.caps.Dialect })).map(([a, b]) => ({ from: doc.lineAt(a).to, to: b, text: doc.sliceString(a, b) })) // one-line statements get an empty range (from >= to) to keep indexes aligned
  }
  const foldKeyQ = `?key=${encodeURIComponent(tabKey)}`
  const saveFolds = (v: EditorView, rs: { from: number; to: number; text: string }[]) => {
    const idx: number[] = [], hashes: string[] = []
    rs.forEach((x, k) => foldedRanges(v.state).between(x.from, x.from, (a) => { if (a === x.from) { idx.push(k); hashes.push(stmtHash(x.text)) } }))
    saveHashes(tabKey, hashes)
    api('PUT', '/state/folds' + foldKeyQ, idx).catch(() => {})
  }
  const foldStatement = async () => {
    const v = view.current; if (!v) return
    const rs = await stmtRanges(v), head = v.state.selection.main.head
    const r = rs.find((x) => head >= v.state.doc.lineAt(x.from).from && head <= x.to)
    if (!r || r.from >= r.to) { notify('No multi-line statement here to fold'); return }
    const was = (() => { let f = false; foldedRanges(v.state).between(r.from, r.from, (a) => { f = a === r.from }); return f })()
    v.dispatch({ effects: (was ? unfoldEffect : foldEffect).of({ from: r.from, to: r.to }) })
    saveFolds(v, rs)
  }
  const restoreFolds = async (v: EditorView) => {
    try {
      const [idx, rs] = await Promise.all([api<number[]>('GET', '/state/folds' + foldKeyQ), stmtRanges(v)])
      const hashes = loadHashes(tabKey)
      const want = hashes ? foldedIndexes(hashes, rs.map((x) => x.text)) : idx
      const effects = want.flatMap((k) => rs[k] && rs[k].from < rs[k].to ? [foldEffect.of({ from: rs[k].from, to: rs[k].to })] : [])
      if (effects.length) v.dispatch({ effects })
      if (hashes && JSON.stringify(want) !== JSON.stringify(idx)) saveFolds(v, rs) // the statements moved: the server's indexes follow
    } catch { /* folds are a convenience */ }
  }
  const foldTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined)
  const syncFolds = () => { // after an edit: the folded statements may have moved, so the saved indexes are derived again from what is folded now
    clearTimeout(foldTimer.current)
    foldTimer.current = setTimeout(async () => {
      const v = views.current[0]
      if (!v || (!foldedRanges(v.state).size && !loadHashes(tabKey)?.length)) return
      try { saveFolds(v, await stmtRanges(v)) } catch { /* a convenience */ }
    }, 1200)
  }
  useEffect(() => () => clearTimeout(foldTimer.current), [])
  useEffect(() => {
    if (!shown) return
    // answered only while the focus is in an editable result grid (the editor keeps undo, add_row etc. otherwise)
    const resActs: Record<string, () => void> = { add_row: addRow, duplicate_rows: duplicate, delete_rows: delRows, commit, preview, discard, undo, set_value: setValue }
    const acts: Record<string, () => void> = {
      run_current: () => run(false), run_all: () => run(true), cancel_query: cancel, explain: explainNow, pin_connection: () => (info.pinnable ? togglePin() : notify(`${info.driver} cannot pin a connection to a tab`)),
      toggle_results: () => setShowRes((v) => !v),
      wrap_lines: () => { setFlag('webtuidb-wrap', !wrap); setWrap(!wrap) },
      cleanup_variables: () => { delete savedVars[sid]; notify('Forgot the remembered variables') },
      toggle_comment: () => view.current && toggleComment(view.current), block_comment: () => view.current && toggleBlockComment(view.current),
      upper_case: () => mapSel((t) => t.toUpperCase()), lower_case: () => mapSel((t) => t.toLowerCase()),
      capitalize: () => mapSel((t) => t.toLowerCase().replace(/(^|[^\p{L}\p{N}_])(\p{L})/gu, (_, a, b) => a + b.toUpperCase())),
      use_selection_find: useSelectionFind, jump_to_selection: () => { const v = view.current; if (v) { v.focus(); v.dispatch({ effects: View.scrollIntoView(v.state.selection.main.head, { y: 'center' }) }) } },
      complete: () => { if (view.current) { view.current.focus(); startCompletion(view.current) } },
      save_sql_as: saveSqlAs,
      add_to_queries: () => { if (text.trim()) void save() }, set_limit: () => limitBox.current?.open(),
      beautify: () => reformat('beautify'), uglify: () => reformat('uglify'), variables: askVars,
      find: () => { if (contextOf() === 'results' && cur?.hasRows) setFind((f) => f ?? newFind()); else findInEditor() }, find_replace: findInEditor,
      export: () => { if (cur?.hasRows && !cur.error) setDlg('export'); else notify('Run a query first, then export its result') },
      copy_rows: () => copyRows('Plain'), copy_rows_as: () => { if (cur?.hasRows) setDlg('copyas') }, copy_cells: copyCell,
      copy_cells_as: () => { if (cur?.hasRows) setDlg('cellsas') }, copy_column: () => copyColumn(), column_menu: () => { if (cur?.hasRows && !chart) headerAt(Math.min(colRef.current, cur.columns.length - 1)) },
      chart: () => { if (cur?.hasRows) setChart(!chart) }, load_more: loadMore,
      // select_next_occurrence ADDS a caret (CodeMirror keeps the earlier ranges; allowMultipleSelections is on in ext below), unlike the terminal's single jumping cursor
      select_next_occurrence: () => view.current && selectNextOccurrence(view.current), select_all_occurrences: () => view.current && selectSelectionMatches(view.current),
      select_word: selectWord, select_all: () => { const v = view.current; if (v) { v.focus(); selectAll(v) } },
      vim_mode: () => { setFlag('webtuidb-vim', !vimOn); setVimOn(!vimOn); notify(`Vim keys ${vimOn ? 'off' : 'on'}`) },
      fold: foldStatement,
      split_down: toggleSecond, block_select: toggleBlock,
      find_next: () => (contextOf() === 'results' && find ? stepRes(1) : stepFind(findNext)), find_prev: () => (contextOf() === 'results' && find ? stepRes(-1) : stepFind(findPrevious)),
      ...(second !== null ? { next_pane: () => focusPane(1 - pane), prev_pane: () => focusPane(1 - pane) } : {}),
      invisibles: () => { setFlag('webtuidb-invisibles', !invis); setInvis(!invis) },
    }
    const h = (e: Event) => { if (e.defaultPrevented) return; const a = (e as CustomEvent).detail.action; const f = acts[a] ?? (canEdit && contextOf() === 'results' ? resActs[a] : undefined); if (f) { e.preventDefault(); f() } }
    // plugin output of type sql lands in the editor of the visible query tab
    const ins = (e: Event) => { const v = view.current; if (v) { e.preventDefault(); v.dispatch(v.state.replaceSelection((e as CustomEvent).detail.text)) } }
    // :w saves the query (asks for a name the first time), :q closes the tab unless the text changed since the last write, :q! and :wq as in vim
    const vx = async (e: Event) => {
      const n = (e as CustomEvent).detail.name as string
      if (n === 'w' || n === 'wq') { if (!(await writeQuery())) return }
      if (n === 'q' && text !== lastSaved.current) return notify('No write since the last change (add ! to override)')
      if (n === 'q' || n === 'q!' || n === 'wq') { if (onClose) onClose(); else window.dispatchEvent(new CustomEvent('webtuidb:global', { detail: { action: 'close_tab' } })) }
    }
    window.addEventListener('webtuidb:action', h)
    window.addEventListener('webtuidb:insert', ins)
    window.addEventListener('webtuidb:vim-ex', vx)
    return () => { window.removeEventListener('webtuidb:action', h); window.removeEventListener('webtuidb:insert', ins); window.removeEventListener('webtuidb:vim-ex', vx) }
  })

  const selectWord = () => { // alt+D: the word under each caret
    const v = view.current; if (!v) return
    v.focus()
    v.dispatch({ selection: EditorSelection.create(v.state.selection.ranges.map((r) => v.state.wordAt(r.head) ?? r), v.state.selection.mainIndex) })
  }
  const focusPane = (k: number) => { const v = views.current[k]; if (v) { view.current = v; setPane(k); v.focus() } }
  const toggleSecond = () => {
    if (second === null) { setSecond(''); setTimeout(() => focusPane(1), 50) } else { setSecond(null); views.current[1] = null; view.current = views.current[0]; setPane(0); views.current[0]?.focus() }
  }
  const stepFind = (f: (v: EditorView) => boolean) => {
    const v = view.current; if (!v) return
    if (!getSearchQuery(v.state).search) { openSearchPanel(v); return notify('Type what to find first, then find next / find previous') }
    f(v)
  }
  const toggleBlock = () => { blk.current = null; setBlockOn(!blockOn); if (view.current) view.current.focus(); notify(blockOn ? 'Block selection off' : 'Block selection on: the arrows grow the rectangle, Esc leaves') }
  // blockStep moves the rectangle's moving corner by (dl lines, dc columns). shortcut: columns count characters, so tabs and wide characters shift the rectangle
  const blockStep = (dl: number, dc: number) => {
    const v = view.current; if (!v) return false
    const doc = v.state.doc, sel = v.state.selection.main
    if (!blk.current || blk.current.head !== sel.head) { const l = doc.lineAt(sel.head), c = sel.head - l.from; blk.current = { a: { line: l.number, col: c }, h: { line: l.number, col: c }, head: sel.head } }
    const b = blk.current
    b.h = { line: Math.max(1, Math.min(doc.lines, b.h.line + dl)), col: Math.max(0, b.h.col + dc) }
    const lo = Math.min(b.a.col, b.h.col), hi = Math.max(b.a.col, b.h.col), l0 = Math.min(b.a.line, b.h.line), l1 = Math.max(b.a.line, b.h.line)
    const ranges = []
    for (let n = l0; n <= l1; n++) { const L = doc.line(n); ranges.push(EditorSelection.range(L.from + Math.min(lo, L.length), L.from + Math.min(hi, L.length))) }
    const main = b.h.line - l0
    b.head = ranges[main].head
    v.dispatch({ selection: EditorSelection.create(ranges, main), scrollIntoView: true })
    return true
  }
  const mapSel = (f: (t: string) => string) => {
    const v = view.current; if (!v) return
    if (v.state.selection.main.empty) return notify('Select some text first')
    v.dispatch(v.state.changeByRange((r) => { const n = f(v.state.sliceDoc(r.from, r.to)); return { changes: { from: r.from, to: r.to, insert: n }, range: EditorSelection.range(r.from, r.from + n.length) } }))
  }
  const useSelectionFind = () => {
    const v = view.current; if (!v) return
    const t = v.state.sliceDoc(v.state.selection.main.from, v.state.selection.main.to)
    if (!t) return notify('Select some text first')
    v.dispatch({ effects: setSearchQuery.of(new SearchQuery({ search: t })) }); findNext(v)
  }
  const saveSqlAs = async () => {
    const name = await ask('Save SQL as', 'query.sql'); if (!name) return
    saveBlob(new Blob([text], { type: 'text/plain;charset=utf-8' }), /\.\w+$/.test(name) ? name : name + '.sql')
  }
  // the selection if there is one, else the whole text
  const target = () => {
    const v = view.current!, sel = v.state.selection.main
    return sel.empty ? { from: 0, to: v.state.doc.length } : { from: sel.from, to: sel.to }
  }
  // beautify / uglify: the selection, else the statement under the cursor (trimmed), else the whole text, like the terminal's reformat
  const stmtTarget = async (v: EditorView) => {
    const sel = v.state.selection.main, doc = v.state.doc.toString()
    if (!sel.empty) return { from: sel.from, to: sel.to }
    const r = stmtAt(await api<[number, number][]>('POST', '/split', { text: doc, dialect: info.caps.Dialect }), sel.head)
    if (r) {
      const s = doc.slice(r[0], r[1]), from = r[0] + s.length - s.trimStart().length, to = from + s.trim().length
      if (to > from) return { from, to }
    }
    return { from: 0, to: v.state.doc.length }
  }
  const reformat = async (mode: 'beautify' | 'uglify') => {
    const v = view.current; if (!v) return
    try {
      const { from, to } = await stmtTarget(v)
      const r = await api<{ text: string }>('POST', '/format', { text: v.state.sliceDoc(from, to), mode, dialect: info.caps.Dialect, IndentType: ed.IndentType })
      v.dispatch({ changes: { from, to, insert: r.text } })
    } catch (e) { notify(e instanceof Error ? e.message : String(e)) }
  }
  const explainNow = () => {
    const v = view.current; if (!v) return
    const sel = v.state.selection.main
    if (!sel.empty) return setExplain({ Text: v.state.sliceDoc(sel.from, sel.to) })
    const doc = v.state.doc.toString()
    setExplain({ Text: doc, Current: true, Offset: new TextEncoder().encode(doc.slice(0, sel.head)).length })
  }
  const findInEditor = () => { if (view.current) { view.current.focus(); openSearchPanel(view.current) } }
  const askVars = async () => {
    const v = view.current; if (!v) return
    const { from, to } = target(), t = v.state.sliceDoc(from, to)
    try {
      const r = await api<{ params: string[] }>('POST', '/params', { text: t, dialect: info.caps.Dialect })
      if (!r.params.length) return notify('No query parameters in the text')
      setVars({ names: r.params, body: { text: t } })
    } catch (e) { notify(e instanceof Error ? e.message : String(e)) }
  }
  // Load more asks for the next page of a plain SELECT (POST .../exec/page); anything else falls back to re-running the statement with a doubled limit.
  // shortcut: a page is a subquery that runs again (no server cursor), so a slow query is slow once per page.
  const loadingMore = useRef(false)
  const loadMore = async () => {
    if (!cur?.truncated) return notify('Nothing more to load')
    if (loadingMore.current) return
    if (cur.editable && pendCount(P) > 0 && !(await confirm('Loading more rows discards the pending changes in this result. Continue?', undefined, 'Discard and load'))) return
    loadingMore.current = true
    if (cur.resultId) setPends((m) => { const { [cur.resultId!]: _g, ...rest } = m; return rest })
    try {
      const size = cur.pageSize ?? cur.cells.length
      const p = await api<{ supported: boolean; reason?: string; result?: ExecItem; more?: boolean }>('POST', `/sessions/${sid}/exec/page`, { text: cur.stmt, limit: size, offset: cur.cells.length, pin: pinned ? pinId : undefined })
      if (p.supported && p.result) {
        const add = p.result
        // shortcut: the server snapshot behind resultId holds the first page only, so a result that grew by Load more is no longer editable
        return setResults((all) => all.map((x, i) => (i === active ? { ...x, editable: false, cells: [...x.cells, ...(add.cells ?? [])], truncated: !!p.more, pageSize: size, durationMs: x.durationMs + add.durationMs } : x)))
      }
      if (p.reason) return notify(p.reason) // the engine cannot page (Cassandra, DynamoDB): say so instead of re-running with a doubled limit
      const r = await api<{ results: ExecItem[] }>('POST', `/sessions/${sid}/exec`, { text: cur.stmt, limit: cur.cells.length * 2, vars: {}, pin: pinned ? pinId : undefined })
      if (r.results[0]?.error) return notify(r.results[0].error)
      setResults((all) => all.map((x, i) => (i === active ? { ...normItem(r.results[0]), pinned: x.pinned } : x)))
    } catch (e) { notify(e instanceof ApiError && e.status === 409 ? 'This statement needs confirmation, so it cannot be re-run to load more' : e instanceof Error ? e.message : String(e)) } finally { loadingMore.current = false }
  }
  const copyRows = (f: CopyFormat) => {
    if (!cur?.hasRows) return
    const one = selCells()
    const rows = one ? [one] : cur.cells
    copyText(formatRows(f, cur.columns, rows, meta.config.csv, info.caps.Dialect, cur.table?.name)).then(() => notify(`Copied ${rows.length} row${rows.length === 1 ? '' : 's'}`), (e) => notify(String(e)))
  }
  // the selected row's cells: a fetched row, or an added one with its staged values (one not typed yet is NULL)
  const selCells = (): (string | null)[] | undefined => {
    if (!cur || !sel) return
    if (sel[0] === 'r') return cur.cells[Number(sel.slice(1))]
    const n = sel[0] === 'n' ? P.inserts.find((x) => 'n' + x.id === sel) : undefined
    return n && cur.columns.map((c) => show(n.vals[c.name], null))
  }
  const copyCell = () => {
    const row = cur?.hasRows ? selCells() : undefined
    if (!row) return notify('Select a row first')
    copyText(row[colRef.current] ?? 'NULL').then(() => notify('Copied the cell'), (e) => notify(String(e)))
  }

  // copy_cells_as / copy_column and the header menu for result grids
  const copyCellsAs = (f: CopyFormat) => {
    if (!cur?.hasRows) return
    const at = gridRows.findIndex((r) => r.key === sel)
    if (at < 0) return notify('Select a cell first')
    const rect = rectOf(cursor.range, at, Math.min(colRef.current, cur.columns.length - 1))
    copyText(cellsAs(f, rect, cur.columns, (r, c) => cellVal(gridRows[r], c), meta.config.csv, info.caps.Dialect, cur.table?.name)).then(() => notify(`Copied ${rectSize(rect)} cell${rectSize(rect) === 1 ? '' : 's'} as ${f}`), (e) => notify(String(e)))
  }
  const copyColumn = (name?: string) => {
    if (!cur?.hasRows) return
    const ci = name ? cur.columns.findIndex((c) => c.name === name) : Math.min(colRef.current, cur.columns.length - 1)
    if (ci < 0) return
    copyText(columnText(sortedRows.length, ci, (r, c) => cellVal(sortedRows[r], c))).then(() => notify(`Copied the values of ${cur.columns[ci].name}`), (e) => notify(String(e)))
  }
  const colAct = (action: string, col: string) => {
    switch (action) {
      case 'sort_asc': return setRsort([{ Column: col, Desc: false }])
      case 'sort_desc': return setRsort([{ Column: col, Desc: true }])
      case 'sort_none': return setRsort((l) => l.filter((x) => x.Column !== col))
      case 'sort_columns': return setDlg('sort')
      case 'copy_name': return void copyText(col).then(() => notify('Copied the column name'), (e) => notify(String(e)))
      case 'copy_column': return copyColumn(col)
      case 'copy_definition': { const c = cur?.columns.find((x) => x.name === col); return void copyText(c ? `${c.name} ${c.type}${c.pk ? ' PRIMARY KEY' : ''}` : col).then(() => notify('Copied the column definition'), (e) => notify(String(e))) }
    }
    notify(`${action}: not available here`)
  }
  const headerAt = (col: number) => {
    const r = root.current?.querySelector<HTMLElement>(`[data-h="${col}"]`)?.getBoundingClientRect()
    if (cur?.columns[col]) setHmenu({ col: cur.columns[col].name, x: r ? r.left : 40, y: r ? r.bottom : 120 })
  }
  // result grid cell menu actions: the grid's keymap actions, answered here
  const cellActs = (): Record<string, () => void> => ({
    quick_look: () => { const r = gridRows.find((x) => x.key === sel); if (r && cur) setCell({ row: r.key, col: cur.columns[Math.min(colRef.current, cur.columns.length - 1)].name, readOnly: true }) },
    add_row: addRow, duplicate_rows: duplicate, delete_rows: delRows, set_value: setValue,
    copy_rows: () => copyRows('Plain'), copy_rows_as: () => setDlg('copyas'), copy_cells: copyCell, copy_cells_as: () => setDlg('cellsas'), copy_column: () => copyColumn(),
    chart: () => setChart(!chart), load_more: loadMore, pin: () => cur && setResults((all) => all.map((x, i) => (i === active ? { ...x, pinned: !x.pinned } : x))), export: () => (cur?.hasRows && !cur.error ? setDlg('export') : notify('Run a query first, then export its result')),
  })
  const nextCell = (from: CellTarget, move: 1 | -1) => { // Tab while editing: save and edit the neighbouring cell
    if (!cur) return
    const ri = gridRows.findIndex((r) => r.key === from.row), ci = cur.columns.findIndex((c) => c.name === from.col)
    if (ri < 0 || ci < 0) return
    let r = ri, c = ci + move
    if (c >= cur.columns.length) { c = 0; r++ } else if (c < 0) { c = cur.columns.length - 1; r-- }
    const row = gridRows[r]
    if (!row) return
    setSel(row.key); setFocusCell({ row: row.key, col: c, n: ++focusN.current })
    setCell({ row: row.key, col: cur.columns[c].name, readOnly: !canEdit || row.state === 'deleted' })
  }

  const exportAll = async () => {
    const list = results.flatMap((r, i) => (r.hasRows && !r.error ? [[r, i] as const] : []))
    for (const [r, i] of list) {
      try { const f = await download(`/sessions/${sid}/export`, { mode: 'query', format: 'csv', gzip: false, columns: [], text: r.stmt, limit }); saveBlob(f.blob, `result-${i + 1}.csv`) } catch (e) { return notify(e instanceof Error ? e.message : String(e)) }
    }
    notify(`Exported ${list.length} result tab${list.length === 1 ? '' : 's'}`)
  }
  // Save query asks for a name each time; :w writes to the name this tab already has (asking the first time); [editor] auto_save_queries keeps writing it on every change
  const writeAs = async (name: string): Promise<boolean> => {
    try {
      await (savedAs.current === name ? api('POST', '/queries', { Name: name, SQL: text, Overwrite: true }) : postQuery('/queries', { Name: name, SQL: text }))
      savedAs.current = name; lastSaved.current = text; onSaved?.(name); return true
    } catch (e) { notify(String(e)); return false }
  }
  const save = async () => {
    const name = await ask('Save query as', savedAs.current || undefined); if (!name) return false
    const ok = await writeAs(name); if (ok) notify('Saved to Queries')
    return ok
  }
  const writeQuery = async () => { if (!savedAs.current) return save(); const ok = await writeAs(savedAs.current); if (ok) notify('Saved to Queries'); return ok }
  const autoSave = !!cfg(meta, 'editor', 'autoSaveQueries', false)
  useEffect(() => {
    if (!autoSave || !savedAs.current || text === lastSaved.current) return
    const t = setTimeout(() => { writeAs(savedAs.current) }, 1000)
    return () => clearTimeout(t)
  }, [text, autoSave]) // eslint-disable-line react-hooks/exhaustive-deps

  const dialect = info.caps.Dialect
  // Autocomplete: one source (Completion.ts) that ranks like the terminal's queryTab.complete. [editor] complete_tables / complete_functions /
  // complete_keywords / prefix_schema / add_space / uppercase_keywords shape the candidates, complete_key the accept keys, close_braces the brackets.
  const d = dialect === 'postgres' ? PostgreSQL : dialect === 'mysql' ? MySQL : StandardSQL
  const envRef = useRef<Env>(null as unknown as Env)
  const schemaCache = useRef(new Map<string, Promise<DbObject[]>>())
  envRef.current = {
    kind: info.caps.Editor === 'mongo' ? 'mongo' : info.caps.Editor === 'redis' ? 'redis' : 'sql',
    objects: objs.data ?? [], saved: saved.data ?? [], keywords: info.caps.Editor === 'sql' ? (d.spec.keywords ?? '').split(/\s+/).filter(Boolean) : [],
    opts: { tables: ed.CompleteTables !== false, functions: ed.CompleteFunctions !== false, keywords: ed.CompleteKeywords !== false, prefixSchema: !!ed.PrefixSchema, addSpace: !!ed.AddSpace, upper: !!ed.UppercaseKeywords },
    colsOf: (schema, table) => {
      // a table of another schema (shop.customers c) is not in objs: ask for it by name
      const o = (objs.data ?? []).find((x) => x.Name.toLowerCase() === table && (!schema || x.Schema.toLowerCase() === schema) && ['table', 'view', 'matview'].includes(x.Kind)) ?? (schema ? { Schema: schema, Name: table, Kind: 'table' } : null)
      if (!o) return Promise.resolve([])
      const k = (o.Schema ?? '') + '.' + o.Name
      if (!colCache.current.has(k)) colCache.current.set(k, api<Column[]>('GET', `/sessions/${sid}/object/columns` + qs({ schema: o.Schema, name: o.Name, kind: o.Kind })).then((l) => l.map((c) => c.Name), () => { colCache.current.delete(k); return [] }))
      return colCache.current.get(k)!
    },
    schemaObjects: (schema) => { // schema.table for a schema other than the current one
      if (!schemaCache.current.has(schema)) schemaCache.current.set(schema, api<DbObject[]>('GET', `/sessions/${sid}/objects` + qs({ schema })).catch(() => []))
      return schemaCache.current.get(schema)!
    },
  }
  const completion = useMemo(() => {
    const src = completionSource(() => envRef.current)
    return [
      autocompletion({ defaultKeymap: false, activateOnTyping: cfg<boolean>(meta, 'editor', 'autocomplete', true) !== false }),
      completionKeys(String(cfg(meta, 'editor', 'completeKey', 'enter_or_tab'))),
      // closeOnBlur skips a completion still loading (async objects), which then opened over Run's result or a dialog;
      // closeCompletion also drops the pending query. A click into the popup itself keeps it.
      View.domEventHandlers({ blur: (e, v) => { if (!(e.relatedTarget instanceof Element && e.relatedTarget.closest('.cm-tooltip-autocomplete'))) closeCompletion(v); return false } }),
      info.caps.Editor === 'sql' ? new LanguageSupport(d.language, [d.language.data.of({ autocomplete: src })]) : EditorState.languageData.of(() => [{ autocomplete: src }]),
    ]
  }, [d, info.caps.Editor, meta])
  // the extension list is memoised: a new array makes the editor reconfigure itself, which on every keystroke is what made typing lag
  const blockStepRef = useRef(blockStep); blockStepRef.current = blockStep
  const ext = useMemo(() => [
    ...(vimOn ? (defineVimEx(), [Prec.high(vim())]) : []),
    EditorState.allowMultipleSelections.of(true), // select_next_occurrence adds carets
    ...(invis ? [highlightWhitespace()] : []),
    Prec.highest(keymap.of([
      { key: 'Mod-Enter', run: () => { runRef.current(false); return true } },
      { key: 'Mod-Shift-Enter', run: () => { runRef.current(true); return true } },
      { key: 'Shift-Alt-ArrowUp', run: () => blockStepRef.current(-1, 0) }, { key: 'Shift-Alt-ArrowDown', run: () => blockStepRef.current(1, 0) },
      { key: 'Shift-Alt-ArrowLeft', run: () => blockStepRef.current(0, -1) }, { key: 'Shift-Alt-ArrowRight', run: () => blockStepRef.current(0, 1) },
      { key: 'ArrowUp', run: () => blockOnRef.current && blockStepRef.current(-1, 0) }, { key: 'ArrowDown', run: () => blockOnRef.current && blockStepRef.current(1, 0) },
      { key: 'ArrowLeft', run: () => blockOnRef.current && blockStepRef.current(0, -1) }, { key: 'ArrowRight', run: () => blockOnRef.current && blockStepRef.current(0, 1) },
      { key: 'Escape', run: (v) => { if (!blockOnRef.current) return false; setBlockOn(false); blk.current = null; v.dispatch({ selection: EditorSelection.cursor(v.state.selection.main.head) }); return true } },
    ])),
    rectangularSelection(), crosshairCursor(), // Alt-drag with the mouse
    ...(wrap ? [View.lineWrapping] : []),
    completion,
  ], [vimOn, invis, wrap, completion]) // eslint-disable-line react-hooks/exhaustive-deps
  const setup = useMemo(() => ({ lineNumbers: true, foldGutter: true, autocompletion: false, closeBrackets: cfg<boolean>(meta, 'editor', 'closeBraces', true) !== false, highlightActiveLine: cfg<boolean>(meta, 'editor', 'highlightCurrent', true) !== false, highlightActiveLineGutter: cfg<boolean>(meta, 'editor', 'highlightCurrent', true) !== false }), [meta])
  const cur = results[active]
  // ---- editable results: a single-table SELECT with its whole primary key. Edits go through POST .../plan like a table tab's.
  const canEdit = !!(cur?.editable && cur.resultId && !cur.error && cur.hasRows && !running)
  const rid = cur?.resultId ?? ''
  const P: Pend = pends[rid] ?? emptyPend()
  const curCols = useMemo(() => (cur?.table ? (cur.columns ?? []).map((c) => ({ ...c, pk: cur.table!.pk.includes(c.name) })) : cur?.columns ?? []), [cur?.columns, cur?.table]) // eslint-disable-line react-hooks/exhaustive-deps
  const edited = useMemo(() => editedMap(P), [pends, rid]) // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(() => { setRsort([]) }, [active])
  // header menu sort: the loaded rows are sorted here (NULL first, numbers by value); keys stay 'r<original index>', so pending changes keep their rows
  const sortedRows = useMemo((): GridRow[] => {
    if (!cur) return []
    const rows = (cur.cells ?? []).map((cells, i): GridRow => ({ key: 'r' + i, cells, state: P.deletes.has('r' + i) ? 'deleted' : 'clean' }))
    if (!rsort.length) return rows
    const idx = rsort.map((x) => ({ i: cur.columns.findIndex((c) => c.name === x.Column), desc: x.Desc })).filter((x) => x.i >= 0)
    const num = idx.map((x) => isNumeric(cur.columns[x.i].type))
    return rows.sort((a, b) => {
      for (let k = 0; k < idx.length; k++) {
        const x = a.cells[idx[k].i], y = b.cells[idx[k].i]
        const d = x === y ? 0 : x === null ? -1 : y === null ? 1 : num[k] && !isNaN(Number(x)) && !isNaN(Number(y)) ? Number(x) - Number(y) : x.localeCompare(y, undefined, { numeric: true })
        if (d) return idx[k].desc ? -d : d
      }
      return 0
    })
  }, [cur?.cells, cur?.cells?.length, cur?.columns, rsort, P.deletes]) // eslint-disable-line react-hooks/exhaustive-deps
  const gridRows: GridRow[] = !cur ? [] : [
    ...sortedRows,
    ...P.inserts.map((n): GridRow => ({ key: 'n' + n.id, cells: cur.columns.map(() => ''), state: 'new' })),
  ]
  const onSortCol = (col: string, additive: boolean) => setRsort((cur0) => {
    const c = cur0.find((x) => x.Column === col), rest = additive ? cur0.filter((x) => x.Column !== col) : []
    return !c ? [...rest, { Column: col, Desc: false }] : c.Desc ? rest : [...rest, { Column: col, Desc: true }]
  })
  const change = (f: (p: Pend) => Pend) => { hist.current.push({ id: rid, p: P }); setPends((m) => ({ ...m, [rid]: f(m[rid] ?? emptyPend()) })) }
  const onEditCell = (key: string, col: string, v: Val) => change((p) => setEdit(p, key, col, v))
  const addRow = () => { if (!canEdit) return; const id = nextId.current++; change((p) => ({ ...p, inserts: [...p.inserts, { id, vals: {} }] })); setSel('n' + id) }
  const duplicate = () => {
    const src = gridRows.find((r) => r.key === sel); if (!canEdit || !src) return notify('Select a row first')
    const vals = src.state === 'new' ? { ...edited[src.key] } : dupVals(curCols, src.cells, edited[src.key], show)
    const id = nextId.current++; change((p) => ({ ...p, inserts: [...p.inserts, { id, vals }] })); setSel('n' + id)
  }
  const delRows = () => { if (!canEdit || !sel) return notify('Select a row first'); change((p) => toggleDelete(p, sel)); if (sel[0] === 'n') setSel(null) } // shortcut: one row at a time, no multi-select
  const setValue = () => { const r = gridRows.find((x) => x.key === sel); if (!canEdit || !r || r.state === 'deleted') return notify('Select a row first'); setDlg('setvalue') }
  const undo = () => { // shortcut: undo only, no redo
    const i = hist.current.map((h) => h.id).lastIndexOf(rid)
    if (i < 0) return notify('Nothing to undo')
    const [h] = hist.current.splice(i, 1); setPends((m) => ({ ...m, [rid]: h.p }))
  }
  const discard = () => { hist.current = hist.current.filter((h) => h.id !== rid); setPends((m) => ({ ...m, [rid]: emptyPend() })) }
  const makePlan = async (): Promise<Plan | null> => {
    try { return await api<Plan>('POST', `/sessions/${sid}/plan`, planBody(rid, curCols, cur!.cells, P)) } catch (e) { notify(e instanceof Error ? e.message : String(e)); return null }
  }
  // after a commit the statement runs again for the fresh rows (and a fresh resultId); the other result tabs stay
  const refresh = async (idx: number, item: ExecItem) => {
    try {
      const r = await api<{ results: ExecItem[] }>('POST', `/sessions/${sid}/exec`, { text: item.stmt, limit: Math.max(item.cells.length, 1), vars: {}, pin: pinned ? pinId : undefined })
      if (r.results[0] && !r.results[0].error) setResults((all) => all.map((x, i) => (i === idx ? { ...normItem(r.results[0]), pinned: x.pinned } : x)))
      else notify(r.results[0]?.error ?? 'Could not reload the result')
    } catch (e) { notify(e instanceof Error ? e.message : String(e)) }
  }
  const applied = () => { const was = active, item = cur!; setPlan(null); discard(); setSel(null); notify('Changes sent'); refresh(was, item) }
  const preview = async () => { if (!canEdit || !pendCount(P)) return notify('No pending changes'); const p = await makePlan(); if (p) setPlan(p) }
  const commit = async () => {
    if (!canEdit || !pendCount(P)) return notify('No pending changes')
    if (busy.current) return
    busy.current = true
    try {
      const p = await makePlan(); if (!p) return
      if (p.gate.confirm || p.gate.password) return setPlan(p)
      try { await api('POST', `/sessions/${sid}/apply`, { planId: p.planId, confirmed: true }); applied() } catch (e) { notify(e instanceof Error ? e.message : String(e)) }
    } finally { busy.current = false }
  }
  // find / replace over the result's rows; replace edits through the pending changes, so it is offered only when the result is editable
  const cellVal = (r: GridRow, ci: number) => show(edited[r.key]?.[cur!.columns[ci].name], r.cells[ci])
  const names = cur?.columns.map((c) => c.name) ?? []
  const stepRes = (dir: 1 | -1, f = find) => {
    if (!f || !cur) return
    if (!f.text) return notify('Type what to find')
    const at = Math.max(0, gridRows.findIndex((r) => r.key === sel))
    const hit = findCell((r, c) => cellVal(gridRows[r], c), gridRows.length, names, f, { r: at, c: Math.min(colRef.current, names.length - 1) }, dir)
    if (!hit) return notify(`"${f.text}" is not in the loaded rows`)
    setSel(gridRows[hit.r].key); setFocusCell({ row: gridRows[hit.r].key, col: hit.c, n: ++focusN.current })
  }
  const replaceCell = (r: GridRow, ci: number, f: FindState, into: Pend) => {
    if (r.state === 'deleted') return null
    const v = cellVal(r, ci), out = v === null ? null : replaceIn(v, f, f.replace)
    return out === null ? null : setEdit(into, r.key, names[ci], out)
  }
  const replaceOne = () => {
    const r = gridRows.find((x) => x.key === sel); if (!find || !canEdit || !r) return
    const ci = Math.min(colRef.current, names.length - 1)
    const next = find.col === '' || find.col === names[ci] ? replaceCell(r, ci, find, P) : null
    if (next) { hist.current.push({ id: rid, p: P }); setPends((m) => ({ ...m, [rid]: next })) }
    stepRes(1)
  }
  const replaceAll = () => {
    if (!find || !canEdit) return
    let p = P, n = 0, skipped = 0
    const pk = cur?.table?.pk ?? []
    for (const r of gridRows) names.forEach((c, ci) => {
      if (!(find.col === '' || find.col === c)) return
      if (find.col === '' && pk.includes(c)) { if (r.state !== 'deleted' && cellMatches(cellVal(r, ci), find)) skipped++; return } // Any column leaves primary keys alone
      const q = replaceCell(r, ci, find, p); if (q) { p = q; n++ }
    })
    if (n) { hist.current.push({ id: rid, p: P }); setPends((m) => ({ ...m, [rid]: p })) }
    const sk = skipped ? ` (skipped ${skipped} primary-key cell${skipped === 1 ? '' : 's'})` : ''
    notify(n ? `Replaced in ${n} cell${n === 1 ? '' : 's'}${sk}` : skipped ? `Nothing replaced${sk}` : `"${find.text}" is not in the loaded rows`)
  }
  // RESULTS: the body under the result tabs (rows, JSON, message, error). The editable results grid mounts here in place of the read-only Grid.
  const resultsView = () => cur && (msgView && !cur.error ? <MessageView sid={sid} item={cur} notify={notify} /> : cur.error ? <div className="flex-1 min-h-0 overflow-auto"><pre className="m-0 px-4 py-3 text-[12px] max-w-[100ch] whitespace-pre-wrap text-del">{cur.error}</pre></div>
        : cur.hasRows ? (
          json && cur.docs ? <JsonView docs={cur.docs} /> : <>
            {find && <FindBar value={find} columns={names} editable={canEdit} onChange={setFind} onStep={stepRes} onReplace={replaceOne} onReplaceAll={replaceAll} onClose={() => setFind(null)} />}
            {chart ? <ChartView notify={notify} stmt={cur.stmt} columns={cur.columns.map((c) => c.name)} cells={cur.cells} />
              : <Grid colRef={colRef} ctx="results" columns={curCols} rows={gridRows} edited={edited} editable={canEdit} selected={sel} onSelect={setSel} onOpen={setCell} focusCell={focusCell}
                  sort={rsort} onSort={onSortCol} onHeaderMenu={(col, x, y) => setHmenu({ col, x, y })} onCellMenu={(x, y) => setCmenu({ x, y })} zebra={!!cfg(meta, 'table', 'alternatingRows', false)} spatial={cfg<boolean>(meta, 'table', 'decodeSpatial', true) !== false}
                  onCursor={(col, r) => setCursor((c) => (c.col === col && JSON.stringify(c.range) === JSON.stringify(r) ? c : { col, range: r }))} onAddRow={canEdit ? addRow : undefined}
                  onFind={(d) => (d === 0 || !find ? setFind((f) => f ?? newFind()) : stepRes(d))} />}
            {cell && (() => {
              const r = gridRows.find((x) => x.key === cell.row), ci = cur.columns.findIndex((c) => c.name === cell.col)
              return r && ci >= 0 ? <CellEditor key={`${cell.row}:${cell.col}`} col={cell.col} readOnly={cell.readOnly || !canEdit} value={show(edited[r.key]?.[cell.col], r.cells[ci])}
                imagePreview={cfg<boolean>(meta, 'table', 'imagePreview', true) !== false} decodeSpatial={cfg<boolean>(meta, 'table', 'decodeSpatial', true) !== false}
                onDone={(v, move) => { setCell(null); if (v !== undefined && canEdit) onEditCell(cell.row, cell.col, v); if (move && canEdit) nextCell(cell, move) }} /> : null
            })()}
            <div className="toolbar bg-canvas border-b-0! border-t border-rule text-ink-2 text-[12px]"><span className="tabular-nums"><span className="text-ink">{cur.cells.length.toLocaleString()}</span> row{cur.cells.length === 1 ? '' : 's'} in <span className="text-ink">{cur.durationMs.toLocaleString()}</span> ms</span>{cur.truncated && <span className="chip border-edit text-edit">stopped at the row limit</span>}{cur.truncated && <button className="btn-ghost" onClick={loadMore}>Load more</button>}<span className="flex-1" />{cur.editable && <span className="text-ink-3" title="A single-table SELECT with its primary key: cells can be edited">editable</span>}</div>
          </>
        ) : <MessageView sid={sid} item={cur} notify={notify} />)

  return (
    <div className="flex-1 min-h-0 flex flex-col" ref={root}>
      <div className="toolbar bg-canvas" role="toolbar" aria-label="Query toolbar">
        {/* [editor] run_default decides what the primary button runs */}
        <button className="btn-primary" disabled={running} onClick={() => run(ed.RunDefault === 'all')} title={ed.RunDefault === 'all' ? 'Run all (Ctrl/Cmd+Shift+Enter)' : 'Run the current statement (Ctrl/Cmd+Enter)'}>Run{ed.RunDefault === 'all' ? ' all' : ''}</button>
        <button disabled={running} onClick={() => run(ed.RunDefault !== 'all')} title={ed.RunDefault === 'all' ? 'Run the current statement (Ctrl/Cmd+Enter)' : 'Run all (Ctrl/Cmd+Shift+Enter)'}>{ed.RunDefault === 'all' ? 'Run current' : 'Run all'}</button>
        <button disabled={!running} onClick={cancel}>Cancel</button>
        {info.caps.Editor === 'mongo' && <Select className="bg-raised border-transparent" title="What the editor holds" aria-label="Mongo syntax" value={syntax} onChange={setSyntax} options={[{ value: 'shell', label: 'Shell JavaScript' }, { value: 'command', label: 'Command document' }]} />}
        {info.caps.Editor === 'sql' && <button onClick={explainNow} title="Explain the statement at the cursor (or the selection) as a tree">Explain</button>}
        {info.pinnable && <button className={pinned ? 'btn-on' : ''} aria-pressed={pinned} onClick={togglePin} title="Keep one connection for this tab, so BEGIN, SET and temp tables carry over">{pinned ? 'Pinned' : 'Pin'}</button>}
        {inTx && <span className="chip self-center" role="status" title="BEGIN without COMMIT or ROLLBACK yet: closing or unpinning the tab rolls it back">transaction open</span>}
        <Select ref={limitBox} className="bg-raised border-transparent" title="row limit" aria-label="Row limit" value={String(limit)} onChange={(v) => setLimit(Number(v))}
          options={info.rowLimit > 0 // the server caps every run at [general] row_limit, so larger choices would not take effect
            ? [{ value: '0', label: `Limit ${info.rowLimit} (the configured limit)` }, ...['100', '1000', '10000'].filter((n) => Number(n) < info.rowLimit)]
            : [{ value: '0', label: 'No limit' }, '100', '1000', '10000']} />
        <span className="flex-1 min-w-0" />
        <button onClick={() => reformat('beautify')} title="Beautify SQL (the selection, else the statement at the cursor)">Beautify</button>
        <button onClick={() => reformat('uglify')} title="Uglify SQL (the selection, else the statement at the cursor)">Uglify</button>
        {blockOn && <span className="px-2 border border-rule-2 rounded-[2px] text-[11.5px] text-ink-2" title="Block selection: the arrows grow the rectangle, Esc leaves">block</span>}
        <button onClick={toggleSecond} className={second !== null ? 'btn-on' : ''} aria-pressed={second !== null} title="Stack a second editor under this one">Split down</button>
        <button onClick={save} disabled={!text.trim()}>Save query</button>
      </div>
      <div className={`relative border-b border-rule ${second === null && pane === 0 ? '' : ''}`} data-ctx="editor" onFocusCapture={() => { if (views.current[0]) { view.current = views.current[0]; setPane(0) } }}>
        <CodeMirror value={text} height={second === null ? `${edH}px` : `${Math.max(100, Math.round(edH * 0.64))}px`} theme={cmTheme} extensions={ext} onChange={(t) => { setText(t); syncFolds() }} onCreateEditor={(v) => { views.current[0] = v; view.current = v; restoreFolds(v) }} basicSetup={setup} />
        {second === null && <div role="separator" aria-orientation="horizontal" aria-label="Resize the editor" aria-valuenow={edH} aria-valuemin={80} aria-valuemax={900} tabIndex={0} title="Drag to resize the editor (or focus it and use the up and down arrows)"
          onKeyDown={(e) => { if (e.key !== 'ArrowUp' && e.key !== 'ArrowDown') return; e.preventDefault(); e.stopPropagation(); const h = Math.max(80, Math.min(900, edH + (e.key === 'ArrowDown' ? 20 : -20))); setEdH(h); try { localStorage.setItem('webtuidb-editor-h', String(h)) } catch { /* private mode */ } }}
          className="absolute left-0 right-0 -bottom-[3px] h-[6px] z-[3] cursor-row-resize hover:bg-accent/40 active:bg-accent/60" onMouseDown={dragH} onDoubleClick={() => { setEdH(220); try { localStorage.removeItem('webtuidb-editor-h') } catch { /* private mode */ } }} />}
      </div>
      {second !== null && (
        <div className="border-b border-rule" data-ctx="editor" onFocusCapture={() => { if (views.current[1]) { view.current = views.current[1]; setPane(1) } }}>
          <CodeMirror value={second} height={`${Math.max(100, Math.round(edH * 0.64))}px`} theme={cmTheme} extensions={ext} onChange={setSecond} onCreateEditor={(v) => { views.current[1] = v }} basicSetup={setup} />
        </div>
      )}
      {showRes && <>
      {/* the result tabs scroll on their own; the actions beside them never leave the row */}
      <div className="flex h-8 text-[12px] border-b border-rule bg-canvas font-mono">
      <div role="tablist" aria-label="Results" className="flex flex-1 min-w-0 overflow-x-auto [scrollbar-width:none]">
        {results.map((r, i) => (
          <div key={i} role="tab" id={`${uid}-tab-${i}`} aria-controls={`${uid}-panel`} aria-selected={i === active} tabIndex={i === active ? 0 : -1} onKeyDown={(e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); setActive(i) } else if (e.key === 'ArrowRight' || e.key === 'ArrowLeft') { e.preventDefault(); const n = (i + (e.key === 'ArrowRight' ? 1 : results.length - 1)) % results.length; setActive(n); (e.currentTarget.parentElement?.children[n] as HTMLElement | undefined)?.focus() } }} className={`flex items-center gap-1.5 pl-3 pr-2.5 cursor-pointer whitespace-nowrap border-r border-rule ${i === active ? 'text-ink bg-panel shadow-[inset_0_-2px_0_var(--accent)]' : 'text-ink-2 hover:text-ink hover:bg-panel'}`} onClick={() => setActive(i)} title={r.stmt}>
            <span role="img" className={r.error ? 'text-del' : 'text-new'} aria-label={r.error ? 'failed' : 'ok'}>{r.error ? '✗' : '✓'}</span>{pendCount(pends[r.resultId ?? '']) > 0 && <span className="text-edit" title="Pending changes">●</span>}{r.pinned && <span className="text-accent text-[10px]" title="Pinned: stays when you run again">pin</span>}<span className="text-ink-3">{i + 1}</span><span className="max-w-[28ch] truncate">{r.label ?? tabText(r.stmt)}</span>
          </div>
        ))}
      </div>
      <div className="flex flex-none items-center max-w-[70%] overflow-x-auto [scrollbar-width:none] pl-1.5 border-l border-rule empty:hidden">
        {cur && <button className={`btn-ghost self-center ${cur.pinned ? 'btn-on' : ''}`} aria-pressed={!!cur.pinned} title="A pinned result tab stays when you run again" onClick={() => setResults((all) => all.map((x, i) => (i === active ? { ...x, pinned: !x.pinned } : x)))}>{cur.pinned ? 'Unpin result' : 'Pin result'}</button>}
        {canEdit && !chart && !msgView && <>
          <button className="btn-ghost" onClick={addRow}>Add row</button>
          <button className="btn-ghost" onClick={duplicate} disabled={!sel}>Duplicate row</button>
          <button className="btn-ghost" onClick={delRows} disabled={!sel}>{sel && P.deletes.has(sel) ? 'Keep row' : 'Delete row'}</button>
          <button className="btn-ghost" onClick={setValue} disabled={!sel}>Set value</button>
          <button className="btn-ghost" onClick={undo} disabled={!hist.current.some((h) => h.id === rid)}>Undo</button>
          <button className="btn-ghost" onClick={preview} disabled={!pendCount(P)}>Preview SQL</button>
          <button className="btn-ghost" onClick={discard} disabled={!pendCount(P)}>Discard</button>
          <button className={pendCount(P) ? 'btn-primary' : 'btn-ghost'} onClick={commit} disabled={!pendCount(P)}>Send changes{pendCount(P) ? ` (${pendCount(P)} pending)` : ''}</button>
        </>}
        {cur?.docs?.length ? <button className="btn-ghost" aria-pressed={json} onClick={() => setJson(!json)}>{json ? 'Rows' : 'JSON'}</button> : null}
        {cur && !cur.error && <button className={`btn-ghost ${msgView ? 'btn-on' : ''}`} aria-pressed={msgView} onClick={() => setMsgView(!msgView)}>Message</button>}
        {cur?.hasRows && !cur.error && <button className={`btn-ghost ${chart ? 'btn-on' : ''}`} aria-pressed={chart} onClick={() => setChart(!chart)}>Chart</button>}
        {results.some((r) => r.hasRows && !r.error) && <button className="btn-ghost" onClick={exportAll} title="One CSV file per result tab">Export all tabs</button>}
      </div>
      </div>
      {error && <div className="px-3 py-2.5 text-[12.5px] text-del border-b border-rule bg-[color-mix(in_srgb,var(--del)_8%,transparent)]" role="alert">{error}</div>}
      {!results.length && !running && !error && <div className="px-8 py-10 max-w-[52ch] text-ink-2 text-[14px] leading-normal font-sans">
        <p className="m-0">Type a statement and run it. The results show here, one tab per statement.</p>
        <p className="mt-3 mb-0 flex flex-wrap gap-x-4 gap-y-1.5 text-[12.5px] font-mono"><span><kbd>{MOD}</kbd> <kbd>Enter</kbd> run at the cursor</span><span><kbd>{MOD}</kbd> <kbd>Shift</kbd> <kbd>Enter</kbd> run all</span><span><kbd>Tab</kbd> complete</span></p>
      </div>}
      {running && <><div className="relative h-[2px] -mb-[2px] z-[4] overflow-hidden bg-[color-mix(in_srgb,var(--accent)_20%,transparent)] after:absolute after:inset-0 after:w-[40%] after:bg-accent after:animate-slide motion-reduce:after:animate-none motion-reduce:after:w-full motion-reduce:after:opacity-60" role="progressbar" aria-label="Running" /><div className="p-2.5 text-[12.5px] text-ink-2">Running…</div></>}
      {cur && <div role="tabpanel" id={`${uid}-panel`} aria-labelledby={`${uid}-tab-${active}`} className="contents">{resultsView()}</div>}
      </>}
      {vars && <VariablesDialog names={vars.names} init={savedVars[sid] ?? {}} format={String(ed.ParamFormat || 'colon')} onClose={() => setVars(null)}
        onFormat={async (f) => (await api<{ params: string[] }>('POST', '/params', { Text: vars.body.text, Dialect: info.caps.Dialect, ParamFormat: f, Current: vars.body.current, Offset: vars.body.offset })).params}
        onRun={(v, f) => { savedVars[sid] = { ...savedVars[sid], ...v }; const b = vars.body; setVars(null); send({ ...b, vars: v, paramFormat: f }) }} />}
      {explain && <ExplainDialog sid={sid} body={explain} onClose={() => setExplain(null)} />}
      {dlg === 'export' && cur && <ExportDialog sid={sid} notify={notify} onClose={() => setDlg('')} source={{ mode: 'query', text: cur.stmt, columns: [], limit }} />}
      {dlg === 'setvalue' && cur?.table && sel && <SetValueDialog sid={sid} schema={cur.table.schema} col={names[Math.min(colRef.current, names.length - 1)]} dialect={info.caps.Dialect} onClose={() => setDlg('')} onPick={(v) => { setDlg(''); onEditCell(sel, names[Math.min(colRef.current, names.length - 1)], v) }} />}
      {plan && <PlanDialog sid={sid} plan={plan} onClose={() => setPlan(null)} onApplied={applied} />}
      {dlg === 'copyas' && <CopyAsDialog onClose={() => setDlg('')} onPick={(f) => { setDlg(''); copyRows(f) }} />}
      {dlg === 'cellsas' && <CopyAsDialog onClose={() => setDlg('')} onPick={(f) => { setDlg(''); copyCellsAs(f) }} />}
      {dlg === 'sort' && cur && <SortDialog columns={cur.columns.map((c) => c.name)} sort={rsort} onClose={() => setDlg('')} onApply={(v) => { setDlg(''); setRsort(v) }} />}
      {hmenu && <ItemMenu x={hmenu.x} y={hmenu.y} label={`Column ${hmenu.col}`} onClose={() => setHmenu(null)} onPick={(it) => colAct(it.action, hmenu.col)}
        items={menuItems(listOf(meta.menus, 'header'), {}).map((it) => (it.action === 'filter_column' ? { ...it, disabled: true, why: 'Filters belong to table tabs: add a WHERE to the query' } : it.action === 'hide_column' || it.action === 'show_all_columns' ? { ...it, disabled: true, why: 'Hiding columns applies to table tabs: select fewer columns in the query' } : it))} />}
      {cmenu && <ItemMenu x={cmenu.x} y={cmenu.y} label="Result cell menu" onClose={() => setCmenu(null)} items={menuItems(listOf(meta.menus, 'result'), { editable: canEdit })}
        onPick={(it) => { const f = cellActs()[it.action]; if (f) f(); else notify(`${it.label}: not available here`) }} />}
      {slow && (
        <Dialog title={`The server is taking too long (over ${timeoutSecs}s)`} onClose={() => { setSlow(false); setSlowTick((n) => n + 1) }}>
          <div className="text-ink-2">The query is still running.</div>
          <div className="flex justify-end gap-2 mt-[18px]">
            <button onClick={() => { setSlow(false); cancel() }}>Cancel the query</button>
            <button className="btn-primary" autoFocus onClick={() => { setSlow(false); setSlowTick((n) => n + 1) }}>Keep waiting</button>
          </div>
        </Dialog>
      )}
      {gate && (
        <Dialog title="Run these statements?" onClose={() => setGate(null)}>
          <pre>{gate.statements.join('\n')}</pre>
          <GateFields gate={gate.gate} label={gate.label} password={password} setPassword={setPassword} />
          {gate.error && <div className="text-del" style={{ marginTop: 8 }}>{gate.error}</div>}
          <div className="flex justify-end gap-2 mt-[18px]">
            <button onClick={() => setGate(null)}>Cancel</button>
            <button className="btn-primary" disabled={gate.gate.password && !password} onClick={() => send({ ...gate.body, confirmed: true, password })}>Run</button>
          </div>
        </Dialog>
      )}
    </div>
  )
}


// The Message view: the command tag or row count, the server notices (PostgreSQL RAISE NOTICE) and the time; it can be saved as text.
function MessageView({ sid, item, notify }: { sid: string; item: ExecItem; notify: (m: string) => void }) {
  const q = useQuery({ queryKey: ['notices', sid, item.noticeId], queryFn: () => api<{ message: string; notices: { severity: string; message: string }[] }>('GET', `/sessions/${sid}/notices/${item.noticeId}`), enabled: !!item.noticeId, gcTime: 0 })
  const head = q.data?.message || (item.message && !item.noticeId ? item.message : item.hasRows ? `${item.cells.length} rows` : `${item.affected} rows affected`)
  const text = [head, ...(q.data?.notices ?? []).map((n) => `${n.severity}: ${n.message}`), `${item.durationMs} ms`].join('\n')
  return (
    <div className="flex-1 min-h-0 flex flex-col">
      <pre className="flex-1 overflow-auto m-0 px-4 py-3 text-[12px] whitespace-pre-wrap" data-ctx="results">{text}</pre>
      <div className="toolbar bg-canvas"><button onClick={() => saveBlob(new Blob([text + '\n'], { type: 'text/plain;charset=utf-8' }), 'message.txt')}>Save as text</button><button onClick={() => copyText(text).then(() => notify('Copied the message'), (e) => notify(String(e)))}>Copy</button></div>
    </div>
  )
}
