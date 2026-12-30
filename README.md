# Lunar

### One place for all your agents and conversations.

Lunar is a free, open-source app that helps you organize your work with AI agents. It runs on your computer and works with Claude Code, Codex and OpenCode.

[Website](https://apogeedev.github.io/lunar/) · [Documentation](docs/MAC_GUIDE.md) · [Releases](https://github.com/apogeedev/lunar/releases)

## Quick Start

Install Lunar with [Homebrew](#homebrew-recommended), download the [Mac app](#prebuilt-binary), or [build it from source](#development).

The Mac app requires Apple silicon and macOS 13 or later.

### Homebrew (recommended)

```sh
brew install apogeedev/tap/lunar && lunar-install
```

Open Lunar from Applications or Spotlight.

Requires [Homebrew](https://brew.sh/) and Apple Command Line Tools (`xcode-select --install`).

### Prebuilt binary

[Download the latest release](https://github.com/apogeedev/lunar/releases/latest), open the `.dmg` and drag Lunar into Applications.

> [!NOTE]
> Lunar is currently not notarized by Apple. If macOS blocks the app on first launch, [verify your download](docs/MAC_GUIDE.md#first-launch-for-unsigned-downloads) and follow [Apple’s instructions for opening it safely](https://support.apple.com/en-us/102445).

## Usage

![Creating a Friday team update card, starting a conversation with Claude Code and switching to a checkout fix in Lunar](docs/images/lunar-demo.gif)

Create a project, add a card for something you want to work on, and start a conversation with your favorite agent.

Each card keeps its conversations together, so you can come back later and pick up where you left off.

To get started, you’ll need **tmux** and at least one supported agent installed and signed in.

[Mac setup guide](docs/MAC_GUIDE.md) · [Browser setup](docs/CLI_GUIDE.md) · [Remote agents over SSH](docs/SSH_GUIDE.md)

## Main features

- **See what’s happening at a glance.** Know which agents are working, which are waiting for you and what’s done.
- **Choose an agent for each task.** Pick the agent, model and effort that make sense for the job.
- **Change agents without starting over.** Resume a conversation or pass its history to another agent.
- **Step in when you’re needed.** Answer questions, approve actions and review plans directly in Lunar.
- **Use your existing integrations.** Keep the tools, MCP servers and subscriptions you already use.
- **Run agents remotely.** Connect to a Linux machine over SSH and let your agents work while your laptop is closed.
- **Keep work and personal projects separate.** Switch between profiles in the Mac app.

## Privacy

Lunar stores your projects and conversations on your computer. There’s no Lunar account to create.

Agents communicate with their respective model providers using your existing accounts. This includes your prompts and any context they use, such as files they read.

When Codex is signed in, Lunar also sends conversation transcripts to OpenAI to generate summaries, including conversations with other agents.

## Development

Lunar is built with Go and runs on macOS and Linux.

- [Build and run from source](docs/CLI_GUIDE.md)
- [Build the Mac app](docs/MACOS_APP.md)
- [Development and contributing](docs/DEVELOPMENT.md)

## License

[MIT](LICENSE)
