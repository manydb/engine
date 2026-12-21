# manydb landing page

Next.js (static export) and Tailwind v4. Nothing here touches the app's own web UI in `../web`.

```sh
npm install
npm run dev        # http://localhost:3100
npm run build      # static files in out/
```

## Clips

`public/video/*.mp4` are recordings of the real web UI against the docs demo databases, with posters beside them.
Re-record them after a UI change:

```sh
make up && docs/tools/seed.sh && make web build     # from the repo root
(cd docs/tools && npm install && npx playwright install ffmpeg)
website/scripts/record.sh                           # or: website/scripts/record.sh edit query
```

`record.sh` needs `ffmpeg` and `cwebp` on the PATH. The flows themselves are in `scripts/record-web.mjs` and
`scripts/record-phone.mjs`.

Engine logos in `public/logos` are from [Simple Icons](https://simpleicons.org) (CC0).
