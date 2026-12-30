.PHONY: build relay app dev-web dev-mac release release-unsigned release-check release-check-unsigned release-test test webtest integration smoke smoke-full smoke-setup qa-mac qa-mac-interactive ssh-lab ssh-journey ssh-providers

build:
	tools/build.sh

# The Linux relays alone, which every other build here makes as needed. Prints
# their directory. See docs/SSH_RELAY_SUPERVISOR.md.
relay:
	tools/relay.sh

# bin/Lunar.app, on macOS only. Nothing else here needs it. See docs/MACOS_APP.md.
app:
	tools/app.sh

# Lunar with the page read from this checkout, so that a reload shows an edit, on
# a board of its own. Runs until Ctrl-C. See docs/DEVELOPMENT.md.
dev-web:
	tools/dev.sh web

dev-mac:
	tools/dev.sh mac

# macOS distribution. See docs/MACOS_RELEASE.md for keychain setup.
release:
	tools/release.sh

release-unsigned:
	tools/release.sh --unsigned

# Local-only image inspection and release tests with stand-in Apple services.
release-check:
	tools/release.sh --dry-run

release-check-unsigned:
	tools/release.sh --dry-run --unsigned

release-test:
	tools/release_test.sh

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
INTEGRATION_PKGS = ./internal/runtimes ./internal/codexrpc ./internal/opencode ./internal/codex ./internal/summaries

integration: build
	@status=0; \
	go test -tags integration -run '^$$' $(INTEGRATION_PKGS) || exit 1; \
	qa/smoke/offline.sh go test -count=1 -tags integration -run Integration -v $(INTEGRATION_PKGS) || status=1; \
	LUNAR_CLAUDE_E2E=1 qa/smoke/offline.sh go test -count=1 -run E2E -v ./internal/claude || status=1; \
	(cd qa/smoke && npm install --no-audit --no-fund --silent) || exit 1; \
	(cd qa/smoke && node onboarding.mjs) || status=1; \
	(cd qa/smoke && ./offline.sh node real.mjs) || status=1; \
	(cd qa/smoke && ./offline.sh node runtimes.mjs) || status=1; \
	(cd qa/smoke && ./offline.sh node opencode-providers.mjs) || status=1; \
	exit $$status

# Treat the job selector as literal text and pass it as a single argument.
override QA_MAC_JOB := $(value QA_MAC_JOB)

# Observed background fixtures only. QA_MAC_JOB selects one scenario.
qa-mac:
	node qa/desktop/all.mjs $(if $(QA_MAC_JOB),'--job=$(subst ','"'"',$(QA_MAC_JOB))',--failures)

# Explicit operator session. The fixture can show windows and take focus.
qa-mac-interactive:
	node qa/desktop/all.mjs --interactive $(if $(QA_MAC_JOB),'--job=$(subst ','"'"',$(QA_MAC_JOB))',--failures)

# Disposable Debian and Ubuntu SSH hosts on 127.0.0.1 (Docker), checked end to
# end and removed, also on failure and interrupt. Not part of smoke. For the
# other architecture: make ssh-lab SSH_LAB_ARGS="--platform linux/amd64".
# See qa/ssh/README.md.
ssh-lab:
	qa/ssh/selftest.sh $(SSH_LAB_ARGS)

# The first remote conversation over real SSH on such a host, twice, and its
# cleanup after a failure and an interrupt. About a minute; not part of smoke.
# Takes SSH_JOURNEY_ARGS="--distro ubuntu --platform linux/amd64". See
# qa/remote/README.md.
ssh-journey:
	node qa/remote/journey.mjs --all $(SSH_JOURNEY_ARGS)

ssh-providers:
	node qa/remote/providers.mjs $(SSH_JOURNEY_ARGS)

# Browser smoke tests of the packaged binary with temporary data roots. `smoke`
# is the routine run, under two minutes; SMOKE_EXTRA=<name>,<name> adds scripts
# in full. `smoke-full` runs every script in full. See qa/smoke/README.md.
smoke: smoke-setup
	cd qa/smoke && node run.mjs --routine

smoke-full: smoke-setup
	cd qa/smoke && node run.mjs

# Always rebuilds, so that no run tests a stale binary.
smoke-setup: build
	go build -tags fixture -o bin/lunar-fixture ./cmd/lunar
	cd qa/smoke && npm install --no-audit --no-fund --silent

# The runner reads the list from the environment and checks the value make
# forwards: make expands nothing in it, and no shell sees it, but make may drop
# spaces at the start of a value given on its command line.
export SMOKE_EXTRA
override SMOKE_EXTRA := $(value SMOKE_EXTRA)
