# Lunar.app on a Mac

Lunar.app shows the Lunar board in a window of its own, with no port or browser.
It has exactly one board, its default profile. There is no board chooser: opening
the app always opens that board. Boards you used with the `lunar` command stay
where they are, and the app does not read them; see
[Boards from the lunar command](#boards-from-the-lunar-command).

This guide is about an app you build yourself. [MACOS_RELEASE.md](MACOS_RELEASE.md)
describes how an operator makes a signed copy for other Macs; nothing here assumes
that one has been published.

## Build and open it

You need a Mac with Apple silicon, Go and the Xcode command line tools, as
[MACOS_APP.md](MACOS_APP.md#requirements) lists. In a clone of the repository:

```sh
make app          # builds bin/Lunar.app
open bin/Lunar.app
```

The app needs nothing from the checkout afterwards, so you can move it to
Applications first. It is signed only for the Mac that built it.

The first time, the board is empty. Add a project with the + in the Project
column header, and a card with "New card".

## Where the board is

```
~/Library/Application Support/Lunar/profiles/default
```

Everything the app keeps is in that directory, whatever directory or environment
it was started from:

| Path in the profile | Holds |
| --- | --- |
| `.bdd/bdd.sqlite` | the cards, as a bdd workspace |
| `board/db.sqlite` | projects, registered folders and the permission mode |
| `runs/db.sqlite` | agent runs, their events and messages waiting to be delivered |
| `desktop/db.sqlite` | the app's own state: unsent cards, prompts and bug reports, "New conversation" choices, notification switches |
| `profile.lock` | marks the profile as in use |

The directory is private to your user account, and the app does not start if others
can open it. macOS also files a few things under the app's identifier
`io.github.apogeedev.lunar`, outside the profile: what WebKit stores, notification
permission, and folder access permissions.

The profile holds no code. The folders that agents work in are elsewhere, wherever
they already are on your Mac.

## Add folder is not a board

Settings > Folders > "Add folder…", and the same item at the end of the folder menu
in "New conversation", registers a folder that agents may work in, such as a
repository. Lunar never writes its board there, never creates, moves or deletes the
folder, and × only forgets it. It does not change which board is open.

## Agents and the tools they need

Lunar does not include tmux or any agent. Install them yourself:

- `tmux` 3.2 or newer, for every agent run (3.8 or newer is better for Codex)
- one or more agent command line tools: Claude Code (`claude`), Codex (`codex`) or
  OpenCode (`opencode`)

Settings > Runtimes lists each agent with its state: "Not installed", "Update
required", "Signed out", "Ready" or a failed check. "Install" opens the tool's own
install instructions. "Sign in" shows "Open sign-in", which opens the tool's sign-in
page in your default browser; finish there and come back, and Lunar checks again.
The agents use their own sign-ins and settings, the same as in a terminal.

### When a tool shows as not installed

An app opened from Finder or the Dock does not read your shell's startup files, so
it does not get the `PATH` that a terminal has. Lunar looks for tools in, in order:

1. the directories in `LUNAR_TOOL_PATH`
2. the `PATH` it was started with
3. `~/.local/bin`, `~/.opencode/bin`, `~/.bun/bin`, `/opt/homebrew/bin` and
   `/usr/local/bin`
4. `/usr/bin`, `/bin`, `/usr/sbin` and `/sbin`

A tool installed somewhere else, such as by a version manager for Node, is not
found. Either link it, and its interpreter, into `~/.local/bin`, or name its
directory for the app:

```sh
command -v codex                       # in a terminal: where the tool is
launchctl setenv LUNAR_TOOL_PATH "/path/to/node/bin"
```

`LUNAR_TOOL_PATH` takes absolute directories separated by `:`, without `~`. It lasts
until you log out. Quit Lunar and open it again, then choose "Check again" in
Settings > Runtimes. A tool installed into one of the directories above needs only
"Check again".

The same applies to other variables from your shell startup files, such as
`CLAUDE_CONFIG_DIR` or `CODEX_HOME`: the app does not see them unless they are set
with `launchctl setenv`, and its agents then use the tools' default settings.

When tmux is missing, starting an agent says so in "New conversation".

## Links, files and the editor

The window shows only Lunar's own page. Links to web sites and mail addresses, and
the sign-in pages of agents, open in your default browser or mail app.

A link to a local file in a conversation or a card opens it on the Mac, if the file
is in a registered folder or in the conversation's folder. Markdown, plain text,
CSV, PDF and images open in their default app. Other text files and scripts open in
your default text editor, which Finder's "Open With" sets for that kind of file;
Lunar has no editor setting of its own and never runs a script. Anything else is
shown in Finder. A line number in the link is ignored.

## Notifications

Settings > Notifications has two switches, both off at first: when an agent needs
your input, and when one finishes its turn. The first one you turn on makes macOS
ask for permission. If you refuse, the section says so, and System Settings >
Notifications can allow Lunar later. Lunar sends a notification only while you are
not looking at its window, also while the window is closed. Clicking one brings the
window back with that conversation.

## Closing the window and quitting

- **Close the window** (⌘W or the red button): the window is only hidden. Lunar
  keeps running: it delivers queued messages, sends notifications and summarizes
  runs. Click the Dock icon, or open the app again, to bring the window back.
- **Quit** (⌘Q): Lunar stops. If something could not be saved, it says so first and
  lets you cancel.

Agents run in tmux, not inside Lunar, so they go on after Quit. While Lunar is not
running, nobody supervises them: queued messages and answers wait, no notifications
or summaries come, and a run that ends is recorded only when Lunar starts again. The
next start finds the running agents and picks them up.

Each board has its own tmux server, with its socket under `/tmp/lunar-<uid>/` and
named after the board's path. A restart of the Mac ends the server and the agents
with it. Opening the app a second time never starts a second Lunar on the board.

## Boards from the lunar command

The `lunar` command serves the same board to a browser and keeps working as before;
the [README](../README.md#option-b-the-lunar-command-macos-and-linux) describes it. A board it used stays
where it is. The app does not import, move or change it, and does not show it.

### Find your board

A board is a directory that holds `.bdd/bdd.sqlite` and `board/db.sqlite`. Which one
the command used depends on how you started it:

| Started as | Board |
| --- | --- |
| `lunar -data /some/path`, or with `LUNAR_DATA=/some/path` | that path |
| `tools/build.sh --launch` without either | the directory you ran it from |
| `bin/lunar` or an installed `lunar` without either | `~/.lunar` |

`LUNAR_DATA` set in a shell startup file counts too. The app ignores `-data`,
`LUNAR_DATA` and its current directory.

### Keep using it

Start it the way you did before, for example:

```sh
cd ~/my-board && /path/to/lunar/tools/build.sh --launch
# or
lunar -data /Users/you/my-board
```

Spell the path the same way as before. tmux finds the board's running agents by
that exact path, so a different path to the same directory, such as one through a
symbolic link, does not find them.

The command and the app can run at the same time on different boards. One board is
used by either the app or `lunar` commands, never both: whichever starts second
says so and exits.

What the browser keeps, such as unsent text, the choices in "New conversation" and
the notification switches, stays in that browser for that address, such as
`http://127.0.0.1:7420/`. The app does not see it, and another port starts without
it.

### Back it up

Back up a board only while nothing uses it. First end or finish its agent sessions
in Lunar, as a backup does not contain the sessions, and they write in the board.
Then stop `lunar` with Ctrl-C, and copy the whole directory to a new name:

```sh
board=~/.lunar             # your board, as found above
backup="$HOME/Lunar board backup $(date +%Y-%m-%d-%H%M%S)"
lsof -t -- "$board"/profile.lock "$board"/.bdd/bdd.sqlite "$board"/board/db.sqlite \
  "$board"/runs/db.sqlite 2>/dev/null || ditto "$board" "$backup"
```

If this prints a number, a process such as `lunar`, `bdd` or an Orcha daemon still
has the board open, and nothing was copied. For the app's own board, follow
[Back up the data](MACOS_RELEASE.md#back-up-the-data) instead.

Do not:

- copy single database files, or any of the board while Lunar runs: recent changes
  can be in a `-wal` file beside a database
- move or rename a board while agents run on it: its tmux server is named after
  the old path, so Lunar may no longer recover those agents, and new ones start on
  another server
- open a copy of a board with Lunar while agents of the original are running: the
  copy's runs name the original's tmux server
- copy a board into the app's profile, or over any other board

To go back to a backup, end the agent sessions and stop Lunar. Then move the
current board aside under a new name and put the backup in its place, at the same
path. Delete neither, and do not combine them:

```sh
board=~/.lunar
newer="$HOME/Lunar board newer $(date +%Y-%m-%d-%H%M%S)"
lsof -t -- "$board"/profile.lock "$board"/.bdd/bdd.sqlite "$board"/board/db.sqlite \
  "$board"/runs/db.sqlite 2>/dev/null || { mv "$board" "$newer" && ditto "<backup>" "$board"; }
```

## Tested with

The app is built for Apple silicon (arm64) only, with macOS 13.0 as its deployment
target. It has been run only on macOS 27.2 with Apple silicon, so older versions are
untested. There is no Intel build. The `lunar` command also builds on Linux, where
opening files and the folder chooser, which use macOS, do not work.

## More

- [MACOS_APP.md](MACOS_APP.md): building the app and its variants
- [DEVELOPMENT.md](DEVELOPMENT.md): `make dev-web` and `make dev-mac`, on boards of
  their own
- [MACOS_RELEASE.md](MACOS_RELEASE.md): a signed release, replacing the app and
  going back to an older one
- [qa/desktop/README.md](../qa/desktop/README.md) and
  [qa/smoke/README.md](../qa/smoke/README.md): the checks of the app and of the page
