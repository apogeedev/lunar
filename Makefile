.PHONY: build run test webtest integration smoke

# Extra flags for the executable, e.g. make run ARGS="-addr 127.0.0.1:0"
ARGS ?=

build:
	go build -o bin/lunar ./cmd/lunar

run: build
	@./bin/lunar $(ARGS)

test:
	go test ./...

# Settings view-model unit tests (node, no browser).
webtest:
	node --test qa/settings/

# Unattended discovery check against the real PATH; fails if a supported CLI
# is missing or below its version floor, then starts the installed codex
# app-server and decodes its bundled model catalog. Uses an empty HOME and
# CODEX_HOME: no credentials, browser consent, model requests or quota.
integration:
	go test -count=1 -tags integration -run Integration -v ./internal/runtimes ./internal/codexrpc ./internal/opencode

# Browser smoke test of the packaged binary with a temporary data root.
smoke: build
	cd qa/smoke && npm install --no-audit --no-fund --silent && node smoke.mjs && node settings.mjs && node live.mjs
