# SSH relay supervisor

`lunar-relay` is the program Lunar runs on a Linux machine. For each profile
installation and SSH machine record there is one long-lived **supervisor**,
shared by every folder of that profile on that machine. An SSH session never
runs the supervisor itself. It runs `lunar-relay attach`, which joins the
session's stdin and stdout to the supervisor's private Unix socket and starts
the supervisor first if none is running. When the SSH connection drops, only
the attach process ends.

The bytes on stdin and stdout are the protocol in
[SSH relay protocol](SSH_RELAY_PROTOCOL.md). The handshake is between the
controller and the supervisor; attach only copies bytes. Code:
`cmd/lunar-relay` (command line) and `internal/relay` (layout, lock,
supervisor and attach).

## Build

`tools/relay.sh` (or `make relay`) builds the relay for `linux/amd64` and
`linux/arm64` and prints the directory of the result. It needs only Go, and no
network once Go has the modules. `make build`, `make app`, `make dev-web`,
`make dev-mac` and `tools/release.sh` all run it, and
[Bundle](#bundle) says where they put what it made. Nothing is ever compiled on
a remote machine.

The relays are static binaries with no cgo, built with `-trimpath`,
`-buildvcs=false` and `-ldflags "-s -w -buildid= -X main.Version=<version>"`,
where the version is Lunar's own, from `cmd/lunar/version.go`. The caller's Go
settings that affect generated code are ignored. So one source and Go version
give the same bytes in any checkout, and a commit that does not touch the relay
does not change it. For the same reason these builds report their commit as
`unknown`; the digest in the manifest identifies them.

For one binary by hand:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-X main.Version=<version>" -o lunar-relay-linux-arm64 ./cmd/lunar-relay
```

Without `-X main.Version`, the version is `dev`. `lunar-relay version` prints
one JSON object:

```json
{"name":"lunar-relay","version":"1.0.0","commit":"ae5f372276a5","protocol":{"min":1,"max":1},"os":"linux","arch":"arm64","handoverFormat":"relay-state.v1","liveHandover":true}
```

The supervisor gives `lunar-relay/<version>` as `software` in its `welcome` and
in `relay.status`. Binaries are shared across profiles only as immutable,
versioned files, installed once per version and never written to afterwards.
The relay never writes to its own binary or that binary's directory. It starts
the supervisor from its own executable (`/proc/self/exe`), so a supervisor runs
the exact version that started it. [Installation](#installation) says how the
binaries get there.

## Bundle

A bundle is a directory of four files:

| File | |
| --- | --- |
| `manifest.json` | schema, version, protocol range and, for each target, the size and SHA-256 of the executable and of its gzip file |
| `lunar-relay-linux-amd64.gz`, `lunar-relay-linux-arm64.gz` | the executables |
| `ThirdPartyNotices.txt` | the licenses of Lunar, Go and the modules in the relays |

`tools/relay.sh` keeps bundles in `bin/relay/<key>/bundle`. The key is a hash of
everything that goes into one, so the relays are compiled once per change, and
an existing bundle is checked and used again. Builds that run at the same time
in a checkout wait for each other, and a bundle appears in one step. Those unused
for a week are removed. `tools/relay.sh --verify <directory>` checks a bundle.

| Build | Where the relays are |
| --- | --- |
| `make build`, `tools/build.sh`, `make dev-web` | Inside the executable, which can be moved anywhere. `go build -tags relayassets -overlay <file>` adds them without a file in the source tree. |
| `make app`, `make dev-mac`, a release | `Contents/Resources/relay`, under the app's signature |
| `go install ./cmd/lunar`, `go build`, `go test`, `bin/lunar-fixture` | Nowhere. Everything but SSH machines works. |

`tools/build.sh` and `make dev-web` keep the caller's `-tags` and `-overlay` from
`GOFLAGS`: they add their own tags, and merge the overlays. An overlay that
replaces something in `internal/relayassets/bundle`, where the relays go, is an
error. None of this reaches the relays, which are built from the files in the
checkout. Of the caller's Go settings, from the environment or `go env -w`, only
those for the toolchain, module downloads and caches apply to them and to the
program that packs them.

To give a build of the last kind its relays, run `tools/relay.sh` in a checkout
of the same version and set `LUNAR_RELAY_ASSETS` to the absolute path that it
prints, or to a copy of that directory. The variable takes precedence over the
relays of any build.

`lunar -check-relay` checks the relays that a command would use, prints their
source, digests and sizes, and exits without opening a board.

In Go, `relayassets.Load(Version)` (`internal/relayassets`) finds the bundle in
the order `LUNAR_RELAY_ASSETS`, executable, app. It stops at the first that
exists: a bad one is an error, not a reason to try the next. In a directory, a
link, named pipe or anything else that is not a regular file is `ErrCorrupt`, and
is never waited for. `Artifact(arch)`
describes a relay, and `Compressed(arch)` and `Binary(arch)` return its bytes
after checking them against the manifest; `Binary` also checks that it is a
static executable for that architecture, with code from the file at its entry
point. Errors are one of `ErrMissing`,
`ErrCorrupt`, `ErrMismatch` (another version, schema or protocol) and
`ErrTarget`. During development, relays that differ can have the same version,
so an installed binary has to be identified by its SHA-256 as well.

## Installation

`internal/remote/deploy` installs the relay over SSH and connects to it. Nothing
in it needs `sudo`, a package manager or a download on the machine, only `/bin/sh`
and what every Linux has, BusyBox included.

```go
plan, err := d.Prepare(ctx, target)             // looks, changes nothing
grant, err := d.Confirm(plan.ID, target)        // the user agreed; contacts nothing
session, err := d.Connect(ctx, target, grant, progress)
```

- **Consent.** `Prepare` returns what to show: architecture, version, digest,
  sizes and path. The user answers with `Confirm`, once and within 10 minutes, or
  `Decline`. The `Grant` is for one installation, machine record, destination and
  remote identity: where `ssh -G` says the destination leads, and the machine and
  account that answered. `Connect` compares both before it changes anything, and
  fails with `ErrIdentity` if one differs.
  The caller stores it with the profile (see [SSH_SETUP_API.md](SSH_SETUP_API.md)), and never copies it to another profile
  or in an export. `Connect` without a grant that covers its target is
  `ErrNotAuthorized` and does not contact the machine. The grant covers later
  versions, so upgrades do not ask again.
- **Files.** Each build has a directory of its own, which profiles share:

  ```text
  ~/.local/share/lunar-relay/        0700
    <version>-<sha256>/              0700
      lunar-relay                    0500
  ```

  Both directories must be real ones that belong to the user and are closed to
  others. Lunar refuses any other and never changes it.
- **Transfer.** `Connect` checks the installed relay's SHA-256 each time and uses
  it if it matches. If not, it sends the one for the machine's architecture,
  compressed when the machine has `gzip`. The relay is staged in its directory
  under a random name, its digest is checked, it is run once (`version`), and it
  is then linked into place, which cannot replace a file. A damaged file there is
  moved away first; one with the right digest stays, whoever put it there. So a
  relay is there whole or not at all, a failure needs no cleaning up, and a file
  that a process runs is never written to.
  Old versions stay.
- **Simultaneous installs.** A lock in `~/.local/share/lunar-relay` lets one installer
  at a time send and publish a relay, whichever version, profile or Lunar it is
  of. Others wait, and then use that relay or send their own. A version that is
  installed already is used without waiting. A lock is taken over only when its installer is gone. On the same
  machine that is told from the process, however old the lock is. From elsewhere,
  as with a shared home directory or after a reboot, it is told from the lock,
  which a working installer touches every few seconds: after five minutes without
  that it is taken over. An installer whose Lunar vanished without closing the
  connection ends by itself a minute after that Lunar has given up.
- **Errors.** A failure to connect is an `*openssh.Error`. Any other is a
  `*deploy.Error` with `Code()`, `Detail`, `Guidance` for the user, and `Retry`,
  which is set if trying again may help by itself:

| Code | Meaning |
| --- | --- |
| `not_authorized`, `plan_invalid` | No grant for this target; the plan is unknown, used, declined or expired |
| `identity_changed` | The destination leads to another host, port or user, or another machine or account answered |
| `assets` | This Lunar has no usable relay (see [Bundle](#bundle)) |
| `transfer` | The relay arrived incomplete or changed |
| `disk_full`, `permission`, `noexec`, `unsafe_path` | The machine's home directory needs attention |
| `incompatible` | The running supervisor shares no protocol version with this Lunar |
| `start` | The supervisor could not be started or reached |
| `recovery_required` | An unresolved live attempt fences ordinary startup. Inspect the attempt and relay log before recovery. |
| `install` | Anything else |

### Upgrades

Installing another version leaves the running supervisor in place. On connection
and refresh, Lunar compares its `build` with the installed one and keeps newer
releases. Lunar requests live handover when both peers support it and the builds
and state format are compatible. For an eligible older supervisor with only
`handover.v1`, Lunar calls `relay.handover`. The supervisor agrees when all run
records are complete and there is no live work, unsettled operation or other
controller. A `run.launch` or `run.stop` either was
admitted first, and then the handover is refused, or it comes after and is
answered `busy`/`not_applied` (or with its outcome, if it is a repeated one). The
supervisor then unlinks its socket at once and exits when the caller has
disconnected; the next attach starts the new version, with the same journal. If
the caller stays for 5 seconds, or work became live, the supervisor takes the
handover back.

Otherwise the session is with the old supervisor and has `UpgradePending` set.
Its conversations go on, and a `Connect` after they ended replaces it. So does
its idle exit, which is the only way for a relay from before `handover.v1`. Other
profiles have supervisors of their own and are not affected.

With no protocol version in common, `Connect` fails with `incompatible`. It leaves
the supervisor, its conversations and its journal alone, and says whether to
update Lunar or to finish the conversations with the older one. Refused
handshakes do not count as activity, so an old supervisor still exits when idle
while a new Lunar keeps trying.

### Live handover

Production Linux attach enables live handover with the artifact verifier and
inherited-lock launcher. Deployment negotiates the capability and verifies the
running build, supervisor identity, and state format before requesting a live
replacement.

| Controller and running relay | Upgrade behavior |
| --- | --- |
| Old controller, live-capable relay | The old controller ignores the optional capability and format. `handover.v1` still refuses live work. |
| Live-capable controller, `handover.v1` relay | Compare digest when available and use version equality for legacy status without a digest. Use idle-only handover when the builds differ and the running release is eligible. A busy relay keeps serving with `UpgradePending`. |
| Live-capable controller, relay before `handover.v1` | Keep serving and let ordinary idle exit make way for the new build. |
| Both live-capable | Attempt live handover for differing verified digests, eligible release order, and a known state contract for both builds. Incompatible state leaves the current relay serving and defers the upgrade without an automatic retry. |

An identical digest needs no replacement. A newer running release stays in
place. Unknown state compatibility prevents live takeover even if the
versions match. An unresolved live attempt must be reconciled before using
idle handover, attempting another upgrade or starting an arbitrary build.

#### Source preparation

The internal source handler accepts a verifier for the target and rollback
artifacts. One attached controller owns the attempt. The deadline, owner
disconnect, another same-UID attach, or explicit cancellation reopens
admission after the checkpoint writer has stopped. A prepared attempt and its
terminal phase are recorded in the journal's `live_handover` table. If the
terminal write fails after preparation, the source resumes serving and blocks
further live attempts, legacy handover, uninstall quiesce and idle exit.
Production attach configures the live handler. An attach during recovery can
start only the artifact selected by the journal under the supervisor lock.

| Work | Effect on preparation |
| --- | --- |
| Launch, stop, input, input void and user decisions | Admitted calls and their detached workers finish their current writes. Supported journal-pending commands keep their original operation IDs and are settled by existing recovery logic. A possibly delivered input or decision is never sent again. Fresh calls are refused during the fence. Duplicates and operation status can still find accepted IDs, including one admitted just before its first journal write. Withdrawal looks up existing IDs during the fence. |
| Agent bdd commands and board synchronization | Already accepted calls can finish. New agent bdd calls receive a retryable refusal before the relay forwards or queues them. Queued notes retain their original delivery IDs. An arbitrary board write with an uncertain outcome, or a possibly delivered note that could not be queued, prevents preparation because the source cannot prove the write has settled. |
| Setup and sign-in | Active setup changes must settle by the deadline. A pending setup record that cannot be settled, or an active connection-owned sign-in, defers preparation. |
| Run polling and streams | The source waits for an admitted poll and its asynchronous readers, then copies events through a captured run-store sequence for each unsealed stream. The runtime and tmux continue, so later output remains available from its original source. Event readers may consume the finite journal prefix. Acknowledgements park during the fence and resume on cancellation, or the controller can resume at its own durable cursor after reconnecting. |
| Storage and unknown work | An unhealthy journal, a failed checkpoint, or an unsupported pending operation prevents preparation. Successful event pages retain their original sequence and source keys if a later page fails. The next poll continues from the last committed page. |

#### State contract

`relay-state.v1` denotes the entire bidirectional compatibility bundle
below. Each participating artifact must explicitly attest the bundle it
supports. Establish the attestation with the actual stored state and runtime
mix. The SQLite tables have their own initialization and migration logic,
so opening a database to guess compatibility can already change it. A live
upgrade under `relay-state.v1` permits only additive migrations that let the
previous release continue to read and write both stores through rollback.
For example, adding a column to `live_handover` would break older positional
inserts. Changes that break this contract require a new state format, which
defers the live upgrade.

| Surface | State that must survive |
| --- | --- |
| Run store, `runs/db.sqlite` (`internal/runs`) | `runs` and `events`, persisted interactions, input and send claims, opening sends, withdrawals, user answers and decisions, and lineage. Preserve run/card/request bindings, runtime session IDs, state, sequences, source keys, and any recovery-relevant cursor. |
| Event and command journal, `journal.db` (`internal/relay/journal`) | SQLite database and rollback sidecar, `streams`, `events`, `source_keys`, `operations`, `operation_targets`, `board_copies`, `board_notes` and `live_handover`. Preserve generation, cursor token, sequence and acknowledgement floor, source-key deduplication, sealing, exact command outcomes and launch-bound pending work. Preserve note IDs, delivery order and offline copy state. |
| Worker and tmux identity | Same private socket, server PID and start time, session and pane IDs, pane PID, worker PID and start time, and per-run claim file (PID and start time or `fenced`). Reconcile against those identities without restarting, killing, reparenting or relaunching a run. |
| Runtime adapters | Preserve Codex effective home and fork files in `runs/codex/<run>/`, rollout JSONL and serialized observation cursor, including session, dialogue/decision identity and event deduplication. Preserve OpenCode's `runs/opencode/<run>/` state, credential, authenticated loopback process and session/event API, including sent-decision evidence. Adapter hook or event producers and parsers must remain compatible with already-running workers. Unsupported runtime state prevents takeover. |
| Agent-side bdd | Keep `bdd/<run>/bin/bdd`, the absolute executable embedded in its script, `LUNAR_BDD`, and the private no-board workspace. Keep the referenced executable installed until nothing uses it, even after rollback or another upgrade. Preserve `session.json` socket, run, generation and token, and the local bdd request/answer protocol. Keep token validation and board routing scoped to that live run. |
| Namespace and sockets | Preserve the private root, `identity.json`, UID and lock inode. Keep the established locations of `relay.sock`, `link.sock`, `bdd.sock`, and the tmux socket, including layouts redirected under the temporary root. The recovery holder recreates its listeners safely. |
| SSH forwarding | Preserve the stable `lunar-auth` path in live processes' environments. Forwarding availability is re-established with a fresh validated attach using the same UID/profile checks. Existing proxy streams can close and forwarding can be unavailable until reconnect. The old attach's endpoint or credential is never copied into a handover record. |

#### Admission and recovery

1. The source checks identity, the installed target and rollback artifact,
   state compatibility, and storage health. It reserves one attempt under the
   command and connection admission gate. Refuse if another controller is
   attached or handshaking, or if launch, input, stop, decisions, board
   requests, setup, sign-in, or other side effects cannot safely drain.
2. While preparing, the source fences new side effects, including background
   work that writes or sends to a pane. Run processes continue independently.
   Finish in-flight effects with durable certainty or refuse before release.
   Park recorders, flush state, and persist the exact key, deadline and
   `prepared` phase before replying. Read-only status remains available.
   A cancel, expiry or owner disconnect before the commit point records a
   terminal `cancelled` or `expired` phase once source-side resumption is
   safe and reopens the gate. If the source dies before release commits, only
   a fresh instance of that exact source artifact may recover a durable
   prepared attempt. It records `rolled_back` on successful recovery.
3. Under the gate, the source rechecks ownership, deadline, installation,
   compatibility and drain, then durably records `released`. This is the
   commit point. The source stops listeners, workers and writes before the
   successor gets permission to use the state. The namespace flock excludes
   unrelated starts throughout the transition. A private marker on its own
   cannot fence a legacy binary that ignores it. A design that passes a held
   flock descriptor must preserve the lock inode and avoid the existing
   explicit `LOCK_UN` cleanup on the shared descriptor. If exclusive startup
   cannot be enforced against ordinary attach, restart and uninstall paths,
   the live path must stay disabled.
4. The authorized target validates the release record, then records
   `starting_target` and verifies the database inodes, schemas and SQLite
   version fields captured during drain. Both builds must also attest
   `relay-state.v1` for the runtime and local client formats. After the first
   fingerprint check, recovery applies the journal schema and opens and
   migrates the existing run store. It records any changed fingerprint before
   reconciliation and checks it again before readiness. SQLite may recover
   its own interrupted transactions. Recovery never restores a database
   snapshot.
5. Restore run and worker bindings, reconcile journaled operations, resume
   recorders at durable cursors, and restore listeners before recording
   `recovered` or `rolled_back`. A claimed delivery is never resent merely
   because its acknowledgement was lost.

#### Reconnect and recovery limits

On a fresh authenticated connection, `relay.status` exposes an unresolved
reservation and `relay.handover_live` can query its exact result. The controller
compares the peer's identity and instance, status build and format, journal
health, and the exact recorded holder. An unrelated peer, including a newer
supervisor, gives no permission to start another process. A transport error or
missing readiness reply leaves the outcome ambiguous. After verifying a
healthy holder, use `confirm` on that connection to retire the reservation.
The acknowledgement is durable and idempotent. Until it is recorded, idle
handover, another live prepare and uninstall stay fenced. After rollback, a
fresh automatic prepare for the same two digests returns
`handover_retry_required`. An explicit retry may set `retryFailed` on a new
prepare. A different target digest uses the normal eligibility checks.

If no supervisor answers, `InspectLiveRecovery` checks the journal only after
acquiring the namespace flock. `ErrLocked` means to leave the holder alone
and reconnect within a bounded wait. The PID written to the lock file is
diagnostic. A slow peer, an unlinked socket, and an expired controller
deadline give no authority to replace the holder. Once the lock is free,
`RecoveryArtifact` identifies the only eligible executable. `ResumeLive`
rechecks the binding, phase and artifact after acquiring its own flock.

| Durable phase with the flock free | Next action |
| --- | --- |
| `prepared` | Restore a fresh instance of the verified source. Release never committed. |
| `released` | Start the verified target. Its startup has yet to begin. |
| `starting_target` | Restore the verified source if it can read the existing shared state. |
| `recovered` or `rolled_back`, awaiting confirmation | Restart the exact recorded build once if its process exited. |
| `starting_source`, `restarting`, or `recovery_required` | Inspect the relay log, stores, and retained artifacts. Automatic startup is fenced. |

The launcher has a bounded readiness wait. If it loses the result, its flock
descriptor closes and any running child retains its own copy. A recovery
attempt records its startup before reconciliation to prevent restart loops.
If the target fails after recording the migrated fingerprint, the source can
verify the migrated stores and roll back. The two databases and the fingerprint
update cannot commit together. A crash after a migration commits but before the
new fingerprint is recorded leaves a mismatch and leads to `recovery_required`.
If schema compatibility cannot be established, the reservation is marked
`recovery_required` when the journal permits. An unreadable or missing journal
also fences ordinary startup after live handover participation. Keep both
artifacts and the namespace intact for diagnosis. Only an operator can resolve
an unreadable journal, incompatible state, unavailable source artifact, or
exhausted recovery attempt. Avoid resetting either store or removing the
namespace lock.

#### Local fixtures for the implementation

Run `go test ./internal/relay -run '^TestLiveSupervisorReplacement$' -v`
with tmux installed. The test starts a replacement process under the inherited
namespace lock and uses a disposable relay home and synthetic agents. Add
`-race` to exercise the same path with the race detector.

The internal path accepts a verifier and a target launcher through
`LiveHandoverOptions`. `VerifyLiveArtifacts` checks both versioned executables
before a drain and `VerifyLiveArtifact` checks the selected recovery executable.
The launcher passes the held flock descriptor to the target, which calls
`relay.RecoverLive` before reporting readiness. The production deployer reconnects
and checks the journal and serving supervisor to confirm replacement or rollback.
An unresolved attempt fences ordinary startup.

The replacement fixture covers success, launcher loss in the ownership gap,
an unsupported target runtime during reconciliation, and a successful target
whose readiness pipe closes without a reply. Fresh controllers discover and
confirm the surviving build. The fixture checks one lock owner, unchanged
pane identities and tokens, event replay from the original cursor, and a
follow-up input sent once. `TestLiveRecoveryWithoutSource` covers an interrupted
prepare, missing journal, incompatible store version, and exhausted source
recovery. `TestLivePreflightAndReleaseRefusalKeepSource` covers both artifact
verification gates and a failed release journal write. The deploy fixture `TestConfirmLiveRecoveryOnReconnect`
covers a lost confirmation response and rejects a newer or unhealthy peer.
On Linux, point `LUNAR_RELAY_VERIFIER_TEST_BINARY` at a `dev` build for that
architecture and run `go test ./internal/relay -run ^TestVerifyLiveArtifact$`
to exercise the executable and metadata checks.

The protocol unit fixtures exercise compatibility, bindings, deadlines, and
competing controllers. The existing `TestUpgrade`, `TestUpgradeFromBeforeHandover`,
`TestHandover` and `TestHandoverAndLaunches` cover the legacy behavior.
Downstream takeover fixtures should cover these transition points.

- Hold a worker live with an outstanding input, an unacknowledged journal
  event and a queued board note. Compare run, worker and pane identity across
  supervisors. Resume from the old cursor, settle the input once, and deliver
  the queued note once under its original ID and order. Execute the existing
  bdd shim and verify the stable auth path receives only a fresh valid binding.
- Race two controllers and an ordinary attach with prepare and release.
  Assert that a competing call cannot alter the reservation, and that no
  unrelated starter takes ownership during release or recovery.
- Drop replies after durable prepare, release and recovery. Kill each
  participant immediately before and after the release record. Check expiry,
  cancellation, exact-target recovery, exact-source rollback, and refusal
  when storage or compatibility cannot be verified. Assert there is at most
  one writer and that a legacy starter cannot bypass the fence.
- Vary source instance, profile, machine, artifact digest, format, attempt
  ID and executable lookup. Check that stale or malformed requests leave the
  live session usable and that legacy peers still take the idle-only path.

## Attach contract

The controller runs this fixed command over SSH, with no other input:

```text
<path-to-versioned-binary> attach --installation <installation-id> --machine <machine-id> [--hint <hint>]
```

- `installation` and `machine` are the IDs of the `hello` identity, and each
  must pass `remote.ValidID`.
- `hint` is optional and must already be `relay.SanitizeHint(profileName)`:
  1 to 24 bytes of lowercase ASCII letters, digits and single inner dashes.
  attach refuses any other hint rather than clean it up.
- SSH passes the remote command to the user's shell as one string. Every
  argument above is drawn from characters no shell changes, so the command
  needs no quoting and carries no user text. The binary's path must be from
  the same alphabet plus `/`.

The rest of the flags are for tests and diagnostics: `--idle` (default
`10m`) and `--start-timeout` (default `15s`).

Before the handshake, attach writes nothing to stdout. A failure before the
supervisor is reached is a message on stderr and one of these exit statuses:

| Status | Meaning | What the controller does |
| --- | --- | --- |
| 0 | The connection ended normally | Nothing |
| 1 | The stream failed after the supervisor was reached | Reconnect |
| 2 | Malformed command line, such as an invalid ID or hint | Fix the controller; retrying does not help |
| 3 | Refused: a relay path is not private to the user, records another identity, or is too long | Show stderr; the user fixes the path |
| 4 | No supervisor could be reached in `--start-timeout` | Retry later and check `relay.log` |
| 5 | A live upgrade reservation requires recovery | Keep the namespace and both binaries and inspect the attempt |

Once the handshake runs, failures are the protocol's own (for example
`wrong_profile` from a supervisor of another identity).

### SSH agent forwarding

Lunar uses the system OpenSSH client and its forwarding settings. When the
remote OpenSSH session gives attach an `SSH_AUTH_SOCK`, attach passes the
path in a local prelude on the private `link.sock`. The prelude is a one-byte
length followed by the path, with zero length when no agent is available.
The supervisor checks the local peer UID and validates the controller's
handshake before enabling the endpoint. The prelude stays on the remote host.
The relay stores no agent credentials and uses only Unix sockets for this path.

New tools started with forwarding enabled get the relay's private
`lunar-auth` path. That path stays the same across reconnects for the same
installation and machine. The latest validated attach through `link.sock`
supplies the endpoint. Disconnecting, replacing the attachment or shutting down
the supervisor closes its agent streams. A reconnect without agent forwarding
leaves the socket unavailable and starts new tools with `SSH_AUTH_SOCK` unset.

A process keeps the environment it started with. Processes started with the
relay's stable path can open it again once forwarding resumes. A process
started without the variable or with a pre-upgrade OpenSSH path needs a new
launch to pick up the stable path. A new attach can still connect through
`relay.sock` to an older supervisor while it finishes live work. Forwarding
through the stable path becomes available once the upgraded supervisor starts.

## Layout

Everything a relay keeps is under the connecting user's home directory, named
by a **key**: 16 lowercase base32 characters from a SHA-256 of the
installation and machine IDs (`relay.Key`). The key depends on nothing else, so
renaming a profile or an SSH alias never starts a second relay. The hint is
display text only. It appears in the process listing as
`lunar-relay: <hint>-<key> serve ...` and in the log, and never in a path.

```text
~/.local/state/lunar-relay/            0700
  <key>/                               0700
    lock                               0600  flock held by the live supervisor; holds its pid
    identity.json                      0600  installation, machine and key
    relay.log                          0600  supervisor output; moved to relay.log.1 past 1 MiB
    journal.db                         0600  events, command outcomes, and the offline copies and notes (SQLite); journal.db-journal while writing
    runs/                              0700  the run store (db.sqlite) and the claims of its processes
    bdd/<run>/                         0700  a run's bdd command, and its token in session.json (0600)
    relay.sock                         0600  the compatibility socket for the relay protocol
    link.sock                          0600  the local attach prelude and relay protocol
    lunar-auth                         0600  the forwarded agent while available
    bdd.sock                           0600  where the bdd commands ask
    tmux/                              0700  the relay's tmux namespace
      tmux.sock                              the private tmux server's socket (tmux -S)
```

Unix socket paths are limited to 107 bytes on Linux. If `relay.sock` or
`tmux.sock` would be longer, all sockets move to
`/tmp/lunar-relay-<uid>/<key>/`, and both of those directories must be the
user's alone with mode 0700. If even that is too long, attach exits with 3.

Every relay directory and file must belong to the user, must not be a symbolic
link, and directories must have mode 0700. `lock`, `identity.json`,
`relay.log` and `journal.db` must be regular files: a directory, named pipe, socket or device
there is refused. These files are opened with `O_NOFOLLOW` and `O_NONBLOCK`
and checked again after the open, so the relay never waits on what it finds.
The relay creates what is missing. It never changes or takes over a path that
fails these checks: attach refuses at once, before starting a supervisor, with
exit 3 and the path on stderr. Supervisors refuse socket connections from other
users (`SO_PEERCRED`), and attach refuses a socket served by another user. A
state directory whose `identity.json` names another installation or machine is
refused as well. The supervisor's handshake also rejects a `hello` for another
identity.

## Supervisor lifecycle

- **Start.** attach connects to the socket. When nothing listens there, it
  starts `lunar-relay serve` from its own binary, in a new session (`setsid`),
  with stdin from `/dev/null`, output to `relay.log`, and `SIGHUP` ignored, and
  waits for it to report on a pipe. The supervisor takes the lock without
  waiting, records the identity, removes any socket left at the path, listens,
  and then reports `ready`.
- **Concurrent starts.** The lock decides. A supervisor that loses reports
  `locked` and exits; its attach retries connecting, backing off up to 200 ms,
  until `--start-timeout`. Every concurrent attach of one profile reaches the
  same supervisor.
- **Dead supervisor.** The kernel frees the lock however the process ended.
  The next attach finds the socket refusing connections, starts a successor,
  and the successor replaces the stale socket. A new supervisor has a new
  `instance` ID.
- **Removed socket.** If something such as a temporary-file cleaner removes or
  replaces the socket, the supervisor notices within a quarter of the idle
  time (at most 15 s) and listens again at the path.
- **Handover.** See [Upgrades](#upgrades).
- **Idle exit.** A supervisor exits after `--idle` with no attached controller,
  no handshake in progress, and no live work. Live work means that its private
  tmux server answers on `tmux.sock` (a doubt counts as live), a command is not
  settled, or a run is live or its last events are not all in the journal. To exit,
  it first unlinks its socket, so that new attaches start a successor. It
  keeps serving its backlog for 100 ms, then closes its listener and waits for
  its accept loop to finish, so that a connection accepted at that moment is
  counted. It stays if a controller arrived in that time. Only then does it
  release the lock.
- **Live work survives.** The supervisor never ends the tmux server or its
  sessions: not on idle exit, `SIGTERM` or `SIGINT`, nor when it dies. A
  successor finds them on the same private socket.

A system that kills every process of a user when their last session ends
(systemd-logind `KillUserProcesses=yes`, or no lingering for the user) also
ends the supervisor. Most distributions do not do this by default.

## Journal

`internal/relay/journal` records each run generation's events, whether or not a
controller is attached. Code that runs agents in the supervisor gets it from
`Supervisor.Journal()`:

- `Create` starts a run generation's stream. It is safe to repeat.
- `Append` adds events, all or none, and returns once they are on disk. A source
  key the stream has had is skipped, also after its event was deleted, so a
  recorder that starts over after a restart repeats nothing. **On an error the
  recorder must append the same events again before any later one.**
- `Seal` ends the stream, after the run's last event. Subscriptions then finish.
- `Begin` records a command by its operation ID before it is performed and
  `Finish` its certain outcome. A retry gets the first outcome, or pending. An
  operation that was pending when the relay died stays so: `Pending` lists them
  for the successor to settle.

Events are numbered from 1 per run generation, without gaps, and cursors are
bound to the stream by a random token, so one from a lost journal is refused.
Pages are read from disk as the controller acknowledges earlier ones. However
many runs a connection subscribes to, one page at a time is read ahead of its
window: at most `eventWindow` and one more pages of up to 512 KiB, or one larger
event each, are in memory for it.
An event of more than 16 MiB (less 2 KiB) on the wire is refused by `Append`.

Events are deleted only when a controller acknowledges them, and the space goes
back to the disk. Source keys stay until the stream is sealed, and streams and
operations stay for good; they are small. Nothing unacknowledged is ever
deleted. When less than 32 MiB is free, `Append` fails with `ErrLowDisk`,
leaving room to record acknowledgements; any other failure is `ErrStorage`.
Both show in `relay.status`. A failed append shows until every entry of it is
recorded or its stream is sealed, or, for low disk, until there is space.
Acknowledgements, repeats and other events that are written meanwhile do not
hide it. A supervisor whose journal cannot be opened still starts, reports it as
`failed`, and tries again at each use. It never replaces a damaged journal.

A process killed while writing leaves a rollback file that the next open
applies, so every confirmed event is kept and no part of an unconfirmed one.

## Agents

`internal/relay/agents.go` runs agents with the run store and controller Lunar
uses for local runs (`internal/runs`, `internal/launch`), in the relay's state
directory and on its private tmux socket. No board is read or kept here: each run
stands in for its own card, and `launch.Controller.LaunchPrepared` starts it
from the launch's fields alone. The machine needs `tmux` and
procps, as `/bin/ps`. Readiness checks that `ps` and runs use no other, whatever
is on the PATH.

- **Always driven.** The supervisor reads and drives live runs every 500 ms and
  compares them with tmux every 2 s, attached or not.
- **Recording.** A run's events go to its run store first and are then copied to
  the journal in order, one for one, so the journal's last seq says where to go
  on after a failure or a restart. An event too large for the protocol becomes a
  notice. The stream is sealed once the run has ended and its last events are
  in. The run store keeps its own copy of the events, also after they were
  acknowledged.
- **Commands.** `run.launch`, `run.stop` and `run.input` are begun in the journal before
  anything is done, and finished with a certain outcome only. What a relay that
  died left pending, its successor finds out from the run store: a launch without
  a run had no effect; one with a run is that run; a stop is carried out; a message is
  claimed in the run store before it is written, so one that was not claimed is
  withdrawn and one that was is never written again.
  A bound stop (`end-` plus the launch operation ID) is acknowledged as
  pending once it is journaled. The supervisor drives it asynchronously
  and recovers the original launch binding from the journal on restart.
- **Directory.** A launch runs in exactly the directory named, which must be the
  canonical path of an existing one that the user can enter and list. It is
  checked before anything is reserved and again, by inode, by the process in
  the pane. Anything else is refused; there is no fallback.
- **Ends.** A run ends as `exited` only once its process is confirmed gone. One
  that lost its pane and still runs is `disconnected`, and its events still
  count. A bound stop checks the original launch operation and run generation
  and stops only that run's pane and process. After a reboot
  the next supervisor finds both gone and reports `exited`; it restarts nothing.

### The bdd command

Each run gets a `bdd` of its own, first in its `PATH`; `$LUNAR_BDD` is its absolute
path, for a shell whose startup files change `PATH`. It is a script that runs
`lunar-relay bdd <directory>`, which passes the arguments, and stdin once bdd
reads it, to the supervisor over `bdd.sock`. The supervisor asks the controller that
attached last and serves [`board.run`](SSH_RELAY_PROTOCOL.md#board-access). Output,
stderr and exit status are bdd's own. Of the board only what [Offline](#offline) lists
is kept on the machine.

- **Bound to the run.** `session.json` holds a random token of the run. The supervisor
  checks it, and that the run is live, before it takes the command. It is on no
  command line and in no environment or log. It lasts as long as the run, through
  reconnects and new supervisors, and is removed when the run's record is complete.
- **Asked from the run.** All agents of a machine run as one user, so one can read
  another's token. The supervisor therefore also takes the PID of the process that
  connected from the kernel, and refuses it unless the run's own process, as recorded
  when the run started, is among its ancestors or leads the terminal session of one.
  Another run's command or token is refused when an agent of this or another profile
  uses it, so changes are recorded as those of the run whose session asked.
  A command that a daemon outside the pane starts for an agent is refused as well:
  a runtime must start its tools below its own process.
- **The trust unit is the account.** The user trusts the whole remote account with the
  profile's board. The checks above keep runs apart in ordinary use; they are no
  boundary against a hostile program of that account. Unix does not protect processes
  of one user from each other: one that sets out to can debug an agent's process, type
  into its pane through the tmux server, or replace the supervisor, and so act as a
  run of this or another profile that has access. The recorded actor is therefore a
  record of what happened, not proof against such a program. Only a separate user for
  each run would prevent that.
- **Without Lunar.** With no controller attached a command waits 15 s and then fails,
  except for those under [Offline](#offline).
- **Failures** that are not bdd's are one line on stderr and exit 1 (2 if the command
  is over a limit). It says either that nothing was done, or that it is unknown
  whether the command took effect, as when the connection is lost before the answer.
  Such a command is never repeated by itself.
- **Other trackers.** The command never looks at one on this machine. `BDD_WORKSPACE`
  names a place where any other `bdd` finds a file that is no database and fails.
  Without that file it would go on to the directories above.
- **Limits.** 64 clients, 12 commands at once, 4 of one run; others wait.

#### Offline

With no controller attached for 2 s, or if it does not answer, these commands of a run
still work. All others fail as above, with nothing done, and none is put off.

| Command | Without Lunar |
| --- | --- |
| `bdd prime`, `bdd show <own card>`, with or without `--json` | Answered from a copy. stderr says from when it is. JSON stays one object and gets a field `lunar`: `stale`, `as_of` and, for the card, `pending_notes`. The text of `show` ends with the pending notes |
| `bdd note <own card>`, inline or with `--stdin` | Queued, exit 0. stderr says that it is pending, and `--json` gives `id` null, `pending` true and the `operation` |

- **Copy.** Read with [`board.context`](SSH_RELAY_PROTOCOL.md#offline-copies-and-notes)
  before the agent starts (for at most 5 s; the launch goes on without it), on each new
  connection, after the run's commands, and every minute while connected. It holds the
  run's own card and what `prime` prints, which includes required runes and memories
  and lists no card. It is dropped when the run ends or the controller refuses the run, so
  after trust was taken back nothing is answered offline, and the run does not get it back
  with new trust: that takes a new session. A relay that is not connected
  cannot know that yet.
- **Notes.** Every note on the own card has an operation ID from the start. If its answer
  is lost it is queued under that ID, so it is never "unknown" whether it was added. Notes
  are sent one at a time in the order written, by whichever supervisor runs, before any
  other command of the run. While one cannot be delivered, though Lunar is connected, other
  commands of the run fail with nothing done, as any of them could write a note that would
  pass it; `prime` and `show <own card>` still work and say that notes are pending. 1000 notes or 32 MiB can wait for each run; more, or a full
  disk, is an error and nothing is kept.
- **Refused notes.** A note that will never be added is not dropped silently: the agent's
  next command says so on stderr, once, and Lunar puts it with the note's text in the
  transcript.
- **Ended runs.** Notes that wait when a run ends are still sent. `relay.status` counts them
  (`pendingNotes`), and Lunar puts off recording the end for up to a minute while there
  are any. Once it has recorded the end it refuses them.

Both are in the relay's `journal.db`, by run, and so belong to one profile on one machine.
The run's token is in neither.

The ordinary relay supports OpenCode 2.5.1 or newer and registers it in `cmd/lunar-relay/adapters.go`.
Each conversation runs its own authenticated loopback server in the target
directory using the SSH account's OpenCode configuration. The relay keeps
the server credential and adapter state under `runs/opencode/<run>/` in
the profile's private state directory. Final transcript collection removes the
credential and retains the API version marker and session ID.

The ordinary relay also registers Codex in `cmd/lunar-relay/adapters.go`.

## Environment

sshd runs no login shell for a command, so the PATH that it gives the relay often
lacks what a terminal finds. The relay reads no shell startup file. It sets its
own PATH (`internal/readiness`), which `launch.Adapter`s and tmux panes then
use, to:

1. the directories of `LUNAR_TOOL_PATH`, if the SSH session has it;
2. the inherited PATH, in its order;
3. just before the first system directory of that: `~/.local/bin`, `~/bin`,
   `~/.opencode/bin`, `~/.bun/bin`, `~/.npm-global/bin`, `~/.local/share/pnpm`,
   `~/.volta/bin`, `~/.local/share/mise/shims`, `~/.asdf/shims`, the Node versions
   of nvm, newest first, and `/home/linuxbrew/.linuxbrew/bin`;
4. the system directories, `/usr/local` included, and `/snap/bin`.

A tool elsewhere is found through a link in `~/.local/bin`, with one to its
interpreter if it is a script. The PATH is composed again before each launch and
readiness check, so an installation needs no restart of the relay.

`runtime.readiness` runs the CLIs in the environment that a new pane would have
(`runs.PaneEnv`). A tmux server keeps the environment it was started with, so
with one running that is the server's, with PATH, HOME, `CLAUDE_CONFIG_DIR`,
`CODEX_HOME`, `XDG_CONFIG_HOME` and `XDG_DATA_HOME` from the relay's own. So are
the variables in tmux's own `update-environment`, such as `SSH_AUTH_SOCK` and
`KRB5CCNAME`; the list is read from the server, as it depends on the version. One
of these that the relay does not have is unset. An API
key that the SSH session has gained since then is in neither. If the server does
not tell its environment, the runtimes are not asked and are `unknown`. A runtime without
an adapter in this relay is reported as `unsupported` once all else is right.

A [sign-in](SSH_RELAY_PROTOCOL.md#sign-in) runs in the same environment, but for
`DISPLAY` and `WAYLAND_DISPLAY`, which it lacks, and `BROWSER`, which is `true`: no page
opens on the machine's own screen. If the tmux server does not tell its environment, no
sign-in starts, as the account might be stored where agents do not look. The relay ends
the CLIs of all sign-ins before it exits.

## Changes to tools

`setup.apply` installs or updates one tool, after the user confirmed it, on Ubuntu
20.04, Debian 10 or later, and systems whose `/etc/os-release` says they are like
them. The methods were checked against the vendors' pages on 21 December 2026:

| Tool | Installed by | Updated by |
| --- | --- | --- |
| Claude Code | `https://claude.ai/install.sh` | `claude update`, or npm for a copy of npm |
| Codex | `https://chatgpt.com/codex/install.sh` | The same, or npm for a copy of npm |
| OpenCode | `https://opencode.ai/v2/install --version 2.5.1 --no-modify-path` | The v2 installer or the owning package manager. For OpenCode 1 the relay gives manual migration steps |
| tmux | `apt-get install tmux=<version>`, after `apt-get update` | The same, unless agents run in it |

- The installers are for the user alone and need no privileges. They are downloaded
  whole with curl, over HTTPS only, before any of it runs. No shell startup file
  gets a line, as the directories they use are on the relay's PATH; the user's
  terminal may lack them.
- tmux needs root, so the relay installs it only if it runs as root itself. It never
  runs sudo. The plan, and so its digest, has all packages that `apt-get -s` says
  would be installed, each with its version and architecture. If it says nothing that
  the relay understands, or if a package that is there already would change or go,
  the plan is left to the user. After
  `apt-get update` the relay plans again, and goes on only if the plan is the same.
  A simulation holds no lock, so the installation has a `DPkg::Pre-Install-Pkgs`
  hook too. apt-get runs it with its lock held and its decision made, before dpkg
  starts. Unless the packages, versions and architectures are exactly those of the
  plan, the hook stops apt-get, and the outcome is `plan_changed`.
- A copy of npm is updated by `npm install -g --prefix <prefix> <package>@latest`,
  where the prefix is the one that the copy is in. The runtime's own updater would
  use the prefix of npm's settings, which can be another. The plan shows the prefix,
  and permissions are checked there. If npm does not confirm that it would use it, or
  the copy is not of the expected package, the plan is left to the user.
- The programs have no terminal and no input to ask for a password with.
- What pnpm, Bun, Homebrew, Snap, Volta, mise, asdf or apt own, npm packages in a
  directory of someone else, and what cannot be told are left to the user, with the
  command where there is one.
- One change of a tool runs at a time for all relays of the user, by a lock,
  `setup-<tool>.lock` in `~/.local/state/lunar-relay`. The lock file names the
  process group at work, so that an installer that outlived its relay counts.
- After 15 minutes, or when the relay is stopped, the program is told to end, and
  killed 10 s later.
- Afterwards the relay looks for the tool as an agent would find it. If tmux does not
  tell its environment, it does not ask a runtime, and the outcome is `unverified`.
  So it is if the program ended well and the tool does not tell its version.

## Fixture build

`go build -tags fixture ./cmd/lunar-relay` is a disposable relay for integration
tests. Its only runtime is a scripted program in a real pane
(`internal/relayfixture`, whose package comment lists what a model name and
the words of a message make it do), offered as `fixture`, `claude`, `codex` and
`opencode`. It keeps everything, home directory, state and sockets, under a test
root: a directory directly in `/tmp`, private to the user, created when absent.
Without one it exits with 3 and writes nothing. The root comes from
`LUNAR_RELAY_TEST_ROOT`, or, as SSH passes no environment, from the build:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -tags fixture -ldflags "-X main.testRoot=/tmp/lunar-it-1" -o lunar-relay-fixture ./cmd/lunar-relay
```

To clean up, stop every run with `run.stop`, end the supervisor whose pid is in
its `lock` file, and remove the root. `ps` shows a scripted agent with the
argument `lunar-relay-fixture-agent`. [SSH_REMOTE_RUNS.md](SSH_REMOTE_RUNS.md) has
the matching build of Lunar and a check of both together.

## Operations served

This version serves `relay.status`, which returns its instance, its software and
build, its runs and the state of its journal; `run.subscribe`;
`operation.status`; under capability `paths.v1`, `path.inspect` and
`path.complete`; under capability `handover.v1`, `relay.handover`; under
capability `readiness.v1`, `runtime.readiness`; and, under
capability `runs.v1`, which only a relay with runtimes has, `run.launch` and
`run.stop`. Such a relay also announces `input.v1` for `run.input` and
`run.input.void`, and `interaction.v1` for `run.trust`, `run.respond`,
`run.interrupt` and `operation.withdraw`. It announces `board.v1` too, and then
calls the controller, with
`board.context` and `board.note` only if that announces `board.sync.v1`. It takes frames of up to 16 MiB. Every other op is answered
`unsupported_op` with outcome `not_applied`. The relay looks ops up in a fixed
table and never runs anything a peer sends.

### Uninstall

The controller uses the installed relay binary to run the uninstall command
over authenticated SSH. It verifies the saved SSH route and host, and the
command independently checks the original account, home and host before
looking up the installation and machine namespace.

If a supervisor holds the namespace lock, the command asks it to quiesce with
`relay.quiesce_uninstall`. The supervisor refuses while it has other
controllers, active work or unsettled records. After it exits, the command
holds the namespace lock and checks for private tmux activity, live runs and
unsettled journal records again. The state directory is renamed before deletion
so an interrupted cleanup can resume while attach and serve refuse to recreate
the namespace. The command removes the namespace's stale sockets and state.
The shared binary and other namespaces and tmux servers stay in place.


## Tests

`go test ./internal/relay ./cmd/lunar-relay` runs every check on Linux or
macOS, each test in a disposable home directory under `/tmp`. The
`cmd/lunar-relay` tests run the test binary as `lunar-relay`, so attach spawns
real supervisor processes from it. Root-only checks run as root: another
user's directories, lock or socket. For the Linux run, build the tests with
`CGO_ENABLED=0 GOOS=linux go test -c` and run them in a disposable container
that has tmux, with `--init --network none`.
