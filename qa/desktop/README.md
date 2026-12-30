# Checks of the Mac app

## Unattended checks

`make qa-mac` runs the packaged, hidden WKWebView journey and its blocked-agent
and page-deadline failures. The journey uses a signed fixture-only accessory app
with a private bundle ID. AppKit guards arm before the app starts and an external
workspace observer runs from before launch through cleanup. Unexpected activation,
display, modal calls or missing observation fail the job. A build or preflight
failure stops that job without a visible retry.

```sh
node --test qa/desktop/*.test.mjs
make qa-mac
make qa-mac QA_MAC_JOB=run
make qa-mac QA_MAC_JOB=run-agent
make qa-mac QA_MAC_JOB=run-page
```

Use the Node tests first for runner or guard changes. The direct hidden entry is
`node qa/desktop/run.mjs`, with optional `--fail=agent` or `--fail=page`.
`node qa/desktop/hidden-probe.mjs` is a diagnostic for the underlying hidden
driver and observer. The normal run checks its idle sample, persistent settings
and localStorage, restart, and controlled missing-root startup failure using the
same build. Both normal launches use the same temporary home and its `.zprofile`.
With `TERM` set, the profile's directory is absent from the app's PATH. On restart
with `TERM` unset and `SHELL=/bin/zsh`, the profile's directory appears after
`LUNAR_TOOL_PATH` and before `/usr/bin`. Browser smoke and Go and web unit tests
stay unattended.

## Operator session

Agents and reviewers need explicit operator permission for the specific session
before starting a foreground fixture. That includes a release task. Arrange
the session separately, then run from the checkout:

```sh
npm ci --prefix qa/smoke --no-audit --no-fund
make qa-mac-interactive
make qa-mac-interactive QA_MAC_JOB=parity-hardened
make qa-mac-interactive QA_MAC_JOB=ssh-hardened
```

The regular foreground jobs are `agent`, `parity`, `profiles`, `transfers` and
`ssh`. The Make target also runs `agent-hidden`, `agent-interrupt`,
`profiles-timeout` and `profiles-interrupt`. Select one with
`make qa-mac-interactive QA_MAC_JOB=<job>`. The equivalent aggregate command is
`node qa/desktop/all.mjs --interactive --job=<job>`. Omit both the selector and
`--failures` from a direct aggregate invocation to run its regular jobs.
Leave the Mac’s keyboard and focus alone during the session.

Pass `--interactive` exactly once to a direct foreground entry point. It can
precede or follow its option, such as `--hardened`. Mode and option mismatches
exit 2. The flag applies to the invocation, including explicitly selected
aggregate children. The release evidence is the union of the quiet suite,
foreground suite, both hardened checks and the [manual checklist](MANUAL.md).
A quiet pass records only the hidden jobs.

The separate [authorized host checks](../remote/README.md#authorized-linux-host-readiness)
require an approved SSH destination. Their Mac variants also require an
operator session and `--interactive`. The local `ssh` and `ssh-hardened` jobs
use disposable Docker labs.

## Requirements

- What [tools/app.sh](../../docs/MACOS_APP.md#requirements) needs: a Mac with Apple
  silicon, Go, the Xcode command line tools and a Git checkout
- `tmux` and Node 20+. The transfer journey also uses
  `playwright-core` (`npm ci --prefix qa/smoke`) and a local Chromium or Chrome
  (set `CHROME_PATH` if needed). The app and CLI use fixture tools.
- The SSH journey in `make qa-mac-interactive` also needs a running Docker engine, the
  disposable [Debian lab image](../ssh/README.md) (built by the lab if missing),
  and a locally available `node:24-bookworm-slim` image for the lab architecture.
- You are logged in at the Mac's screen. A shell in tmux will do.

If one is missing, or on another system, it prints `qa/desktop: not run:` with the
reason and exits 2 before it makes anything. It exits 1 if a check failed, and 0
only if all passed.

## Hidden packaged WebKit journey

`run` checks the secure `wails://localhost/` origin, build version and commit,
private home and board catalog, fixture-only runtime discovery and absence of TCP
listeners. It checks the page's Web Locks and UUIDs, custom-scheme Unicode
POST/GET and PUT/DELETE, session and binding refusal, and page errors. It checks
the installed empty AppKit menu, hidden window and zero attached folder panels.
The idle sample asserts zero Overview polling and reports timer delay as a
measurement. The same bundle verifies Quit, settings and localStorage on restart,
and failure with no private root. The two injected runs use real fixture tmux
panes through the same hidden launch and observer paths.

## The agent journey

```sh
node qa/desktop/agent.mjs --interactive
```

The 35-second hidden interval gives App Nap an opportunity before delivery. The
job needs `/usr/bin/sandbox-exec` and uses a key window for close and restore. It covers, with the fixture agent in a real tmux pane:

- Without runtimes and tmux, what Settings, the launcher and Start say, and that no
  run is made
- With only `~/.local/bin` to find them in: the runtimes detected, the tmux used, the
  pane's `PATH`, `HOME` and folder (not in Git, with spaces in its path)
- A trust question answered, a follow-up queued while the agent is busy, Command-W,
  delivery once while hidden, and restoring by activation and by a second launch,
  with the same route, unsent text and run
- The command line refused on the app's data root, and it and a second app on roots
  of their own
- Quit with a message queued: the pane stays, nothing is delivered until the app is
  opened again, then once; history, End session and cleanup

What stands for what:

- "Finder" is `open`, so LaunchServices, with a `PATH` and `HOME` given by the run.
  It is not a double click in Finder, and the home is not yours.
- `/opt/homebrew/bin` and `/usr/local/bin` are always searched. To have tools missing,
  that one phase starts the executable directly under `sandbox-exec`, which hides
  tmux and the agent CLIs there. LaunchServices is not involved in it.
- Command-W is a key event the app posts to itself, not one from the keyboard.
  Activation is `open` on the running app, not a Dock click.
- Busy and idle are reports the script writes into the run, as the adapters would.
- The pane runs the app's own executable as the agent. Which installed CLI a shipped
  adapter would start is not covered.

To check that failures fail and clean up, both of these must exit 1:

```sh
node qa/desktop/agent.mjs --interactive --fail=hidden     # never idle: the delivery wait times out
node qa/desktop/agent.mjs --interactive --fail=interrupt  # SIGINT with the window hidden
```

## Parity with the browser

```sh
node qa/desktop/parity.mjs --interactive
```

With `--hardened`, it signs the fixture ad hoc with hardened runtime before
launch and also signs the replacement build. One seeded board feeds the
WebKit and AppKit checks:

- A synthetic WebKit `DataTransfer` moves a real card through the packaged
  page's handler and persists the change.
- AppKit routes typing, Backspace, Command-A and Shift-Return to the WebKit
  textarea, and Command-comma and Command-brackets through the menu.
- The native navigation delegate handles new windows, same-window links,
  frame origins and refused targets. The system opener recorder captures
  permitted web, mail and file opens.
- A real attached folder panel confirms Cancel and a selected path, and
  rejects a second concurrent picker request.
- Unsent text: New card text typed right before Quit is there after it, cleared
  text stays gone, a launcher prompt and folder are kept, a conversation's unsent
  text lasts only until Quit
- Quit with text too long to keep: the app's alert says so, Cancel keeps the app
  and the text, and the next Quit saves the shortened text
- A signed-out Claude fixture hands its URL to the opener, then cancels.
- Notifications: both switches, asked once, kept; with the window hidden by
  Command-W one "Needs your input" and one "Agent finished", each once and for its
  card; a click shows the window on that conversation; nothing while in front
- The app replaced by a new build that reports another version, as an update does:
  the board, unsent text and switches are still there

What stands for what, beyond the list under [the agent journey](#the-agent-journey):

- Key presses are events the app posts to itself: they take the way of real ones
  through the menu, the window and WebKit, but no keyboard, input method or other
  app is involved. A click outside a modal and the drags are DOM events made by
  a script: WebKit's `DataTransfer`, not the system's drag session.
- The app's build for this script has two stand-ins, added by `-overlay` like the
  driver: `/usr/bin/open` for linked files is a recorder, so nothing opens in your
  apps, and the system's notification center is a recorder that answers "allow"
  without asking you and shows nothing. Whether Lunar is in front, which decides
  whether to notify, is still asked of AppKit. A notification click is the call
  that the system's click makes, not a click on a banner. Delivered entries carry
  the profile (`profile`, `subtitle`, and `id` as `<profile>:<run>`); pass the
  entry's `profile` to `notificationClick` as the system would, or leave it out
  for a payload of an earlier build. See docs/MACOS_APP.md, Notifications of
  every profile.
- Web and mail addresses go to the fake `open` on the run's search path, in every
  journey here. No page leaves the Mac.
- The quit alert is answered as a click on its button would be.
- Requests and status reports on runs are written by `qa/smoke/seed`, as the
  adapters would; seeded runs take no answer.
- The update is a rebuild of the fixture app from this checkout, unsigned, not a
  signed release replacing another.

## Several profiles

```sh
node qa/desktop/profiles.mjs --interactive
```

The journey uses a key window and builds the fixture app with the doubles of
`parity.mjs`, and starts from a board that a `-tags fixture` command line build
made on the data root, with a project, a card and an ended run. It covers:

- The upgrade: that board is `Default`, with its history
- The profile badge and new board after a real switch and reload. Chromium’s
  Mac-profile doubles cover form validation, ordering, focus and keyboard
  navigation.
- A real tmux agent on each of two boards, each on its board's own server
- A third profile imported from a copy of the old folder, so with the same card
  and run IDs: its own drafts and switches, and a notification click opens the
  profile it names; one naming a gone profile or none opens nothing
- Unsent text across switches; a switch refused with a dialog open or a failed
  save, held back by a save under way; writes with the old page's binding refused
  (409 `stale_profile`), also after switching back
- From a conversation to another board and Back; the queued message of the board
  not shown delivered once; only the board shown, in front, not notifying; each
  board's own switches with the window hidden; a click that switches to the run
- The last selection after Quit, a click as the app starts, a second launch, and
  Quit with a message queued on both boards, delivered once each after reopening
- No TCP listener; the command line's page and server have nothing of profiles
  (the browser's controls are checked by `qa/smoke/profiles.mjs`)

The import and the clicks stand in for the person: the panel's answer is replaced,
and a click is the call the system's click makes, here also used for a cold start
once the app's window exists. Saves are made to fail or wait by wrapping the
page's `fetch`. Two live runs with the same ID cannot be had by copying (an import
refuses live runs); `cmd/lunar/profile_notify_test.go` covers their identifiers.
Exporting, importing as such and deletion are not covered here.

To check that failures fail and clean up, with both agents live and the window
hidden, both of these must exit 1. Each prints an `injected --fail=…` line only if
the setup before it passed and the failure was the one asked for; `all.mjs`
rejects a run without it:

```sh
node qa/desktop/profiles.mjs --interactive --fail=timeout     # a wait that never ends
node qa/desktop/profiles.mjs --interactive --fail=interrupt   # SIGINT
```

## Profile transfers and deletion

```sh
npm ci --prefix qa/smoke
node qa/desktop/transfers.mjs --interactive
```

The journey starts the production CLI with the checkout's
`tools/build.sh --launch -addr 127.0.0.1:0` from an independent board directory
under `/tmp`. Settings imports that stopped board and checks its project, card,
ended history, permission mode and available registered folder. An active export
carries the latest launcher draft and the second registered local folder, so
falling back to the first folder would fail the round trip. The journey checks
that Export opens its native chooser after the launcher edit. Its exact file
inventory is checked before the script launches it again. Chromium edits the
export as a single board, and Settings reimports it with the browser edit,
desktop draft and selected folder. The saved SSH alias requires fresh consent.
The original CLI board, desktop profile and exported copy are checked for
independent edits.

The Go transfer and deletion tests cover duplicate names, corrupt sources,
running CLI and live agents, unsafe destinations, stale selection, cancellation,
copy failure, and inactive Default deletion across restart. The traceability
matrix names the exact owners. The packaged journey retains the native picker
and the live page’s draft and folder selection through the CLI round trip.

The driver answers the app's native folder panel. Real chooser interaction,
macOS protected-path permissions and their persistence across launches are
pending human checks in [M10](MANUAL.md). Agents are fixture tmux panes. The
browser and folder-based CLI each receive a disposable environment, and cleanup
checks the CLI and board sockets as well as the app and its files.

## How it works

Both the `fixture` and `fixture-hidden` variants of `tools/app.sh` use a file added by Go’s
`-overlay`: [`testdata/driver.go`](testdata/driver.go). It connects to a Unix socket
in a private directory. The hidden driver accepts named page probes and a narrow
list of custom-scheme API requests. Native input, dialogs, arbitrary evaluation
and LaunchServices reopen are gated to the interactive driver.

`parity.mjs` and `profiles.mjs` build their app with two more files and two changed lines, made the
same way from [`testdata/qa_open.go`](testdata/qa_open.go) and
[`testdata/qa_notify.go`](testdata/qa_notify.go); the harness refuses to build if
the lines they change are gone. They act only when the run sets
`LUNAR_QA_SYSTEM_OPEN` and `LUNAR_QA_NOTIFY`.

Interactive jobs use LaunchServices with a fixture-provided `PATH`, `HOME` and
tool path. Hidden jobs execute the uniquely identified bundle binary directly
from the private run directory.

Each run has a bundle identifier, home, data root, WebKit storage and tmux socket
of its own. The aggregate runs jobs serially. Fake `claude`, `codex`, `opencode`,
`osascript` and `open` come first on the search path: no provider is contacted, no
script reaches macOS and no address leaves the app. "Add folder…" opens the app's native panel, which the driver
answers with the run's folder. `harness.mjs` has all of this, for further scripts
to use.

## Requests from a script: the binding

Every request the page makes carries `X-Lunar-Binding`, and the app refuses a
`/api/*` call or write without it ([docs/MACOS_APP.md](../../docs/MACOS_APP.md#page-bindings-and-the-profiles-api)).
So a check's request goes through the harness, never a bare `fetch`:

- `app.request(method, path, { body, headers })` sends the binding of the page now
  shown (the `lunar-binding` meta of its head, `app.binding()`). It never renews a
  session or retries: a refusal comes back as it is, so nothing is replayed on
  another board.
- `{ binding: null }` sends none, `{ binding: "<text>" }` sends that one. Use them
  for the refusal probes, next to a request with the page's own binding that
  succeeds, so a probe cannot pass for another reason.
- To show a card's conversation use `app.openConversation(card)`. Setting
  `location.hash` does not work in the app: it takes an unstamped conversation
  address for another board's and shows the Overview.
- A script that must call `fetch` inside `app.evaluate` reads the meta itself, as
  `parity.mjs` does for `/api/folders/pick`.
- A genuinely stale binding (409 `stale_profile`, after a board switch or A, B, A)
  needs a switch, which `profiles.mjs` does. `agent.mjs` checks the binding
  from before a restart (403 `binding_invalid`).

## Failures and cleanup

Every wait has a limit, and each journey one of 8 minutes, `parity.mjs` 10 and
`ssh.mjs` 12. Unexpected failures print sanitized diagnostics from the page
and the app. Run the two hidden failures with `make qa-mac`. Run the other
four with `make qa-mac-interactive` in a separately agreed operator session.
The table gives options for direct runs.

| Script and option | Prerequisite | Exact error |
| --- | --- | --- |
| `run.mjs --fail=agent` | The packaged fixture pane reaches the scripted blocked screen and stays live without receiving its kickoff. | `waited 15000 ms for the agent to get the prompt` |
| `run.mjs --fail=page` | The fixture pane receives its kickoff and WKWebView starts the deadline probe. | `the script did not finish in time` (the driver's 3 s evaluation deadline) |
| `agent.mjs --interactive --fail=hidden` | AppKit reports a hidden window. The live pane has received its kickoff and stays busy with a follow-up queued. | `waited 15000 ms for delivery while hidden` |
| `agent.mjs --interactive --fail=interrupt` | The same live pane, busy queue and hidden AppKit window are established before SIGINT. | `interrupted by SIGINT` |
| `profiles.mjs --interactive --fail=timeout` | Two seeded profiles have a live packaged pane and a delivered kickoff each, on separate tmux servers. AppKit reports the window hidden before and after the wait. | `waited 3000 ms for something that never comes (--fail=timeout)` |
| `profiles.mjs --interactive --fail=interrupt` | Both independent panes are live and AppKit reports the window hidden before SIGINT. | `interrupted by SIGINT` |

Each probe uses one fixture app build and initial launch, with an offline seed
and bound API requests for setup. The agent probes skip the 35-second observation
reserved for the success journey. The profile probes skip the legacy CLI build
and upgrade, profile creation form and native folder sheets.

Each must exit 1, report exactly one failed journey check with the exact error,
and print the standalone `injected --fail=…` line. The profile markers end in
`, with two live agents and the window hidden`. The aggregate also requires
successful cleanup checks for the processes, tmux servers and sockets, and files.
A refusal, extra failed check, or forced kill makes the aggregate fail.

Each run uses two directories of its own, `$TMPDIR/lunar desktop-*`
(`/tmp/lunar desktop-*` for the transfer journey)
(the app, home, fake tools, the data root `data`, the board catalog `data.catalog`
beside it, the root of the second app and its `.catalog`, the CLI's second root,
WebKit's storage in `data/webkit`) and `/tmp/lunar-desktop-*` (driver socket, build
overlays), plus the run's tmux servers, one for each board (`desktop.roots()`:
the data root, every folder of the catalog's `profiles`, and the tracked CLI
roots). Each run reports whether cleanup removed its processes and files on
success, on a timeout and when interrupted.

The cleanup also runs after Ctrl-C, SIGTERM and SIGHUP. It touches only processes
that carry the run's unique directory name, the tmux servers at the sockets of the run's boards,
and files under the run's directories and bundle identifier.

- After SIGKILL nothing can clean up. The app then quits by itself, but the
  directories `lunar desktop-*` in `$TMPDIR` and `/tmp/lunar-desktop-*` stay, and so
  does the tmux server if an agent was running.
- macOS makes three directories per run,
  `$TMPDIR/com.apple.WebKit.*+io.github.apogeedev.lunar.fixture.qa-*`, that System
  Integrity Protection lets nobody delete. They are left empty, and the last lines
  of the output count them.

## Packaged SSH journey

In a separately agreed operator session:

```sh
node qa/desktop/ssh.mjs --interactive
node qa/desktop/ssh.mjs --interactive --hardened
```

The fixture uses LaunchServices, WKWebView, the native folder panel and
Command-W. It checks both production Linux relay payloads in the signed bundle
and compares the deployed binary's digest in a private loopback-published
OpenSSH container. The SSH wrapper selects the lab's pinned config and records
connection starts. A fixture CLI supplies the sign-in exchange and agent turns.
The driver supplies chooser answers, and recorders handle system URL opens and
Notification Center. The [manual checklist](MANUAL.md) covers the system and
provider steps.

The two profiles share an alias and card ID. A cold import requires fresh
authorization. Idle startup, import, launcher and Targets keep the connection
log unchanged until an explicit **Check again** restores the non-default model.
The source and copy retain independent selections and drafts. A real queue
crosses the relay while Command-W hides the window, and the notification
callback routes to the source profile. A real partition raises an orphan cleanup
warning and explicit abandonment leaves the sibling pane intact. Teardown
checks owned processes, board sockets, containers, networks and files.
Use `make smoke SMOKE_EXTRA=remote-add,ssh-journey` for browser UI and
`make ssh-journey` or `make ssh-providers` for the broader real transport matrix.

## Measuring suite costs

The aggregate reports wall time per job and total. Each job records bundle, CLI
and seed build attempts, app launches and relaunches, and cleanup time.
Bundle setup includes compiling the observer in hidden mode. Cleanup includes
the lazy tmux teardown helper build. Hidden jobs report whether the workspace
observer completed and how many native launches were verified.

The following source counts compare regular jobs against
`24bc7a0ad6a501ce9393210f34116c5d434ec01e`. They count packaged launches and
second-instance attempts, including the new controlled startup failure.

| Job | Baseline starts | Current starts | Current mode |
| --- | ---: | ---: | --- |
| run | 2 | 3 | Hidden |
| agent | 5 | 5 | Interactive |
| parity | 5 | 3 | Interactive |
| profiles | 5 | 3 | Interactive |
| transfers | 2 | 1 | Interactive |
| ssh | 6 | 4 | Interactive |
| Total | 25 | 19 | 16 interactive, 3 hidden |

The success-path count excludes the six injected jobs and the two hardened
variants. Two injections move the 15 s blocked-agent and 3 s page deadlines
off the foreground path. Transfers removed two CLI build/launch calls and
sixteen chooser opens. SSH removed one separate CLI and Chromium launch and
keeps one lab per run. Agent success keeps the 35 s quiet and 5 s closed
observations and removes two 5 s settling sleeps by waiting for durable receipts.
The hidden success run reuses one build for its restart and missing-root
failure. The injections retain private builds, roots and bundle IDs. Hardened
and replacement builds retain their own signing and identity requirements.

Record actual elapsed time and build/launch counts with the test result.
Foreground and full desktop savings need measurements from a separately agreed
operator session. The source counts provide no wall-time estimate. Report the
Go and browser times separately when measuring coverage moved to those layers.
The [integration audit](AUDIT.md) records observed hidden timings, coverage
gaps and the operator run sheet for the paired measurements.
