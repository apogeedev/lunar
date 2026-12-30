#!/usr/bin/env python3
"""Own the Linux journey namespace and carry scoped SSH stdio into it."""

from array import array
from contextlib import ExitStack
import json
import os
from pathlib import Path
import re
import select
import shutil
import socket
import stat
import subprocess
import sys
from threading import Lock, Thread
import time
from urllib.request import ProxyHandler, Request, build_opener


# Python's isolated mode excludes the script's directory.
sys.path.insert(0, str(Path(__file__).resolve().parent))
probe = __import__("runtime-sandbox")
CLAUDE_VERSIONS = ("2.1.354", "2.1.337")
VERSIONS = {"codex": "0.174.0", "opencode": "2.5.1"}
MODEL = Path("/tmp/model.json")
HTTP = build_opener(ProxyHandler({}))
ATTACH_LOCK = Lock()
ATTACH = set()
DISCONNECTED = False


def model_call(path, method="GET"):
    config = json.loads(MODEL.read_text())
    url = config["url"]
    probe.require(re.fullmatch(r"http://127\.0\.0\.1:[0-9]+", url), "invalid model URL")
    with HTTP.open(Request(url + "/qa/" + path, method=method), timeout=2) as response:
        return response.read(65536).decode()


def health():
    probe.require(model_call("health") == "lunar-stand-in", "stand-in health check failed")


def launch(root, profile, claude_version):
    probe.require(claude_version in CLAUDE_VERSIONS, "unsupported Claude QA pin")
    base = root / profile
    command = probe.namespace("/home/qa")
    command += [
        "--setenv", "XDG_CONFIG_HOME", "/home/qa/.config",
        "--setenv", "XDG_DATA_HOME", "/home/qa/.local/share",
        "--setenv", "XDG_STATE_HOME", "/home/qa/.local/state",
        "--setenv", "XDG_CACHE_HOME", "/home/qa/.cache",
        "--tmpfs", "/usr/local",
        "--ro-bind", str(root / "qa"), "/qa",
        "--ro-bind", str(root / "qa/passwd"), "/etc/passwd",
        "--ro-bind", str(root / "qa/group"), "/etc/group",
        "--ro-bind", str(root / "bin"), "/qa-bin",
        "--bind", str(base / "socket"), "/bridge",
        "--bind", str(base / "repo with spaces"), str(base / "repo with spaces"),
        "--setenv", "PATH", "/qa-bin:/usr/bin:/bin",
        "--setenv", "TMPDIR", "/tmp", "--setenv", "TERM", "xterm-256color",
        "--setenv", "LANG", "C.UTF-8", "--setenv", "SHELL", "/bin/sh",
        "--setenv", "PYTHONDONTWRITEBYTECODE", "1",
        "/usr/bin/python3", "-IB", "/qa/installed-sandbox.py",
        "serve", os.readlink("/proc/self/ns/net"), str(base / "repo with spaces"), claude_version,
    ]
    marker = base / "lease"
    marker.touch(exist_ok=False)
    try:
        with subprocess.Popen(command, close_fds=True, stdin=subprocess.DEVNULL) as sandbox:
            try:
                deadline = time.monotonic() + 25 * 60
                while sandbox.poll() is None and time.monotonic() < deadline:
                    if select.select([sys.stdin], [], [], 0.25)[0]:
                        return 0 if not os.read(sys.stdin.fileno(), 1) else 1
                return 1
            finally:
                if sandbox.poll() is None:
                    sandbox.terminate()
                    try:
                        sandbox.wait(timeout=5)
                    except subprocess.TimeoutExpired:
                        sandbox.kill()
                        sandbox.wait(timeout=5)
    finally:
        marker.unlink()


def handle(link, env):
    global DISCONNECTED
    with link, ExitStack() as cleanup:
        data, ancillary, flags, _ = link.recvmsg(65536, socket.CMSG_SPACE(3 * array("i").itemsize))
        fds = array("i")
        for level, kind, value in ancillary:
            if (level, kind) == (socket.SOL_SOCKET, socket.SCM_RIGHTS):
                fds.frombytes(value)
        for fd in fds:
            cleanup.callback(os.close, fd)
        try:
            probe.require(not flags & (socket.MSG_TRUNC | socket.MSG_CTRUNC), "truncated dispatch")
            probe.require(len(fds) == 3 and all(stat.S_ISFIFO(os.fstat(fd).st_mode) for fd in fds),
                          "expected three stdio pipes")
            command = json.loads(data)
            if command == ["state"]:
                os.write(fds[1], model_call("state").encode())
            elif command == ["release"]:
                os.write(fds[1], model_call("release", "POST").encode())
            elif command == ["health"]:
                health()
                os.write(fds[1], b"healthy")
            elif command in (["cut"], ["resume"]):
                with ATTACH_LOCK:
                    DISCONNECTED = command == ["cut"]
                    if DISCONNECTED:
                        live = [process for process in ATTACH if process.poll() is None]
                        probe.require(len(live) == 1, "expected exactly one active relay attachment")
                        live[0].terminate()
            elif command == ["panes"]:
                sockets = [*Path.home().glob(".local/state/lunar-relay/*/tmux/tmux.sock"),
                           *Path("/tmp").glob("lunar-relay-*/*/tmux.sock")]
                for path in sockets:
                    subprocess.run(["tmux", "-S", str(path), "list-panes", "-a",
                                    "-F", "#{session_name} #{pane_id} #{pane_pid}"],
                                   stdout=fds[1], stderr=subprocess.DEVNULL, timeout=5, env=env)
            elif len(command) == 2 and command[0] == "ssh":
                health()
                attaching = bool(re.search(r"/lunar-relay +attach +--installation ", command[1]))
                with ATTACH_LOCK:
                    probe.require(not attaching or not DISCONNECTED, "test stream disabled")
                    process = subprocess.Popen(["/bin/sh", "-c", command[1]], stdin=fds[0], stdout=fds[1],
                                               stderr=fds[2], close_fds=True, env=env)
                    if attaching:
                        ATTACH.add(process)
                try:
                    status = process.wait()
                finally:
                    with ATTACH_LOCK:
                        ATTACH.discard(process)
                link.sendall(str(status if status >= 0 else 128 - status).encode())
                return
            else:
                raise RuntimeError("unsupported QA command")
            link.sendall(b"0")
        except (OSError, RuntimeError, ValueError):
            try:
                link.sendall(b"1")
            except OSError:
                pass


def serve(outer, repo, claude_version):
    probe.require(claude_version in CLAUDE_VERSIONS, "unsupported Claude QA pin")
    probe.probe(outer)
    for name, version in {"claude": claude_version, **VERSIONS}.items():
        executable = "/qa-bin/" + name
        with open(executable, "rb") as file:
            probe.require(file.read(4) == b"\x7fELF", f"{name} is not a native Linux executable")
        output = subprocess.check_output([executable, "--version"], stderr=subprocess.DEVNULL,
                                         text=True, timeout=15)
        if name == "opencode":
            matches = output.strip() == f"opencode v{version}"
        else:
            matches = re.search(rf"(?<![\w.]){re.escape(version)}(?![\w.-])", output)
        probe.require(matches, f"{name} version does not match the QA pin")
    subprocess.run(["git", "init", "-q", repo], check=True, timeout=5)
    with subprocess.Popen(["/qa-bin/node", "/qa/installed-model.mjs"], stdin=subprocess.DEVNULL) as model:
        try:
            deadline = time.monotonic() + 15
            while not MODEL.exists():
                probe.require(model.poll() is None and time.monotonic() < deadline, "stand-in startup failed")
                time.sleep(0.05)
            health()
            env = os.environ | json.loads(MODEL.read_text())["env"]
            with socket.socket(socket.AF_UNIX, socket.SOCK_SEQPACKET) as server:
                server.bind("/bridge/command")
                server.listen(16)
                server.settimeout(1)
                while model.poll() is None:
                    try:
                        link, _ = server.accept()
                    except TimeoutError:
                        continue
                    Thread(target=handle, args=(link, env), daemon=True).start()
            raise RuntimeError("stand-in exited")
        finally:
            model.kill()


def pump(source, destination):
    with source, destination:
        try:
            shutil.copyfileobj(source, destination, 8192)
        except (BrokenPipeError, OSError):
            pass


def dispatch(path, command):
    # Only send freshly created anonymous pipes. No SSH socket, inherited
    # descriptor or other host resource enters the isolated process tree.
    with socket.socket(socket.AF_UNIX, socket.SOCK_SEQPACKET) as link:
        link.connect(path)
        stdin, sender = os.pipe()
        receiver, stdout = os.pipe()
        errors, stderr = os.pipe()
        try:
            link.sendmsg([json.dumps(command).encode()],
                         [(socket.SOL_SOCKET, socket.SCM_RIGHTS, array("i", [stdin, stdout, stderr]))])
        finally:
            for fd in (stdin, stdout, stderr):
                os.close(fd)
        pipes = [(sys.stdin.buffer.raw, os.fdopen(sender, "wb", buffering=0)),
                 (os.fdopen(receiver, "rb", buffering=0), sys.stdout.buffer.raw),
                 (os.fdopen(errors, "rb", buffering=0), sys.stderr.buffer.raw)]
        threads = [Thread(target=pump, args=pair, daemon=True) for pair in pipes]
        for thread in threads:
            thread.start()
        status = link.recv(16)
        for thread in threads[1:]:
            thread.join()
        return int(status) if status else 1


if __name__ == "__main__":
    try:
        action, *args = sys.argv[1:]
        if action == "launch":
            sys.exit(launch(Path(args[0]), *args[1:]))
        if action == "serve":
            serve(*args)
        elif action == "dispatch":
            sys.exit(dispatch(args[0], args[1:]))
        else:
            raise RuntimeError("unknown QA sandbox action")
    except (OSError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        sys.exit(f"Installed sandbox: {error}")
