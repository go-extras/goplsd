#!/usr/bin/env python3
"""Measure the direct version probe on a controlled Windows runner."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import shutil
import statistics
import subprocess
import tempfile
import time

import release


BUDGET_NS = 5_000_000_000
WORKERS = 4
ROUNDS = 3


def ms(value):
    return round(value / 1_000_000, 3)


def probe(binary, expected_digest, expected_version, environment):
    started = time.monotonic_ns()
    if release.digest(binary) != expected_digest:
        raise ValueError('Probe backend differs from the qualified archive')
    read_done = time.monotonic_ns()
    remaining_ns = BUDGET_NS - (read_done - started)
    if remaining_ns <= 0:
        return {'hashMs': ms(read_done - started), 'startMs': None, 'waitMs': None,
                'totalMs': ms(read_done - started), 'outcome': 'hash-deadline'}

    child = subprocess.Popen([binary, 'version'], env=environment, cwd=binary.parent,
                             stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    child_started = time.monotonic_ns()
    remaining_ns = BUDGET_NS - (child_started - started)
    timed_out = remaining_ns <= 0
    outcome = 'start-deadline' if timed_out else 'ok'
    try:
        if not timed_out:
            stdout, stderr = child.communicate(timeout=remaining_ns / 1_000_000_000)
            if child.returncode != 0 or (stdout + stderr).strip() != expected_version:
                outcome = 'unexpected-version-result'
    except subprocess.TimeoutExpired:
        timed_out = True
        outcome = 'wait-deadline'
    finally:
        wait_finished = time.monotonic_ns()
        if child.poll() is None:
            child.kill()
        if timed_out:
            child.communicate(timeout=5)

    return {'hashMs': ms(read_done - started), 'startMs': ms(child_started - read_done),
            'waitMs': ms(wait_finished - child_started), 'totalMs': ms(wait_finished - started),
            'cleanupMs': ms(time.monotonic_ns() - wait_finished), 'outcome': outcome}


def summarize(rows):
    fields = ('hashMs', 'startMs', 'waitMs', 'totalMs')
    summary = {'count': len(rows), 'outcomes': {name: sum(row['outcome'] == name for row in rows)
                                               for name in sorted({row['outcome'] for row in rows})}}
    for key in fields:
        values = [row[key] for row in rows if row[key] is not None]
        if values:
            summary[key] = {'median': round(statistics.median(values), 3), 'maximum': max(values)}
    return summary


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ('archive', 'output'):
        parser.add_argument(f'--{name}', type=Path, required=True)
    parser.add_argument('--sha256', required=True)
    args = parser.parse_args()
    if os.name != 'nt':
        parser.error('This experiment requires a Windows runner')
    output = args.output.resolve()
    environment = {'GOTELEMETRY': 'off', 'SYSTEMROOT': os.environ['SystemRoot']}
    with tempfile.TemporaryDirectory(prefix='goplsd-windows-probe-') as name:
        base = Path(name)
        package = base / 'package'
        release.extract_archive(args.archive, args.sha256, package)
        manifest = release.read_json(package / 'manifest.json')
        backend = package / 'bin' / 'gopls.exe'
        if (manifest['goos'], manifest['goarch']) != ('windows', 'amd64'):
            raise ValueError('Unexpected release target')
        expected_digest = manifest['backend']['binarySHA256']
        expected_version = ('golang.org/x/tools/gopls ' + manifest['backend']['variant']).encode()

        def run(binary):
            return probe(binary, expected_digest, expected_version, environment)

        observations = {'extracted-first': [run(backend)],
                        'warm-sequential': [run(backend) for _ in range(WORKERS * ROUNDS)],
                        'same-path-concurrent': [], 'fresh-path-concurrent': []}
        with ThreadPoolExecutor(max_workers=WORKERS) as pool:
            for round_number in range(ROUNDS):
                fresh = []
                for worker in range(WORKERS):
                    directory = base / f'copy-{round_number}-{worker}'
                    directory.mkdir()
                    fresh.append(Path(shutil.copyfile(backend, directory / backend.name)))
                cases = [('same-path-concurrent', [backend] * WORKERS), ('fresh-path-concurrent', fresh)]
                if round_number % 2:
                    cases.reverse()
                for case, binaries in cases:
                    observations[case].extend(pool.map(run, binaries))

    summary = {variant: summarize(rows) for variant, rows in observations.items()}
    report = {'source': manifest['revision'], 'backend': manifest['backend']['variant'],
              'budgetMs': ms(BUDGET_NS), 'workers': WORKERS, 'observations': observations, 'summary': summary}
    output.write_text(json.dumps(report, indent=2, sort_keys=True) + '\n', encoding='utf-8')
    print(json.dumps(summary, indent=2, sort_keys=True))


if __name__ == '__main__':
    main()
