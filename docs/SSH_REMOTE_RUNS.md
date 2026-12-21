# Remote runs on this computer

How Lunar launches and follows agents on SSH machines from its own side. The
machine's side is in [SSH_RELAY_SUPERVISOR.md](SSH_RELAY_SUPERVISOR.md) and what
passes between them in [SSH_RELAY_PROTOCOL.md](SSH_RELAY_PROTOCOL.md). The
product does not offer remote runs yet: only fixture builds can start one.

## Parts

- `internal/launch`: `Controller.LaunchRemote` and `Controller.End`. Everything
  remote goes through the interface `launch.RemoteHost`: ask whether launches are
  allowed, confirm a directory, wait for the word on a launch, end a run. Local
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
   first. While it does not, nothing is reserved and the launch fails. So it does if
   the relay lacks capability `board.v1`, with `launch.ErrRemoteRelay` (409
   `remote_relay_unsupported`): its agents would have no `bdd` command.
3. **Reservation.** The card is held, and the exact `LaunchArgs` are stored as the
   kickoff's wire text, `launch.RemoteKickoff` among them. They are never built
   again: a card edited since would make them another request. The reservation also
   keeps the identity of the machine and account that confirmed the directory
   (`RemoteTarget.Identity`, from `deploy.Remote.ID`) and the board trust it was made
   under (`RemoteTarget.Trust`). Neither changes later.
4. **Launch.** The operation ID is asked about first (`operation.status`), and the
   launch is sent only if it never arrived. Consent is then asked for again. If it
   was taken back meanwhile, here or in another process, also if it was given again
   since, or the relay is now one without `board.v1`, the run ends as
   `spawn_failed`, as it certainly did not start. An answer with outcome `failed` or
   `not_applied` ends the run as `spawn_failed`, with the machine's reason in its
   record; `busy` and `cancelled` are tried again. Anything else, a lost answer or
   a pending one included, leaves the run reserved and its card held. Only the
   operation's outcome settles a reserved run: `relay.status` lists a run as
   `starting` before it has a process, when its launch can still fail.
5. **Following.** This needs the relay consent only, not the board trust. Events are stored as they arrive, and `relay.status` is read every
   second for the state, the delivery of the first message and whether the relay
   still sees the agent. A lost connection marks the run disconnected and is made
   again after a minute, or at once after sleep.
6. **End.** The agent exits, or `run.stop` is sent, whose operation ID is `stop-` and
   the run's ID, so that repeating it is safe. The run ends here, and frees its card,
   once the relay's record is complete and stored. If part of the record cannot be
   had any more, a notice says so and the end does not wait for it. It waits up to a
   minute for notes that the agent wrote while Lunar was away and the relay is still
   sending: the board refuses those of a run that has ended here.

While it is live its agent uses the board through the same connection, for as long as
the trust that the run was reserved under lasts ([board access](SSH_RELAY_PROTOCOL.md#board-access)). A pause of
the application closes the connections that events arrive on. A command that waits on
one of them at that moment is reported to the agent as of unknown effect. A
[sign-in](SSH_SETUP_API.md#signing-in) on that machine then ends with `connection_lost`.

A run's generation stays 1: a relay binds a run once and keeps that through its own
restarts. A relay that no longer knows a run it reported leaves it disconnected.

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
  `launch.ErrRemoteChanged` (409 `remote_machine_changed`).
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
is made with the first remote run. The others can launch and end runs too; they
reserve, and the holder sends. When it quits another takes over from the store.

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

**Give a fixture Lunar no installed runtime**, by an empty `HOME` and a `PATH`
without one. It would summarize the runs that end with the installed Codex, on the
account signed in there.

## Checks

`node qa/remote/check.mjs` builds what it needs and takes about 40 s: setup and
consent, refusal without the board trust, launch, refusal of a second one, the agent
reading and writing the board with its `bdd` command, a connection cut mid-turn, a
restart mid-turn, end, and an agent that ends while Lunar is away, in two directories, comparing the whole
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
