// Save a notebook report: the SQL editor's text run as a notebook (its comments are the notes, a "-- barchart"
// comment asks for a chart) and saved as one HTML or Markdown file. Only statements that read are run.
import { useState } from 'react'
import { api, saveBlob } from '../../utils/api'
import { Dialog } from '../shell/Dialogs'
import { Select } from '../shell/Select'
import { ACTIONS, ROW, msg } from '../shell/ui'

export function NotebookDialog({ sid, text, title: initial, notify, onClose }: { sid: string; text: string; title: string; notify: (m: string) => void; onClose: () => void }) {
  const [format, setFormat] = useState('html'), [title, setTitle] = useState(initial), [busy, setBusy] = useState(false), [err, setErr] = useState('')
  const save = async () => {
    setBusy(true); setErr('')
    try {
      const r = await api<{ name: string; content: string; cells: number }>('POST', `/sessions/${sid}/notebook`, { text, title, format })
      saveBlob(new Blob([r.content], { type: format === 'html' ? 'text/html' : 'text/markdown' }), r.name)
      notify(`notebook report with ${r.cells} cells saved to ${r.name}`)
      onClose()
    } catch (e) { setErr(msg(e)); setBusy(false) }
  }
  return (
    <Dialog title="Save a notebook report" onClose={onClose}>
      <div className="text-ink-2 text-[12.5px] mb-2">The comment above a statement is its note, and <code>-- barchart x: a, y: b</code> asks for a chart. Statements that change data are not run.</div>
      <div className={ROW}><label className="w-28 text-ink-2">Format</label><Select aria-label="Format" value={format} onChange={setFormat} options={[{ value: 'html', label: 'HTML' }, { value: 'markdown', label: 'Markdown' }]} /></div>
      <div className={ROW}><label className="w-28 text-ink-2" htmlFor="nb-title">Title</label><input id="nb-title" className="flex-1" value={title} onChange={(e) => setTitle(e.target.value)} /></div>
      {err && <div className="text-del" role="alert">{err}</div>}
      <div className={ACTIONS}><button onClick={onClose}>Cancel</button><button className="primary" disabled={busy} onClick={save}>{busy ? 'Running…' : 'Save report'}</button></div>
    </Dialog>
  )
}
