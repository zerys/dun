"""Summarize process and disk measurements produced by run-audit.sh."""

import collections
import json
import sys
from pathlib import Path


MIB = 1024 * 1024


def load(directory, name):
    path = directory / name
    return [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []


def cpu(first, last, name):
    length = last['t'] - first['t']
    return 100 * (last[name]['CPU'] - first[name]['CPU']) / length if length > 0 else 0


def row(sample):
    dun, box, runtime = (sample[key] for key in ('dun', 'singbox', 'go'))
    return (f"{dun['RssKiB'] / 1024:.2f} / {dun['PssKiB'] / 1024:.2f}; "
            f"{runtime['HeapAlloc'] / MIB:.2f} / {runtime['HeapInuse'] / MIB:.2f}; "
            f"{runtime['Goroutines']} / {dun['FDs']}; "
            f"{box['RssKiB'] / 1024:.2f} / {box['PssKiB'] / 1024:.2f}; {box['FDs']}")


def main(directory):
    cases = collections.defaultdict(list)
    for sample in load(directory, 'process.jsonl') + load(directory, 'soak-process.jsonl'):
        cases[sample['case']].append(sample)
    print('case: dun RSS/PSS MiB; heap alloc/inuse MiB; goroutines/FD; sing-box RSS/PSS MiB; FD')
    for name, samples in cases.items():
        first, last = samples[0], samples[-1]
        print(f'{name}: {row(last)}')
        if len(samples) > 1:
            print(f"  {last['t']-first['t']:.1f}s, mean CPU dun/sing-box "
                  f"{cpu(first, last, 'dun'):.3f}% / {cpu(first, last, 'singbox'):.3f}% of one CPU")
        listeners = [s['direct_api_listening'] for s in samples if 'direct_api_listening' in s]
        if listeners:
            print(f'  direct HTTPS listening in {sum(listeners)}/{len(listeners)} samples')
        load_samples = [s for s in samples if s['phase'] == 'load']
        if load_samples:
            print(f"  start: {row(first)}")
            print(f"  load CPU dun/sing-box {cpu(first, load_samples[-1], 'dun'):.3f}% / "
                  f"{cpu(first, load_samples[-1], 'singbox'):.3f}% of one CPU")
            for key, subkey in [('dun', 'RssKiB'), ('dun', 'PssKiB'), ('go', 'HeapAlloc'), ('go', 'Goroutines'), ('dun', 'FDs')]:
                values = [item[key][subkey] for item in load_samples]
                print(f'  load {key}.{subkey}: {min(values)}–{max(values)}')
            cg = last['cgroup']
            print(f"  cgroup limit+sweep: {cg}")
            print(f"  swap peak: {max(int(s['cgroup'].get('memory.swap.current', 0)) for s in samples) / MIB:.2f} MiB")

    for requests in load(directory, 'requests.jsonl'):
        total = sum(requests['counts'].values())
        print(f"{requests['case']}: {total} requests / {requests['seconds']}s "
              f"({total / requests['seconds']:.1f}/s): {requests['counts']}")
        subs = requests.get('subscriptions')
        if subs and subs['count']:
            print(f"  managed subscriptions: {subs['requests_per_second']:.2f}/s, "
                  f"p95 {subs['p95_ms']:.3f} ms, p99 {subs['p99_ms']:.3f} ms, "
                  f"max {subs['max_ms']:.3f} ms, count {subs['count']}")
        for outcome, item in sorted(requests.get('latency', {}).items()):
            print(f"  {outcome}: {item['count']} ({item['count'] / requests['seconds']:.2f}/s), "
                  f"p95 {item['p95_ms']:.3f} ms, p99 {item['p99_ms']:.3f} ms")

    disk = load(directory, 'disk.jsonl')
    pressure = load(directory, 'disk-pressure.jsonl')
    for event in disk + pressure:
        if event['step'] == 'low-space-refused':
            print(f"Low space refusal: {event['required_error']}; binary unchanged: {event['binary_unchanged']}")
    disk = [event for event in disk if event['step'] not in ('low-space', 'low-space-refused')]
    if disk:
        print(f"Disk initial free: {disk[0]['free_bytes'] / MIB:.2f} MiB")
        for iteration in sorted({item['iteration'] for item in disk} - {0}):
            baseline = next(item for item in reversed(disk) if item['iteration'] == iteration - 1)
            steps = [item for item in disk if item['iteration'] == iteration]
            peak = min(item['free_bytes'] for item in steps)
            print(f"  upgrade {iteration}: extra peak {(baseline['free_bytes'] - peak) / MIB:.2f} MiB; "
                  f"backups max {max(item['backups'] for item in steps)}, retained {steps[-1]['backups']}")


if __name__ == '__main__':
    main(Path(sys.argv[1]))
