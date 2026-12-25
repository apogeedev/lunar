# SSH setup API

How the page adds directories on SSH machines and manages what the user has
agreed to there. The browser and the Mac app serve the same routes
(`cmd/lunar/ssh_api.go`, on `sshAccess` in `cmd/lunar/ssh_access.go`). Local
folders keep their own routes and integer IDs, and machines and directories have
string IDs, `m…` and `t…`. The page's own client is described in
[SSH machines in the page](SSH_PAGE_CLIENT.md).

Every route needs the `X-Lunar-Session` header (`403 no_session`), and in the Mac
app also `X-Lunar-Binding` (`403 binding_required`, `409 stale_profile`). Request
bodies take the fields below and no others. Errors are `{"error": code}`.

## Consent

Three things are separate, and none implies another:

| Scope | What it allows | Where it is asked |
| --- | --- | --- |
| `relay` | Install, start and upgrade Lunar's relay on the machine | `confirm.relay` of a setup |
| `board` | The account on the machine is trusted with this profile's whole board, deletion included. Without it nothing is launched there | `confirm.board` of a setup |
| Tool changes | One installation or update of tmux, Claude Code, Codex or OpenCode there | [Each change](#changes-to-tools) by itself. No setup asks for it, and it is never granted for later |

`relay` and `board` are for one profile, one saved machine and one remote
identity: the user, host, port and `HostKeyAlias` that `ssh -G` gives for the
destination, and the account, home and machine that answered. ssh has checked
the host key by then, under the user's own configuration, which Lunar never
relaxes. The machine is known by a digest of its machine ID, or of its node name
if it has none. If any of these differ, Lunar does not connect (a changed
configuration) or changes nothing there (another machine answered), and asks
again. New trust in the board is then needed too.

`board` trust covers the account as a whole, not single agents. Only the commands of
live runs of this profile are accepted, and an agent cannot use the command or token
of another run. But every program of that account, agents of other profiles
included, runs as the same user, and one that sets out to can take over a run that
has access and act as it. Whoever asks for this trust should say so. See
[what the relay checks](SSH_RELAY_SUPERVISOR.md#the-bdd-command).

Trust in the board is for the sessions started under it. Once taken back it is over
for them: trusting the machine again gives access to sessions started from then on, and
notes that an older one had waiting are refused and shown in its transcript.

They are stored in `ssh/consent.json` of the data root. Exports and imports do
not copy it, and a folder copied by hand does not match it, so a copied profile
asks again. Removing a machine revokes both.

## Setups

A setup adds a directory, or asks for the consent that a saved machine lacks. It
runs in the background. Read it until `state` settles, about every 300 ms.

| Request | Answer |
| --- | --- |
| `POST /api/ssh/setups` `{"destination","directory"}` | `201` setup |
| `POST /api/ssh/machines/{machine}/authorize`, no body | `201` setup, without a directory |
| `GET /api/ssh/setups/{setup}` | `200` setup |
| `POST /api/ssh/setups/{setup}/confirm` `{"token","relay":bool,"board":bool}` | `202` setup |
| `POST /api/ssh/setups/{setup}/cancel`, no body | `200` setup as it ended: `done` if it had saved already |

```json
{
  "id": "…", "state": "confirm", "machine": "m…", "destination": "lab",
  "canonical": {"user": "dev", "host": "lab.example", "port": 22},
  "directory": "~/work/app", "path": "/home/dev/work/app",
  "steps": [{"id": "resolve", "status": "ok"}, {"id": "install", "status": "pending"}],
  "confirm": {
    "token": "…", "expiresAt": "2026-01-02T03:04:05Z",
    "relay": {"reason": "first_install", "version": "1.2.3", "arch": "amd64", "sha256": "…",
              "size": 1, "transferSize": 1, "path": "/home/dev/.local/share/lunar-relay/…", "present": false},
    "board": true
  },
  "target": null, "problem": null
}
```

- `state`: `testing` → `confirm` → `connecting` → `done`, or `failed`,
  `cancelled` or `expired`. `testing` changes nothing on the machine. It goes
  straight to `connecting` when the machine is one the user has agreed to, so
  another folder there asks nothing.
- `steps`: `resolve`, `connect`, `relay`, `directory` (only with one), `install`,
  `save`. `status` is `pending`, `running`, `ok`, `failed` or `skipped`. A running
  `install` has a `stage`: `resolving`, `probing`, `waiting` (for another
  installer), `installing` or `starting`. The relay checks `directory` again after
  `install`, so that step can run twice.
- `confirm` is null except in state `confirm`. `relay` is null when it is agreed
  to already; its `reason` is `first_install` or `identity_changed`. `present`
  means that nothing has to be sent. `board` true means that trust is not given
  yet. It may be declined with `false`: the folder is saved, and launches there
  are refused.
- `token` works once, for 10 minutes, for this setup only.
- `target` is the saved directory: `id`, `machine`, `path`, `original`, `label`. A
  directory saved before returns with the ID it has.
- `problem` is set when `failed`, and on the step that failed.
- A new setup cancels one of the same destination that is not confirmed yet.
- Once the relay is installed the machine is saved, even if the directory then
  fails or the setup is cancelled, so that it can be managed.
- Setups are kept in memory, and for 10 minutes after they end.

| Status | Error | Meaning |
| --- | --- | --- |
| 400 | `invalid` | Not the body described |
| 400 | `invalid_destination`, `invalid_directory` | With `reason`: `empty`, `too_long`, `encoding`, `control_character`, `whitespace`, `option`, `syntax`, `other_home`, `malformed` |
| 404 | `setup_not_found`, `machine_not_found` | Unknown, or of another profile |
| 409 | `confirmation_invalid` | Wrong or used token, or nothing to confirm |
| 409 | `confirmation_expired` | Start again |
| 409 | `relay_consent_required`, `board_trust_required` | The answer lacks what the setup needs. It still waits |
| 409 | `setup_in_progress` | A confirmed setup of this destination is at work, or too many wait |
| 503 | `shutting_down` | |

## Machines

| Request | Answer |
| --- | --- |
| `GET /api/ssh/aliases` | `200 {"aliases": ["lab"]}`, literal `Host` names only |
| `GET /api/ssh/machines` | `200 {"machines": [machine]}`, from what is cached. Contacts nothing |
| `POST /api/ssh/machines/{machine}/directories/suggest` `{"prefix":"~/work/a"}` | `200 {"names":["app"]}`, directory names from a ready relay |
| `POST /api/ssh/machines/{machine}/refresh`, no body | `200` machine, also when it is offline. `409 relay_consent_required` contacts nothing |
| `DELETE /api/ssh/machines/{machine}/trust` | `200` machine, without trust in the board, for good for the sessions there. The relay stays |
| `POST /api/ssh/machines/{machine}/folders/{target}/check`, empty body | `204` if the registered canonical directory is usable. Requires launch consent. Returns `remote_directory_unavailable` if the directory is missing, inaccessible or resolves to another path |
| `DELETE /api/ssh/machines/{machine}/folders/{target}` | `200` machine. Forgets the directory association and preserves its history. The machine remains saved, even with zero directories. No SSH contact |
| `DELETE /api/ssh/machines/{machine}` | `204`. Forgets the machine, its directories and consent. No SSH contact |
| `POST /api/ssh/machines/{machine}/abandon-cleanup` `{"confirmed":true}` | `204`. Explicitly gives up pending orphan cleanup and forgets the machine. No SSH contact. Orphaned sessions may remain running |
| `POST /api/ssh/machines/{machine}/uninstall` `{"confirmed":true,"token":"…"}` | `200` machine. Removes the selected profile’s relay namespace on its original SSH account and host. Revokes relay and board authority and keeps the machine, folders and local history |

```json
{
  "id": "m…", "destination": "lab", "label": "lab", "targets": [],
  "canonical": {"user": "dev", "host": "lab.example", "port": 22},
  "state": "disconnected", "connected": false, "lastCheck": "…",
  "arch": "amd64", "relayVersion": "1.0.0", "relayBuild": "…",
  "expectedRelayVersion": "1.0.0", "expectedRelayBuild": "…",
  "upgradePending": true, "upgradeState": "deferred", "upgradeReason": "handover_busy",
  "problem": {"code": "unreachable", "detail": "…", "guidance": "…", "remedy": "check_network", "retry": true},
  "consent": {"relay": {"granted": true, "grantedAt": "…"}, "board": {"granted": false}},
  "launch": {"allowed": false, "reason": "board_trust_required"},
  "uninstallToken": "…"
}
```

- `state`: `never_checked`, `probing`, `reachable`, `disconnected`, `unsupported`
  or `action_needed`. It is not kept across restarts yet.
- `lastCheck`, `lastSync` and `nextRetry` are left out until there is one, and
  `canonical` is null until the machine has a saved relay agreement.
- `arch`, `relayVersion` and `relayBuild` are optional cached values from the
  last successful connection to this profile’s machine. The version and build
  digest come from the supervisor. Older supervisors can omit the digest, in
  which case deployment compares versions.
- `expectedRelayVersion` and `expectedRelayBuild` identify the bundled artifact
  selected for that connection. The artifact may already have been on the
  machine. Its digest does not identify the running supervisor.
- `upgradeState` reports `updating`, `ready`, `deferred`, `restored` or
  `recovery_required`. It can be absent before the first check or in older API
  responses. `upgradePending` stays true while an upgrade is incomplete.
  `ready` can also mean Lunar accepted a newer supervisor.
- `upgradeReason`, when present, distinguishes a busy supervisor
  (`handover_busy`), a busy legacy supervisor (`handover_legacy_busy`), a legacy supervisor without handover
  (`handover_unsupported`), an unconfirmed attempt (`handover_unconfirmed`),
  incompatible state (`handover_incompatible`), a different reported build
  (`build_still_differs`), or recovery (`handover_recovery`).
- `launch.reason` reports whether authorization, board trust, or a fresh
  identity check is needed. It reports `relay_updating` or
  `recovery_required` while a relay cannot accept new launches.
- A refresh installs the relay again, or upgrades it, if needed: the `relay`
  consent covers that. Without the consent it does nothing.
- Suggestions borrow an existing ready connection for the saved identity. They
  return an empty array when the link is unavailable or the request exceeds
  its budget. The page measures the full time since typing and displays only
  results that take less than 200 ms. Setup and launch validate the chosen
  path separately.

### Forget and uninstall refusals

Show confirmation before sending uninstall, using the machine's
`uninstallToken` from the displayed list. The token is bound to the saved
agreement. A cancelled confirmation sends no request. The machine view reports
`uninstall: "pending"` if cleanup needs a retry or `"done"` after success.
While pending, reconnect through the uninstall action to retry on the original
machine. A repeated confirmed request after success returns the saved result.

| Status and code | Meaning |
| --- | --- |
| `404 target_not_found`, `machine_not_found` | The requested association is missing or belongs to a different machine |
| `409 confirmation_invalid` | The user did not confirm or the displayed agreement changed |
| `409 machine_busy` | There is a local live or reserved run for the requested scope, or uninstall would interrupt setup or sign-in |
| `409 machine_maintenance` | Another process is working on the same machine |
| `409 orphan_cleanup_pending` | Forgetting the machine would abandon orphan cleanup. Offer the separate action with its warning |
| `409 uninstall_cleanup_pending` | Let Lunar finish outstanding orphan cleanup before uninstalling |
| `409 uninstall_busy` | The relay sees live work, another controller or unsettled records |
| `409 uninstall_unsafe` | The relay could not verify its paths or namespace |
| `409 uninstall_unavailable` | The installed relay cannot perform the operation. Refresh it under the existing relay agreement before retrying |
| `409 uninstall_incomplete` | Retry on the original SSH machine to finish or confirm cleanup |
| `409 identity_changed`, `relay_consent_required` | The original saved account and machine could not be verified, or no agreement is saved |
| `502` with an SSH problem | The SSH connection failed before cleanup could be requested |

Forgetting a folder preserves pending cleanup through the saved machine.
Uninstall checks the relay's own live work, tmux socket and durable records
before removal. It removes the selected namespace's state and sockets and
leaves shared relay builds, tools, credentials and repositories in place.


## Runtimes

What a machine has for running agents, as its relay finds it in the environment
that agents get there. It says nothing about this computer's own runtimes
(`/api/runtimes`), which are never shown or used in its place.

| Request | Answer |
| --- | --- |
| `GET /api/ssh/machines/{machine}/runtimes` | `200` what is known. Contacts nothing |
| `POST /api/ssh/machines/{machine}/runtimes/check`, no body | `200` the same after asking the machine, connecting if needed. It can take more than a minute |

Both answer `404 machine_not_found` and `409 relay_consent_required`. Checks at the
same time are one check. One that the page gives up on goes on, and
`checking` says so.

```json
{
  "machine": "m…", "checking": false, "current": true, "checkedAt": "…",
  "found": {
    "tools": [{"id": "tmux", "state": "ready", "path": "/usr/bin/tmux", "version": "3.4", "floor": "3.2"},
              {"id": "ps", "state": "ready", "path": "/bin/ps"}],
    "runtimes": [{
      "id": "claude", "name": "Claude Code", "state": "ready", "served": true,
      "path": "/home/dev/.local/bin/claude", "version": "2.1.400", "floor": "2.1.337",
      "auth": {"state": "signed_in"},
      "models": {"state": "ready", "items": [{"id": "opus", "name": "Opus", "efforts": ["low", "high"]}]}
    }]
  },
  "problem": null
}
```

- `found` is null until a check succeeded. A failed check sets `problem` and
  leaves `found` as it was.
- `current` is false once the connection it came over has ended, after a refresh
  of the machine, after Lunar changed something there, and when a launch found
  otherwise. Show `found` then as what was last known, and check again.
  Another machine behind the same destination has nothing of the first.
- Nothing is kept across restarts.

`state` of a tool or runtime is the first of these that holds. The other fields
stand by themselves, so that a runtime can be `outdated` and signed in.

| `state` | Meaning | `reason` |
| --- | --- | --- |
| `missing` | Not found | |
| `outdated` | `version` is below `floor` | |
| `timeout` | It did not answer in time | `version`, `auth`: which question |
| `unknown` | It failed, or its answer was not understood | `version`, `auth`, `environment`: what agents get there could not be read, so it was not asked, or `interpreter_missing`: the script's `interpreter`, such as `node`, was not found |
| `signed_out` | It has no account | |
| `unsupported` | It works, but this relay cannot use it | `not_served`: the relay runs no agents of this runtime (`served` is false). `feature`: `ps` cannot tell when a process started, as that of BusyBox |
| `ready` | An agent can be started | |

- `auth.state`: `signed_in`, `signed_out`, `timeout`, `failed` or `unknown`. With
  `method` (`chatgpt`, `apikey`) and `expiresAt` where the CLI gives them, and
  for OpenCode `providers` (`id`, `name`), with `providersTruncated` if there are
  more.
- `models.state`: `ready`, `failed`, `timeout` or `not_checked`. A list that could
  not be read does not keep the runtime from being ready. `items` has at most 200,
  fewer if the texts are long, and `truncated` says that there are more. A model's
  `effortsTruncated` says so of its `efforts`. OpenCode's have a `provider`, and
  `free` ones need no account, so that they can be listed while signed out.
  `resolved` is what an alias stands for, `defaultEffort` is Codex's.

A `problem` is one of those below, or `relay_outdated` (`finish_conversations`:
an older relay that cannot do this still runs conversations), `check_timeout` or
`check_failed` (both `retry`).

## Signing in

Has the CLI on the machine sign in to an account there, through its relay. The
account of this computer is neither used, changed nor copied (`/api/onboarding`
stays the way to sign in here).

| Request | Answer |
| --- | --- |
| `GET /api/ssh/machines/{machine}/runtimes/{runtime}/signin` | `200` `machine`, `destination`, `canonical`, `runtime`, `name`, `disclosure` and `methods`, best first: `action`, `label`, and `terminal` if it works only there. Contacts nothing |
| `POST /api/ssh/machines/{machine}/runtimes/{runtime}/signin` `{"action"}` | `201` sign-in with its `nonce`, which is given only here. Contacts nothing |
| `GET /api/ssh/signins/{signin}` | `200` sign-in |
| `POST /api/ssh/signins/{signin}/confirm` `{"nonce"}` | `202` sign-in |
| `POST /api/ssh/signins/{signin}/input` `{"nonce","question","value"}` | `204`. `question` is that of the event, or `""` |
| `POST /api/ssh/signins/{signin}/open` `{"nonce"}` | `204`. Mac app only: opens the event's page in the browser. `502 open_failed` leaves the sign-in as it was |
| `POST /api/ssh/signins/{signin}/cancel` `{"nonce"}` | `200` sign-in as it ended, once the machine was told |

```json
{
  "id": "…", "state": "running", "machine": "m…", "destination": "lab",
  "canonical": {"user": "dev", "host": "lab.example", "port": 22},
  "runtime": "codex", "name": "Codex", "action": "codex.device", "label": "Use a device code",
  "disclosure": "Lunar will sign in to Codex on lab (dev@lab.example). …",
  "event": {"kind": "browser", "url": "https://auth.openai.com/codex/device", "code": "ABCD-12345"},
  "terminal": null, "problem": null
}
```

- `state`: `confirm` → `running` → `done` or `failed`; `cancelled`; `expired`
  without a confirmation in 10 minutes (`expiresAt`); or at once `manual`. Poll
  every second while `running`.
- Show `disclosure` before the user confirms, and keep the machine in sight of any
  input: that is where a code or key goes.
- `event` while `running` is as for a sign-in on this computer: `browser` (open
  `url`, type `code` there; without a `url`, wait), `input` (`label`, `masked`, and
  a `url` to get the value from) or `choice` (`choices`, answered with an `action`).
  Open each new `url` once: a browser with `window.open`, the Mac app with `/open`.
- `event` when `failed`: `reason` with `detail`, and other methods in `choices`.
  Reasons are `not_ready` (install or update it first), `failed` (denied, wrong or
  expired code), `not_signed`, `timeout` (10 minutes), `unsupported_step`,
  `unsupported_callback`, or one of OpenCode's, such as `login_failed`.
- `terminal` says how to do it without Lunar: run `connect` in a terminal on this
  computer, then `run` in the shell that it gives. It is set for `manual` and most
  failures. With `unsupported_callback` the provider sends the browser to a port of
  the machine, or its page is there itself, and `connect` forwards that port.
- `problem` is set instead of `event` when Lunar's side failed: one of those below,
  or `relay_outdated` (`finish_conversations`), `signin_busy` or `signin_failed`
  (both `retry`), or `signin_refused` (`open_terminal`: the machine sent a page or
  code that cannot be shown).
- `done` means that the CLI says so in a fresh check. No model is asked. The
  machine has then been checked again, and `/runtimes` is current. After any other
  end it is checked in the background.
- A lost connection cancels a sign-in, on both sides. So does removing the machine,
  and confirming another of the same runtime there. In the Mac app so does
  switching to another profile: the CLI is stopped, and a late approval at the
  provider signs nobody in. The page has to begin anew if its profile is shown again. Sign-ins are kept in memory,
  for 10 minutes after they end, without link and code.

| Status | Error | Meaning |
| --- | --- | --- |
| 403 | `wrong_attempt` | Not the nonce of this sign-in |
| 404 | `signin_not_found`, `machine_not_found`, `not_found` | Unknown, or of another profile; no such runtime or method |
| 409 | `conflict` | It does not ask for that, or not any more |
| 409 | `confirmation_invalid`, `confirmation_expired` | |
| 409 | `identity_changed`, `relay_consent_required` | The destination leads elsewhere than was shown, or the consent is gone |
| 502 | `connection_lost` | The machine did not take the input |

## Changes to tools

Installing or updating `tmux`, `claude`, `codex` or `opencode` on a machine. The
relay first plans, which changes nothing. It then does what the user confirmed, if
it would still do the same. Nothing else changes a tool: no setup, check, launch or
upgrade of the relay does.

| Request | Answer |
| --- | --- |
| `POST /api/ssh/machines/{machine}/changes` `{"tool"}` | `201` change. Asks the machine, connecting if needed |
| `GET /api/ssh/machines/{machine}/changes` | `200 {"changes": [change]}`, those kept. Contacts nothing |
| `GET /api/ssh/changes/{change}` | `200` change |
| `POST /api/ssh/changes/{change}/confirm` `{"token"}` | `202` change |
| `POST /api/ssh/changes/{change}/cancel`, no body | `200` change. Declines a plan; `409 change_in_progress` once confirmed |

```json
{
  "id": "…", "state": "confirm", "machine": "m…", "destination": "lab",
  "canonical": {"user": "dev", "host": "lab.example", "port": 22},
  "plan": {
    "tool": "claude", "name": "Claude Code", "action": "install", "automatic": true,
    "system": {"id": "ubuntu", "name": "Ubuntu 24.04 LTS", "host": "lab", "user": "dev", "supported": true},
    "method": "installer", "package": "Claude Code", "scope": "user", "source": "https://claude.ai/install.sh",
    "commands": ["curl -fsSL https://claude.ai/install.sh | bash"], "floor": "2.1.337", "digest": "…"
  },
  "confirm": {"token": "…", "expiresAt": "…"}, "result": null, "problem": null
}
```

- When the user clicks **Update**, the page sends the plan's token automatically
  if `plan.action` is `update` and every entry in `plan.packages` (if present)
  names `plan.package`. Installs and other plans that require confirmation wait
  for the user to confirm. Show the machine (`destination`, `canonical`,
  `plan.system`), `package`, `method`, `scope`, `source`, `prefix`, `target` and
  `packages` before asking. `commands` do the same in a terminal.
- `state`: `confirm` → `running` → `done`, `unverified` or `failed`; `cancelled` or `expired`
  without a confirmation; or at once `manual` (for the user: show `guidance` and
  `plan.commands`, then check again) or `current` (nothing to do). Poll while
  `running`, which can take 15 minutes.
- `plan.action`: `install`, `update` or `none`. An update is offered also when
  `version` is not below `floor`: whether there is a newer one shows only then.
  `path` and `version` are of the copy there now, and `target` is the version it
  will have, if known. `packages` are all that apt would install or change, each
  with `name`, `version`, `arch` (its architecture, such as `arm64` or `all`) and, if
  it is there already, `before`. Show all of these. The relay changes nothing else,
  and refuses if any of them is no longer the same. `prefix`, for `npm`, is
  the directory of npm that the copy is in. Only that one is changed, whatever
  prefix npm's settings name.
- `plan.method`: `installer`, `npm`, `pnpm`, `bun`, `brew`, `apt`, `snap`,
  `version_manager` or `unknown`. `plan.scope`: `user` or `system`.
- `plan.reason`, when `manual`: `unsupported_system`, `needs_root`, `no_permission`,
  `missing_program` (named in `missing`), `other_owner`, `path_taken`,
  `release_too_old`, `in_use`, `packages_unknown` (apt does not say what it would do,
  as before its lists were ever fetched) or `other_packages` (packages installed
  already would change too; they are in `packages`).
- `result` is set once the plan was carried out: `outcome`, `before` and `after`
  (versions) and `path`. `done` means that it ran and that the check of the machine
  after it found the tool at a version that works. `outcome` is then usually
  `changed` or `current` (it was the newest). The tool may still need a sign-in.
- `unverified` means that it ran without an error, and that what agents would get
  could not be found out: the check failed, their environment could not be read, or
  the tool did not tell its version.
  `result` is set, and `problem` is `change_unverified`. Do not show the tool as
  ready. Offer a check of the machine, not the change again.
- `token` works once, for 10 minutes, for this plan. A new plan for the same tool
  takes the place of one not confirmed. One change of a tool runs at a time.
- The relay goes on if the connection is lost or Lunar ends. Changes are kept in
  memory here, for 10 minutes after they end; after a restart check the machine.

A failed or unverified change has a `problem`. The tool was not changed for the
first three. For `plan_changed` the package lists may have been refreshed:

| Code | Remedy | Meaning |
| --- | --- | --- |
| `plan_changed` | `plan_again` | The machine is not as it was when it was planned |
| `change_busy` | `plan_again` | The tool is being changed there, as by another profile |
| `connection_lost`, or another problem of the connection | its own | The change was never sent |
| `change_failed`, `change_timeout`, `change_not_found`, `change_outdated` | `fix_machine` | It ran. `guidance` says what to look at |
| `change_interrupted` | `plan_again` | The relay ended meanwhile |
| `change_unknown` | `retry` | It was sent, and its outcome could not be found out. It may have been made, or may still begin. Check the machine before planning again |
| `change_unverified` | `retry`, or that of the check's problem | With the state `unverified` only |
| `identity_changed` | `authorize` | The destination leads elsewhere now. The change may have been made |

| Status | Error | Meaning |
| --- | --- | --- |
| 400 | `invalid_tool` | Not one of the four |
| 404 | `change_not_found`, `machine_not_found` | |
| 409 | `change_in_progress` | |
| 409 | `confirmation_invalid`, `confirmation_expired` | |
| 409 | `identity_changed`, `relay_consent_required` | The destination leads elsewhere than when it was planned, or the consent is gone |
| 502 | `plan_failed` | With a `problem` as for a check of the runtimes |

## Problems

`code`, `remedy` and `retry` are stable. `detail` and `guidance` are text to show.
`retry` means that the same may work later by itself.

| Remedy | Offer | Codes |
| --- | --- | --- |
| `open_terminal` | Run `ssh <destination>` in a terminal, as `guidance` says | `unknown_host_key`, `changed_host_key`, `authentication`, `ssh`, `remote` |
| `check_network` | Try again | `dns`, `timeout`, `unreachable` |
| `install_ssh` | Install OpenSSH here | `ssh_missing` |
| `choose_machine` | Another destination | `unsupported_platform` |
| `edit_directory` | Another directory | `directory_absent`, `directory_not_directory`, `directory_inaccessible`, `directory_invalid` |
| `authorize` | Review the machine and agree again | `identity_changed`, `not_authorized` |
| `fix_machine` | What `guidance` says, on the machine | `disk_full`, `permission`, `noexec`, `unsafe_path` |
| `reinstall_lunar`, `update_lunar` | | `assets`; `incompatible` with a newer relay |
| `finish_conversations` | End them with the older Lunar | `incompatible` with an older relay |
| `refresh` | Refresh the connection to check relay recovery. Automatic retries are paused. | `recovery_required` |
| `retry` | Try again | `transfer`, `start`, `install`, `connection_lost`, `machine_changed`, `internal` |

## For the code that launches

[SSH_REMOTE_RUNS.md](SSH_REMOTE_RUNS.md) describes that code, package `remotehost`.

- `sshAccess.PrepareLaunch(ctx, target)` is the only way to a remote launch. It
  fails with `ErrRelayConsent`, `ErrBoardTrust` or `ErrIdentityChanged`, reads the
  consent from disk, and contacts nothing. Call it when the run is reserved and
  again before the launch is sent. `Identity` in its result names the machine and
  account agreed to. `Lease.Remote().ID()` names the one a connection leads to, and
  a run belongs to the one it was reserved on. `BoardTrust` names the trust that the
  run gets its board access from. Both go into `runs.RemoteTarget` at the reservation.
  If the second call gives another of either, do not launch that run.
- `sshAccess.Lease(ctx, machine)` gives the connection. The directory still has to
  pass `remote.ValidateDir` before each launch.
- Agents get their board access from the connection itself: `sshAccess` serves
  [`board.run`](SSH_RELAY_PROTOCOL.md#board-access) on each one, for the runs that
  `runs.ReserveRemote` reserved there. A launch needs a relay with
  `remote.CapabilityBoard`, and `launch.RemoteKickoff(card)` as its `system` text.
- `sshAccess.Follow(machine, destination)` makes the connection of a machine with
  runs obey a consent that another process changed.
- `applicationOptions.SSH` takes the connector, for fake transports. The inventory of
  runs that need a connection is `remotehost.Host.Demand`.
