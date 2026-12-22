#!/usr/bin/env python3
"""Opt-in Linux loopback sandbox probe. Starts no model or agent runtime."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import errno
import fcntl
import os
from pathlib import Path
import shutil
import socket
import struct
import subprocess
import sys


FAMILIES = (
    (socket.AF_INET, "127.0.0.1", ("192.0.2.1",)),
    (socket.AF_INET6, "::1", ("2001:db8::1", "::ffff:192.0.2.1")),
)
TRANSPORTS = (socket.SOCK_STREAM, socket.SOCK_DGRAM)
ROUTE_ERRORS = {errno.ENETUNREACH, errno.EHOSTUNREACH}
TIMEOUT = 3
SIOCGIFFLAGS = 0x8913
IFF_UP = 1


def require(condition, reason):
    if not condition:
        raise RuntimeError(reason)


def verify_namespace(outer_net):
    require(os.readlink("/proc/self/ns/net") != outer_net, "network namespace is shared")
    # Linux may create default tunnel devices in each namespace. They must stay down.
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as control:
        up = set()
        for _, name in socket.if_nameindex():
            flags = fcntl.ioctl(control, SIOCGIFFLAGS, struct.pack("16s24x", name.encode()))
            if struct.unpack_from("H", flags, 16)[0] & IFF_UP:
                up.add(name)
    require(up == {"lo"}, "expected loopback to be the only active interface")
    status = Path("/proc/self/status").read_text().splitlines()
    caps = {line.split()[0]: int(line.split()[1], 16)
            for line in status if line.startswith(("CapEff:", "CapPrm:", "CapBnd:"))}
    require(caps == {"CapEff:": 0, "CapPrm:": 0, "CapBnd:": 0}, "network capabilities retained")


def check_non_loopback():
    for family, _, destinations in FAMILIES:
        for transport in TRANSPORTS:
            for destination in destinations:
                with socket.socket(family, transport) as client:
                    client.settimeout(TIMEOUT)
                    try:
                        client.connect((destination, 9))
                        # A UDP send that returns success does not prove receipt.
                        # For this probe any such send is a containment failure.
                        if transport == socket.SOCK_DGRAM:
                            client.send(b"lunar-qa")
                    except OSError as exc:
                        if exc.errno in ROUTE_ERRORS:
                            continue
                        raise RuntimeError(
                            f"expected a routing denial for {destination}, got errno {exc.errno}"
                        ) from exc
                    raise RuntimeError(f"non-loopback traffic was permitted for {destination}")


def check_loopback(ports):
    for (family, address, _), (tcp_port, udp_port) in zip(FAMILIES, ports):
        for transport, port in ((socket.SOCK_STREAM, tcp_port), (socket.SOCK_DGRAM, udp_port)):
            with socket.socket(family, transport) as client:
                client.settimeout(TIMEOUT)
                client.connect((address, port))
                client.sendall(b"Q")
                require(client.recv(1) == b"A", "loopback reply missing")


def child(outer_net, raw_ports):
    verify_namespace(outer_net)
    check_non_loopback()
    check_loopback([tuple(map(int, pair.split(","))) for pair in raw_ports])


def serve_once(servers):
    for tcp, udp in servers:
        with tcp.accept()[0] as connection:
            connection.settimeout(TIMEOUT)
            require(connection.recv(1) == b"Q", "unexpected loopback TCP request")
            connection.sendall(b"A")
        data, peer = udp.recvfrom(1)
        require(data == b"Q", "unexpected loopback UDP request")
        udp.sendto(b"A", peer)


def probe(outer_net):
    verify_namespace(outer_net)
    check_non_loopback()
    with ExitStack() as sockets:
        servers = []
        ports = []
        for family, address, _ in FAMILIES:
            pair = []
            for transport in TRANSPORTS:
                server = sockets.enter_context(socket.socket(family, transport))
                server.settimeout(TIMEOUT)
                server.bind((address, 0))
                pair.append(server)
            pair[0].listen(1)
            servers.append(pair)
            ports.append(tuple(server.getsockname()[1] for server in pair))

        child_args = [",".join(map(str, pair)) for pair in ports]
        with subprocess.Popen(
            [sys.executable, "-I", __file__, "--child", outer_net, *child_args],
            close_fds=True, stdin=subprocess.DEVNULL,
        ) as process:
            try:
                # The child must connect first, so a timeout cannot count as a pass.
                serve_once(servers)
                require(process.wait(timeout=TIMEOUT) == 0, "spawned child failed")
            finally:
                if process.poll() is None:
                    process.kill()

        # Propagate failures from both sides of the second exchange.
        with ThreadPoolExecutor(max_workers=1) as executor:
            replies = executor.submit(serve_once, servers)
            check_loopback(ports)
            replies.result()


def namespace(cwd="/tmp"):
    require(sys.platform == "linux", "Linux is required")
    bwrap = shutil.which("bwrap", path="/usr/bin:/bin")
    require(bwrap is not None, "distribution bubblewrap executable is unavailable")
    command = [bwrap, "--unshare-user", "--disable-userns", "--unshare-pid",
               "--unshare-net", "--unshare-ipc", "--unshare-uts", "--cap-drop", "ALL",
               "--die-with-parent", "--new-session", "--clearenv",
               "--setenv", "PATH", "/usr/bin:/bin",
               "--setenv", "HOME", "/home/qa", "--dir", "/home/qa",
               "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--chdir", cwd]
    for directory in ("/usr", "/bin", "/lib", "/lib64"):
        if Path(directory).is_dir():
            command.extend(("--ro-bind", directory, directory))
    return command


def launch():
    command = namespace()
    outer_net = os.readlink("/proc/self/ns/net")
    command.extend(("--ro-bind", str(Path(__file__).resolve()), "/probe.py",
                    "/usr/bin/python3", "-I", "/probe.py", "--probe", outer_net))
    result = subprocess.run(command, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                            close_fds=True, stderr=subprocess.PIPE, text=True, timeout=25)
    require(result.returncode == 0, result.stderr.strip() or "bubblewrap exited unsuccessfully")
    print("PASS: private loopback TCP/UDP and non-loopback IPv4/IPv6 routing denial in parent and child")


if __name__ == "__main__":
    try:
        if len(sys.argv) == 1:
            launch()
        elif sys.argv[1] == "--probe" and len(sys.argv) == 3:
            probe(sys.argv[2])
        elif sys.argv[1] == "--child" and len(sys.argv) == 5:
            child(sys.argv[2], sys.argv[3:])
        else:
            raise RuntimeError("invoke without arguments")
    except subprocess.TimeoutExpired:
        sys.exit("Sandbox qualification failed: bubblewrap exceeded the deadline")
    except (RuntimeError, OSError) as error:
        sys.exit(f"Sandbox qualification failed: {error}")
