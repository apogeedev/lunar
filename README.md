# Lunar

Lunar gives you a local board for managing work with coding agents.

## Download for Mac

**[Download for Mac on GitHub Releases](https://github.com/apogeedev/lunar/releases/latest)**

Requires a Mac with **Apple silicon** and **macOS 13 or later**.
Download the `.dmg`, open it, drag Lunar into Applications, then launch Lunar
from Applications. This install requires no compilation tools.

![Lunar board](docs/images/board.png)

## Start your first conversation

On the machine where agents run, install **tmux 3.2 or newer** and at least one
of **Claude Code**, **Codex**, or **OpenCode**. On your Mac, see
[how to install and sign in to agent tools](docs/MAC_GUIDE.md#agents-and-the-tools-they-need).
For a remote Linux machine, see the
[SSH setup guide](docs/SSH_GUIDE.md#prepare-the-linux-account).

1. Add a project with the **+** in the Project column header.
2. In **Settings > Targets**, choose **Add folder…** and select the folder where
   the agent should work.
3. Choose **New card**, then open the card and select **Start conversation**
   (or **Refine** for a Draft card).
4. Pick the folder and agent, choose a model and effort, and send your prompt.

## Privacy

Lunar stores your boards on your machine. Agents send your prompts and the
context they use, such as files they read, to their model providers. When Codex
is signed in, Lunar uses that account to send run transcripts to OpenAI for
summaries, even for runs by other agents.

## Guides

- [Use the Mac app](docs/MAC_GUIDE.md)
- [Run Lunar in a browser on macOS or Linux](docs/CLI_GUIDE.md)
- [Run agents on SSH machines](docs/SSH_GUIDE.md)
- [Build the Mac app](docs/MACOS_APP.md) or [contribute to Lunar](docs/DEVELOPMENT.md)

## License

[MIT](LICENSE)
