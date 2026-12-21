#!/usr/bin/env bash
# Re-records the landing page's clips (public/video) from the real web UI.
# Needs: `make up`, docs/tools/seed.sh, `make web build` (the ./manydb binary), docs/tools `npm install`, ffmpeg, cwebp.
#   website/scripts/record.sh [browse edit query prod phone]
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"; root="$(cd "$here/../.." && pwd)"
video="$here/../public/video"; work="$(mktemp -d)"
serve() { # a fresh server and data dir per clip, so saved filters and tabs never leak in
  pkill -f "listen 127.0.0.1:7797" || true; sleep 0.5
  rm -rf "$work/data"; mkdir -p "$work/data"
  MANYDB_DOCS_DATA="$work/data" "$root/docs/tools/serve.sh" > "$work/serve.log" 2>&1 &
  for _ in $(seq 1 30); do curl -s -o /dev/null http://127.0.0.1:7797/ && return; sleep 0.3; done
  echo "server did not start: $work/serve.log" >&2; exit 1
}
poster() { ffmpeg -loglevel error -y -i "$video/$1.mp4" -frames:v 1 "$work/$1.png" && cwebp -quiet -q 80 "$work/$1.png" -o "$video/$1.webp"; }
for c in ${@:-browse edit query prod phone}; do
  serve
  if [ "$c" = phone ]; then
    node "$here/record-phone.mjs" "$work"
    ffmpeg -loglevel error -y -f concat -safe 0 -i "$work/phone.txt" -an -vf "fps=30,scale=780:1688,format=yuv420p" -c:v libx264 -preset slow -crf 24 -movflags +faststart "$video/phone.mp4"
  else
    node "$here/record-web.mjs" "$work" "$c"
    read -r raw s e < <(node -e "const j=require('$work/$c.json');console.log(j.raw,j.start,j.end)")
    # Brave's headless recorder leaves the last ~80px of a 900px viewport grey: keep the top 816.
    ffmpeg -loglevel error -y -ss "$s" -i "$raw" -t "$(echo "$e - $s" | bc)" -an -vf "crop=1440:816:0:0,fps=30" -c:v libx264 -preset slow -crf 25 -pix_fmt yuv420p -movflags +faststart "$video/$c.mp4"
  fi
  poster "$c"; echo "recorded $c"
done
pkill -f "listen 127.0.0.1:7797" || true
