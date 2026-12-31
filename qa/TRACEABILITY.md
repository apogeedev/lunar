# Card-agent milestone: appendix cases and their tests

Every case of the milestone's test appendix, and what runs it. None of these
tests contacts a provider or uses quota.

| Runs with | What |
| --- | --- |
| `make test` | Go tests, named `Test…` below. Those of `internal/runs` and `internal/launch` use real tmux panes |
| `make webtest` | `qa/settings/*.test.mjs` |
| `make smoke-full` | the packaged app in a browser, including `remote-add.mjs` and `ssh-journey.mjs` |
| `make integration` | the installed CLIs: `TestE2E…`, `TestIntegration…`, `real.mjs`, `runtimes.mjs`, and `opencode-providers.mjs`, which drive them through the packaged app |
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

## OpenCode 2 custom providers

| Case | Tests |
| --- | --- |
| A delayed local plugin with a stored key, a keyed config provider with a distinct display name, and a keyless config provider | `opencode-providers.mjs` in `make integration`. Each profile has one custom provider. Settings shows Ready, the launcher selects its model, and the loopback stub verifies the model ID on both turns and the synthetic bearer key where configured. |
| Model search, live text, and native resume | `opencode-providers.mjs` searches a 12-model catalog by a partial display name and launches the match. The plugin profile displays partial text while the reply is held, then resumes its ended run and checks that the new request includes the original turns. |
| Built-in free models and server startup failure | `opencode-providers.mjs` checks the free-only catalog and Signed out state in a fresh profile, and Sign-in check failed when the server exits. |
| OpenCode 2.7.0 tool changes | The optional `opencode-providers.mjs latest-tools` probe checks the `execute` transcript, approval and response for `opencode_api`, and parent idle after a subagent returns. |
| Installed Linux SSH runtime | [Remote installed journey](remote/README.md#installed-linux-runtime-journey) checks OpenCode 2.5.1 with the same loopback wire fixture, including question delivery and transcript recovery after attachment loss. |

## SSH targets and conversations

| Case | Tests |
| --- | --- |
| Fresh aliases, keyboard focus, machine switching, setup consent and cancellation, privacy-safe failures, missing directory and local launch | `remote-add.mjs`, `TestSSHSetupOnBothHosts`, `TestSSHCancel`, `TestSSHLaunchDirectoryCheck` |
| No connection from typing, idle startup or opening Targets, one refresh per machine, missing and signed-out runtimes, confirmed sign-in and ready launch | `remote-add.mjs`, `ssh-journey.mjs`, `TestSSHRuntimesCache`, `TestSSHSignIn` |
| Tab-usable directory suggestions below 200 ms, late and stale replies | `remote-add.mjs`, `TestSSHDirectorySuggestionsOnlyBorrowReadyLinks`, and `qa/remote/completion.mjs` for the same latency bound over the Linux lab connection |
| Fresh and saved target launches from the CLI's local board, guarded read-only file viewer, cached transcript, permission gating, queue replacement and delivery, Stop, orphan confirmation and cleanup | `ssh-journey.mjs`, `TestRemoteConversationSurvivesARestart`, `TestRemoteFollowUpsWhileAway`, `TestRemoteOrphanOfferThroughEndAPI`, `TestSSHForgetKeepsOrphanCleanupUntilExplicitAbandonment` |
| Cached assigned card, offline bdd notes, ordered replay and refusal | `TestRemoteNotesWrittenWhileAway`, `TestStartContextIsReadOffline`, `TestOfflineNotesArriveOnceInOrder`, `TestQueuedNotesThatCannotBeAdded` |
| Actual CLI, OpenSSH and Linux relay with no native picker or provider account, profile-local boards and isolation through disconnect and stop | `make ssh-journey` in the disposable Linux lab |
| Codex async answer and turn-end withdrawal through Chromium, production OpenSSH and the relay, including stale-submit refusal | `node qa/smoke/ssh-journey.mjs --real-ssh` checks the Linux tmux keys and rollout reply envelope |
| Packaged payload integrity, SSH setup, mixed picker and cold selection in WKWebView | `make qa-mac-interactive QA_MAC_JOB=ssh` in an agreed operator session. Real OpenSSH, bundled relay, Linux tmux and local boards. Fixture provider, folder panel answers and system opener. Browser readiness and remote viewer UI use `qa/smoke/{remote-add,ssh-journey}.mjs`. |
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

### Codex async questions

| Case | Full browser checks |
| --- | --- |
| One call with two questions, continued work, Working badge, exact option replies | `decisions` “One async box for two questions while Codex keeps working” |
| Multiline Other and text-only answers | `decisions` “Async multiline Other and an answer with no choices” |
| Answer the later call, preserve the earlier call and deliver a follow-up | `decisions` “Answer the second call and send a follow-up” |
| Withdrawn draft and stale submit at turn end, or Skip while working | `decisions` “Turn end withdraws a question and refuses a stale submit”, “Terminal Skip withdraws a question without ending the turn” |
| Double submit, reload and Lunar restart before reply acknowledgement | `decisions` “One async box for two questions while Codex keeps working” |
| Approval appears during delivery and receives no keys | `decisions` “Approval appears between answer keys” |
| Answer and withdrawal over real SSH | `ssh-journey --real-ssh` |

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
| Codex unavailable, newly available or newer Luna, medium unsupported | `TestCodexUnavailable`, `TestNewestLuna`, `TestCodexSelectsWhatBothCatalogsKnow`, `TestWithoutModelNothingIsLost` |
| Timeout, malformed output, failures | `TestCodexFailures`, `TestMalformedFinalKeepsTheLastSummary`, `TestFailuresKeepTheLastSummaryAndBackOff`, `TestLiveFailureIsRetriedBeforeTheNextCheck` |
| Interrupted worker, one job, backfill | `TestInterruptedWorker`, `TestOneProcessMakesSummaries`, `TestBackfillFollowsTheOpenedCard`, `TestEndClearsTheSummaryRetry`, `TestSummaryNeverMovesBack` |
| Codex invocation and request shape | `TestCodexInvocation` (ephemeral, read-only, no tools, medium, transcript on stdin), `TestIntegrationSummaryHasNoTools` (`make integration`) |
| Claude Haiku availability, invocation and titles | `TestClaudeUnavailable`, `TestClaudeSummaryAndTitle`, `TestClaudeFailures`, `TestIntegrationClaudeSummaryHasNoTools` |
| OpenCode model availability and isolated invocation | `TestOpenCodeUnavailable`, `TestTurnConfig`, `TestOneShotConfigErrorIsPrivate`, `TestIntegrationOpenCodeSummary` |
| Per-profile choices, defaults, validation and transfer | `TestSummarizationAPI`, `TestSummarizationReadingDamagedChoices`, `TestRoundTrip` (`internal/profiletransfer`) |
| Per-runtime routing, discovery and bug-report titles | `TestSummaryRouting`, `TestNoticeSummarizers`, `TestSummariesKeepToTheGivenRuntimes`, `TestUnavailableDoesNotBlockOtherBackends`, `TestSlowDiscoveryDoesNotBlockOtherBackends`, `TestBugReportTitleRouting` |
| Choice changes, cancellation, and retry with a new model | `TestChangeCancelsOnlyAffectedJobs`, `TestDisablingCancelsDiscoveryAndGeneration`, `TestOpenCodeModelChangeClearsBackoff` |
| SSH routing, replay and older history | `TestSSHSummaryRouting`, `TestSSHWaitsForReplayEvenDuringDiscovery`, `TestSSHRefreshAfterOrphan`, `TestSSHDisabledStaysSkippedAfterSync`, `TestSSHUpgradeSkipsOnlyPreviouslyEndedRuns` |
| Settings choices, captions, model catalog and saving | `qa/settings/summarization.test.mjs`, `summarization` browser smoke |
| Disabled history and backfill on card open | `TestSummaryDisabledInHistory`, `TestDisabledWorkWaitsForANewOpen`, `history` "Summaries disabled for a runtime" |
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

The release evidence includes all rows below. `make qa-mac` runs the hidden
jobs `run`, `run-agent` and `run-page`. In a separately agreed operator session
run `make qa-mac-interactive`, `make qa-mac-interactive QA_MAC_JOB=parity-hardened`
and `make qa-mac-interactive QA_MAC_JOB=ssh-hardened`. The manual checklist
covers physical input, system UX and signed builds. Record results separately
for each mode and for the manual items. [Mac QA commands](desktop/README.md) ·
[Manual checklist M1–M12](desktop/MANUAL.md)

### Packaged evidence

| Job and mode | What requires the Mac fixture | Where the fixture uses doubles | Manual |
| --- | --- | --- | --- |
| `run` · hidden | Secure `wails://` WKWebView, compiled version and commit, private open files and catalog, no TCP listener, Web Locks and UUIDs. The actual scheme handler carries Unicode bodies, statuses and both credentials. Empty menu, inactive/hidden window, zero panels and Overview polling, observed Quit/restart, stored setting and WebKit localStorage, and guarded missing-root failure. With `TERM` unset the app puts the zsh login profile's PATH entry after `LUNAR_TOOL_PATH` and before `/usr/bin`. With `TERM` set the entry is absent. | Local fixture tools, temporary home with a fixture `.zprofile`, failed external file opener and disabled system notifications. AppKit and the workspace observer are real. | M8 for release package |
| `agent` · interactive | Finder-like LaunchServices environment and sandboxed missing tools, exact delivered turns in a real tmux pane, Command-W and 35 s quiet delivery opportunity, activation and second launch on the same PID, unsent draft and route, distinct roots and app/CLI exclusion, cold restart adopting a live pane and delivering a queued turn once, old process binding/session and WebKit storage, no TCP and End cleanup. | Fixture agent, posted Command-W, `open` for Finder/Dock, injected busy/idle reports. | M1 |
| `parity` · interactive | Real WebKit DataTransfer and persistent drag, native navigation delegate and file bridge, attached busy/cancel/choose panel, AppKit textarea/menu keys, sign-in opener and Cancel, foreground notification suppression and callback reopen, native Quit save/alert/Cancel/retry, drafts on restart and same-ID replacement. | Synthetic DOM drag, posted keys, chooser and alert answers, recorder for Notification Center and openers. Replacement varies the fixture version. | M2–M8 |
| `profiles` · interactive | Legacy CLI migration, real native profile switch/reload and stale A/B/A page writes, retained drafts by profile with matching IDs, two live maps of stores and tmux panes, per-profile notification preferences and targeted callbacks including cold launch, Command-W/reopen, queued delivery across Quit and restart. | Fixture pane, notification recorder and callback, picker answer, failed/delayed saves via wrapped fetch. | M6, M8, M9 |
| `transfers` · interactive | Real native pickers and the live WKWebView’s latest launcher draft and second folder survive export, independent CLI/Chromium edit, and reimport. Private inventory, ended and SSH history, fresh SSH consent and independent roots are checked. | Picker answers and fixture data. The CLI, browser, profile stores and transfer operations are real. | M10 |
| `ssh` · interactive | Actual signed bundle’s two Linux relay payloads and the deployed digest, native chooser and opener, fresh consent with matching alias/card IDs after import, idle launch and no connections until explicit recheck, later cold restart with distinct draft/model/folder, Cmd-W queue through relay and notification activation routed to the source profile, pending orphan cleanup and sibling pane preserved on real reconnection. | Disposable OpenSSH lab, fixture provider and Notification Center, chooser answers and system URL opener. | M1, M6, M11, M12 |
| `parity-hardened`, `ssh-hardened` · interactive | Same journeys with ad hoc hardened signing of bundle artifacts, including the parity replacement. | Ad hoc signature. Signed release DMG, notarization and Gatekeeper use release and manual evidence. | M8 |

### Six expected failures

Each aggregate requires exit 1 from the individual probe, its exact marker and
journey error, and successful process, socket, server and file cleanup. Each
hidden probe additionally requires verified native exit and workspace monitoring.
The full proof strings and direct invocations are in the [failure table](desktop/README.md#failures-and-cleanup).

| Jobs | Real prerequisites |
| --- | --- |
| `run-agent` · hidden | The packaged pane stays live at the scripted blocked interaction and receives no kickoff for 15 s. |
| `run-page` · hidden | A live pane receives the kickoff and the WKWebView driver hits its 3 s script deadline. |
| `agent-hidden`, `agent-interrupt` · interactive | A delivered kickoff, original busy pane and queued follow-up, then confirmed hidden AppKit window after Command-W before deadline or SIGINT. |
| `profiles-timeout`, `profiles-interrupt` · interactive | Two live packaged panes on separate profile sockets with delivered kickoffs, then confirmed hidden AppKit window after Command-W before deadline or SIGINT. |

### Portable owners and targeted commands

Start with the cheapest affected layer. Run browser changes in the implicated
scripts, and shared page or smoke harness changes with `make smoke-full`. For
runner and permission changes, start with `node --test qa/desktop/*.test.mjs`.
Any targeted interactive command below needs the same operator permission.

| Change | Primary checks for portable behavior | Packaged follow-through |
| --- | --- | --- |
| Board CRUD and UI, Markdown, modals, ordering and drag | `make smoke SMOKE_EXTRA=smoke,projects,collapse,refresh,conversation`. Includes multiline text, Escape, outside/inside click, keyboard reorder and bounds, cross-lane moves and persisted collapse. API checks include `TestProjectAPI`, `TestCardAPI`, `TestSettingsAPI`, `TestPageGetsABindingAndNothingElseDoes` and `TestMissingOrForgedBindingIsRefusedBeforeAnyHandler` in `./cmd/lunar`. | `make qa-mac QA_MAC_JOB=run` for custom-scheme transport. `make qa-mac-interactive QA_MAC_JOB=parity` for WebKit drag and native controls. |
| Composer, launcher, decisions, drafts, runs and history | `make smoke SMOKE_EXTRA=launcher,composer,conversation,history,resume,decisions`. Covers trust/hold, Return and expansion, refusal/retry, isolated drafts, exact history and ended view. `go test ./internal/launch ./internal/desktopenv ./internal/profile ./internal/runs` covers queue, exact typed messages, restart, tool resolution and exclusion. | `make qa-mac-interactive QA_MAC_JOB=agent` for pane and window lifecycle. Use `parity` for Quit draft/alert or AppKit key changes. |
| Picker, navigation, files, sign-in and notifications | `make smoke SMOKE_EXTRA=folders,conversation,onboarding,notifications`. `go test ./internal/desktop ./internal/fileopen ./cmd/lunar` includes `TestFolderPanelAnswers`, `TestFolderPanelDismissed`, `TestExternalURL`, `TestDecide`, `TestHowFilesOpen`, `TestOpenFileAPI`, `TestClickWaitsForTheAppAndThePage` and `TestClickOnStaleTargets`. | `make qa-mac-interactive QA_MAC_JOB=parity` and the affected hardened job for native code. |
| Profiles, transfer and deletion | `make smoke SMOKE_EXTRA=profiles` covers the Mac page with API doubles, including the badge/menu, keyboard, validation, cancellation, repeat submissions, transfer and Settings errors. `go test ./cmd/lunar ./internal/profile ./internal/desktop` covers `TestSwitchRefusesOldPagesEvenWhenTheirBoardIsShownAgain`, `TestPendingRequestsStayOnTheirBoardAcrossASwitch`, `TestIdenticallyNumberedRunsOfTwoProfiles`, `TestImportRefusals`, `TestImportSelectionExpiresAndSourceIsRevalidated`, `TestImportFailureCleansUpAndKeepsTheCurrentBoard`, `TestExportIsIndependentAndTheCLIServesIt`, `TestExportRapidEditThenExportKeepsTheLastText`, `TestExportRefusesUnsafeDestinations`, `TestExportFailureHalfwayLeavesNothingAndTheBoardUsable`, `TestDeleteRefusesAnyLiveAgentAndNeverEndsOne`, `TestDeleteRacingASwitchOrAnotherDeleteChangesAtMostOneThing`, `TestDeleteDefaultAfterSwitchingSurvivesARestart` and `TestDeleteOrphanCleanupRequiresWarnedOptIn`. | `make qa-mac-interactive QA_MAC_JOB=profiles` or `make qa-mac-interactive QA_MAC_JOB=transfers`. |
| SSH UI, transport and relay | `make smoke SMOKE_EXTRA=remote-add,ssh-journey` covers doubled consent/readiness/setup, remote viewer and selection. `make ssh-journey` covers cold restart, cut transport, exact resync, unchanged pane identities and failure/interrupt cleanup. `make ssh-providers` covers real file read, readiness, queued decisions and reconciliation over real OpenSSH in disposable local Docker. | `make qa-mac-interactive QA_MAC_JOB=ssh` and `make qa-mac-interactive QA_MAC_JOB=ssh-hardened`. Authorized remote host readiness is a separate operator operation. [Remote QA](remote/README.md#authorized-linux-host-readiness) |
| Release DMG and permissions | `make release-check` previews the clean layout and `make release-check-unsigned` previews the first-launch instructions. `make release-test` doubles Apple signing and notarization services, verifies the background and Finder layout in all four images, and checks unsigned staging, checksums, refusals, cleanup and coexistence. | Both hardened jobs, M8 and the [unsigned download check on another Mac, including Finder in light and dark mode](../docs/MACOS_RELEASE.md#check-and-publish-the-unsigned-dmg). |
