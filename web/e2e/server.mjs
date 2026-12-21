// Starts webtuidb --frontend for the browser tests with a throwaway config: nothing of the developer's own
// connections, history or settings is read or written. The SQLite file is created and filled by the
// connection's bootstrap statements.
import { spawn } from 'node:child_process'
import { existsSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

const port = process.argv[2] ?? '7812'
const here = dirname(fileURLToPath(import.meta.url))
const bin = resolve(process.env.WEBTUIDB_BIN ?? join(here, '..', '..', process.platform === 'win32' ? 'webtuidb.exe' : 'webtuidb'))
if (!existsSync(bin)) {
  console.error(`webtuidb binary not found at ${bin}: run "make web build" in the repository root, or set WEBTUIDB_BIN`)
  process.exit(1)
}
const root = mkdtempSync(join(tmpdir(), 'webtuidb-e2e-'))
const cfg = join(root, 'config', 'webtuidb'), data = join(root, 'data')
mkdirSync(cfg, { recursive: true }); mkdirSync(data, { recursive: true })
const toml = (s) => JSON.stringify(s) // a TOML basic string takes the same escapes
const seed = [
  'CREATE TABLE IF NOT EXISTS customers (id INTEGER PRIMARY KEY, name TEXT NOT NULL, email TEXT, city TEXT)',
  "INSERT OR IGNORE INTO customers VALUES (1, 'Ann', 'ann@x.io', 'Oslo'), (2, 'Bob', NULL, 'Paris'), (3, 'Cy', 'cy@x.io', 'Oslo'), (4, 'Dee <b>', 'dee@x.io', 'Rome')",
  'CREATE TABLE IF NOT EXISTS orders (id INTEGER PRIMARY KEY, customer_id INTEGER NOT NULL REFERENCES customers(id), total NUMERIC, placed DATE)',
  "INSERT OR IGNORE INTO orders VALUES (1, 1, 10.5, '2026-01-02'), (2, 1, 20, '2026-01-03'), (3, 3, 5, '2026-02-01')",
  'CREATE VIEW IF NOT EXISTS big_orders AS SELECT * FROM orders WHERE total > 9',
]
const conn = (name, file, extra = '', boot = true) => `[[connection]]\nname = ${toml(name)}\ndriver = "sqlite"\ndatabase = ${toml(join(root, file))}\n${boot ? `bootstrap = [${seed.map(toml).join(', ')}]\n` : ''}${extra}\n`
// frozen is the shop file opened read-only. It has no bootstrap (a read-only connection cannot run one), so the
// file exists once the shop connection has been opened: the spec opens shop first.
writeFileSync(join(cfg, 'connections.toml'),
  conn('shop', 'shop.db') + conn('masked', 'masked.db', 'mask = ["email"]') + conn('locked', 'locked.db', 'safe_mode = "alert2"') + conn('frozen', 'shop.db', 'read_only = true', false), { mode: 0o600 })
writeFileSync(join(cfg, 'config.toml'), `[general]\nauto_update = false\n\n[security]\naudit = true\naudit_file = ${toml(join(data, 'audit.log'))}\n\n` +
  `[[schedule]]\nname = "many customers"\nconnection = "shop"\nquery = "SELECT count(*) FROM customers"\nevery = "1h"\nalert = "> 2"\n`, { mode: 0o600 })

const child = spawn(bin, ['--frontend', '--listen', `127.0.0.1:${port}`], {
  stdio: 'inherit',
  env: { ...process.env, XDG_CONFIG_HOME: join(root, 'config'), XDG_DATA_HOME: data, HOME: root, WEBTUIDB_TOKEN: '', WEBTUIDB_PASSWORD: '' },
})
const stop = () => { child.kill('SIGTERM'); try { rmSync(root, { recursive: true, force: true }) } catch { /* the folder is temporary either way */ } }
process.on('SIGTERM', () => { stop(); process.exit(0) })
process.on('SIGINT', () => { stop(); process.exit(0) })
child.on('exit', (code) => { try { rmSync(root, { recursive: true, force: true }) } catch { /* as above */ } process.exit(code ?? 0) })
