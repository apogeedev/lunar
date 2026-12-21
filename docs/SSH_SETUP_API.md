# SSH setup API

How the page adds directories on SSH machines and manages what the user has
agreed to there. The browser and the Mac app serve the same routes
(`cmd/lunar/ssh_api.go`, on `sshAccess` in `cmd/lunar/ssh_access.go`). Local
folders keep their own routes and integer IDs, and machines and directories have
string IDs, `m…` and `t…`.

Every route needs the `X-Lunar-Session` header (`403 no_session`), and in the Mac
app also `X-Lunar-Binding` (`403 binding_required`, `409 stale_profile`). Request
bodies take the fields below and no others. Errors are `{"error": code}`.

## Consent

Three things are separate, and none implies another:

| Scope | What it allows | Where it is asked |
| --- | --- | --- |
| `relay` | Install, start and upgrade Lunar's relay on the machine | `confirm.relay` of a setup |
| `board` | The account on the machine is trusted with this profile's whole board, deletion included. Without it nothing is launched there | `confirm.board` of a setup |
| Runtime changes | Installing or updating Claude Code, Codex or OpenCode there | Not here: no setup asks for it or grants it |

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
| `POST /api/ssh/machines/{machine}/refresh`, no body | `200` machine, also when it is offline. `409 relay_consent_required` contacts nothing |
| `DELETE /api/ssh/machines/{machine}/trust` | `200` machine, without trust in the board. The relay stays |
| `DELETE /api/ssh/machines/{machine}` | `204`. Forgets it, its directories and all consent. Changes nothing on the machine. `409 machine_busy` while a run there has not ended |

```json
{
  "id": "m…", "destination": "lab", "label": "lab", "targets": [],
  "canonical": {"user": "dev", "host": "lab.example", "port": 22},
  "state": "disconnected", "connected": false, "lastCheck": "…",
  "problem": {"code": "unreachable", "detail": "…", "guidance": "…", "remedy": "check_network", "retry": true},
  "consent": {"relay": {"granted": true, "grantedAt": "…"}, "board": {"granted": false}},
  "launch": {"allowed": false, "reason": "board_trust_required"}
}
```

- `state`: `never_checked`, `probing`, `reachable`, `disconnected`, `unsupported`
  or `action_needed`. It is not kept across restarts yet.
- `lastCheck`, `lastSync` and `nextRetry` are left out until there is one, and
  `canonical` is null without relay consent.
- `launch.reason`: `relay_consent_required`, `board_trust_required` or
  `identity_changed`. For all of them offer `authorize`.
- A refresh installs the relay again, or upgrades it, if needed: the `relay`
  consent covers that. Without the consent it does nothing.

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
| `retry` | Try again | `transfer`, `start`, `install`, `connection_lost`, `machine_changed`, `internal` |

## For the code that launches

- `sshAccess.PrepareLaunch(ctx, target)` is the only way to a remote launch. It
  fails with `ErrRelayConsent`, `ErrBoardTrust` or `ErrIdentityChanged`, reads the
  consent from disk, and contacts nothing. Call it when the run is reserved and
  again before the launch is sent.
- `sshAccess.Lease(ctx, machine)` gives the connection. The directory still has to
  pass `remote.ValidateDir` before each launch.
- Agents get their board access from the connection itself: `sshAccess` serves
  [`board.run`](SSH_RELAY_PROTOCOL.md#board-access) on each one, for the runs that
  `runs.ReserveRemote` reserved there. A launch needs a relay with
  `remote.CapabilityBoard`, and `launch.RemoteKickoff(card)` as its `system` text.
- `applicationOptions.SSH` takes the connector, for fake transports, and the
  inventory of runs that need a connection, by default none.
