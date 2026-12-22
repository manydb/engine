.PHONY: build test up down smoke web release docker parity
# Put the web app into internal/web/dist, which the Go binary embeds (`make web build`). It is a release of
# github.com/manydb/web pinned in web.lock; `make web WEB_DIR=../web` builds a local checkout of it instead.
web:
	WEB_DIR="$(WEB_DIR)" scripts/fetch-web.sh
build:
	go build -o manydb .
test:
	go vet ./... && go test ./...
up:
	docker compose up -d --wait postgres mysql clickhouse redis mongo mariadb cassandra dynamodb cockroach mssql oracle bigquery libsql elasticsearch influxdb influxdb3 && docker compose run --rm redis-seed
down:
	docker compose down -v
# Driver and end-to-end UI tests against the compose databases (needs `make up`).
smoke:
	MANYDB_INTEGRATION=1 go test -count=1 ./...
# Cross-platform archives into dist/ without publishing (needs goreleaser).
release:
	goreleaser release --snapshot --clean --skip=sign
docker:
	docker build -t manydb --build-arg VERSION=$$(git describe --tags --always --dirty) .
# Both UIs offer the same menus, actions and config keys (M14). The web side is read from a checkout of
# github.com/manydb/web: MANYDB_WEB_SRC, or a folder called web next to this repository.
parity:
	go test ./internal/menus/... ./internal/config/... -run 'Parity|TestHolds' && go test ./internal/web ./internal/ui -run Parity
# Ghostty's themes into internal/config/ghostty-themes.tsv. DIR is the ghostty folder of ghostty-themes.tgz from
# https://github.com/mbadolato/iTerm2-Color-Schemes/releases (MIT; the licence is internal/config/ghostty-themes.LICENSE).
ghostty-themes:
	go run ./internal/config/ghosttygen "$(DIR)" > internal/config/ghostty-themes.tsv
.PHONY: ghostty-themes
