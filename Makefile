.PHONY: build test webtest integration smoke

build:
	tools/build.sh

test:
	go test ./...

# Settings view-model unit tests (node, no browser).
webtest:
	node --test qa/settings/

# Unattended checks against the installed claude, codex and opencode, then the
# packaged binary: against fixture CLIs in a browser, and against the installed
# ones, including whole conversations with a loopback stand-in for the models.
# Disposable profiles; no credentials, browser consent, provider requests or
# quota. The installed-CLI stages run with the network limited to loopback.
# Every part runs, and any failure fails the target. See qa/smoke/README.md.
INTEGRATION_PKGS = ./internal/runtimes ./internal/codexrpc ./internal/opencode ./internal/codex

integration: build
	@status=0; \
	go test -tags integration -run '^$$' $(INTEGRATION_PKGS) || exit 1; \
	qa/smoke/offline.sh go test -count=1 -tags integration -run Integration -v $(INTEGRATION_PKGS) || status=1; \
	LUNAR_CLAUDE_E2E=1 qa/smoke/offline.sh go test -count=1 -run E2E -v ./internal/claude || status=1; \
	(cd qa/smoke && npm install --no-audit --no-fund --silent) || exit 1; \
	(cd qa/smoke && node onboarding.mjs) || status=1; \
	(cd qa/smoke && ./offline.sh node real.mjs) || status=1; \
	(cd qa/smoke && ./offline.sh node runtimes.mjs) || status=1; \
	exit $$status

# Browser smoke test of the packaged binary with a temporary data root.
smoke: build
	go build -tags fixture -o bin/lunar-fixture ./cmd/lunar
	cd qa/smoke && npm install --no-audit --no-fund --silent && node smoke.mjs && node projects.mjs && node refresh.mjs && node collapse.mjs && node overview.mjs && node settings.mjs && node folders.mjs && node live.mjs && node conversation.mjs && node composer.mjs && node decisions.mjs && node onboarding.mjs && node launcher.mjs
