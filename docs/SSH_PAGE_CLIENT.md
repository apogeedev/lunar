# SSH machines in the page

The shared code behind every part of the page that deals with SSH machines: the
launcher, the Add dialog and Settings. The browser and the Mac app use the same.
The state and view models are tested by `make webtest`. The routes are those of the
[SSH setup API](SSH_SETUP_API.md).

| Module in `cmd/lunar/web` | What it is |
| --- | --- |
| `adapter.js`, `liveRemote` | Wraps the SSH setup routes with the session and profile binding. Sign-in methods are `signInMethods`, `startSignIn`, `signIn`, `confirmSignIn`, `answerSignIn`, `openSignIn` and `cancelSignIn` |
| `remote-targets.js`, `createRemoteTargets` | The state of one profile's machines, and the operations on them |
| `remote-model.js` | Pure functions: views, words for failures, and whether an agent can be launched |
| `remote-add.js`, `createRemoteAdd` | Shared Add remote target dialog for connection setup and directory registration |
| `remote-runtimes.js`, `createRemoteRuntimes` | Shared readiness panel and tool and sign-in actions for Add and Settings |
| `remote-dialog.js`, `machineName` | Shared dialog elements and SSH destination formatting as the resolved address with any nondefault port, falling back to the entered destination until resolved |

```js
const targets = createRemoteTargets({ client: liveRemote, profile, onChange: () => render(targets.snapshot()) });
await targets.load();
await targets.select({ kind: "remote", machine: "m…", target: "t…" });
const block = targets.blocked({ runtime, model, effort }); // null, or a failure to show
```

Make one store for a page and pass it on. A page shows one profile: call `dispose()`
when it is replaced. The store does so itself on `stale_profile`.

## Rules

- A target is `{kind: "local", folderId}` or `{kind: "remote", machine, target}`. One
  never stands in for the other. Launch on what `launchTarget(choice)` returns. It
  throws, with the failure as `block`, and a caller must then not choose another.
- `blocked` says what is known here. The server decides again at the launch. For a
  local target it is always null: the launcher has the rules for those.
- Local runtimes (`liveRuntimes`) say nothing about a machine.
- An answer counts only for the machine it was asked of, and not once a newer
  request, a removal or `dispose()` has overtaken it.
- Readiness is not current during a refresh, whatever is answered meanwhile. After it,
  also if it failed or was cancelled, only an answer to a later request makes it
  current. The same holds after an action or a change of a tool.
- Callers who join an operation share all of it, with the reads and the check that
  follow it. If a newer request replaces it, they get the result of that one.
- `cancel()` ends an operation until all of that is over. `cancelled` thus does not say
  that nothing was done: the machine may have finished, and what was found by then
  stays in the snapshot. An operation that had already failed still resolves to `failed`.
- All directories of a machine share its state, its readiness and its checks.

## Operations

Asynchronous operations resolve to `{status: "done"}`, `{status: "cancelled"}` or
`{status: "failed", error}`. `onChange` runs after each change.

| Operation | What it does | Contacts the machine |
| --- | --- | --- |
| `load()` | Reads the list | No |
| `select(target)` | Chooses a target, or null, and reads what is known of its runtimes. `cancelled` if another was chosen meanwhile | No, but joins a check at work |
| `read(machine)` | Reads what is known of the runtimes | No, but joins a check at work |
| `reread(machine)` | Marks readiness stale and starts a fresh read, replacing any pending read. Returns `false` if the machine is absent from the store | No, but follows a check already in progress |
| `check(machine)` | Checks tools and runtimes. Can take more than a minute. A second call joins the first | Yes |
| `refresh(machine)` | Asks whether it can be reached. What was found before is then not current | Yes |
| `cancel(machine)` | Gives up waiting, also for what follows an operation. The machine may finish, or have finished, what it was asked | No |
| `revokeTrust(machine)`, `remove(machine)` | As in the API. Not cancellable. The selection stays, and is blocked | No |

`add(destination, directory)`, `authorize(machine)` and `changeTool(machine, tool)`
return an attempt at once, which follows a setup or a change of a tool:

- `state()` is `{phase, view, error, busy}`. `phase` is `starting`, `cancelling`, a
  `state` of the API, or `lost`: it could not be read, so its outcome is unknown.
  Never show `lost` as failed. `resume()` reads it again. `view` is the setup or
  change with each `problem` in words. `busy` is `confirm` or `cancel` while that is sent.
- `confirm({relay, board})` agrees to what `view.confirm` asks, once. What is not
  `true` is declined. For a change of a tool, call `confirm()`.
- `cancel()` works in any phase, also before the server has answered. A confirmed
  change of a tool cannot be cancelled: it goes on, and `error` says so.

A new setup cancels the last one of this store. `liveRemote.aliases()` gives the SSH
aliases, and `liveRemote.changes(machine)` the changes that the server keeps.

## Add remote target

`createRemoteAdd({client, runtimes, onSaved})` creates the page's shared dialog controller.
Pass the element that should regain focus on dismissal to `open(returnTo)`.
Unrestricted setup shares a draft between entry points. Settings can pass a
machine as the second argument to keep the SSH target fixed. Registration calls
`onSaved(target, destination)` once before the readiness check finishes. The
launcher supplies a callback as the third argument to select the new directory.
Opening the launcher on a saved SSH directory or choosing one checks the shared
machine readiness and the directory in the background. The launcher uses the
last known catalog or the remembered model and effort while the first check
runs. **Check again** is available for a disconnected machine or a reported
problem. Starting refreshes a connection known to be disconnected or needing
attention, then the launch request checks the connection, directory and agent
selection before reserving the card.

Settings → Targets lists one collapsed row per saved destination in the profile.
Opening Settings reads the saved list, and expanding a row shows diagnostics,
working directories and cached tool readiness in one outline.
The row’s refresh button explicitly checks the connection and, if reachable,
checks runtime readiness.

The Add dialog and the expanded machine row under Settings → Targets use the
same page-scoped `createRemoteRuntimes()` controller. Its `panel(machine)` shows
tmux and the three runtimes, with readiness and actions keyed by machine ID.
Settings passes the versions from its accepted local runtime snapshot to the
controller and keeps them if a later local refresh fails. A ready or signed-out
remote runtime offers **Update** if it is older than the local version.
Equal and newer versions have no update button. **Check and update** appears
when the first local check has finished and the two versions cannot be compared.
Tools below Lunar's minimum offer **Update**, and this is the only case where
tmux offers it. Version comparisons follow the runtime probe's semantic version
ordering.

The action dialogs send the plan's token and poll the operation. After the user
clicks **Update** or **Check and update**, the controller confirms automatically
if the action is `update` and every package listed, if any, is the tool's own package. Installs
and other plans that require confirmation wait for the user. When the attempt
settles with a server response, the controller calls `store.reread(machine)` so
all directories show the latest machine readiness. A tool displays disabled
**Up to date** after a successful update or a plan with nothing newer. The next
readiness check clears that state.
Provider questions and codes stay in the active sign-in dialog. The Mac app opens
provider pages through `liveRemote.openSignIn`. The browser offers a link that
stays available if its popup is blocked. A confirmed tool change can be
followed again from its machine row after closing the action dialog.

Setup follows the shared store's attempt. After **Add**, the dialog replaces the
fields with the resolved target and connection checks. **Allow and add** submits
the requested permissions, with an optional board trust switch when both
permissions are requested. Ready shows the saved directory and expandable
checks above the readiness panel. Failed attempts restore the entered values for
**Try again**. A resumable lost attempt offers **Check setup status**.

Directory completion calls
`liveRemote.suggestDirectories(machine, prefix, { signal })` only for a matching
saved machine whose cached state shows a ready link.

## Views

`snapshot()` is `{profile, status, error, machines, selection, selected}`. `status` is
`loading`, `ready` or `failed`: the list was never read. `error` can be set beside an
older list. `selected` is `{machine, folder}` of a remote selection, each null if it is
no longer in Lunar.

A machine has `id`, `destination`, `label`, `canonical`, `availability`, `status` (its
words), `connected`, `lastCheck` and `nextRetry` (milliseconds or null), `problem`,
`error` (why the last refresh failed), `consent`, `launch`, `folders` (`id`, `machine`,
`path`, `original`, `label`) and `readiness`.

| `availability` | State in the API |
| --- | --- |
| `checking` | `probing`, or a refresh of this page |
| `never_checked` | `never_checked`, as after each start of Lunar |
| `online` | `reachable` |
| `offline` | `disconnected`. The machine and its directories stay in the list |
| `unavailable` | `unsupported` |
| `action_needed` | `action_needed` |

`readiness` has `state`, `checking`, `current`, `checkedAt`, `problem`, `tools` and
`runtimes`. Its `state` is `never_checked`, `checking`, `failed` or `known`. With
`current` false the rows are only what was last known. Each row stands by itself, with
the `state` of the API, `status` and `message` for the user, `version`, `floor`, `path`
and `action`. A runtime also has `auth` and `models`, whose `groups` are those that
`modelGroups()` of `launch-model.js` takes.

## Failures

A failure is `{code, message, remedy, retry, command?}`, from `describeProblem` or
`describeError`. Show `message`, offer `remedy`, and with `command` what to run in a
terminal. `remedy` is one of the API, or `check`, `refresh`, `restart`, `wait`,
`choose_target` or `choose_model`. A block by a tool has the row's `action` too, whose
kind is then the remedy. The server's `detail`, which can quote ssh, is never passed on. A
code that is not known here gets general words.

## Extensions

An action is `{kind, machine, tool}`, as rows have it: `install`, `update`, `sign_in` or
`check`. The store itself does `check` and `refresh`. Register the others:

```js
const off = targets.register("install", async ({ machine, tool, signal, targets }) => { … });
if (targets.can(row.action)) await targets.act(row.action);
```

- `machine` is its view, and `signal` ends with `cancel(machine)`. A cancellation during
  the check that follows also makes `act` resolve to `cancelled`, though the action is over.
- Resolve once the action is over, and throw if it failed: a `code` or `problem` is put
  into words. The machine is checked again either way, for all its directories.
- One action for a tool of a machine runs at a time. A second call joins it, also
  during the check that follows.
- Offer no button for an action where `can` is false.
