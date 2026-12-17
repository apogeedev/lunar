# lunar

Lunar is a local board of cards, with coding agents that work on them in tmux. It
runs on your machine in one of two ways:

- **Lunar.app**, a Mac app with a window of its own and exactly one board
- **the `lunar` command**, which serves a board to your browser, on macOS or Linux

## Lunar.app

On a Mac with Apple silicon, Go and the Xcode command line tools, build the app in a
clone of this repository and open it:

```sh
make app
open bin/Lunar.app
```

It opens its single default board, kept in
`~/Library/Application Support/Lunar/profiles/default`. There is no board chooser,
and "Add folder…" registers a folder for agents to work in, not a board. Boards you
used with the `lunar` command stay where they are and keep working with it; the app
does not import or show them. Agent tools and tmux are not included.

[docs/MAC_GUIDE.md](docs/MAC_GUIDE.md) is the guide to the app: where the board is,
the tools it needs and how it finds them, sign-in, notifications, closing versus
quitting, and how to find, keep using and back up a board from the `lunar` command.
The app here is one you build yourself;
[docs/MACOS_RELEASE.md](docs/MACOS_RELEASE.md) describes how to make a signed one.

## The board

The Overview shows the stored board, with the Unassigned lane first. A project is
a swimlane of the cards labelled `project:<slug>`. The + in the Project column
header adds one: type a name and press Enter, or Esc to cancel. The × on a
project's lane takes the project and its cards off the board at once, without
changing any card. Adding the same name again, in any letter case, brings them
back. A card whose project label matches no project is in Unassigned until a
project with that slug is added.

To reorder projects, drag the ≡ handle left of a project's name up or down and
release it where the line shows; Esc or a release elsewhere changes nothing.
With the handle focused, ↑ and ↓ move the project one place. Unassigned stays
first, and a new project goes last. The order is stored, so it is the same after
a reload or a restart.

Click a lane's header to collapse or expand it. The header shows how many cards
the lane has, and how many of its agents are working or need input.

A project shows up to 5 cards of each column. A column with more also shows the
top of the next card, fading out at the bottom edge, and scrolls on its own; the
fade goes once you reach the end. Done lists the most recently updated card
first, and the other columns the oldest first. Done starts with the latest 10
cards of a project and adds 10 more each time you scroll near the end, while
every count covers all of its cards. A reload starts again with 10.

Add a card with "New card" in a Draft cell. The prompt is stored as written
and its first 72 characters make the title. The browser keeps unsent text for
each project until you create the card or choose "cancel". Select a card to open
its details, with its description and notes shown as Markdown.
The archive icon on a Done card takes it off the board and keeps its stored
record.
Drag a card to any column of any lane.

Esc, × or a click outside closes any modal. An outside click is ignored while
something is being created, started or ended, and while Settings shows its
sign-in panel.

Changes made outside the page, for example with `bdd`, appear without a reload:
a visible board reads again every 5 seconds, and at once when you return to its
tab or window. It waits while you drag a card or a project, have a dialog open
or are adding a project, and catches up within 5 seconds afterwards.

A card without a live agent offers "Refine" (Draft) or "Start conversation" in
its details, and one with a live agent offers "Jump to conversation". The first
two open the "New conversation" modal. Choose a repository there, or add one with
"Add folder…", the last item of that menu. Below the prompt are the runtime, its
model and its effort; a runtime that isn't ready is listed with the
reason. Enter sends and Shift+Enter adds a line.

The browser remembers each selection as you make it, with a model and effort for
every runtime, and keeps an unsent prompt for each card until it is delivered.
Changing the model keeps the effort if the new model supports it. The shield
shows the permission mode, plain for Auto and amber with an exclamation mark for
YOLO; it is changed in Settings. Starting, ending or trusting a folder never moves
the card.

The bug icon at the bottom of the left bar, "Report bug", reports a problem with
Lunar itself, from the board or a conversation. Describe it and choose a runtime,
model and effort: Lunar makes a Draft card in Unassigned and starts an agent on
it in Lunar's data folder. The agent is told to investigate only, without changing
anything, and to write a report for Lunar's maintainers both in the conversation
and on the card, under "## Bug report". Lunar sends that report nowhere. The
card's title starts with "[debug]". To generate the rest of it, your description
is sent to OpenAI through your Codex account, whichever agent you choose; without
a signed-in Codex the card keeps its first words there. The browser keeps an
unsent report, also when you close the dialog or reload the page, until it has a
card.

Settings > Folders registers the directories agents may work in. "Add folder…"
opens the macOS folder chooser; any existing, readable directory is accepted,
Git or not, and its × only forgets it. Lunar never creates, clones, changes
or deletes one. Settings > Runtimes sets the global permission mode, Auto (the
default) or YOLO, for sessions started afterwards.

Settings > Notifications turns on browser notifications, for when an agent needs
your input and for when one finishes its turn. They show only while Lunar is open
in the background, and clicking one opens the conversation. Both are off until
you turn them on, in each browser. The Mac app uses macOS notifications instead, as
[described below](#mac-app).

## The lunar command

The `lunar` command serves the board to a browser. It works as before the Mac app,
and its boards are separate from the app's.

### Install

Requirements: Go 1.26.5 or newer, and `tmux` 3.2 or newer for agent runs. The
first build downloads Go modules. `make` is needed only for the tests.

Clone the repository and build `bin/lunar` in the checkout:

```sh
git clone https://github.com/apogeedev/lunar
cd lunar
tools/build.sh
```

Or, in the checkout, install the `lunar` command into Go's bin directory
(`go env GOBIN`, or `bin` under `go env GOPATH` if that is empty):

```sh
go install ./cmd/lunar
```

Run directly, without `-data` or `LUNAR_DATA`, `bin/lunar` and an installed `lunar`
use `~/.lunar` as their data root.

### Build and run

On tmux 3.2–3.7, Codex input uses a styled-screen recheck before writing.
A redraw between that recheck and the final row guard can change styling
without being detected. tmux 3.8 or newer closes that gap with its pane output
generation check.

Change to the directory that should hold your cards, then build and run Lunar
with the script in this checkout:

```sh
mkdir -p ~/my-board && cd ~/my-board
/path/to/lunar/tools/build.sh --launch
```

Everything after `--launch` goes to Lunar, for example `-addr 127.0.0.1:0`.
Without `--launch` the script only builds `bin/lunar` in the checkout.

When the server is ready it prints `Lunar Overview` followed by the URL, by
default `http://127.0.0.1:7420/`. Open that URL in a browser. Press Ctrl-C to
stop, and run the same command from the same directory to restart.

The web page is embedded in `bin/lunar`, so the executable can be copied or
started from any directory. It listens on loopback only,
answers only requests addressed to a loopback host, and refuses cross-origin
writes.

| Flag | Default | Purpose |
| --- | --- | --- |
| `-addr` | `127.0.0.1:7420` | Loopback IP and port; port `0` picks a free one |
| `-data` | `$LUNAR_DATA`, else the current directory with `tools/build.sh --launch`, or `~/.lunar` when `bin/lunar` is run directly | Data root, as an absolute path without `?` |

### Local data

Lunar creates its product data directly in the data root on startup:

- `.bdd/bdd.sqlite` holds the cards, as a [bdd](https://github.com/apogeedev/bdd)
  workspace
- `board/db.sqlite` holds the project catalog, registered folders and permission
  mode
- `runs/db.sqlite` holds agent runs, their events and the messages waiting to be
  delivered to them

`tools/build.sh --launch` uses the current directory as the data root unless
`-data` or a non-empty `LUNAR_DATA` names another. It refuses, before building
or writing anything, when the current directory is:

- this checkout or a folder inside it
- a bdd workspace Lunar did not create (`.bdd/bdd.sqlite` without
  `board/db.sqlite`), where an Orcha daemon could dispatch Lunar's cards

Change to another directory or pass `-data`. Naming a data root with `-data` or
`LUNAR_DATA` skips both checks.

Each live run is a tmux session on a server of its own for the data root, with
its socket under `/tmp/lunar-<uid>/`. Stopping Lunar leaves these sessions
running, and the next start picks them up.
A new run takes `PATH`, `HOME`, `CLAUDE_CONFIG_DIR`, `CODEX_HOME`,
`XDG_CONFIG_HOME` and `XDG_DATA_HOME` from the Lunar that starts it, even when
that tmux server was started by an earlier one with other values.
The left bar lists the live runs under Agents, newest first; selecting one opens
its conversation. Pointing at or focusing an agent rings its card, and a card
highlights its agent. The bottom of the bar shows the running build as
`v<version> (<commit>)`. After a run ends, its transcript stays readable at
`#conversation=<card id>`, which shows the card's live run or else its latest.
A card's details list all of its conversations, the live one first and then the
ended ones, newest first. Each has a link to exactly that run,
`#conversation=<card id>&run=<run id>`; browser Back returns to the card and the
entry. A continued run shows the history it inherited above its own, read-only.
Earlier messages of a long conversation load as you scroll up.
Lunar keeps a summary of one to three lines for each run, made in the background
by the newest Codex Luna model your account offers, at medium effort. These are
real model calls on your Codex account, and they send the run's transcript,
shortened if long, to OpenAI whichever agent it was. A live run is summarized
every 30 minutes if more than 200 characters were added, and every run once more
when it ends. Runs from before this feature follow once you open a card: that
card's first, then one every 30 minutes. Without a signed-in Codex, or with one
set to another model provider, there are no new summaries and everything else
works as usual.
A conversation's header names the card, runtime, model, effort and folder, with a
warning shield if the run skips approval prompts (YOLO); the card ID opens the
card's details. A tool call is one row. Several in a row form a closed group that
counts those that succeeded and failed, and shows the one running, or else the
last. Open a call for its diff or output.
On macOS, clicking a link to a local file in an agent's message or plan, or in a
card's description or notes, opens the file. In a conversation, the link's path
may be absolute, as in `[README.md](/path/to/README.md:12)`, or relative to the
conversation's folder, as in `[README.md](docs/README.md)`; in card details it
must be absolute. Lunar opens only files in the conversation's own folder and in
the folders registered in Settings; in card details, only the latter count.
Markdown, plain text, CSV, PDF and image files open in their default app, and
other text files, scripts included, in your text editor. Anything else, such as an
app or a folder, is only shown in Finder. A line number in the link is not used:
the file opens at its start.
In a live conversation you can send a follow-up, which joins the conversation at
once, or queue one while the agent is busy: it waits above the message box, and
Lunar delivers it once the agent is idle, even with the browser closed.
Escape takes a queued message back, then stops the turn. End session stops that
run's process only. An unsent draft stays with its browser tab.
A conversation shows controls for what a live run is waiting on: a question
form, a tool permission, a selection or a plan decision, with only the choices
that runtime offers. An answer counts once the runtime records it; until then it
reads as sent or unconfirmed, and Lunar does not send it twice.
If a runtime stops at a screen Lunar has no control for, or takes long to start,
the conversation says so and how to open its terminal. One that fails to start
leaves what it printed in the transcript. Either way your prompt stays in the
card's launcher until the runtime has received it.
Lunar refuses a message that Claude Code would change on the way to the model,
keeping the text and saying why: one with tabs, a leading `!`, a final line break
or backslash, `pasted_content` tags or most invisible characters, and a short one
with a final space or decomposed accents. It also refuses what
would make Claude Code quit, such as `exit`, `:q` or `/quit`; use End session.
Short messages that start like a slash command, such as `/clear`, `/my-skill` or
`/tmp is full`, are refused too: start with a word, as in "Use the my-skill skill".
A card stays held while its agent process is still running, even without its
tmux pane. Ending the run stops the process, forcibly if it must.

OpenCode runs as a private `opencode serve` on a loopback port in that session,
with your own configuration; Lunar changes none of it. In Auto mode its
permission rules ask as usual. In YOLO mode Lunar approves, once each, whatever
those rules ask about while Lunar is running; what they deny stays denied.
When a session ends, Lunar reads its last messages with `opencode export`; if that
keeps failing, the transcript says so.

### Claude Code runs

Claude Code runs start in the chosen folder under a session of their own, in
Auto (`--permission-mode acceptEdits`) or YOLO
(`--dangerously-skip-permissions`). Lunar registers hooks for that launch only
and never writes your Claude Code settings; it keeps what they report under
`runs/claude/` until the run ends.

Lunar reads and answers the dialogs of Claude Code 2.1.337, 2.1.339, 2.1.340 and 2.1.346: folder trust,
questions, tool permissions and plan review. It types nothing into a screen it
does not recognize. Before using YOLO the first time, run
`claude --dangerously-skip-permissions` once in a terminal and accept its
warning, which Lunar leaves to you. Claude Code 2.1.337 offers no custom answer
to a question that shows previews; 2.1.339 rejects preview fields before opening
a question form. Answer a permission in the terminal when its
dialog is too tall for the pane, or could be for more than one tool call, or
wraps a long command or path, or the command holds tabs or lines ending in
space.

For an isolated run, name another data root:

```sh
tools/build.sh --launch -data /tmp/lunar-demo -addr 127.0.0.1:0
# or
LUNAR_DATA=/tmp/lunar-demo tools/build.sh --launch -addr 127.0.0.1:0
```

One data root is used either by any number of `lunar` commands or by the Mac app,
never by both. Whichever starts second says so and exits. The file
`profile.lock` in the data root is for this. `lunar` builds from before the Mac app
ignore it, and also show version 1.0.0 or older, so do not point one at the app's
board.

## Mac app

[Lunar.app](#lunarapp) runs a board in a window of its own, without a port or a
browser; [docs/MAC_GUIDE.md](docs/MAC_GUIDE.md) is its user guide. `make app` builds
`bin/Lunar.app`, which needs nothing from the checkout and can be moved anywhere on
that Mac. It is not signed for other Macs. [docs/MACOS_APP.md](docs/MACOS_APP.md) has
the requirements and the development and test variants, and
[docs/MACOS_RELEASE.md](docs/MACOS_RELEASE.md) how to make a signed one.

It takes no flags. The Go build tags choose its data root, whatever `LUNAR_DATA`
and the current directory are:

| Tags | Data root |
| --- | --- |
| `desktop,production` | `~/Library/Application Support/Lunar/profiles/default` |
| `desktop` | `~/Library/Application Support/Lunar Dev/profiles/default`, with the web inspector. With `liveweb` too, the page comes from the checkout |
| `desktop,fixture`, with or without `production` | `$LUNAR_DESKTOP_ROOT`, with scripted agents for checks |

`LUNAR_DESKTOP_ROOT` must name an existing directory inside a temporary one that
only you can access, such as one made by `mktemp -d`. Otherwise the app does not
start. It holds what WebKit stores, too.

The window shows only Lunar's own page. Links to other sites, mail links and the
sign-in page of a runtime open in your default browser or mail app.

Closing the window (⌘W) only hides it. The page stays as it is, and Lunar goes on
delivering queued messages. The Dock icon brings the window back, and so does
starting the app again, which never opens a second one on the same data root.
Quit (⌘Q) ends Lunar, not the agents, which go on in tmux until the next start
picks them up. If something could not be saved, Lunar says so first and lets you
cancel. What the sections above say the browser keeps, the app keeps in
`desktop/db.sqlite` in its data root, and it is saved before the app quits: unsent
cards, prompts and bug reports, and the choices in "New conversation". Unsent
messages and answers in a conversation last until Quit, also while the window is
hidden. Settings is ⌘, and Back and Forward are ⌘[ and ⌘].

In the app, Settings > Notifications turns on macOS notifications instead of the
browser's, kept in the data root. The app sends them itself, so they also come
while its window is closed or hidden, but not while you are looking at it. macOS
asks for permission when you first turn one on; if it is refused, the section says
so, and System Settings > Notifications can allow it later. Clicking a notification
brings the window back with the conversation.

The app looks for tmux and agent tools in the usual install directories, as a
Finder-opened app does not get your shell's `PATH`. Others can be named in
`LUNAR_TOOL_PATH`, as [the guide](docs/MAC_GUIDE.md#when-a-tool-shows-as-not-installed)
and [internal/desktopenv](internal/desktopenv/desktopenv.go) describe.

For development: page code that must finish something before Quit registers it
with `beforeQuit` of [platform.js](cmd/lunar/desktop/platform.js), and Go code
with `Host.OnQuit`. `Host.Activate` shows the window. Both are described in
[internal/desktop](internal/desktop/host_darwin.go). What the app keeps for its page,
and the notification preferences for native code, are described in
[internal/desktopstate](internal/desktopstate/desktopstate.go). The notifications are
[internal/notify](internal/notify/notify.go), which `Host.Notifier` delivers.

## Developing and testing

The product data root is separate from the `.bdd` workspace used to develop this
repository.

To work on Lunar, `make dev-web` and `make dev-mac` run it on boards of their own and
show edits to the page after a reload; see [docs/DEVELOPMENT.md](docs/DEVELOPMENT.md).

Run the tests with `make test`, and the page's unit tests with `make webtest`.
`make smoke` checks the page in a browser and `node qa/desktop/run.mjs` the packaged
app in its own window; see [qa/smoke/README.md](qa/smoke/README.md) and
[qa/desktop/README.md](qa/desktop/README.md). `make integration` checks onboarding, and the
OpenCode adapter, against the installed CLIs; see [qa/smoke/README.md](qa/smoke/README.md).
`LUNAR_CLAUDE_E2E=1 go test ./internal/claude` also drives the installed `claude`
through a conversation, against a local stand-in for the model, in a disposable
profile and without using any quota.

## Development orchestration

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

## License

Lunar is available under the [MIT License](LICENSE).
