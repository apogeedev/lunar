# Run agents on SSH machines

Lunar.app and the browser UI served by `lunar` can run Claude Code, Codex and
OpenCode 2.5.1 or newer in an existing directory on a Linux machine. The board and synchronized
conversation history stay on the computer running Lunar. Each profile has its
own supervised relay and tmux namespace on each saved machine. Folders on that
machine share the namespace. With the browser CLI, the board's data directory
serves as the profile.

## Build Lunar with the relay

From a checkout, use `make app` and open `bin/Lunar.app` on an Apple silicon
Mac, or use `make build` (also `tools/build.sh`) for `bin/lunar` on macOS
or Linux. Run the CLI from your board directory and open the browser URL it
prints. The app bundles the relay in its resources and the script-built CLI
embeds it. Both carry release payloads for Linux x86-64 (amd64) and
AArch64 (arm64). Debian 12 and Ubuntu 24.04 are covered by the disposable
[SSH lab](../qa/ssh/README.md#architecture-coverage), with arm64 tested
natively and amd64 under emulation on Apple silicon.

A plain `go install ./cmd/lunar` works for local use. To add SSH support,
rebuild with the scripts above or run `tools/relay.sh` in the matching
checkout and set `LUNAR_RELAY_ASSETS` to the absolute bundle directory it
prints before starting `lunar`. Use `lunar -check-relay` (or
`bin/lunar -check-relay` for a script build) to verify the bundle without
opening a board. Lunar transfers the matching payload over SSH.

## Add a target

1. In **Settings > Targets > Remote machines**, choose **Add remote target…**.
   The folder picker in **New conversation** offers the same action.
2. In **SSH target**, enter a saved OpenSSH alias such as `lunar-lab-main` or
   a destination such as `dev@build.example.com`. The alias suggestions come from
   literal `Host` entries, including entries in files read through `Include`.
   Set ports, identity files and jump hosts in OpenSSH configuration.
3. In **Working directory**, enter an existing Linux directory such as
   `~/work/beta folder` or `/srv/app`. A plain path like `work/alpha` is
   relative to the remote account's home. Enter spaces directly. Lunar treats
   the field as a path, so shell variables and globs stay literal. The
   machine resolves links and checks access. `~otheruser` is unsupported.
4. Choose **Add** and verify the resolved destination. Review
   [what board trust allows](#board-trust-and-privacy) before granting it.
   When asked for relay permission and board trust, leave **Let agents use the
   board** on to enable launches, or turn it off to save the folder with
   launches blocked. Choose **Allow and add** to save. The dialog shows the
   saved directory and remote tool readiness. Choose **Done** to close it.

Saved machines start collapsed in Settings. Opening Settings shows cached
information. Use the machine's refresh icon to check the connection and tools.
Expand its row for diagnostics, runtime setup and **Add folder…**.
Existing relay permission covers automatic upgrades on connection and
reconnect. Lunar can switch compatible relays while conversations are running,
including when a fix changes the build but keeps the same version number.
Running agents keep the flags and environment they started with. During the
switch Lunar shows **Updating relay** and pauses new launches and conversation
controls. It keeps drafts and pending decisions, then catches up from the last
saved transcript position.

If another controller is attached, Lunar may defer the update. Use the
machine’s refresh button to check again. The first upgrade from a legacy
supervisor may require letting its conversations finish naturally and then
reconnecting. If that supervisor cannot hand over on request, it must also
have time to exit after becoming idle.

If Lunar restores the previous relay, existing work continues and **Retry relay
upgrade** checks again. **Relay recovery required** means Lunar could not
confirm which relay can safely serve the existing runs. Refresh to recheck
recovery and keep both installed builds and the relay stores in place.

## Prepare the Linux account

The machine needs tmux 3.2 or newer, a `ps` that reports process start time
(such as Debian and Ubuntu's `procps`), and at least one supported agent CLI.
Install and sign in on the SSH account that will run the agents. Local tools
and sign-ins are separate from remote ones.

On Debian or Ubuntu, an authorized administrator can install the system tools
with `sudo apt-get update` and `sudo apt-get install tmux procps`. If the
distribution's tmux is older than 3.2, use a supported package source or a newer
distribution. Lunar can propose a tmux package change when its SSH account
already has the required privileges. The relay never invokes `sudo`.

The remote tools panel in Settings and the Add remote target dialog offers
**Install** and **Sign in** as needed. A working remote runtime offers **Update**
when its version is older than the version on this computer. An equal or newer
remote version has no update button. If Lunar finishes checking this computer
without a version it can compare, the remote runtime offers **Check and update**.
Tools below Lunar's minimum always offer **Update**. tmux only offers **Update**
when it is below that minimum.

Both update buttons run the update directly when its plan changes only that
tool. Installs and updates that change other packages ask for confirmation.
Read the machine, package, scope and source before confirming. A finished
update or a plan that finds nothing newer shows **Up to date** until the
next readiness check.
Supported Debian and Ubuntu setups can use the user-scoped runtime
installers. For a manual plan, use the displayed commands or the runtime's
supported installer or package manager in your own SSH terminal. Refresh the
machine afterward.

| Runtime | Sign-in from Lunar | Manual sign-in on the machine |
| --- | --- | --- |
| Claude Code | Claude subscription or Anthropic Console, with browser authorization | `claude auth login --claudeai` or `claude auth login --console` |
| Codex | ChatGPT device code or OpenAI API key | `codex login --device-auth`, or the displayed terminal instructions for browser login |
| OpenCode | Provider choice and supported API key and OAuth flows | `opencode auth login`, or the displayed provider-specific command |

Lunar's SSH setup installs OpenCode 2.5.1 when OpenCode is missing. OpenCode 2
replaces OpenCode 1. To move an existing installation, SSH into the machine,
run `opencode upgrade --major`, then check readiness again in Lunar. If the
installed version lacks that flag, remove it with its installer or package manager
and run `curl -fsSL https://opencode.ai/v2/install | bash` on the machine.

For a provider that redirects to a loopback callback, use Lunar's displayed
terminal instructions, including the local port forward when shown. Lunar has
no built-in terminal. Sign-in saves credentials on the SSH account. If a sign-in
expires or the connection drops, start a fresh attempt and refresh readiness.

## Work and reconnect

Open **New conversation** with a saved SSH folder or choose one to check the
machine in the background. A remembered model and effort can be used while
Lunar checks. **Start** checks the connection, directory and agent selection
before starting the conversation. If the machine is disconnected or needs
attention, Lunar tries to reconnect first. If the launch is refused, Lunar
keeps the prompt and shows the reason. The conversation uses the profile's permission mode at launch and keeps
it for that session. A continuation uses the profile mode in effect when you
launch it.

Remote conversation file links open supported text in a read-only viewer within
the machine’s registered folders. In **Remote file**, choose **Download** to
save a copy in the Mac’s Downloads folder. Once the copy is saved, **Download**
becomes **Open**. You can use **Open** to open the local copy until you close
the dialog. Regular files up to 1 GiB can be
downloaded, including files outside the machine’s registered folders. The
dialog shows the resolved path and flags files outside those folders before
you save. Downloads keep the filename and add a number if it’s already taken.
Preview and download need the original target online. Older relays may need
an update to download.
Notifications include the machine and open the original conversation. On
reconnect Lunar reconciles missed events and shows at most one current relevant
notification per run.

Remote work may continue in tmux while Lunar is closed or SSH is down. While
Lunar runs, it normally retries a lost connection after 60 seconds and catches
up with the relay. You can read the synchronized transcript and queue a
follow-up locally. Replies to permission prompts, file reads and new launches
require a connection. **Resume** forks the original runtime session on its
original target. If that session is gone, **Change agent** can use synchronized
history to start another runtime on that same target while the relay still
knows the source run. Both require the original account, machine and directory.

**End session** asks the relay to stop the run. Acknowledgment can leave
**Stop pending** until the exit is confirmed. Lunar returns to Overview if you
are still on the conversation when the session ends or you choose **Yes** to
orphan it. If two attempts of up to 200 ms each get no acknowledgment because
the relay is unreachable, Lunar offers to orphan the session after about 400 ms.
**Yes** frees the local card and revokes
the run's board access. The remote process may still be running. **No** or
dismissal keeps the card occupied and the stop pending. Lunar retries against the
original identity, once a minute for a live pending stop. After orphaning, it
backs off from 60 seconds to 90, 135 and so on, up to 24 hours. The schedule
survives restarts, and reconnection to the original identity triggers a retry.

## Board trust and privacy

Grant board trust only to an SSH account you trust with the **whole profile
board**. An authorized run can use `bdd` to read and change other cards or
delete board data. Other programs running as the same Linux user can act through
an authorized run. The relay and tmux namespaces organize work by profile
within that account.

When the verified SSH identity is unchanged, **Add folder…**
reuses existing relay permission and leaves board trust as it was. If you saved
with relay permission alone, granting board trust later requires the
saved-machine authorization flow in the [setup API](SSH_SETUP_API.md#setups).

While offline, the agent can read the previously cached assigned card and
`bdd prime` context. It can queue `bdd note` on its assigned card for
delivery when its authorization still holds. Other board commands need the live
connection. Revoking board trust invalidates all runs started under that grant,
including their queued notes. A new grant applies to future runs. Forgetting the
machine or uninstalling its relay revokes both grants. To revoke board authority
alone while retaining relay consent, see the [setup API](SSH_SETUP_API.md#machines).

The remote account can access its own runtime data, relay records and cached
card context. Synchronized conversation history is readable locally offline and
may contain prompts, outputs, paths and secrets you or the agent included.

SSH conversations follow the **Summarization** setting for the runtime that
ran them. Lunar sends synced conversation content to the selected provider
using the CLI and signed-in account on this computer. If summarization is
disabled or that CLI is unavailable here, Lunar makes no summary.

## Remove a target safely

- **Forget…** next to a folder in its machine row removes the local association while
  leaving the directory, its history and any pending cleanup under the machine.
- **Uninstall Lunar relay…** in the machine's actions menu requires the original,
  verified SSH machine and account. End live work and let pending cleanup finish
  first. Lunar refuses when it sees active or unsettled work or cannot verify
  safe removal. If cleanup is interrupted, retry Uninstall on the original
  machine. It removes only this profile's relay state and namespace. Saved
  folders, local history, other profiles, shared relay binaries, repositories,
  tools and account credentials stay in place.
- **Forget machine…** removes local associations and grants without contacting
  the machine. If you want to remove its remote relay state, uninstall first.
  If orphan cleanup is pending, a separate **Abandon cleanup and forget
  machine** confirmation ends retries. A process may still be running.

Profile exports can include ended remote transcripts and saved target metadata.
Live or disconnected runs, including those with an unconfirmed stop, block
export until resolved. Explicitly orphaned runs are ended locally and can be
exported. A copy gets fresh identities and carries no SSH grants or
credentials, remote control state, or pending operations. Authorize imported
targets again before use. Export and import
leave source cleanup running and make no SSH connection. Deleting a profile with
pending orphan cleanup requires an explicit opt-in to abandon it. To sign out
of an external provider or revoke access, use the runtime on that account or the
provider's own account controls.

## Troubleshooting

Commands below use the example alias `lunar-lab-main`. Substitute your own
destination. Run the SSH diagnostics from the computer that runs Lunar.

| Symptom | What to check |
| --- | --- |
| Unknown host key | Get the expected fingerprint from the administrator over a trusted channel. In your terminal, compare the fingerprint shown by `ssh lunar-lab-main` before accepting it, or ask the administrator for a verified known-hosts entry. Then retry Lunar. [OpenSSH host authentication](https://man.openbsd.org/ssh#VERIFYING_HOST_KEYS) |
| Changed host key | Stop and verify the change with the administrator. After confirming a legitimate rotation, update the precise entry OpenSSH identifies in the applicable known-hosts file and verify the replacement before retrying. If the account, route or machine identity has changed, review Lunar's authorization again. [OpenSSH host authentication](https://man.openbsd.org/ssh#VERIFYING_HOST_KEYS) |
| Timeout, DNS error or jump host failure | Check the VPN or network. Use `ssh -G lunar-lab-main` to inspect the resolved host, user, port and `ProxyJump`, and `ssh -o BatchMode=yes lunar-lab-main true` to test the actual route. Fix the target or jump-host configuration and retry. [OpenSSH client configuration](https://man.openbsd.org/ssh_config) |
| SSH authentication, agent or MFA failure | Check `ssh-add -l` from the controller environment and make sure Lunar can reach the intended local agent if you use one. Lunar uses batch-mode SSH, so a login that requires an interactive password, passphrase or MFA prompt on every connection needs an administrator-approved route that works noninteractively. Terminal login can help diagnose the prompt. [OpenSSH client configuration](https://man.openbsd.org/ssh_config#BatchMode) |
| Working directory missing | Check it on the machine, for example `ssh lunar-lab-main 'test -d "$HOME/work/beta folder" && test -x "$HOME/work/beta folder"'`. Create the directory or correct access using your terminal, then retry with the intended path. |
| Tool works only in your interactive shell | Use `ssh lunar-lab-main 'command -v tmux; command -v claude'` to inspect the noninteractive shell. The relay also searches common user bin directories. Put the CLI and its interpreter in a location the relay searches, such as links in `~/.local/bin`, then refresh. [Relay tool discovery](SSH_RELAY_SUPERVISOR.md#environment) |
| Unsupported CPU or OS | Check `ssh lunar-lab-main 'uname -s; uname -m'`. Choose a supported Linux amd64 or arm64 target. For a missing local payload, verify or rebuild Lunar's bundle. |
| Expired runtime credentials | Use **Sign in** for the remote runtime or the terminal fallback above, then refresh. |
| Failed or unverified update | Refresh to check what is installed before retrying. Follow the new plan or use its manual steps. For relay transfer failures, check quota and permissions in the remote home, then refresh. |
| Relay cannot execute (`noexec`) | Ask the machine administrator to check the mount and execution policy for `~/.local/share/lunar-relay`, or use an approved account or machine with an executable home filesystem. |

### Configured SSH agent forwarding

The local SSH agent can authenticate the connection without forwarding. If
OpenSSH is already configured to forward the agent to this machine, and the
server permits it, newly started tools get a stable private relay socket.
The account can request authentications from the forwarded agent while it is
available, so use forwarding only with accounts and machines you trust.
[OpenSSH agent forwarding](https://man.openbsd.org/ssh#FlA)

When SSH detaches, forwarded agent access drops and agent streams close.
Processes started with the stable socket can use it again after an
agent-forwarding reconnect. If the new connection has forwarding off, the
socket stays unavailable and new tools start without it. Existing sessions
started without forwarding or with a pre-upgrade OpenSSH socket need a new
launch to get the stable path. If an older supervisor is still serving live
work, the stable path becomes available when the upgraded supervisor starts.
