# lunar workflow

The Director creates scoped work cards with an explicit `role:<name>` label.
Available roles are director, programmer, it, and qa. Ordinary work cards omit
`agent:` so Orcha uses the configured default agent. Set `agent:<name>` only
when the user explicitly requests an agent. At launch, the daemon records the
runtime and any configured model and effort.
Use blocking parents for real prerequisites and `blocked` or `deferred` for
intentional holds. Do not create placeholder work to test the dispatcher.

1. The daemon claims a ready card and starts its agent in a dedicated worktree.
2. The implementer works only in that worktree, verifies the change, commits it,
   and records useful handoff context with `bdd note <card-id> "..."`.
3. The implementer submits with
   `bdd update <card-id> --status awaiting_review`.
4. The daemon creates or reopens the linked review card and dispatches the
   configured reviewer. The reviewer records actionable feedback with `bdd note`
   and applies exactly one verdict: `bdd label add <review-id> review-approved`
   or `bdd label add <review-id> review-changes-needed`.
5. The daemon consumes the verdict and either resumes implementation or
   fast-forwards the change into local `main` and closes the cards.

Implementers and reviewers never claim or close cards, create or reopen review
cards, review their own implementation, merge, or push. Review rounds are owned
by the daemon; do not add round labels or legacy lifecycle labels. Self-test
cards labeled `orcha-selftest` use the same submission command and are approved
automatically without a review card.

For browser checks, `make smoke` is the routine run and leaves out or shortens
several scripts. Add the scripts for the affected behavior with
`make smoke SMOKE_EXTRA=<names>`, or run `make smoke-full`, as
[qa/smoke/README.md](../qa/smoke/README.md#which-run-a-change-needs) sets out. Run
any changed or new smoke script in full. This replaces neither checks the card
asks for nor the Go, JavaScript and installed-runtime checks the change calls for.
Note on the card which command ran.

Keep communication and handoff context in bdd. Use `bdd human` only after
exhausting recovery and recording the blocker. Publishing and remote setup
require a separate operator decision.

For changes to Mac QA, implementers and reviewers can run
`node --test qa/desktop/mode.test.mjs` with stubbed launchers. While background
Mac QA is unavailable, `make qa-mac` fails before fixture setup. Record that
outcome as unavailable in the card and list any pending foreground checks with
their exact commands. Use `make qa-mac-interactive` or a direct script with
`--interactive` only in a separately agreed operator session. Dispatch, review,
retry, platform detection, a TTY, and a release task alone grant no permission.
The [Mac QA guide](../qa/desktop/README.md) lists the operator release commands.
