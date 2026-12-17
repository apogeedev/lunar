# Checks of the Mac app

Drives the packaged app, in its own window and WebKit, against a temporary data
root. The browser checks in [`qa/smoke`](../smoke/README.md) stay the reference for
how the board behaves; these check what only the bundle can show. From anywhere:

```sh
node qa/desktop/run.mjs
```

It is not part of `make smoke`. It builds its own app, which takes a few seconds
once Go's build cache is warm, and runs for about 10 seconds more. An app window
opens twice, behind the others. Leave it alone until it closes.

## Requirements

- What [tools/app.sh](../../docs/MACOS_APP.md#requirements) needs: a Mac with Apple
  silicon, Go, the Xcode command line tools and a Git checkout
- `tmux` and Node 20+. No npm packages, agent CLIs or sign-ins.
- You are logged in at the Mac's screen. A shell in tmux will do.

If one is missing, or on another system, it prints `qa/desktop: not run:` with the
reason and exits 2 before it makes anything. It exits 1 if a check failed, and 0
only if all passed.

## What it checks

- Overview renders at `wails://localhost/`, with the version and commit built
- A project and a card, made with the page's own controls, read back
- PUT (the permission mode) and DELETE (archiving a project), and refusals of both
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
node qa/desktop/agent.mjs
```

It takes a little over a minute, 35 seconds of it with the window hidden. It needs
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
node qa/desktop/agent.mjs --fail=hidden     # never idle: the delivery wait times out
node qa/desktop/agent.mjs --fail=interrupt  # SIGINT with the window hidden
```

## How it works

The app is the `fixture` variant of `tools/app.sh` with one file added by Go's
`-overlay`: [`testdata/driver.go`](testdata/driver.go). It connects to a Unix socket
in a private directory and runs scripts in the page for `run.mjs`. No other build
contains it, and Lunar itself has no such entry. The page is the one that ships.

`open` starts the app, so LaunchServices does, but with a `PATH`, `HOME` and tool
path given by the run. Finder gives an app none of these.

Each run has a bundle identifier, home, data root, WebKit storage and tmux socket
of its own, so several can run at once. Fake `claude`, `codex`, `opencode` and
`osascript` come first on the search path: no provider is contacted and no script
reaches macOS. "Add folder…" opens the app's native panel, which the driver
answers with the run's folder. `harness.mjs` has all of this, for further scripts
to use.

## Failures and cleanup

Every wait has a limit, and the whole journey one of 8 minutes. A failure prints
what the page showed, its errors and the app's output, without the run's paths, the
home directory, the user name or tokens. Two failures can be asked for, to check
this. Both must exit 1, with the cleanup passing:

```sh
node qa/desktop/run.mjs --fail=agent   # the scripted agent never takes the prompt
node qa/desktop/run.mjs --fail=page    # a script in the page never ends
```

The cleanup also runs after Ctrl-C, SIGTERM and SIGHUP. It touches only processes
that carry the run's unique directory name, the tmux server at the run's own socket,
and files under the run's directories and bundle identifier. A process that had to
be killed is a failed check.

- After SIGKILL nothing can clean up. The app then quits by itself, but the
  directories `lunar desktop-*` in `$TMPDIR` and `/tmp/lunar-desktop-*` stay, and so
  does the tmux server if an agent was running.
- macOS makes three directories per run,
  `$TMPDIR/com.apple.WebKit.*+io.github.apogeedev.lunar.fixture.qa-*`, that System
  Integrity Protection lets nobody delete. They are left empty, and the last lines
  of the output count them.
