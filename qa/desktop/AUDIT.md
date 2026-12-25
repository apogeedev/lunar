# Mac QA integration audit

QA card `lunar-i5dmzh` compares `24bc7a0ad6a501ce9393210f34116c5d434ec01e`
with integrated `92429d807b706f9e8af1d9a0fe7889223a1d492f`. The comparison
uses the two trees and the initiative handoffs. The parent integration card
`lunar-ld7pa5` records two complete hidden runs (57.51 and 63.60 s wall).
The second overlapped other verification. Earlier all-12 pass evidence is on
`lunar-7cpgwg` (note 2670). It lacks matched foreground and wall-time
measurements. The historical seven-job timing and the ten-job estimate cover
different workloads.

## Coverage carried forward

The [traceability matrix](../TRACEABILITY.md#mac-app) names the individual Go
owners and selectable jobs. The following reconciles the six original files
against the assertions that run now.

| Original journey | Current assertions and mode | Coverage boundary |
| --- | --- | --- |
| `run.mjs` | Hidden `run` asserts secure `wails://localhost/`, live WKWebView and binding, build metadata, Unicode POST/GET, PUT/DELETE and API statuses, missing credentials, real Web Locks and UUIDs, private files and fake tools, no TCP listener, empty menu, no attached sheets, idle Overview and persisted setting and localStorage after Quit. `agent` checks cold-restart card persistence, expired binding/session and actual prompt, pane and End. Browser `smoke` checks DOM text, lanes and layout. `TestSettingsAPI` and `TestMissingOrForgedBindingIsRefusedBeforeAnyHandler` exercise server validation. | Browser HTTP checks cannot show how WKWebView renders Overview. Exact baseline lane/layout and invalid-value PUT assertions are no longer repeated over the scheme. Ended history survives in browser and storage checks, including `TestEndedRunIsReadFromStorage`. Neither hidden success nor agent checks a live fixture's ended run read back after another native cold launch. |
| `agent.mjs` | Interactive `agent` checks tool discovery/refusal, fixture trust and exact turn records, real tmux and filesystem identity, Command-W plus 35 s quiet interval before queued delivery, same route/draft/run through reopen and second launch, CLI/app root exclusion, isolated second app, Quit and live pane adoption, queued delivery once, and End. Full `launcher`, `composer` and `history` smoke cover input and transcript behavior through the HTTP board. | LaunchServices `open` and posted keys approximate Finder/Dock and physical input. The quiet interval gives App Nap an opportunity without proving that the OS napped the app. Fixture activity and trust do not cover installed runtimes. |
| `parity.mjs` | Interactive `parity` keeps one WebKit `DataTransfer` move checked through the actual API, AppKit text/edit/menu keys, WK navigation for popup, same-window and frame cases, real folder sheet with busy/cancel/choose, file opener handoff, native Quit draft and alert, sign-in opener and Cancel, notification preferences and exact target callback, and same-root bundle replacement. `smoke`, `projects`, `collapse`, `decisions`, `history` and `onboarding` cover UI repeats. `TestDecide` and `TestOpenFileAPI` exercise policy and file boundaries. | The opener and Notification Center recorders capture arguments and payloads. Frame and placement checks use synthetic events. Physical input, protected folders, banners and signed upgrade need [M1–M8](MANUAL.md). |
| `profiles.mjs` | Interactive `profiles` keeps actual legacy CLI migration, profile switch and reload, stale A/B/A writes, save wait/refusal, matching card/run IDs on copied boards, two live panes with independent stores, exact background delivery, independent preferences, callback routing, cold launch, restart and second-launch behavior. `qa/smoke/profiles.mjs` checks badge/keyboard/creation and transfer UI. `TestProfilesListAndCreate`, `TestSwitchRefusesOldPagesEvenWhenTheirBoardIsShownAgain` and `TestIdenticallyNumberedRunsOfTwoProfiles` exercise real server/catalog behavior. The transfer journey observes CLI profile controls and endpoint absence. | Chromium intercepts the Mac profile API. Its refusals and list responses are UI evidence. Native save failures are injected at fetch; chooser and notification clicks use driver replies. System accessibility and banner workflows need M9. |
| `transfers.mjs` | Interactive `transfers` keeps four native picker operations around a real CLI → Mac → export → edited Chromium CLI board → reimport round trip. It checks ended history, permission mode, non-first local folder and immediately edited draft, SSH consent, inventory and independent edits. Go `TestImportRefusals`, `TestExportIsIndependentAndTheCLIServesIt`, `TestExportRapidEditThenExportKeepsTheLastText` and `TestDeleteDefaultAfterSwitchingSurvivesARestart` own store/refusal/deletion behavior, including export beside a live sibling and files preserved after deletion. | This Chromium leg writes a real exported store. The Settings transfer cases in browser `profiles` use API doubles. The picker answers are programmatic. Real TCC Allow/Deny and deletion via the native UI remain M10. |
| `ssh.mjs` | Interactive `ssh` asserts both bundled relay targets in the manifest and the deployed digest for the lab architecture, real OpenSSH, mixed chooser, login opener and fresh consent, idle cold start, independent profile selection/drafts and explicit recheck, real hidden queue and target callback, orphan warning and sibling reconciliation after partition. It asserts scoped process, socket, container, network and file teardown. Browser `remote-add` and `ssh-journey` check readiness/sign-in and the file viewer with intercepted transport. `make ssh-journey` and `make ssh-providers` use a disposable real Linux relay for reconnect and file read. `TestRemoteFileRead` checks real server authorization/path rules. | Browser replies do not prove SSH worked. The other architecture's payload does not run in this lab. Mac viewer behavior on a real system click and provider authentication remain M11–M12. The two hardened jobs add ad hoc runtime signing, with repeat launch evidence pending. |

The six injections still require an individual exit 1, a single exact
journey failure and its proof marker, followed by process, socket and file
proofs. The hidden aggregate requires native and workspace observation as
well. These are distinct from a setup error, refused preflight, forced kill
or ordinary SIGINT delivered by the caller.

| Injection | Live prerequisites and intended failure | Status |
| --- | --- | --- |
| `run-agent` | Actual fixture tmux pane at scripted block, live with no kickoff at 15 s | Observed hidden |
| `run-page` | Exactly one kickoff to the live pane, WKWebView started the evaluation that reached the 3 s deadline | Observed hidden |
| `agent-hidden` | Busy live pane, queued turn and Command-W hidden AppKit window, 15 s delivery deadline | Stub grading only. Native pending |
| `agent-interrupt` | Same prereqs as `agent-hidden`, then SIGINT | Stub grading only. Native pending |
| `profiles-timeout` | Two delivered kickoffs on separate live sockets, hidden AppKit window before and after 3 s timeout | Stub grading only. Native pending |
| `profiles-interrupt` | Two live sockets and hidden window, then SIGINT | Stub grading only. Native pending |

## Focus and isolation

The distinct bundle ID and fixture build tag fence the hidden path. The
workspace observer arms before spawn, stays up across restart and controlled
startup failure, and checks pending events and workspace registration after
quit. AppKit interceptors and event logs supply independent window and key
evidence. A transient fixture event still fails after a quiet snapshot.
`hidden.test.mjs` exercises the real observer's bundle filter using same-process
notifications and synthetic AppKit events without creating a window. This
exercises event handling. It leaves OS delivery under real focus transitions
to an operator test.

The normal app and regular fixture package tests verify that both lack
`LSUIElement`. The tagged Go checks cover the regular Wails policy. The diff
keeps native focus restrictions behind `HiddenFixture`. Ordinary builds still
request regular activation. No new hidden tool call requires a key window.
The native monitor sees the fixture only and does not grade unrelated app
activation. Window samples are backed by AppKit event interception. The
observer does not sample every machine-wide WindowServer surface.

The routing tests exercise direct refusal, malformed and conflicting modes,
unsupported hosts, both remote Mac flags, hardened dispatch, expected failure
markers and bad cleanup, fail-fast after missing observation, and signal
forwarding. Dry-run Make recipes confirm the default target supplies
`--failures` alone and opt-in adds `--interactive`. Browser-only host-readiness
still needs an approved destination. No destination is needed for the routing
stubs.

### Findings for follow-up

- A `TMPDIR` inside the user's home makes the `run` isolation assertion flag
  the fixture's own files as foreign. From a checkout under the home
  directory, create a private scratch subdirectory and use it as `TMPDIR` for
  `make qa-mac QA_MAC_JOB=run`. Expect the lsof assertion to fail, with clean
  observed teardown. Use the ordinary OS temp directory for unattended
  checks. A path classification fix should distinguish the run's resolved
  private subtree from other home paths.
- `run` starts collecting page errors after the bound Overview becomes
  ready. Errors logged before that point that do not prevent readiness are
  outside its explicit zero-errors assertion. The packaged startup check
  could arm logging earlier.
- Agent and profile failure fixtures retain separate native builds for
  closely related prerequisites. All three hidden jobs also rebuild the
  bundled app and observer separately, and each hidden injection rebuilds
  the seed and lazy tmux teardown helper. Preserving unique roots and bundle
  IDs is required even if repeated compilation can be reduced. The
  diagnostic hidden probe repeats the success job's startup/restart checks
  and stays out of the standard suite. A separate cold app and the replacement
  build in parity prove different properties. Use the tightened portable
  tests for ordinary board and transfer API defects.

## Unattended run evidence

The integration revision ran on an ARM64 MacBook Pro with macOS 27.2.1,
Go 1.27.5, Node 26.15.1, npm 11.21.3, tmux 3.8a and installed Xcode
Command Line Tools. Go build and module caches were populated and the
Playwright browser was already cached. This checkout started without local
smoke Node dependencies. Smoke installed `playwright-core` 1.65.2. Each
native job built its own bundle under a new
private root. The three retained sequences ran serially with the normal OS
temporary directory and the default Make selector.

| `/usr/bin/time -p make qa-mac` | Hidden run | Blocked agent | Page deadline | Wall |
| --- | ---: | ---: | ---: | ---: |
| 1 | 17.31 s | 25.67 s | 14.12 s | 57.20 s |
| 2 | 17.20 s | 25.66 s | 14.09 s | 57.05 s |
| 3 | 17.25 s | 25.61 s | 14.29 s | 57.26 s |

Each sequence recorded three bundle/observer builds (20.96–21.17 s combined),
two seed builds (0.97–1.01 s combined), five graded launch attempts (3.27–3.35 s
combined, including restart and controlled failure), and three cleanups
(2.96–3.07 s combined, including the lazy tmux helper). Observed foreground
occupancy was zero in these runs. Each aggregate passed all three selected
jobs. Across 15 attempts the guards reported zero unexpected activation,
display or key events. There were no owned app or agent processes, remaining
board sockets, or run files. macOS retained three empty protected WebKit
directories per job. Trials using a custom temp directory under the checkout
failed the isolation assertion in 22.22, 17.37 and 17.38 s wall, with verified
native exits and explicit fail-fast before the injections.

The concurrent isolation check took 28.17 s wall, overlapping smoke setup.
It started two `run-agent` aggregates and waited for a live pane on each
of their distinct sockets. SIGINT interrupted one aggregate. It exited 1
with the signal recorded, no injected marker and verified teardown. The
other socket survived cleanup and its aggregate finished with the exact
blocked-agent marker and exit 0. Both roots, processes and sockets were
checked after exit.

To reproduce the overlap, launch the following from the checkout in one
shell. Use an external temp root for each process and keep each aggregate PID.

```sh
first=$(mktemp -d /tmp/lunar-audit-first.XXXXXX)
second=$(mktemp -d /tmp/lunar-audit-second.XXXXXX)
TMPDIR="$first" node qa/desktop/all.mjs --job=run-agent >"$first.log" 2>&1 &
first_pid=$!
TMPDIR="$second" node qa/desktop/all.mjs --job=run-agent >"$second.log" 2>&1 &
second_pid=$!
```

Find the two `lunar desktop-*/data` paths under the scratch roots. Compute
each socket from its resolved data directory with
`node --input-type=module -e 'import { realpathSync } from "node:fs"; import { tmuxSocket } from "./qa/smoke/harness.mjs"; console.log(tmuxSocket(realpathSync(process.argv[1])));' "$data_dir"`.
Use `tmux -S "$socket" list-panes -a -F '#{pane_dead}'` on each socket.
As soon as both print `0`, send `kill -INT "$first_pid"`. Confirm
`wait "$first_pid"` returns 1, the second pane is still live, and
`wait "$second_pid"` returns 0. Verify both logs contain the observation,
process, socket and file cleanup proofs. The first must report SIGINT and the
second the 15 s error and its proof marker. Confirm both scratch directories
are empty and both socket paths are gone, then remove the scratch directories
with `rmdir "$first" "$second"`.

### Go, Node and headless browser evidence

| Invocation | Wall | Result |
| --- | ---: | --- |
| `env GOFLAGS='-p=1 -count=1' make test` | 536.74 s | Passed all packages. There was overlap with the smoke retries. |
| `make webtest` | 13.08 s | 248/248 passed. |
| `node --test qa/desktop/*.test.mjs qa/smoke/run.test.mjs` | 20.68 s | 43/43 passed, zero skips. |
| `go test -count=1 -tags desktop,production ./internal/desktop` | 2.25 s | Passed, including regular activation policy. |
| `go test -count=1 -tags desktop,production,fixture,fixturehidden ./internal/desktop` | 2.28 s | Passed, including hidden host policy. |
| `make ssh-journey` | 40.12 s | Both relay journeys passed. The separate failure and interrupt cases proved cleanup. |
| `make ssh-providers` | 67.56 s | Passed readiness, real remote file read, provider fixtures, partition recovery, sibling independence and teardown. |

The tagged Go tests emitted host SDK versus link-target warnings. They ran on
macOS 27.2.1. Older macOS compatibility remains unverified by this audit.
Both SSH checks used the cached local Debian 12 arm64 lab with tmux 3.3a and
real OpenSSH. The Mac packager and installed host readiness checks still need
their operator sessions.

The full smoke plan used the installed cache browser and the default two
workers. All 23 scripts passed in full across the final set of invocations.
The first Make run and first remainder run exited nonzero. These are
coverage results across retries. They do not yield a clean suite timing.

| Invocation | Wall | Result |
| --- | ---: | --- |
| `make smoke-full` | 373.33 s | 5 passed. Onboarding failed 2 of 52 assertions. 17 unstarted. |
| Full `onboarding.mjs` retry with `runScripts` | 31.73 s | Both helper PID assertions failed again. |
| Full plan less the first 6 scripts, same build and 2 workers | 201.65 s | 15 passed, including `remote-add` and browser `ssh-journey`. The profile keyboard-menu phase timed out, leaving folders unstarted. |
| Full `onboarding.mjs` second retry with `runScripts` | 31.39 s | 52/52 passed. |
| Full folders and profiles through `runScripts`, serial | 30.59 s | Both passed. Profiles passed 142/142, including Enter and ArrowDown. |

Select retries without rebuilding by calling
`runScripts(plan("full").filter(({script}) => names.includes(script)))`
from `qa/smoke/run.mjs` as a Node module, where `names` contains filenames
with the `.mjs` suffix. The serial selection passed `{ jobs: 1 }` as the
second argument. Onboarding reads the last OpenCode serve PID and checks it
once. A diagnostic copy happened to observe a live, owned helper and passed.
The PID failure and profile menu deadline remain separate follow-up findings.

## Performance and operator run sheet

Keep build/setup, launches, foreground time and elapsed wall time separate.
The [source inventory](README.md#measuring-suite-costs) counts 25 → 19 normal
packaged launch attempts and 25 → 16 foreground attempts. Six injections
remain. Two moved to the hidden mode and take at least their intentional
15 s and 3 s deadlines. Neither launch counts nor scripted waits measure the
foreground occupancy of the suite. Agent alone retains 35 s hidden and 5 s
closed observation periods. Full wall time must also account for the extra
hidden guards and build work, including independent bundles.

| Goal | Outcome |
| --- | --- |
| Zero unexpected activation or display in unattended runs | Passing native runs reported zero observed events. Foreground checks were gated. |
| At least 75% less foreground time | Pending matched foreground observations. |
| At least 50% less total desktop wall time | Pending timing of all 12 equivalent baseline and split integrated jobs. A hidden subtotal cannot substitute for the integrated total. |
| Net verification time saving | Pending matched desktop, Go, Node, browser and SSH workload costs. Browser route doubles and local SSH labs are separate layers. No added-cost or net percentage is supported by the measured data. |

The commands below that open fixtures need a **separately agreed operator
session**. Budget 45–60 minutes for one warm timing pair plus both hardened
jobs with Docker images already available. Treat this as a scheduling
estimate and reserve more time for cold builds, retries and image pulls. The
manual checklist reserves about 30 minutes for its disposable-data checks
and needs separate scheduling for provider and signed upgrade cases.

1. On the same spare Apple silicon Mac and disposable session, prepare a
   checkout at the exact baseline and another at the integrated revision.
   In each, run `npm ci --prefix qa/smoke --no-audit --no-fund` outside the
   timed section. Confirm local Docker, Debian lab requirements, offline
   Node donor image, Chromium and tmux. Fix the tool versions, architecture,
   environment, cache state and worker settings across the pair. Warm each
   checkout in the same way and record cold and warm evidence separately.
2. **Baseline, operator only.** Run `/usr/bin/time -p make qa-mac` in the
   baseline checkout. This revision launches foreground fixtures by default.
   Expect six successes and all six proven injections with cleanup.
3. **Integrated.** Run `/usr/bin/time -p make qa-mac` followed by
   `/usr/bin/time -p make qa-mac-interactive` in the integrated checkout.
   Both must exit zero. Sum the two wall times. Verify the three hidden
   jobs have observation/exit proofs and all nine interactive jobs are in
   the summary. Capture per-job build/setup, launch/relaunch, teardown and
   elapsed data. The older runner logs whole seconds per job and lacks the
   new phase data. Mark phase values unavailable unless collected separately.
   Use the same timestamped foreground/visible-window observation for both
   trees, such as a screen recording of the disposable session annotated
   against the job logs. Count the union of intervals with a fixture in
   front or visible, without double-counting overlapping windows. Record
   the observation resolution and keep recordings private. Report absolute
   times and `100 × (baseline − integrated) / baseline` for matched values.
4. Time `env GOFLAGS='-p=1 -count=1' make test`, `make webtest`,
   `make smoke-full`, `make ssh-journey` and `make ssh-providers` in both
   checkouts, serially with the default two smoke workers. Include runner
   unit tests where present and record the added cost for new suites.
   Count any separately required new check once. Report deltas by layer and
   across the full verification workload. Report the SSH fixture already
   inside Mac QA as desktop time.
5. Run the separately selected hardened checks
   `make qa-mac-interactive QA_MAC_JOB=parity-hardened` and
   `make qa-mac-interactive QA_MAC_JOB=ssh-hardened`. Keep signing flag,
   overlay, replacement and relay evidence with the respective results.
   Run `make release-check` and `make release-test` for ZIP inspection and
   Apple-service stand-ins. These two package commands require no GUI
   launch. Use the [release procedure](../../docs/MACOS_RELEASE.md) and
   [M1–M12](MANUAL.md) for actual release, system and signed-upgrade evidence.
   Keep hardened, release and manual timings outside the 12-job comparison.

Host readiness is a separate acceptance operation. When the destination and
session have both been approved, set the destination privately and run
`node qa/remote/host-readiness.mjs --mac --interactive`. The installed
variant uses `node qa/remote/host-readiness.mjs --installed --interactive`
after the pinned Linux executables and containment prerequisites are in place.
Record sanitized client outcomes and scoped cleanup from the runner.
[Authorized host prerequisites](../remote/README.md#authorized-linux-host-readiness)
