# Shared environment for the documentation tooling. Source it, or let the scripts source it.
# Everything runs against an isolated XDG home under docs/tools/env so your own config is never touched.
if [ -n "${ZSH_VERSION:-}" ]; then eval '_src=${(%):-%x}'; else _src="${BASH_SOURCE[0]}"; fi
_here="$(cd "$(dirname "$_src")" && pwd)"
export MANYDB_DOCS_ROOT="$(cd "$_here/../.." && pwd)"
export MANYDB_BIN="${MANYDB_BIN:-$MANYDB_DOCS_ROOT/manydb}"
# Each caller may point MANYDB_DOCS_CONFIG at its own config folder (the one that holds manydb/config.toml and connections.toml).
export XDG_CONFIG_HOME="${MANYDB_DOCS_CONFIG:-$_here/env/config}"
# Each caller may point MANYDB_DOCS_DATA at its own copy of env/data (the TUI and the web server write state.json there).
export XDG_DATA_HOME="${MANYDB_DOCS_DATA:-$_here/env/data}"
export MANYDB_WEB_PORT="${MANYDB_WEB_PORT:-7797}"
export MANYDB_WEB_TOKEN="${MANYDB_WEB_TOKEN:-devtoken}"
export MANYDB_WEB_URL="http://127.0.0.1:$MANYDB_WEB_PORT"
