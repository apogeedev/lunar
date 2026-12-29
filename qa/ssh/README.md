# SSH lab

Disposable Debian and Ubuntu hosts with a real `sshd` and real tmux, for
checks of Lunar's SSH targets. Each host is a container that listens only on
`127.0.0.1`. Every credential is made at run time. Neither `~/.ssh` nor an SSH
agent is used, and the hosts cannot open outbound connections. Routine
`make smoke` and `make integration` do not use the lab.

The Codex async-question browser check uses this lab with a fake Codex provider
and the production relay. Run `node qa/smoke/ssh-journey.mjs --real-ssh` after
`make smoke-setup`. See [Browser smoke tests](../smoke/README.md) for coverage.

## Run it

From the repository root:

```sh
make ssh-lab                                    # = qa/ssh/selftest.sh
make ssh-lab SSH_LAB_ARGS="--platform linux/amd64"
```

The selftest first runs `qa/ssh/stubtest.sh`, which needs no Docker engine
(below). Then it starts the hosts `main` (Debian 12), `ubuntu` (Ubuntu 24.04,
on an IPv6 network of the lab's own) and `empty` (Debian 12, a fresh account)
in a new lab directory under `/tmp`. It runs the checks below, then removes
everything. It also runs itself twice as a child: once failing on purpose after
startup, once getting SIGINT. It checks that each child exits 1 or 130 and
leaves no container and no directory. With a warm image cache the whole run
takes about 85 s natively and 95 s under emulation; about 55 s of either is
the stub checks. It prints
one `ok -` line per check and exits non-zero on the first failure.
`--skip-cleanup-cases` leaves out the two children, `--skip-stubtest` the stub
checks.

`qa/ssh/stubtest.sh` can also run alone, on a machine without Docker. It puts a
stub `docker` on `PATH`, so that a stalled Docker call or an interrupt in the
middle of `docker run` happens at a known moment. The stub's `run` hands the
creation to an "engine" process in a session of its own, which creates the
container a few seconds later even if the client is gone.

What the stub checks cover:

- **Lab directories.** `down` refuses a directory that is not a lab and leaves
  its files alone, and `init` refuses a non-empty one. In a lab, `down` removes
  only what the lab made, and the directory only if nothing else is left in it.
  A half-made lab is removed.
- **Unknown destinations.** For `lunar-lab-missing.invalid`, `lunar-lab-main`
  in a lab with no such host, `example.com`, `192.0.2.1`, `127.0.0.1` and `::1`:
  - `ssh -G` shows the lab's refusal command as `ProxyCommand` and only the
    lab key as `IdentityFile`.
  - With `-F` and with the `PATH` wrapper, ssh exits 255 with the refusal.
  - `ssh -vvv` shows no `Connecting to`, no lookup and no default key.
  - `lab.sh ssh missing` fails before running ssh.
- **Stalled Docker.** With `docker exec` stalled and ignoring SIGTERM,
  `up` with `LUNAR_SSH_LAB_READY_SECS=3` gives up within 9 s and removes its
  host. With `docker run` stalled, `up` gives up after the run's bound.
- **Interrupts during `docker run`.** Before the engine creates the container,
  the test sends one of three signals:
  - SIGTERM to `lab.sh up`;
  - SIGTERM to `selftest.sh` alone, which is what the review reproduced;
  - SIGINT to the selftest's process group, as Ctrl-C would, which also ends
    the docker client.

  Each exits 143 or 130 only once no container exists. None appears in the
  6 s after that, and the lab directory is removed. A `down` after an `up` that
  was killed outright also removes a container that the engine creates while
  that `down` runs.

What the Docker checks cover:

- **Client configuration.** Each alias (`lunar-lab-<name>`) resolves through an
  `Include`. The config has `BatchMode`, `IdentityAgent none`, no forwarding, a
  pinned host key and only the lab key, and the port is published on loopback
  only. `lunar-lab-missing` and `127.0.0.1` are refused locally while hosts are
  up.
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
- **No outbound network.**
  - Every host has an IPv4 and an IPv6 `OUTPUT … -j REJECT` rule.
  - In a working SSH session, `timeout 3 bash -c 'exec
    3<>/dev/tcp/192.0.2.1/443'` reports `Connection refused` and exits 1.
    An SSH failure, or the 3 s timeout (124), fails the check.
  - `ubuntu` has an IPv6 route out (`ip -6 route get 2001:db8::1`), and the
    same probe to `2001:db8::1` is refused too.
  - For comparison, the same image without the lab's rules hangs (checked by
    hand: `timeout 4` exited 124). For IPv4 that was the default network; for
    IPv6 it was a `docker network create --ipv6` network.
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
qa/ssh/lab.sh up --name v6 --ipv6               # on an IPv6 network of the lab's own
eval "$(qa/ssh/lab.sh env)"                     # plain ssh/scp/sftp now use the lab
ssh lunar-lab-main 'tmux -V'
qa/ssh/lab.sh down                              # always, e.g. from a trap
```

The other commands:

| Command | Effect |
| --- | --- |
| `lab.sh init` | makes the lab directory (key, config, wrappers) without Docker |
| `lab.sh status` | hosts of this lab, their state and ports |
| `lab.sh ssh NAME [CMD…]` | ssh with the lab config; extra `ssh` options may follow `NAME` |
| `lab.sh disconnect NAME` | kills the lab user's `sshd` session processes; every open connection closes at once, tmux and its agents live on |
| `lab.sh partition NAME on` / `off` | drops, or passes again, inbound packets to port 22; open connections hang until a keepalive gives up, new ones time out |
| `lab.sh restart NAME` | restarts the host: every process and `/tmp` go, home and host key stay. Use `up --port PORT` to keep the published loopback port across restart. |
| `lab.sh down` | removes this lab's hosts and networks, then what the lab made in its directory, then the directory if it is left empty. A directory that is not a lab is refused and left alone. If Docker cannot be reached, it fails and keeps everything, so run it again |
| `lab.sh prune` | removes every lab host and network on this Docker engine, other people's labs included. It also removes each pruned host's alias from its lab directory, if it can find that directory |

Several labs can run at once, each in its own `LUNAR_SSH_LAB_DIR`. Two selftests
were run concurrently and both passed.

### Contract for downstream checks

- **State.** Everything lives in `$LUNAR_SSH_LAB_DIR`, by default
  `/tmp/lunar-ssh-lab-<uid>`; the selftest uses a `mktemp` directory.
  - The path must be absolute and made of `[A-Za-z0-9._/-]`.
  - The directory must be missing or empty the first time. A non-empty
    directory without the marker is refused.

  Inside it:
  - `.lunar-ssh-lab`: the marker, which holds the lab id. It is made first and
    removed last, so a half-made lab is still known and can be removed.
  - `ready`: written once the directory is complete.
  - `ssh/config`: the only config the lab's ssh reads. It holds `Include
    …/config.d/*.conf`, then `Host *` defaults. Each alias file sets
    `ProxyCommand none`, `HostName 127.0.0.1`, the port and `HostKeyAlias`.
    The defaults set `ProxyCommand …/ssh/reject` and `IdentityFile` to the lab
    key. Any other destination, such as a typo, a removed host or a real name
    or address, gets the refusal. ssh never resolves or dials it, and never
    offers a default key.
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
  for both. The wrappers also unset `SSH_AUTH_SOCK`. After `down` the wrappers
  are gone, and a plain `ssh` on `PATH` is the system one again. Prefer `-F`,
  which fails at once when the config is missing, or restore `PATH` after
  `down`.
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
- **Bounds.** Every Docker call that `lab.sh` makes has a bound. When the
  bound runs out, the call gets SIGTERM, then SIGKILL 2 s later. The bounds are
  set by these environment variables:

  | Variable | Default | What it bounds |
  | --- | --- | --- |
  | `LUNAR_SSH_LAB_BUILD_SECS` | 900 | the first image build |
  | `LUNAR_SSH_LAB_DOCKER_SECS` | 30 | any other single call, `docker run` included |
  | `LUNAR_SSH_LAB_READY_SECS` | 60 | all of `up`'s or `restart`'s wait for sshd, the host key and a first login, Docker calls and SSH attempts included |

  The readiness wait can overrun `READY_SECS` only by the 2 s it takes to kill
  a step that ignores SIGTERM.
- **Interrupts and failures.** From `docker run` on, `up` removes its host when
  it fails or gets SIGINT or SIGTERM:
  - An interrupted `docker run` may finish for up to `LUNAR_SSH_LAB_CANCEL_SECS`
    (20), so that its container exists to be removed.
  - If the run did not succeed, `up` keeps checking for
    `LUNAR_SSH_LAB_SETTLE_SECS` (5) that the engine has not created the
    container after all.

  `up` exits only after that, with 130 or 143. `selftest.sh`'s cleanup sends
  SIGTERM to its running steps and waits up to 90 s for them to end. Only then
  does it run `down` and report. Callers should do the same: run `lab.sh down`
  from an EXIT trap after their own steps have ended. `down` also watches for
  `SETTLE_SECS` for a host whose start was cut short.
- **IPv6.** `up --ipv6` puts the host on `lunar-ssh-lab-<id>-v6`, a Docker
  network with a random `fd6c:…::/64` subnet, which gives the host an IPv6
  route out. The entrypoint installs the IPv6 block whenever the kernel has an
  IPv6 stack, so hosts without `--ipv6` have it too. If either block cannot be
  installed, sshd never starts.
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
  `lunar-ssh-lab:<distro>[-<platform>]-<hash>`. The hash covers the build
  context, so a changed `Dockerfile` or entrypoint gets a new image.
- **Local tools.** OpenSSH client (`ssh`, `ssh-keygen`), `bash` (3.2 is
  enough), `perl`, `shasum`, `awk`, `sed` and `ps`. `stubtest.sh` needs nothing
  more and no Docker. Nothing is installed on the machine and no
  system SSH setting is changed.

## Architecture coverage

| Docker host | Native | Emulated |
| --- | --- | --- |
| macOS arm64, Docker Desktop (engine 29.10) | linux/arm64 (aarch64): verified | linux/amd64 (x86_64) through Rosetta: verified |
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
- The first build needs registry and distribution mirrors. It is bounded by
  `LUNAR_SSH_LAB_BUILD_SECS` (900 s).
- A docker client that ends while the engine is still creating a container
  leaves that creation to the engine. `up` and `down` watch for the container
  for `SETTLE_SECS`. If the engine is slower than that, run `lab.sh down` again
  or `lab.sh prune`. The stub checks show the mechanism. With real Docker,
  SIGTERM to `selftest.sh` during `docker run` was checked by hand: `up` waited
  for the run, removed the container and exited 143, and no container appeared
  in the next 6 s.
- Docker Desktop crashed once while building the emulated Ubuntu image. The run
  failed and reported it, and a rerun passed. After an engine crash, run
  `lab.sh down` (or `lab.sh prune`) once Docker is back.
