# Remote runs on this computer

How Lunar launches and follows agents on SSH machines from its own side. The
machine's side is in [SSH_RELAY_SUPERVISOR.md](SSH_RELAY_SUPERVISOR.md) and what
passes between them in [SSH_RELAY_PROTOCOL.md](SSH_RELAY_PROTOCOL.md). Both
hosts expose the guarded card launch API. Production runtime adapters and the
browser folder picker are integrated separately.

## Parts

- `internal/launch`: `Controller.LaunchRemote` and `Controller.End`. Everything
  remote goes through the interface `launch.RemoteHost`: ask whether launches are
  allowed, confirm a directory, wait for the word on a launch, end a run, carry a
  decision of the user to it. Local
  adapters and tmux are never given a remote run.
- `internal/remotehost`: `Host`, which implements it. `Tick` starts what the run
  store says is needed.
- `sshAccess` in `cmd/lunar`: the user's consent and the only connections, shared
  with the setups ([SSH_SETUP_API.md](SSH_SETUP_API.md)). The host reaches machines
  through `remotehost.Access`, which it implements, and tells its connection
  manager what the live runs need (`Host.Demand`).
- `cmd/lunar/application.go` opens one of each for each data root, for the browser
  CLI and the Mac app alike. `applicationOptions.SSH` replaces how machines are
  reached.

## A run

1. **Consent.** `sshAccess.PrepareLaunch` has to allow it: the relay and the board
   trust for this machine, whose identity has not changed. It contacts nothing. A
   card that a live run holds, local or remote, is refused before that.
2. **Directory.** The machine confirms it with `path.inspect`, which may connect
   first. Lunar also checks remote tools and the selected runtime, model and effort.
   If a check fails, the launch is refused before reservation. So it is if the relay lacks capability `board.v1`, with `launch.ErrRemoteRelay` (409
   `remote_relay_unsupported`): its agents would have no `bdd` command.
3. **Reservation.** The card is held, and the exact `LaunchArgs` are stored with the
   kickoff or continuation opening. They are never built
   again: a card edited since would make them another request. The reservation also
   keeps the identity of the machine and account that confirmed the directory
   (`RemoteTarget.Identity`, from `deploy.Remote.ID`) and the board trust it was made
   under (`RemoteTarget.Trust`). Neither changes later.
4. **Launch.** The operation ID is asked about first (`operation.status`), and the
   launch is sent only if it never arrived. Lunar checks the current runtime
   selection and canonical directory on that same connection, then rechecks
   consent. A definite refusal ends the reservation as `spawn_failed`. An answer with outcome `failed` or
   `not_applied` ends the run as `spawn_failed`, with the machine's reason in its
   record; `busy` and `cancelled` are tried again. Anything else, a lost answer or
   a pending one included, leaves the run reserved and its card held. Only the
   operation's outcome settles a reserved run: `relay.status` lists a run as
   `starting` before it has a process, when its launch can still fail.
5. **Following.** This needs the relay consent only, not the board trust. Events are stored as they arrive, and `relay.status` is read every
   second for the state, the delivery of the first message and whether the relay
   still sees the agent. A lost connection marks the run disconnected and is made
   again after a minute, or at once after sleep.
6. **Follow-ups.** See [below](#follow-ups).
7. **End.** Before sending `run.stop`, Lunar saves the request against the
   original profile, machine and verified SSH identity, relay namespace, and run
   generation. The operation ID is `end-` followed by the original launch
   operation ID (`end-launch-…`). Lunar waits up to 200 ms per attempt, including
   connection acquisition, and makes a second attempt if the relay is
   unreachable. After acknowledgement, the relay finishes the graceful stop
   asynchronously. Lunar normally frees the card after it confirms exit and
   stores the final events. If some events are unavailable, Lunar records a
   notice and continues. Lunar waits for the relay to settle any follow-up already
   sent, and up to a minute for outstanding notes
   because the board refuses notes from a run that has ended locally.

While it is live its agent uses the board through the same connection, for as long as
the trust that the run was reserved under lasts ([board access](SSH_RELAY_PROTOCOL.md#board-access)). A pause of
the application closes the connections that events arrive on. A command that waits on
one of them at that moment is reported to the agent as of unknown effect. A
[sign-in](SSH_SETUP_API.md#signing-in) on that machine then ends with `connection_lost`.

A run's generation stays 1: a relay binds a run once and keeps that through its own
restarts. Without a pending stop, a relay that no longer knows a run it reported
leaves it disconnected.

## Ending a remote session

`POST /api/runs/{run}/end` returns HTTP 200 with the run after acknowledgement
or if the run has already ended. An acknowledged run can still be live.
If Lunar gets no acknowledgement after both attempts because of a transport
failure or timeout, HTTP 409 returns `remote_orphan_offer` with
`offer.runId` and `run`. The run is still live and holds the card.
A relay refusal returns HTTP 502 with
`remote_stop_refused`, the relay's `code`, and `run`. A later End can retry
an unresolved request after a refusal. End while launch is still reserved
returns a conflict.

`POST /api/runs/{run}/end/orphan` accepts `{"decision":"yes"}`,
`{"decision":"no"}`, or `{"decision":"dismiss"}` and returns the run.
Yes ends the run locally as `orphaned`, immediately frees the card and
revokes the run's board authority, while retaining readable history and
pending cleanup. No and dismiss keep the card occupied while the stop is
pending. Cleanup targets the original run in all three cases.

`run.remote.stop` is present while cleanup is pending and exposes the booleans
`acknowledged` and `orphanOffered`. A live run with pending cleanup retries
every 60 seconds. After accepting an orphan offer, cleanup retries after
60 seconds, then 90, then 135, increasing by a factor of 1.5 to a 24-hour
cap. The schedule survives quitting Lunar. On reconnection to the original
identity, Lunar retries immediately and handles due stops before polling run
status. A connection to a different identity leaves the retry schedule intact.
Lunar clears the pending cleanup when it confirms the original session
is gone, including after a remote reboot. Late replies and replay cannot
restore an orphaned run or change a replacement run on its former card.

## Follow-ups

The queue of a remote run is the local one: one message, put, replaced and withdrawn
through `Controller.Send` and `Controller.Cancel` in the run store, whether or not
the machine can be reached. `internal/runs/remote_input.go` and
`internal/remotehost/input.go` bring it to the relay
([protocol](SSH_RELAY_PROTOCOL.md#follow-ups)):

1. When `relay.status` says that this run, in this generation, `acceptsInput`, the
   message is claimed: it becomes `sending`, and a new operation ID is stored in
   `remote_inputs`. From then on it cannot be edited or withdrawn. Only the process
   that follows the runs does this, and only one message is claimed.
2. `run.input` is sent, once.
3. The relay's answer resolves the operation. If it took the message, that is never
   sent again. If it refused, the message is `queued` again, to be sent under another
   operation; after repeated refusals Lunar waits longer, up to 30 s.
4. Without an answer, after a lost connection or a restart, `run.input.void` is asked,
   as often as it takes. Until it has answered, nothing else is sent to the run.

A message is `delivered` once the event that shows it is stored here. If nothing tells
for 30 s what became of it, because the relay does not answer or is out of reach, it
is shown as `unknown`. The user can then put it aside and queue another, which waits
until the first one is accounted for. If the relay turns out never to have had a
message that was not put aside, it is queued again.

Ending a run gives up its follow-up at once, also when the machine cannot be reached
and the run goes on: one that waits is `failed` with `run_ended`, its text kept, and
one on its way is not queued again. So does orphaning it. The first message is part of
the launch and cannot be withdrawn, only put aside once `failed` or `unknown`.

A relay without `input.v1` is sent nothing: the message waits.

## Trust, requests and interrupts

`Controller.Trust`, `CancelLaunch`, `Respond`, `Interrupt` and `InterruptUnlessQueued`
take remote runs too, through `RemoteHost.Act`, and give the errors of a local run. The
routes and the page are the same. The relay does what the controller does for a local
run, on its own pane ([Decisions](SSH_RELAY_PROTOCOL.md#decisions)).

- **What is shown.** Each status brings the run's prompts, which are kept with the run
  (`Remote.Prompts`), so every process shows them. A request is offered only while the
  relay says that it can be answered and its event is stored here.
- **Out of sight.** While a run is disconnected nothing is offered or sent: 503
  `remote_unreachable`. Nothing waits for the connection either. The outstanding request
  is then `awaiting` in the view, so that the page keeps it with what was entered, and
  is offered again with the first status after the reconnect.
- **Sent once.** A decision is recorded (`remote_decisions`) before it is sent. An answer
  is claimed in the same step, across processes, so a second one is refused
  (`unconfirmed`) unless the first certainly was not delivered.
- **Lost acknowledgment.** The user is told `unconfirmed`. The process that follows the
  runs then withdraws the operation: if it had arrived, its outcome counts, and if not,
  it never will be carried out, and the request can be answered anew. The same is done
  two minutes after a process died while it waited.
- The queue is local: `unlessQueued` looks there, and the relay in its own.
- The permission mode is that of the launch, stored with the run and in its
  `LaunchArgs`. A change of the profile's does not reach runs that exist.

## When the destination leads elsewhere

The user can authorize another machine or account behind the same SSH destination.
The machine record and its directories keep their IDs, but the runs reserved before
belong to the earlier identity, and only that one can answer for them: that another
relay does not know a launch does not mean that it never arrived. Before anything is
asked or sent the connection's identity is compared with the run's, and before a
launch is sent also that of the current consent. If they differ:

- the run keeps its state and its card, `reserved` included, and is disconnected. A
  notice in its record and the log say why. Nothing is asked of the other machine.
- events of the run that the other machine sends all the same are neither stored nor
  acknowledged, and the connection they came on is closed. The transcript and its
  cursor stay as they were, for the earlier machine to go on from.
- `bdd` commands that the other machine sends for the run are refused
  (`not_authorized`), though it may be trusted with the board for runs of its own.
- `Controller.End` and a launch caught by the change fail with
  `launch.ErrRemoteChanged` (409 `remote_machine_changed`). End leaves a
  durable pending stop that retries when the original identity returns
  and is authorized again.
- the other machine cannot read the run's card or settle its queued notes. The
  notes stay with the relay that has them.
- it goes on by itself once the destination leads to the earlier machine again and
  that is authorized again. That is new trust, though, so the run stays without the
  board: its commands and the notes it had queued are refused, and a notice shows
  each such note. A launch that never arrived is not sent and ends as `spawn_failed`.

All of `deploy.Remote` counts, so a changed host name, port or user in the SSH
configuration is another identity even if the machine is the same.

## Several processes

One process per data root follows the runs: the holder of `runs/remote.lock`, which
is made with the first remote run. Other processes can reserve launches and wait
for the holder to send them. Any process can send a foreground End and can retry
if an earlier delivery's reservation expires. When the follower quits, another
takes over from the store.

## Card launch API

`POST /api/cards/{card}/run` accepts the existing launch body with `targetId`
for a registered SSH directory. Send either `targetId` or `folderId`. The target is
resolved within the page's profile. Send the permission mode shown on the page
to reject a new launch if the mode changed. The run stores the mode in effect
when it is reserved.

The first attempt checks the remote directory and readiness before reserving
the card. A known unavailable tool, runtime, model or effort returns HTTP 409
with `tool_not_ready`, `runtime_not_ready` or `model_not_offered`. An unavailable
directory returns `remote_directory_unavailable`. If a recheck after reservation
refuses the launch, the run ends with a reason in its transcript. Retrying the
same key and selections returns the original run. The existing interaction,
events and history endpoints read the synced local record.

SSH conversations follow the **Summarization** setting for the runtime that
ran them. Lunar sends synced conversation content to the selected provider
using the CLI and signed-in account on this computer. If summarization is
disabled or that CLI is unavailable here, Lunar makes no summary.

## Continuing an ended run

Resume forks the original runtime session on the same SSH target. Change agent
opens a new session there using a model from that machine's catalog and a
briefing built from locally synchronized history. Both open with an empty
composer. The source transcript and inherited history remain readable offline.

The resume and catalog endpoints use the original target and verified SSH
identity. Lunar checks relay consent, board trust, canonical directory and
support for [continuation](SSH_RELAY_PROTOCOL.md#continuation). It checks the
current permission mode against the mode shown at submission. If native Resume
is unavailable because the provider session is gone, Change agent can still use
the synchronized transcript as long as the source run remains on the relay.

The resume API accepts `targetId` only when it matches the source target.
The reservation keeps the source and exact launch arguments. Retrying the same
key returns the original continuation, including after a Lunar restart.

## Fixture entry point

`go build -tags fixture ./cmd/lunar` reads:

| Variable | Meaning |
| --- | --- |
| `LUNAR_FIXTURE_REMOTE` | `exec:<absolute path>` runs that fixture `lunar-relay` here in place of an installed one, while setups still look at the machine with the `ssh` on `PATH`; `ssh` uses SSH for all. Unset, the route below does not exist |
| `LUNAR_FIXTURE_SSH_CONFIG` | with `ssh`, the absolute path of the only ssh configuration used; required |
| `LUNAR_RELAY_ASSETS` | with `ssh`, the bundle of relays to install |
| `LUNAR_FIXTURE_REMOTE_RETRY` | delay before a lost connection is made again, such as `1s` |

| Route | Body | Answer |
| --- | --- | --- |
| `POST /api/fixture/remote/runs` | `{key, cardId, targetId, runtime, model, effort, prompt, mode}` | the run; 409 `{error, message, run}` if one was reserved or holds the card |

Directories are added, and consent is given, by the ordinary setup routes
([SSH_SETUP_API.md](SSH_SETUP_API.md)): without it a launch answers 409 with
`relay_consent_required`, `board_trust_required` or `identity_changed`. A run is read and ended by the ordinary routes, such as `GET /api/runs/{run}/events`
and `POST /api/runs/{run}/end`. The runtime is `fixture`; the package comment of
`internal/relayfixture` lists what models and words in a prompt script.

The bundle of fixture relays, for both architectures:

```sh
go run ./qa/remote/bundle -out <empty directory> -test-root /tmp/<name>
```

The test root holds the relay's state and sockets on the machine. The installed
binary goes where the ordinary one does.

Give fixture Lunar an empty `HOME` and a `PATH` without installed agent runtimes
to exercise remote launches without local runtime dependencies. The scripted
`fixture` runtime uses the fixture relay when `LUNAR_FIXTURE_REMOTE` is set.

## Checks

`node qa/remote/check.mjs` builds what it needs and takes about 40 s: setup and
consent, refusal without the board trust, launch, refusal of a second one, the agent
reading and writing the board with its `bdd` command, a connection cut mid-turn, a
restart mid-turn, a follow-up queued and edited while the machine is away, end,
folder trust and a question answered after a cut, and an agent that ends while
Lunar is away, in two directories, comparing the whole
transcript each time. It needs Go, tmux and node. Over SSH, against a disposable
machine:

```sh
node qa/remote/check.mjs --ssh-config <file> --destination <alias> --dir <absolute path>
```

`make ssh-journey` needs Docker and brings its own disposable machine: two profiles and
two directories over real SSH, cut and restarted mid-turn
([qa/remote/README.md](../qa/remote/README.md)).

The Go tests of the same flow, with a transport that loses and delays answers, are
`go test -race ./internal/remotehost` and `go test -race -run TestRemote ./cmd/lunar`.
