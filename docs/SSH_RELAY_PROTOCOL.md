# SSH relay protocol

Lunar runs agents on a Linux machine through a relay: a supervisor process on
that machine, one per profile installation and SSH machine record, shared by
every folder of the profile on that machine. The board and the synced history
stay on the user's computer. The local controller and the relay talk over a
byte stream, typically an SSH session's stdin and stdout, using the protocol in
`internal/remote`. This page describes that protocol; the package's comments are
the reference for each field. How the relay process is started, attached to
and kept is in [SSH relay supervisor](SSH_RELAY_SUPERVISOR.md).

The package is shared by both ends. It imports only the Go standard library, and
nothing in it knows about the desktop app, SSH or a particular runtime.

## Framing

Each direction of the stream begins with the preface `lunar-relay-frames/1\n`,
then carries frames: a 4-byte big-endian body length, then that many bytes of
JSON, one message per frame.

- Anything before the preface, such as a login banner or a shell warning, is
  malformed input and ends the connection.
- A preface naming another framing version is reported as an unsupported
  version, not as malformed input.
- A frame of length 0, or over the negotiated limit, ends the connection. An
  oversize frame is refused from its header, before its body is read.
- The handshake frames are limited to 16 KiB. After it, both sides use the lower
  of the two advertised `maxFrame` limits (1 MiB by default, at most 16 MiB).

Every message has the shape `{"type": ..., "id": ..., "body": {...}}`. `id`
names a call on this connection and appears only on `call`, `reply`, `error`
and `cancel`.

## Lifecycle

1. **Handshake.** The controller sends `hello` with the versions it speaks, the
   identity of the relay it means to reach, its capabilities and its limits. The
   relay answers `welcome` with the chosen version (the highest both speak), its
   own identity, its process instance ID, capabilities and limits, or `reject`
   and closes. The controller checks the `welcome` identity as well, so a relay
   that answers for another profile is refused even if it did not check.
2. **Calls.** Either side may call the other; the relay serves the operations
   below, and the controller serves [the board](#board-access). Each call is answered exactly
   once, by `reply` or `error`, including a call that was cancelled.
3. **Events.** The relay streams a run generation's transcript as `events`
   batches; the controller sends `ack` once it has stored them durably.
4. **End.** A side that closes deliberately sends `goodbye` with code `closing`;
   one that receives malformed input sends `goodbye` with code `malformed`. A
   stream that just ends is a transport failure.

A dropped connection ends nothing on the relay: runs keep going, and the
controller reconnects, asks for status and resumes each stream from its last
acknowledged cursor.

## Identity

| Field | Meaning |
| --- | --- |
| `installation` | The profile installation's opaque ID. |
| `machine` | The SSH machine record's opaque ID in that profile. |
| `instance` | The relay process; a new one after a relay restart. |
| `run` | The run's ID, the same as in Lunar's local history. |
| `generation` | Counts bindings of the run's process to the relay, from 1. |
| `operation` | The controller's durable ID for a request, such as a launch. |
| `seq` | An event's number within its run generation, from 1, without gaps. |

`LaunchIdentity` bundles installation, machine, run, generation and operation:
it is what a local reservation is correlated by when a launch's reply is lost.
IDs are 1 to 128 ASCII letters, digits, `_` or `-`, never starting with `-`, so
they need no quoting in a file name or a command argument. They exclude `:` and
`.` because tmux reads both as separators in a target: a session created as
`run:alpha` cannot be found again as `-t run:alpha`. An ID used whole as a tmux
session name is targeted exactly with `-t =ID`; without `=`, tmux also accepts a
prefix or pattern match of another session. A supervisor that joins several IDs
into one name, or adds a prefix, keeps that name collision-free itself, or
targets the session by the `$N` session ID tmux assigned.

A relay rejects a `hello` for another installation (`wrong_profile`) or another
machine record (`wrong_machine`); both are reported as `ErrWrongProfile`.

## Outcomes

The protocol keeps four kinds of failure apart, because each calls for a
different response.

| Situation | Reported as | What the controller does |
| --- | --- | --- |
| The stream broke, closed or timed out | `ErrTransport`; calls in flight also wrap `ErrOutcomeUnknown` | Reconnect and ask by operation ID. Never treat it as the run ending. |
| No common version, or another framing | `ErrUnsupportedVersion` (`unsupported_version`), with the peer's range | Update one side; retrying does not help. |
| The call was accepted and has not finished | `reply` with `pending: true`, or `error` with outcome `pending` (`operation_pending`) | Ask later with `operation.status`. |
| The call finished | `reply`, or `error` with outcome `not_applied`, `failed` or `unknown` | `not_applied` may be retried; `failed` is terminal; `unknown` is resolved by operation ID. |

A call cancelled by the caller after its frame may have reached the peer
(the writer took it) returns `ErrOutcomeUnknown` wrapping the context's error,
and a `cancel` is queued; the relay still answers it, and until then it counts
against the call limit. A call whose context ends while it waits for a slot, or
behind other frames on a stream the peer is not reading, returns only the
context's error and is withdrawn: nothing was sent. Neither `Call` nor the
`cancel` waits on a blocked stream past the caller's context.

## Limits

Each side advertises limits in its handshake message and both keep to the lower
of each pair.

| Limit | Default | Bound | On excess |
| --- | --- | --- | --- |
| `maxFrame` | 1 MiB | 16 KiB to 16 MiB | Refused before anything is queued, so a call or batch may be retried smaller; connection ends (`malformed`) when received. A reply too large to send becomes an `error`. |
| `maxCalls` | 16 | 1 to 256 | A caller waits for a slot; a peer that exceeds it gets `busy` (`not_applied`), and one with twice as many calls unanswered ends the connection. |
| `eventWindow` | 8 | 1 to 256 | A sender waits for an `ack`; a peer that exceeds it ends the connection. |
| `maxBatch` | 256 | 1 to 4096 | Refused before sending; ends the connection when received. |

After the handshake one writer per side sends every frame, in this order of
priority: `goodbye`, `cancel`, `ack`, then calls, answers and batches in the
order they were queued. Each queue has its own bound, so none grows with
backpressure:

- this side's calls: `maxCalls` slots, each held until the call is answered;
- cancels: at most one per call holding a slot;
- event batches: `eventWindow`, each held until acknowledged; a batch's
  sequence is committed in the same step that queues it, so the wire order
  matches, and a batch refused for its size commits nothing;
- answers: a peer's call keeps its ID reserved, and counts against
  `maxCalls`, from its arrival until the writer takes its `reply` or `error`,
  refusals included, so answers waiting on a slow reader are within the limit;
- acknowledgements: one per run generation, a later `Ack` replacing one not
  yet written. Every `Ack` releases at least one received batch, and a batch
  released by an `ack` the writer has not taken still counts against the
  receive window, so pending acknowledgements never exceed `eventWindow`.

`SendEvents` returns once its batch is queued, and `Ack` without waiting: the
peer's `ack` is the confirmation of delivery. A side never waits on the stream
while holding the connection's state, so reading always continues.

## Events and cursors

A batch carries consecutive events of one run generation and the sender's
opaque cursor after its last event. A cursor is 1 to 1024 bytes of valid UTF-8
text, compared byte for byte; a sender with a binary position encodes it as
text (for example base64) first. `SendEvents` and `Ack` refuse a cursor, event
kind or source key that is not valid UTF-8 without changing anything, since
JSON would replace the invalid bytes and the peer would see, and acknowledge,
a different string. The same holds for call op names and capabilities. On one
connection, each batch of a run
generation must start right after the previous one; a repeat or gap ends the
connection. An `ack` names a run generation, a seq and the cursor: the seq
and cursor must be those of the last event of a batch not yet acknowledged, and
the `ack` releases that batch and every earlier one of its run generation. An
acknowledgement inside a batch, with another cursor, or of a batch already
acknowledged is refused by `Ack` without changing anything, and ends the
connection (`malformed`) when received.

After reconnecting, the controller subscribes from the cursor it stored with its
last events. That cursor also acknowledges everything before it, since the `ack`
itself may have been lost, so it must never be one that is not stored durably.
Events the controller did not store are sent again, and its history drops any
it has by `seq` and `sourceKey`.

A run generation is subscribed to once per connection. The relay never leaves an
event out: when it cannot send the next one it closes the connection, and
answers the next `run.subscribe` with the reason, each with outcome
`not_applied`:

| Code | Meaning | What the controller does |
| --- | --- | --- |
| `not_found`, `stale_generation` | The relay has no record of the run, or not of that generation | Ask `relay.status` and `operation.status` |
| `history_gone` | The events after the cursor were acknowledged and deleted | Read the stored cursor again, as another process may have moved it. If it has not moved, events are missing: say so |
| `unknown_cursor` | The cursor is from another record, as after the relay's state was lost | Events may be missing: say so |
| `event_too_large` | The next event does not fit the negotiated `maxFrame` | Connect with `runsync.Limits` (16 MiB), which fits every event a relay records |
| `storage_failed` | The relay cannot read its record | Retry later; see `storage` in `relay.status` |

`internal/runsync` is the controller's side: `Client.Subscribe` resumes a run
from the local store, and `Client.Run` stores each batch in one transaction with
its cursor and acknowledges it only then. Run IDs and generations can coincide
across relays, so both refuse a run whose installation and machine are not those
of the connected relay (`remote.ErrWrongProfile`), without a call or an `ack`.
They refuse one whose `RemoteTarget.Identity` is not that of the machine and
account the connection was verified to lead to in the same way.

Event kinds and payloads follow package `runs` (`message`, `tool_call`,
`request`, `resolved`, `status` and the rest). Payloads must be JSON objects and
are carried as they are, so runtime-specific fields pass through.

## Operations (version 1)

| Op | Needs `operation` | Args | Result |
| --- | --- | --- | --- |
| `relay.status` | no | none | `Status`: instance, every run's `RunStatus` and `storage` |
| `run.launch` | yes | `LaunchArgs`; `run` names the run and generation | `RunStatus`, or pending while starting |
| `run.check_continuation` | no | `ContinuationArgs` (`source`, `cwd`, `runtime`, `start`) | empty on success, or a refusal |
| `operation.status` | no | `{"operation": ...}` | The operation's own reply or error; `not_found`/`not_applied` if it never arrived |
| `run.subscribe` | no | `{"after": cursor}`; `run` names the run generation | empty, at once; batches follow |
| `run.stop` | yes | none; `run` names the run generation | `RunStatus`, or pending while stopping |
| `run.input` | yes | `{"text": ...}`; `run` names the run generation | `InputStatus`, once the message was or may have been written |
| `run.input.void` | that of the `run.input` | none; `run` names the run generation | The `run.input`'s own reply or error; `cancelled`/`failed` if it never arrived, and then it never takes effect |
| `run.trust` | yes | `{"request": ..., "decision": "trust" or "cancel"}`; `run` as above | `RunStatus`, see [Decisions](#decisions) |
| `run.respond` | yes | `{"request": ..., "answer": launch.Answer}` | `RunStatus` |
| `run.interrupt` | yes | `InterruptArgs`: `request`, `turn`, `unlessQueued` | `RunStatus` |
| `operation.withdraw` | no | `{"operation": ...}` | As `operation.status`, but an operation that never arrived never will: `withdrawn`/`failed` |
| `relay.handover` | no | none | empty; the relay exits once this connection has closed. `busy`/`not_applied` when that would interrupt anything |
| `path.inspect` | no | `PathArgs` (`base` `/` or `~`, `rel`) | `PathInfo`: `state` and, when `ok`, the canonical directory |
| `path.complete` | no | `PathArgs`, optional `limit` | `PathSuggestions`: sorted directory names, `truncated` |
| `file.read` | no | `FileReadArgs`: link `target`, authorized `roots`, original `launch` operation ID. `run` names the run generation | `FileText`: absolute display `path` and UTF-8 `text` |
| `file.download` | no | `FileDownloadArgs`: link `target`, registered `roots`, original `launch`, byte `offset`, optional `version` and `inspect`. `run` names the run generation | `FileDownload`: resolved absolute `path`, byte `size`, opaque `version`, `outside`, and optional base64 `data` |
| `runtime.readiness` | no | `ReadinessArgs`: `only`, runtime IDs | `Readiness`: tmux, `ps` and each runtime with version, sign-in and models |
| `setup.plan` | no | `{"tool": ...}` | `SetupPlan`: what the relay would do to install or update it. Changes nothing |
| `setup.apply` | yes | `{"tool": ..., "digest": ...}` of a plan | `SetupResult`, or pending while it is at work |
| `signin.start` | no | `SignInArgs`: `flow` (an ID of the controller's), `runtime`, `action` | `SignIn`: `done` and the `event` to show |
| `signin.status` | no | `{"flow": ...}` | `SignIn` |
| `signin.input` | no | `SignInInput`: `flow`, `question`, `value` | empty |
| `signin.cancel` | no | `{"flow": ...}` | empty, once the CLI has ended |

`storage` says whether the relay can record: `state` is `ok`, `low_disk` (new
events are refused until there is room) or `failed`, with a `message`, `since`
when writes began to fail, and `unacked`, the number of events it keeps for the
controller. A relay from before it leaves it out.

`build` in `Status` is the SHA-256 of the relay's executable, which tells builds
of one version apart. A relay advertises capability `handover.v1` when it serves
`relay.handover`; [Upgrades](SSH_RELAY_SUPERVISOR.md#upgrades) says when it agrees.

`operation.status` answers `storage_failed` with outcome `unknown`, never
`not_found`, when the relay cannot read its record.

### Live handover contract (reserved)

The optional `handover.live.v1` capability and `relay.handover_live` operation
are reserved. Current builds neither advertise the capability nor serve the
operation. Both endpoints must advertise it in the handshake before using it.
The relay supplies its state contract as optional `Status.handoverFormat`.
Protocol version 1 and the existing `handover.v1` operation keep their meanings.

The call takes `LiveHandoverArgs` and returns `LiveHandoverResult` in
`Reply.Result`. Omit `Call.Run` and `Call.Operation`. Wire message IDs
correlate replies on one connection. All four actions use the same
`LiveHandoverKey` across connections and supervisor instances.

| Field | Binding |
| --- | --- |
| `key.attempt` | Fresh random 128-bit ID encoded as 32 lowercase hex digits |
| `key.source` | Profile installation and machine identity from the handshake, current supervisor instance, and its artifact |
| `key.target` | Verified installed release label (`lunar-relay/<version>`) and executable SHA-256 in lowercase hex |
| `key.format` | Known bidirectional state format verified for both artifacts |
| `deadline` | UTC instant in RFC 3339 for `prepare` only, after the source's current time and at most two minutes ahead |

The controller checks that the source identity, instance and software agree
with the negotiated peer and that its status supplies a digest. The source
checks the binding against its own namespace, instance and executable before
admitting an attempt. It resolves the target through the trusted install
store, checking architecture, release label, digest, format, and common
protocol independently of the request. The request carries no path,
arguments, environment, PID, lock descriptor, or credential. The verified
artifact must be the one actually executed. A format attestation applies to
that digest. Version equality and digest equality carry no state guarantee.

| `action` | Handling |
| --- | --- |
| `prepare` | Reserves and drains the source for this attempt. An identical retry on the owning connection observes the same reservation and deadline. |
| `release` | Commits exclusive release of supervisor duties for the prepared attempt. Only the owning connection may request it. |
| `cancel` | Cancels a prepared reservation on the owning connection, before release is committed. |
| `status` | Reads the exact attempt's recorded phase and accepted deadline. Available to authenticated controllers of the same namespace, including after reconnect. |

Reservation ownership comes from the original validated connection. Knowing
the attempt ID grants no mutation rights. Transport cancellation cancels the
wait for a reply. An expired reservation or disconnect before release commits
causes the source to abandon it. Once release commits, timeout, disconnect,
and cancel cannot return ownership to that source instance. Status is
independent of the ordinary run-command operation journal and carries no run
credentials.

Refusals before any effect on the attempt use `not_applied`. Use
`invalid_args` for malformed bindings, actions and deadlines,
`unsupported_op` when the capability is absent, `handover_identity` for a
wrong binding or unverified artifact, `handover_format` for unsupported state,
`handover_same_build` for identical executable bytes, and `handover_newer`
for a newer running release. Use `busy` when another controller or admission
owns the gate, an operation is in flight, or workers or local sockets cannot
be drained safely. Use `handover_stale` for an unknown attempt or one outside
the requested mutation's phase and `handover_expired` when its deadline has
passed. If storage or transport failure prevents determining the outcome,
return or treat it as `unknown` and reconcile with `status`.

The result echoes the key and accepted deadline. `released` means release is
committed. It may be observed before the source has closed its last handles.
Only `recovered` confirms successful recovery, with `holder` naming the
current holder of the same namespace, a new instance, and the exact target
artifact. `rolled_back` supplies the same evidence for a fresh instance of
the exact source artifact. A controller compares this evidence with the
actual handshake and status on reconnection. A different attempt, unrelated
instance, missing record, unknown phase or lost connection provides no
positive recovery evidence. The [supervisor contract](SSH_RELAY_SUPERVISOR.md#live-handover)
defines when admission resumes.

### Runs

A relay advertises capability `runs.v1` when it serves `run.launch` and
`run.stop`. `LaunchArgs` needs `cwd`, `runtime` and `mode` (`auto` or `yolo`,
fixed for the run). For a fresh launch, omit `start` or send `fresh`, put the
first user message in `prompt`, and omit `source` and `standing`. `system`
is Lunar's context for the agent, to which the relay adds the line that marks
the run. For continuation launches, see [Continuation](#continuation).
`generation` is 1. A retry must
send the same arguments, text included, so keep them with the reservation. The
first outcome of an operation is its answer for good, so a repeated launch may
say `starting` of a run that has since ended; `relay.status` says what is true
now. A launch or unbound stop that takes over 10 s, or whose effect cannot be
told yet, is answered as pending and settled by the relay itself.

Lunar sends a bound `run.stop` with operation ID `end-` followed by the
original launch operation ID (`end-launch-…`). The relay checks both the
launch operation and the run generation before targeting the session. A pending
reply acknowledges that the stop was journaled and will be carried out
asynchronously. Retries use the same operation ID and run reference.
A concurrent call can receive `operation_pending` while the first call is
still in progress. Lunar waits for an acknowledgement or a refusal of the
bound stop within its attempt budget.
`not_found`/`not_applied` from the bound relay confirms that the specified
launch has no matching run there.

| Code | Outcome | Meaning |
| --- | --- | --- |
| `invalid_args` | `not_applied` | An argument is missing or not valid, and no operation of that ID ever arrived |
| `invalid_directory` | `not_applied` | `cwd` is missing, unusable or not canonical |
| `unsupported_runtime`, `unsupported_input`, `missing_tool` | `not_applied` | No such runtime here; a message it would change; no tmux |
| `storage_failed` | `not_applied` or `unknown` | The relay cannot record; `not_applied` only if it knows the operation never arrived |
| `launch_failed` | `failed` | The run was recorded, but its process never started |
| `run_exists` | `failed` | Another operation launched that run |
| `operation_reused` | `unknown` | The operation ID was used for another request, whether or not this one is valid; `operation.status` has that one's outcome |
| `not_found` | `not_applied` | `run.stop` of a run this relay does not have |

In `RunStatus`, `disconnected` means that the relay cannot tell whether the run is
alive, as when only its pane is gone: it has not ended. `kickoff` is how far
delivery of the first message has got. `complete` means that `lastSeq` is final: a
run that has just ended may still have events to be recorded, so sync up to
`lastSeq` of a complete status before taking its transcript as whole. `pendingNotes`
counts the notes of its agent that wait to be [sent](#offline-copies-and-notes): the
controller lets them arrive before it records the run's end. `relay.status` fails with
`storage_failed`, rather than list no runs, when the run store cannot be read.

### File links

Linux relays with `file-read.v1` serve `file.read`. The controller derives the
roots from the current profile's registrations for the run's machine. It
checks the run's original trust and uses an existing connection to the verified
machine and account. The relay looks up the run by its generation and launch
operation. Relative links resolve beneath the recorded working directory.
Absolute links resolve beneath the most specific matching registered root.
The relay uses Linux `openat2` to confine the open to that directory. Relative
symlinks can resolve within that root.

The relay returns up to 128 KiB of plain UTF-8 text, subject to the negotiated
frame limit. It tries literal, line-suffix-stripped, and percent-decoded path
spellings in the same order as the local opener. The display path identifies
the spelling that was opened. File refusals include `file_not_allowed`,
`file_not_found`, `file_inaccessible`, `file_not_regular`, `file_not_text`,
`file_too_large` and `file_read_unsupported`, all with outcome `not_applied`.

Linux relays that serve runs also advertise `file-download.v1`. The
`file.download` operation accepts binary files and uses the same run
generation, launch and link spelling rules as `file.read`. Relative paths
start at the run's recorded working directory. Ordinary symlinks and `..`
can resolve anywhere the remote account can read. The returned `path` is
the resolved absolute path. The registered `roots` only determine `outside`,
which is true when the resolved path is outside all of them.

Start with `offset: 0`. Use `inspect: true` to get metadata without
`data`, or request data immediately. The first call may omit `version`.
Pass the returned version on subsequent calls. Advance the offset by the
number of decoded bytes received and finish at `size`. Each reply contains
at most 512 KiB of raw data, reduced as needed to fit the negotiated frame
after base64 encoding and metadata. Empty files are valid, and replies at
end of file omit `data`.

The relay reopens the file for each call and compares the version from
device, inode, size, modification time and change time. A version mismatch
or a change detected during the read returns `file_changed`. Invalid
offsets and missing versions at nonzero offsets return `invalid_args`. The
run lookup can return `stale_generation` or `not_found` for a stale
generation or unknown launch, respectively.

Downloads refuse paths with control characters, kernel magic links, and
procfs or sysfs files with `file_not_allowed`. The relay uses a Linux
`O_PATH` descriptor to check the pinned file before opening it for reading.
Other file refusals include `file_not_found`, `file_inaccessible` for
unreadable files, `file_not_regular` for directories and special files,
`file_too_large` for files over 1 GiB or replies that cannot fit, and
`file_read_unsupported` when the kernel lacks `openat2`. These errors have
outcome `not_applied`.

### Continuation

A relay advertises `continuation.v1` when it serves `run.check_continuation`
and accepts continuation launches. A check uses `start` (`native` or `handoff`)
and identifies the original launch with `source.run` (run ID and generation),
`source.operation` (launch operation ID) and `source.session` (runtime session
ID, required for `native`). The relay checks that this launch ended in the
same `cwd` in its own store and that any supplied session ID matches its record.
For `native`, it also checks the original runtime and whether its adapter can
fork the recorded session. The check starts nothing.

Send the same `start` and `source` in `LaunchArgs`, with an empty `prompt`.
Use `standing` for the ongoing board instructions and `system` for the context
at startup. Lunar includes the transcript briefing in `system` for a handoff.
The relay repeats the source check at launch. A native fork keeps the original
runtime, model and effort. A handoff starts a new session and can proceed if
the provider session is gone, provided the original run still matches the
relay's record.

The check can refuse with `no_session` for a missing or mismatched source or
an unavailable native session, `no_fork` when the runtime cannot fork, or
`pending_context` when the source never received its inherited context.

### Follow-ups

A relay advertises capability `input.v1` when it serves `run.input` and
`run.input.void`. The controller keeps the queue; the relay holds no message for
later. `acceptsInput` in `RunStatus` says that the agent waits for its next message.
The relay looks at the run again before it writes. If the agent works, asks
something, or shows a trust dialog or anything else but its composer, it writes
nothing and answers `not_ready`.

Each attempt has an operation ID of its own, which is never used for another. Its
outcome is final as soon as there is one: a refusal of an operation that was begun is
`failed`, not `not_applied`, so that a copy of the call that arrives late does not
take effect. When an answer is lost, do not send the message again. Call
`run.input.void` with its operation ID. Either the message had arrived, and the
answer is its own, or it had not, and never will.

| Code | Outcome | Meaning |
| --- | --- | --- |
| `not_ready` | `failed` | Nothing was written, as the run does not wait for a message. It may be sent under another ID |
| `cancelled` | `failed` | The answer to `run.input.void`: the message never arrived. It may be sent under another ID |
| `not_found` | `failed` | This relay has no such run |
| `invalid_args` | `not_applied` or `failed` | The target or the text is not valid |

`InputStatus` has the `operation`, a `state` as of `runs.Delivery`, the `error` of one
that is `unknown` or `failed`, and `ack`, the `sourceKey` of the event that shows a
`delivered` message. The reply often says `sending`: the message was typed, and the
runtime has not acknowledged it yet. `input` in `RunStatus` is the state of the
latest one now. A message that may have been written and is not acknowledged within
30 s is `unknown`. The relay never writes it again, and it can still become
`delivered`.

An unknown op is answered `unsupported_op` with outcome `not_applied`, so a
controller can try a newer op and fall back. `LaunchArgs.cwd` is a path on the
relay's machine and is never used as a local path. `LaunchArgs.options` holds a
runtime's own settings, which the protocol does not read.

The relay builds every process from typed fields. Nothing a peer sends is passed
to a shell or run as a command: ops are looked up in the handler's own table,
and every string is data.

## Decisions

A relay advertises capability `interaction.v1` when it serves `run.trust`,
`run.respond`, `run.interrupt` and `operation.withdraw`, and says in `RunStatus` what
a live run waits for the user with (`prompts`):

- `trust`: a folder trust dialog of the runtime, by an ID that lasts as long as that
  dialog is in view and this relay process lives, and its directory. This is the
  provider's question, not trust in the SSH host or with the board.
- `request`: the ID of the outstanding request that can be answered on the screen of
  now. All that it asks, choices, texts, plan and command, is in its `request` event.
- `answered` and `answer`: how far the answer to a request has got.
- `blocked` and `slow`: why a starting run does not go on.

The relay reads the pane again under the run's lock before it writes, and writes only
while the screen is the one it read. The controller does not decide any of this.

| Code | Outcome | Meaning |
| --- | --- | --- |
| `stale` | `not_applied` | Not the current dialog, request or turn, or a screen that is not known |
| `queued` | `not_applied` | A follow-up waits, and the interrupt was for none |
| `invalid_args` | `not_applied` | The answer does not fit the request |
| `not_sent` | `not_applied` | The screen changed before anything was written |
| `unconfirmed` | `failed` | Something may have been written; also an earlier answer to the request, and a decision that a dying relay had begun |
| `withdrawn` | `failed` | It never arrived before `operation.withdraw` did, and never will |

- **Once.** A controller sends a decision once, under a new `operation`, and never
  again. A success of `run.respond` means that the answer was written; that the runtime
  took it is its `resolved` event.
- **Lost answers.** `operation.withdraw` settles them. `operation.status` would not do:
  `not_found` leaves open that the call is still on its way.
- **Turns.** `turn` is the source key of the last `status` event that the controller has
  whose state is not `working`, empty if none. The relay refuses to interrupt if its own
  last one is another: the turn that the user saw is over.

## Board access

`board.run` is an operation that the **relay calls and the controller serves**, as are the two [below](#offline-copies-and-notes).
It runs a bdd command of an agent on the profile's board, which is only on the
controller's side. A controller that serves it advertises capability `board.v1` in
`hello`. A relay advertises the same in `welcome` when its agents get a bdd command
that uses it, which `launch.RemoteKickoff` counts on.

| | |
| --- | --- |
| `operation` | A new ID for each command |
| `run` | The run generation whose agent asks |
| Args, `BoardArgs` | `args`: what follows `bdd`; `stdin`: base64, or null if it was not read |
| Result, `BoardResult` | `exit`, and `stdout` and `stderr` in base64, exactly bdd's own, also of a command that failed |

- **Authority.** The controller decides anew for each command, just before it runs
  it (`internal/boardhost`): the run must be reserved for the relay of this
  connection and the SSH machine and account that it was verified to lead to, its
  generation must match, it must not have ended or been orphaned here, and that
  machine and account must be trusted with the board
  ([consent](SSH_SETUP_API.md#consent)) by the same trust that the run was started
  under. Trust that is taken back and given again is another one: runs from before
  stay refused, also if none of them asked in between and across restarts. The same
  goes for notes that were queued. The call carries no credential, so none can
  leak, expire or need renewal: after a reconnect the same checks apply to the new
  connection. Taking back the trust or removing the machine also cancels commands
  under way and waits for them, and so does closing the profile.
- **What a command may do.** Anything to the board, other cards and deletion
  included. It runs inside Lunar with bdd's embedded runner in
  its delegated profile: no shell, process or hook is started, and an argument that
  names a workspace, an actor or a file here is a usage error (exit 2). The actor
  recorded is `lunar-<runtime>-<run ID>`: the run that the relay named. The
  controller can vouch for the machine's account and that the run is live, not for
  which process there asked. That is for the relay to check, and
  [has limits](SSH_RELAY_SUPERVISOR.md#the-bdd-command).
- **Once at most.** The relay never sends a command again that may have left, and
  the controller does not run an operation again that it has run
  (`operation_reused`, `unknown`).
- **Input.** Only bdd knows whether a command reads its stdin: `note ID -` does not.
  A command is therefore asked for without it first. If bdd then tries to read it,
  the answer is `input_needed`, nothing was done, and the relay's command asks again
  with the input under a new operation. All checks are made again.
- **Limits.** 256 KiB and 1024 arguments, 8 MiB of input and 8 MiB of output. A board
  runs one command at a time, and a command has one minute, waiting included.
  Output over the limit is replaced by an error, never cut. Both sides need 16 MiB
  frames (`runsync.Limits`) for the largest.

| Code | Outcome | Meaning |
| --- | --- | --- |
| `not_authorized` | `not_applied` | The run is unknown here or has ended, the machine is not trusted, or the run is from before the trust that it has now |
| `invalid_args` | `not_applied` | Not a command, or over a limit |
| `input_needed` | `not_applied` | The command reads its stdin, and `stdin` was null |
| `busy`, `closing`, `storage_failed` | `not_applied` | Its turn did not come in time; the profile is closing; the runs cannot be read |
| `cancelled`, `failed`, `operation_reused` | `unknown` | It was begun |

### Offline copies and notes

A controller that advertises capability `board.sync.v1` also serves the two
operations with which a relay bridges a lost connection. Authority is checked for
each call as for `board.run`.

| Op | Args | Result |
| --- | --- | --- |
| `board.context` | none | `BoardContext`: the run's `card`, and what `show <card>` and `prime` print, each also with `--json`, at most 8 MiB together. `removed` if the board no longer has the card. It holds no other card |
| `board.note` | `BoardNote`: `card`, which must be the run's own, `body` in base64, `json` for the output of `--json`, and `queued`, when it was written, once its agent no longer waits | `BoardResult`. Empty if the note had been added before |

`board.note` is safe to repeat, unlike `board.run`. Its `operation` is durable: the
relay sends a note whose answer it did not get again under the same ID, after any
number of connections and restarts of either side, and the controller adds it once.

- The controller records each note in the profile's run store (`remote_notes`): begun,
  before it writes to the board, then added or refused. The board is another
  database, so a crash can leave a note begun. Before anything else is written for that
  run, by `board.run` as well, the controller finds out whether the note is on the
  board: by the run's actor, its text and the card's last note before it. The run has
  written nothing in between, so no other note of it can be taken for this one, and
  equal texts stay as many notes as were written. Several Lunar processes of one data
  root take turns for this (`runs/notes.lock`).
- `not_authorized` (ended, orphaned or unknown run, no trust, or not the trust it was started under), `not_found` (the card
  was removed) and `invalid_args` refuse a queued note **for good**. The refusal is
  recorded: trusting the machine again does not deliver it, whether or not the note had
  been sent by then. The controller adds a
  `notice` with the reason and the note to the run's transcript, also if the run has
  ended, so that the user sees it. Only a run that is not this relay's gets none.
- A note that was in fact added is answered as added, also when the run may write no
  more.
- Any other failure means: send it again later.
- A relay sends no other command of a run while one of its notes waits, except to read
  the run's card or `prime`.
- Only notes are repeated. No other command is ever queued or replayed.

## Readiness

A relay advertises capability `readiness.v1` when it serves `runtime.readiness`.
It asks the installed CLIs on its machine, each with a time limit, and answers
when all have answered or failed, which can take about a minute: use
`remote.CheckReadiness`. It changes nothing, sends no prompt to a model, and
returns only the typed fields of `remote.Readiness`. An answer over the negotiated
`maxFrame`, as encoded, loses models from the longest lists, then providers, and
last the paths; the lists cut are marked, and every state stays. No output of a CLI and no credential is among them.
[SSH setup API](SSH_SETUP_API.md#runtimes) lists the states, and
[SSH relay supervisor](SSH_RELAY_SUPERVISOR.md#environment) says where it looks.
`only` with an unknown runtime is `unsupported_runtime`/`not_applied`.

## Sign-in

A relay advertises capability `signin.v1` when it serves the `signin` operations. It
runs one of the fixed methods of `internal/onboarding` that work without a browser on
its machine, in the environment that agents get. The credentials stay with the CLI
there.

- A sign-in belongs to the connection that started it: for others it is `not_found`.
  It is cancelled when that connection ends, after 45 s without a question about it,
  and after 10 minutes. One of each runtime is under way at a time (`busy`).
- `signin.input` may carry a secret. It takes no `operation`, so that it is not in
  the journal, and nothing of a sign-in is logged. An answer that is not asked for is
  `not_expecting`. All refusals have the outcome `not_applied`.
- The controller chooses `flow`, so that it can cancel also when the answer to
  `signin.start` was lost.
- An event never has a CLI's output or what the user entered. The controller still
  checks each link, code and command before it shows them.

## Changes to tools

A relay advertises capability `setup.v1` when it serves `setup.plan` and
`setup.apply`, for `tmux`, `claude`, `codex` and `opencode`. A controller sends
`setup.apply` only when the user has confirmed that plan. The call names a tool and
the digest of the plan, never a command: the relay plans again, and does only what
its own fixed table has (`internal/toolsetup`). Refusals are all `not_applied`:

| Code | Meaning |
| --- | --- |
| `plan_changed` | The plan would now be another one: show that |
| `manual_only` | The plan is for the user to carry out |
| `busy` | The tool is being changed by this or another relay of the user, or the relay is handing over |

A change that takes over 10 s is answered as pending; ask with `operation.status`.
It goes on without a connection, and keeps the relay from exiting or handing over.
One that was cut short by the end of the relay has the outcome `interrupted`, and is
never taken up again by itself. After a lost connection `not_found` from
`operation.status` does not mean that it will never begin, as the relay may not have
read the call yet. The outcome `unverified` means that the program ended well and
that what agents would get is not known: their environment could not be read, or the
tool did not tell its version. With `plan_changed` as an outcome apt's lists were
refreshed, and no package was changed, as others than planned would have been. The programs' output is not passed on.
[SSH relay supervisor](SSH_RELAY_SUPERVISOR.md#changes-to-tools) has the methods.

## Path operations

A relay advertises capability `paths.v1` when it serves `path.inspect` and
`path.complete`. Both work on the relay's machine as the connected user, with
Linux path semantics, and treat every string as data: no shell, no `$HOME` or
glob expansion, no directory creation. `~` is the home directory the relay's
layout lives under; a plain relative path is `base: "~"`. `..` is resolved by
the kernel after symlinks.

`path.inspect` states, each distinct: `ok` (with `canonical`, the
symlink-resolved absolute directory the user can enter and list), `absent`
(including a dangling link), `not_directory` (also a file used as a parent),
`inaccessible`, and `invalid` (unknown base, NUL, absolute `rel`, over 4096
bytes, symlink loop). Bad argument JSON is an `invalid_args` error instead.

`path.complete` lists directories (symlinks to directories included) whose
name starts with the text after the last `/` of `rel`, under the part before
it. Dot-directories appear only when the prefix starts with `.`. It returns at
most `limit` names (default 20, cap 50), scans at most 5000 entries (each read is limited to the remaining budget), and sets
`truncated` when it cut anything. An unusable parent yields an empty list, not
an error: only `path.inspect` validates.

### Controller contract

- Validation is independent of suggestions. Registration of a folder and
  every launch must each call `remote.ValidateDir` (or `remote.Inspect`) on the
  connected relay and use `canonical` as the working directory; a suggestion
  never counts as validation, and a stale `ok` is never reused.
- `remote.Suggester` is the cancellable suggestion API over an existing
  `Conn`. `Suggest(ctx, typedAt, args)` enforces `SuggestDeadline` (200 ms)
  from `typedAt`, debounce and transport included. An answer at or after
  `typedAt+200ms` returns `ErrTooLate` and no names; a newer `Suggest` or
  `Cancel()` makes the older one return `ErrSuperseded`. It never opens an SSH
  connection; callers must not call it without a connected target.

### Benchmark procedure (QA)

1. Unit edge cases with injected latency (exactly 200 ms and slower):
   `go test ./internal/remote -run Suggest -race -count=1`.
2. Relay behavior: `go test ./internal/relay -run 'Path|ValidateDir' -count=1`.
3. Round-trip cost over a real relay socket on a fixture of 200 directories:
   `go test ./internal/relay -run xxx -bench 'PathComplete$' -benchtime 2000x`;
   `ns/op` is the mean, `worst-us` the slowest request and `late-frac` the
   share that missed 200 ms. Local socket cost is well under 1 ms, so the
   budget is spent on transport and debounce.
4. Injected delay and debounce, with no SSH and no remote machine. The
   benchmark wraps the controller's side of the socket so every request and
   every reply is delayed by half of `LUNAR_BENCH_RTT`, and applies
   `LUNAR_BENCH_DEBOUNCE` before each request (it counts against the 200 ms):
   ```
   LUNAR_BENCH_RTT=80ms  LUNAR_BENCH_DEBOUNCE=50ms go test ./internal/relay -run xxx -bench 'PathComplete$' -benchtime 50x
   LUNAR_BENCH_RTT=150ms LUNAR_BENCH_DEBOUNCE=50ms go test ./internal/relay -run xxx -bench 'PathComplete$' -benchtime 50x
   ```
   Expect `late-frac` 0 for the first (about 130 ms) and 1 for the second (at
   least 200 ms: no suggestion may appear). Exact-cutoff cases run on an
   injected clock in step 1 (`TestSuggestDebounceWithDelayedReplyExactCutoff`).
   Real-SSH latency is not measured by this benchmark (it dials a local
   socket); use step 4's injected delay for the budget.

Consumers must check, at display time, that the input still matches the input
the answer was for and that the answer is younger than 200 ms from that input;
`Suggest` guarantees this only at the moment it returns.

## Transport over system OpenSSH

`internal/remote/openssh` provides the stream. It runs the installed `ssh`, so
aliases, ProxyJump, identities, the agent and its forwarding, the port and
connection sharing all come from the user's own configuration, and host keys
are checked as configured. Lunar adds only `-T -x -e none -o BatchMode=yes -o
ClearAllForwardings=yes`. It runs ssh in a new session without a controlling
terminal and with `SSH_ASKPASS_REQUIRE=never`, so ssh never prompts: a password,
a one-time code or an unknown host key is an error with guidance for a terminal.

- `Client.Resolve` asks `ssh -G`, which contacts nothing, for the user, host and
  port a destination leads to.
- `Client.Probe` runs one fixed command and reports `uname -s`, `uname -m` (as
  the Go architecture `amd64` or `arm64`), the home directory, the user ID, a
  digest of the machine ID (or of the node name) and the state and
  canonical path of a working directory. The directory is sent on stdin as
  data, never on the command line.
- `Client.Open` runs a remote program given as a vector of plain tokens (letters,
  digits and `._/:+=-`) and returns its stdin and stdout as the stream. Before
  the program starts, `/bin/sh` prints a marker with a random nonce that Lunar
  reads past, so login script output never reaches the preface.
- `Client.OpenScript` does the same for a constant one-line script, which reads
  its values from the stream as data.
- Failures are an `*openssh.Error` of one kind: ssh missing, unknown host key,
  changed host key, authentication (with `MFA` set when the server wanted a
  password or keyboard-interactive), DNS, timeout, unreachable, unsupported
  platform, a remote side that did not answer, or another ssh failure. Its
  `Detail` is only ssh's own diagnostic line, never banner or session output.
- Cancelling the context, a probe's timeout or `Stream.Close` kills ssh's
  session, including a ProxyCommand. A ControlPersist master that ssh detaches
  is the user's and stays.

## Compatibility

- Fields a peer does not know are ignored, so optional fields can be added
  within a version. A field whose absence an older peer would misread needs a
  new version.
- New behavior that a peer may lack is announced as a capability in `hello` and
  `welcome`, and checked with `Peer.Has`.
- A new message type needs a new version: an unknown type ends the connection.
- The framing preface changes only if the frame format does.
- A controller speaks every version from `MinProtocol` to `MaxProtocol`; the
  relay binaries for each version are immutable, so a controller can install the
  one it needs.

## Example

A synthetic session, one message per line, with frame headers left out.

```text
controller: lunar-relay-frames/1
controller: {"type":"hello","body":{"min":1,"max":1,"role":"controller","identity":{"installation":"inst-7f3a","machine":"mach-02"},"limits":{"maxFrame":1048576,"maxCalls":16,"eventWindow":8,"maxBatch":256}}}
relay:      lunar-relay-frames/1
relay:      {"type":"welcome","body":{"protocol":1,"role":"relay","identity":{"installation":"inst-7f3a","machine":"mach-02"},"instance":"rly-91c0","limits":{"maxFrame":1048576,"maxCalls":16,"eventWindow":8,"maxBatch":256}}}
controller: {"type":"call","id":"c1","body":{"op":"run.launch","operation":"op-launch-1","run":{"run":"run-4d2e","generation":1},"args":{"cwd":"/home/dev/project","runtime":"claude","model":"default"}}}
relay:      {"type":"reply","id":"c1","body":{"pending":true}}
controller: {"type":"call","id":"c2","body":{"op":"run.subscribe","run":{"run":"run-4d2e","generation":1}}}
relay:      {"type":"reply","id":"c2","body":{}}
relay:      {"type":"events","body":{"run":{"run":"run-4d2e","generation":1},"events":[{"seq":1,"sourceKey":"s-1","kind":"status","payload":{"state":"idle"}}],"cursor":"cur-1"}}
controller: {"type":"ack","body":{"run":{"run":"run-4d2e","generation":1},"seq":1,"cursor":"cur-1"}}
controller: {"type":"call","id":"c3","body":{"op":"operation.status","args":{"operation":"op-launch-1"}}}
relay:      {"type":"reply","id":"c3","body":{"result":{"run":{"run":"run-4d2e","generation":1},"state":"ready","operation":"op-launch-1","lastSeq":1}}}
```

A controller for another profile is turned away:

```text
controller: {"type":"hello","body":{"min":1,"max":1,"role":"controller","identity":{"installation":"inst-0000","machine":"mach-02"},"limits":{...}}}
relay:      {"type":"reject","body":{"code":"wrong_profile","message":"this relay belongs to another profile installation","min":1,"max":1}}
```
