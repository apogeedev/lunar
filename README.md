# Lunar

A local board of cards where coding agents (Claude Code, Codex, OpenCode) work on them in tmux.

![Lunar board](docs/images/board.png)

## Features

- A board with Draft, In progress, In review and Done columns, and a lane per project.
- Start an agent from a card, and pick its runtime, model and effort.
- Follow live conversations, answer questions and permissions, and review plans.
- Agents run in tmux, so they survive a Lunar restart.
- Your boards are stored on your machine. Lunar listens on loopback only.
- Use the Mac app, or the `lunar` command with your browser.
- In the Mac app, keep several named boards (profiles) in one window, each
  supervised while the app runs. Each profile is its own board, while its agents
  use the same installed tools and accounts.

## Getting started

### Requirements

- Go 1.26.5 or newer
- On the machine that runs agents, tmux 3.2 or newer (3.8 or newer is
  recommended for Codex input) and at least one agent CLI: `claude`, `codex`
  or `opencode`
- For the Mac app: macOS on Apple silicon and the Xcode command line tools

### Option A: Mac app

In a clone of this repository:

```sh
make app
open bin/Lunar.app
```

The [Mac guide](docs/MAC_GUIDE.md) covers setup and daily use. On first launch the
app adopts an existing board at
`~/Library/Application Support/Lunar/profiles/default` as the profile named
Default, and otherwise starts with an empty Default. Settings > Profiles switches,
creates, imports, exports and deletes the other profiles.

### Option B: the `lunar` command (macOS and Linux)

Clone the repository:

```sh
git clone https://github.com/apogeedev/lunar
```

Then run Lunar from the directory that should hold your board. It must be outside
the checkout.

```sh
mkdir -p ~/my-board && cd ~/my-board
/path/to/lunar/tools/build.sh --launch
```

Open `http://127.0.0.1:7420/` in your browser. Press Ctrl-C to stop.

To install the `lunar` command instead, run this in the checkout:

```sh
go install ./cmd/lunar
```

A command installed this way lacks the Linux relays for SSH machines, which
`tools/build.sh` and `make app` include; see
[Run agents on SSH machines](docs/SSH_GUIDE.md) for setup and the relay bundle
fallback.

## First steps

1. Add a project with the + in the Project column header.
2. Register the folder your agents should work in, under Settings > Targets.
3. Create a card with "New card".
4. Open the card and choose "Start conversation" (or "Refine" for a Draft card).
5. Pick the folder, runtime, model and effort, then send your prompt.

## Configuration

Flags for the `lunar` command:

| Flag | Default | Purpose |
| --- | --- | --- |
| `-addr` | `127.0.0.1:7420` | Loopback IP and port. Port `0` picks a free one. |
| `-data` | `$LUNAR_DATA`, else see below | Data root, as an absolute path without `?`. |

Where your data lives when you set neither `-data` nor `LUNAR_DATA`:

| How you run Lunar | Data root |
| --- | --- |
| `bin/lunar` or an installed `lunar` | `~/.lunar` |
| `tools/build.sh --launch` | the current directory |
| Lunar.app | `~/Library/Application Support/Lunar` (its catalog and all profiles; Default is in `profiles/default`) |

The app ignores `-data` and `LUNAR_DATA`. The `lunar` command serves one directory
at a time and has no profiles. A board directory is used by either the app or
`lunar` commands, never both at once.

## Good to know

- **YOLO mode** skips approval prompts. Set it in Settings > Runtimes. Before
  your first YOLO run with Claude Code, run
  `claude --dangerously-skip-permissions` once in a terminal and accept its
  warning.
- **Run summaries** are made with your signed-in Codex account, for every board.
  They send run transcripts to OpenAI, whichever agent ran. Without Codex there
  are no summaries.
- **Local only.** Lunar listens on loopback only.
- **Agents keep running** in tmux after Lunar stops. The next start picks them up.
  In the Mac app, closing the window only hides it and every profile stays
  supervised; Quit stops Lunar, not the agents.
- **Profiles share accounts.** In the Mac app, profiles separate boards and their
  data, not accounts, quotas or system permissions. Tools, sign-ins, provider
  usage and run summaries are shared by the whole app.
- **"Report bug"** makes a local card and starts an agent to investigate. Lunar
  does not file the report anywhere: it stays on the card. When Codex is signed
  in, Lunar sends your description to OpenAI to generate the card title. The
  agent also sends what it reads to its model provider.

## Documentation

| Document | What it covers |
| --- | --- |
| [Mac guide](docs/MAC_GUIDE.md) | Using Lunar.app |
| [Building the Mac app](docs/MACOS_APP.md) | Requirements and build variants |
| [Mac release](docs/MACOS_RELEASE.md) | Making a signed app |
| [Development](docs/DEVELOPMENT.md) | Dev loop, tests and orchestration |
| [SSH relay protocol](docs/SSH_RELAY_PROTOCOL.md) | Controller and relay messages, lifecycle and compatibility |
| [SSH relay supervisor](docs/SSH_RELAY_SUPERVISOR.md) | The Linux relay's build, bundle, attach command, private layout and lifecycle |
| [SSH machines in the page](docs/SSH_PAGE_CLIENT.md) | The page's shared client and state for SSH machines |
| [Browser checks](qa/smoke/README.md) | Smoke and integration tests, including SSH setup and conversation fixtures |
| [Desktop checks](qa/desktop/README.md) | Tests of the packaged Mac app |

## Contributing

Run `make dev-web` to work on Lunar with a separate development board. Run
`make test` before you send a change. See [docs/DEVELOPMENT.md](docs/DEVELOPMENT.md).

## License

[MIT](LICENSE)
