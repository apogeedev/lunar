# Checks of the Mac app

The desktop journeys drive the packaged Mac app in its own window and WebKit
against temporary data roots. They can display windows and take focus, including
when launched with `open -g`.

`make qa-mac` currently reports that background Mac QA is unavailable. The Node
runner exits 2 and Make returns a nonzero result before any fixture setup.
Unavailability provides no native test evidence. For unattended verification,
run the relevant headless checks and the launch gate tests:

```sh
node --test qa/desktop/mode.test.mjs
```

Dispatch, review, retry, a detected Mac, a TTY, and a release task alone never
authorize foreground checks. Agents and reviewers should record native checks
that require a separately agreed operator session as pending in the card.

## Operator session

When an operator explicitly chooses to run foreground release checks, use the
following commands from the checkout:

```sh
npm ci --prefix qa/smoke
make qa-mac-interactive
node qa/desktop/parity.mjs --interactive --hardened
```

The Make target runs `run.mjs`, `agent.mjs`, `parity.mjs`, `profiles.mjs`,
`transfers.mjs` and `ssh.mjs`, then six injected failures. The summary reports
each run's exit status, checks and elapsed time. To run just the six regular
journeys, use `node qa/desktop/all.mjs --interactive`. Leave the Mac's keyboard
and focus alone during the run. The [manual checklist](MANUAL.md) covers
operator checks outside the automated journeys.

Use the exact standalone `--interactive` flag once on any direct foreground
invocation. It can go before or after the script's existing option, such as
`--hardened` or `--fail=page`. The aggregate forwards it to each selected child.
The flag applies only to that invocation, with no environment equivalent.
Unknown options and conflicting modes exit 2.

For an independently authorized remote readiness check that includes the Mac
fixture, use `node qa/remote/host-readiness.mjs --mac --interactive` or
`node qa/remote/host-readiness.mjs --installed --interactive`, with the
prerequisites in the [remote QA guide](../remote/README.md). Browser-only
readiness uses neither flag.

A single journey can be run with `node qa/desktop/run.mjs --interactive`. The
older documentation estimates a warm build at a few seconds and this journey
at roughly 10 seconds more. The browser-only `make smoke` and `make smoke-full`
have no packaged-app dependency.

## Requirements

- What [tools/app.sh](../../docs/MACOS_APP.md#requirements) needs: a Mac with Apple
  silicon, Go, the Xcode command line tools and a Git checkout
- `tmux` and Node 20+. The transfer and SSH journeys in `make qa-mac-interactive` also use
  `playwright-core` (`npm ci --prefix qa/smoke`) and a local Chromium or Chrome
  (set `CHROME_PATH` if needed). The app and CLI use fixture tools.
- The SSH journey in `make qa-mac-interactive` also needs a running Docker engine, the
  disposable [Debian lab image](../ssh/README.md) (built by the lab if missing),
  and a locally available `node:24-bookworm-slim` image for the lab architecture.
- You are logged in at the Mac's screen. A shell in tmux will do.

If one is missing, or on another system, it prints `qa/desktop: not run:` with the
reason and exits 2 before it makes anything. It exits 1 if a check failed, and 0
only if all passed.

## What it checks

- Overview renders at `wails://localhost/`, with the version and commit built
- A project and a card, made with the page's own controls, read back
- PUT (the permission mode) and DELETE (archiving a project), and refusals of both
- The profile binding: a request without it, with an altered or made-up one, or
  with that of a page from before a restart is refused (403 `binding_required` or
  `binding_invalid`) and changes nothing, a session token does not stand in for it,
  and the page's own is accepted
- The session token: refused without it, and a conversation started and ended
  through the page. The agent is the app's own executable in its other role, in a
  pane of the run's own tmux server, and gets the prompt unchanged.
- `crypto.randomUUID` and Web Locks in this origin
- Quit, then the board, setting, run and `localStorage` after opening the app again
- The app listens on no TCP port, before, during and after the agent's run

Clicks and typing are events made by a script, not the system's. It does not test
the mouse, the keyboard, menus, focus or what the window looks like. Nor do they
test browsing in the folder panel or pressing its button: a panel cannot be driven
from inside the app, so the driver replaces its answer.

## The agent journey

```sh
node qa/desktop/agent.mjs --interactive
```

Estimated at a little over a minute, with a 35-second hidden wait. It needs
`/usr/bin/sandbox-exec` besides the requirements above. Unlike `run.mjs`, **it brings
its window to the front** to close and restore it; do not type or switch apps while
it runs. It covers, with the fixture agent in a real tmux pane:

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

Estimated at 75 seconds. It brings its window to the front and types into it: do not type
or switch apps while it runs. With `--hardened` it signs its app ad hoc with the
hardened runtime first, as [docs/MACOS_RELEASE.md](../../docs/MACOS_RELEASE.md#checking-the-hardened-runtime)
asks after changes to native code. It goes through what `make smoke-full` checks in a
browser, in the app's WebKit, and what the app adds:

- Projects typed in and entered, Escape to cancel; a card dragged to another lane
  and column; a project dragged by its handle, then moved with ↓ and ↑; a lane
  collapsed and expanded
- Card details: Markdown (heading, list, code, a web link, a file link), closed by
  Escape, × and a click outside
- Editing: typing, Backspace, Command-A, Shift-Return
- The menus: Command-, for Settings, Command-[ and Command-] for Back and Forward,
  also from a run's history entry back to its card
- Links: web and mail links that open a window go to `open`; a link in the same
  window, credentials, other mail fields, `file:`, other schemes, `window.open`,
  `location.href`, a frame from elsewhere and a link in a frame open nothing, and
  the page stays
- The folder panel: one at a time (`picker_busy`), Cancel adds nothing, a chosen
  folder is registered
- Linked files: a document in its app, a script in the editor (`-t`), other files
  and folders in Finder (`-R`); a symlink or `..` out of the folder, a missing file,
  a relative path without a run and a missing or stale session are refused
- Launcher and conversation: Return sends, Shift-Return adds a line, a follow-up
  from the composer, End session, the run's history entry and its link
- Unsent text: New card text typed right before Quit is there after it, cleared
  text stays gone, a launcher prompt and folder are kept, a conversation's unsent
  text lasts only until Quit
- Quit with text too long to keep: the app's alert says so, Cancel keeps the app
  and the text, and the next Quit saves the shortened text
- A selection request on a run: its choices, and an answer that nobody takes kept
  in view as a failure
- Sign-in: a signed-out fixture CLI, Open sign-in handing its page to `open`, the
  code, Ready
- Notifications: both switches, asked once, kept; with the window hidden by
  Command-W one "Needs your input" and one "Agent finished", each once and for its
  card; a click shows the window on that conversation; nothing while in front
- A second app on an unrelated data root shows none of it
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

Estimated at a minute and a half. It brings its window to the front and posts keys to it: do not
type or switch apps while it runs. It builds the fixture app with the doubles of
`parity.mjs`, and starts from a board that a `-tags fixture` command line build
made on the data root, with a project, a card and an ended run. It covers:

- The upgrade: that board is `Default`, with its history
- The header's badge (letter, colour, tooltip and label, far right), the menu
  (order, check, "Create new profile...") and the creation form, by keyboard:
  blank, duplicate and too long names, Escape, focus return, and the new board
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

Refusals cover duplicate names, empty and bdd-only folders, a running CLI, a
stopped CLI with a live fixture agent, corrupt SQLite, links in database paths,
managed path overlap through an alias, a changed source and a destination that
appears after preview. The journey checks cancellation feedback, no partial
profile or transfer directories, and preservation of the colliding output.
It checks deletion guards for the current board, including when it is the only
one, and for an inactive live board. It exports and deletes inactive Default,
cancelling deletion once, then relaunches and verifies the remaining profiles
and copies. After checking that deletion removed the legacy root, the journey
recreates an empty directory for the fixture app's WebKit home. Relaunch checks
that the directory has no board data and the catalog has no Default. The older
journey checks upgrade of an existing Default.

The driver answers the app's native folder panel. Real chooser interaction,
macOS protected-path permissions and their persistence across launches are
pending human checks in [M10](MANUAL.md). Agents are fixture tmux panes. The
browser and folder-based CLI each receive a disposable environment, and cleanup
checks the CLI and board sockets as well as the app and its files.

## How it works

The app is the `fixture` variant of `tools/app.sh` with one file added by Go's
`-overlay`: [`testdata/driver.go`](testdata/driver.go). It connects to a Unix socket
in a private directory and runs scripts in the page for `run.mjs`. No other build
contains it, and Lunar itself has no such entry. The page is the one that ships.

`parity.mjs` and `profiles.mjs` build their app with two more files and two changed lines, made the
same way from [`testdata/qa_open.go`](testdata/qa_open.go) and
[`testdata/qa_notify.go`](testdata/qa_notify.go); the harness refuses to build if
the lines they change are gone. They act only when the run sets
`LUNAR_QA_SYSTEM_OPEN` and `LUNAR_QA_NOTIFY`.

`open` starts the app, so LaunchServices does, but with a `PATH`, `HOME` and tool
path given by the run. Finder gives an app none of these.

Each run has a bundle identifier, home, data root, WebKit storage and tmux socket
of its own, so several can run at once. Fake `claude`, `codex`, `opencode`,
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
  needs a switch, which `profiles.mjs` does. In `run.mjs` "stale" is the binding of a page from before a restart (403
  `binding_invalid`, the signing secret being the process's).

## Failures and cleanup

Every wait has a limit, and each journey one of 8 minutes, `parity.mjs` 10 and
`ssh.mjs` 12. Unexpected failures print sanitized diagnostics from the page
and the app. In a separately agreed operator session, run the six failure
probes after the success journeys with `node qa/desktop/all.mjs --interactive --failures`,
or run one script directly with `--interactive` and its option below.

| Script and option | Prerequisite | Exact error |
| --- | --- | --- |
| `run.mjs --fail=agent` | The packaged fixture pane reaches the scripted blocked screen and stays live without receiving its kickoff. | `waited 15000 ms for the agent to get the prompt` |
| `run.mjs --fail=page` | The fixture pane receives its kickoff and WKWebView starts the deadline probe. | `the script did not finish in time` (the driver's 3 s evaluation deadline) |
| `agent.mjs --fail=hidden` | AppKit reports a hidden window. The live pane has received its kickoff and stays busy with a follow-up queued. | `waited 15000 ms for delivery while hidden` |
| `agent.mjs --fail=interrupt` | The same live pane, busy queue and hidden AppKit window are established before SIGINT. | `interrupted by SIGINT` |
| `profiles.mjs --fail=timeout` | Two seeded profiles have a live packaged pane and a delivered kickoff each, on separate tmux servers. AppKit reports the window hidden before and after the wait. | `waited 3000 ms for something that never comes (--fail=timeout)` |
| `profiles.mjs --fail=interrupt` | Both independent panes are live and AppKit reports the window hidden before SIGINT. | `interrupted by SIGINT` |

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

```sh
npm ci --prefix qa/smoke --no-audit --no-fund
node qa/desktop/ssh.mjs --interactive
node qa/desktop/ssh.mjs --interactive --hardened
```

The SSH journey also runs in `make qa-mac-interactive`. Leave the Mac's keyboard and window
focus alone while the journey is running.

The fixture app uses LaunchServices, WKWebView, the native folder panel and
Command-W. It ships the production relay binaries and uses OpenSSH to deploy to
a private loopback-published Linux container. The CLI leg opens a separate local
board in Chromium and uses the same disposable SSH host. The journey's SSH
wrapper selects only the lab's pinned config and records connection starts. A
fixture CLI supplies the sign-in code exchange and agent turns. The panel
selection, system URL opener, notification delivery and notification clicks use
the desktop fixture driver. The [manual checklist](MANUAL.md) covers the OS and
provider steps.

The two desktop profiles share an alias and a card ID. The test checks consent
and authority after import, independent supervisors and panes, missing and
signed-out tools, viewer contents, hidden queue delivery, notification routing,
cold transcript recovery, and the explicit abandonment required to delete a
profile with pending remote cleanup.

Normal Quit must finish without an alert. Cold restarts check the second
registered local folder, the remote target, and the unsent draft without
reselecting. The SSH connection log must stay unchanged during idle restore,
including when the restored launcher is open. After an explicit **Check again**,
the launcher must show the saved runtime and non-default model for that machine.
Switching profiles checks the copy's own local selection and draft. The parity
journey still exercises the deliberate save-error alert. Teardown stops the app
and CLI, removes the owned lab containers, and checks for leftover processes and
files.
