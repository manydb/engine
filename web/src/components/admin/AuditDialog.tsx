// Audit log: every statement that reached a server while [security] audit is on, newest first.
import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { api, qs } from '../../utils/api'
import { Dialog } from '../shell/Dialogs'
import { TH, TD } from '../shell/ui'

export type AuditEntry = { time: string; ui: string; user: string; connection: string; database?: string; action: string; statement: string; ok: boolean; error?: string; ms: number; rows?: number }

export function AuditDialog({ connection, onClose }: { connection: string; onClose: () => void }) {
  const [all, setAll] = useState(false), [filter, setFilter] = useState('')
  const q = useQuery({
    queryKey: ['audit', all ? '' : connection, filter],
    queryFn: () => api<{ enabled: boolean; entries: AuditEntry[] }>('GET', '/audit' + qs({ connection: all ? undefined : connection, filter: filter || undefined, limit: 500 })),
    gcTime: 0,
  })
  const d = q.data
  return (
    <Dialog title={all ? 'Audit log: all connections' : `Audit log: ${connection}`} onClose={onClose}>
      {q.error && <div className="text-del" role="alert">{q.error.message}</div>}
      {d && !d.enabled && <div className="text-ink-2">The audit log is off. Set audit = true under [security] in the config and restart.</div>}
      {d?.enabled && (
        <>
          <div className="flex items-center gap-3 mb-2 text-[12.5px]">
            <input className="flex-1 min-w-0" aria-label="Filter" placeholder="Filter by statement, user or error" value={filter} onChange={(e) => setFilter(e.target.value)} />
            <label className="flex items-center gap-1.5"><input type="checkbox" checked={all} onChange={(e) => setAll(e.target.checked)} />All connections</label>
          </div>
          {d.entries.length === 0 ? <div className="text-ink-2">No statements logged yet.</div> : (
            <div className="overflow-auto max-h-[60vh] border border-rule">
              <table className="text-[12px] font-mono border-collapse w-full">
                <thead><tr>{['Time', 'From', 'User', 'Connection', 'Statement'].map((h) => <th key={h} className={TH}>{h}</th>)}</tr></thead>
                <tbody>{[...d.entries].reverse().map((e, i) => (
                  <tr key={i} data-ok={e.ok}>
                    <td className={`${TD} whitespace-nowrap`}>{!isNaN(Date.parse(e.time)) ? new Date(e.time).toLocaleString() : e.time}</td>
                    <td className={TD}>{e.ui}</td><td className={TD}>{e.user}</td><td className={TD}>{e.connection}</td>
                    <td className={`${TD} max-w-[60ch] whitespace-pre-wrap break-words`}>{e.statement}{!e.ok && <div className="text-del">{e.error}</div>}</td>
                  </tr>))}</tbody>
              </table>
            </div>
          )}
        </>
      )}
    </Dialog>
  )
}
