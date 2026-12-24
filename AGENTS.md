This is lunar, a public open-source project coordinated with Orcha and tracked
with bdd. Run `bdd prime` at session start for the command reference, shared
conventions, role instructions, and memories.

Follow [docs/WORKFLOW.md](docs/WORKFLOW.md) for the task lifecycle and
[ROLES.md](ROLES.md) for role boundaries.

- Implement only the scope authorized by the assigned card. Product features
  and the technology stack have not yet been selected.
- Keep credentials, private URLs, personal data, and machine-specific paths out
  of committed files.
- Work and commit in the worktree assigned by the daemon. Do not push or merge.
- The daemon owns claims, review cards, merges, and card closure. Implementers
  submit with `bdd update <card-id> --status awaiting_review` after verification
  and commit. Reviewers set exactly one verdict label per round.
- Use the bdd CLI for task tracking and `bdd memory` for durable knowledge.
  Identify local CLI mutations with `BDD_ACTOR` or `--actor`.
- Use a disposable workspace under `/tmp` for bdd experiments. Never create
  test cards in the real project workspace; the daemon may dispatch them.
- Serialize mutating Git commands. Confirm an index lock is stale before
  removing it.
- Use non-interactive command flags.
- Agents and reviewers need a separately agreed operator session before using
  `make qa-mac-interactive` or passing `--interactive` to a direct Mac fixture
  script. Dispatch, review, retry, a detected Mac, a TTY, and a release task
  alone grant no permission. `make qa-mac` currently exits nonzero because
  background Mac QA is unavailable. See [Mac QA](qa/desktop/README.md).
