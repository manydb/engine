// Scheduled queries: the [[schedule]] entries of config.toml with their latest outcome. Run now executes one at once.
import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { api } from '../../utils/api'
import { Dialog } from '../shell/Dialogs'
import { TH, TD, msg } from '../shell/ui'

export type ScheduleRun = { time: string; value: string; rows: number; alert: boolean; error: string; ms: number }
export type ScheduleItem = { name: string; connection: string; query: string; every: string; alert: string; running: boolean; alerting: boolean; since?: string; next?: string; last: ScheduleRun | null }
export type ScheduleList = { configured: boolean; error?: string; leader?: boolean; schedules: ScheduleItem[]; alerts: { name: string; alert: boolean; message: string }[] }

// stateOf is the one-word state the terminal dialog shows for a schedule.
export function stateOf(s: ScheduleItem): 'running' | 'never' | 'error' | 'alert' | 'ok' {
  if (s.running) return 'running'
  if (!s.last) return 'never'
  if (s.last.error) return 'error'
  return s.alerting ? 'alert' : 'ok'
}
const LABEL = { running: '… running', never: '· not run yet', error: '✗ error', alert: '▲ ALERT', ok: '✓ ok' }
const when = (t?: string) => (t && !isNaN(Date.parse(t)) ? new Date(t).toLocaleString() : '—')

export function SchedulesDialog({ connection, onClose }: { connection: string; onClose: () => void }) {
  const q = useQuery({ queryKey: ['schedules'], queryFn: () => api<ScheduleList>('GET', '/schedules'), gcTime: 0, refetchInterval: 5000 })
  const [err, setErr] = useState(''), [busy, setBusy] = useState('')
  const run = async (name: string) => {
    setBusy(name); setErr('')
    try { await api('POST', '/schedules/run', { name }) } catch (e) { setErr(msg(e)) }
    setBusy(''); q.refetch()
  }
  const d = q.data
  return (
    <Dialog title="Scheduled queries" onClose={onClose}>
      {q.error && <div className="text-del" role="alert">{q.error.message}</div>}
      {d?.error && <div className="text-del" role="alert">The [[schedule]] entries in config.toml are not valid: {d.error}</div>}
      {d && !d.configured && !d.error && (
        <div className="text-ink-2">
          No schedules yet. Add one to config.toml:
          <pre className="mt-2 p-2 border border-rule font-mono text-[12px] whitespace-pre-wrap">{`[[schedule]]\nname = "failed jobs"\nconnection = "${connection}"\nquery = "SELECT count(*) FROM jobs WHERE state = 'failed'"\nevery = "5m"\nalert = "> 0"            # or "rows > 100", "changed"; leave out for no alert\nnotify = "..."          # optional shell command, run when the alert starts`}</pre>
        </div>
      )}
      {d?.configured && d.leader === false && <div className="text-ink-2 mb-2">Another webtuidb is running the schedules; this shows what it logged.</div>}
      {err && <div className="text-del mb-2" role="alert">{err}</div>}
      {d?.configured && (
        <div className="overflow-auto max-h-[60vh] border border-rule">
          <table className="text-[12px] font-mono border-collapse w-full">
            <thead><tr>{['Schedule', 'State', 'Last run', 'Result', ''].map((h, i) => <th key={i} className={TH}>{h}</th>)}</tr></thead>
            <tbody>{d.schedules.map((s) => {
              const st = stateOf(s)
              return (
                <tr key={s.name} data-schedule={s.name} data-state={st}>
                  <td className={`${TD} max-w-[44ch]`}><b className="font-medium text-ink">{s.name}</b><div className="text-ink-3">on {s.connection} every {s.every}{s.alert && `, alert when ${s.alert}`}</div><div className="text-ink-2 whitespace-pre-wrap break-words">{s.query}</div></td>
                  <td className={`${TD} whitespace-nowrap ${st === 'alert' || st === 'error' ? 'text-del' : ''}`}>{LABEL[st]}{st === 'alert' && s.since && <div className="text-ink-3">since {when(s.since)}</div>}</td>
                  <td className={`${TD} whitespace-nowrap`}>{when(s.last?.time)}</td>
                  <td className={`${TD} max-w-[30ch] break-words`}>{s.last?.error ? <span className="text-del">{s.last.error}</span> : s.last ? `${s.last.rows} row${s.last.rows === 1 ? '' : 's'}${s.last.value !== '' ? `, value ${s.last.value}` : ''}` : ''}</td>
                  <td className={TD}><button disabled={!!busy || s.running} onClick={() => run(s.name)}>{busy === s.name ? 'Running…' : 'Run now'}</button></td>
                </tr>
              )
            })}</tbody>
          </table>
        </div>
      )}
    </Dialog>
  )
}
