"""Run the protocol workloads inside the offline namespace from protocol-audit.sh."""

import concurrent.futures
import contextlib
import json
import math
import os
import pathlib
import random
import socket
import socketserver
import statistics
import struct
import subprocess
import sys
import threading
import time


SING_CLIENT_PORT = 28441
DESTINATION = "192.0.2.10"
BACKEND_PORT = 28448
CF_SOURCE = "173.245.48.5"
BUFFER = b"x" * (256 << 10)
HOLD_COUNT = 64
SERVER_CPUS = set(map(int, os.environ.get("DUN_PERF_PROTO_SERVER_CPUS", "2,3").split(",")))
CLIENT_CPUS = set(map(int, os.environ.get("DUN_PERF_PROTO_CLIENT_CPUS", "4,5").split(",")))


class Origin(socketserver.StreamRequestHandler):
    def handle(self):
        request = self.rfile.readline().split()
        if len(request) != 3:
            return
        while self.rfile.readline().strip():
            pass
        size = int(request[1].decode().removeprefix("/"))
        self.wfile.write(f"HTTP/1.1 200 OK\r\nContent-Length: {size}\r\n\r\n".encode())
        full_chunks, rest = divmod(size, len(BUFFER))
        for _ in range(full_chunks):
            self.wfile.write(BUFFER)
        self.wfile.write(BUFFER[:rest])
        self.rfile.read(1)


class Backend(socketserver.ThreadingTCPServer):
    daemon_threads = True
    request_queue_size = 256


def wait_tcp(process, port):
    until = time.monotonic() + 10
    while time.monotonic() < until:
        if process.poll() is not None:
            raise RuntimeError(f"process exited while waiting for port {port}")
        try:
            with socket.create_connection(("127.0.0.1", port), timeout=.1):
                return
        except OSError:
            time.sleep(.025)
    raise TimeoutError(f"process did not open port {port}")


@contextlib.contextmanager
def run(scratch, name, cpus, *args):
    log_path = scratch / f"{name}.log"
    with log_path.open("wb") as log:
        proc = subprocess.Popen(
            ["taskset", "-c", ",".join(map(str, sorted(cpus))), *map(str, args)],
            stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT,
            env={**os.environ, "GOMAXPROCS": str(len(cpus))},
        )
        try:
            yield proc
        except BaseException:
            print(f"--- {name} logs ---", file=sys.stderr)
            print(log_path.read_text(errors="replace")[-6000:], file=sys.stderr)
            raise
        finally:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(5)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()


def receive(sock, size):
    data = b""
    while len(data) < size:
        chunk = sock.recv(size - len(data))
        if not chunk:
            raise EOFError(f"connection closed after {len(data)} of {size} bytes")
        data += chunk
    return data


def socks_connect(sock):
    sock.sendall(b"\x05\x01\x00")
    if receive(sock, 2) != b"\x05\x00":
        raise RuntimeError("SOCKS5 authentication negotiation failed")
    sock.sendall(b"\x05\x01\x00\x01" + socket.inet_aton(DESTINATION) + struct.pack("!H", BACKEND_PORT))
    version, outcome, _, address_type = receive(sock, 4)
    if version != 5 or outcome:
        raise RuntimeError(f"SOCKS5 tunnel returned {outcome}")
    address_size = {1: 4, 4: 16}.get(address_type)
    if address_type == 3:
        address_size = receive(sock, 1)[0]
    if address_size is None:
        raise RuntimeError(f"unexpected SOCKS5 address type {address_type}")
    receive(sock, address_size + 2)


def begin_request(size):
    sock = socket.create_connection(("127.0.0.1", SING_CLIENT_PORT), timeout=12)
    try:
        socks_connect(sock)
        sock.sendall(f"GET /{size} HTTP/1.1\r\nHost: audit.example.test\r\n\r\n".encode())
        # Header arrives together with initial payload on some transports.
        header = bytearray()
        while b"\r\n\r\n" not in header and len(header) < 1024:
            chunk = sock.recv(256)
            if not chunk:
                break
            header += chunk
        status, sep, body = header.partition(b"\r\n\r\n")
        if not sep or not status.startswith(b"HTTP/1.1 200 "):
            raise RuntimeError("tunnel did not return an HTTP 200 from the fixture")
        return sock, body
    except BaseException:
        sock.close()
        raise


def request(size, keep=False):
    start = time.perf_counter_ns()
    sock, initial = begin_request(size)
    try:
        remainder = size - len(initial)
        if remainder < 0 or initial != b"x" * len(initial):
            raise RuntimeError("incorrect origin response payload")
        block = memoryview(bytearray(min(len(BUFFER), remainder)))
        while remainder:
            got = sock.recv_into(block[:remainder])
            if got == 0:
                raise EOFError("connection closed during response body")
            if block[got - 1] != ord("x"):
                raise RuntimeError("incorrect response byte")
            remainder -= got
        ms = (time.perf_counter_ns() - start) / 1e6
        if keep:
            return ms, sock
        return ms
    finally:
        if not keep or sys.exc_info()[0] is not None:
            sock.close()


def cpu_seconds(process):
    # Split after the command name, which can contain spaces.
    stat = pathlib.Path(f"/proc/{process.pid}/stat").read_text().rsplit(")", 1)[1].split()
    return (int(stat[11]) + int(stat[12])) / os.sysconf("SC_CLK_TCK")


def resources(process):
    root = pathlib.Path(f"/proc/{process.pid}")
    status = root.joinpath("status").read_text().splitlines()
    rss = next(line for line in status if line.startswith("VmRSS:")).split()[1]
    return {"rss_kib": int(rss), "fds": len(list(root.joinpath("fd").iterdir()))}


def clients(scratch, state):
    host = state["tls"]["host"]
    ca = str(scratch / "fixture/1/cert/ca.pem")
    reality, ws, anytls, hy2 = (state[key] for key in ("reality", "ws", "anytls", "hy2"))
    yield "reality", {
        "type": "vless", "server_port": reality["port"], "uuid": reality["uuid"],
        "flow": "xtls-rprx-vision", "tls": {
            "enabled": True, "server_name": host, "utls": {"enabled": True, "fingerprint": "chrome"},
            "reality": {"enabled": True, "public_key": reality["public_key"], "short_id": reality["short_id"]},
        },
    }
    yield "anytls", {
        "type": "anytls", "server_port": anytls["port"], "password": anytls["password"],
        "tls": {"enabled": True, "server_name": host, "certificate_path": ca},
    }
    yield "hy2", {
        "type": "hysteria2", "server_port": hy2["port"], "password": hy2["password"],
        "tls": {"enabled": True, "server_name": host, "certificate_path": ca},
        "obfs": {"type": "gecko", "password": hy2["obfs"],
                 "min_packet_size": hy2["cmin_pkt"], "max_packet_size": hy2["cmax_pkt"]},
    }
    yield "ws", {
        "type": "vless", "server_port": ws["port"], "uuid": ws["uuid"],
        "inet4_bind_address": CF_SOURCE,
        "transport": {"type": "ws", "path": ws["path"], "headers": {"Host": ws["host"]}},
    }


def deny_non_cf(state):
    from_loopback = f"GET {state['ws']['path']} HTTP/1.1\r\nHost: {state['ws']['host']}\r\n\r\n".encode()
    with socket.create_connection(("127.0.0.1", state["ws"]["port"]), timeout=2) as sock:
        sock.sendall(from_loopback)
        try:
            response = sock.recv(1)
        except ConnectionResetError:
            return
        if response:
            raise RuntimeError("ordinary loopback peer unexpectedly got a response from CF WS")


def trial(scratch, variant, name, config, dun, sing, round_no, design=None):
    config_path = scratch / f"client-{name}.json"
    config_path.write_text(json.dumps({
        "log": {"level": "warn"},
        "inbounds": [{"type": "mixed", "listen": "127.0.0.1", "listen_port": SING_CLIENT_PORT}],
        "outbounds": [{"tag": "tunnel", "server": "127.0.0.1", **config}],
    }))
    with run(scratch, f"{variant}-{name}-client", CLIENT_CPUS, scratch / "sing-box", "run", "-c", config_path) as client:
        wait_tcp(client, SING_CLIENT_PORT)
        cold = request(1)
        for _ in range(4):
            request(1)
        latency = sorted(request(1) for _ in range(40))

        with concurrent.futures.ThreadPoolExecutor(max_workers=HOLD_COUNT) as pool:
            before_hold = {"dun": resources(dun), "sing_box": resources(sing)}
            with contextlib.ExitStack() as held:
                for _, conn in pool.map(lambda _: request(1, keep=True), range(HOLD_COUNT)):
                    held.enter_context(conn)
                time.sleep(.2)
                at_hold = {"dun": resources(dun), "sing_box": resources(sing)}

            transfers = {}
            for count, mib in ((1, 128), (4, 32)):
                dun_start, box_start = cpu_seconds(dun), cpu_seconds(sing)
                if design is not None:
                    client_start, generator_start = cpu_seconds(client), time.process_time()
                start = time.perf_counter()
                stream_ms = list(pool.map(lambda _: request(mib << 20), range(count)))
                end = time.perf_counter()
                if design is not None:
                    generator_cpu, client_cpu = time.process_time() - generator_start, cpu_seconds(client) - client_start
                dun_cpu, box_cpu = cpu_seconds(dun) - dun_start, cpu_seconds(sing) - box_start
                transfers[str(count)] = {
                    "mib_per_s": round(count * mib / (end - start), 2),
                    "dun_cpu_ms_per_gib": round(dun_cpu * 1024000 / (count * mib), 2),
                    "sing_box_cpu_ms_per_gib": round(box_cpu * 1024000 / (count * mib), 2),
                }
                if design is not None:
                    transfers[str(count)].update({
                        "seconds": round(end - start, 6),
                        "stream_ms": [round(ms, 3) for ms in stream_ms],
                        "sing_client_cpu_ms_per_gib": round(client_cpu * 1024000 / (count * mib), 2),
                        "generator_cpu_ms_per_gib": round(generator_cpu * 1024000 / (count * mib), 2),
                    })

        result = {
            "variant": variant, "protocol": name, "round": round_no,
            "cold_ms": round(cold, 3), "latency_p50_ms": round(statistics.median(latency), 3),
            "latency_p95_ms": round(latency[math.ceil(.95 * len(latency)) - 1], 3),
            "before_hold": before_hold, "concurrent_connections": HOLD_COUNT, "at_hold": at_hold,
            "bulk": transfers,
        }
        if design is not None:
            result.update(design)
        print(json.dumps(result), flush=True)


def controlled_design(blocks):
    # Rotate which revision is repeated in a control pair and which revision
    # runs first in the adjacent comparison pair. Mix pair order before any
    # measurements so start order cannot be chosen based on an observed rate.
    if blocks % 4:
        raise ValueError("pair-control needs a multiple of four rounds")
    rng = random.Random(39681)
    plan = [(control, swapped) for control in ("baseline", "candidate")
            for swapped in (False, True)] * (blocks // 4)
    rng.shuffle(plan)
    control_first = [True, False] * (blocks // 2)
    rng.shuffle(control_first)
    for block, ((control, swapped), first) in enumerate(zip(plan, control_first), 1):
        comparison = ("candidate", "baseline") if swapped else ("baseline", "candidate")
        pairs = [("comparison", comparison), ("same_version", (control, control))]
        if first:
            pairs.reverse()
        for pair, (kind, variants) in enumerate(pairs, 1):
            for position, variant in enumerate(variants, 1):
                yield block, variant, {"pair": pair, "kind": kind, "position": position}


def protocol_trial(scratch, state, variant, name, config, round_no, design=None):
    with run(scratch, f"{variant}-dun", SERVER_CPUS, scratch / f"{variant}-dun", "serve") as dun:
        wait_tcp(dun, state["ws"]["port"])
        if name == "ws":
            deny_non_cf(state)
        with run(scratch, f"{variant}-sing", SERVER_CPUS, scratch / "sing-box", "run", "-c", scratch / f"{variant}.json") as sing:
            wait_tcp(sing, state["ws"]["inner"])
            trial(scratch, variant, name, config, dun, sing, round_no, design)


def main(scratch):
    interfaces = json.loads(subprocess.check_output(["ip", "-json", "link"]))
    if [link["ifname"] for link in interfaces] != ["lo"]:
        raise RuntimeError("protocol fixture requires an isolated network namespace with only lo")
    os.sched_setaffinity(0, CLIENT_CPUS)
    state = json.loads((scratch / "fixture/1/state.json").read_text())
    repeats = int(os.environ.get("DUN_AUDIT_PROTO_REPEATS", "5"))
    if repeats < 1:
        raise ValueError("benchmark must execute at least one pair of trials")
    protocols = dict(clients(scratch, state))
    if choice := os.environ.get("DUN_AUDIT_PROTO_ONLY"):
        protocols = {choice: protocols[choice]}
    paired = os.environ.get("DUN_AUDIT_PROTO_PAIR_CONTROL") == "1"
    if paired and len(protocols) != 1:
        raise ValueError("pair-control needs one protocol selected with DUN_AUDIT_PROTO_ONLY")
    print(f"# server cores {sorted(SERVER_CPUS)}, generator cores {sorted(CLIENT_CPUS)}, {repeats} repeats, offline loopback", flush=True)
    if paired:
        print(f"# {repeats} blocks, one adjacent upstream/helper pair and one same-version pair per block; seed 39681", flush=True)
    with Backend((DESTINATION, BACKEND_PORT), Origin) as backend:
        thread = threading.Thread(target=backend.serve_forever, daemon=True)
        thread.start()
        try:
            if paired:
                name, config = next(iter(protocols.items()))
                for block, variant, design in controlled_design(repeats):
                    protocol_trial(scratch, state, variant, name, config, block, design)
            else:
                for round_no in range(1, repeats + 1):
                    variants = ("baseline", "candidate") if round_no % 2 else ("candidate", "baseline")
                    for name, config in protocols.items():
                        for variant in variants:
                            protocol_trial(scratch, state, variant, name, config, round_no)
        finally:
            backend.shutdown()
            thread.join()


if __name__ == "__main__":
    main(pathlib.Path(sys.argv[1]))
