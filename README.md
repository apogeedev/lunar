# Lunar

Lunar gives you a local board for managing work with coding agents.

## Download for Mac

**[Download for Mac on GitHub Releases](https://github.com/apogeedev/lunar/releases/latest)**

Requires a Mac with **Apple silicon** and **macOS 13 or later**.
Download the `.dmg`, open it, drag Lunar into Applications, then launch Lunar
from Applications. This install requires no compilation tools.

### First launch for unsigned downloads

If your download ends in `-unsigned.dmg`, macOS may warn that it cannot verify
the developer or check Lunar for malicious software. The app is signed ad hoc
and has no Apple notarization.

1. Download the matching `.dmg.sha256` from the official release page. In
   Terminal, run the following with the actual filename. Continue only if the
   check reports `OK` and you trust the source.

   ```sh
   cd ~/Downloads
   shasum -a 256 -c "Lunar-<version>-macos-arm64-unsigned.dmg.sha256"
   ```

2. Open the DMG, drag Lunar into Applications, then try to open Lunar once from
   Applications.
3. If macOS blocks it, go to **System Settings > Privacy & Security**, scroll
   to **Security**, click **Open Anyway**, and confirm with **Open**.

Updates may need approval again. See [Apple's guide to opening apps safely](https://support.apple.com/en-us/102445).

### Install with Homebrew

On Apple silicon, you can also build Lunar locally with Homebrew and Apple
Command Line Tools (`xcode-select --install`). The app requires macOS 13 or
later. If Homebrew requires explicit trust, review the tap and run
`brew trust --formula apogeedev/tap/lunar`.

```sh
brew install apogeedev/tap/lunar && lunar-install
```

Open Lunar from Applications in Finder or search for it in Spotlight. This
build is signed ad hoc. macOS may ask again for permissions after an update,
and managed Macs may block the app. Quit Lunar before upgrading, then run
`brew upgrade apogeedev/tap/lunar && lunar-install`.

The unrelated Lunar display utility also uses `Lunar.app`. Avoid its optional
Homebrew zap, which deletes `~/Library/Application Support/Lunar` and your
Lunar profiles. To uninstall, move the copied **Lunar.app** to the Trash and run
`brew uninstall apogeedev/tap/lunar` to remove the Homebrew installation. Keep
the Application Support directory to preserve your data.

![Lunar board](docs/images/board.png)

## Start your first conversation

On the machine where agents run, install **tmux 3.2 or newer** and at least one
of **Claude Code**, **Codex**, or **OpenCode 2.5.1 or newer**. On your Mac, see
[how to install and sign in to agent tools](docs/MAC_GUIDE.md#agents-and-the-tools-they-need).
For a remote Linux machine, see the
[SSH setup guide](docs/SSH_GUIDE.md#prepare-the-linux-account).

OpenCode 2 replaces OpenCode 1. To move an existing installation, run
`opencode upgrade --major` in a terminal and choose **Check again** in Lunar.
If your version lacks that flag, remove it with its installer or package manager
and [install OpenCode 2](https://opencode.ai/docs/).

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
