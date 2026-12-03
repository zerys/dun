"""Local-only process, request and cgroup measurements for run-audit.sh."""

import collections
import concurrent.futures
import contextlib
import http.client
import json
import os
import shutil
import signal
import socket
import ssl
import subprocess
import sys
import time
from pathlib import Path


BASE = Path('/etc/dun')
CLOCK = os.sysconf('SC_CLK_TCK')


class Latency:
    # Sixteen buckets per power of two, with a bound even for a stalled client.
    def __init__(self):
        self.buckets = collections.Counter()
        self.maximum = 0

    def record(self, nanoseconds):
        nanoseconds = min(nanoseconds, (1 << 40) - 1)
        shift = max(0, nanoseconds.bit_length() - 5)
        self.buckets[16 * shift + (nanoseconds >> shift)] += 1
        self.maximum = max(self.maximum, nanoseconds)

    def merge(self, other):
        self.buckets.update(other.buckets)
        self.maximum = max(self.maximum, other.maximum)

    def summary(self):
        count = sum(self.buckets.values())
        result = {'count': count, 'max_ms': round(self.maximum / 1e6, 3)}
        cursor = 0
        ranks = collections.deque((p, (p * count + 99) // 100) for p in (50, 95, 99))
        for bucket, n in sorted(self.buckets.items()):
            cursor += n
            while ranks and cursor >= ranks[0][1]:
                percent, _ = ranks.popleft()
                shift = max(0, bucket // 16 - 1)
                limit = ((bucket - 16 * shift + 1) << shift) - 1
                result[f'p{percent}_ms'] = round(min(limit, self.maximum) / 1e6, 3)
        return result


def emit(path, value):
    with path.open('a', encoding='utf-8') as out:
        out.write(json.dumps(value, sort_keys=True) + '\n')


def process(pid):
    proc = Path('/proc') / str(pid)
    fields = (proc / 'stat').read_text().rsplit(')', 1)[1].split()
    mem = {}
    for line in (proc / 'smaps_rollup').read_text().splitlines():
        name, _, value = line.partition(':')
        if name in ('Rss', 'Pss', 'Swap'):
            mem[name + 'KiB'] = int(value.split()[0])
    return dict(mem, CPU=(int(fields[11]) + int(fields[12])) / CLOCK,
                FDs=len(list((proc / 'fd').iterdir())), Threads=int(fields[17]))


def cgroup():
    # This mount is inherited from the Linux supervisor; cgroup limits still apply.
    line = next(s for s in Path('/proc/self/cgroup').read_text().splitlines() if s.startswith('0::'))
    path = Path('/sys/fs/cgroup') / line[3:].lstrip('/')
    result = {}
    for field in ('memory.max', 'memory.current', 'memory.peak', 'memory.swap.max', 'memory.swap.current', 'memory.events'):
        try:
            result[field] = (path / field).read_text().strip()
        except FileNotFoundError:
            pass
    return result


def telemetry(dun, file):
    previous = file.stat().st_size if file.exists() else 0
    os.kill(dun.pid, signal.SIGUSR1)
    for _ in range(150):
        if dun.poll() is not None:
            raise RuntimeError('dun exited while sampling telemetry')
        try:
            with file.open('r', encoding='utf-8') as log:
                log.seek(previous)
                return json.loads(log.readline())
        except (FileNotFoundError, json.JSONDecodeError):
            time.sleep(0.01)
    raise RuntimeError('dun did not report Go runtime telemetry')


def wait_ready(services, ports):
    for _ in range(100):
        if any(svc.poll() is not None for svc in services):
            raise RuntimeError('a fixture service exited before its listener was ready')
        try:
            for port in ports:
                with socket.create_connection(('127.0.0.1', port), 0.1):
                    pass
            return
        except OSError:
            time.sleep(0.05)
    raise RuntimeError('fixture listener did not become ready')


def direct_api_listening():
    # The fixture binds this endpoint to IPv4 loopback in a private namespace.
    port = f'{29443:04X}'
    for line in Path('/proc/net/tcp').read_text().splitlines()[1:]:
        fields = line.split()
        if fields[1].endswith(':' + port) and fields[3] == '0A':
            return True
    return False


def prepare(configs, users, api):
    for name in ('state.json', 'sing-box.json', 'users.json', 'cfip-wetest.json',
                 'user-api-https.json', 'user-api.sha256', '.config.lock'):
        (BASE / name).unlink(missing_ok=True)
    source = configs / str(users)
    shutil.copytree(source, BASE, dirs_exist_ok=True)
    if api != 'absent':
        shutil.copy2(configs / 'user-api-https.json', BASE)
    if api == 'enabled':
        shutil.copy2(configs / 'user-api.sha256', BASE)


def stop(service):
    if service.poll() is None:
        service.terminate()
    try:
        service.wait(timeout=5)
    except subprocess.TimeoutExpired:
        service.kill()
        service.wait(timeout=5)


def request_batch(deadline, i, configs, load, pause_seconds):
    creds = json.loads((configs / 'tokens.json').read_text())
    context = ssl.create_default_context(cafile=str(BASE / 'cert' / 'ca.pem'))
    sub = http.client.HTTPSConnection('127.0.0.1', 28443, timeout=3, context=context)
    api = http.client.HTTPSConnection('127.0.0.1', 29443, timeout=3, context=context)
    headers = {'Authorization': 'Bearer ' + creds['api'], 'Content-Type': 'application/json'}
    managed_sub = creds['sub_last'] if load == 'subscription' else creds['sub']
    managed = [
        (sub, 'managed-yaml', 'GET', '/subscriptions/' + managed_sub + '/clash', None, {}),
        (sub, 'managed-v2ray', 'GET', '/subscriptions/' + managed_sub + '/sub', None, {}),
    ]
    scenarios = managed if load == 'subscription' else [
        (api, 'status', 'POST', '/api/v1/users', b'{"action":"status"}', headers),
        (api, 'no-token', 'POST', '/api/v1/users', b'{"action":"status"}', {}),
        (api, 'bad-json', 'POST', '/api/v1/users', b'{"action":', headers),
        (api, 'over-limit', 'POST', '/api/v1/users', b'x' * 9000, headers),
        *managed,
        (sub, 'default-sub', 'GET', '/' + creds['default'] + '/sub', None, {}),
        (sub, 'missing-sub', 'GET', '/subscriptions/' + 'a' * 64 + '/sub', None, {}),
    ]
    counts = collections.Counter()
    latency = collections.defaultdict(Latency)
    try:
        while time.monotonic() < deadline:
            conn, name, method, url, body, hdr = scenarios[i % len(scenarios)]
            start = time.monotonic_ns()
            try:
                conn.request(method, url, body=body, headers=hdr)
                response = conn.getresponse()
                response.read()
                result = f'{name}-{response.status}'
            except (OSError, http.client.HTTPException) as error:
                result = f'{name}-{type(error).__name__}'
                conn.close()
            latency[result].record(time.monotonic_ns() - start)
            counts[result] += 1
            i += 1
            if pause_seconds:
                time.sleep(pause_seconds)
    finally:
        api.close()
        sub.close()
    return counts, latency


def check_https_fixtures(configs, load):
    creds = json.loads((configs / 'tokens.json').read_text())
    context = ssl.create_default_context(cafile=str(BASE / 'cert' / 'ca.pem'))
    with contextlib.closing(http.client.HTTPSConnection('127.0.0.1', 29443, timeout=3, context=context)) as api:
        api.request('POST', '/api/v1/users', b'{"action":"status"}',
                    {'Authorization': 'Bearer ' + creds['api'], 'Content-Type': 'application/json'})
        response = api.getresponse()
        body = json.loads(response.read())
        if response.status != 200 or len(body.get('users', [])) != 100:
            raise RuntimeError(f'HTTPS management fixture returned {response.status} or incorrect user count')
    with contextlib.closing(http.client.HTTPSConnection('127.0.0.1', 28443, timeout=3, context=context)) as sub:
        token = creds['sub_last'] if load == 'subscription' else creds['sub']
        sub.request('GET', '/subscriptions/' + token + '/clash')
        response = sub.getresponse()
        if response.status != 200 or not response.read():
            raise RuntimeError(f'HTTPS subscription fixture returned {response.status} or an empty profile')


def run_case(work, out, server_cpu, label, revision, users, api, seconds, workload=None):
    print(f'{label}: {seconds}s', flush=True)
    configs = work / 'configs'
    prepare(configs, users, api)
    log_path = work / (label + '.telemetry')
    env = dict(os.environ, DUN_PERF_TELEMETRY=str(log_path))
    profile_seconds = int(os.environ.get('DUN_PERF_PROFILE_SECONDS', '0')) if workload else 0
    if profile_seconds:
        if not 0 < profile_seconds < seconds - 3:
            raise RuntimeError('CPU profile must finish before the load test ends')
        profile_path = out / 'dun.cpu.pprof'
        profile_path.unlink(missing_ok=True)
        env['DUN_PERF_PROFILE_PATH'] = str(profile_path)
    services = []
    started = time.monotonic()
    with contextlib.ExitStack() as stack:
        try:
            for binary, args in [(revision, ['serve']), ('sing-box', ['run', '-c', str(BASE / 'sing-box.json')])]:
                log = stack.enter_context((work / f'{label}-{binary}.log').open('wb'))
                services.append(subprocess.Popen(['taskset', '-c', str(server_cpu), str(BASE / 'bin' / binary), *args],
                                                 stdin=subprocess.DEVNULL, stdout=log, stderr=log, env=env))
            dun, singbox = services
            wait_ready(services, [28442, 28443, 28444, 28446, 28447] + ([29443] if api == 'enabled' else []))
            time.sleep(2)
            if workload:
                load, workers, pause_ms = workload
                check_https_fixtures(configs, load)
            def sample(phase):
                # Sample the kernel counters before opening the telemetry output file.
                dun_proc = process(dun.pid)
                box_proc = process(singbox.pid)
                result = dict(case=label, users=users, api=api, phase=phase,
                              t=round(time.monotonic() - started, 4), dun=dun_proc, singbox=box_proc,
                              go=telemetry(dun, log_path), cgroup=cgroup())
                if not workload:
                    result['direct_api_listening'] = direct_api_listening()
                emit(out / 'process.jsonl', result)

            sample('start')
            if workload:
                start = time.monotonic()
                deadline = start + seconds
                with concurrent.futures.ThreadPoolExecutor(max_workers=workers) as pool:
                    futures = [pool.submit(request_batch, deadline, i, configs, load, pause_ms / 1000)
                               for i in range(workers)]
                    if profile_seconds:
                        time.sleep(2)
                        os.kill(dun.pid, signal.SIGUSR2)
                    while time.monotonic() < deadline:
                        time.sleep(max(0, min(30, deadline - time.monotonic())))
                        sample('load')
                    results = [f.result() for f in futures]
                elapsed = time.monotonic() - start
                counts = collections.Counter()
                latency = collections.defaultdict(Latency)
                for worker_counts, worker_latency in results:
                    counts.update(worker_counts)
                    for outcome, histogram in worker_latency.items():
                        latency[outcome].merge(histogram)
                subs = Latency()
                for name in ('managed-yaml-200', 'managed-v2ray-200'):
                    subs.merge(latency[name])
                if subscriptions := subs.summary()['count']:
                    subscription = dict(subs.summary(), requests_per_second=round(subscriptions / elapsed, 3))
                else:
                    subscription = {'count': 0, 'requests_per_second': 0.0}
                emit(out / 'requests.jsonl', dict(case=label, load=load, workers=workers, pause_ms=pause_ms,
                     seconds=round(elapsed, 6), target_seconds=seconds, counts=counts,
                     latency={key: item.summary() for key, item in latency.items() if item.buckets},
                     subscriptions=subscription))
                cooldown = int(os.environ.get('DUN_PERF_COOLDOWN_SECONDS', '46'))
                if cooldown > 0:
                    for proportion in (1 / 46, 15 / 46, 30 / 46):
                        time.sleep(cooldown * proportion)
                        sample('cooldown')
            else:
                for _ in range(3):
                    time.sleep(seconds / 3)
                    sample('idle')
        except Exception:
            for service, binary in zip(services, [revision, 'sing-box']):
                log = work / f'{label}-{binary}.log'
                print(log.read_text(errors='replace')[-2500:], file=sys.stderr)
            raise
        finally:
            for service in reversed(services):
                stop(service)


def main(args):
    work, out = map(Path, args[:2])
    server, client, idle, soak = map(int, args[2:6])
    load = args[6]
    workers, pause_ms = map(int, args[7:])
    if work.parent != Path('/var/tmp') or not work.name.startswith('dun-perf.') or not os.path.samefile(BASE, work / 'volume'):
        raise RuntimeError('run only through run-audit.sh with its private /etc/dun mount')
    os.sched_setaffinity(0, {client})
    for name in ('process.jsonl', 'requests.jsonl'):
        (out / name).unlink(missing_ok=True)
    if os.environ.get('DUN_PERF_SOAK_ONLY') != '1':
        idle_cases = [('helper', 1, 'absent'), ('helper', 100, 'absent'), ('helper', 100, 'configured-disabled')]
        if os.environ.get('DUN_PERF_IDLE_ONLY') != '1':
            idle_cases = [('upstream', 1, 'absent'), ('helper', 10, 'absent'), ('helper', 50, 'absent')] + idle_cases
        for revision, users, api in idle_cases:
            run_case(work, out, server, f'{revision}-{users}-{api}', revision, users, api, idle)
    if soak:
        label = 'helper-100-subscription' if load == 'subscription' else 'helper-100-soak'
        run_case(work, out, server, label, 'helper', 100, 'enabled', soak, (load, workers, pause_ms))


if __name__ == '__main__':
    main(sys.argv[1:])
