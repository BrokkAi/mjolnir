"""Publish worker launches and select the persisted worker-root layout."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import subprocess
import uuid

STATE = 'worker-launch-state.json'
LAYOUTS = {
    False: {'settings': 'launch.json', 'startup': 'worker-startup.json', 'exit': 'worker-exit.json'},
    True: {'settings': 'worker-settings.json', 'startup': 'worker-fenced-startup.json', 'exit': 'worker-fenced-exit.json'},
}

def layout(root):
    return LAYOUTS[os.path.lexists(Path(root) / STATE)]

def remote_read(run, container, root, kind, check=True):
    legacy, fenced = LAYOUTS[False][kind], LAYOUTS[True][kind]
    script = 'if test -e "$1/$2" || test -L "$1/$2"; then cat "$1/$4"; else cat "$1/$3"; fi'
    return run(['podman', 'exec', container, 'sh', '-c', script, 'sh', root, STATE, legacy, fenced], check=check)

def argv(binary, root, settings, env=None, login_environment_ready=False):
    binary, root = str(binary), str(root)
    prefix = [binary, 'worker']
    def command(*args, input=None):
        return subprocess.run(prefix + list(args), input=input, stdout=subprocess.PIPE, check=True, env=env).stdout
    previous = json.loads(command('read-launch', '--root', root))
    operation = str(uuid.uuid4())
    build = command('build-id').decode().strip()
    data = Path(settings).read_bytes()
    result = command('publish-launch', '--root', root, '--operation-id', operation,
                     '--expected-revision', str(previous['revision']), '--expected-state', previous['state'],
                     '--build-id', build, '--settings-digest', hashlib.sha256(data).hexdigest(), input=data).decode().strip()
    if result != 'published':
        raise RuntimeError(f'launch publication returned {result!r}')
    record = json.loads(command('read-launch', '--root', root))
    if record['state'] != 'pending' or record['operation_id'] != operation:
        raise RuntimeError(f'published launch changed: {record!r}')
    return [binary] + (['--login-environment-ready'] if login_environment_ready else []) + ['worker', 'run', '--root', root, '--config', record['boot_inputs'], '--launch-id', operation, '--launch-revision', str(record['revision'])]

if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('--layout', choices=('settings', 'startup', 'exit'))
    parser.add_argument('binary')
    parser.add_argument('root')
    parser.add_argument('settings')
    args = parser.parse_args()
    if args.layout:
        print(layout(args.root)[args.layout])
        raise SystemExit(0)
    command = argv(args.binary, args.root, args.settings)
    os.execv(command[0], command)
