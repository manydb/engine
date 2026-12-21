#!/bin/sh
# Puts the web app into internal/web/dist, which the Go build embeds.
#   scripts/fetch-web.sh             downloads the build pinned in web.lock and checks its checksum
#   WEB_DIR=../web scripts/fetch-web.sh   builds a local checkout of github.com/manydb/web instead (needs Node)
set -eu
root="$(cd "$(dirname "$0")/.." && pwd)"
dist="$root/internal/web/dist"

fresh() { rm -rf "$dist"; mkdir -p "$dist"; }

if [ -n "${WEB_DIR:-}" ]; then
  [ -f "$WEB_DIR/package.json" ] || { echo "WEB_DIR=$WEB_DIR is not a checkout of the web repository" >&2; exit 1; }
  (cd "$WEB_DIR" && npm ci && npm run build)
  fresh; cp -R "$WEB_DIR/dist/." "$dist/"
else
  version="$(sed -n 's/^version=//p' "$root/web.lock")"
  want="$(sed -n 's/^sha256=//p' "$root/web.lock")"
  [ -n "$version" ] && [ -n "$want" ] || { echo "web.lock needs version= and sha256=" >&2; exit 1; }
  name="manydb-web_${version}.tar.gz"
  tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
  curl -fsSL --retry 3 -o "$tmp/$name" "https://github.com/manydb/web/releases/download/v${version}/${name}"
  if command -v sha256sum >/dev/null 2>&1; then got="$(sha256sum "$tmp/$name" | cut -d' ' -f1)"; else got="$(shasum -a 256 "$tmp/$name" | cut -d' ' -f1)"; fi
  [ "$got" = "$want" ] || { echo "$name: checksum is $got, web.lock says $want" >&2; exit 1; }
  fresh; tar -xzf "$tmp/$name" -C "$dist"
fi
touch "$dist/.gitkeep"
[ -s "$dist/index.html" ] || { echo "no index.html in $dist" >&2; exit 1; }
echo "web app ready in internal/web/dist"
