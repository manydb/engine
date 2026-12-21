// The app was called webtuidb before. Settings an earlier visit kept in this browser are copied to
// their manydb names once, so the editor height, pane sizes, open tabs and the rest carry over.
// Imported first in main.tsx, before any module reads storage.
for (const store of [localStorage, sessionStorage]) {
  try {
    for (const k of Object.keys(store)) {
      if (!k.startsWith('webtuidb-')) continue
      const n = 'manydb-' + k.slice('webtuidb-'.length)
      if (store.getItem(n) === null) store.setItem(n, store.getItem(k) ?? '')
      store.removeItem(k)
    }
  } catch { /* storage is blocked: nothing to carry over */ }
}
export {}
