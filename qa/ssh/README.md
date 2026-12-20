# SSH lab

Disposable Debian and Ubuntu hosts with a real `sshd` and real tmux, for
checks of Lunar's SSH targets. Each host is a container that listens only on
`127.0.0.1`. Every credential is made at run time. Neither `~/.ssh` nor an SSH
agent is used, and the hosts cannot open outbound connections. Routine
`make smoke` and `make integration` do not use the lab.

## Run it

From the repository root:

```sh
make ssh-lab                                    # = qa/ssh/selftest.sh
make ssh-lab SSH_LAB_ARGS="--platform linux/amd64"
```

The selftest starts the hosts `main` (Debian 12), `ubuntu` (Ubuntu 24.04) and
`empty` (Debian 12, a fresh account) in a new lab directory under `/tmp`. It
runs the checks below, then removes everything. It also runs itself twice as a
child: once failing on purpose after startup, once getting SIGINT. It checks
that each child exits 1 or 130 and leaves no container and no directory. With a
warm image cache it takes about 25 s natively and 35 s under emulation. It
prints one `ok -` line per check and exits non-zero on the first failure.
`--skip-cleanup-cases` leaves out the two children.

What it checks:

- **Client configuration.** Each alias (`lunar-lab-<name>`) resolves through an
  `Include`. The config has `BatchMode`, `IdentityAgent none`, no forwarding and
  a pinned host key, and the port is published on loopback only.
- **Remote command.** A non-interactive command runs through the plain `ssh` on
  `PATH` (the lab's wrapper) with no tty and no agent, even when
  `SSH_AUTH_SOCK` is set locally. The remote exit status comes back.
- **Authentication.**
  - A key other than the lab's is refused.
  - The server offers only `publickey`.
  - `root` is refused even with the lab key.
  - `sshd -T` shows no password or keyboard-interactive login, no agent
    forwarding and no TCP forwarding.
  - One host's pinned key is not accepted for another host.
- **Folders.** `~/work/alpha` and `~/work/beta folder` (with a space) are
  writable on both fixture hosts. `empty` has neither, but has tmux.
- **No outbound network.** A connection to `192.0.2.1:443` is refused at once.
  For comparison, the same image without the lab's rules hangs (checked once by
  hand: `timeout 4` exited 124).
- **Real tmux.** Two tmux namespaces (`-L lunar-one` and `-L lunar-two`, one
  per local profile) each run the fixture agent in a different work folder.
- **Disconnect.** Open sessions end with 255 within 5 s. The agent keeps writing
  and finishes its turn, and a new login sees all of it.
- **Partition.** An open session ends through its keepalive, a new login times
  out, and after the partition is lifted, logins work again with tmux intact.
- **Restart.** tmux and `/tmp` are gone, the home and the host key stay, and
  the other hosts are untouched.
- **`~/.ssh`.** Its listing is the same before and after the run.

## Use it from another check

```sh
qa/ssh/lab.sh up --name main                    # Debian with fixtures
qa/ssh/lab.sh up --name ubuntu --distro ubuntu
qa/ssh/lab.sh up --name fresh --empty           # onboarding: nothing set up
eval "$(qa/ssh/lab.sh env)"                     # plain ssh/scp/sftp now use the lab
ssh lunar-lab-main 'tmux -V'
qa/ssh/lab.sh down                              # always, e.g. from a trap
```

The other commands:

| Command | Effect |
| --- | --- |
| `lab.sh status` | hosts of this lab, their state and ports |
| `lab.sh ssh NAME [CMD…]` | ssh with the lab config; extra `ssh` options may follow `NAME` |
| `lab.sh disconnect NAME` | kills the lab user's `sshd` session processes; every open connection closes at once, tmux and its agents live on |
| `lab.sh partition NAME on` / `off` | drops, or passes again, inbound packets to port 22; open connections hang until a keepalive gives up, new ones time out |
| `lab.sh restart NAME` | restarts the host: every process and `/tmp` go, home and host key stay; the loopback port may change |
| `lab.sh down` | removes this lab's hosts, then its directory. If Docker cannot be reached it fails and keeps the directory, so run it again |
| `lab.sh prune` | removes every lab host on this Docker engine, other people's labs included |

Several labs can run at once, each in its own `LUNAR_SSH_LAB_DIR`. Two selftests
were run concurrently and both passed.

### Contract for downstream checks

- **State.** Everything lives in `$LUNAR_SSH_LAB_DIR`, by default
  `/tmp/lunar-ssh-lab-<uid>`; the selftest uses a `mktemp` directory. Inside it:
  - `ssh/config`: the only config the lab's ssh reads. It holds `Include
    …/config.d/*.conf`, one alias file per host, then `Host *` defaults.
  - `ssh/known_hosts`: one line per alias.
  - `ssh/id_ed25519`: the client key, made by `up`.
  - `bin/{ssh,scp,sftp}`: the wrappers.
  - `profiles/one` and `profiles/two`: empty directories, free to use as two
    local data roots.
  - `hosts/<name>`: the container name.
- **Pass `-F` or use the wrappers.** OpenSSH finds `~/.ssh` through the passwd
  database, not `$HOME`, so a temporary `HOME` does not keep ssh away from the
  developer's config. A check must either pass `-F "$LUNAR_SSH_LAB_CONFIG"` or
  put `$LUNAR_SSH_LAB_DIR/bin` first on `PATH`; `lab.sh env` prints the lines
  for both. The wrappers also unset `SSH_AUTH_SOCK`.
- **Host key.** It is pinned by `HostKeyAlias lunar-lab-<name>`, so the pin
  stays valid when a restart changes the port. Host keys are made at the first
  start of each container and never stored in the image.
- **Remote account.**
  - User `lunar`, uid 1000, home `/home/lunar`, login shell bash.
  - The account has no sudo and no password.
  - `/tmp` is a tmpfs (exec allowed) that a restart empties, so tmux sockets
    behave as after a reboot.
  - `lab-agent` is on `PATH`: a deterministic stand-in agent with no model and
    no network, for running in tmux. Its usage is `lab-agent [--name N]
    [--lines N] [--delay S]`. It prints `<name> ready pid=… cwd=…`, then answers
    each input line with numbered lines and `<name> turn=<n> done`.
- **What sshd allows.** Agent forwarding, TCP forwarding and X11 forwarding are
  off. Stream-local (Unix socket) forwarding and the `sftp` subsystem are on.
  `ClientAliveInterval` is 15 s with a count of 4, so the server drops a dead
  client after about a minute.
- **Interrupts.** `up` waits at most `LUNAR_SSH_LAB_READY_SECS` (default 60) for
  sshd and a first login. A host that never becomes ready is removed. Callers
  should run `lab.sh down` from an EXIT trap, as `selftest.sh` does.
- **Copying files.** The hosts have no outbound network, so a payload such as a
  relay binary or a fixture CLI has to be copied in over SSH (`scp`, or `ssh …
  'cat > …'`).

## Prerequisites

- **Docker.** A Docker engine running Linux containers: Docker Desktop on
  macOS, or Docker Engine on Linux. The container gets `NET_ADMIN` so that its
  entrypoint can install the outbound block. The lab user holds no capability,
  and the entrypoint refuses to start sshd if the block cannot be installed.
- **Network for the first build only.** It pulls `debian:bookworm-slim` and
  `ubuntu:24.04` and installs `openssh-server`, `tmux`, `procps`, `iproute2`
  and `iptables` from the distribution. Later runs reuse the images
  `lunar-ssh-lab:<distro>[-<platform>]`.
- **Local tools.** OpenSSH client (`ssh`, `ssh-keygen`), `bash` (3.2 is
  enough), `perl`, `awk` and `sed`. Nothing is installed on the machine and no
  system SSH setting is changed.

## Architecture coverage

| Docker host | Native | Emulated |
| --- | --- | --- |
| macOS arm64, Docker Desktop 29.3 | linux/arm64 (aarch64): verified | linux/amd64 (x86_64) through Rosetta: verified |
| Linux amd64 | linux/amd64 | not tried |

The selftest prints the engine's architecture and each host's `uname -m`.
Emulated hosts are slower but behave the same, except that Rosetta adds
`~/.cache/rosetta` to the account. Observed versions:

- Debian 12: OpenSSH 9.2p1, tmux 3.3a.
- Ubuntu 24.04: OpenSSH 9.6p1, tmux 3.4.

Neither has OpenSSH 9.8's `sshd-session` yet. `disconnect` matches both process
names.

## Limits

- Docker Desktop's port proxy stands between the client and the container. A
  partition is therefore made inside the container (iptables `INPUT` DROP), not
  on the client's network path.
- The first build needs registry and distribution mirrors. The selftest does
  not bound it, but it bounds every later step.
- Docker Desktop crashed once while building the emulated Ubuntu image. The run
  failed and reported it, and a rerun passed. After an engine crash, run
  `lab.sh down` (or `lab.sh prune`) once Docker is back.
