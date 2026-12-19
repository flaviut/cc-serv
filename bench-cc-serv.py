#!/usr/bin/env python3
import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import json
import math
import os
from pathlib import Path
import random
import shlex
import shutil
import socket
import statistics
import subprocess
import sys
import tempfile
import time


HERE = Path(__file__).resolve().parent
ENV_KEYS = set('HOME PATH LANG LC_ALL LC_CTYPE CPATH C_INCLUDE_PATH CPLUS_INCLUDE_PATH '
               'OBJC_INCLUDE_PATH SOURCE_DATE_EPOCH GCC_EXEC_PREFIX COMPILER_PATH SDKROOT '
               'NIX_ENFORCE_PURITY NIX_ENFORCE_NO_NATIVE LD_LIBRARY_PATH'.split())
ENV_PREFIXES = ('NIX_CC_WRAPPER_TARGET_', 'NIX_BINTOOLS_WRAPPER_TARGET_',
                'NIX_CFLAGS_COMPILE', 'NIX_HARDENING_', 'NIX_LDFLAGS')


def capture(args):
    build = args.capture.resolve()
    timings = {}
    with (build / '.ninja_log').open() as log:
        for line in log:
            if line.startswith('#'):
                continue
            start, end, _, output, _ = line.rstrip('\n').split('\t')
            timings[output] = int(end) - int(start)

    db = subprocess.check_output([args.ninja, '-t', 'compdb'], cwd=build)
    jobs = []
    for entry in json.loads(db):
        output = entry['output']
        if not output.endswith('.o') or output not in timings:
            continue
        command = shlex.split(entry['command'])
        while command and Path(command[0]).name in ('ccache', 'cc-serv'):
            command.pop(0)
        if not command or not Path(command[0]).is_absolute():
            continue
        if not all(command.count(flag) == 1 for flag in ('-c', '-o', '-MF')):
            continue
        if any(arg.startswith(('@', '-fmodule', '-save-temps', '-gsplit-dwarf',
                               '-ftime-trace', '-fprofile', '-fdump-', '-MJ')) or
               arg in ('&&', '||', ';', '|', '>', '<', '--coverage', '-fstack-usage')
               for arg in command):
            continue
        if Path(entry['directory']).resolve() != build or not (build / entry['file']).is_file():
            continue
        obj = build / output
        if not obj.is_file():
            continue
        jobs.append(dict(source=entry['file'], output=output, ms=timings[output],
                         size=obj.stat().st_size, args=command))

    pinned = []
    for name in args.include:
        matches = [job for job in jobs if Path(job['source']).name == name]
        if len(matches) != 1:
            raise ValueError(f'{name}: expected one logged compile, found {len(matches)}')
        pinned.append(matches[0])
        jobs.remove(matches[0])
    jobs.sort(key=lambda job: (job['ms'], job['output']))
    count = args.count - len(pinned)
    if count < 0 or count > len(jobs):
        raise ValueError(f'{args.count}: cannot select that many jobs with the given pins')
    # Take a midpoint from each duration bucket, then mix the durations in replay order.
    sample = [jobs[(2 * i + 1) * len(jobs) // (2 * count)] for i in range(count)]
    random.Random(0).shuffle(sample)
    env = {key: value for key, value in os.environ.items()
           if key in ENV_KEYS or key.startswith(ENV_PREFIXES)}
    args.workload.parent.mkdir(parents=True, exist_ok=True)
    data = dict(build=str(build), env=env, jobs=pinned + sample)
    args.workload.write_text(json.dumps(data, indent=2) + '\n')
    print(f'Captured {args.count} compiles from {build / ".ninja_log"}: {args.workload}')


def running_daemon():
    try:
        pid = int(subprocess.check_output(
            ['systemctl', '--user', 'show', '-p', 'MainPID', '--value', 'cc-serv.service'],
            stderr=subprocess.DEVNULL, timeout=3))
        proc = Path('/proc') / str(pid)
        binary = Path(os.fsdecode((proc / 'cmdline').read_bytes().split(b'\0', 1)[0]))
        return binary if binary.is_absolute() and binary.is_file() else None
    except (OSError, ValueError, subprocess.SubprocessError):
        return None


def replay_compilers(jobs, runtime):
    bash = Path(shutil.which('bash')).resolve()
    # Preserve truncate's argv[0]: Nix coreutils may link it to a multicall binary.
    truncate = Path(shutil.which('truncate')).resolve().with_name('truncate')
    shim = runtime / 'cc-bench-compiler'
    compilers = {}
    for compiler in sorted({job['args'][0] for job in jobs}):
        # Keep compiler probes and preprocessing real; replace only code generation.
        # Store paths let cc-serv cache compiler IDs and make the shim visible in bwrap.
        shim.write_text(f'''#!{bash}
set -eu
for arg in "$@"; do
    if [[ $arg == -c ]]; then compile=1; fi
    if [[ $arg == -fpreprocessed ]]; then preprocessed=1; fi
done
if [[ ${{compile:-0}} == 0 ]]; then exec {shlex.quote(compiler)} "$@"; fi
while (($#)); do
    case "$1" in
        -o) obj=$2; shift ;;
        -MF) dep=$2; shift ;;
    esac
    shift
done
name=${{obj##*/}}
size=${{name%.o}}
{truncate} -s "${{size#*-}}" "$obj"
if [[ -n ${{dep:-}} ]]; then printf '%s:\\n' "$obj" > "$dep"; fi
if [[ ${{TMPDIR:-}} != /tmp ]]; then
    echo cc-bench:local
elif [[ ${{preprocessed:-0}} == 1 ]]; then
    echo cc-bench:preprocessed
else
    echo cc-bench:remote
fi
''')
        shim.chmod(0o755)
        compilers[compiler] = subprocess.check_output(['nix-store', '--add', shim], text=True).strip()
    return compilers


def start_process(stack, command, env, ready):
    proc = subprocess.Popen(command, env=env, stdout=subprocess.DEVNULL)

    def stop():
        if proc.poll() is not None:
            return
        proc.terminate()
        try:
            proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()

    stack.callback(stop)
    for _ in range(500):
        if proc.poll() is not None:
            raise ValueError(f'{command[1]} exited ({proc.returncode})')
        if ready():
            return proc
        time.sleep(0.01)
    raise ValueError(f'{command[1]} did not start')


def start_pair(stack, binary, runtime, env, slots):
    with socket.socket() as bound:
        bound.bind(('127.0.0.1', 0))
        address = bound.getsockname()
    host, port = address

    def listening():
        try:
            with socket.create_connection(address, timeout=0.1):
                return True
        except OSError:
            return False

    runtime.mkdir()
    worker = start_process(stack, [binary, 'worker', '-listen', f'{host}:{port}',
                                   '-cache', runtime / 'cache', '-jobs', str(slots)], env, listening)
    sock = runtime / 'daemon.sock'
    daemon = start_process(stack, [binary, 'daemon', '-socket', sock, '-worker',
                                   f'http://{host}:{port}'], env, sock.is_socket)
    return sock, daemon, worker


def batch(pool, data, scratch, binary, sock, compilers, timeout):
    env = dict(data['env'], CCACHE_DISABLE='1', CC_SERV_SOCKET=str(sock), TMPDIR=str(scratch))

    def compile_job(item):
        index, job = item
        command = [binary, compilers[job['args'][0]], *job['args'][1:]]
        paths = []
        for flag, ext in (('-o', '.o'), ('-MF', '.d')):
            path = scratch / f'{index}-{job["size"]}{ext}'
            path.unlink(missing_ok=True)
            command[command.index(flag) + 1] = str(path)
            paths.append(path)
        start = time.monotonic()
        run = subprocess.run(command, cwd=data['build'], env=env, timeout=timeout,
                             stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        elapsed = time.monotonic() - start
        routes = [line[9:] for line in run.stdout.decode(errors='replace').splitlines()
                  if line.startswith('cc-bench:')]
        if (run.returncode or len(routes) != 1 or not paths[0].is_file()
                or paths[0].stat().st_size != job['size'] or not paths[1].is_file()):
            raise ValueError(f"{job['source']}: replay failed ({run.returncode})\n"
                             + run.stdout.decode(errors='replace'))
        return elapsed, routes[0]

    start = time.monotonic()
    results = list(pool.map(compile_job, enumerate(data['jobs'])))
    wall = time.monotonic() - start
    elapsed, routes = zip(*sorted(results))
    return wall, elapsed[math.ceil(0.95 * len(elapsed)) - 1], routes


def scope_cpu_stat():
    # The cgroup counts children even when Bubblewrap does not propagate their CPU time.
    if os.environ.pop('CC_BENCH_CPU_SCOPE', None) is None:
        os.execvp('systemd-run', ['systemd-run', '--user', '--scope', '--quiet',
                                  '--expand-environment=no', '--setenv=CC_BENCH_CPU_SCOPE=1',
                                  '--', sys.executable, str(Path(__file__).resolve()), *sys.argv[1:]])
    for line in Path('/proc/self/cgroup').read_text().splitlines():
        if line.startswith('0::/'):
            return Path('/sys/fs/cgroup') / line[4:] / 'cpu.stat'
    raise ValueError('CPU accounting requires cgroup v2')


def total_cpu(stat):
    for key, value in map(str.split, stat.read_text().splitlines()):
        if key == 'usage_usec':
            return int(value) / 1_000_000
    raise ValueError(f'CPU usage missing from {stat}')


def replay(args):
    data = json.loads(args.workload.read_text())
    if not data['jobs']:
        raise ValueError('empty workload')
    baseline = args.baseline or running_daemon()
    modes = {'baseline': baseline.resolve(strict=True)} if baseline else {}
    modes['candidate'] = args.candidate.resolve(strict=True)
    cpu_stat = scope_cpu_stat()
    env = {k: v for k, v in os.environ.items() if not k.startswith('CC_SERV_')}
    print(f"{len(data['jobs'])} objects, -j{args.jobs}, {args.runs} timed runs per mode", flush=True)
    totals = {mode: [] for mode in modes}
    cpu_times = {mode: [] for mode in modes}
    with (tempfile.TemporaryDirectory(prefix='cc-bench-') as runtime,
          tempfile.TemporaryDirectory(prefix='.cc-bench-', dir=data['build']) as scratch,
          ThreadPoolExecutor(max_workers=args.jobs) as pool, ExitStack() as stack):
        runtime, scratch = Path(runtime), Path(scratch)
        compilers = replay_compilers(data['jobs'], runtime)
        pairs = {}
        for mode, binary in modes.items():
            print(f'{mode}: {binary}', flush=True)
            pairs[mode] = start_pair(stack, binary, runtime / mode, env, args.worker_slots)
            batch(pool, data, scratch, binary, pairs[mode][0], compilers, args.timeout)

        for index in range(args.runs):
            order = modes if index % 2 == 0 else reversed(modes)
            for mode in order:
                start_cpu = total_cpu(cpu_stat)
                wall, p95, routes = batch(pool, data, scratch, modes[mode], pairs[mode][0],
                                          compilers, args.timeout)
                cpu = total_cpu(cpu_stat) - start_cpu
                cpu_times[mode].append(cpu)
                totals[mode].append(wall)
                print(f'{index + 1} {mode}: {wall:.3f}s batch, {p95:.3f}s p95; {cpu:.2f}s total CPU; '
                      f'{routes.count("remote")} remote, {routes.count("preprocessed")} preprocessed, '
                      f'{routes.count("local")} local', flush=True)
        for mode, times in totals.items():
            print(f'{mode}: {statistics.median(times):.3f}s median batch', flush=True)
            print(f'{mode}: {statistics.median(cpu_times[mode]):.2f}s median total CPU', flush=True)


def main():
    parser = argparse.ArgumentParser(description='Replay logged Ninja jobs through cc-serv without code generation.')
    parser.add_argument('--workload', type=Path, default=HERE / '.bench/workload.json')
    parser.add_argument('--capture', type=Path, metavar='BUILD', help='capture from the build environment')
    parser.add_argument('--ninja', default='ninja')
    parser.add_argument('--count', type=int, default=88, help='objects to capture')
    parser.add_argument('--include', action='append', default=[], metavar='SOURCE', help='pin a source basename')
    parser.add_argument('-j', '--jobs', type=int, default=44)
    parser.add_argument('--runs', type=int, default=5)
    parser.add_argument('--timeout', type=int, default=300, help='per-object timeout in seconds')
    parser.add_argument('--baseline', type=Path, help='default: binary of the running user service')
    parser.add_argument('--candidate', type=Path, default=HERE / 'result/bin/cc-serv')
    parser.add_argument('--worker-slots', type=int, default=44, help='slots on each loopback worker')
    args = parser.parse_args()
    if min(args.count, args.jobs, args.runs, args.timeout, args.worker_slots) < 1:
        parser.error('counts and timeout must be positive')
    try:
        (capture if args.capture else replay)(args)
    except (OSError, ValueError, subprocess.SubprocessError) as exc:
        parser.exit(1, f'{exc}\n')


if __name__ == '__main__':
    main()
