# Developing Lunar

## Build requirements

Use a Git checkout and Go 1.26.5 or newer. Mac app builds also need the
[Mac build requirements](MACOS_APP.md#requirements).

## Development builds

```sh
make dev-web      # http://127.0.0.1:7430/ in your browser
make dev-mac      # the Lunar Dev app; needs what docs/MACOS_APP.md lists
```

Each builds Lunar and runs it in the terminal until Ctrl-C, reading the page from
`cmd/lunar/web` in the same checkout. Both can run at once, and next to the Lunar
you use, as each has an origin and a board of its own:

| | Page at | Data root | Executable |
| --- | --- | --- | --- |
| `make dev-web` | `http://127.0.0.1:7430/` | `~/.lunar-dev` | `bin/lunar-dev` |
| `make dev-mac` | `wails://localhost/`, stored under the identifier `io.github.apogeedev.lunar.dev` | `~/Library/Application Support/Lunar Dev` (catalog, Default in `profiles/default`, and any other profiles) | `bin/Lunar Dev.app` |

`make dev-web` serves one board. `make dev-mac` runs the Mac app with a catalog
and profiles of its own: on first launch it adopts or creates Default in
`profiles/default`, and keeps further profiles beside it. Neither reads
`LUNAR_DATA`. The boards start empty and stay until you delete their data roots
(for `make dev-mac`, the whole `~/Library/Application Support/Lunar Dev`
directory). All checkouts share them. Agents started on them are real ones.

`tools/dev.sh web` takes Lunar's flags, for example for a second checkout or a
disposable board:

```sh
tools/dev.sh web -addr 127.0.0.1:0 -data "$(mktemp -d)"
```

## After an edit

| Changed | Do this |
| --- | --- |
| HTML, CSS or JavaScript in `cmd/lunar/web` | Reload: the browser's reload, or Develop > Reload (Command-R) in the app |
| Go, or `cmd/lunar/desktop/platform.js` | Press Ctrl-C in the terminal, wait for the prompt, run the same `make` command again |

Agents go on in tmux while Lunar restarts, and the boards and profiles are kept.
Only one Lunar Dev app can run at a time, across all its profiles: `make dev-mac`
does not build while there is another, and names its process. It never ends one
itself.

A missing page file is answered with a 404 that names the file, and is reported in
the terminal. Files whose name starts with `.` or `_` count as missing, because
`go:embed` leaves them out of the other builds. Nothing outside `cmd/lunar/web`
is served, through a symbolic link either. If the checkout moves, build again.

## Inspecting the app

Develop > Show Web Inspector (Option-Command-I), or Inspect Element in the page's
context menu. The terminal shows what the app logs.

## Other builds

For a regular browser build or CLI install, see the [CLI guide](CLI_GUIDE.md).
See [Mac releases](MACOS_RELEASE.md) for signed distribution builds.

The Go build tag `liveweb` selects the page in the checkout, and only these two
commands set it. Every other build has the page inside the executable and needs no
checkout, and `production` wins over `liveweb`. The Develop menu and the inspector
are missing from `production` builds, which are the app and the fixture app that
`tools/app.sh` makes. So test what you ship with `make build` or `make app`.

`make test` covers the embedded page and the directory handler. After changing the
development builds, also run:

```sh
go test -tags liveweb ./cmd/lunar
go test -tags desktop,liveweb ./cmd/lunar ./internal/desktop     # on a Mac
```

Both development builds carry the Linux relays, which are built again only after
their source changed; see [SSH relay supervisor](SSH_RELAY_SUPERVISOR.md#bundle).
For onboarding and bare-build setup, see [Run agents on SSH machines](SSH_GUIDE.md).

## Tests

Run the tests with `make test`, and the page's unit tests with `make webtest`.
`make smoke` checks the page in a browser (`make smoke-full` runs every script in
full). `make qa-mac` runs observed hidden packaged checks on supported macOS.
Native input, panels and activation require a separately agreed operator
session and `make qa-mac-interactive`. See
[qa/smoke/README.md](../qa/smoke/README.md) and
[qa/desktop/README.md](../qa/desktop/README.md). `make integration` checks
onboarding and the OpenCode adapter against the installed CLIs. Use a private
`npm install --prefix <disposable-dir> @opencode/cli@2.5.1` for OpenCode checks,
put its `node_modules/.bin` first on PATH and use a disposable HOME and XDG
config, data, state and cache directories. See
[qa/smoke/README.md](../qa/smoke/README.md).
`LUNAR_CLAUDE_E2E=1 go test ./internal/claude` also drives the installed `claude`
through a conversation, against a local stand-in for the model, in a disposable
profile and without using any quota.

## Development orchestration

The product data root is separate from the `.bdd` workspace used to develop this
repository.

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
With OpenCode 2.5.1 or newer, configure OpenRouter credentials locally with
`opencode auth login openrouter`. `orcha doctor` checks the model and credential
prerequisites. The default runtime is `codex-luna`.

See [AGENTS.md](../AGENTS.md), [ROLES.md](../ROLES.md), and
[docs/WORKFLOW.md](WORKFLOW.md) for team agreements.
