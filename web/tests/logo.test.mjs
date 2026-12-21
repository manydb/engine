// Run: node --test tests/logo.test.mjs
import test from 'node:test'
import assert from 'node:assert/strict'
import { markSvg, shade, DEFAULT_ACCENT } from '../src/utils/logo.ts'
test('shade mixes toward white or black', () => {
  assert.equal(shade('#000000', 1), '#ffffff')
  assert.equal(shade('#ffffff', -1), '#000000')
  assert.equal(shade('#7aa2f7', 0), '#7aa2f7')
  assert.equal(shade('#fff', -0.5), '#808080') // short hex expands first
})
test('the favicon takes the connection colour, and falls back for anything that is not hex', () => {
  assert.ok(markSvg('#f7768e').includes(shade('#f7768e', 0.3)) && !markSvg('#f7768e').includes('#bb9af7'))
  assert.ok(markSvg().includes('#bb9af7') && markSvg().includes('#73daca')) // no connection colour: the three orbit colours
  assert.equal(markSvg('teal'), markSvg(DEFAULT_ACCENT))
  assert.ok(markSvg().startsWith('<svg') && markSvg().endsWith('</svg>'))
})
