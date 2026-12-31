# Building the Mac app

```sh
make app          # bin/Lunar.app
open bin/Lunar.app
```

This runs `tools/app.sh`, which works from any directory and takes the options
below. Nothing else needs it: `make build`, `make test` and `make smoke` build the
command, on macOS and Linux alike.

`bin/Lunar.app` opens the user's real profiles under
`~/Library/Application Support/Lunar`: its catalog, the board named Default in
`profiles/default`, and any further profiles in `profiles/<id>`. On first launch
after an upgrade it adopts an existing `profiles/default` as Default without
copying it. For checks and development, build one of the other variants.

## Requirements

- A Mac with Apple silicon and macOS 13 or later
- Go, as listed under [build requirements](DEVELOPMENT.md#build-requirements)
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

Use this visible fixture only in a separately agreed operator session. For
unattended packaged checks, use `make qa-mac`.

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
its databases, `fixture-runs/` and tmux socket. It is adopted as Default on first
launch, whether `$root` already holds a board (the QA upgrade setup) or is empty.
Everything else the fixture keeps is in its sandbox, outside that board: the board
catalog and any further board in the sibling `$root.catalog`, and the window's
storage in `$root/webkit`. Remove `$root.catalog` together with `$root` when a run
is done.

## Boards in one process

The app supervises every board of its catalog at once, however many, in one
process with one window. At launch it opens each one, the inactive ones too: a
board has its own profile lock (`profile.AcquireDesktop`), stores, agent control
loop, summary and title workers and notification observer, and shares nothing
mutable with the others. The window shows the selected board, which is the last
selection or else the oldest. A selection only changes the window: no agent stops
and no queued message waits because of it.

The catalog (`internal/profile/catalog.go`) lists the profiles in
`<Application Support>/Lunar/`: `catalog.json` and its recovery files, with
`profiles/default` for Default and `profiles/<id>` for every later board. Without
a catalog or bootstrap marker, the first launch adopts an existing
`profiles/default` directory as the board named Default, leaving its contents
alone, or creates it empty when absent; it never scans for and adopts other
directories. Upgrades keep all entries. Deleting Default is an ordinary removal
and it is not recreated, even though its name can be used again for a new ID.
Production and Lunar Dev have separate catalog directories; the fixture puts its
catalog beside `$root`.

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
  passes a `profileNotifier` around the system's, see
  [Notifications of every profile](#notifications-of-every-profile)).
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

## Page bindings and the profiles API

The window shows one board, and the board shown can change while a page has
requests, timers or a session renewal pending. So the app binds every page to
the board it was served for (`cmd/lunar/binding.go`):

- When the coordinator serves `index.html` it adds `<meta name="lunar-binding"
  content="...">`. The content is a capability signed with a secret of the
  process: the board ID and the **activation generation**, which counts the
  changes of the board shown (A, B, A is three generations). It holds no path,
  and no request can choose a directory. `desktop/platform.js` reads it once and
  exports it; the browser's `platform.js` exports `null`, and a browser sends
  nothing, so the command line is unchanged.
- `request()` in `adapter.js` is the one place that sends it, as
  `X-Lunar-Binding`, on every call: session, settings, polling, retries, state
  saves, and every unguarded project and card write. Direct `fetch` calls, such
  as the QA driver's, must send it too: read the meta of the page they work in.
  `qa/desktop/harness.mjs` `request()` does, unless the test sets the header.
- The coordinator checks it before any handler. It leases the bound board, not
  "the board shown", so an accepted request ends on its own board, and its
  answer goes to its own page, whatever is switched meanwhile.

| Request | Answer |
| --- | --- |
| `/api/*` or any write, no header | 403 `binding_required` |
| not signed by this process (forged, or from before a restart) | 403 `binding_invalid` |
| board or generation is not the one shown now | 409 `stale_profile` |
| board in maintenance / app quitting | 503 `maintenance` / `shutting_down` |

`stale_profile` is not `no_session`: the page renews its session token only on
`no_session`, so a mutation refused for a stale session is never replayed against
another board, and a renewal that straddles a switch fails the same way. A page
that gets any of the first three codes stops sending anything (it is dead; the
switch flow reloads the window), so its timers cannot reach the new board. The
page of the first A is refused after A, B, A, though A is shown again.

Static files (`GET`/`HEAD` outside `/api/`) need no binding.

**Profiles API** (Mac app only; a browser answers 404 for `GET` and 405 for
`POST`). It needs `X-Lunar-Binding` and `X-Lunar-Session`, and lists no path.

- `GET /api/desktop/profiles` → 200 `{active, generation, profiles:[{id, name,
  active, available, reason, liveAgents}]}`. `reason` is empty when the board runs,
  else `opening`, `busy`, `missing`, `damaged`, `unsafe`, `failed`, `maintenance`
  or `quitting`. `liveAgents` is true for a running board with a run that has not
  ended, idle ones included, so the page can disable Export and Delete for it;
  both commands check again on submit. The list is in creation order.
- `POST /api/desktop/profiles {"name"}` → 201 with the same fields for the new
  board, empty and started, and not activated. 400 `invalid` (not JSON, no name)
  or `invalid_name`; 409 `name_exists` (also the answer to a repeat, so no second
  board); 503 `shutting_down`. If the board was created but did not start, it is
  201 with `available:false` and the reason; the board is in the list.
- `POST /api/desktop/profiles/commands/{switch|delete|import|export}` is the
  extension point: 404 `not_found` until the host calls
  `coordinator.Command(name, fn)`. `fn(ctx, ProfileCall)` gets the page's
  `Binding`, the request's `Lease` (use `Lease.Quiesce` for maintenance on its
  own board) and the body. A switch is `coordinator.Activate(id,
  call.Binding.Generation)`: it fails with `ErrStaleProfile` (409
  `stale_profile`), changing nothing, if the page is not of the generation
  shown, and returns the new generation. `Select(id)` is the unchecked form.

**QA implications.** A test that calls the API itself needs the page's binding
(meta `lunar-binding`) and, for `/api/desktop/*`, a session token from
`/api/session`. After a switch, read the binding again from the new page: the old
one answers 409 for good. Forged and missing bindings are 403 before the handler
runs, so nothing of the board changes. The Go tests with two boards and the same
card IDs are in `cmd/lunar/binding_test.go`; the page side is
`qa/settings/binding.test.mjs`.

### Importing a stopped Lunar folder

`POST /api/desktop/profiles/commands/import` copies a stopped command line folder
(`tools/build.sh --launch` or `-data`) or an earlier export into a new, independent
board. It has three actions, each with the page's binding and session; no request
ever carries a path.

- `{"action":"choose","name"}` checks the name, opens the app's one native folder
  panel (the one Add folder uses, so a second panel is `409 picker_busy`) and
  inspects the folder, without changing it. A cancelled panel is
  `200 {"status":"cancelled"}`. Otherwise `200 {"status":"ready","selection",
  "expiresIn":120,"name","source","settings":{permissionMode,yolo,folders,
  projects,cards,runs,events,desktopData},"notes"}`. Settings shows the name, source
  and settings, YOLO above all, and says imported conversations follow the
  imported profile's Summarization choices. The selection is held by the app for
  two minutes, for one confirm, and only for the board and generation of the page
  that chose: a page that came after a switch away and back cannot use it.
- `{"action":"confirm","selection"}` revalidates the source (same folder, nothing
  running), copies and validates it, and publishes the board only if the snapshot
  it validated is the one the person saw (same database state, change times
  included, and same settings; otherwise `source_changed`), and starts it: `201 {"id","name","active":false,"available","reason","settings"}`.
  The board is not selected; the switch controller selects the id. A source with
  no desktop state gets fresh desktop defaults.
- `{"action":"cancel","selection"}` is `204`; without a held selection of the
  caller's own it does nothing.

Refusals are `{"error","message"}`: 409 `name_exists`, `picker_busy`,
`import_busy` (one import at a time), `selection_expired`, `source_changed`,
`source_in_use` (a command line or another app holds it), `source_live_runs`
(any run not ended, disconnected or uncertain ones included); 422 `source_missing`,
`source_not_lunar` (ordinary repos, bdd-only or Orcha folders), `source_incomplete`,
`source_damaged`, `source_unsupported`, `source_unsafe`, `source_managed` (an
app board, the profiles folder, or anything containing or inside them),
`source_nested` (a folder that overlaps the profiles directory); 400 `invalid`,
`invalid_name`; 500 `import_failed` (such as a full disk); 501
`picker_unsupported`; 503 `shutting_down`. A refused, failed or cancelled request
leaves the catalog, the current board and the source as they were and removes its
staging; cancelling the request before the board is published stops the copy.

### Exporting a profile as a fresh folder

`POST /api/desktop/profiles/commands/export` copies any profile that runs, the
one shown included, into a new folder that `lunar -data` serves and that Import
takes. It has the same three actions, headers and native panel as import (a
second panel is `409 picker_busy`, a second export `409 export_busy`); no request
carries a path. Export is copy only: it registers no folder and no profile and
changes no selection.

- `{"action":"choose","profile","saved"}` opens the panel and waits for the
  PARENT folder. The board is not held while the panel is open. A cancelled panel
  is `200 {"status":"cancelled"}`; otherwise `200 {"status":"ready","selection",
  "expiresIn":120,"profile":{id,name},"parent","destination","notes"}`. The
  destination is `<parent>/Lunar export - <name>`, the name reduced to letters,
  digits, spaces and `.-_()`, with ` 2`, ` 3`… added if the name is taken (a
  dangling link counts as taken). Settings shows the destination, says the copy
  can hold private prompts, conversations, drafts, settings and absolute folder
  paths, that repositories, sign-ins and live sessions do not transfer, and that
  the source stays as it is.
- `{"action":"confirm","selection","saved"}` holds the board, checks that no run
  has not ended, copies and publishes in one step, and answers `201 {"status":
  "exported","path","profile","settings","notes"}`. `path` is the exact folder
  made; show it. The folder holds `board/db.sqlite`, `runs/db.sqlite`,
  `.bdd/bdd.sqlite` and `desktop/db.sqlite` directly in it (no archive, no extra
  level), private to the person, and nothing is overwritten or merged. It is
  served by `lunar -data` unchanged. The copy keeps run IDs and working
  directories for display, clears ended runs' tmux identity, gets a new
  `settings.instance` (so browser storage of the source does not apply), and keeps
  registered folder paths absolute; only a registered folder that is the source
  root or lies inside it is moved to the same place in the copy, where it is
  reported missing because no repository was copied. Every run must have ended:
  `profile_live_runs` refuses otherwise (retry).
- `{"action":"cancel","selection"}` is `204`.

`saved` is `true` only after the page's desktop records are stored (the `saved()`
of `desktop-state.js` resolved: nothing pending, failed or too large), and it is
required, on both steps, when the profile is the page's own: otherwise
`409 unsaved_changes` (`retry` true). Browser storage is separate from the copy;
the desktop drafts are kept for reimport.

While the copy is made the board is in maintenance: its requests answer `503
maintenance` (a page waits and retries), nothing is launched, and its loops
(reconcile, drive, summarize) are paused until the copy ends, on every path, and
then go on with the same session, services and agents. The request's own lease is
given up first, so the export never waits for itself. The board's live state is
rechecked under that hold; no supervisor is opened or stopped. Other boards, the
selection and their agents are not touched.

Refusals are `{"error","message","retry"}`, `retry` saying the same selection is
still held and may be confirmed again: 409 `profile_unavailable` (does not run),
`profile_busy` (requests or other maintenance did not end in time; retry),
`profile_live_runs` (retry), `source_changed` (retry), `destination_exists`,
`destination_changed` (the parent was replaced), `selection_expired`, `cancelled`,
`unsaved_changes` (retry), `export_busy`, `picker_busy`; 422 `destination_invalid`
(missing, not a folder, relative), `destination_managed` (an app folder or profile,
anything inside one, aliases included, or a parent that would hold the copy inside
its own source), `destination_not_writable` (retry); 404 `profile_not_found`; 400
`invalid`; 500 `export_failed` (such as a full disk; retry); 501
`picker_unsupported`; 503 `shutting_down`. A refused, failed or cancelled request
leaves no folder, staging or hold behind and the board usable; ending the request
stops the copy.

## What is in the app

- `Contents/MacOS/Lunar`, with the web page embedded, except in `dev`. It uses only libraries that
  macOS includes. `tmux` and the agent CLIs are not bundled.
- `Contents/Info.plist`. The version comes from `cmd/lunar/version.go`.
- `Contents/Resources`: the icon, Lunar's license, and `ThirdPartyNotices.txt`
  with the license files of Go and of every module in the executable.
- `Contents/Resources/relay`: the Linux relays for SSH machines, with a manifest
  and licenses of their own. See
  [SSH relay supervisor](SSH_RELAY_SUPERVISOR.md#bundle).

`tools/macos/Lunar.icns` is made from `Lunar.svg` beside it, a redrawing of
`cmd/lunar/web/favicon.ico`. After changing the drawing, run `tools/macos/icon.sh`
and commit both.

Each build starts from an empty directory and replaces the previous app only once
the new one has passed these checks: property list, architecture, deployment
target, libraries, relays and signature. To repeat them by hand:

```sh
plutil -lint bin/Lunar.app/Contents/Info.plist
lipo -archs bin/Lunar.app/Contents/MacOS/Lunar
vtool -show-build bin/Lunar.app/Contents/MacOS/Lunar    # minos, sdk
codesign --verify --strict --deep --verbose=2 bin/Lunar.app
go version -m bin/Lunar.app/Contents/MacOS/Lunar        # tags, commit, modules
tools/relay.sh --verify bin/Lunar.app/Contents/Resources/relay
```

## Limits

- The deployment target is macOS 13.0, the oldest that Go 1.27 supports. The app
  has been run only on macOS 27.2 with Apple silicon, built with the 27.2 SDK, so
  older versions are untested.
- There is no Intel or universal build.
- The linker warns about duplicate `-lobjc` libraries, which is harmless. A warning
  that an object file "was built for newer 'macOS' version" is not, and means that
  the deployment target is no longer the same everywhere.
- Local builds and [unsigned releases](MACOS_RELEASE.md#make-an-unsigned-release)
  are signed ad hoc. A downloaded unsigned release may need explicit first-open
  approval in Gatekeeper. An ad hoc signature changes with the executable, so
  macOS may ask again for permissions after a rebuild, even though the identifier
  stays the same. See the [release guide](MACOS_RELEASE.md) for Developer ID
  signing and notarization.
- The identifier is permanent. macOS files permissions, notification settings and
  WebKit's storage under it, so changing it loses them. The boards, unsent text and
  remembered choices are in the profile data directories and are not affected.
  Profiles share those permissions, WebKit storage, installed tools, accounts and
  quotas. Each profile has its own board data, run summaries and Summarization
  choices.

## Deleting a board

`POST /api/desktop/profiles/commands/delete` (Mac app only; contract and error
codes in `cmd/lunar/profile_delete.go`). Two steps, both naming the board by
ID and the name the page shows, never a path (unknown fields are refused):

1. `{"id","name"}` returns `{"confirm": token, "expires_in": 60}` if the board
   could be deleted now. The token is single use and bound to the ID, name and
   page binding.
2. `{"id","name","confirm"}` deletes. A board is deleted only if it is not the
   one shown or selected, another ready board remains, it runs, nothing holds
   it (export), and it has no live agent (idle, working, waiting, starting or
   disconnected all count; none is ever stopped). It is also refused
   (`409 workspace_inside`) while a working folder registered on any profile is
   the board's folder or lies inside it, through a link too, because removal would
   take that folder with it; the folder is never deleted. The deletion takes the
   coordinator's operation lock (so it excludes switch, create, open),
   quiesces the board, counts again after its background work is halted and its
   lock is held, stops only that board, and has the catalog rename its folder
   out of the way before anything is deleted. The directory moved is the one
   the board's lock is held on (`Lock.Pin`: directory and lock file by device
   and inode), checked before and after the rename and kept in the catalog
   with the detached directory, so recovery and cleanup after a crash, or a
   directory swapped in meanwhile, touch no other (`409 profile_unavailable`;
   the board then stays down, never reopened on the stranger). The catalog
   also asks, in the same transaction, that another board still runs
   (`409 last_board`). Cleanup walks the tree with directory handles and
   unlinkat, never following a link or leaving the device. A storage failure
   before anything moved reopens the board unchanged (`500 delete_failed`); one
   after (`profile.ErrRemoving`) leaves it down until the catalog's next
   operation finishes the removal. Files that could not be deleted are
   reported as `"cleanup":"incomplete"` and removed at the next start.

Default is deleted like any board and is not recreated. A reused name gets a
new ID. The host is told through `coordinatorOptions.OnRemoved`, after the
operation lock is released; the Mac app withdraws the board's notifications,
and only its. A click on one still shown somewhere opens nothing. QA:
drive it with the page's binding and session headers like the other profile
commands.

## Switching the board of the window

One window, one origin; the board it shows changes through one path, the
controller `cmd/lunar/web/profiles.js`, which the menu, Settings, imported
profiles and notification clicks all call (`switchProfile(id, {open, from})`,
`createAndSwitch(name)`, also as `globalThis.lunarProfiles` and
`lunarHost.switchProfile(id, open)` for native code). It refuses with a dialog
open (`from` is the caller's own dialog), blocks edits, runs the `beforeQuit`
saves, asks the app (`POST /api/desktop/profiles/commands/switch {"id"}`,
`cmd/lunar/switch.go`), and loads `/` again on commit. Any failure leaves the
board, page and stored selection as they were and can be retried; it never
quits the app. Errors are `SwitchError` with `code`: `unsupported`,
`invalid_selection`, `busy`, `save_failed`, `unavailable`, `stale`, `quitting`,
`switching`, `failed`. Server answers: 200 `{id, changed, generation}`, 400
`invalid`, 404 `profile_not_found`, 409 `profile_unavailable` (not running or
in maintenance) or `stale_profile`, 503 `shutting_down`.

For UI cards: `onSwitch(fn)` gets `started`, `failed` and `committed` events (also
`lunar:profile-switch` on `document`); the new page signals `ready`, the
`lunar:profile-ready` event and `data-profile-ready="true"` on `<html>` once its
board has loaded. A failed `createAndSwitch` carries `error.created`; repeating
it, or `switchProfile(id)`, selects that profile without creating another.
A notification's `open` is kept in `sessionStorage` for the new page and opened
once the page can take it.

Page state is scoped by the stable profile ID (`<meta name="lunar-profile">`):
`scoped(name)` of `platform.js` prefixes composer and decision drafts, the
withdrawal-taken record and the Web Locks. `window.name` and its tab key stay the
window's own, as the window is one; the drafts they protect are per profile. In a
browser `scoped` changes nothing. History entries carry the page's profile and
generation, and a page loaded on an entry of another resets to the Overview.

### The profile button

`cmd/lunar/web/profile-menu.js` puts a round badge at the far right of the Mac
app's Overview header. The Overview is the only page with the button. A browser
never asks for profiles. The button's tooltip and
accessible name are exactly `<name> profile`. The badge shows the first grapheme
of the name (`Intl.Segmenter`), upper-cased where that stays one grapheme, on a
colour of a fixed eight-colour palette chosen by the FNV-1a 32-bit hash of the
name's UTF-8 bytes after NFC and trimming (`cmd/lunar/web/profile-model.js`), so
a name has the same colour everywhere and after a restart; nothing is random or
stored. The menu (`menu.js`) lists every profile in catalog order with its badge,
checks the current one, keeps unavailable ones disabled with the reason, and ends
with `Create new profile...`, which opens the shared creation form; choosing a
profile calls `switchProfile`, the form calls `createAndSwitch`.

For Settings: `profileBadge(name)`, `refreshProfiles()` (rereads the list and
redraws every button), `onProfiles(fn)`, `profileList()`, `profileForm({onCancel})`
(the form alone, to show inside Settings' own dialog, which it then switches from)
and `openCreateProfile({opener})` (the form in a dialog of its own).

### Settings > Profiles

`cmd/lunar/web/profile-settings.js`, in the Mac app only (a browser gets no
section, rail link or request). It lists every profile with its badge, marks the
current one, and offers Switch, Export to folder… and Delete per row, and Create
new profile... and Import from folder… for the section. Creation (the menu's
`profileForm`) and import open the new profile in the same window.

Create, import, export and delete are panels inside the Settings dialog, one at a
time, never dialogs of their own. Escape cancels the panel; while the app copies
or deletes, Settings cannot be dismissed. A click outside does not close Settings
while a panel is open. Closing Settings cancels a folder panel and gives up a
held selection. Delete asks the app for its token first, so a refusal is said
before the question, and Cancel has the focus. Export of the current profile
runs the Quit saves (`saveAll`) before it sends `saved: true`.

The list's `liveAgents` turns Delete and Export off, with the reason, for a board
with a run that has not ended; Switch stays. The app still checks on submit. Rows
keep their nodes across reads, a read made after a change supersedes older ones,
and a late answer moves the focus only if its panel still has it.

### Switch hardening

- A page whose history traversal lands on an entry of another page of the window is reset to its Overview before any router reads the address or state (capturing `popstate`/`hashchange` in `desktop/platform.js`).
- While a switch runs, the dialog it started from is fenced (`inert`), `lunarHost.save()` (Quit) waits for it and joins the one run of the saves, and `settings`/`open` commands wait or are dropped. A folder chooser or runtime sign-in (`holdBusy`) refuses the switch.
- Every refusal or failure emits `failed`; for the app's own command (`lunarHost.switchProfile`) `event.native` is set and the board shows the message. `ready` and `data-profile-ready="true"` come only after the board loaded; a failed load sets `data-profile-ready="failed"` and fires `lunar:profile-failed`.
- Composer and decision drafts that storage refused are retried by a `beforeQuit` save; the switch is refused while one still cannot be stored.
- `Activate` and `Quiesce` share `commitMu`, so a maintenance cannot start between the availability check and the publishing of the selection.

## Notifications of every profile

Every board keeps its own watcher (`notify.Watcher`, started by its
`application`) with its own two switches, Needs input and Finished, in its
desktop state, while the app runs, whichever board is shown. The system's
permission is one for the app; nothing ever asks for it but the person's own
action in Settings. The rules of transitions, the first read as a baseline, a
failed read and duplicates are those of `internal/notify` and unchanged.

`profileNotifier` (`cmd/lunar/profile_notify.go`) is each board's notifier:

- In front means the window shows this board and Lunar is the active app with
  its window on screen. Only the board shown is quiet then; the others notify
  while the person uses Lunar. With the window hidden, every board with a switch
  on notifies.
- A notice carries the board: `Subtitle` is its name, shown in the banner under
  the title; `Profile` its stable ID; and the identifier is `<profile id>:<run
  id>`, so a notification replaces only the earlier one of the same run of the
  same profile, never one of a copied board whose run has the same ID.
- A board the coordinator no longer has delivers nothing.

Payload (`userInfo`): `{"profile": "<id>", "card": "<card id>", "run": "<run id>"}`,
IDs only, no names or paths. A click is followed by `internal/desktop/clicks.go`:
it waits for the app, shows the window, asks `coordinator.NotificationTarget`,
which looks in the notification's board only (leased, so not in maintenance), and
calls the page's `lunarHost.notification(profile, card, run)`
(`desktop/platform.js`). On the page's own board that opens the run or the
card's conversation; on another it is `switchProfile(id, {open: {card, run}})`,
the same switch as the menu's, which saves first and keeps the conversation for
the new page, bound to the activation generation. A page that is loading, or
going away after a committed switch, answers `lunar:not-ready` and the click is
asked again of the next page, for up to 30 seconds, also on a cold launch. A
refused switch (dialog open, failed save, profile unavailable or deleted) is
shown by the board and not retried; nothing opens.

Older payloads: one with no `profile` whose card is `<32-char id>:<card>` (the
first build with profiles) opens in that board. One with neither (a build with
one board) names no board and only shows the window: no board is guessed, since
copies share card IDs. Deleting a profile withdraws, delivered or pending, the
notifications whose `profile` is its ID or whose card starts with `<id>:`.

QA seams (`qa/desktop`): the notification double `testdata/qa_notify.go` logs
`deliver` entries with `id`, `title`, `subtitle`, `body`, `profile`, `card` and
`run`. The driver's `notificationClick(card, run, profile)` calls
`lunarProfileNotificationClicked`; without `profile` it calls
`lunarNotificationClicked`, the path of a payload with no profile.


The unattended `make qa-mac` path builds the fixture-only `LSUIElement`
bundle, confirms accessory policy and runs a workspace observer alongside the
early AppKit display and activation guards. Its private driver accepts named
WKWebView probes and allowlisted same-origin fixture requests. Menu key routing,
native panels and activation use the interactive fixture in a separately
agreed operator session. See the [Mac QA guide](../qa/desktop/README.md).
