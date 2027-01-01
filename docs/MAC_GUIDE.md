# Lunar.app on a Mac

Lunar.app shows Lunar boards in a window of its own, with no port or browser. It
keeps several named boards, called profiles, in that one window: the round badge
and its menu switch between them, and Settings > Profiles creates, imports, exports
and deletes them. Only one profile is shown at a time, but every profile stays
supervised while the app runs.

On the first launch after an upgrade, the app adopts the board it kept before, in
`~/Library/Application Support/Lunar/profiles/default`, as the profile named
Default. It copies nothing and changes nothing in that folder. If there is none, it
starts with an empty Default. Default and every other profile are kept on later
upgrades.

The `lunar` command keeps serving one directory at a time to a browser and has no
profiles. A board it used stays where it is; the app can copy a stopped one into a
new profile; see [Import a stopped Lunar board](#import-a-stopped-lunar-board) and
[Boards from the lunar command](#boards-from-the-lunar-command).

## Install and open it

Lunar requires an Apple silicon Mac with macOS 13 or later. To compile it
yourself, see [Building the Mac app](MACOS_APP.md).

On a fresh install, start with the empty Default board and
[start your first conversation](#start-your-first-conversation).
To work on another board, use the round profile badge at the right end of the
Overview header, or Settings > Profiles.

### Install with Homebrew

Install [Homebrew](https://brew.sh/) and Apple Command Line Tools
(`xcode-select --install`). If Homebrew requires explicit trust, review
[the tap](https://github.com/apogeedev/homebrew-tap) and run
`brew trust --formula apogeedev/tap/lunar`.

```sh
brew install apogeedev/tap/lunar && lunar-install
```

Open Lunar from Applications in Finder or search for it in Spotlight. Homebrew
builds Lunar locally, and the app is signed ad hoc. macOS may ask again for
permissions after an update, and managed Macs may block the app.

### Upgrade or uninstall a Homebrew installation

Quit Lunar before upgrading, then run:

```sh
brew upgrade apogeedev/tap/lunar && lunar-install
```

When Homebrew has downloaded an update that Lunar can install, the sidebar
shows an **Update ready** card with the version. Select **Update** to review the
installation. Select the X to hide the notice for 72 hours. The download icon
stays available while the update is ready.

To uninstall, quit Lunar and move the copied **Lunar.app** to the Trash. Then
remove the Homebrew installation separately:

```sh
brew uninstall apogeedev/tap/lunar
```

Keep `~/Library/Application Support/Lunar` to preserve your profiles. The
unrelated Lunar display utility also uses the name `Lunar.app`. Avoid its
optional Homebrew zap, which deletes that Application Support directory and
your Lunar profiles.

### Download the Mac app

[Download the latest release](https://github.com/apogeedev/lunar/releases/latest).
The DMG requires no compilation tools. If the filename ends in
`-unsigned.dmg`, follow the verification steps below first. Otherwise, open
the DMG, drag Lunar into Applications, and launch it from Applications.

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
3. If macOS blocks it because it cannot verify the developer or check the app
   for malicious software, go to **System Settings > Privacy & Security**,
   scroll to **Security**, click **Open Anyway**, and confirm with **Open**.

Updates may need approval again. See
[Apple's guide to opening apps safely](https://support.apple.com/en-us/102445).

## Where the profiles are

The app keeps its catalog and every profile in:

```
~/Library/Application Support/Lunar
```

The catalog (`catalog.json` and its companion files) lists the profiles.
`profiles/default` is the profile named Default, and `profiles/<id>` holds each
profile created or imported since. Everything the app keeps for a profile is in its
own directory, whatever directory or environment the app was started from:

| Path in the profile | Holds |
| --- | --- |
| `.bdd/bdd.sqlite` | the cards, as a bdd workspace |
| `board/db.sqlite` | projects, registered folders and the permission mode |
| `runs/db.sqlite` | agent runs, their events and messages waiting to be delivered |
| `desktop/db.sqlite` | the app's own state: unsent cards, prompts and bug reports, "New conversation" choices, collapsed project lanes, notification switches |
| `profile.lock` | marks the profile as in use |

A profile directory is private to your user account, and a profile does not start
if others can open it. macOS also files a few things under the app's identifier
`io.github.apogeedev.lunar`, outside the profiles: what WebKit stores, notification
permission, and folder access permissions. Those belong to the app and are shared
by its profiles, as are its one window, installed tools and account sign-ins.

A profile holds no code. Agents work in the existing folders you register on
your Mac or on an SSH machine.

To back up or restore the app's data, copy the whole `Lunar` directory, catalog and
all profiles together, while nothing uses it; see
[Back up the data](MACOS_RELEASE.md#back-up-the-data). An exported folder is a copy
of one profile, not a backup of the app. Do not move or rename the `Lunar`
directory or a profile folder while agents run: tmux finds their sessions by the
folder's root path.

## Profiles and the window

Each profile is a separate board. Its cards, projects, registered folders,
permission mode (Auto or YOLO), conversations and ended runs, run summaries,
unsent text, "New conversation" choices and notification switches are its own.
Each has its own profile lock and its own tmux server. Switching a profile
changes only what the window shows: no agent stops, no queued message waits,
and work on the other profiles goes on.

Profiles share the app and its single window, the installed `tmux` and agent
CLIs, and the tools' sign-ins and settings. Provider accounts, usage and limits
are shared, as are the working folders profiles point to. Notification and
folder access permissions and WebKit storage belong to the app. A sign-in in
one profile signs in the same tool for every profile.

### Run summaries

Lunar makes summaries for each profile in the background while it runs. Each
profile stores its own choices in **Settings > Summarization**. For each runtime,
choose Disabled, Codex, Claude or OpenCode. By default, Codex conversations use
Codex (Luna), Claude conversations use Claude (Haiku), and OpenCode conversations
have summarization Disabled.

Choosing another summarizer sends that runtime's conversations to the selected
summarizer. If you choose OpenCode, you must select a model from its local
catalog. Lunar sends the transcript to that model's provider.

Lunar uses the selected summarizer's CLI and account on this computer, including
for conversations run over SSH. Bug-report titles follow the same choice for
the runtime named in the report.

When a conversation has no summary and its runtime is set to Disabled, its
history entry shows “Summary disabled for this runtime, enable it in Settings”.
A conversation that ends while Disabled is eligible for a summary only when you
open its card after choosing a summarizer for that runtime.

### Choosing and creating a profile

The round badge at the far right of the Overview's header, and of every
conversation's header after "End session", shows the first character of the
current profile's name in a colour that belongs to that name. Its tooltip and
accessible name are `<name> profile`. Its menu lists every profile in creation
order with its badge, checks the current one, disables an unavailable one with the
reason, and ends with "Create new profile...". Lunar opens the profile you last
selected, or the oldest one if nothing was selected yet, also after a restart.

Choosing a profile, or creating one from that form, switches the window to that
board. Creating asks for a unique name of 1 to 64 characters, with no line breaks
or control characters; a profile name differs from another ignoring case and
Unicode form. The new profile starts empty and is not copied from the current one.
A switch saves your unsent text and "New conversation" choices first. If a save
fails, a dialog, folder chooser or runtime sign-in is open, or the profile is
unavailable or busy, the window stays on the current profile and says why. A
switch never quits the app.

### Settings > Profiles

Settings has a Profiles section and a rail link to it in the Mac app only; a browser
has neither and shows no profile button. The section lists every profile with its
badge and marks the current one as Current. Each row offers Switch, Export to
folder… and Delete, and the section offers Create new profile... and Import from
folder…. Both open a form below the existing profiles. Switch, Export to folder…
and Delete are disabled while that form is open. An unavailable profile is listed
with why it cannot be opened, exported or deleted now. The list follows profiles
starting and stopping while it is open.

A profile with agents that have not ended, idle ones included, cannot be exported
or deleted: those buttons are off with the reason until you switch to it and end
its sessions. Delete is also off for the current profile and for the last profile
that remains. The app checks these rules again when an operation is confirmed.

### Add folder is not a board

Settings > Targets > "Add folder…", and the same item at the end of the folder menu
in "New conversation", registers a folder that agents may work in, such as a
repository. Lunar never writes the board there, never creates, moves or deletes the
folder, and × only forgets it. It does not change which profile is open and does not
create or copy a profile. Folders are set per profile; several profiles may
register the same repository, and removing it in one leaves it in the others.

Import from folder… in Settings > Profiles is different: it copies a stopped Lunar
board into a new profile. To make a repository available to a profile's agents, use
Add folder; to move a board, use Import or Export.

## Agents and the tools they need

Lunar does not include tmux or any agent. Install them yourself:

- `tmux` 3.2 or newer, for every agent run (3.8 or newer is better for Codex)
- one or more agent command line tools: Claude Code (`claude`), Codex (`codex`) or
  OpenCode 2.5.1 or newer (`opencode`)

Settings > Runtimes lists each agent with its state: "Not installed", "Update
required", "Signed out", "Ready" or a failed check. "Install" opens the tool's own
install instructions. "Sign in" shows "Open sign-in", which opens the tool's sign-in
page in your default browser; finish there and come back, and Lunar checks again.
The agents use their own sign-ins and settings, the same as in a terminal. These
are shared by every profile, not kept per profile.

### Moving to OpenCode 2

OpenCode 2 replaces OpenCode 1. Run `opencode upgrade --major` in a terminal,
then choose **Check again** in Settings. If your version lacks that flag,
remove OpenCode 1 with its installer or package manager, then run
`curl -fsSL https://opencode.ai/v2/install | bash`. End any live OpenCode 1
run and start a new run. Completed transcripts remain available.

### When a tool shows as not installed

When Lunar opens from Finder or the Dock, it runs your shell once as an interactive
login shell to read its `PATH`. Lunar supports `zsh`, `bash` and `fish` when `SHELL`
names an absolute path to one of them. If `SHELL` is empty or unset, Lunar uses
`/bin/zsh`. Lunar falls back to its inherited `PATH` if the shell is unsupported,
the lookup fails or it takes more than five seconds. When `TERM` is set and
nonempty, Lunar uses the terminal's inherited `PATH` directly.

Lunar searches these directories, keeping the first occurrence of each.

1. the directories in `LUNAR_TOOL_PATH`
2. the login shell's `PATH`, when available
3. the `PATH` Lunar was started with
4. `~/.local/bin`, `~/.opencode/bin`, `~/.bun/bin`, `/opt/homebrew/bin` and
   `/usr/local/bin`
5. `/usr/bin`, `/bin`, `/usr/sbin` and `/sbin`

Lunar inserts missing install directories before the first system directory in
the combined `PATH`. Shell startup files can check for
`LUNAR_RESOLVING_ENVIRONMENT=1` to skip slow work while still setting `PATH`.

If a tool or its interpreter is outside the search path, link it into
`~/.local/bin` or set `LUNAR_TOOL_PATH` to include its directory.

```sh
command -v codex                       # in a terminal: where the tool is
launchctl setenv LUNAR_TOOL_PATH "/path/to/node/bin"
```

`LUNAR_TOOL_PATH` takes absolute directories separated by `:`, without `~`. A
value set with `launchctl setenv` lasts until you log out. After changing `PATH`
or `LUNAR_TOOL_PATH`, quit and reopen Lunar. If you install a tool in a directory
already on the search path, choose "Check again" in Settings > Runtimes.

Lunar imports only `PATH` from the shell. For other variables from your startup
files, such as `CLAUDE_CONFIG_DIR` or `CODEX_HOME`, use `launchctl setenv` and
reopen Lunar to apply them to every profile.

When tmux is missing, starting an agent says so in "New conversation".

## Start your first conversation

Install and sign in to [the agent tools](#agents-and-the-tools-they-need) on
the machine where your agents will run. For a remote Linux machine, see
[how to prepare the Linux account](SSH_GUIDE.md#prepare-the-linux-account).

1. Add a project with the **+** in the Project column header.
2. In **Settings > Targets**, choose **Add folder…** and select the folder where
   the agent should work.
3. Choose **New card**, then open the card and select **Start conversation**
   (or **Refine** for a Draft card).
4. Pick the folder and agent, choose a model and effort, and send your prompt.

## Links, files and the editor

The window shows only Lunar's own page. Links to web sites and mail addresses, and
the sign-in pages of agents, open in your default browser or mail app.

A link to a local file in a conversation or a card opens it on the Mac if the file
is in a registered folder or in the conversation's folder. For a file outside those
folders, Lunar shows a warning. Choose **Open anyway** to open that file once.
The next click on the link shows the warning again.

Markdown, plain text, CSV, PDF and images open in their default app. Other text
files and scripts open in your default text editor. Use Finder's "Open With" to
set the editor for that kind of file. Lunar has no editor setting of its own and
never runs a script. Anything else is shown in Finder. A line number in the link is
ignored.

Remote conversation links open **Remote file**. **Download** saves a copy in
the Mac’s Downloads folder, with a number added if the filename is already
taken. Once the copy is saved, **Download** becomes **Open**. You can use
**Open** to open the saved copy until you close the dialog. The limit is
1 GiB per file. The dialog shows the resolved path and warns
when the file is outside the remote machine’s registered folders. You can
download such files, while text previews are confined to registered folders.

## Notifications

Settings > Notifications has two switches for the profile shown, both off at first:
"Notify me when an agent needs input" and "Notify me when an agent finishes".
They are kept per profile, so the switches change when you switch profiles. The macOS permission is
one for the whole app: the first switch you turn on makes macOS ask for it. If you
refuse, the section says so, and System Settings > Notifications can allow Lunar
later. Lunar never asks for the permission on its own, only from your click here.

Lunar sends a notification only while you are not looking at the window, also while
the window is closed. Notifications are watched for every profile while the app
runs, whichever is shown: only the profile shown and in front of you is quiet. An
agent in another profile notifies even while you use Lunar, and while the window is
hidden every profile with a switch on notifies. A banner's subtitle names the
profile whose agent it is.

Clicking a notification switches the window to that profile (saving unsent text
first), then opens that card and conversation. If the profile was deleted or cannot
be opened, nothing opens and the app may say why; it never shows a matching card
from another profile. There is only one window, and a later notification for the
same run of a profile replaces the earlier one.

## Closing the window and quitting

- **Close the window** (⌘W or the red button): the window is only hidden. Lunar
  keeps running for every profile: it delivers queued messages, sends notifications
  and summarizes runs, and supervises the agents of profiles that are not shown.
  Click the Dock icon, or open the app again, to bring the window back.
- **Quit** (⌘Q): Lunar stops after saving what you typed. If something could not be
  saved, it says so first and lets you cancel.

Agents run in tmux, not inside Lunar, so they go on after Quit. While Lunar is not
running, nobody supervises them for any profile: queued messages and answers wait,
no notifications or summaries come, and a run that ends is recorded only when Lunar
starts again. The next start finds the running agents of every profile and picks
them up.

Each profile has its own tmux server, with a socket under `/tmp/lunar-<uid>/`
derived from the profile's folder path. Restarting the Mac ends those agents.
When Lunar confirms that a local agent has exited unexpectedly, its conversation
stays under **Agents** as **Interrupted**. Select it to read the transcript and
see any undelivered text.

Choose **Resume** to continue with the same agent, model, effort and folder. If
the original session is unavailable, Lunar uses the saved transcript and says so
in the conversation. It waits for you to type the next message. Choose **End**
or **End Session** to remove the interrupted entry and return to Overview. You
can still read the transcript from the card's history.

Opening the app again while it is running brings its window back.

## Import a stopped Lunar board

Use Settings > Profiles > Import from folder… to copy a stopped board made by the
`lunar` command, or an earlier export, into a new named profile. The copy is
independent: it registers no linked folder, and changes to one never reach the
other. It works only from a stopped board with no live agents.

1. In the Lunar that owns the source board, end every agent session. Open each live
   conversation and choose "End session". Lunar returns to Overview once the
   session has ended. An agent that has not ended counts as
   live even when it is only idle, and a disconnected or uncertain run also refuses
   the import. Then stop that Lunar:

   ```sh
   # The command line keeps its data in -data, else LUNAR_DATA, else the current directory.
   cd ~/my-board && /path/to/lunar/tools/build.sh --launch
   # or
   lunar -data /Users/you/my-board
   ```

   Press Ctrl-C in its terminal after the sessions have ended.
2. In Lunar.app, open Settings > Profiles and choose "Import from folder…".
3. Enter a name in the "Name" field and choose "Choose folder…". In the Mac
   panel, choose the board folder itself: the directory that holds `board/`,
   `runs/` and `.bdd/`, such as the `-data` path, the directory you launched
   `tools/build.sh --launch` in, or an exported folder.
4. Review the folder. Lunar shows "New profile", "Folder", "Permission mode",
   "Contents" and whether "Unsent text and choices" are included. Import only a
   folder you trust: its saved folder paths and permission mode apply to the new
   profile, so if it is set to YOLO, agents there run without asking for
   permission. The new profile's agents use the same macOS permissions and
   accounts as every other profile. Choose "Import" to make the independent copy
   and open the new profile in the same window, or "Back" to change the name or
   choose another folder.

Choosing "Cancel", pressing Escape, closing Settings or cancelling the Mac panel
before the copy starts changes nothing. Once "Import" starts the copy, Settings
cannot be dismissed; if the request ends before the board is published, Lunar
removes the partial copy. A refused or failed copy creates no profile, leaves the
current board and the source as they were, and explains why in the panel. If the
copy succeeds but the new profile cannot be opened, it stays in the list and the
message says it was imported but could not be opened.

The folder choice is held by the app for two minutes and for one confirmation. If
the folder changes between the review and "Import", the app refuses it as changed
and you choose it again. Common refusals are:

- The folder is still in use by `lunar` or another app: stop that Lunar first.
- Some sessions have not ended, including idle ones: end them in the Lunar that
  owns the folder, then choose it again.
- The folder is not a Lunar board, is incomplete, damaged, from an unsupported
  version, or holds links or unusual entries where Lunar keeps data. Ordinary
  repositories, bdd-only folders and Orcha workspaces are refused.
- The folder is an app profile, the app's profiles folder, or contains or lies
  inside one: choose a separate folder. Export is the way to copy an app profile.
- Another folder panel or another import is already open or running, the name is
  taken, or the disk is full. Close or finish the other panel and try again, or
  choose another name or destination.

### What a copy holds

A copy holds the board's cards, conversations and transcripts, settings, saved
folder paths and any unsent text stored with the board (in an app profile, its
desktop state). It can include private prompts, drafts and absolute paths. It does
not hold repositories or other working folders, provider sign-ins or credentials,
or any running agent session. The source stays where it is. Treat both an imported
profile and an exported folder as private to your account.

Folder references are absolute paths. The copy keeps saved folder paths and the
working directory recorded for each ended conversation, and may relocate a
registered folder that was inside the source folder into the new copy. No
repository is copied: a registered folder that does not exist at that path on the
Mac shows as missing in Settings > Targets, and "New conversation" offers only
available folders. Add the folder again if the repository is at another path. A
moved or renamed repository must be added again, and a profile cannot be used as a
way to move a workspace between paths.

For a board served by `lunar` in a browser, what the browser keeps, such as unsent
text, "New conversation" choices, collapsed project lanes, notification switches
and conversation drafts, stays in that browser for that address. A copied board
gets a new instance identity. Lunar.app copies the profile's `desktop/db.sqlite`,
which contains unsent cards, prompts and bug reports, "New conversation" choices,
collapsed project lanes and notification switches. Message and decision drafts
held in WebKit storage are excluded from the copy.

## Export a profile to a folder for the lunar command

Settings > Profiles > "Export to folder…" copies any idle profile, including the
current one, into a new folder that `lunar -data` can serve and Import can take. It
is independent and does not change the profile.

1. Make sure every agent session in the profile has ended. The current profile's
   row says "End all agents before exporting" while it has live agents. Open
   each live conversation and choose "End session". Idle agents count as live.
   You can export another profile from its row while it is idle. To end its
   sessions, switch to it first.
2. Choose "Export to folder…" on its row.
3. Choose "Choose destination folder…" and pick the parent folder in the Mac panel.
   Lunar proposes a new child named `Lunar export - <name>` (characters other than
   letters, digits, spaces and `.-_()` become `-`; ` 2`, ` 3` and so on are added
   if that name is taken) and shows the exact path. Read the warning at this
   step. The copy can include private prompts, conversations, drafts, settings and
   absolute folder paths. Repositories, provider sign-ins and running sessions do
   not transfer. The source stays where it is. For the current profile Lunar stores
   your unsent text and "New conversation" choices before copying. If it cannot,
   it says so and exports only after you fix that. Choose "Export" to confirm;
   nothing is overwritten or merged. "Cancel", Escape or closing Settings before
   the copy starts changes nothing. While the copy runs Settings cannot be dismissed
   and the copy cannot be cancelled from the window; ending the request before
   publication removes the partial copy.
4. When it finishes, "Exported to:" shows the exact folder made. It holds
   `board/db.sqlite`, `runs/db.sqlite`, `.bdd/bdd.sqlite` and, when the profile had
   one, `desktop/db.sqlite` directly in it, with no archive or extra level, and is
   private to your user account. No profile or folder is registered and the current
   selection is unchanged.

Serve the exported folder with the command line, for example:

```sh
lunar -data "/Users/you/exports/Lunar export - Work"
# or, from the exported directory itself:
cd "/Users/you/exports/Lunar export - Work"
/path/to/lunar/tools/build.sh --launch
```

The path given to `-data` must be absolute and contain no `?`. The CLI serves only
this one directory; it cannot serve two folders at once and has no profiles. The
copy's ended runs are kept for their history, with no tmux identity or live
sessions. Its changes never reach the original profile, and changes there never
reach the copy: there is no linked folder, merge or cloud sync. Both can run at the
same time as separate folders, one in the app and one in a command line.

Refusals and failures say what happened. A profile with agents that have not ended
is refused with "End them, then export again"; choose another destination if a
folder of that name appeared; a destination Lunar cannot write, an app profile or
folder inside one, a changed source, or a full disk is refused without leaving a
folder behind. Where the selection is still held, "Try again" repeats the copy on
the same destination; otherwise choose the destination again.

## Boards from the lunar command

The [`lunar` command](CLI_GUIDE.md) serves one board to a browser. It
has no profiles, profile button or Profiles settings, and keeps ignoring the app's
catalog. A board it used stays where it is. The app does not read, move or change
it or show it automatically; you can copy a stopped one with
[Import from folder…](#import-a-stopped-lunar-board). The app ignores `-data`,
`LUNAR_DATA` and its current directory.

### Find your board

A board is a directory that holds `.bdd/bdd.sqlite` and `board/db.sqlite`.
See [CLI flags and data](CLI_GUIDE.md#flags-and-data) to find the directory
your command used.

### Keep using it

Start it the way you did before, for example:

```sh
cd ~/my-board && /path/to/lunar/tools/build.sh --launch
# or
lunar -data /Users/you/my-board
```

Spell the path the same way as before. tmux finds the board's running agents by
that exact path, so a different path to the same directory, such as one through a
symbolic link, does not find them. The same is true of an exported folder and of
app profiles: do not move or rename one while agents run on it.

The command and the app can run at the same time on different boards, such as an
app profile and an exported copy. One board directory is used by either the app or
`lunar` commands, never both at once: whichever starts second says so and exits.
An imported profile is a new copy in the app's own catalog, not the source folder.

What the browser keeps, such as unsent text, the choices in "New conversation", the
notification switches and conversation drafts, stays in that browser for that
address, such as `http://127.0.0.1:7420/`. The app does not see it, another port
starts without it, and an import or export does not copy it.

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
has the board open, and nothing was copied. For the app's profiles, back up the
whole `Lunar` directory, catalog and all profiles, as
[Back up the data](MACOS_RELEASE.md#back-up-the-data) says instead.

Do not:

- copy single database files, or any of the board while Lunar runs: recent changes
  can be in a `-wal` file beside a database
- move or rename a board while agents run on it: its tmux server is derived from
  the old path, so Lunar may no longer recover those agents, and new ones start on
  another server
- open a copy of a board with Lunar while agents of the original are running: the
  copy's runs name the original's tmux server
- copy a board into the app's profile, or over any other board: use Import and
  Export to make independent profiles and folders

To go back to a backup, end the agent sessions and stop Lunar. Then move the
current board aside under a new name and put the backup in its place, at the same
path. Delete neither, and do not combine them:

```sh
board=~/.lunar
newer="$HOME/Lunar board newer $(date +%Y-%m-%d-%H%M%S)"
lsof -t -- "$board"/profile.lock "$board"/.bdd/bdd.sqlite "$board"/board/db.sqlite \
  "$board"/runs/db.sqlite 2>/dev/null || { mv "$board" "$newer" && ditto "<backup>" "$board"; }
```

## Delete a profile

Settings > Profiles can delete any inactive profile that has no live agents,
Default included. Lunar refuses to delete the current profile, a profile whose
access is unavailable, a profile with an agent that has not ended (idle ones
included), or the last remaining profile. End every agent session in the profile
you want to delete. If it is the current profile, switch to another profile first.
Then choose Delete on its row.

Choose Delete on the row. Lunar checks first and says why if the profile cannot be
deleted now. The confirmation names that exact profile and says its cards,
conversations, settings and unsent text are permanently deleted from this Mac and
cannot be undone. It also says what survives: folders outside Lunar that its agents
worked in, the folder it was imported from, and exported copies. Other profiles and
your backups survive too.

"Cancel" has the focus and is the safe choice. Escape or "Cancel" closes the
question without deleting; while a panel is open, an outside click does not dismiss
Settings, and changing the selection, closing Settings or an expired confirmation
cancels. Pressing Enter in a name field never confirms a deletion. Only pressing
`Delete “<name>”` deletes, and Lunar checks the profile again at that moment. If it
changed or a session started meanwhile, it refuses and says nothing was deleted. A
partly successful deletion is reported as uncertain and the list is refreshed: it
may already be gone.

Deleting Default is allowed like any other profile once it is not current and
another profile is available; Default is not recreated on the next launch. A name
used again gets a new profile with a new ID. Deletion removes the profile's own
directory (cards, conversations, settings, registered folder list, unsent text
and notification switches) and its notifications, and never touches the external
folders agents worked in, an import's source folder or exported copies. If some
files of the profile could not be removed, Lunar says so and tries again at its
next start.

Deletion is refused while a working folder registered on any profile is the
profile's folder or lies inside it, also through a link: it would be deleted with
the profile. Remove it from Folders in the profile that registered it first. The
folder itself is left untouched.

## Tested with

The app is built for Apple silicon (arm64) only, with macOS 13.0 as its deployment
target. It has been run only on macOS 27.2 with Apple silicon, so older versions are
untested. There is no Intel build. The `lunar` command also builds on Linux, where
opening files and the folder chooser, which use macOS, do not work.

## More

- [MACOS_APP.md](MACOS_APP.md): building the app and its variants
- [DEVELOPMENT.md](DEVELOPMENT.md): `make dev-web` and `make dev-mac`, on boards and
  profiles of their own
- [MACOS_RELEASE.md](MACOS_RELEASE.md): a signed release, replacing the app and
  going back to an older one
- [qa/desktop/README.md](../qa/desktop/README.md) and
  [qa/smoke/README.md](../qa/smoke/README.md): the checks of the app and of the page
