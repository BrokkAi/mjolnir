#!/usr/bin/env python3
# End-to-end test for .agents/plans/live-delta-checkpoints.md (Milestones 1-4)
"""Live Podman loss and relocation with a real Codex profile.

Run outside the sandbox. Copies the live-ckpt configuration when the selected instance has none and uses the
codex profile; adds a temporary bundle and restores the configuration on exit.
The instance must be stopped before running. Evidence is kept in --output.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import signal
import socket
import subprocess
import tempfile
import time
import traceback
import urllib.request
import urllib.error

from mailbox_harnesses import Relay

import store_db

ROOT = Path(__file__).resolve().parents[2]
MJ = ROOT / 'go/bin/mj'
ENV = os.environ.copy()
for key in ('MJ_CONFIG_DIR', 'MJ_DATA_DIR', 'MJ_SESSION_ID', 'MJ_INSTANCE'):
    ENV.pop(key, None)

class Test:
    def __init__(self, output, instance):
        self.instance = instance
        self.data = Path.home() / '.local/share/mjolnir/instances' / instance
        self.config = Path.home() / '.config/mjolnir/instances' / instance / 'config.toml'
        self.output = output.resolve()
        self.output.mkdir(parents=True, exist_ok=True)
        self.sessions = []
        self.gitd = None
        self.original = None
        self.pid = None
        self.counter = 0
        self.failures = 0
        self.temp = None
        self.owns_instance = False

    def run(self, args, check=True, timeout=180, env=None):
        self.counter += 1
        p = subprocess.run([str(x) for x in args], env=env or ENV, text=True,
                           stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=timeout)
        (self.output / f'{self.counter:03}.log').write_text(
            f'$ {args!r}\nexit={p.returncode}\n{p.stdout}\n{p.stderr}\n')
        if check and p.returncode:
            raise RuntimeError(f'{args} exited {p.returncode}: {p.stderr} (log {self.counter:03}.log)')
        return p

    def mj(self, *args, **kw):
        return self.run([MJ, '--instance', self.instance, *args], **kw)

    def wait(self, f, label, timeout=120):
        end = time.monotonic() + timeout
        while time.monotonic() < end:
            result = f()
            if result:
                return result
            time.sleep(2)
        raise RuntimeError('timed out waiting for ' + label)

    def detail(self, sid):
        return json.loads(self.mj('sessions', '--session', sid, '--json').stdout)

    def store(self):
        return store_db.connect([MJ, '--instance', self.instance], ENV)

    def query(self, sql, sid):
        with self.store() as db:
            return db.execute(sql, (sid,)).fetchone()

    def setup(self):
        status = self.mj('daemon', 'status').stdout
        if 'stopped' not in status.lower():
            raise RuntimeError(f'{self.instance} daemon already running; refusing to take it over')
        self.owns_instance = True
        if not self.config.exists():
            self.config.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(Path.home() / '.config/mjolnir/instances/live-ckpt/config.toml', self.config)
        self.original = self.config.read_text()
        self.temp = Path(tempfile.mkdtemp(prefix='live-ckpt-', dir='/mnt/optane/tmp'))
        repo, bare = self.temp / 'repo', self.temp / 'origin.git'
        self.run(['git', 'init', '--bare', bare])
        self.run(['git', 'init', '-b', 'main', repo])
        self.run(['git', '-C', repo, 'config', 'user.name', 'Checkpoint Test'])
        self.run(['git', '-C', repo, 'config', 'user.email', 'checkpoint@example.invalid'])
        for name in ('committed.txt', 'dirty.txt'):
            (repo / name).write_text('original\n')
        self.run(['git', '-C', repo, 'add', 'committed.txt', 'dirty.txt'])
        self.run(['git', '-C', repo, 'commit', '-m', 'fixture'])
        self.run(['git', '-C', repo, 'remote', 'add', 'origin', str(bare)])
        self.run(['git', '-C', repo, 'push', '-u', 'origin', 'main'])
        self.run(['git', '--git-dir', bare, 'symbolic-ref', 'HEAD', 'refs/heads/main'])
        with socket.socket() as sock:
            sock.bind(('127.0.0.1', 0))
            port = sock.getsockname()[1]
        self.gitd = subprocess.Popen(['git', 'daemon', '--reuseaddr', '--export-all', '--base-path='+str(self.temp), '--listen=127.0.0.1', '--port='+str(port)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        self.run(['git', '-C', repo, 'remote', 'set-url', 'origin', f'git://127.0.0.1:{port}/origin.git'])
        conf = self.temp / 'containers.conf'
        conf.write_text(f'[network]\npasta_options = ["-T", "{port}"]\n')
        ENV['CONTAINERS_CONF'] = str(conf)
        self.config.write_text(self.original + f'\n[bundles.live_ckpt_test]\nprimary_repo = "origin"\n\n[[bundles.live_ckpt_test.repositories]]\nid = "origin"\nlocal = {json.dumps(str(repo))}\ndestination = "origin"\n')
        if '[[subagents.primary]]' not in self.original:
            with self.config.open('a') as config:
                config.write('\n[[subagents.primary]]\nmodel = "gpt-6-luna"\neffort = "low"\n')
        quota = json.loads(self.mj('quota', '--refresh', '--profile', 'codex', '--json', timeout=180).stdout)
        (self.output / 'quota.json').write_text(json.dumps(quota, indent=2))
        rows = quota['profiles']
        assert any(r.get('report') and not r['report'].get('error') and any(w.get('remaining_percent', 0) > 0 for w in r['report'].get('windows', [])) for r in rows), 'codex profile has no verified quota'
        status = self.mj('daemon', 'status').stdout
        self.pid = int(re.search(r'daemon (\d+)', status, re.I).group(1))
        workspace = self.mj('workspaces', 'create', 'live-ckpt-test').stdout.split()
        self.workspace_id = workspace[1]

    def new(self):
        prompt = ('Remember the secret phrase purple flamingo lantern. In committed.txt replace the contents with committed checkpoint marker, commit it with message checkpoint marker, then replace dirty.txt contents with uncommitted checkpoint marker without committing it. Do not edit anything else.')
        p = self.mj('new', '--workspace', 'live-ckpt-test', '--target', 'podman', '--bundle', 'live_ckpt_test', '--model', 'gpt-6-luna', '--effort', 'low', '--subagents', 'none', '--no-project-memory', '--no-github-events', '--no-github-credentials', '--json', prompt)
        sid = json.loads(p.stdout)['session_id']
        self.sessions.append(sid)
        self.mj('wait', '--session', sid, '--timeout', '180', timeout=200)
        container, = self.resources(sid, 'container')
        checkout = f'/workspace/{sid}/origin'
        log = self.run(['podman', 'exec', container, 'git', '-C', checkout, 'log', '-1', '--format=%s']).stdout
        diff = self.run(['podman', 'exec', container, 'git', '-C', checkout, 'diff']).stdout
        assert 'checkpoint marker' in log and 'uncommitted checkpoint marker' in diff, (log, diff)
        def published():
            detail = self.detail(sid)
            row = self.query('SELECT manifest_json FROM session_mirrors WHERE session_id=?', sid)
            if row and detail.get('live_checkpoint_published_at'):
                manifest = json.loads(row[0])
                if manifest.get('trigger') in ('turn_settled', 'refs_changed') and manifest.get('git', {}).get('type') == 'captured':
                    return manifest
        manifest = self.wait(published, 'mirror with captured Git')
        (self.output / (sid + '-manifest.json')).write_text(json.dumps(manifest, indent=2))
        assert 'origin' in manifest['repositories_covered']
        return sid

    def resources(self, sid, kind):
        p = self.run(['podman', kind, 'ls', '-aq' if kind == 'container' else '-q', '--filter', f'label=dev.mj.session={sid}'])
        names = p.stdout.split()
        for name in names:
            obj = json.loads(self.run(['podman', kind, 'inspect', name]).stdout)[0]
            labels = obj.get('Labels') or obj.get('Config', {}).get('Labels') or {}
            assert labels.get('dev.mj.session') == sid and labels.get('dev.mj.managed') == 'true', (name, labels)
        return names

    def lose(self, sid, volumes):
        containers = self.resources(sid, 'container')
        disks = self.resources(sid, 'volume')
        assert containers and disks, 'expected managed container and named volumes'
        self.run(['podman', 'container', 'rm', '-f', *containers])
        if volumes:
            self.run(['podman', 'volume', 'rm', *disks])
            assert not self.resources(sid, 'volume')
        assert not self.resources(sid, 'container')
        self.wait(lambda: self.detail(sid).get('state') == 'error', 'session error')

    def resumed(self, sid, target):
        status = self.mj('daemon', 'status').stdout
        match = re.search(r'daemon (\d+)', status, re.I)
        assert match, status
        resume_pid = int(match.group(1))
        p = self.mj('resume', '--session', sid, '--target', target, check=False)
        assert p.returncode == 0, p.stderr
        def done():
            d = self.detail(sid)
            if d.get('operation'):
                return None
            status = self.mj('daemon', 'status', check=False).stdout
            match = re.search(r'daemon (\d+)', status, re.I)
            if not match or int(match.group(1)) != resume_pid:
                raise RuntimeError('daemon exited during resume')
            if d['state'] == 'error':
                raise RuntimeError('resume failed: ' + str(d.get('error')))
            return d if d['state'] == 'running' and d.get('target_id') == target else None
        return self.wait(done, 'resume running')

    def recall(self, sid):
        p = self.mj('prompt', '--session', sid, '--timeout', '120', 'What secret phrase did I ask you to remember? Reply with just the phrase.', timeout=140)
        assert 'purple flamingo lantern' in p.stdout.lower(), p.stdout

    def system_notices(self, sid):
        notices = []
        cursor = 0
        while True:
            page = json.loads(self.mj('transcript', '--session', sid, '--role', 'system',
                                      '--after-seq', str(cursor), '--json').stdout)
            notices.extend(item['text'] for item in page['items'])
            next_cursor = page['next_after_seq']
            if next_cursor >= page['latest_seq'] or next_cursor <= cursor:
                return '\n'.join(notices)
            cursor = next_cursor

    def scenario(self, name, fn):
        try:
            fn()
            print(f'PASS {name}', flush=True)
        except Exception as e:
            self.failures += 1
            (self.output / (name + '-failure.txt')).write_text(traceback.format_exc())
            print(f'FAIL {name}: {e}', flush=True)

    def loss(self):
        sid = self.new()
        self.lose(sid, True)
        self.resumed(sid, 'local')
        notice = self.system_notices(sid)
        assert 'container' in notice.lower() and ('drop' in notice.lower() or 'remov' in notice.lower()), notice
        row = self.query('SELECT e.placement_json FROM environments e JOIN environment_bindings b ON b.environment_id=e.environment_id WHERE b.session_id=?', sid)
        checkout = json.loads(row[0])['managed_worktree']['worktree_root']
        assert 'checkpoint marker' in self.run(['git', '-C', checkout, 'log', '-1', '--format=%s']).stdout
        assert 'uncommitted checkpoint marker' in self.run(['git', '-C', checkout, 'diff']).stdout
        self.recall(sid)
        temp = self.data / 'mirror-archive-temp'
        assert not list(temp.glob('mirror-*')), list(temp.glob('mirror-*'))

    def retained(self):
        sid = self.new()
        self.lose(sid, False)
        self.resumed(sid, 'podman')
        container, = self.resources(sid, 'container')
        path = f'/workspace/{sid}/origin/dirty.txt'
        assert 'uncommitted checkpoint marker' in self.run(['podman', 'exec', container, 'cat', path]).stdout
        self.recall(sid)

    def move(self):
        sid = self.new()
        p = self.mj('move', '--session', sid, '--target', 'local', '--yes', check=False, timeout=240)
        assert p.returncode == 0, p.stderr
        self.wait(lambda: self.detail(sid).get('target_id') == 'local' and self.detail(sid).get('state') == 'running', 'move completion', 180)
        notice = p.stdout + p.stderr + self.system_notices(sid)
        assert 'container' in notice.lower() and ('drop' in notice.lower() or 'remov' in notice.lower()), notice

    def suspend(self):
        for target in ('podman', 'local'):
            sid = self.new()
            container, = self.resources(sid, 'container')
            checkout = f'/workspace/{sid}/origin'
            git = ['podman', 'exec', container, 'git', '-C', checkout]
            commit = self.run([*git, 'rev-parse', 'HEAD']).stdout.strip()
            assert commit != self.run([*git, 'rev-parse', 'origin/main']).stdout.strip()
            tree = self.run([*git, 'rev-parse', 'HEAD^{tree}']).stdout.strip()
            ref = f'refs/mj/reviewed/{tree}'
            self.run([*git, 'update-ref', ref, commit])
            self.mj('suspend', '--session', sid, timeout=240)
            self.wait(lambda: self.detail(sid).get('state') == 'suspended', 'suspend completion', 180)
            detail = self.detail(sid)
            assert not detail.get('checkpoint'), detail
            assert not self.query('SELECT session_id FROM session_checkpoints WHERE session_id=?', sid)
            archives = list((self.data / 'sessions').glob(f'{sid}-*-archive-*'))
            assert not archives, archives
            seal = self.query('SELECT m.generation, s.generation FROM session_mirrors m '
                              'JOIN session_mirror_seals s ON s.session_id=m.session_id '
                              'WHERE m.session_id=?', sid)
            (self.output / f'{sid}-suspend-{target}.json').write_text(
                json.dumps({'detail': detail, 'seal': seal, 'archives': list(map(str, archives)),
                            'commit': commit, 'review_ref': ref}, indent=2))
            assert seal and seal[0] == seal[1], seal
            self.resumed(sid, target)
            if target == 'podman':
                container, = self.resources(sid, 'container')
                git = ['podman', 'exec', container, 'git', '-C', checkout]
            else:
                row = self.query('SELECT e.placement_json FROM environments e JOIN environment_bindings b '
                                 'ON b.environment_id=e.environment_id WHERE b.session_id=?', sid)
                checkout = json.loads(row[0])['managed_worktree']['worktree_root']
                git = ['git', '-C', checkout]
            assert self.run([*git, 'rev-parse', 'HEAD']).stdout.strip() == commit
            assert 'uncommitted checkpoint marker' in self.run([*git, 'diff']).stdout
            assert self.run([*git, 'rev-parse', ref]).stdout.strip() == commit
            self.recall(sid)
            notices = self.system_notices(sid)
            assert 'Restored from the live checkpoint taken at' not in notices, notices
            print(f'PASS suspend -> {target}', flush=True)

    def local_session(self, directory, prompt, *options):
        p = self.mj('new', '--workspace', 'live-ckpt-test', '--target', 'local',
                    '--project-directory', str(directory), '--model', 'gpt-6-luna',
                    '--effort', 'low', '--no-project-memory', '--no-github-events',
                    '--no-github-credentials', '--json', *options, prompt)
        sid = json.loads(p.stdout)['session_id']
        self.sessions.append(sid)
        self.mj('wait', '--session', sid, '--timeout', '180', timeout=200)
        return sid

    def sealed_suspend(self, sid):
        self.mj('suspend', '--session', sid, timeout=240)
        self.wait(lambda: self.detail(sid).get('state') == 'suspended', 'suspend completion', 180)
        detail = self.detail(sid)
        assert not detail.get('checkpoint'), detail
        assert not self.query('SELECT session_id FROM session_checkpoints WHERE session_id=?', sid)
        archives = list((self.data / 'sessions').glob(f'{sid}-*-archive-*'))
        assert not archives, archives
        row = self.query('SELECT m.generation, s.generation, m.manifest_json FROM session_mirrors m '
                         'JOIN session_mirror_seals s ON s.session_id=m.session_id WHERE m.session_id=?', sid)
        assert row and row[0] == row[1], row
        manifest = json.loads(row[2])
        (self.output / f'{sid}-sealed.json').write_text(json.dumps(
            {'detail': detail, 'generation': row[0], 'manifest': manifest}, indent=2))
        return manifest

    def directory_files(self, directory):
        # Git's administrative files can change when the worker exits; compare
        # the user's files, including untracked and ignored files, byte for byte.
        return {str(p.relative_to(directory)): hashlib.sha256(p.read_bytes()).hexdigest()
                for p in directory.rglob('*') if p.is_file() and '.git' not in p.relative_to(directory).parts
                and '.mj' not in p.relative_to(directory).parts}

    def raw_suspend(self):
        repo = self.temp / 'repo'
        sid = self.local_session(repo, 'Remember the secret phrase purple flamingo lantern. Reply ready.', '--subagents', 'none')
        (repo / 'committed.txt').write_text('raw unpushed commit\n')
        self.run(['git', '-C', repo, 'add', 'committed.txt'])
        self.run(['git', '-C', repo, 'commit', '-m', 'raw checkpoint marker'])
        commit = self.run(['git', '-C', repo, 'rev-parse', 'HEAD']).stdout.strip()
        assert commit != self.run(['git', '-C', repo, 'rev-parse', 'origin/main']).stdout.strip()
        (repo / 'dirty.txt').write_text('raw tracked edit\n')
        (repo / 'untracked.txt').write_text('raw untracked file\n')
        before = self.directory_files(repo)
        manifest = self.sealed_suspend(sid)
        assert manifest['git']['type'] == 'captured', manifest
        assert self.directory_files(repo) == before
        assert self.run(['git', '-C', repo, 'rev-parse', 'HEAD']).stdout.strip() == commit
        self.resumed(sid, 'local')
        assert self.run(['git', '-C', repo, 'rev-parse', 'HEAD']).stdout.strip() == commit
        assert (repo / 'dirty.txt').read_text() == 'raw tracked edit\n'
        self.recall(sid)

    def originless_restart(self, used=True, clear=False):
        repo = self.temp / 'repo'
        endpoint = json.loads((self.data / 'api-endpoint.json').read_text())
        def api(path, body):
            request = urllib.request.Request('http://' + endpoint['address'] + path,
                data=json.dumps(body).encode(), method='POST',
                headers={'Authorization': 'Bearer ' + endpoint['token'], 'Content-Type': 'application/json'})
            try:
                with urllib.request.urlopen(request, timeout=180) as reply:
                    return json.loads(reply.read() or b'null')
            except urllib.error.HTTPError as error:
                raise RuntimeError(f'API {path}: {error.code}: {error.read().decode()}') from error
        created = api('/api/v1/sessions/create', {
            'workspace_id': self.workspace_id, 'profile_id': 'codex', 'bundle_id': 'live_ckpt_test',
            'target_template_id': 'local', 'project_directory': str(repo),
            'create_managed_worktree': False, 'additional_mounts': [], 'resource_allocation': None,
            'title': 'originless restart', 'session_title_override': None,
            'initial_prompt': None, 'subagents': {'mode': 'none'}, 'no_project_memory': True,
            'no_github_events': True, 'no_github_credentials': True,
        })
        sid = created['session']['id']
        self.sessions.append(sid)
        api(f'/api/v1/sessions/{sid}/create/wait', {})
        self.mj('wait', '--session', sid, '--timeout', '180', timeout=200)
        if used:
            self.mj('prompt', '--session', sid, '--timeout', '120',
                    'Remember the phrase blue otter lantern. Reply ready.', timeout=140)
        def capture_native_identity(label, require_used=False):
            def read():
                row = self.query('SELECT manifest_json FROM session_mirrors WHERE session_id=?', sid)
                if not row:
                    return None
                manifest = json.loads(row[0])
                fields = next((f for f in manifest['files'] if f['path'] == 'fields.json'), None)
                if not fields:
                    return None
                try:
                    value = json.loads((self.data / 'session-mirrors' / sid / fields['storage']).read_text())
                    if require_used and (value.get('native_use_evidence') or {}).get('usage') != 'used':
                        return None
                    return value
                except FileNotFoundError:
                    return None
            fields = self.wait(read, 'native identity in live mirror')
            stored = self.query('SELECT native_session_id FROM sessions WHERE session_id=?', sid)
            with (self.output / 'native-identities.jsonl').open('a') as evidence:
                evidence.write(json.dumps({'stage': label, 'stored': stored[0],
                                           'worker': fields.get('native_use_evidence')}) + '\n')
        capture_native_identity('before-restart', require_used=used)
        original_native, = self.query('SELECT native_session_id FROM sessions WHERE session_id=?', sid)
        if clear:
            # Hard-won: #1767: context clear left the stored identity stale across worker replacement.
            api(f'/api/v1/sessions/{sid}/prompt', {'text': '/clear'})
            target = self.query('SELECT kind, mj_path(workspace) FROM session_targets WHERE session_id=?', sid)
            assert target and target[0] == 'local-bare', target
            worker_root = Path(target[1])
            def cleared_native():
                previous_directory = Path.cwd()
                try:
                    # A relative Unix socket path also works in long instance directories.
                    os.chdir(worker_root)
                    relay = Relay(Path('control.sock'))
                    relay.request('hello', {'controller_version': 'restart-test',
                                            'supported': {'min': 1, 'max': 4294967295}})
                    state = relay.request('status')['data']
                finally:
                    os.chdir(previous_directory)
                native = state.get('native_session_id')
                return native if native and native != original_native and state.get('acp_ready') else None
            clear_native = self.wait(cleared_native, 'new native identity after context clear', 180)
            self.mj('prompt', '--session', sid, '--timeout', '120',
                    'Reply with exactly: ready after clear', timeout=140)
            assert self.query('SELECT native_session_id FROM sessions WHERE session_id=?', sid)[0] == original_native

        remotes = self.run(['git', '-C', repo, 'remote']).stdout.splitlines()
        if 'origin' in remotes:
            self.run(['git', '-C', repo, 'remote', 'remove', 'origin'])
        (repo / 'dirty.txt').write_text('originless tracked edit\n')
        (repo / 'untracked.txt').write_text('originless untracked file\n')
        before = self.directory_files(repo)
        self.mj('restart', '--session', sid, timeout=240)
        def restarted():
            detail = self.detail(sid)
            if detail.get('state') == 'error':
                raise RuntimeError('Restart failed: ' + str(detail.get('error')))
            return detail if detail.get('state') == 'running' and not detail.get('operation') else None
        self.wait(restarted, 'originless Restart', 180)
        capture_native_identity('after-restart')
        replacement_native, = self.query('SELECT native_session_id FROM sessions WHERE session_id=?', sid)
        if clear:
            assert replacement_native == clear_native
        else:
            assert (replacement_native == original_native) == used
        assert self.directory_files(repo) == before
        if clear:
            # Hard-won: #1767: an abandoned boot must settle after daemon startup.
            status = self.mj('daemon', 'status').stdout
            match = re.search(r'daemon (\d+)', status, re.I)
            assert match, status
            daemon_pid = int(match.group(1))
            self.mj('daemon', 'stop', timeout=90)
            def daemon_exited():
                try:
                    os.kill(daemon_pid, 0)
                    return False
                except ProcessLookupError:
                    return True
            self.wait(daemon_exited, 'daemon PID exit', 30)
            with self.store() as db:
                target = db.execute('SELECT kind, mj_path(workspace) FROM session_targets WHERE session_id=?', (sid,)).fetchone()
                assert target and target[0] == 'local-bare', target
                worker_root = target[1]
                db.execute('UPDATE sessions SET native_session_id=? WHERE session_id=?', (original_native, sid))
                db.execute("INSERT INTO worker_restart_intents(session_id, operation_id, target_json, desired_build, phase) VALUES (?, ?, ?, '', 'awaiting_readiness')",
                           (sid, 'fixture-interrupted-restart', json.dumps({'kind': 'local-bare', 'worker_root': worker_root})))
            def recovered():
                detail = self.detail(sid)
                if detail.get('state') == 'error':
                    raise RuntimeError('Restart recovery failed: ' + str(detail.get('error')))
                if detail.get('state') != 'running' or detail.get('operation'):
                    return None
                if self.query('SELECT operation_id FROM worker_restart_intents WHERE session_id=?', sid):
                    return None
                return self.query('SELECT native_session_id FROM sessions WHERE session_id=?', sid)[0] == clear_native
            self.wait(recovered, 'automatic restart recovery', 180)
        assert self.query('SELECT generation FROM session_suspend_generations WHERE session_id=?', sid) is None
        assert self.query('SELECT operation_id FROM session_restart_intents WHERE session_id=?', sid) is None
        prompt = ('What phrase did I ask you to remember? Reply with only the phrase.' if used and not clear
                  else 'Reply with exactly: restart is working')
        response = self.mj('prompt', '--session', sid, '--timeout', '120', prompt, timeout=140)
        assert ('blue otter lantern' if used and not clear else 'restart is working') in response.stdout.lower(), response.stdout
        capture_native_identity('after-prompt')
        manifest = self.sealed_suspend(sid)
        assert manifest['git']['type'] == 'retained', manifest
        assert not any(f['path'].startswith('git/') for f in manifest['files']), manifest
        assert self.directory_files(repo) == before
        self.resumed(sid, 'local')
        assert self.directory_files(repo) == before

    def plain_suspend(self):
        directory = self.temp / 'plain'
        directory.mkdir()
        (directory / 'sentinel.txt').write_text('plain directory contents\n')
        sid = self.local_session(directory, 'Remember the secret phrase purple flamingo lantern. Reply ready.', '--subagents', 'none')
        before = self.directory_files(directory)
        manifest = self.sealed_suspend(sid)
        assert not manifest['repositories_covered'], manifest
        assert not any(f['path'].startswith('git/') for f in manifest['files']), manifest
        assert any(f['path'].startswith('native/') for f in manifest['files']), manifest
        assert self.directory_files(directory) == before
        self.resumed(sid, 'local')
        self.recall(sid)

    def suspend_subagents(self):
        prompt = ('Remember the secret phrase purple flamingo lantern. Spawn one Mjolnir '
                  'orchestrator named checkpoint-child on target podman. Tell it to run '
                  '`sleep 600` in a shell tool call, then hand back. After spawning, '
                  'finish your turn immediately; do not wait for or close the child.')
        p = self.mj('new', '--workspace', 'live-ckpt-test', '--target', 'podman',
                    '--bundle', 'live_ckpt_test', '--model', 'gpt-6-luna', '--effort', 'low',
                    '--subagents', 'mjolnir', '--orchestrators',
                    '--subagent-straightforward', 'gpt-6-luna', '--subagent-straightforward-effort', 'low', '--no-project-memory',
                    '--no-github-events', '--no-github-credentials', '--json', prompt)
        sid = json.loads(p.stdout)['session_id']
        self.sessions.append(sid)
        child = self.wait(lambda: self.query('SELECT child_session_id FROM subagent_sessions '
                                            'WHERE parent_session_id=?', sid), 'child spawned', 180)[0]
        self.wait(lambda: self.detail(child).get('state') == 'running', 'child running', 180)
        def child_sleeping():
            containers = self.resources(child, 'container')
            if len(containers) != 1:
                return False
            return self.run(['podman', 'exec', containers[0], 'pgrep', '-f', '[s]leep 600'], check=False).returncode == 0
        self.wait(child_sleeping, 'child running its long shell command', 180)
        with self.store() as db:
            bindings = db.execute('SELECT session_id, environment_id FROM environment_bindings '
                                  'WHERE session_id IN (?, ?)', (sid, child)).fetchall()
            assert len(bindings) == 2 and bindings[0][1] != bindings[1][1], bindings
            # Sequence numbers avoid timestamp-resolution races. The store's
            # write lock puts its transactions in their order.
            db.script(f'''
                CREATE TABLE e2e_suspend_order (seq BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY, event TEXT, generation BIGINT);
                CREATE FUNCTION e2e_published() RETURNS trigger LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
                BEGIN INSERT INTO e2e_suspend_order(event, generation) VALUES ('published', NEW.generation); RETURN NULL; END $$;
                CREATE FUNCTION e2e_child_event() RETURNS trigger LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
                BEGIN
                    INSERT INTO e2e_suspend_order(event) VALUES (CASE TG_OP WHEN 'DELETE' THEN 'deleted' ELSE NEW.state END);
                    RETURN NULL;
                END $$;
                CREATE TRIGGER e2e_generation AFTER UPDATE OF generation ON session_suspend_generations FOR EACH ROW
                    WHEN (NEW.session_id = '{sid}' AND NEW.generation > 0) EXECUTE FUNCTION e2e_published();
                CREATE TRIGGER e2e_child_state AFTER UPDATE OF state ON sessions FOR EACH ROW
                    WHEN (NEW.session_id = '{child}' AND NEW.state != OLD.state) EXECUTE FUNCTION e2e_child_event();
                CREATE TRIGGER e2e_child_delete AFTER DELETE ON sessions FOR EACH ROW
                    WHEN (OLD.session_id = '{child}') EXECUTE FUNCTION e2e_child_event();
            ''')
        try:
            manifest = self.sealed_suspend(sid)
            with self.store() as db:
                events = db.execute('SELECT seq, event, generation FROM e2e_suspend_order ORDER BY seq').fetchall()
            (self.output / f'{sid}-subagent-order.json').write_text(json.dumps(
                {'child': child, 'bindings': bindings, 'events': events, 'manifest': manifest}, indent=2))
            published = next(seq for seq, event, _ in events if event == 'published')
            stopped = next(seq for seq, event, _ in events if event in ('closing', 'destroying', 'stopped', 'deleted'))
            assert published < stopped, events
            self.resumed(sid, 'podman')
            self.recall(sid)
        finally:
            with self.store() as db:
                # The triggers go with their functions.
                db.script('DROP FUNCTION IF EXISTS e2e_published() CASCADE; DROP FUNCTION IF EXISTS e2e_child_event() CASCADE; '
                          'DROP TABLE IF EXISTS e2e_suspend_order;')

    def cleanup(self):
        errors = []
        for sid in self.sessions:
            try:
                result = self.mj('destroy', '--session', sid, check=False, timeout=180)
                if result.returncode == 0:
                    self.wait(lambda: not self.query('SELECT session_id FROM sessions WHERE session_id=?', sid), 'session destruction', 90)
                else:
                    errors.append(f'destroy {sid}: {result.stderr}')
            except Exception as e:
                errors.append(str(e))
            for kind in ('container', 'volume'):
                try:
                    names = self.resources(sid, kind)
                    if names:
                        self.run(['podman', kind, 'rm', '-f', *names], check=False)
                    assert not self.resources(sid, kind), f'{kind} cleanup failed for {sid}'
                except Exception as e:
                    errors.append(str(e))
        try:
            if self.owns_instance:
                status = self.mj('daemon', 'status', check=False).stdout
                match = re.search(r'daemon (\d+)', status, re.I)
                self.pid = int(match.group(1)) if match else None
                self.mj('daemon', 'stop', check=False, timeout=90)
                if self.pid:
                    def dead():
                        try:
                            os.kill(self.pid, 0)
                            return False
                        except ProcessLookupError:
                            return True
                    self.wait(dead, 'daemon PID exit', 30)
        except Exception as e:
            errors.append(str(e))
        finally:
            if self.gitd:
                self.gitd.terminate()
                self.gitd.wait(timeout=10)
            if self.original is not None:
                self.config.write_text(self.original)
            if self.temp:
                shutil.rmtree(self.temp)
        if errors:
            raise RuntimeError('cleanup failures: ' + '; '.join(errors))


def main():
    global MJ
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--instance', default='live-ckpt')
    parser.add_argument('--output', type=Path, required=True)
    parser.add_argument('--mj', type=Path, default=MJ, help='path to the mj binary under test')
    parser.add_argument('--scenario', choices=['real-loss', 'retained-volume', 'move', 'suspend', 'raw-suspend', 'plain-suspend', 'suspend-subagents', 'originless-restart', 'originless-unused-restart', 'originless-clear-restart'], action='append')
    args = parser.parse_args()
    MJ = args.mj.resolve()
    test = Test(args.output, args.instance)
    def interrupted(signum, _frame):
        raise SystemExit(f'interrupted by signal {signum}')
    signal.signal(signal.SIGTERM, interrupted)
    signal.signal(signal.SIGHUP, interrupted)
    try:
        test.setup()
        for name, run in [('raw-suspend', test.raw_suspend), ('originless-restart', test.originless_restart), ('originless-unused-restart', lambda: test.originless_restart(False)), ('originless-clear-restart', lambda: test.originless_restart(True, True)), ('plain-suspend', test.plain_suspend), ('suspend-subagents', test.suspend_subagents), ('suspend', test.suspend), ('real-loss', test.loss), ('retained-volume', test.retained), ('move', test.move)]:
            if not args.scenario or name in args.scenario:
                test.scenario(name, run)
                if test.failures:
                    break
        print('SKIP multi-repository and mid-turn: optional scenarios not implemented', flush=True)
    finally:
        test.cleanup()
    if test.failures:
        raise SystemExit(1)

if __name__ == '__main__':
    main()
