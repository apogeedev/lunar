# Building the Mac app

```sh
make app          # bin/Lunar.app
```

This runs `tools/app.sh`, which works from any directory and takes the options
below. Nothing else needs it: `make build`, `make test` and `make smoke` build the
command, on macOS and Linux alike.

`bin/Lunar.app` opens the user's real board, in
`~/Library/Application Support/Lunar/profiles/default`. For checks and
development, build one of the other variants.

## Requirements

- A Mac with Apple silicon
- Go, as in the [README](../README.md#requirements)
- The Xcode command line tools (`xcode-select --install`). Neither Xcode nor the
  Wails CLI nor an Apple account is needed.
- A Git checkout, so that Go can record the commit that the sidebar shows

The first build downloads Go modules.

## Variants

| `--variant` | Name, and file in `bin/` | Bundle identifier | Go build tags |
| --- | --- | --- | --- |
| `app` (default) | Lunar | `io.github.apogeedev.lunar` | `desktop,production` |
| `dev` | Lunar Dev | `io.github.apogeedev.lunar.dev` | `desktop,liveweb` |
| `fixture` | Lunar Fixture | `io.github.apogeedev.lunar.fixture` | `desktop,production,fixture` |

The `dev` app reads its page from the checkout that built it and does not start
without it; `make dev-mac` builds and runs it, as
[DEVELOPMENT.md](DEVELOPMENT.md) describes.

`-o <path>.app` puts the app elsewhere, in a directory that exists. An app that
the script made is replaced there; anything else is left alone, and the build
fails. `--id-suffix <suffix>` adds `.<suffix>` to the identifier of a `dev` or
`fixture` app, so that copies from several checkouts or test runs do not share
one.

Every option can be combined with Go's own `GOFLAGS`, for example
`GOFLAGS=-overlay=<file>` to replace an embedded file in a test build.

### A disposable app for checks

```sh
work=$(mktemp -d)          # for the app
root=$(mktemp -d)          # for its data; must be in the temporary directory
tools/app.sh --variant fixture --id-suffix check1 -o "$work/Lunar Check.app"
open -n --env LUNAR_DESKTOP_ROOT="$root" --stderr "$work/errors" "$work/Lunar Check.app"
```

Use a new root for each run. Without `LUNAR_DESKTOP_ROOT` the app shows an error
and quits. To stop it, quit it or send it SIGTERM, and wait for the process to end
before removing the root.

The fixture's board, named Default, is `$root` itself, where the checks look for
its databases, `fixture-runs/` and tmux socket. Everything else the fixture keeps
is in its sandbox, outside that board: the board catalog and any further board in
the sibling `$root.catalog`, and the window's storage in `$root/webkit`. Remove
`$root.catalog` together with `$root` when a run is done.

## Boards in one process

The app supervises every board of its catalog at once, however many, in one
process with one window. At launch it opens each one, the inactive ones too: a
board has its own profile lock (`profile.AcquireDesktop`), stores, agent control
loop, summary and title workers and notification observer, and shares nothing
mutable with the others. The window shows the selected board, which is the last
selection or else the oldest. A selection only changes the window: no agent stops
and no queued message waits because of it.

The pieces, all in `cmd/lunar`:

- `coordinator` (`coordinator.go`) owns the boards and knows nothing of AppKit.
  `Start`, `Add`, `Open`/`Retry`, `Select` are serialized. `Status` says what each
  board is doing and why one failed. A board that is busy (another Lunar has its
  folder) is tried again every few seconds; a damaged or missing one waits for
  `Retry`, and a missing folder is never recreated. If no board runs, the window
  shows a plain page with the reasons. Startup errors are also written to stderr.
- `serviceFactory` and `appFactory` (`boards.go`) open one board: its lock and an
  `application`. The options of the factory are per board, which is where the
  notification adapter goes (`applicationOptions.Mac.Notifier`; `main_desktop.go`
  passes the system's, delivering for the board in view only until notifications
  say which board they are about).
- `Acquire` leases a board for one operation; every request holds one. `Quiesce`
  (or `Lease.Quiesce`, for an operation that holds a lease, so it never waits for
  itself) refuses new leases, waits for the held ones and returns a `Maintenance`
  with the board still open and locked. `Resume` re-admits requests. `Retire`
  stops the board, runs a function on its folder with the lock still held, then
  releases the lock and forgets the board; if the function fails the board is
  opened again. This is where export and removal go.
- Quit calls `Cancel` (dialogs and sign-ins), then `Stop`, once: it gives requests
  a short grace, lets a `Retire` in progress finish, stops every board in parallel
  and releases the locks. Agents stay in tmux. The folder chooser is the app's one.
- The single-instance key is `desktop.InstanceID` of the catalog directory
  (`Lunar`, `Lunar Dev`, or the fixture's `$root.catalog`): it does not depend on
  any board. Opening the app again shows the window of the running one. A build of
  an earlier version, which keyed the instance on the board's folder, is still
  refused through the board's lock, which shows as a busy board until it quits.
- Work that costs a lot is bounded for the whole process: boards open three at a
  time, and at most two runtime probes run at once. Runtime updates were already
  serialized per runtime process-wide. Sign-in flows belong to a board, but the
  CLIs' accounts are the person's, so a flow on one board is a flow on the account.

## What is in the app

- `Contents/MacOS/Lunar`, with the web page embedded, except in `dev`. It uses only libraries that
  macOS includes. `tmux` and the agent CLIs are not bundled.
- `Contents/Info.plist`. The version comes from `cmd/lunar/version.go`.
- `Contents/Resources`: the icon, Lunar's license, and `ThirdPartyNotices.txt`
  with the license files of Go and of every module in the executable.

`tools/macos/Lunar.icns` is made from `Lunar.svg` beside it, a redrawing of
`cmd/lunar/web/favicon.ico`. After changing the drawing, run `tools/macos/icon.sh`
and commit both.

Each build starts from an empty directory and replaces the previous app only once
the new one has passed these checks: property list, architecture, deployment
target, libraries and signature. To repeat them by hand:

```sh
plutil -lint bin/Lunar.app/Contents/Info.plist
lipo -archs bin/Lunar.app/Contents/MacOS/Lunar
vtool -show-build bin/Lunar.app/Contents/MacOS/Lunar    # minos, sdk
codesign --verify --strict --deep --verbose=2 bin/Lunar.app
go version -m bin/Lunar.app/Contents/MacOS/Lunar        # tags, commit, modules
```

## Limits

- The deployment target is macOS 13.0, the oldest that Go 1.27 supports. The app
  has been run only on macOS 27.2 with Apple silicon, built with the 27.2 SDK, so
  older versions are untested.
- There is no Intel or universal build.
- The linker warns about duplicate `-lobjc` libraries, which is harmless. A warning
  that an object file "was built for newer 'macOS' version" is not, and means that
  the deployment target is no longer the same everywhere.
- The app is signed ad hoc, for the Mac that built it. A copy downloaded on
  another Mac is blocked by Gatekeeper; [MACOS_RELEASE.md](MACOS_RELEASE.md) is
  how to make one that is not. An ad hoc signature changes with the
  executable, so macOS may ask again for permissions after a rebuild, even though
  the identifier stays the same.
- The identifier is permanent. macOS files permissions, notification settings and
  WebKit's storage under it, so changing it loses them. The board, unsent text and
  remembered choices are in the data root and are not affected.
