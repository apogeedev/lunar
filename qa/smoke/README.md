# Overview smoke test

Drives the packaged `bin/lunar` in a real browser against a temporary data
root, so nothing under `~/.lunar` is touched. From the repository root:

```sh
make smoke
```

The target builds both binaries, installs `playwright-core` (first run only),
and runs all seventeen scripts (sixteen in a browser) with at most two child processes at a
time. Each script uses its own temporary data root and browser/server lifecycle.
For a serial diagnostic run, use:

```sh
SMOKE_JOBS=1 make smoke
```

`SMOKE_JOBS` accepts only `1` or `2`; an invalid value fails the runner. After
the scripts finish, the runner prints a `PASS` or `FAIL` line with elapsed
seconds for each script that ran in list order, followed by the total elapsed
time and the count that ran. Captured script output appears beneath its result
line, so parallel logs stay attributable. If a script fails, the runner stops starting
new scripts, waits for any active script to finish cleanup, names the failing
script, and exits nonzero. The same summary is printed for serial runs.

The original `smoke.mjs` journey starts
`bin/lunar -addr 127.0.0.1:0 -data <tmp>`, runs the journey, restarts on the
same store to verify persistence, and removes the temporary directory.

`launcher.mjs` (part of `make smoke`) runs the card launcher against
`bin/lunar-fixture`, a build with `-tags fixture` whose scripted runtime adapters
run in real tmux panes. It never contacts a provider.

Needs Node 20+ and a Chromium/Chrome. Set `CHROME_PATH` to choose one;
otherwise a Playwright cache browser (`~/Library/Caches/ms-playwright`,
`~/.cache/ms-playwright`) or system Chrome is used. Set `SMOKE_SHOTS=<dir>` to
keep desktop and narrow screenshots for the Soft Parchment visual comparison.

`make smoke` also runs `projects.mjs`, which adds, removes and restores projects
with the + and × controls, and checks with the `bdd` CLI (needed on PATH) that
removing one leaves its stored cards unchanged. It also fails the board read that
follows a change, and checks that the board stays and only the read is repeated.

`make smoke` also runs `refresh.mjs`, which changes cards in the temporary data
root with the `bdd` CLI (needed on PATH) while the page is open, and checks that
the board follows within its 5 second interval and keeps what the user is doing.

`make smoke` also runs `collapse.mjs`, which collapses a project lane with the
keyboard and checks focus order, layout, counts, and that redraws keep the lane
closed. Collapsed lanes are remembered by the open page only.

`make smoke` also runs `teardown.mjs`, which needs no browser or Lunar. It
checks the tmux teardown the scripts share: `stopTmux` ends only the server
started with `-S` at the data root's socket, even when the server is suspended,
within its bound, and leaves alone servers that `ps` would show with that
socket: one whose pane names it, one with it in another tmux option's value,
one at a socket whose name goes on after a space, one whose socket has a hard
link at the data root's socket, and, on a case-insensitive volume, one at
another spelling of its name. To tell them apart, `stopTmux` runs
`qa/smoke/tmuxstop` (built with `go` on first use), which reads each
candidate's arguments whole from the kernel and signals only servers started
at exactly that socket; it never connects to the socket path. `settle` still runs it when
an earlier teardown step fails or stalls: each step has a deadline.

`make smoke` also runs `overview.mjs`, which seeds real tmux runs through
`qa/smoke/seed` (needs `go` and `tmux`) and checks the order of the agents, the
working and needs-input counts of each lane, and the highlighting between an
agent and its card, also across background refreshes. It also checks the
version and commit at the bottom of the left bar, against the checkout's HEAD.

`make smoke` also runs `settings.mjs`, which opens the packaged page with
`?runtimes=<fixture>` (fixtures live in `cmd/lunar/web/fixtures.js`) to check
Settings > Runtimes: auto-open, banners, focus, login panel and model pills.
`make webtest` runs the node unit tests of the Settings view model.

`make smoke` finishes with `onboarding.mjs`: the packaged binary with no stubbed
API, driven in the browser from install guidance to ready. The three CLIs are
fixtures (`fixture-cli.mjs`) on a PATH that holds nothing else. It covers
update needed, partial setup, cancel and retry, a stale provider return, restart
during a sign-in, the OpenCode private terminal, restarts under a Settings tab
that stays open and a sign-in completed outside Lunar.

[TRACEABILITY.md](../TRACEABILITY.md) lists the milestone's appendix cases with
the tests that run them, and what only a real provider can show.

# Integration target

```sh
make integration
```

Runs the Go `integration` tests, the Claude Code conversation tests
(`LUNAR_CLAUDE_E2E=1`), `onboarding.mjs`, and `real.mjs` and
`runtimes.mjs` (the packaged binary against the installed CLIs). It needs `claude`, `codex` and `opencode` on
PATH at supported versions; a missing or old one fails the target.

The OpenCode adapter test also needs `tmux`. It launches runs on the installed
OpenCode with a disposable profile whose only model is a loopback stub, so it
drives real turns, permissions, questions and interrupts without any provider.

The Codex session test also needs `tmux` and `git`. It runs the installed `codex`
in a real pane against a model server inside the test, so trust, follow-ups,
questions, approvals and interrupt are exercised without an account or quota.

`runtimes.mjs` drives the packaged app in a browser with each installed CLI, and
also needs `tmux`, `git` and `bdd`. It adds a folder that has a tracker of its
own, launches, answers trust, a tool permission and a question, queues and takes
back a follow-up, sends one with no page open, interrupts, ends and reads the transcript back, restarting
Lunar on the way. It also kills a session from outside, breaks a runtime's
startup, and checks that no card moved. `forms.mjs` holds the question forms it
also has each CLI ask, with the answers that must reach the model. Profiles are disposable and a loopback
server stands in for every model. Runtime detection and the folder chooser are
stubbed. After `make build`, `./offline.sh node runtimes.mjs --only codex` in
this directory runs one runtime.

The installed-CLI stages (the Go tests, `real.mjs` and `runtimes.mjs`) run under `offline.sh`,
which allows loopback only and refuses to run if outbound connections are not
blocked. The CLIs answer from their bundled catalogs. macOS uses
`sandbox-exec`. Linux needs `ip`, and either loopback as the only interface up or
permission to create a user and network namespace (`unshare`). `npm install`, Go module
downloads and `onboarding.mjs` (fixture CLIs only) run outside it.

## Folders

`make smoke` also runs `folders.mjs`, which drives Settings > Folders in the
packaged binary with a scripted `osascript` standing in for the macOS chooser.

The real dialog is a manual check on macOS. Run
`tools/build.sh --launch -data /tmp/lunar-demo -addr 127.0.0.1:0`, open
Settings > Folders and confirm that:

1. The chooser appears within about a second of clicking "Add repo…".
2. Choosing a folder whose name has spaces lists its full path.
3. "Cancel" in a second chooser changes nothing and shows no message.
4. Ctrl-C with a chooser open closes it.

## Disposable runner

A container gives a fresh credential store and no network. From the repository
root:

```sh
git archive HEAD | docker build -t lunar-integration -f qa/smoke/integration.Dockerfile -
docker run --rm --network none lunar-integration
```

Building downloads the toolchain, Chromium and the CLI versions pinned in the
Dockerfile; the run uses none of it from the network. This checks the Linux
builds of the CLIs, not the ones installed on your machine. The build context is
the files committed at `HEAD`, so commit what you want tested; untracked and
ignored files never reach the builder. Do not pass the working directory as the
context.

After changing `offline.sh`, run `qa/smoke/offline-check.sh` against the built
image. It uses a privileged container for one case.

On macOS the Claude sign-in checks otherwise need a disposable user or VM,
because a temporary HOME does not move the login keychain. Run there with
`LUNAR_ISOLATED_CREDENTIAL_STORE=1`. Without it those checks fail instead of
being skipped. Never set it in an account that holds real credentials. Linux
needs no setting.

`make smoke` also runs `history.mjs` (a card's conversation list, run links,
Back, refusal of another card's run), `resume.mjs` (Change agent, the
continuation picker, Play, restart) and `resume-actions.mjs` (empty and one-run
Draft cards, Change agent revealed beside Resume by hover, keyboard focus and
touch, Resume pressed twice for a session that is gone, and two tabs playing
continuations of different ancestors at once). They use `bin/lunar-fixture`
and seeded runs; none can fork a provider session, so a Resume that succeeds is
covered by the Go tests of `internal/launch` and the adapters.

`make smoke` includes `conversation.mjs`, which needs `go` and `tmux`: it seeds
real tmux runs with scripted events through `qa/smoke/seed`, as nothing here
launches a runtime.

`composer.mjs` drives the live composer, queue, Escape and End session on the
same kind of runs. It checks that a message to an idle agent shows in the
transcript at once, and exactly once until its round is there. The runs show
no runtime screen, so a queued message stays queued and no request is offered;
interrupts, requests, stale refusals, acknowledgments and unconfirmed deliveries
are scripted in the browser.
Delivery to a runtime, and requests that change under a send or interrupt, are
covered by the `internal/launch` tests.

`decisions.mjs` checks the question, permission, selection and plan controls. It
launches OpenCode runs through Lunar against `fake-opencode.mjs`, and Claude Code
and Codex runs against `fake-tui.mjs`, whose screens and records their adapters
read. Some edge cases of the controls alone use seeded events.

Left to a person: giving consent on a provider's page and returning from it with
a real account.

## Quick journeys

`launcher.mjs`, `composer.mjs` and `decisions.mjs` take `--quick`, which runs only
the opening journey of each, with the same setup, checks and teardown as the full
script. With the binaries and dependencies in place, from the repository root:

```sh
make build
go build -tags fixture -o bin/lunar-fixture ./cmd/lunar
(cd qa/smoke && npm install --no-audit --no-fund --silent)
node qa/smoke/launcher.mjs --quick
node qa/smoke/composer.mjs --quick
node qa/smoke/decisions.mjs --quick
```

| Script | Last step with `--quick` | Left to the full script |
| --- | --- | --- |
| `launcher.mjs` | Launch, then a fresh run | launch failures and retries, races between tabs, folder trust, unanswered requests, storage faults |
| `composer.mjs` | Replace, cancel and edit | interrupts, failed or unconfirmed deliveries, several tabs, End session, messages to an idle agent |
| `decisions.mjs` | Permission | replaced and late requests, the 32 second wait for an acknowledgment, Claude Code and Codex controls, plans |

Without an argument each script runs in full, as in `make smoke`. Any other
argument is refused.
