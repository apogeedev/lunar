# Card-agent milestone: appendix cases and their tests

Every case of the milestone's test appendix, and what runs it. None of these
tests contacts a provider or uses quota.

| Runs with | What |
| --- | --- |
| `make test` | Go tests, named `Test…` below. Those of `internal/runs` and `internal/launch` use real tmux panes |
| `make webtest` | `qa/settings/*.test.mjs` |
| `make smoke-full` | the packaged app in a browser, including `remote-add.mjs` and `ssh-journey.mjs` |
| `make integration` | the installed CLIs: `TestE2E…`, `TestIntegration…`, `real.mjs`, and `runtimes.mjs`, which drives them through the packaged app |
| `make ssh-lab` | the disposable SSH hosts of [ssh/README.md](ssh/README.md) for SSH-target checks; outside this milestone and outside smoke |
| `make ssh-journey` | a whole remote conversation over real SSH on such a host ([remote/README.md](remote/README.md)); outside this milestone and outside smoke |

The routine `make smoke` runs only part of these browser checks: `smoke`,
`folders` and `resume` in full, and the opening journeys of `launcher` (through
"Launch", then a fresh run), `composer` (through "Replace, cancel and edit") and
`decisions` (through "Permission"). Every other browser step named below runs in
`make smoke-full`, or in `make smoke SMOKE_EXTRA=<names>`, which runs the named
scripts in full. A change to a case needs its scripts in full;
[smoke/README.md](smoke/README.md#which-run-a-change-needs) says which.

`make integration` needs `claude`, `codex` and `opencode` on PATH and fails if
one is missing or too old (`TestIntegrationRealPATH`, `real.mjs`,
`runtimes.mjs`). On macOS its two Claude Code sign-in checks also fail outside a
disposable user or VM; see [smoke/README.md](smoke/README.md).

"Forms" below are the steps of `runtimes.mjs` defined in `smoke/forms.mjs`. Each
form is filled in on the page and answered by the installed CLI. The check
compares the answers Lunar records, the tool result the model is given, the
number of model turns, and the recap after a reload.

## SSH targets and conversations

| Case | Tests |
| --- | --- |
| Fresh aliases, keyboard focus, machine switching, setup consent and cancellation, privacy-safe failures, missing directory and local launch | `remote-add.mjs`, `TestSSHSetupOnBothHosts`, `TestSSHCancel`, `TestSSHLaunchDirectoryCheck` |
| No connection from typing, idle startup or opening Targets, one refresh per machine, missing and signed-out runtimes, confirmed sign-in and ready launch | `remote-add.mjs`, `ssh-journey.mjs`, `TestSSHRuntimesCache`, `TestSSHSignIn` |
| Tab-usable directory suggestions below 200 ms, late and stale replies | `remote-add.mjs`, `TestSSHDirectorySuggestionsOnlyBorrowReadyLinks`, and `qa/remote/completion.mjs` for the same latency bound over the Linux lab connection |
| Fresh and saved target launches from the CLI's local board, guarded read-only file viewer, cached transcript, permission gating, queue replacement and delivery, Stop, orphan confirmation and cleanup | `ssh-journey.mjs`, `TestRemoteConversationSurvivesARestart`, `TestRemoteFollowUpsWhileAway`, `TestRemoteOrphanOfferThroughEndAPI`, `TestSSHForgetKeepsOrphanCleanupUntilExplicitAbandonment` |
| Cached assigned card, offline bdd notes, ordered replay and refusal | `TestRemoteNotesWrittenWhileAway`, `TestStartContextIsReadOffline`, `TestOfflineNotesArriveOnceInOrder`, `TestQueuedNotesThatCannotBeAdded` |
| Actual CLI, OpenSSH and Linux relay with no native picker or provider account, profile-local boards and isolation through disconnect and stop | `make ssh-journey` in the disposable Linux lab |
| Packaged payload integrity, SSH setup, mixed picker, readiness, decisions and remote viewer in WKWebView and Chromium | `qa/desktop/ssh.mjs` via `make qa-mac`. Real OpenSSH, bundled relay, Linux tmux and local boards. Fixture provider, folder panel answers and system opener. |
| Matching aliases and card IDs, imported targets without inherited authority, idle cold start, independent relay/tmux, hidden queue, profile notification routing, restart and explicit abandonment | `qa/desktop/ssh.mjs`. Actual transfer, lifecycle and transport, with fixture Notification Center and click callbacks. See [manual checks](desktop/MANUAL.md) for Finder, system banners, keyboard and provider pages. |

## Questions

| Case | Tests |
| --- | --- |
| Q1 | Forms "Q1" (all three); `decisions` "Claude Code question through its adapter" |
| Q2 | Forms "Q2" (all three; Codex sends custom text as a note); `decisions` "Question form on a launched run"; `decisions.test.mjs` |
| Q3 | Forms "Q3" (Claude Code, OpenCode; Codex has no multi-select); `TestClaude339QuestionScreens` (checkbox state); `TestQuestionResults` |
| Q4 | Forms "Q4" (Claude Code, OpenCode); `TestQuestionResults`, `TestRecapKeepsTheSentReply`; `decisions` "with no choices invented from text" |
| Q5 | Forms "Q5" A and B (all three) |
| Q6 | Forms "Q6" (all three); every form is first checked to be blank |
| Q7 | Forms "Q1" (submits at once), "Q5" B (cursor with descriptions), "Q5", "Q6" (tabbed review, Submit focused); `TestClaude339QuestionScreens`, `TestStuckReviewIsRetriedOnceAndStaysRetryable`. Lunar never presses number keys, so auto-advancing shortcuts are not used |
| Q8 | Forms "Q8"; `TestE2EConversation` (previews; Claude Code 2.1.339 refuses the test's preview question, so its preview screen is not exercised there); `TestRefusalsPressNothing`, `TestUnknownAskLayoutDoesNotReportStale`; `decisions` "no custom row where the runtime has none", "Codex questions without that row" |
| Q9 | `TestDroppedConfirmationIsPressedAgain`, `TestStuckReviewIsRetriedOnceAndStaysRetryable` |
| Q10 | `TestCorrelation`, `TestTemporaryID`, `TestRepeatedRequestGetsItsOwnTemporaryID`, `TestRenamedRequestIsAnsweredOnce`; `transcript.test.mjs`; `decisions` "A temporary id replaced while away" |
| Q11 | `decisions` "Two tabs, and an older response still on its way", "A late response to a replaced request"; `TestRequestReplacedBetweenTicks` |
| Q12 | `TestQuestionResults`, `TestQuestionResultMustConfirmSubmittedAnswer`, `TestAnswersForOtherQuestions`, `TestUnusableResultsAreNotAnswers`, `TestLostAcknowledgmentIsUnconfirmed`; `decisions` "Results that confirm nothing", "A reply whose acknowledgment is lost", "Codex records no result at all" |
| Q13 | `TestScreens` (Claude Code and Codex), `TestClaude339QuestionScreens`, `TestQuestionNeedsItsForm`, `TestCorrelation`; `decisions` "the request is not shown twice" |
| Q14 | `decisions` "Question form on a launched run" to "Submit", "A run that ends while asked"; `runtimes` "a question across a restart", "end" |
| Q15 | Forms and `runtimes` "a question across a restart" (all three); `TestE2EConversation`, `TestIntegrationCodexSession`, `TestIntegrationOpenCodeAdapter`; `TestQuestionReplies`, `TestQuestionSaysWhereNotesStandAlone` |

## Decisions

| Case | Tests |
| --- | --- |
| D1 | `TestAllowedToolResultComesLater`, `TestRefusalNeedsItsResult`, `TestScreens` (two to four choices, later cursor, footer), `TestPermissionRequests`, `TestDialogShowsTheWholeInput`; `runtimes` "launch", "deny", "a broader grant" (all three); `decisions` "Permission" |
| D2 | `TestIdenticalNextPermission`, `TestEarlyApprovalIsOfOneCall`, `TestPermissionRequests`, `TestPermissionIdentity`, `TestReplacedPermissionIsNeverConfirmed`, `TestStalePermissionBeforeFirstWrite`, `TestApprovalChangedUnderTheAnswer`; `decisions` "A late click on a replaced request" |
| D3 | `TestScreens` (both), `TestDecisionNeverReachesATrustDialog`, `TestApprovalNeedsAMatchingCall`; `decisions` "Codex selection through its adapter", "Codex command approval through its adapter" |
| D4 | `TestOnlyOwnRequestsAndOfferedActions`, `TestIntegrationOpenCodeAdapter`; `decisions` "Permission", "another run cannot approve it" |
| D5 | `TestE2EPlan` (installed Claude Code), `TestPlanAndInterrupt`, `TestPlanResultMustConfirmDecision`, `TestPlanDecidedOtherwiseThanSent`; `decisions` plan steps; `decisions.test.mjs` |
| D6 | `decisions` (keyboard answers, Escape, repeated click, failures kept in view, "A Codex approval pinned above the prompt box"); `runtimes` "nor does choosing YOLO answer it", "which choosing YOLO does not answer"; `launcher` "The permission mode changes under a Start" |

## Launch and lifecycle

| Case | Tests |
| --- | --- |
| L1 | `folders`; `TestPick`, `TestFoldersAndPermissionMode`, `TestLaunchRevalidatesFolder`, `TestDirectoryRemovedBeforeSpawnRunsNothing`. The real macOS dialog is a manual check in smoke/README.md |
| L2 | `launcher` "Blank launcher and folders", "Selections" (a click outside closes a menu, then the launcher), "Drafts", "Malformed saved draft", "Unavailable storage"; `launch.test.mjs`, `model.test.mjs` |
| L3 | `TestConcurrentStartsReserveOnce`, `TestCrashAroundSpawn`, `TestLateSpawnCannotOverlapReplacement`, `TestRetryWithSameKeySpawnsNothing`, `TestReusedNamesAndIDsAreNotAdopted`, `TestRespawnedPaneIsNotAdopted`, `TestOneWorkerOneKickoff`; `launcher` "Two Starts of one draft"; `runtimes` "crash before its first observation" |
| L4 | `TestWorkerAddressesTheProductTracker`; `runtimes` "bdd in the worker finds the product card", "the card has not moved" (Draft, In progress, In review, Done); `smoke` (drag and drop), `refresh` (bdd) |
| L5 | `TestTrust`, `TestReplacedTrustDialog`, `TestTrustNeverConfirmsAScreenThatChanged`, `TestTrustPrompt` (Claude Code and Codex), `TestCancelKeepsARunWhoseDialogChanged`; `launcher` "Folder trust", "A trust answer that is held"; `runtimes` "launch", "YOLO in a new folder" |
| L6 | `TestE2ETransport`, `TestMessagesArriveAsTyped`, `TestOnlyTheSameTextAcknowledges`, `TestUnacknowledgedInputIsNeverResent`, `TestNothingReachesAReplacedPane`; `runtimes` "messages to the letter" (all three); `composer` "A refused or unconfirmed send" |
| L7 | `composer`, with "A message to an idle agent" for one that does not wait; `TestQueue`, `TestViewReportsActivityAndSends`, `TestInputReportsItsSend`, `TestLateReplacementIsNotSent`, `TestDismissedSendNeedsAFreshIdle`; `followup.test.mjs`; `runtimes` "a message to an idle agent", "queue and interrupt", including delivery with no page open (all three) |
| L8 | `TestActivity`, `TestAllowedToolResultComesLater`, `TestActivityDuringStatusChanges`, `TestUncertainConnectionKeepsRun`; `conversation` "Lunar's runs cannot be read"; `runtimes` "model errors", "a tool that takes a while" (all three). Only OpenCode reports a stall of its own |
| L9 | `TestRestartAdoptsLiveSession`, `TestLaunchToEndAcrossRestarts`, `TestEndLeavesOtherPaneLive`, `TestMissingPaneEndsOnlyItsRun`, `TestEndedRunIsReadFromStorage`; `runtimes` "a session killed outside Lunar, beside another", "a restart keeps the queued message" (all three) |

## Conversation view

| Case | Tests |
| --- | --- |
| V1 | `transcript.test.mjs`; `conversation` "Open, reload mid-stream", "Items split across pages", "Links to local files"; `internal/fileopen` and `TestOpenFileAPI` (which files open, and how) |
| V2 | `conversation` "Scrolled up while output arrives", "Groups of tool calls", "A long repetitive edit", "A call merged out of its group", "Switch between cards"; `history` "A continuation", "An older inherited page that brings the call before a lone one" (inherited calls); `transcript.test.mjs` |
| V3 | `conversation` "Page older events", "Earlier messages load while scrolling up", "A latest page too short to scroll", "An open group that an earlier page adds calls to", "Scrolled up while output arrives", "Focus inside a streaming message", "Links to local files"; `history` "Scrolling up through every inherited part" |
| V4 | `composer` "Composing", "A refused or unconfirmed send", "A message to an idle agent", "A message to an idle agent that goes wrong", "Drafts stay with their run"; `launcher` "Folder trust" (the first prompt as a message); `conversation` "End a session" |
| V5 | `runtimes`, from "Folder and mode" to "end", for each installed CLI |

## Modals

| Case | Tests |
| --- | --- |
| A click outside closes a modal as Escape does | `smoke` "Click outside a modal" (card details, padding, drags, double clicks, quick taps), "Unsent New card text"; `launcher` "Selections"; `settings` "Click outside" (also when it opened by itself); `composer` "a click outside the question takes nothing"; `resume-actions` "a click outside closes the picker and returns to its card" |
| It is ignored while work is under way | `smoke` "no outside click closes it while a card is created", "an outside click is ignored while the text cannot be kept" (also when typed during the click); `launcher` "nor does a click outside"; `settings` "it is ignored while the sign-in panel shows" |
| Unsent New card text is kept | `launch.test.mjs` "New card texts …", "unavailable storage keeps New card texts for the page"; `smoke` "Unsent New card text" |

## With a real provider

Nothing above needs one, and no target here contacts one. These need an account
and spend quota, so they are done by hand, only when someone chooses to, with
`tools/build.sh --launch -data /tmp/lunar-demo -addr 127.0.0.1:0`:

- Signing in, and returning from the provider's page.
- A model and effort chosen in the launcher being accepted by the provider.
- A model following Lunar's context: it runs `bdd prime` and `bdd show`, refines
  a Draft card by default, and asks when refining or doing the work is unclear.
- A model choosing by itself to ask a question or offer a plan.
- The provider's own quota, rate limit and sign-in errors, which a loopback
  server can only imitate.

## History, resume and summaries (H10)

The acceptance matrix of the history milestone, and what runs each case.
`make test` runs the Go tests (those of `internal/launch` and `internal/runs`
use real tmux panes and SQLite stores); `make smoke-full` runs `history.mjs`,
`resume.mjs` and `resume-actions.mjs` against the packaged binary in a browser.
The routine `make smoke` has only `resume.mjs` of these; for the others use
`make smoke SMOKE_EXTRA=history,resume-actions`.
`make webtest` runs `resume.test.mjs`. Every one is unattended and quota-free:
fixed transcripts, a scripted agent CLI, fake clocks, a fake Codex process and
model catalog, and bounded waits. None asserts model prose.

### History

| Case | Tests |
| --- | --- |
| Zero, one and many runs | `resume-actions` "No conversations yet", "One run on a Draft card"; `history` "The list" (23 runs); `TestHistoryOrderAndPaging` (empty page) |
| Draft with real runs | `resume-actions` "One run on a Draft card" (no sample entries remain); every `history` card is a Draft |
| Live first, same timestamp | `TestHistoryOrderAndPaging` (equal `created_at`), `TestHistoryNeverRepeatsTheRunThatWasLive` (clock moved back); `history` "live first, then newest ended" |
| Paging keeps order and focus | `history` "Older pages", "A summary for a row that an ending run pushes to the next page" |
| Read an ended entry while live | `history` "Read an ended run while one is live, and come back" (read-only, no controls) |
| Exact run survives refresh and Back | `history` "a reload keeps the run", "Back returns to the card", "and to its entry, past the first page"; "A card link without a run" (old links) |
| Unknown or mismatched ID | `history` "Links that name no run of the card"; `TestResumeAPI`, `TestCardHistoryAPI`; `resume` "The server keeps cards apart"; `TestLineageIsFrozenAndBranches` (another card's ancestry) |

### Native resume

| Case | Tests |
| --- | --- |
| Claude Code | `internal/claude` `TestNativeCommandForksTheRecordedSession` (`--resume <id> --fork-session`, no prompt), `TestCheckForkNeedsTheArchivedBoundary`, `TestForkRecordsOnlyItsOwnTurns`, `TestSiblingForksNeverInheritEachOther`, `TestForkWithoutItsSourceTranscriptRecordsNothing` |
| Codex | `internal/codex` `TestNativeCommandForksTheRecordedSession` (`codex fork <id>`, no prompt), `TestCheckForkNeedsTheArchivedBoundary`, `TestForkBindsItsOwnRolloutAndIgnoresTheCopy`, `TestSiblingForksNeverInheritEachOther`, `TestForkThatDoesNotCopyTheSourceIsNotBound`, `TestForkWithoutItsRecordedSourceFails`, `TestForkAnswersItsOwnApproval` |
| OpenCode | `internal/opencode` `TestNativeContinuationForksWithoutATurn`, `TestForkOfAMissingSessionStaysBooting`, `TestEndedForkKeepsOnlyItsOwnMessages`, `TestSiblingForksKeepOnlyTheirOwnMessages`, `TestCheckFork` |
| Installed CLIs (`make integration`: disposable profiles, loopback model, network limited to loopback) | Claude Code `TestE2ESiblingForks` (`internal/claude`, `--resume <id> --fork-session`), Codex `TestIntegrationCodexSiblingForks` (`codex fork <id>`), OpenCode `TestIntegrationOpenCodeSiblingForks` (server session fork): two children of one ended run, each with the model-request count taken before Continue and unchanged at ready (no model turn while it starts), same folder/model/effort, a session ID distinct from the parent and its sibling; the first model request made after the child's send (a new request, never an older one) carries the parent's turn and its own message and not the sibling's; the child's finalized record holds its own message and neither the inherited turn nor the sibling's (checked separately from the request); parent archive unchanged. Each check reads the first post-send request by index from the loopback model (OpenCode `stubModel.request`, Claude Code `raws`, Codex `requests`), so a later request cannot stand in for it. Verified offline 3/3 for all three on this branch updated from main with the lunar-nescho fix (Codex fork rollouts that reference their source, `forked_from_id`, codex-cli 0.174.0). `make integration` on darwin: every installed-CLI test passes, including all three sibling-fork tests; only the credential-store guards fail by design (`TestIntegrationClaudeIsolated`, real.mjs "claude through the packaged binary"), which need a disposable user or VM with `LUNAR_ISOLATED_CREDENTIAL_STORE=1` |
| Source ID, folder, model, effort, today's permission, empty composer, zero turns, distinct child | `TestNativeContinuation` (YOLO set after the source ended), `TestNativeForkWaitsForItsSession`, `TestNativeForkNeverTakesTheSourceSession` |
| Two children of A never inherit each other | `TestSiblingForksNeverInheritEachOther` (Claude Code, Codex), `TestSiblingForksKeepOnlyTheirOwnMessages` (OpenCode); the three installed-CLI sibling-fork tests above; `TestLineageIsFrozenAndBranches` |
| Missing native session | `TestContinuationRefusals` (no fork, session gone); `resume.test.mjs`; `resume` "Resume is missing where the session cannot be forked"; `resume-actions` "Resume pressed twice, and the session is gone" (refused, Resume withdrawn, Change agent and transcript stay) |

### Cross-runtime handoff

| Case | Tests |
| --- | --- |
| All six pairs | `TestHandoffAcrossRuntimes/{claude→codex, claude→opencode, codex→claude, codex→opencode, opencode→claude, opencode→codex}`: target model validated (a source model name is refused and reserves nothing), source adapter absent, no event before the user speaks, one pasted first turn of context plus the exact message, one user message, context acknowledged, source unchanged |
| Inherited transcript visible before input, no kickoff, no greeting | `resume` "Play" (boundary, inherited turns, empty focused composer, placeholder); `history` "A continuation" (author attribution, no controls on the segment) |
| Structured first-send receipt | `TestHandoffKeepsContextUntilAcknowledged` (context pending until acknowledged), `TestHandoffBriefsOnlyTheFirstTurn`; Codex `TestSeparatorInsideTheContext` (the receipt, not the briefing, is recorded) |
| Target model options, no source names, picker | `resume.test.mjs` "the source's model names never become a target's selection"; `resume` "Change agent"; `TestValidateTargetClaudeCatalog`, `TestValidateTargetUnreadableCatalogAllows` |
| Exact read-only archive | `resume` "Restart" (byte-for-byte), `history` "read-only" |

### Lineage

| Case | Tests |
| --- | --- |
| A→B→C, A→D | `TestLineageAcrossRuntimes` (C sees A through its cutoff then B; D has no B or C; linear segment cache), `TestLineageIsFrozenAndBranches` |
| Native after handoff | `TestNativeEdgeKeepsItsRuntime`, `TestBriefingDedupesReplayAcrossNativeHops`, `TestNativeReplayIsNotRepeated` |
| Empty child ended before first send | `TestEmptyChildKeepsInheritedContext`, `TestContinuationEndedBeforeAnySend` (native refused, never empty) |
| Long and truncated context | `TestBriefingFitsItsBudget` (multibyte, objective, last turns, open question, omitted ranges marked, reproducible) |
| Malicious instructions in old tool output; credentials, reasoning | `TestHandoffAcrossRuntimes` (quoted on every line, secrets, reasoning and transport noise excluded), `TestBriefingStripsControlCharacters`, `TestTranscriptIsInertAndBounded` |
| Unmatched historical approvals | `TestHandoffAcrossRuntimes` ("Unanswered question or approval"), `TestBriefingNormalizesRecords`; `history` "No decision was confirmed" |
| Corrupted parent pointer, cycle | `TestBrokenAncestry` (missing, other card, itself, null, cutoff, kind, later sibling, cycle), `TestBrokenAncestryIsRefused`, `TestBrokenSourceIsNotContinued` (no command built) |
| Captured provider input | `TestHandoffAcrossRuntimes` and `TestLineageAcrossRuntimes` assert the adapter's start context and the pasted text |

### Concurrency and recovery

| Case | Tests |
| --- | --- |
| Double Play | `TestDoublePlayReservesOneRun`; `resume` "Play" (Enter twice, one run); `resume-actions` "Resume pressed twice" (one request) |
| Native vs cross-agent race | `TestMixedStartsRaceForOneCard/native_vs_handoff`: a native continuation and a handoff with distinct keys, both held at a barrier past their checks and released together; one reservation, one adapter launch, the loser gets `ErrCardBusy` naming the winner and its key holds no run |
| Two ancestors, two tabs | `TestReservingAContinuation` (eight racers, two ancestors), `TestDoublePlayReservesOneRun` (handoffs, same and different keys); `resume-actions` "Two tabs continue two ancestors at once" (both POST responses awaited: one 200, one 409 `card_busy` naming the winning run; one run; the loser keeps its picker with Jump to live conversation) |
| New launch vs resume | `TestMixedStartsRaceForOneCard/{launch_vs_native, launch_vs_handoff}` (synchronized as above, distinct keys); `TestNativeContinuation` (sequential: a launch reusing the key is refused, a second continuation names the holder); `TestConcurrentStartsReserveOnce` (fresh starts only) |
| Stale row | `history` "A live list older than the run's end"; `resume` "A live conversation holds both actions back" (server 409 names the live run) |
| App restart before and after first send | `TestHandoffWaitsForTheUser`, `TestLineageAcrossRuntimes` (restart with context pending), `TestHandoffKeepsContextUntilAcknowledged` (unknown delivery is not replayed); `resume` "Restart" |
| Provider exit during trust | `TestContinuationProviderExitsDuringTrust` (no input, context still pending, a notice says why, card freed); cancel: `TestContinuationEndedBeforeAnySend` |
| Interrupted snapshot write | Lunar keeps no snapshot file: context and lineage are written in the reservation's SQLite transaction. `TestInterruptedReservationLeavesNothing` makes the `openings` insert fail (a trigger in the disposable database) after the run and interaction inserts: no rows remain in runs, interactions, openings or inputs, no live reservation, no adapter start, the archive is identical; with the fault cleared the same key succeeds once |
| Missing folder, symlink-target change | `TestContinuationRefusals` (folder removed), `TestContinuationFolderReplacedWhileBuilding` (no runtime started) |

### Summaries

| Case | Tests |
| --- | --- |
| 29:59 / 30:00; 199 / 200 / 201 Unicode characters | `TestLiveRunsAreCheckedEveryHalfHour/{199,200,201}` (`月` per character) |
| What does not count | `TestWhatDoesNotCount`, `TestInheritedHistoryIsNotSummarized` |
| Appended during generation; stale result | `TestContentAddedDuringGeneration`, `TestStaleResultIsDropped` |
| End while pending; one-character end; unchanged or empty end | `TestEndDuringPeriodicSummary`, `TestEndIsSummarizedAtOnce`, `TestEndWaitsForTheWholeRecord` |
| Disabled Codex, newly available or newer Luna, medium unsupported | `TestCodexUnavailable`, `TestNewestLuna`, `TestCodexSelectsWhatBothCatalogsKnow`, `TestWithoutModelNothingIsLost` |
| Timeout, malformed output, failures | `TestCodexFailures`, `TestMalformedFinalKeepsTheLastSummary`, `TestFailuresKeepTheLastSummaryAndBackOff`, `TestLiveFailureIsRetriedBeforeTheNextCheck` |
| Interrupted worker, one job, backfill | `TestInterruptedWorker`, `TestOneProcessMakesSummaries`, `TestBackfillFollowsTheOpenedCard`, `TestEndClearsTheSummaryRetry`, `TestSummaryNeverMovesBack` |
| Invocation, request shape | `TestCodexInvocation` (ephemeral, read-only, no tools, medium, transcript on stdin), `TestIntegrationSummaryHasNoTools` (`make integration`) |
| Shown in the card | `history` "Summaries made while the card is open", "a summary shows three lines at most" (375 px), "summary HTML is text" |

### UI

| Case | Tests |
| --- | --- |
| Hover, keyboard focus, touch | `resume-actions` "Change agent beside Resume" (hidden at rest, hover, Tab), "On a touch screen" (no hover, tap) |
| Enter once, no instruction field, no submit on focus | `resume` "Play"; `resume-actions` "Enter on it opens the picker", "with no instructions field", "nothing submitted on focus" |
| 1–3 summary lines at narrow widths | `history` "a summary shows three lines at most", "nothing overflows sideways" |
| Author attribution and divider | `history` "A continuation"; `resume` "the boundary names both agents" |
| No live controls on historical segments | `history` "read-only", "and has no controls", "it gains no controls" |
| Resume disabled while another run owns the card | `resume` "A live conversation holds both actions back" (UI and server); `TestResumeAPI` (409 `card_busy` naming the holder); `resume.test.mjs` |

## Mac app

The release matrix of the Mac app. `make qa-mac` runs the journeys of
[desktop/](desktop/README.md) in the packaged fixture app, in its own window and
WebKit, on temporary data roots: `run`, `agent`, `parity`, `profiles`, `transfers` and
`ssh` (`.mjs`), then the runs that must fail. The [manual checklist](desktop/MANUAL.md)
has what needs a person or a signed release. Its items are M1 to M12 below. The browser suites stay
as they are: `make smoke` and `make smoke-full` still check the same page in a
browser, and the third column names their scripts.

Three kinds of evidence are kept apart. **Automated**: a check of `make qa-mac` in
the real app. **Stand-in**: automated, but something of macOS is replaced, as the
column says, so it is no evidence of that part of macOS. **Manual**: only a person
can see it; until someone records a result on a card, it is pending.

| Behaviour | Automated in the app | Stand-in | Browser | Manual |
| --- | --- | --- | --- | --- |
| Board, projects, version shown | `run` "Overview", "Projects and cards"; `parity` "Board" | | `smoke` | |
| Card drag to another lane and column; project drag | `parity` "Board" | DOM drag events, not the system's drag session | `smoke`, `projects` | M5 |
| Project reorder by keyboard; collapse | `parity` "Board" (↑ ↓ as key presses) | key presses posted by the app to itself | `projects`, `collapse` | |
| Markdown in card details | `parity` "Card details" | | `smoke`, `conversation` | |
| Modals: Escape, ×, click outside | `parity` "Card details", "Menus" | click outside is a DOM event | `smoke`, `settings`, `launcher` | M5 |
| Typing, Backspace, Select All, Shift-Return, Return to send | `parity` "Editing", "Launcher and conversation" | posted key presses; no input method | `composer`, `launcher` | M5 (IME, dead keys, undo, clipboard) |
| Settings (⌘,), Back and Forward (⌘[ ⌘]), history link | `parity` "Menus", "End session, history" | posted key presses | `history`, `settings` | |
| Launcher, conversation, follow-up, End session | `run` "Guarded operations"; `agent`; `parity` "Launcher and conversation" | fixture agent in a real tmux pane | `launcher`, `composer`, `conversation` | M1 |
| Decisions | `parity` "A decision on a run" (rendering, a failure kept in view); `agent` (folder trust) | seeded request, no adapter takes it | `decisions` | |
| Sign-in | `parity` "Sign-in" (page opened by `open`, code, Ready) | fixture CLI, fake `open` | `onboarding`, `settings` | M7 |
| Web and mail links leave the window; other navigation refused; frames | `parity` "Links and frames" | fake `open` on the search path | | M4 |
| Linked files: default app, editor, Finder; escapes; missing session | `parity` "Linked files"; `run` (session) | recorder for `/usr/bin/open` | `conversation` | M4 |
| Folder panel: attached, chosen, Cancel, one at a time | `run`, `agent`, `parity` "The folder panel" | the panel's answer replaced, its sheet ended | `folders` | M2, M3 |
| Unsent text kept over Quit, cleared text gone, launcher choices kept | `parity` "Unsent text", "After reopening"; `agent` (hidden window) | | `launcher`, `smoke` | |
| Unsent text in a conversation lasts until Quit, also hidden | `parity` "After reopening"; `agent` "Restore by activation" | | `composer` | |
| Quit when something cannot be saved: alert, Cancel, Quit again | `parity` "Quit when unsent text cannot be saved" | the alert's button pressed by the driver | | |
| Hide (⌘W), restore by Dock or second launch, delivery while hidden | `agent` | `open` on the running app for the Dock | `runtimes` (delivery with no page) | M1 |
| Two notifications while hidden, once each; click opens the run; none in front | `parity` "Notifications while hidden" | recorder for the notification center and the click; in front or not is AppKit's | `notifications` | M6 |
| Finder launch finds tools; missing tools | `agent` | `open` with a given `PATH` and `HOME`; `sandbox-exec` | | M1 |
| Unrelated data roots; the command line refused on the app's root | `agent`, `parity` "An unrelated data root" | | | |
| App replaced, data kept | `parity` "Replacing the app" | an unsigned rebuild with another version | | M8 |
| No TCP port; nothing in the user's home; session token | `run` | | | |
| Protected folders after relaunch | | | | M3 |
| Hardened runtime | `parity --hardened`, `ssh --hardened` (standalone journeys) | ad hoc signature | | M8 |
| SSH folder setup, remote file viewer, hidden delivery and profile notification click | `ssh` using the bundled Linux relay and real OpenSSH | folder panel answer, fixture agent and notification double | `ssh` through the real browser CLI | M11 |
| Remote provider sign-in, runtime readiness and fresh approval after import | `ssh` in a disposable Linux account | fixture code exchange and system URL opener | `remote-add`, `ssh-journey` | M12 |
| Upgrade of an existing board to the profile `Default`, history kept | `profiles` "The upgrade" | board made by a fixture build of the command line | | M8 |
| Profile badge, tooltip, menu, creation form, keyboard, validation | `profiles` "The header's badge" | posted key presses; tooltip read from `title` | `profiles` | M9 |
| Switching from Overview and conversation; Back stays on the profile; last selection kept | `profiles` | | `profiles` (stand-in API) | M9 |
| Agents of boards not shown go on; queued message delivered once, also across Quit and second launch | `profiles` | fixture agents in real tmux panes | | |
| Unsent text per profile; failed or slow save and a switch; late writes of an old page | `profiles` | the page's `fetch` wrapped | | |
| Notifications per profile: front, hidden, own switches, click and cold start, same IDs | `profiles` (same run ID live on two boards: Go tests only) | recorder for the notification center and the click | | M6, M9 |
| Command line serves one board, without profiles | `profiles` "An existing single board" | | `profiles` | |
| Import and export across the Mac app and folder-based CLI; independent copies, drafts, choices, permission mode and ended history | `transfers` | native panel response supplied by the driver | Chromium edit of the script-launched export in `transfers` | M10 |
| Transfer cancellation, unsafe sources and destinations, running CLI, live agents, failed copy cleanup and inactive export | `transfers` | panel response supplied by the driver; live fixture tmux panes | `profiles` (stand-in API) | M10 |
| Delete guards, cancel, confirmed inactive Default removal and persistence across restart | `transfers` | live fixture tmux pane | `profiles` (stand-in API) | M10 |
| Release ZIP | `make release-check` (dry run), `make release-test` | stand-ins for Apple's services | | M8 |
