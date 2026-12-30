# Browser smoke tests

Drive the packaged `bin/lunar` in a real browser against temporary data roots,
so nothing under `~/.lunar` is touched. The Mac app has checks of its own, in
[`qa/desktop`](../desktop/README.md). From the repository root:

```sh
make smoke                              # routine run, under two minutes
make smoke SMOKE_EXTRA=projects,refresh # routine run plus these scripts in full
make smoke-full                         # every script in full, several minutes
```

Each target rebuilds both binaries, installs `playwright-core` (downloaded on the
first run only) and starts `run.mjs`, whose `registry` lists every script.

| Script (`.mjs`) | `make smoke` | `make smoke-full` |
| --- | --- | --- |
| `smoke`, `overview`, `folders`, `notifications`, `live`, `teardown`, `resume` | full | full |
| `launcher`, `composer`, `decisions` | opening journey (`--quick`, see [below](#quick-journeys)) | full |
| `projects`, `refresh`, `collapse`, `settings`, `remote-add`, `ssh-journey`, `conversation`, `onboarding`, `history`, `resume-actions`, `recovery`, `bug-report`, `columns`, `profiles`, `desktop-update` | only if named in `SMOKE_EXTRA` | full |

`SMOKE_EXTRA` takes names from this table, without `.mjs`, separated by commas
only. A named script always runs in full, so `SMOKE_EXTRA=composer` replaces its
opening journey with the whole script; repeats and scripts that already run in
full change nothing. An unknown name or a malformed list is refused before any
script starts, and so is any `SMOKE_EXTRA` with `make smoke-full`. The runner
checks the value `make` forwards: GNU Make 3.81 drops spaces at the start of a
value on its command line, so `make smoke 'SMOKE_EXTRA= composer'` runs as
`composer`, while `SMOKE_EXTRA=' composer' make smoke` is refused.

With the binaries and `playwright-core` in place, `node run.mjs` in this directory
is the full run and `node run.mjs --routine` the routine one.

## Which run a change needs

`make smoke` is enough when it fully covers the behavior a change affects.
Otherwise add the scripts below, all in one `SMOKE_EXTRA`, leaving out repeats.

| Change | Run |
| --- | --- |
| Projects: create, remove, restore, order | `SMOKE_EXTRA=projects,refresh` |
| Drag and drop, following changes made outside the page | `SMOKE_EXTRA=refresh,collapse` |
| Height and scrolling of columns, order and loading of Done cards | `SMOKE_EXTRA=columns,refresh` |
| Left bar, counts, highlighting | `make smoke` (`overview` is full) |
| Runtime settings, models, banners | `SMOKE_EXTRA=settings` (`live` is full) |
| Runtime installation, sign-in, onboarding | `SMOKE_EXTRA=onboarding` (`live` is full) |
| Folders | `make smoke` (`folders` is full) |
| Remote machines in Targets, Add remote target, SSH setup guide, and remote runtime actions | `SMOKE_EXTRA=remote-add` |
| Fresh and saved SSH launches, remote transcript and file viewer, offline decisions and queue, stop and orphan cleanup | `SMOKE_EXTRA=remote-add,ssh-journey` |
| Notifications | `make smoke` (`notifications` is full) |
| Starting runs, drafts, folder trust, recovery | `SMOKE_EXTRA=launcher` |
| Transcript, its layout and paging | `SMOKE_EXTRA=conversation` |
| Sending, queue, interrupt, End session | `SMOKE_EXTRA=composer` |
| Questions, permissions and approvals, plans | `SMOKE_EXTRA=decisions` |
| Codex async question delivery, including over OpenSSH | `SMOKE_EXTRA=decisions,remote-add,ssh-journey` and `node qa/smoke/ssh-journey.mjs --real-ssh` |
| A card's history, summaries, navigation | `SMOKE_EXTRA=history` |
| Continuing a conversation, its picker | `SMOKE_EXTRA=resume-actions` (`resume` is full) |
| Interrupted local sessions, both End controls, one-click Resume | `SMOKE_EXTRA=conversation,composer,history,resume-actions,recovery` |
| Reporting a bug from the left bar | `SMOKE_EXTRA=bug-report` |
| The Mac update offer in the left bar | `SMOKE_EXTRA=desktop-update,bug-report` |
| The Mac app's profile button, its menu, the creation form and Settings > Profiles | `SMOKE_EXTRA=profiles` |
| A smoke script, changed or new | that script, in full |
| The shared harness or seed, browser code used everywhere, broad or unrelated workflows | `make smoke-full` |

End session and everything about approvals past the first permission are outside
the opening journeys: a change there needs `composer` or `decisions` by name.

Run both SSH browser scripts in full with `make smoke SMOKE_EXTRA=remote-add,ssh-journey`.
After `make smoke-setup`, run them directly with `node qa/smoke/remote-add.mjs`
and `node qa/smoke/ssh-journey.mjs`. Both use a disposable CLI data root and
browser-controlled SSH and provider replies. The conversation fixture keeps the
CLI board live while it holds and releases the simulated remote connection.
The setup fixture measures from the directory input event to a visible ghost
in Chromium, checks Tab acceptance, and suppresses both a response held
past 200 ms and an obsolete response after changing the target.

The browser fixtures simulate transport and relay state. Run `make ssh-journey`
and `node qa/remote/completion.mjs` separately for real OpenSSH, the Linux relay,
and directory-completion timing in the disposable Docker lab. Prerequisites are
in [Remote checks](../remote/README.md).

For Codex async questions over the real link, run
`node qa/smoke/ssh-journey.mjs --real-ssh` after `make smoke-setup`. This mode
starts its own Docker lab, uses the production relay and opens the live run in
Chromium. It answers one question and lets the next expire at turn end, then
checks the remote pane's key log and rollout. It uses the
`node:24-bookworm-slim` image for the fake Codex CLI and needs no provider
account. The default SSH browser journey still uses its simulated connection.

The `remote-add` fixture also covers the blocked browser popup. The Mac app's native
`/open` failure path is outside this fixture's coverage.

This comes on top of what the card asks for by name and of the Go (`make test`),
JavaScript (`make webtest`) and installed-runtime (`make integration`) checks the
change calls for. Nothing selects scripts from the Git diff; whoever makes or
reviews the change chooses, and notes the command on the card.

## Jobs, output and failures

By default two scripts run at a time, each with its own temporary data root and
browser/server lifecycle; the next one starts as soon as a worker is free. The
full run starts them in the order of `fullOrder` in `run.mjs`, about longest
first. A script in the `registry` but not in `fullOrder`, such as `columns`,
starts before the first one with a smaller `seconds`, or last if it has no
`seconds`. The routine run goes by `seconds` alone, longest first.

`SMOKE_JOBS` sets how many run at once, in the routine and the full run alike:
`1` or `2`, by default `2`. Any other value fails the runner before a script
starts; [below](#why-the-full-run-keeps-two-jobs) is why it stops at two.

To tell a defect from contention, run the failing script alone, or serially:

```sh
SMOKE_JOBS=1 make smoke
SMOKE_JOBS=1 make smoke-full
```

After the scripts finish, the runner prints for each script that ran, in registry
order whatever order they started or ended in, a `PASS` or `FAIL` line with
`full` or `quick` and its elapsed seconds, and beneath it that script's output,
so parallel logs stay attributable. The last line has the total time (without the
build), the mode, and how many scripts ran of how many selected. If a script
fails, the runner stops starting new scripts, waits for any active script to
finish cleanup, names the failing script, and exits nonzero.

The runner has tests of its own, with stub scripts and no browser. Run them after
changing `run.mjs`. A new script goes in its `registry`, with its `seconds` once
measured, and in the test's lists `everything` and `started`, the latter where the
full run starts it. It needs no place in `fullOrder`:

```sh
node --test qa/smoke/run.test.mjs
```

### Why the full run keeps two jobs

Measured in December 2026 with the 17 scripts of the time (before `bug-report`) on
a 10-core Mac that other work was using too, with three runs of each setting,
interleaved. Times are of the whole `make smoke-full`, build included:

| `SMOKE_JOBS` | Runs passed | Complete runs (17 of 17 scripts) | Failed runs, partial times |
| --- | --- | --- | --- |
| `2` | 3 of 3 | 471 s, 472 s, 474 s | none |
| `3` | 1 of 3 | 312 s | 324 s and 331 s, 16 of 17 scripts each |
| `4` | 2 of 3 | 238 s, 242 s | 212 s, 7 of 17 scripts |

A higher default had to pass three times in a row, and neither did; that decided
it. With so few complete runs, the times at three and four are no measure of the
speedup. The checks that failed, in `resume`, `resume-actions` and `launcher`,
passed in all of these runs with two jobs. Two is not immune, though: checks in
`resume` and `launcher` have since failed in routine runs while other work loaded
the machine heavily. No run left a process or data directory behind. Several
checkouts may run the suite at once, so a faster run that fails now and then is no
gain, and the runner refuses three and four. To measure them again, once those
checks have been looked into, raise the limit in `smokeJobs` in a disposable
checkout. The order alone does not shorten the run at two jobs: the previous one,
nearly the same, had a median of 464 s.

## Browser and screenshots

Needs Node 20+ and a Chromium/Chrome. Set `CHROME_PATH` to choose one;
otherwise a Playwright cache browser (`~/Library/Caches/ms-playwright`,
`~/.cache/ms-playwright`) or system Chrome is used.

Set `SMOKE_SHOTS=<absolute dir>` to keep desktop and narrow screenshots for the
Soft Parchment visual comparison; the directory is created if missing. Only the
steps that run take theirs, so the complete set needs `make smoke-full`.

## Scripts

The original `smoke.mjs` journey starts
`bin/lunar -addr 127.0.0.1:0 -data <tmp>`, runs the journey, restarts on the
same store to verify persistence, and removes the temporary directory.

`launcher.mjs` runs the card launcher against
`bin/lunar-fixture`, a build with `-tags fixture` whose scripted runtime adapters
run in real tmux panes. It never contacts a provider.

`projects.mjs` adds, removes and restores projects
with the + and × controls, and checks with the `bdd` CLI (needed on PATH) that
removing one leaves its stored cards unchanged. It also fails the board read that
follows a change, and checks that the board stays and only the read is repeated.

`refresh.mjs` changes cards in the temporary data
root with the `bdd` CLI (needed on PATH) while the page is open, and checks that
the board follows within its 5 second interval and keeps what the user is doing.
It also checks that dropping a card, whether or not the move succeeds, focuses
the card without scrolling the board.

`collapse.mjs` collapses a project lane with the
keyboard and checks focus order, layout, counts, and that redraws keep the lane
closed. Lane expansion and collapse survive a reload. A project archived while
collapsed starts expanded when restored. In the Mac app, each profile remembers
its own collapsed lanes, which `profiles.mjs` checks by switching profiles.

`columns.mjs` needs `go`, `tmux` and the `bdd` CLI on PATH. It checks that a
column shows 5 cards and the top of a sixth and scrolls to the rest, also with
wrapped titles, after a resize, in a collapsed lane and behind a conversation,
with room for the outline of a card. The bottom edge must fade until the list is
at its end, clear of a card that has focus. It loads 25 Done cards 10 at a time with full counts throughout, and
checks that an outside change keeps scroll positions, loaded cards and focus. It
also archives, drops, creates and returns to cards in scrolled or partly loaded
columns, and counts an agent whose Done card is not loaded.

`teardown.mjs` needs no browser or Lunar. It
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

`overview.mjs` seeds real tmux runs through
`qa/smoke/seed` (needs `go` and `tmux`) and checks the order of the agents, the
working and needs-input counts of each lane, and the highlighting between an
agent and its card, also across background refreshes. It also checks the
version and commit at the bottom of the left bar, against the checkout's HEAD.

`profiles.mjs` checks the Mac app's profile button, menu and creation form
(`cmd/lunar/web/profile-menu.js`). It first checks that a browser shows none of
them and never asks for profiles. It then serves the packaged page as the Mac app
does: with `cmd/lunar/desktop/platform.js`, the profile and generation in its
head, and a stand-in in the browser for the app's profiles API (list, create,
switch), with nothing changed in the binary. At the app's 720px minimum width it
checks the badge, its colour and exact tooltip, the menu's order, check mark,
unavailable entries, long names, scrolling and keyboard, the form's inline
errors, IME Enter, Escape, Cancel and outside clicks, one creation for repeated
submissions, the absence of profile controls in a conversation, and switching
from the Overview after returning from a conversation, including a refused
switch. It then checks Settings > Profiles (`profile-settings.js`), with the
stand-in also answering import, export and delete: why an action is off,
cancelling at every step, failures and retries, one copy for repeated clicks,
repaints and focus, and that a browser has no such section. The packaged app
itself is checked in `qa/desktop`. Use `make qa-mac QA_MAC_JOB=run` for
packaged custom-scheme transport or WebKit primitives, and the
[Mac QA guide](../desktop/README.md) for operator-only checks.

`settings.mjs` opens the packaged page with
`?runtimes=<fixture>` (fixtures live in `cmd/lunar/web/fixtures.js`) to check
Settings > Runtimes: auto-open, banners, focus, login panel and model pills.
`make webtest` runs the node unit tests of the Settings view model.

`onboarding.mjs` drives the packaged binary with no stubbed
API in the browser, from install guidance to ready. The three CLIs are
fixtures (`fixture-cli.mjs`) on a PATH that holds nothing else. It covers
update needed, partial setup, cancel and retry, a stale provider return, restart
during a sign-in, OpenCode sign-in through a private server, restarts under a
Settings tab that stays open and a sign-in completed outside Lunar.

[TRACEABILITY.md](../TRACEABILITY.md) lists the milestone's appendix cases with
the tests that run them, and what only a real provider can show.

# Integration target

```sh
make integration
```

Runs the Go `integration` tests, the Claude Code conversation tests
(`LUNAR_CLAUDE_E2E=1`), `onboarding.mjs`, and `real.mjs` and
`runtimes.mjs` and `opencode-providers.mjs` (the packaged binary against the
installed CLIs). It needs `claude`, `codex` and `opencode` on PATH. The OpenCode
checks default to the 2.5.1 pin.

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

`opencode-providers.mjs` uses real runtime detection in Settings and the
launcher. Separate profiles exercise a local plugin with a stored synthetic
key, a keyed config provider with a display name distinct from its ID, and a
keyless config provider. The keyed provider has 12 models, including one
selected by typing part of its display name. Each profile completes a first
turn and a follow-up with the selected model ID recorded by the loopback stub.
The plugin case verifies live text before releasing the stub response, then
ends and resumes the run and checks that the next request retains its history.
Separate free-only and failed-server profiles verify both Settings states.

For a targeted replay, run `make build` and install the smoke npm dependencies.
Put a private npm installation of `@opencode/cli@2.5.1` first on PATH and run
`qa/smoke/offline.sh node qa/smoke/opencode-providers.mjs` from the repo root.
To qualify a different OpenCode 2 release, set `LUNAR_QA_OPENCODE_VERSION` to its
exact version and put that private binary first on PATH. The Go OpenCode
integration tests and the provider browser journey both check the selected
version. For a discovery-only replay, `LUNAR_OPENCODE_DISCOVERY_VERSION` can
select a version independently. Run these OpenCode checks under the same
loopback restriction:

```sh
qa/smoke/offline.sh go test -count=1 -tags integration -run Integration ./internal/opencode
qa/smoke/offline.sh node qa/smoke/runtimes.mjs --only opencode
qa/smoke/offline.sh node qa/smoke/opencode-providers.mjs
qa/smoke/offline.sh node qa/smoke/opencode-providers.mjs latest-tools
```

The optional `latest-tools` case needs OpenCode 2.7.0 or a compatible later
release. It approves an `opencode_api` request from `execute` and checks that
a subagent turn returns to idle. Each check creates disposable HOME and XDG
profiles. Keep the host's installed OpenCode and its profile out of these runs.

The installed-CLI stages run under `offline.sh`,
which allows loopback only and refuses to run if outbound connections are not
blocked. The CLIs answer from their bundled catalogs. macOS uses
`sandbox-exec`. Linux needs `ip`, and either loopback as the only interface up or
permission to create a user and network namespace (`unshare`). `npm install`, Go module
downloads and `onboarding.mjs` (fixture CLIs only) run outside it.

## Notifications

`notifications.mjs` drives Settings > Notifications and
what it notifies about in the packaged binary, with a stubbed `Notification`, live
runs answered by the script and a page that only claims to be hidden. A real
notification is a manual check. It also loads the page with the Mac app's
`platform.js` and stubbed `/api/desktop/notifications` routes, to check that the
app's page asks macOS through the app, stores the switches in the profile, shows no
browser notification and opens what a click on the app's notification names.

## Folders

`folders.mjs` drives Settings > Targets in the
packaged binary with a scripted `osascript` standing in for the macOS chooser.

The real dialog is a manual check on macOS. Run
`tools/build.sh --launch -data /tmp/lunar-demo -addr 127.0.0.1:0`, open
Settings > Targets and confirm that:

1. The chooser appears within about a second of clicking "Add folder…".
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

The smoke scripts for past conversations are `history.mjs` (a card's conversation list, run links,
Back, refusal of another card's run), `resume.mjs` (Change agent, the
continuation picker, Play, restart) and `resume-actions.mjs` (empty and one-run
Draft cards, Change agent revealed beside Resume by hover, keyboard focus and
touch, Resume pressed twice for a session that is gone, and two tabs playing
continuations of different ancestors at once). They use `bin/lunar-fixture`
and seeded runs; none can fork a provider session, so a Resume that succeeds is
covered by the Go tests of `internal/launch` and the adapters.

`recovery.mjs` uses a temporary data root and HOME under `/tmp`. It restarts
`bin/lunar-fixture` with tmux alive, stops the fixture's private tmux server during
downtime and again while a transcript is open, and checks that a failed browser
poll leaves live rows alone. It exercises both End controls, preserved history,
and recovery from the exact source after a failed replacement. Two tabs send
real recovery requests, with one replacement using the source's saved settings.
The script checks the fallback notice at the transcript boundary after reload
and in history, then uses the fixture turn log to count delivered turns.
After `make smoke-setup`, run it with `node qa/smoke/recovery.mjs`.

The browser journey exercises automatic transcript fallback. In
`internal/launch`, `TestRecoverInterrupted/native` and `TestNativeContinuation`
exercise native success with a fake forking adapter. `TestRecoverInterrupted`
and `TestHandoffKeepsContextUntilAcknowledged` check first-send context. The
fixture turn log records the prompt only. These checks need no provider account.

`bug-report.mjs` drives the Report bug dialog on
`bin/lunar-fixture` with no folder registered: its keys and focus, the card and
run it makes, the first message showing only the report while the recorded turn
has Lunar's instructions too, a scripted title that replaces the first one
without a reload, and failed, lost and refused launches, each ending in one card
and one live run. A model ID too long for the launch request is refused before a
card is made. Unsent text is checked to outlast closing the dialog, a reload and a
refused report, and to be gone once the report has a card.

`conversation.mjs` needs `go` and `tmux`: it seeds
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
read. Some edge cases of the controls alone use seeded events. Full decisions
also checks Codex async calls with multiple questions, multiline and text-only
answers, two open calls and a follow-up, turn-end and terminal Skip, duplicate
submit through page reload and Lunar restart, and an approval appearing between
keys. These checks read both the terminal input log and the rollout envelopes.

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

`make smoke` runs them this way unless `SMOKE_EXTRA` names them. Without an
argument each script runs in full, as in `make smoke-full`. Any other argument is
refused.
