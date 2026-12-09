# Card-agent milestone: appendix cases and their tests

Every case of the milestone's test appendix, and what runs it. None of these
tests contacts a provider or uses quota.

| Runs with | What |
| --- | --- |
| `make test` | Go tests, named `Test…` below. Those of `internal/runs` and `internal/launch` use real tmux panes |
| `make webtest` | `qa/settings/*.test.mjs` |
| `make smoke` | the packaged app in a browser: `smoke`, `refresh`, `folders`, `conversation`, `composer`, `decisions`, `launcher` (`.mjs`) |
| `make integration` | the installed CLIs: `TestE2E…`, `TestIntegration…`, `real.mjs`, and `runtimes.mjs`, which drives them through the packaged app |

`make integration` needs `claude`, `codex` and `opencode` on PATH and fails if
one is missing or too old (`TestIntegrationRealPATH`, `real.mjs`,
`runtimes.mjs`). On macOS its two Claude Code sign-in checks also fail outside a
disposable user or VM; see [smoke/README.md](smoke/README.md).

"Forms" below are the steps of `runtimes.mjs` defined in `smoke/forms.mjs`. Each
form is filled in on the page and answered by the installed CLI. The check
compares the answers Lunar records, the tool result the model is given, the
number of model turns, and the recap after a reload.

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
| D3 | `TestScreens` (both), `TestDecisionNeverReachesATrustDialog`, `TestApprovalNeedsAMatchingCall`; `decisions` "Codex selection through its adapter" |
| D4 | `TestOnlyOwnRequestsAndOfferedActions`, `TestIntegrationOpenCodeAdapter`; `decisions` "Permission", "another run cannot approve it" |
| D5 | `TestE2EPlan` (installed Claude Code), `TestPlanAndInterrupt`, `TestPlanResultMustConfirmDecision`, `TestPlanDecidedOtherwiseThanSent`; `decisions` plan steps; `decisions.test.mjs` |
| D6 | `decisions` (keyboard answers, Escape, repeated click, failures kept in view); `runtimes` "nor does choosing YOLO answer it", "which choosing YOLO does not answer"; `launcher` "The permission mode changes under a Start" |

## Launch and lifecycle

| Case | Tests |
| --- | --- |
| L1 | `folders`; `TestPick`, `TestFoldersAndPermissionMode`, `TestLaunchRevalidatesFolder`, `TestDirectoryRemovedBeforeSpawnRunsNothing`. The real macOS dialog is a manual check in smoke/README.md |
| L2 | `launcher` "Blank launcher and folders", "Selections", "Drafts", "Malformed saved draft", "Unavailable storage"; `launch.test.mjs`, `model.test.mjs` |
| L3 | `TestConcurrentStartsReserveOnce`, `TestCrashAroundSpawn`, `TestLateSpawnCannotOverlapReplacement`, `TestRetryWithSameKeySpawnsNothing`, `TestReusedNamesAndIDsAreNotAdopted`, `TestRespawnedPaneIsNotAdopted`, `TestOneWorkerOneKickoff`; `launcher` "Two Starts of one draft"; `runtimes` "crash before its first observation" |
| L4 | `TestWorkerAddressesTheProductTracker`; `runtimes` "bdd in the worker finds the product card", "the card has not moved" (Draft, In progress, In review, Done); `smoke` (drag and drop), `refresh` (bdd) |
| L5 | `TestTrust`, `TestReplacedTrustDialog`, `TestTrustNeverConfirmsAScreenThatChanged`, `TestTrustPrompt` (Claude Code and Codex), `TestCancelKeepsARunWhoseDialogChanged`; `launcher` "Folder trust", "A trust answer that is held"; `runtimes` "launch", "YOLO in a new folder" |
| L6 | `TestE2ETransport`, `TestMessagesArriveAsTyped`, `TestOnlyTheSameTextAcknowledges`, `TestUnacknowledgedInputIsNeverResent`, `TestNothingReachesAReplacedPane`; `runtimes` "messages to the letter" (all three); `composer` "A refused or unconfirmed send" |
| L7 | `composer`; `TestQueue`, `TestLateReplacementIsNotSent`, `TestDismissedSendNeedsAFreshIdle`; `followup.test.mjs`; `runtimes` "queue and interrupt", including delivery with no page open (all three) |
| L8 | `TestActivity`, `TestAllowedToolResultComesLater`, `TestActivityDuringStatusChanges`, `TestUncertainConnectionKeepsRun`; `conversation` "Lunar's runs cannot be read"; `runtimes` "model errors", "a tool that takes a while" (all three). Only OpenCode reports a stall of its own |
| L9 | `TestRestartAdoptsLiveSession`, `TestLaunchToEndAcrossRestarts`, `TestEndLeavesOtherPaneLive`, `TestMissingPaneEndsOnlyItsRun`, `TestEndedRunIsReadFromStorage`; `runtimes` "a session killed outside Lunar, beside another", "a restart keeps the queued message" (all three) |

## Conversation view

| Case | Tests |
| --- | --- |
| V1 | `transcript.test.mjs`; `conversation` "Open, reload mid-stream", "Items split across pages" |
| V2 | `conversation` "Scrolled up while output arrives", "Hide tool calls", "Switch between cards"; `transcript.test.mjs` |
| V3 | `conversation` "Page older events", "Scrolled up while output arrives", "Focus inside a streaming message" |
| V4 | `composer` "Composing", "A refused or unconfirmed send", "Drafts stay with their run"; `conversation` "End a session" |
| V5 | `runtimes`, from "Folder and mode" to "end", for each installed CLI |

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

## History and resume persistence

| Case | Tests |
| --- | --- |
| Continuation survives an app restart | `smoke/resume.mjs` "Restart": same two runs, one live, source archive unchanged, no resume offered beside the live run |
