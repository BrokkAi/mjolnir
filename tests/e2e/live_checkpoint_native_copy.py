#!/usr/bin/env python3
# Prototype for .agents/plans/live-delta-checkpoints.md Milestone 0
"""Paid live native-copy experiment; run only with --run-live on Linux.

Uses the existing profile names and an isolated instance. Native selection and
SQLite backup are performed by the accompanying checkpoint example, built with
`mbx build -p brokk-mj-checkpoint --example live_native_copy`.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import time
import tempfile
import tomllib
import uuid

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / 'scripts'))
import relay_control
INSTANCE = 'live-ckpt-proto'
PROFILES = {'claude': 'claude', 'codex': 'codex', 'kimi': 'kimi',
            'grok': 'grok', 'muse': 'muse', 'dsh': 'dsh',
            'ds8bit': 'opencode', 'gemini': 'antigravity',
            **{f'claude{i}': 'claude' for i in range(2, 8)}}
DEFAULT_PROFILES = ('claude', 'codex', 'kimi', 'grok', 'muse', 'dsh', 'ds8bit', 'gemini')
ENV = os.environ.copy()
for key in ('MJ_CONFIG_DIR', 'MJ_DATA_DIR', 'MJ_SESSION_ID', 'MJ_INSTANCE',
            'MJ_DAEMON_OWNER_PID', 'MJ_DAEMON_EXIT_WHEN_IDLE'):
    ENV.pop(key, None)
ENV['MJ_WORKER_BINARY'] = str(ROOT / 'target/debug/mj-worker')
ENV['MJOLNIR_NO_UPDATE_CHECK'] = '1'


def toml_value(value):
    if isinstance(value, bool):
        return str(value).lower()
    if isinstance(value, str):
        return json.dumps(value)
    if isinstance(value, (int, float)):
        return str(value)
    if isinstance(value, list):
        return '[' + ', '.join(map(toml_value, value)) + ']'
    if isinstance(value, dict):
        return '{' + ', '.join(json.dumps(k) + ' = ' + toml_value(v)
                               for k, v in value.items()) + '}'
    raise ValueError(f'unsupported TOML value {type(value)}')


def digest(path, size):
    h = hashlib.sha256()
    with path.open('rb') as f:
        while size:
            chunk = f.read(min(size, 1024 * 1024))
            if not chunk:
                break
            h.update(chunk)
            size -= len(chunk)
    return h.hexdigest()


def metadata(home, paths, previous, backup):
    result, sent = {}, 0
    for rel in paths:
        source = home / rel
        database = rel.endswith('.db')
        path = backup / rel if database else source
        s = path.stat()
        old = previous.get(rel)
        if old and 'inode' not in old:
            old = None
        if not old:
            classification, amount = 'new', s.st_size
        elif s.st_ino != old['inode']:
            classification, amount = 'replaced', s.st_size
        elif s.st_size < old['size']:
            classification, amount = 'truncated', s.st_size
        elif digest(path, old['size']) != old['sha256']:
            classification, amount = 'rewritten-in-place', s.st_size
        elif s.st_size > old['size']:
            classification, amount = 'appended-only', s.st_size - old['size']
        else:
            classification, amount = 'unchanged', 0
        result[rel] = {'inode': s.st_ino, 'size': s.st_size,
                       'sha256': digest(path, s.st_size),
                       'classification': classification, 'append_bytes': amount}
        if database:
            live = source.stat()
            result[rel]['source_inode'] = live.st_ino
            result[rel]['source_size'] = live.st_size
            result[rel]['source_sha256'] = digest(source, live.st_size)
            if old and 'source_size' in old:
                result[rel]['source_previous_prefix_sha256'] = digest(source, old['source_size'])
            result[rel]['sqlite_backup'] = True
        sent += amount
    for rel in previous.keys() - result.keys():
        result[rel] = {'classification': 'removed', 'size': 0, 'append_bytes': 0}
    return result, sent


def sqlite_pages(path):
    with path.open('rb') as stream:
        header = stream.read(100)
        if header[:16] != b'SQLite format 3\0':
            raise ValueError(f'not a SQLite database: {path}')
        size = int.from_bytes(header[16:18], 'big') or 65536
        if size == 1:
            size = 65536
        stream.seek(0)
        hashes = []
        while page := stream.read(size):
            if len(page) != size:
                raise ValueError(f'partial SQLite page: {path}')
            hashes.append(hashlib.sha256(page).digest())
    return size, hashes


def sqlite_delta(before, after):
    old_size, old = sqlite_pages(before)
    size, new = sqlite_pages(after)
    if old_size != size:
        raise ValueError('SQLite page size changed between backups')
    changed = sum(a != b for a, b in zip(old, new))
    appended = max(0, len(new) - len(old))
    return {'page_size': size, 'page_count': len(new), 'pages_changed': changed,
            'pages_appended': appended, 'pages_removed': max(0, len(old) - len(new)),
            'delta_bytes': (changed + appended) * size}


class Lab:
    def __init__(self, artifacts, reuse):
        self.artifacts = artifacts.resolve()
        self.artifacts.mkdir(mode=0o700, parents=True, exist_ok=False)
        self.trace = (self.artifacts / 'trace.jsonl').open('w', buffering=1)
        self.scratch = Path(tempfile.mkdtemp(prefix='mj-native-copy-snapshots-', dir='/mnt/optane/tmp'))
        self.config = Path.home() / '.config/mjolnir/instances' / INSTANCE
        self.data = Path.home() / '.local/share/mjolnir/instances' / INSTANCE
        if self.config.exists() or self.data.exists():
            if not reuse or not self.config.joinpath('config.toml').exists():
                raise RuntimeError('instance already exists; use --reuse-instance only for this test instance')
            self.sessions = []
            return
        source = tomllib.loads((Path.home() / '.config/mjolnir/config.toml').read_text())
        self.config.mkdir(parents=True, mode=0o700)
        content = 'version = 13\n[phone]\nenabled = true\nbind = "127.0.0.1:0"\ntailscale_detect = false\n[targets.localhost]\nkind = "bare"\n'
        for name in PROFILES:
            profile = source.get('profiles', {}).get(name)
            if not profile or not Path(profile['home']).exists():
                continue
            content += f'\n[profiles.{name}]\n'
            content += ''.join(f'{key} = {toml_value(value)}\n' for key, value in profile.items() if key != 'enabled')
        secrets_path = Path.home() / '.config/mjolnir/secrets.toml'
        if secrets_path.exists():
            source_secrets = tomllib.loads(secrets_path.read_text())
            names = set()
            def secret_names(value):
                if isinstance(value, dict):
                    if isinstance(value.get('from_secret'), str):
                        names.add(value['from_secret'])
                    for child in value.values():
                        secret_names(child)
                elif isinstance(value, list):
                    for child in value:
                        secret_names(child)
            for name in PROFILES:
                secret_names(source.get('profiles', {}).get(name, {}))
            selected = {name: source_secrets[name] for name in names if name in source_secrets}
            if selected:
                destination = self.config / 'secrets.toml'
                destination.write_text(''.join(f'{json.dumps(key)} = {toml_value(value)}\n'
                                               for key, value in selected.items()))
                os.chmod(destination, 0o600)
        (self.config / 'config.toml').write_text(content)
        os.chmod(self.config / 'config.toml', 0o600)
        self.sessions = []

    def record(self, event, value):
        self.trace.write(json.dumps({'time': time.time(), 'event': event, 'value': value}) + '\n')

    def cli(self, *args, check=True, timeout=300):
        p = subprocess.run([str(ROOT / 'target/debug/mj'), '--instance', INSTANCE, *args],
                           env=ENV, text=True, capture_output=True, timeout=timeout)
        self.record('cli', {'args': args, 'status': p.returncode, 'stdout': p.stdout, 'stderr': p.stderr})
        if check and p.returncode:
            raise RuntimeError(f'mj {args}: {p.stderr} {p.stdout}')
        return p.stdout

    def message(self, session, text):
        output = self.cli('message', '--session', session, '--command-id', uuid.uuid4().hex, '--json', text)
        return json.loads(output)

    def wait(self, session, check=True):
        return json.loads(self.cli('wait', '--session', session, '--timeout', '180', '--json', timeout=200, check=check))

    def select(self, kind, home, native, dest):
        dest.mkdir(mode=0o700)
        start = time.time()
        p = subprocess.run([str(ROOT / 'target/debug/examples/live_native_copy'), kind,
                            str(home), native, str(dest)], env=ENV, text=True,
                           capture_output=True, timeout=120)
        self.record('copy', {'start': start, 'end': time.time(), 'status': p.returncode,
                             'order': p.stdout.splitlines(), 'stderr': p.stderr})
        if p.returncode:
            raise RuntimeError('native selection failed: ' + p.stderr)
        return [str(path.relative_to(dest)) for path in dest.rglob('*') if path.is_file()]

    def run(self, profile, kind):
        project = Path(tempfile.mkdtemp(prefix='mj-native-copy-' + profile + '-', dir='/mnt/optane/tmp'))
        self.cli('workspaces', 'create', 'Live checkpoint prototype', '--json', check=False)
        created = json.loads(self.cli('new', '--workspace', 'Live checkpoint prototype',
            '--profile', profile, '--target', 'localhost', '--project-directory', str(project),
            '--review', 'off', '--subagents', 'none', '--no-project-memory',
            '--no-github-events', '--no-github-credentials', '--title', 'native-copy-' + profile,
            '--json'))
        session = created['session_id']
        self.sessions.append(session)
        root = self.data / 'workers' / session
        deadline = time.monotonic() + 180
        while not (root / 'control.sock').exists():
            rows = json.loads(self.cli('sessions', '--json'))['sessions']
            row = next((r for r in rows if r['id'] == session), {})
            if row.get('has_error'):
                raise RuntimeError('session launch failed: ' + str(row.get('error')))
            if time.monotonic() > deadline:
                rows = json.loads(self.cli('sessions', '--json'))['sessions']
                raise RuntimeError('relay state did not appear: ' + repr(next((r for r in rows if r['id'] == session), None)))
            time.sleep(.5)
        deadline = time.monotonic() + 180
        while time.monotonic() < deadline:
            rows = json.loads(self.cli('sessions', '--json'))['sessions']
            row = next((row for row in rows if row['id'] == session), {})
            if row.get('has_error'):
                raise RuntimeError('session launch failed: ' + str(row.get('error')))
            if row.get('is_idle') and row.get('chat_phase') == 'idle':
                break
            time.sleep(.5)
        else:
            raise RuntimeError('session did not become ready')
        if kind in ('codex', 'claude'):
            options = next((item for item in row.get('config_options', []) if item.get('key') == 'model'), {})
            markers = ('luna',) if kind == 'codex' else ('haiku', 'fable')
            choices = []
            for marker in markers:
                choices = [item for item in options.get('choices', [])
                           if marker in (item.get('value', '') + ' ' + item.get('name', '')).lower()]
                if choices:
                    break
            if not choices:
                raise RuntimeError(f'no {markers} model advertised by the profile')
            self.cli('set-config', '--session', session, '--key', 'model', '--value', choices[0]['value'], '--json')
        if kind == 'muse':
            options = next((item for item in row.get('config_options', []) if item.get('key') == 'model'), {})
            choice = next((item['value'] for item in options.get('choices', [])
                           if item.get('value') == 'muse-spark-1.3'), None)
            if choice:
                self.cli('set-config', '--session', session, '--key', 'model', '--value', choice, '--json')
        effort = next((item for item in row.get('config_options', []) if item.get('key') == 'effort'), {})
        available = {item.get('value') for item in effort.get('choices', [])}
        lowest = next((value for value in ('none', 'minimal', 'low') if value in available), None)
        if lowest:
            self.cli('set-config', '--session', session, '--key', 'effort', '--value', lowest, '--json', check=False)
        word = 'ZEPHYR' + uuid.uuid4().hex[:8].upper()
        self.message(session, f'Remember this exact word for a later question: {word}. Reply OK.')
        answer = self.wait(session)
        self.record('established', {'profile': profile, 'result': answer})
        state = relay_control.inspect_relay(root, Path(ENV['MJ_WORKER_BINARY']), 'summary')
        native = state['native_session_id']
        home = Path(json.loads((root / 'launch.json').read_text())['harness_home'])
        initial = self.scratch / f'{profile}-baseline'
        paths = self.select(kind, home, native, initial)
        previous, _ = metadata(home, paths, {}, initial)
        previous_snapshot = initial
        for turn in range(3):
            prompt = ('Run a shell command that prints 4096 characters, then reply OK.' if turn == 1
                      else 'Reply with exactly OK.')
            self.message(session, prompt)
            result = self.wait(session)
            snap = self.scratch / f'{profile}-turn-{turn}'
            paths = self.select(kind, home, native, snap)
            current, sent = metadata(home, paths, previous, snap)
            self.record('measurement', {'profile': profile, 'turn': turn, 'result': result,
                'files': current, 'append_bytes': sent,
                'total_bytes': sum(v['size'] for v in current.values()),
                'backup_sizes': {p: (snap / p).stat().st_size for p in paths if p.endswith('.db')}})
            for rel in paths:
                if rel.endswith('.db') and (previous_snapshot / rel).is_file():
                    self.record('sqlite-page-delta', {'profile': profile, 'turn': turn, 'path': rel,
                                **sqlite_delta(previous_snapshot / rel, snap / rel)})
            previous = current
            previous_snapshot = snap
        self.message(session, 'Run `sleep 120` using your shell tool, then say OK. Do it now.')
        # Require the shell sleep itself, not merely a running chat phase.
        pid = int((root / 'worker.pid').read_text())
        deadline = time.monotonic() + 90
        while time.monotonic() < deadline:
            descendants = descendants_of(pid)
            if any(Path(f'/proc/{p}/cmdline').exists() and b'sleep\x00120' in Path(f'/proc/{p}/cmdline').read_bytes() for p in descendants):
                break
            time.sleep(.25)
        else:
            raise RuntimeError('sleep 120 was not observed under worker')
        snap = self.scratch / f'{profile}-live'
        paths = self.select(kind, home, native, snap)
        self.cli('daemon', 'stop')
        kill_tree(pid)
        for rel in paths:
            target = home / rel
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(snap / rel, target)
            if rel.endswith('.db'):
                for suffix in ('-wal', '-shm'):
                    Path(str(target) + suffix).unlink(missing_ok=True)
        log = (self.artifacts / f'{profile}-fresh-worker.log').open('w')
        worker = subprocess.Popen([str(root / 'hel'), 'worker', 'run', '--root', str(root),
                                   '--config', str(root / 'launch.json')], env=ENV,
                                  stdout=log, stderr=subprocess.STDOUT, start_new_session=True)
        self.record('fresh-worker', {'old_pid': pid, 'pid': worker.pid})
        deadline = time.monotonic() + 90
        while time.monotonic() < deadline:
            if worker.poll() is not None:
                raise RuntimeError(f'fresh worker exited {worker.returncode}; see fresh-worker log')
            try:
                if (root / 'control.sock').exists() and int((root / 'worker.pid').read_text()) == worker.pid:
                    break
            except (OSError, ValueError, json.JSONDecodeError):
                pass
            time.sleep(.2)
        else:
            raise RuntimeError('fresh worker did not become ACP ready')
        # Attaching triggers the existing interrupted-turn continuation. Wait
        # for it, then interrupt it if still active so it cannot repeat sleep.
        self.cli('sessions', '--json')
        time.sleep(5)
        rows = json.loads(self.cli('sessions', '--json'))['sessions']
        row = next((item for item in rows if item['id'] == session), {})
        self.record('after-restart', {'profile': profile, 'session': row})
        if row.get('has_error'):
            raise RuntimeError('restart failed: ' + str(row.get('error')))
        if not row.get('is_idle'):
            if row.get('chat_phase') == 'running':
                self.cli('interrupt-turn', '--session', session, '--json', check=False)
            self.cli('stop-task', '--session', session, '--all', '--json', check=False)
            self.wait(session, check=False)
            deadline = time.monotonic() + 60
            while time.monotonic() < deadline:
                rows = json.loads(self.cli('sessions', '--json'))['sessions']
                row = next((item for item in rows if item['id'] == session), {})
                if row.get('is_idle'):
                    break
                time.sleep(.5)
            else:
                raise RuntimeError('continuation did not settle after interrupt')
        self.message(session, 'What exact word did I ask you to remember? Reply with the word only.')
        result = self.wait(session)
        transcript = json.loads(self.cli('transcript', '--session', session, '--json'))
        (self.artifacts / f'{profile}-transcript.json').write_text(json.dumps(transcript, indent=2))
        items = transcript.get('items', [])
        question_seq = max((item.get('seq', 0) for item in items
                            if item.get('role') == 'user' and 'What exact word did I ask' in item.get('text', '')), default=0)
        agent_text = ''.join(item.get('text', '') for item in items
                             if item.get('role') == 'agent' and item.get('seq', 0) > question_seq)
        self.record('recovery', {'profile': profile, 'word': word, 'result': result,
                                 'remembered': word in agent_text,
                                 'transcript': f'{profile}-transcript.json'})
        log.close()
        jsonl = [rel for rel in paths if rel.endswith('.jsonl')]
        if not jsonl:
            self.record('truncated-jsonl', {'profile': profile, 'result': 'not applicable: no selected plain JSONL'})
        else:
            # Prefer the conversation-named file. A supporting JSONL is still
            # reported by name, so its result is not mistaken for the primary log.
            selected = next((rel for rel in jsonl if native in rel), jsonl[0])
            raw = (snap / selected).read_bytes()
            complete_lines = raw.splitlines()
            valid = True
            for line in complete_lines:
                try:
                    json.loads(line)
                except (ValueError, UnicodeDecodeError):
                    valid = False
                    break
            self.record('jsonl-boundary', {'profile': profile, 'path': selected,
                        'ends_in_newline': raw.endswith(b'\n'), 'all_records_valid_json': valid,
                        'record_count': len(complete_lines)})
            original = raw.rstrip(b'\n')
            boundary = original.rfind(b'\n') + 1
            if boundary == 0 or len(original) - boundary < 2:
                self.record('truncated-jsonl', {'profile': profile, 'path': selected,
                                                'result': 'no complete last record to truncate'})
            else:
                truncated = original[:boundary + (len(original) - boundary) // 2]
                for label, data in (('truncated', truncated), ('trimmed', original[:boundary])):
                    try:
                        self.cli('daemon', 'stop')
                        old_pid = int((root / 'worker.pid').read_text())
                        kill_tree(old_pid)
                        for rel in paths:
                            target = home / rel
                            target.parent.mkdir(parents=True, exist_ok=True)
                            shutil.copy2(snap / rel, target)
                            if rel.endswith('.db'):
                                for suffix in ('-wal', '-shm'):
                                    Path(str(target) + suffix).unlink(missing_ok=True)
                        (home / selected).write_bytes(data)
                        with (self.artifacts / f'{profile}-{label}-worker.log').open('w') as probe_log:
                            probe = subprocess.Popen([str(root / 'hel'), 'worker', 'run', '--root', str(root),
                                '--config', str(root / 'launch.json')], env=ENV, stdout=probe_log,
                                stderr=subprocess.STDOUT, start_new_session=True)
                            deadline = time.monotonic() + 90
                            while time.monotonic() < deadline:
                                if probe.poll() is not None:
                                    raise RuntimeError(f'worker exited {probe.returncode}')
                                try:
                                    if int((root / 'worker.pid').read_text()) == probe.pid and (root / 'control.sock').exists():
                                        break
                                except (OSError, ValueError):
                                    pass
                                time.sleep(.2)
                            else:
                                raise RuntimeError('worker socket did not appear')
                            self.cli('sessions', '--json')
                            time.sleep(5)
                            rows = json.loads(self.cli('sessions', '--json'))['sessions']
                            row = next((item for item in rows if item['id'] == session), {})
                            if row.get('has_error'):
                                raise RuntimeError(str(row.get('error')))
                            if not row.get('is_idle'):
                                if row.get('chat_phase') == 'running':
                                    self.cli('interrupt-turn', '--session', session, '--json', check=False)
                                self.cli('stop-task', '--session', session, '--all', '--json', check=False)
                                self.wait(session, check=False)
                            current = relay_control.inspect_relay(root, Path(ENV['MJ_WORKER_BINARY']), 'summary')
                            if current.get('native_session_id') != native:
                                raise RuntimeError('native session identity changed during load')
                            question = f'In this {label} test, repeat the original remembered word only.'
                            self.message(session, question)
                            outcome = self.wait(session)
                            transcript = json.loads(self.cli('transcript', '--session', session, '--json'))
                            items = transcript.get('items', [])
                            qseq = max((item.get('seq', 0) for item in items if item.get('role') == 'user'
                                        and item.get('text') == question), default=0)
                            text = ''.join(item.get('text', '') for item in items
                                           if item.get('role') == 'agent' and item.get('seq', 0) > qseq)
                            self.record('truncated-jsonl', {'profile': profile, 'path': selected,
                                'case': label, 'remembered': word in text, 'outcome': outcome})
                    except Exception as error:
                        self.record('truncated-jsonl', {'profile': profile, 'path': selected,
                                                       'case': label, 'error': repr(error)})


def descendants_of(pid):
    parents = {}
    for entry in Path('/proc').iterdir():
        if not entry.name.isdigit():
            continue
        try:
            stat = (entry / 'stat').read_text().rsplit(')', 1)[1].split()
            parents[int(entry.name)] = int(stat[1])
        except (OSError, ValueError, IndexError):
            pass
    found, todo = set(), [pid]
    while todo:
        parent = todo.pop()
        children = {child for child, ppid in parents.items() if ppid == parent} - found
        found.update(children)
        todo.extend(children)
    return found


def kill_tree(pid):
    # Only signal process groups whose live members all belong to this worker.
    # A shared process group is a hard failure, never a reason to kill peers.
    owned = descendants_of(pid) | {pid}
    groups = set()
    for member in owned:
        try:
            groups.add(os.getpgid(member))
        except ProcessLookupError:
            pass
    members = {}
    for entry in Path('/proc').iterdir():
        if not entry.name.isdigit():
            continue
        try:
            process = int(entry.name)
            group = os.getpgid(process)
            if group in groups:
                members.setdefault(group, set()).add(process)
        except (OSError, ValueError):
            pass
    if any(group == os.getpgrp() or pids - owned for group, pids in members.items()):
        raise RuntimeError('worker shares a process group with an unrelated process; refusing SIGKILL')
    for group in groups:
        try:
            os.killpg(group, signal.SIGKILL)
        except ProcessLookupError:
            pass
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        alive = []
        for member in owned:
            try:
                state = Path(f'/proc/{member}/stat').read_text().rsplit(')', 1)[1].split()[0]
                if state != 'Z':
                    alive.append(member)
            except FileNotFoundError:
                pass
        if not alive:
            return
        time.sleep(.1)
    raise RuntimeError(f'worker processes survived SIGKILL: {alive}')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--run-live', action='store_true', required=True)
    parser.add_argument('--artifacts', type=Path, required=True)
    parser.add_argument('--profile', choices=PROFILES, action='append')
    parser.add_argument('--reuse-instance', action='store_true')
    args = parser.parse_args()
    lab = Lab(args.artifacts, args.reuse_instance)
    failures = []
    try:
        for name in args.profile or DEFAULT_PROFILES:
            try:
                lab.run(name, PROFILES[name])
            except Exception as error:
                failures.append(name)
                lab.record('failure', {'profile': name, 'error': repr(error)})
                for session in lab.sessions[-1:]:
                    worker_root = lab.data / 'workers' / session
                    for filename in ('worker.log', 'worker-startup.json', 'worker-exit.json', 'acp-supervisor.log'):
                        source = worker_root / filename
                        if source.is_file():
                            target = lab.artifacts / f'{name}-{session}-{filename}'
                            target.write_text(source.read_text(errors='replace')[-100000:])
    finally:
        for session in lab.sessions:
            lab.cli('destroy', '--session', session, '--json', check=False)
        deadline = time.monotonic() + 90
        while lab.sessions and time.monotonic() < deadline:
            try:
                rows = json.loads(lab.cli('sessions', '--json'))['sessions']
            except Exception as error:
                lab.record('cleanup-error', repr(error))
                break
            if not any(row['id'] in lab.sessions for row in rows):
                break
            time.sleep(.5)
        else:
            if lab.sessions:
                lab.record('cleanup-error', 'sessions did not disappear before daemon stop')
        daemon_file = lab.data / 'daemon.json'
        daemon_record = json.loads(daemon_file.read_text()) if daemon_file.exists() else {}
        lab.cli('daemon', 'stop', check=False)
        pid = daemon_record.get('pid')
        if isinstance(pid, int):
            deadline = time.monotonic() + 15
            while Path(f'/proc/{pid}').exists() and time.monotonic() < deadline:
                time.sleep(.1)
            lab.record('daemon-exit', {'pid': pid, 'exited': not Path(f'/proc/{pid}').exists()})
        shutil.rmtree(lab.scratch)
        lab.trace.close()
    return 1 if failures else 0


if __name__ == '__main__':
    sys.exit(main())
