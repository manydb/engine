.PHONY: build test web-test web-e2e up down smoke web release docker parity
# Build the web app into internal/web/dist, which the Go binary embeds (`make web build`).
web:
	cd web && npm ci && npm run build
	touch internal/web/dist/.gitkeep
build:
	go build -o webtuidb .
test:
	go vet ./... && go test ./...
# Web unit tests (pure TypeScript modules under web/tests, run by node --test).
web-test:
	cd web && npx tsc --noEmit -p . && node --test tests/*.test.mjs
# Browser tests of the web UI (Playwright): the built binary serving the built app, against SQLite files it creates.
# Needs `make web build` first and, once, `cd web && npx playwright install chromium`.
web-e2e:
	cd web && npx playwright test
up:
	docker compose up -d --wait postgres mysql clickhouse redis mongo mariadb cassandra dynamodb cockroach mssql oracle bigquery && docker compose run --rm redis-seed
down:
	docker compose down -v
# Driver and end-to-end UI tests against the compose databases (needs `make up`).
smoke:
	WEBTUIDB_INTEGRATION=1 go test -count=1 ./...
# Cross-platform archives into dist/ without publishing (needs goreleaser).
release:
	goreleaser release --snapshot --clean
docker:
	docker build -t webtuidb --build-arg VERSION=$$(git describe --tags --always --dirty) .
# Both UIs offer the same menus, actions and config keys (M14).
parity:
	go test ./internal/menus/... ./internal/config/... -run 'Parity|TestHolds' && go test ./internal/web ./internal/ui -run Parity
# Documentation site (Hugo + Hextra, vendored). `make docs` builds into docs/public; `make docs-serve` previews.
docs:
	hugo -s docs --minify --quiet
docs-serve:
	hugo server -s docs --disableFastRender
.PHONY: docs docs-serve
# Ghostty's themes into internal/config/ghostty-themes.tsv. DIR is the ghostty folder of ghostty-themes.tgz from
# https://github.com/mbadolato/iTerm2-Color-Schemes/releases (MIT; the licence is internal/config/ghostty-themes.LICENSE).
ghostty-themes:
	go run ./internal/config/ghosttygen "$(DIR)" > internal/config/ghostty-themes.tsv
.PHONY: ghostty-themes
