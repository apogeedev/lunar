# Linux sandbox and CLI prerequisites

The installed-runtime journey requires a private network namespace shared by
the test relay supervisor, its private tmux server, all runtime processes and
the deterministic model stand-in. Ubuntu 24.04 ships
[bubblewrap](https://manpages.ubuntu.com/manpages/noble/en/man1/bwrap.1.html)
as a distribution package. Qualify the installed package and kernel policy on
each authorized host. The earlier systemd user-service IP allow/deny rules
permitted a non-loopback connection on the designated host. The AF_UNIX-only
readiness guard blocks IP sockets needed by the stand-in.

## Probe

On a disposable Linux machine or inside an authorized test-owned directory on
the designated Linux host, run the following with distribution Python and
bubblewrap already available.

```sh
/usr/bin/python3 -I runtime-sandbox.py
```

The probe creates a fresh network, PID, user, IPC, UTS and mount namespace.
It uses an empty home and temporary filesystem, clears environment variables,
drops capabilities and blocks creation of nested user namespaces. It puts
stdio on pipes or /dev/null and closes other inherited file descriptors. The
only listeners it starts are ephemeral TCP and UDP responders on IPv4 and
IPv6 loopback.

Inside the namespace, the process and an independently exec'd child check
network namespace identity, active interfaces and capability sets. Both must
exchange bytes on loopback and receive a routing denial for non-loopback
IPv4, IPv6 and IPv4-mapped IPv6 TCP and UDP destinations. The negative checks
use reserved documentation addresses and start only after verifying namespace
isolation. A timeout, refusal, skipped address family, changed interface
topology or unsupported bubblewrap policy fails the probe. Bubblewrap tears
down the PID namespace and temporary mounts when the probe exits. The script
has no model or runtime invocation.

Before adding any runtime launch, apply the same checks inside the **actual**
journey namespace, using the same capability, descriptor and mount policy.
Start the stand-in there and require a bounded successful HTTP response from
its selected loopback endpoint before each turn. Abort on probe failure or
stand-in loss. Each test starts a new supervisor and tmux server inside its
namespace. Use a test-owned Unix socket for the relay attachment across the
namespace boundary. Keep host service, agent, credential and proxy sockets
outside the mounts. Bind only the selected installation read-only and the
test-owned repo, data and socket paths needed by the journey. Never join a
pre-existing tmux server or start one outside the namespace.

## Disposable replay

In a throwaway Ubuntu 24.04 lab image with `bubblewrap` and `python3`
installed, run as an unprivileged user. In Docker, the following options
allow creation of nested namespaces in the disposable container while
keeping its outer network disconnected. Use an image built for the platform
being tested.

```sh
docker run --rm --network none --user 65534:65534 \
  --security-opt seccomp=unconfined --security-opt systempaths=unconfined \
  --mount "type=bind,source=$PWD/qa/remote/runtime-sandbox.py,target=/probe.py,readonly" \
  "$LUNAR_PROBE_IMAGE" /usr/bin/python3 -I /probe.py
```

On Ubuntu 24.04 arm64 and emulated x86-64, bubblewrap 0.9.0
(package 0.9.0-1ubuntu0.3) passed the parent and child checks. The default
Docker policy refused namespace creation, and intentionally invoking the
inner probe in the outer namespace failed before making any network checks.
These are disposable results. The designated host still needs its own probe
under its installed kernel and security policy.

## Pinned Linux x86-64 candidates

| Runtime | Lunar floor | Installed journey pin | Publisher artifact |
| --- | --- | --- | --- |
| Codex | 0.174.0 | 0.174.0 | `codex-x86_64-unknown-linux-musl.tar.gz` from [OpenAI](https://github.com/openai/codex/releases/tag/rust-v0.174.0) |
| Claude Code (default) | 2.1.337 | 2.1.354 | [`2.1.354/linux-x64/claude`](https://downloads.claude.ai/claude-code-releases/2.1.354/linux-x64/claude) |
| Claude Code (legacy regression) | 2.1.337 | 2.1.337 | [`2.1.337/linux-x64/claude`](https://downloads.claude.ai/claude-code-releases/2.1.337/linux-x64/claude) |
| OpenCode | 2.5.1 | 2.5.1 | `opencode-linux-x64-baseline.tar.gz` from [OpenCode v2.5.1](https://github.com/anomalyco/opencode/releases/tag/v2.5.1) |

The installed journey pins OpenCode 2.5.1 to match the packaged adapter and
the local integration suite. Use the native Linux artifact for the
destination architecture. OpenCode 2 can migrate older state on startup, so
keep its HOME and all four XDG directories inside the disposable namespace
even for version checks.

With operator authorization, retrieve each artifact before entering the
sandbox. Compare the OpenCode archive to the publisher’s release SHA256SUMS and the
Codex archive to the digest in GitHub release asset metadata. Follow the [Anthropic native
release verification instructions](https://code.claude.com/docs/en/setup#binary-integrity-and-code-signing)
with `VERSION=2.1.354` or `VERSION=2.1.337` for the selected replay. Verify the
signed manifest against Anthropic's published signing key and fingerprint,
then compare the native binary to the manifest's `linux-x64` digest. Stage
only the selected executables in a new
versioned directory owned by the test user. Expose it on the isolated PATH,
with existing trusted system tools such
as tmux and Git. Check exact `--version` output inside the sandbox before any
turn. Keep package-manager state, current CLI installations and shell startup
files outside this procedure.

Start with an empty HOME, TMPDIR, CODEX_HOME, CLAUDE_CONFIG_DIR and all four
XDG directories (config, data, cache and state). Mount the temporary profile
inside the namespace at a path such as `/home/qa`. Keeping CODEX_HOME under
that home avoids a helper alias failure observed with Codex 0.179.0 under
`/tmp`. Construct the runtime configuration from
[the deterministic smoke setup](../smoke/runtime-stand-in.mjs).
Codex selects the mock Responses provider at `/codex/v1`. Claude uses
`ANTHROPIC_BASE_URL` on loopback with the synthetic smoke key, turns off
nonessential traffic and telemetry, sets `DISABLE_UPDATES=1`, and approves only the synthetic
key. OpenCode selects the local stub model using `/openai/v1` and an isolated
XDG config with synthetic credentials. Pin every base URL to the verified
`127.0.0.1` stand-in port. Network isolation remains in force if any CLI ignores
its configuration or the stand-in dies.

## Designated host evidence

Use the existing system SSH route with strict host-key checking and
non-interactive authentication. Establish a separate control connection and
verify a fresh login with sharing disabled before work. Record distribution,
architecture, sandbox package and observed CLI versions. Stage the probe
and any approved installs under test-owned paths. On completion or failure,
remove only the probe and its owned directories and processes. If keeping
an approved scoped install for downstream QA, record its versions and
ownership in the private handoff. Verify another fresh SSH login while the
independent control connection is still open.

An earlier readiness run reported Ubuntu 24.04.5 LTS x86-64, tmux 3.4,
Claude Code 2.1.91 and no Codex or OpenCode in the checked paths. It verified
fresh SSH and its own cleanup. Use the designated host only with explicit
operator authorization. Until the host probe and a fresh SSH check succeed,
the installed-runtime journey remains gated. If the installed package is
missing or policy prevents namespace creation, report that specific blocker
before installing any CLIs. Namespace qualification requires no changes to
AppArmor, sysctls, firewall, routes or service configuration.
