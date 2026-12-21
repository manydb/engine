#!/usr/bin/env bash
# Starts the web UI used for the documentation screenshots (foreground) against the docs config.
#   docs/tools/serve.sh            # http://127.0.0.1:7797/#token=devtoken
set -euo pipefail
source "$(dirname "$0")/env.sh"
exec "$MANYDB_BIN" --frontend --listen "127.0.0.1:$MANYDB_WEB_PORT" --token "$MANYDB_WEB_TOKEN" "$@"
