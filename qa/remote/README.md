# Checks of remote runs

The lab runs scripted agents and deterministic provider stand-ins. Each Lunar
profile starts without a local runtime. How remote runs work is in
[SSH_REMOTE_RUNS.md](../../docs/SSH_REMOTE_RUNS.md).

| File | |
| --- | --- |
| `check.mjs` | The flow in two directories, without SSH, or over it on a host you name. |
| `journey.mjs` | The first conversation over real SSH, on a host of the [SSH lab](../ssh/README.md) that it starts and removes. |
| `providers.mjs` | Normal host API launches with the production relay and three offline provider fixtures. |
| `providers.mjs --live-upgrades` | Production host API through a 2.0.2 migration and same-version supervisor replacements with live Claude and Codex fixtures. |
| `agent-forwarding.mjs` | OpenSSH agent forwarding through a relay reconnect on a dedicated variant of the disposable lab. |
| [Linux sandbox prerequisites](runtime-sandbox.md) | Loopback-only process probe and isolated CLI build plan. |
| `host-readiness.mjs` | Explicit account-free preflight on an authorized Linux host with real tmux and the shipped relay. |
| `installed-journey.mjs` | Stages and exercises the pinned, installed Linux runtimes on both clients. |
| `installed-sandbox.py` | Qualifies and manages each journey namespace and its private command socket. |
| `installed-model.mjs` | Serves the shared deterministic smoke model inside each journey namespace. |
| `harness.mjs` | What `journey.mjs` is made of, for further checks. |
| `bundle` | Builds the fixture relays for both Linux targets. |

## The journey

```sh
make ssh-journey                                     # twice, and the cleanup cases
make ssh-journey SSH_JOURNEY_ARGS="--distro ubuntu"
node qa/remote/journey.mjs                           # once, Debian 12, native
node qa/remote/journey.mjs --distro ubuntu --platform linux/amd64
```

It needs Docker, Go and node. The first run also builds the lab's image, which
needs the network. With that done one journey takes 35 to 45 s, and `make
ssh-journey`, which runs its four cases side by side on a lab each, about as long.
It is not part of `make smoke` or `make integration`.

Two Lunar processes with a data root each stand for two local profiles. The first
adds `~/work/alpha` and `~/work/beta folder`, the second `~/work/alpha`, and each
directory gets a conversation, all three at once. Checked are:

- **Payload.** The installed relay is the bundle's for the architecture of the host,
  by its SHA-256, and there once. Consent is asked for once per profile.
- **One launch.** Launching with the same key gives the same run, and with another
  `card_busy`, also after the restart. The agents' processes stay those of the first
  launch, and no other agent ever left a record on the host.
- **Isolation.** A supervisor, a tmux namespace, runs and a board per profile. Ending
  a run leaves the others alone.
- **Agent forwarding disabled.** The lab alias leaves `SSH_AUTH_SOCK` unset in
  all three tmux panes.
- **No TCP listener.** Those of the host (`ss -ltn`) are the same before, during and
  after the runs. The connections use no `ssh` port forwarding.
- **The cut.** Mid-turn, the host drops packets to sshd and Lunar's `ssh` processes
  are killed. The host is watched through `docker exec` meanwhile: the agents write
  on. Lunar is restarted while still cut and has its transcript. When SSH is back,
  before the turn is over, it catches up. Later the host's end closes the connections
  (`lab.sh disconnect`), which is repaired without a restart.
- **The transcript.** Event by event equal to the turn that is due and to the record
  that the agent wrote itself, so that a hole, a repeat or a swap fails.

`--all` also runs it with a failure and with a SIGINT, both mid-turn with SSH cut,
and expects exit 1 and 130. After each of the four cases no container, directory or
local process of it may be left.

The first lines say which distribution and architecture the host has, and whether
that is native to the Docker engine or emulated.

## Production provider journey

```sh
make ssh-providers
make ssh-providers SSH_JOURNEY_ARGS="--platform linux/amd64"
```

This uses the browser CLI's production host API with a verified OpenSSH route
and the production relay bundle. Go, Node.js and Docker are required. Docker
may fetch the lab image and `node:24-bookworm-slim` before the run. The Node
container runs with networking disabled and supplies only the interpreter.
The Linux lab keeps its outbound block in force. The providers use the Claude
and Codex TUI fixtures and the authenticated OpenCode HTTP/SSE fixture shared
with `cmd/lunar-relay/opencode_test.go`.

The journey uses two disposable profiles on one host. It exercises start at
the initial trust prompt, output during a partition, cancellation and delivery
of queued input across a partition with an outstanding approval, stale
answers, plan approval, interruption, a same-target native fork, and stop.
The delegated board case compares online access with a stale own-card cache,
refuses a sibling card, and makes the fixture exit offline after queuing its
note. Reconnection requires one board write or one explicit transcript
refusal. Revoking and granting trust again leaves the old run unauthorized.
A container restart removes the test processes while retaining their disk,
so the old orphan can be reconciled while the card gets a replacement. The
journey also checks that uninstalling one profile leaves the sibling usable.
The container, local processes and temporary profiles are removed on exit.

The remote file checks read text over SSH and use the same inspect and NDJSON
download endpoints as the Remote file dialog. They check that only the MP3
outside the registered project is marked outside and that both audio files keep
their names, sizes and SHA-256 digests in the profile's temporary Downloads
folder. A generated 50 MiB file checks that fresh Codex conversation events
arrive while a download is still in progress. The test also partitions SSH
after positive progress and checks the error, removal of the temporary file
and integrity of a retry after reconnection. The lab limits egress during the
large-file checks to make the progress window observable. Linux calculates each
source digest with `sha256sum`. Node calculates the saved-file digest locally.

The WAV is generated as silent PCM. The embedded MP3 was generated from silence
with the following command. FFmpeg is only needed to regenerate the fixture.

```sh
ffmpeg -v error -f lavfi -i anullsrc=r=8000:cl=mono -t 0.144 \
  -c:a libmp3lame -b:a 8k -write_xing 0 -id3v2_version 0 -f mp3 -
```

The elapsed HTTP stop time is reported separately from the exact two 200 ms
attempt budgets. The focused tests below check deadlines, 60 s retry and
24-hour capped backoff using fake time. They also cover journal corruption,
relay upgrades, and the export made by the desktop coordinator and opened by
the browser CLI with an observable SSH command.

```sh
go test ./internal/remotehost -run '^TestStopBudgetIncludesConnectionWait$'
go test ./internal/runs -run '^TestRemoteStopDecisionAndScheduleSurviveRestart$'
go test ./internal/remote/connmgr -run '^TestLiveRetryEveryMinute$'
go test ./internal/relay/journal -run '^TestDamagedFileIsRefusedUnchanged$'
go test ./internal/remote/deploy -run '^TestUpgrade(FromBeforeHandover)?$'
go test ./cmd/lunar -run '^TestExportIsIndependentAndTheCLIServesIt$'
```

An emulated journey tests the Linux executable for the reported architecture.
Host files supplied by the emulator, such as Rosetta's cache, are outside relay
cleanup checks. The container restart exercises process loss with retained
storage. A physical reboot and dropping an individual operation's reply are
outside this journey's failure injection.

## Live relay upgrade regression

```sh
node qa/remote/providers.mjs --live-upgrades
node qa/remote/providers.mjs --live-upgrades --distro ubuntu --platform linux/amd64
```

Run from the repository root with Go, Node.js, Docker and OpenSSH. The checkout
must include the 2.0.2 release commit `2c292c7` in its history. A shallow
checkout needs enough history for `git archive 2c292c7` to resolve. The lab
supports Debian and Ubuntu on Linux arm64 and amd64. The host can be macOS or
Linux. Prefer the native Docker architecture since the relay has bounded
startup and reconnect deadlines. The first run can fetch the lab base image
and the Node interpreter image. The disposable SSH host blocks outbound
traffic. The journey supplies its own SSH identity and known hosts, loopback
port, profiles, stores, provider stand-ins and private tmux sockets. It
removes the lab and stops the local Lunar processes on success or failure.

The journey uses the production Lunar API and Linux relay over OpenSSH. In a
separate profile it first installs a relay built from a temporary archive of
`2c292c7` for the lab architecture. A build of the current Lunar source stamped
as 2.0.2 loads the matching bundle. Once Codex is idle, the journey restarts
that profile with the regular Lunar binary and a current relay bundle. The
target fails after migrating the run store and before reporting readiness.
The original 2.0.2 executable resumes serving, and a read-only SQLite check
confirms the new `interrupted` column. Removing the fault and explicitly
refreshing reaches `ready`. Across both takeovers the journey checks the
original Codex session, tmux pane and process, and transcript prefix. It then
sends one follow-up and verifies the original conversation answers it.

The journey also builds several relays at the checkout's version and checks
that their SHA-256 digests differ. A build overlay removes the new Claude YOLO
setting from the first relay. The fixture emits the Bypass Permissions screen when
that setting is absent from a YOLO launch. The fixed build is the regular
bundle. Another build overlay adds a startup fault and readiness barrier to
the second successor. These overlays and their controls belong to the lab.

- Keep an idle Codex, a Claude emitting numbered transcript records with
  a pending permission, and the old blocked YOLO process in the same
  profile. Cut SSH and restart the local CLI pointing at the next bundle
  while the conversations stay alive.
- Replace the first supervisor and then inject failure after the second
  successor records its startup attempt. Confirm that the previous build
  takes over again. Retry in parallel through the normal machine refresh
  API. While the successor is held before readiness, check the ownership
  flock, submit a message against the original pending approval, and
  request a delegated board write from the live pane.
- At each confirmed upgrade, check the single serving supervisor PID,
  executable digest, recorded lock owner, original run IDs and tmux session,
  pane and process IDs. Recheck the same digest without replacing the owner.
  Compare the saved event prefix across the SSH cut, then require the full
  numbered sequence in order. Resolve the original approval and verify the
  queued turn and both board notes appear once. Exercise input and interrupt
  on the original Codex and write to the board from the original Claude
  after takeover.
- Verify the old YOLO process kept its launch settings and manual warning.
  A fresh YOLO launch passes `skipDangerousModePermissionPrompt: true` in
  `--settings` alongside hooks and reaches the fixture composer. A fresh
  automatic-mode launch has the hooks and omits the override.
- In a separate profile, start the idle-handover-only relay. The machine
  reports `handover_legacy_busy` and keeps the original pane and digest
  while the run is live. After it ends, refresh upgrades that profile
  using the original consent. The web model tests verify the wording for
  this pending reason.

Run the focused fault checks for the compatibility and recovery branches.
These cases use the Go relay and deployment harnesses. The real SSH
scenario above exercises failed startup and restored-source retry. The
incompatible stored state, newer-supervisor protection, lost confirmation
reply and journal failure cases are exercised by the commands below.

```sh
go test ./internal/relay -run '^TestLive' -count=1 -parallel=1 -v
go test ./internal/remote/deploy -run '^Test(Upgrade|ConfirmLiveRecoveryOnReconnect|LiveUpgrade)' -count=1 -v
GOFLAGS="-count=1 -p=4 -parallel=4" make test
make webtest
make smoke SMOKE_EXTRA=remote-add,ssh-journey,decisions
make ssh-journey
```

`TestVerifyLiveArtifact` is an additional Linux-only check. Run it on Linux
with `LUNAR_RELAY_VERIFIER_TEST_BINARY` set to the absolute path of a native
`go build -o <file> ./cmd/lunar-relay` build at its default `dev` version.
In the Debian 12 arm64 container with tmux 3.3a, the separate Go
`TestLiveSupervisorReplacement` timed out waiting for a naturally exited
worker to be reaped. The worker remained a zombie child of tmux. The Go
test passed on macOS and the production OpenSSH journey passed in the
Debian lab.

The browser checks use simulated SSH states. This regression uses synthetic
CLI traffic throughout and leaves real-provider behavior, physical host
reboots and other platform combinations to their own test runs.

## Agent forwarding after SSH reconnect

```sh
node qa/remote/agent-forwarding.mjs
node qa/remote/agent-forwarding.mjs --distro ubuntu --platform linux/amd64
```

This opt-in check needs Docker, Go, Node and the OpenSSH client tools. It
clears the inherited agent environment, creates its own agent with one
throwaway identity, and reloads sshd inside its own lab container to permit
forwarding. Its isolated SSH config uses the host key pinned by the lab,
disables connection sharing, and requests forwarding only for the positive
alias. The default SSH lab remains configured with forwarding disabled.

The fixture agent starts an identity probe inside its tmux pane. The probe
compares the full result of `ssh-add -L` with the generated public key and
reports only the result of the comparison or whether access is unavailable.
The journey partitions SSH and closes the SSH sessions while the fixture and
supervisor keep running. A fresh forwarding connection restores access for
the original pane and a new launch on the same supervisor. A second profile on
the disabled alias stays isolated. After another cut, reconnecting the original
profile without forwarding leaves its existing panes without access and its
next pane without a socket.

The command prints the host, OpenSSH and tmux versions and checks that its
container was removed. It stops its disposable agent and local Lunar processes
and removes the temporary profiles and credentials on completion, error,
SIGINT or SIGTERM.

## Directory completion timing

From the repository root, install the smoke browser dependency and run the
opt-in check against the disposable SSH lab. It needs Go, Node, Docker and
Chromium. Set `CHROME_PATH` if the smoke harness cannot find Chromium.

```sh
npm ci --prefix qa/smoke --no-audit --no-fund
node qa/remote/completion.mjs
```

The check shows cold SSH setup, fixture supervisor startup and relay handshake
as one separate measurement. It then collects two sets of 50 warm samples on
one SSH connection.

- **Relay** measures from the local QA bridge receiving a prefix to decoding
  directory suggestions returned by the fixture relay over the production
  OpenSSH stream, relay protocol and Go suggester.
- **Browser** measures from an input event in the production Add remote target
  dialog to the first visible ghost in the DOM. Each displayed suggestion must
  be usable with Tab and arrive in strictly less than 200 ms. There is no
  debounce in the current dialog. This includes browser fetch, the QA bridge,
  transport and DOM update. The QA bridge supplies a synthetic ready machine
  and skips product inventory, authorization and setup. The clock stops at
  DOM observation. It does not measure compositor paint or OS input delivery.

The report gives attempts, drops, median, nearest-rank p95 and maximum. Latency
statistics use the successful samples. The check also verifies that the relay
classifies a missing directory as absent, completion below a missing parent
returns no names and the browser suppresses a real reply deliberately delayed
by at least 240 ms. The delayed and missing cases are outside the timing samples.
Run `make smoke SMOKE_EXTRA=remote-add` for the dialog's setup and save behavior.

For an explicitly authorized Linux fixture target, the operator can supply an
SSH alias or destination in `LUNAR_COMPLETION_TARGET` through the environment
and run `node qa/remote/completion.mjs --live`. Reviewers use the default lab.
Live mode needs an existing trusted SSH route with non-interactive
authentication and Linux `flock`. It starts fresh connections without sharing
and requires host verification. An independent control SSH session owns the
private temporary tree and verifies that the fixture relay releases its lock,
its sockets are gone and the tree is removed. The check verifies fresh SSH
access before and after. The destination is never sent to Chromium or printed
in the report.

## Authorized Linux host readiness

On a Mac with Go, Node and system OpenSSH, set `LUNAR_QA_SSH_TARGET` privately
to the authorized destination and run:

```sh
node qa/remote/host-readiness.mjs --mac --interactive
```

Run with no flags to check the browser CLI host API. Both routes require
an explicitly authorized destination. Mac fixture routes additionally require
a separately agreed operator session. With `--mac`, the
packaged app uses the desktop QA driver to call that app's own API from
WKWebView. Both paths use the production relay, a strict system SSH route,
separate temporary homes and a synthetic directory with spaces. The SSH shim
keeps the real destination out of the test profiles. Only terminal output
from the runner is suitable for the QA report.

The Linux host needs tmux, Git, Python 3 and a systemd user manager that
enforces `RestrictAddressFamilies=AF_UNIX`. The runner checks that both TCP
and UDP socket creation fail for IPv4 and IPv6 before it installs the test
relay. It can inspect existing CLI installations with disposable runtime
configuration. The host inventory checks for executables in the SSH command
path and Lunar's standard Linux install locations without executing them.
The relay readiness report separately shows state, version, floor and reason
from the isolated home. It starts a separate private tmux pane running only `sleep`
to check the directory and teardown. It stops the services it started and
checks a fresh SSH login while the independent control connection is open.

### Installed Linux runtime journey

Use the same Mac prerequisites as the preflight, including a logged-in Mac
desktop and an explicitly agreed interactive session. The Linux destination needs distribution bubblewrap, tmux, Git,
Python 3 and working unprivileged user and network namespaces. Supply the
explicit, authorized destination in `LUNAR_QA_SSH_TARGET`. Set
`LUNAR_QA_LINUX_BIN_DIR` to a local directory containing the verified native
Linux executables for the destination architecture, named `claude`, `codex`,
`opencode` and `node`. Use the [pinned versions and publisher verification
instructions](runtime-sandbox.md#pinned-linux-x86-64-candidates) plus a trusted
Node 22 or newer Linux binary. The runner uploads copies after the standalone
host probe passes and removes the copies at teardown. For a disposable replay,
`LUNAR_QA_SSH_CONFIG` can point to its generated SSH configuration and
verified host key.

```sh
node qa/remote/host-readiness.mjs --installed --interactive
```

The default replay uses Claude Code 2.1.354, Codex 0.174.0 and OpenCode 2.5.1.
For the legacy Claude folder-trust regression, use a separate artifact
directory with Claude Code 2.1.337 and the same Codex, OpenCode and Node
binaries.

```sh
LUNAR_QA_CLAUDE_VERSION=2.1.337 LUNAR_QA_LINUX_BIN_DIR="$legacy_bin_dir" \
  node qa/remote/host-readiness.mjs --installed --interactive
```

The runner uses the production browser CLI and packaged Mac WKWebView. Each
client gets its own network and PID namespaces, clean runtime profiles, relay,
tmux sockets, synthetic repository and local board. The runner requires the
containment probe in each journey namespace and checks the shared deterministic
smoke model over loopback before launch, trust, question answers, follow-up and
release of a held reply. The OpenCode turn checks also verify the configured
model ID observed by the loopback stub. Missing containment, mismatched versions and unavailable
stand-ins fail the run. Its stream-loss check closes only the selected test
relay attachment, holds reconnects until the archived transcript is checked,
and then verifies recovery, queued delivery and the original tmux pane.

The runner holds independent system SSH control while it releases the temporary
namespaces, checks that the leases ended, removes its own remote tree and checks
a fresh login. Its output records the source revision, sanitized versions and
client outcomes. Build from a clean checkout to tie results to the revision. Run it
only by explicit invocation. Use a disposable offline Linux SSH lab for review
replays. The lab image needs the Ubuntu probe prerequisites and namespace
options in [the sandbox replay](runtime-sandbox.md#disposable-replay), together
with the [SSH lab's outbound block](../ssh/entrypoint.sh). The standard fixture
replay remains `make ssh-providers`. Keep separate manual live-provider
acceptance pending explicit authorization on the assigned card.

## For further checks

Run this example from the repository root with `node --input-type=module`
and the code on standard input.

```js
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { Lab, Lunar, buildFixtures, settle } from "./qa/remote/harness.mjs";

const base = fs.mkdtempSync("/tmp/lunar-check-");
const lab = new Lab(path.join(base, "lab"));
let one;
try {
  await lab.up({ distro: "ubuntu" });
  const { lunar, relays } = await buildFixtures(base, "/tmp/lunar-check");
  one = new Lunar({
    name: "one", binary: lunar, relays, dir: path.join(base, "one"), sshConfig: lab.config,
  });
  await one.start();
  const { target } = await one.addDirectory(lab.alias, "/home/lunar/work/alpha");
  const card = await one.card("title");
  const { status, body: run } = await one.launch("key", card, target.id, "hello fixture:count=100");
  assert.equal(status, 200, JSON.stringify(run));
  assert.ok(run.id);
  console.log(run.id);
} finally {
  await settle();
  await one?.stop();
  await lab.down();
  fs.rmSync(base, { recursive: true, force: true });
}
```

- Call `settle()` to end steps in progress, stop every Lunar, and call `lab.down()`
  to remove the lab. Then remove `base`, which holds the fixtures and profiles.
  For interruptible checks, follow `journey.mjs` so SIGINT and SIGTERM trigger
  the same cleanup. The steps run in sessions of their own.
- `lab.look(command)`, `agents()`, `records(root)` and `listeners()` see the host
  without SSH, so also while it is cut. An agent has a record only once it got its
  first message.
- The turn has to outlast the cut. `journey.mjs` fails, rather than pass without
  having tested the resync, if it does not.

## Limits

- The cut is made in the container and by killing `ssh`, not on a network between two
  machines: Docker Desktop's port proxy is in between.
- `linux/amd64` was only tried emulated, by Rosetta on an Apple silicon Mac. Docker on
  Linux was not tried.
- `journey.mjs` uses a synthetic runtime. `providers.mjs` uses the production
  launch route with stand-ins for the installed provider programs.
