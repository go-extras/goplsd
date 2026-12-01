import subprocess
import sys
import time

from darwin_tree import DarwinTree


WORKER = '''
import sys, time
memory = bytearray(24 * 1024 * 1024)
for i in range(0, len(memory), 4096):
    memory[i] = 1
start = time.process_time_ns()
while time.process_time_ns() - start < 80_000_000:
    pass
print('ready', flush=True)
sys.stdin.readline()
'''
PARENT = f'''
import subprocess, sys
with subprocess.Popen([sys.executable, '-c', {WORKER!r}], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True) as worker:
    assert worker.stdout.readline().strip() == 'ready'
    print('ready', flush=True)
    sys.stdin.readline()
    worker.communicate('exit\\n', timeout=5)
print('reaped', flush=True)
sys.stdin.readline()
'''


def collect(tree, pid, *, memory):
    for _ in range(5):
        data = tree.sample({pid: 'fixture'}, memory=memory)
        if data is not None:
            return data
        time.sleep(.02)
    raise SystemExit('declined all attempts to sample the owned fixture')


def main():
    tree = DarwinTree()
    with subprocess.Popen([sys.executable, '-c', PARENT], stdin=subprocess.PIPE,
                          stdout=subprocess.PIPE, text=True) as parent:
        try:
            assert parent.stdout.readline().strip() == 'ready'
            live = collect(tree, parent.pid, memory=True)
            before = collect(tree, parent.pid, memory=False)
            assert live['processCount'] == 2
            assert before['cpuSeconds'] >= .08
            parent.stdin.write('reap\n')
            parent.stdin.flush()
            assert parent.stdout.readline().strip() == 'reaped'
            retired = collect(tree, parent.pid, memory=True)
            after = collect(tree, parent.pid, memory=False)
            assert retired['processCount'] == 1
            assert set(live['physicalFootprintByRoleBytes']) == {'fixture', 'fixture-descendants'}
            assert set(retired['physicalFootprintByRoleBytes']) == {'fixture'}
            for sample in (live, retired):
                assert sum(sample['physicalFootprintByRoleBytes'].values()) == sample['physicalFootprintBytes']
            assert live['physicalFootprintBytes'] - retired['physicalFootprintBytes'] >= 24 * 1024 * 1024
            assert abs(after['cpuSeconds'] - before['cpuSeconds']) < .03, (before, after)
            print('Observed', live['processCount'], 'live processes and',retired['processCount'],'after reap.')
            print(f'Child CPU transferred into parent accounting: {before["cpuSeconds"]:.6f}s -> {after["cpuSeconds"]:.6f}s.')
            print('Footprint fell by', round((live['physicalFootprintBytes'] - retired['physicalFootprintBytes']) / (1<<20), 2), 'MiB.')
        finally:
            parent.communicate('exit\n' if not parent.stdin.closed else None, timeout=5)


if __name__ == '__main__':
    main()
