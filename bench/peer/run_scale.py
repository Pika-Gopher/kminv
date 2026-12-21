#!/usr/bin/env python3
"""Run isolated WSL Zipfian scale tests against pinned KMinV revisions.

Example: python3 bench/peer/run_scale.py --rounds 3
Use --mib 16 --ops 100 --warmup 100 --rounds 1 for a short pilot.
Results are written to an ignored bench_scale_zipf_*.txt file in the repository.
"""
import argparse
import datetime
import hashlib
import io
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import tempfile
import threading
import time

ROOT = Path(__file__).resolve().parents[2]
PEER = ROOT / "bench" / "peer"
MIB = 1024 * 1024
GIB = 1024 * MIB


def host_free():
    # WSL's guest filesystem reports virtual capacity; the C: check is a
    # conservative host-space guard when the distro's VHD is on that drive.
    return shutil.disk_usage('/mnt/c').free


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--mib', type=int, default=7424)
    parser.add_argument('--ops', type=int, default=10000, help='operations per worker per fixed workload')
    parser.add_argument('--warmup', type=int, default=10000)
    parser.add_argument('--rounds', type=int, default=3)
    parser.add_argument('--workers', type=int, default=4)
    parser.add_argument('--min-host-free-gib', type=int, default=12)
    parser.add_argument('--peer', action='append', choices=['bitcask', 'bbolt', 'pebble'], default=[])
    args = parser.parse_args()
    if not (16 <= args.mib <= 8192 and 10 <= args.ops <= 1000000 and 1 <= args.warmup <= 1000000 and 1 <= args.rounds <= 10 and 1 <= args.workers <= 32 and args.min_host_free_gib >= 1):
        parser.error('invalid size, operation count, rounds, worker count, or free-space limit')
    reserve = args.min_host_free_gib * GIB
    if host_free() < 2 * args.mib * MIB + reserve:
        raise SystemExit('Not enough C: free space for the dataset, compaction copy, and safety reserve')
    stamp = datetime.datetime.now(datetime.timezone.utc).strftime('%Y%m%dT%H%M%S%fZ')
    output = ROOT / ('bench_scale_zipf_' + stamp + '.txt')
    env = os.environ.copy()
    env.update({'GOPROXY': 'off', 'KMINV_LARGE_ZIPF': '1', 'KMINV_LARGE_MIB': str(args.mib), 'KMINV_LARGE_OPS_PER_WORKER': str(args.ops), 'KMINV_LARGE_WARMUP': str(args.warmup), 'KMINV_LARGE_WORKERS': str(args.workers)})
    versions = [('v2.0.0', 'v2.0.0'), ('v2.1.0', 'v2.1.0'), ('v2.2.0', 'HEAD')]
    refs = {name: subprocess.check_output(['git', 'rev-parse', ref], cwd=ROOT, text=True).strip() for name, ref in versions}
    digests = {name: hashlib.sha256((PEER / name).read_bytes()).hexdigest() for name in ('scale_test.go', 'peer_test.go', 'go.mod', 'go.sum', 'run_scale.py')}
    go_version = subprocess.check_output(['go', 'version'], cwd=PEER, env=env, text=True).strip()
    kernel = subprocess.check_output(['uname', '-r'], text=True).strip()
    meta = ('WSL scale comparison; logical dataset bytes, not equal physical database size.\n'
            'Fixed seeds; four worker streams by default; warmup then Zipf reads and 95/5 mixed writes.\n'
            'Writes request synchronous durability; no cold-cache or power-loss claim.\n'
            'Compaction runs only for KMinV: v2.0 is stop-the-world, v2.1/v2.2 use paced online copy.\n'
            'Values share a pseudorandom template with key-specific first bytes; checks validate the entire value.\n'
            'C: free-space check assumes the WSL VHD resides there; it cannot detect all host usage.\n'
            'Go: ' + go_version + '\nKernel: ' + kernel + '\nRevisions: ' + repr(refs) + '\n'
            'Harness and dependency SHA-256: ' + repr(digests) + '\nArguments: ' + repr(vars(args)) + '\n\n')
    output.write_text(meta, encoding='utf-8')
    print('Results:', output, flush=True)
    print('Initial C: free: %.2f GiB' % (host_free()/GIB), flush=True)
    with tempfile.TemporaryDirectory(prefix='kminv-large-zipf-') as temp:
        temp = Path(temp)
        binaries = {}
        for name, ref in versions:
            source = temp / (name + '-source')
            source.mkdir()
            archive = subprocess.check_output(['git', 'archive', refs[name]], cwd=ROOT)
            with tarfile.open(fileobj=io.BytesIO(archive), mode='r:') as tf:
                tf.extractall(source, filter='data')
            module = temp / (name + '-bench')
            shutil.copytree(PEER, module)
            subprocess.run(['go', 'mod', 'edit', '-replace=kminv=' + str(source)], cwd=module, env=env, check=True)
            binary = temp / (name + '.test')
            print('Building', name, flush=True)
            subprocess.run(['go', 'test', '-c', '-o', str(binary)], cwd=module, env=env, check=True)
            binaries[name] = (binary, module)
        data_root = temp / 'data'
        data_root.mkdir()
        runenv = env.copy()
        runenv['TMPDIR'] = str(data_root)
        # Reverse alternating rounds so no version is always first.
        for round_index in range(args.rounds):
            order = [name for name, _ in versions]
            if round_index % 2:
                order.reverse()
            for label in order:
                run_one(output, label, 'kminv', round_index + 1, binaries[label], runenv, reserve)
        # Peer comparisons are optional and do not claim equivalent compaction.
        for peer in args.peer:
            for round_index in range(args.rounds):
                run_one(output, peer, peer, round_index + 1, binaries['v2.2.0'], runenv, reserve)
    print('Completed. Results:', output, flush=True)


def run_one(output, label, engine, round_number, binary_and_module, env, reserve):
    if host_free() < reserve:
        raise RuntimeError('C: free space fell below the safety reserve')
    binary, module = binary_and_module
    runenv = env.copy()
    runenv['KMINV_LARGE_ENGINE'] = engine
    print('\nRUN %s round %d; C: free %.2f GiB' % (label, round_number, host_free()/GIB), flush=True)
    with output.open('a', encoding='utf-8') as log:
        log.write('\n--- %s round %d ---\n' % (label, round_number))
        log.flush()
        proc = subprocess.Popen([str(binary), '-test.run=^TestLargeZipf$', '-test.v', '-test.count=1', '-test.timeout=45m'], cwd=module, env=runenv, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, bufsize=1)
        def read_output():
            for line in proc.stdout:
                print(line, end='', flush=True)
                log.write(line)
                log.flush()
        reader = threading.Thread(target=read_output)
        reader.start()
        last_status = time.monotonic()
        while proc.poll() is None:
            free = host_free()
            if free < reserve:
                print('Stopping benchmark: C: free space fell below the safety reserve.', flush=True)
                proc.terminate()
                try:
                    proc.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    proc.kill()
                break
            if time.monotonic() - last_status >= 30:
                print('Host C: free %.2f GiB' % (free/GIB), flush=True)
                last_status = time.monotonic()
            time.sleep(2)
        proc.wait()
        reader.join()
        log.write('RUN_EXIT code=%d C_free_bytes=%d\n' % (proc.returncode, host_free()))
        if proc.returncode:
            raise RuntimeError('%s round %d failed; earlier output is preserved in %s' % (label, round_number, output))


if __name__ == '__main__':
    try:
        main()
    except (OSError, subprocess.CalledProcessError, RuntimeError) as exc:
        print('Scale benchmark stopped:', exc, file=sys.stderr)
        sys.exit(1)
