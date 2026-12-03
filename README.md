# lunar

An open-source project coordinated with Orcha. Product scope and implementation
will be defined through future work; this repository currently contains only
orchestration scaffolding.

With `orcha`, `bdd`, `tmux`, the configured agent CLIs, and `llama-server` installed,
run from the repository root:

```sh
orcha init --name lunar
orcha setup --yes
orcha doctor
orcha daemon
```

Initialization creates the local bdd workspace with the `lunar` card prefix and
installs machine-specific Claude hooks. Setup hydrates the roles from `ROLES.md`
and creates the shared conventions. If the configured model is missing, run
`orcha model pull` before starting the daemon.

The committed `.orcha/config.yaml` defines the agent roster, reviewers, three
concurrent dispatch slots, and local model settings. Local workspace data,
hooks, logs, and agent sessions stay out of Git.

The optional `opencode-glm` and `opencode-glm-flash` runtimes use
`openrouter/z-ai/glm-5.3` and `openrouter/z-ai/glm-5.3-flash`, respectively.
Configure OpenRouter credentials locally with `opencode auth login --provider
openrouter`. `orcha doctor` checks the model and credential prerequisites;
the default runtime is `codex-luna`.

See `AGENTS.md`, `ROLES.md`, and `docs/WORKFLOW.md` for team agreements.
