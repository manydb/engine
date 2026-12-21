import { expect, test, type Page } from '@playwright/test'

// The connections the test server defines (e2e/server.mjs), in the order the page lists them (by name).
const ORDER = ['frozen', 'locked', 'masked', 'shop']

// Each test closes the sessions it opened. The server holds at most 32 and frees idle ones only after ten minutes, so a
// run that leaves them open (--repeat-each, a longer suite) would fail at the 33rd connect.
test.afterEach(async ({ page }) => {
  await page.evaluate(async () => {
    const open: Record<string, string> = JSON.parse(sessionStorage.getItem('webtuidb-open') ?? '{}')
    const token = sessionStorage.getItem('webtuidb-token') ?? ''
    for (const sid of Object.values(open)) await fetch('/api/sessions/' + sid, { method: 'DELETE', headers: { Authorization: 'Bearer ' + token } }).catch(() => {})
  }).catch(() => {})
})

// item is an object of the sidebar. A table opened before is listed twice (under Recent as well): the last one is
// the entry of its own section.
const item = (page: Page, name: string) => page.getByRole('treeitem', { name, exact: true }).last()

async function connect(page: Page, name: string) {
  await page.goto('/')
  await page.getByRole('button', { name: 'Connect', exact: true }).nth(ORDER.indexOf(name)).click()
  await expect(item(page, 'customers')).toBeVisible()
}

async function runSQL(page: Page, sql: string) {
  await page.getByRole('button', { name: 'New query', exact: true }).first().click()
  await page.locator('.cm-content').last().click()
  await page.keyboard.insertText(sql)
  await page.getByRole('toolbar', { name: 'Query toolbar' }).last().getByRole('button', { name: 'Run all' }).click()
}

const anything = async (page: Page, label: string) => {
  await page.getByRole('button', { name: 'Open anything', exact: true }).first().click()
  await page.keyboard.insertText(label)
  await page.getByRole('option', { name: label }).first().click()
}

test.describe('connections page', () => {
  test('lists the saved connections and every engine', async ({ page }) => {
    await page.goto('/')
    await expect(page.getByText('4 connections')).toBeVisible()
    for (const engine of ['PostgreSQL', 'MySQL', 'SQLite', 'DuckDB', 'SQL Server', 'Oracle', 'Snowflake', 'BigQuery', 'MongoDB', 'Redis']) {
      await expect(page.getByRole('button', { name: `New ${engine} connection`, exact: false }).or(page.getByTitle(`New ${engine} connection`)).first()).toBeVisible()
    }
    await expect(page.getByText('read only', { exact: true })).toBeVisible() // the frozen connection's chip
  })

  test('the new-connection form of a file engine asks for a path, not a host, and offers the mask field', async ({ page }) => {
    await page.goto('/')
    await page.getByTitle('New SQLite connection').click()
    await expect(page.getByLabel('Mask columns')).toBeVisible()
    await expect(page.getByLabel('Host', { exact: true })).toHaveCount(0)
    await page.keyboard.press('Escape')
    await page.getByTitle('New PostgreSQL connection').click()
    await expect(page.getByLabel('Host', { exact: true })).toBeVisible()
  })

  test('a pasted URL becomes a connection form with its path filled in', async ({ page }) => {
    await page.goto('/')
    await page.getByPlaceholder('Paste a connection URL').fill('sqlite:///no/such/folder/x.db')
    await page.getByRole('button', { name: 'Continue' }).click()
    // the URL becomes a connection form to check before it is saved or opened
    const dialog = page.getByRole('dialog')
    await expect(dialog).toBeVisible()
    expect(await dialog.locator('input').evaluateAll((els) => els.map((e) => (e as HTMLInputElement).value).join('|'))).toContain('/no/such/folder/x.db')
  })
})

test.describe('browsing', () => {
  test('the sidebar lists tables and views, and a table opens in the grid', async ({ page }) => {
    await connect(page, 'shop')
    await expect(item(page, 'orders')).toBeVisible()
    await expect(item(page, 'big_orders')).toBeVisible()
    await item(page, 'customers').click()
    const grid = page.getByRole('grid', { name: 'Table data' })
    await expect(grid.getByRole('gridcell', { name: 'ann@x.io' })).toBeVisible()
    await expect(grid).toHaveAttribute('aria-rowcount', '4')
    await expect(grid.getByRole('columnheader')).toHaveText([/id/, 'name', 'email', 'city'])
    await expect(page.getByText('1–4 of 4')).toBeVisible()
  })

  test('markup in a value is shown as text, never rendered', async ({ page }) => {
    await connect(page, 'shop')
    await item(page, 'customers').click()
    const cell = page.getByRole('gridcell', { name: 'Dee <b>' })
    await expect(cell).toBeVisible()
    expect(await cell.locator('b').count()).toBe(0)
  })

  test('NULL is told apart from text', async ({ page }) => {
    await connect(page, 'shop')
    await item(page, 'customers').click()
    await expect(page.getByRole('grid', { name: 'Table data' }).getByRole('gridcell', { name: 'NULL' })).toHaveCount(1)
  })

  test('the sidebar filter narrows the object list', async ({ page }) => {
    await connect(page, 'shop')
    await page.getByPlaceholder('Filter objects').fill('ord')
    await expect(page.getByRole('tree', { name: 'Objects' }).getByText('customers')).toHaveCount(0)
    await expect(item(page, 'orders')).toBeVisible()
    await page.getByPlaceholder('Filter objects').fill('zzz')
    await expect(page.getByRole('treeitem')).toHaveCount(0)
  })

  test('a masked connection hides the column everywhere it is read', async ({ page }) => {
    await connect(page, 'masked')
    await item(page, 'customers').click()
    const grid = page.getByRole('grid', { name: 'Table data' })
    await expect(grid.getByRole('gridcell', { name: '••••••' })).toHaveCount(3)
    await expect(grid.getByRole('gridcell', { name: 'NULL' })).toHaveCount(1) // NULL stays NULL
    await expect(page.getByText('ann@x.io')).toHaveCount(0)
    await runSQL(page, 'select email as e, email from customers where id = 1')
    const res = page.getByRole('grid', { name: 'Query result' })
    await expect(res.getByRole('gridcell', { name: '••••••' })).toHaveCount(1) // the column named email; an alias is not a mask target
    await expect(res.getByRole('gridcell')).toHaveCount(2)
  })
})

test.describe('SQL editor', () => {
  test('runs a statement and shows its rows', async ({ page }) => {
    await connect(page, 'shop')
    await runSQL(page, 'select id, name from customers order by id')
    const res = page.getByRole('grid', { name: 'Query result' })
    await expect(res.getByRole('gridcell', { name: 'Ann' })).toBeVisible()
    await expect(res.getByRole('row')).toHaveCount(4)
    await expect(page.getByText(/4 rows in \d+ ms/)).toBeVisible()
  })

  test('several statements give one result tab each, and an error stays with its statement', async ({ page }) => {
    await connect(page, 'shop')
    await runSQL(page, 'select 1 as one; select nope from customers; select 3 as three')
    const tabs = page.getByRole('tablist', { name: 'Results' }).getByRole('tab')
    await expect(tabs).toHaveCount(3)
    await tabs.nth(1).click()
    await expect(page.getByText(/no such column: nope/)).toBeVisible()
    await tabs.nth(2).click()
    await expect(page.getByRole('grid', { name: 'Query result' }).getByRole('columnheader', { name: 'three' })).toBeVisible()
  })

  test('an empty result keeps its columns', async ({ page }) => {
    await connect(page, 'shop')
    await runSQL(page, 'select id, name from customers where 1 = 0')
    const res = page.getByRole('grid', { name: 'Query result' })
    await expect(res.getByRole('columnheader')).toHaveCount(2)
    await expect(res.getByRole('row')).toHaveCount(0)
  })

  test('a read-only connection refuses statements that change data', async ({ page }) => {
    await connect(page, 'shop') // creates and fills the file the frozen connection opens read-only
    await connect(page, 'frozen')
    await runSQL(page, "update customers set city = 'X'")
    await expect(page.getByText(/read.only/i).first()).toBeVisible()
    await runSQL(page, 'select count(*) as n from customers')
    await expect(page.getByRole('grid', { name: 'Query result' }).last().getByRole('gridcell', { name: '4' })).toBeVisible()
  })

  test('alert mode shows the statement and asks before a write', async ({ page }) => {
    await connect(page, 'locked')
    await runSQL(page, "update customers set city = 'Lyon' where id = 2")
    const dialog = page.getByRole('dialog')
    await expect(dialog).toBeVisible()
    await expect(dialog).toContainText("update customers set city = 'Lyon' where id = 2")
    await dialog.getByRole('button', { name: /cancel/i }).click()
    await expect(dialog).toHaveCount(0)
    await runSQL(page, 'select city from customers where id = 2') // a read is not asked about in this mode
    await expect(page.getByRole('grid', { name: 'Query result' }).last().getByRole('gridcell', { name: 'Paris' })).toBeVisible() // nothing was written
  })
})

test.describe('editing', () => {
  test('a cell edit is pending until it is sent, and can be previewed as SQL', async ({ page }) => {
    await connect(page, 'locked') // its own file: edits here do not disturb the other specs
    await item(page, 'customers').click()
    const grid = page.getByRole('grid', { name: 'Table data' })
    await grid.getByRole('gridcell', { name: 'Cy', exact: true }).dblclick()
    const edit = page.getByRole('dialog', { name: 'Edit name' })
    await edit.getByRole('textbox', { name: 'Value of name' }).fill("Cyd O'Neil")
    await edit.getByRole('button', { name: 'Save', exact: true }).click()
    await expect(grid.getByRole('gridcell', { name: "Cyd O'Neil" })).toBeVisible()
    const staged = page.getByRole('region', { name: 'Staged changes' })
    await expect(staged).toContainText(/1\s*staged change/)
    await staged.getByRole('button', { name: 'Preview SQL' }).click()
    const preview = page.getByRole('dialog')
    await expect(preview).toContainText(`UPDATE "customers" SET "name" = 'Cyd O''Neil' WHERE "id" = 3`) // the quote in the value is doubled
    await page.keyboard.press('Escape')
    // nothing has reached the database yet
    await runSQL(page, 'select name from customers where id = 3')
    await expect(page.getByRole('grid', { name: 'Query result' }).last().getByRole('gridcell', { name: 'Cy', exact: true })).toBeVisible()
  })

  test('discarding staged changes restores the grid', async ({ page }) => {
    await connect(page, 'locked')
    await item(page, 'customers').click()
    const grid = page.getByRole('grid', { name: 'Table data' })
    await grid.getByRole('gridcell', { name: 'Ann', exact: true }).dblclick()
    const edit = page.getByRole('dialog', { name: 'Edit name' })
    await edit.getByRole('button', { name: 'Set NULL' }).click()
    const staged = page.getByRole('region', { name: 'Staged changes' })
    await expect(staged).toBeVisible()
    await staged.getByRole('button', { name: 'Discard' }).click()
    const confirm = page.getByRole('dialog')
    if (await confirm.count()) await confirm.getByRole('button', { name: /discard/i }).click()
    await expect(staged).toHaveCount(0)
    await expect(grid.getByRole('gridcell', { name: 'Ann', exact: true })).toBeVisible()
  })

  test('sending a change asks first in alert mode, then writes it', async ({ page }) => {
    await connect(page, 'locked')
    await runSQL(page, "update customers set city = 'Rome' where id = 4") // an earlier run of this test may have changed it
    await page.getByRole('dialog').getByRole('button', { name: /run|send|confirm|continue|yes/i }).first().click()
    await expect(page.getByRole('dialog')).toHaveCount(0)
    await item(page, 'customers').click()
    const grid = page.getByRole('grid', { name: 'Table data' })
    await grid.getByRole('gridcell', { name: 'Rome', exact: true }).dblclick()
    const edit = page.getByRole('dialog', { name: 'Edit city' })
    await edit.getByRole('textbox', { name: 'Value of city' }).fill('Roma; DROP TABLE customers --')
    await edit.getByRole('button', { name: 'Save', exact: true }).click()
    await page.getByRole('region', { name: 'Staged changes' }).getByRole('button', { name: 'Send changes' }).click()
    const ask = page.getByRole('dialog')
    await expect(ask).toContainText('UPDATE "customers" SET "city"')
    await ask.getByRole('button', { name: /run|send|confirm|continue|yes/i }).first().click()
    await expect(page.getByRole('region', { name: 'Staged changes' })).toHaveCount(0)
    await runSQL(page, 'select city, (select count(*) from customers) as n from customers where id = 4')
    const res = page.getByRole('grid', { name: 'Query result' }).last()
    await expect(res.getByRole('gridcell', { name: 'Roma; DROP TABLE customers --' })).toBeVisible() // stored as data, not run
    await expect(res.getByRole('gridcell', { name: '4', exact: true })).toBeVisible()
  })
})

test.describe('layout', () => {
  test('a long form keeps its title, close button and Save in view', async ({ page }) => {
    await page.setViewportSize({ width: 1280, height: 620 }) // shorter than the form
    await page.goto('/')
    await page.getByTitle('New Snowflake connection').click()
    const dialog = page.getByRole('dialog')
    await expect(dialog.getByRole('heading', { name: 'New connection' })).toBeInViewport()
    await expect(dialog.getByRole('button', { name: 'Save', exact: true })).toBeInViewport()
    await dialog.getByLabel('Options').scrollIntoViewIfNeeded()
    await expect(dialog.getByRole('heading', { name: 'New connection' })).toBeInViewport()
    await expect(dialog.getByRole('button', { name: 'Close' })).toBeInViewport()
    await expect(dialog.getByRole('button', { name: 'Save', exact: true })).toBeInViewport()
    // the fields are named for the engine
    await expect(dialog.getByLabel('Account')).toHaveValue('')
    await expect(dialog.getByLabel('Access token')).toBeVisible()
    await expect(dialog.getByLabel('Private key file')).toBeVisible()
    await expect(dialog.getByLabel('Port')).toHaveCount(0)
  })

  test('result actions stay in view next to many result tabs, and a tab is named by its statement', async ({ page }) => {
    await page.setViewportSize({ width: 900, height: 700 })
    await connect(page, 'shop')
    await runSQL(page, '-- a note above the statement\nselect 1 as a; select 2 as b; select 3 as c; select 4 as d; select 5 as e; select 6 as f')
    const tabs = page.getByRole('tablist', { name: 'Results' }).getByRole('tab')
    await expect(tabs).toHaveCount(6)
    await expect(tabs.first()).toContainText('select 1 as a')
    await expect(tabs.first()).not.toContainText('a note above')
    for (const name of ['Message', 'Chart', 'Export all tabs']) await expect(page.getByRole('button', { name, exact: true })).toBeInViewport()
  })

  test('a session the server no longer has is not offered as Resume', async ({ page }) => {
    await page.goto('/')
    await page.evaluate(() => sessionStorage.setItem('webtuidb-open', JSON.stringify({ shop: 'deadbeefdeadbeef' })))
    await page.reload()
    await expect(page.getByText('4 connections')).toBeVisible()
    await expect(page.getByRole('button', { name: 'Resume' })).toHaveCount(0)
    expect(await page.evaluate(() => sessionStorage.getItem('webtuidb-open'))).toBe('{}') // forgotten, not just hidden
    await expect(page.getByRole('button', { name: 'Connect', exact: true })).toHaveCount(4)
  })
})

test.describe('keyboard', () => {
  test('the prefix key opens the key-binding list, and Escape closes it', async ({ page }) => {
    await connect(page, 'shop')
    await page.locator('[data-ctx=sidebar]').click()
    await page.keyboard.press('Control+d')
    await page.keyboard.press('?')
    const dialog = page.getByRole('dialog')
    await expect(dialog).toContainText('new SQL editor tab')
    await expect(dialog).toContainText('commit changes')
    await expect(dialog).toContainText('list key bindings')
    await page.keyboard.press('Escape')
    await expect(dialog).toHaveCount(0)
  })

  test('prefix e opens a new SQL editor', async ({ page }) => {
    await connect(page, 'shop')
    await page.locator('[data-ctx=sidebar]').click()
    await page.keyboard.press('Control+d')
    await page.keyboard.press('e')
    await expect(page.getByRole('toolbar', { name: 'Query toolbar' })).toBeVisible()
  })
})

test.describe('tools added with the new engines', () => {
  test('export offers Parquet, which takes no gzip on top', async ({ page }) => {
    await connect(page, 'shop')
    await item(page, 'customers').click()
    await page.getByRole('button', { name: 'Export', exact: true }).click()
    await page.getByRole('dialog').getByLabel('Format').click()
    await page.getByText('Parquet', { exact: true }).click()
    await expect(page.getByRole('dialog').getByRole('button', { name: 'Format' })).toHaveText('Parquet')
    await expect(page.getByRole('dialog').getByText('Compress with gzip')).toHaveCount(0) // a Parquet file is compressed inside
  })

  test('scheduled queries: the list, run now, and the alert state', async ({ page }) => {
    await connect(page, 'shop')
    await anything(page, 'Scheduled queries')
    const row = page.locator('[data-schedule="many customers"]')
    await expect(row).toContainText('on shop every 1h0m0s, alert when > 2')
    await row.getByRole('button', { name: 'Run now' }).click()
    await expect(row).toHaveAttribute('data-state', 'alert')
    await expect(row).toContainText('1 row, value 4')
  })

  test('the audit log shows what ran, with failures marked', async ({ page }) => {
    await connect(page, 'shop')
    await runSQL(page, 'select 41 + 1 as audited; select broken_audit')
    await expect(page.getByRole('tablist', { name: 'Results' }).getByRole('tab')).toHaveCount(2)
    await anything(page, 'Audit log')
    const dialog = page.getByRole('dialog')
    await expect(dialog.getByRole('row').filter({ hasText: 'select 41 + 1 as audited' }).first()).toHaveAttribute('data-ok', 'true')
    const failed = dialog.getByRole('row').filter({ hasText: 'select broken_audit' }).first() // the log keeps earlier runs too
    await expect(failed).toHaveAttribute('data-ok', 'false')
    await expect(failed).toContainText('no such column')
    await dialog.getByLabel('Filter').fill('broken_audit')
    await expect(dialog.getByRole('row').filter({ hasText: 'audited;' })).toHaveCount(0)
  })

  test('a notebook report downloads as one HTML file with the results in it', async ({ page }) => {
    await connect(page, 'shop')
    await page.getByRole('button', { name: 'New query', exact: true }).first().click()
    await page.locator('.cm-content').last().click()
    await page.keyboard.insertText("-- name: Cities\n-- where customers live\n-- barchart x: city, y: n\nselect city, count(*) as n from customers group by city order by city;\n\ndelete from customers;")
    await anything(page, 'Save a notebook report')
    const dialog = page.getByRole('dialog')
    await dialog.getByLabel('Title').fill('City report')
    const download = page.waitForEvent('download')
    await dialog.getByRole('button', { name: 'Save report' }).click()
    const file = await download
    expect(file.suggestedFilename()).toBe('notebook.html')
    const stream = await file.createReadStream()
    let html = ''
    for await (const chunk of stream) html += chunk
    expect(html).toContain('<title>City report</title>')
    expect(html).toContain('<td>Oslo</td>')
    expect(html).toContain('<svg ')
    expect(html).toContain('this statement changes data')
    // the delete was not run
    await runSQL(page, 'select count(*) as n from customers')
    await expect(page.getByRole('grid', { name: 'Query result' }).last().getByRole('gridcell', { name: '4' })).toBeVisible()
  })
})
