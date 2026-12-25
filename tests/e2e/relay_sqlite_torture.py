#!/usr/bin/env python3
"""Exercise the worker's SQLite relay in disposable roots with a recorded ACP peer.

All worker roots, homes and sockets are created in temporary directories.
"""

import worker_launch
from reliability_lab import process_is_running

import argparse
import json
import os
import random
import resource
from pathlib import Path
import shutil
import signal
import socket
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import uuid


BRIDGE = r'''import json, os, queue, sys, threading, time

base = os.environ['TORTURE_ROOT']
with open(os.path.join(base, 'bridge-pids.jsonl'), 'a') as log:
    for pid in (os.getpid(),):
        try:
            stat = open('/proc/%d/stat' % pid).read().rsplit(')', 1)[1].split()
            log.write(json.dumps({'pid':pid, 'start':stat[19], 'group':os.getpgid(pid)}) + '\n')
        except (OSError, IndexError):
            pass

def send(obj):
    print(json.dumps(obj, separators=(',', ':')), flush=True)

def update(value):
    send({'jsonrpc':'2.0', 'method':'session/update',
          'params':{'sessionId':'relay-torture', 'update':value}})

incoming = queue.Queue()
def read_input():
    for line in sys.stdin:
        incoming.put(json.loads(line))
    incoming.put(None)
threading.Thread(target=read_input, daemon=True).start()
turn = 0
while (request := incoming.get()) is not None:
    method, ident = request.get('method'), request.get('id')
    if method == 'initialize':
        result = {'protocolVersion':1, 'agentCapabilities':{}, 'authMethods':[],
                  '_meta':{'steering':{'supported':True}}}
    elif method in ('session/new', 'session/load'):
        result = {'sessionId':'relay-torture'}
    elif method == 'session/prompt':
        turn += 1
        tool_id = 'tool-%d' % turn
        blocks = request.get('params', {}).get('prompt', [])
        with open(os.path.join(base, 'bridge-prompts.jsonl'), 'a') as log:
            log.write(json.dumps(blocks) + '\n')
        prompt = ' '.join(x.get('text', '') for x in blocks if x.get('type') == 'text')
        hold = 'SATURATE' in prompt or 'BULK' in prompt
        bulk = 'BULK' in prompt
        n = 0
        while n < 30 or ((hold or os.path.exists(os.path.join(base, 'hold-turn'))) and not os.path.exists(os.path.join(base, 'release'))):
            update({'sessionUpdate':'agent_message_chunk',
                    'content':{'type':'text', 'text':'burst-%d ' % n}})
            if n == 0:
                update({'sessionUpdate':'tool_call', 'toolCallId':tool_id,
                        'title':'recorded tool', 'kind':'read', 'status':'in_progress'})
            update({'sessionUpdate':'tool_call_update', 'toolCallId':tool_id,
                    'status':'in_progress', 'content':[{'type':'content',
                    'content':{'type':'text', 'text': ('x' * 65536 if bulk else str(n))}}]})
            try:
                queued = incoming.get_nowait()
            except queue.Empty:
                queued = None
            if queued and queued.get('method') == '_session/steering':
                params = queued['params']
                assert params['sessionId'] == 'relay-torture'
                assert params['_meta']['steering']['idleBehavior'] == 'promptRequired'
                with open(os.path.join(base, 'bridge-steers.jsonl'), 'a') as log:
                    log.write(json.dumps(params['prompt']) + '\n')
                send({'jsonrpc':'2.0', 'id':queued['id'], 'result':{'outcome':'injected'}})
            elif queued:
                raise RuntimeError('unexpected request during prompt: ' + repr(queued))
            n += 1
            time.sleep(0.002)
        update({'sessionUpdate':'tool_call_update', 'toolCallId':tool_id, 'status':'completed'})
        result = {'stopReason':'end_turn'}
    elif method == '_session/steering':
        result = {'outcome':'promptRequired'}
    elif ident is None:
        continue
    else:
        result = {}
    send({'jsonrpc':'2.0', 'id':ident, 'result':result})
'''


class Relay:
    def __init__(self, path):
        self.path = path
        self.protocol = 1
        self.stream = None
        self.reader = None

    def __enter__(self):
        self.stream = socket.socket(socket.AF_UNIX)
        self.stream.settimeout(10)
        self.stream.connect(str(self.path))
        self.reader = self.stream.makefile('rb')
        return self

    def __exit__(self, *_):
        if self.reader is not None:
            self.reader.close()
        if self.stream is not None:
            self.stream.close()
        self.reader = self.stream = None

    def request(self, method, params=None):
        if self.stream is None:
            with Relay(self.path) as connection:
                connection.protocol = self.protocol
                result = connection.request(method, params)
                self.protocol = connection.protocol
                return result
        request = {'request_id': uuid.uuid4().hex, 'protocol_version': self.protocol,
                   'request': {'method': method}}
        if params is not None:
            request['request']['params'] = params
        self.stream.sendall(json.dumps(request).encode() + b'\n')
        response = json.loads(self.reader.readline())
        self.protocol = response['protocol_version']
        if response['result'] != 'ok':
            raise RuntimeError(f'relay {method}: {response}')
        return response['payload']

    def hello(self):
        return self.request('hello', {'controller_version': 'relay-torture',
                                      'supported': {'min': 1, 'max': 4294967295}})

    def submit(self, command_id, kind, data):
        return self.request('submit', {'command_id': command_id,
                                       'command': {'type': kind, 'data': data}})


class Worker:
    def __init__(self, binary, base):
        self.binary, self.base = binary, base
        self.root = base / 'worker'
        self.home = base / 'home'
        self.root.mkdir()
        self.home.mkdir()
        bridge = base / 'bridge.py'
        bridge.write_text(BRIDGE)
        self.config = base / 'launch.json'
        self.config.write_text(json.dumps({
            'session_id': 'relay-torture', 'harness': 'kimi',
            'harness_home': str(self.home), 'bridge_command': sys.executable,
            'bridge_args': [str(bridge)], 'environment': {'KIMI_CODE_HOME': str(self.home), 'TORTURE_ROOT': str(base), 'MJ_JEV_DISABLED': '1'},
            'cwd': str(base), 'execution_policy': 'configured_approvals',
        }))
        self.env = {key: os.environ[key] for key in ('PATH', 'LANG', 'LC_ALL', 'SHELL', 'USER', 'LOGNAME')
                    if key in os.environ}
        self.env.update(HOME=str(self.home), XDG_CONFIG_HOME=str(base / 'config'),
                        XDG_DATA_HOME=str(base / 'data'), XDG_STATE_HOME=str(base / 'state'),
                        XDG_CACHE_HOME=str(base / 'cache'), MJ_INSTANCE='relay-torture',
                        MJ_CONFIG_DIR=str(base / 'mj-config'), MJ_DATA_DIR=str(base / 'mj-data'),
                        MJOLNIR_NO_UPDATE_CHECK='1')
        self.process = None
        self.children = []
        self.log = (base / 'worker-output.log').open('ab')

    def start(self, preexec_fn=None):
        self.process = subprocess.Popen(
            worker_launch.argv(self.binary, self.root, self.config, env=self.env, login_environment_ready=True),
            stdin=subprocess.DEVNULL, stdout=self.log, stderr=self.log, env=self.env,
            start_new_session=True, preexec_fn=preexec_fn)
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline:
            if self.process.poll() is not None:
                self.log.flush()
                diag = format_diagnostics(self.base, self.root)
                raise RuntimeError(f'worker exited {self.process.returncode}\n{diag}')
            try:
                relay = Relay(self.root / 'control.sock')
                relay.hello()
                return relay
            except (OSError, ValueError):
                time.sleep(0.05)
        self.log.flush()
        diag = format_diagnostics(self.base, self.root)
        raise TimeoutError(f'worker relay startup timed out\n{diag}')

    def remember_children(self):
        if self.process is None:
            return
        pending = [self.process.pid]
        seen = set()
        while pending:
            parent = pending.pop()
            if parent in seen:
                continue
            seen.add(parent)
            try:
                children = []
                for task_dir in Path(f'/proc/{parent}/task').iterdir():
                    try:
                        children.extend(task_dir.joinpath('children').read_text().split())
                    except FileNotFoundError:
                        continue
            except FileNotFoundError:
                continue
            for child in map(int, children):
                try:
                    stat = Path(f'/proc/{child}/stat').read_text().rsplit(')', 1)[1].split()
                    self.children.append({'pid': child, 'start': stat[19], 'group': os.getpgid(child)})
                    pending.append(child)
                except (FileNotFoundError, ProcessLookupError):
                    pass

    def stop(self, sig=signal.SIGTERM):
        self.remember_children()
        if self.process is not None and self.process.poll() is None:
            self.process.send_signal(sig)
            self.process.wait(timeout=20)
        return self.process.returncode if self.process is not None else None

    def close(self):
        try:
            self.stop()
        except subprocess.TimeoutExpired:
            self.process.kill()
            self.process.wait(timeout=10)
        # The ACP supervisor starts its own session and the bridge starts a
        # separate process group. Check Linux start times before signalling a
        # PID recorded by the fixture, so a reused PID is never targeted.
        pid_file = self.base / 'bridge-pids.jsonl'
        records = list(self.children)
        if pid_file.exists():
            for line in pid_file.read_text().splitlines():
                try:
                    records.append(json.loads(line))
                except json.JSONDecodeError:
                    # A crash can interrupt the fixture's append.
                    continue
        for sig in (signal.SIGTERM, signal.SIGKILL):
            for item in records:
                pid = item['pid']
                try:
                    stat = Path(f'/proc/{pid}/stat').read_text().rsplit(')', 1)[1].split()
                    if stat[19] != item['start']:
                        continue
                    if item['group'] == pid and os.getpgid(pid) == pid:
                        os.killpg(pid, sig)
                    else:
                        os.kill(pid, sig)
                except (FileNotFoundError, ProcessLookupError):
                    pass
            if sig == signal.SIGTERM:
                time.sleep(0.1)
        # Wait until every signalled supervisor/bridge PID has exited before
        # callers copy evidence or remove the temporary root.
        deadline = time.monotonic() + 5
        while True:
            survivors = []
            for item in records:
                pid = item['pid']
                try:
                    stat = Path(f'/proc/{pid}/stat').read_text().rsplit(')', 1)[1].split()
                    if stat[19] == item['start'] and process_is_running(pid):
                        survivors.append(pid)
                except (FileNotFoundError, ProcessLookupError, IndexError):
                    continue
            if not survivors:
                break
            if time.monotonic() >= deadline:
                raise RuntimeError(f'fixture child processes survived SIGKILL: {survivors}')
            time.sleep(0.02)
        if not self.log.closed:
            self.log.close()


def format_diagnostics(base, root, max_bytes=4096):
    sections = []
    for label, path in (
        ('worker-output.log', base / 'worker-output.log'),
        ('worker.log', root / 'worker.log'),
        ('worker-startup.json', root / worker_launch.layout(root)['startup']),
        ('worker-exit.json', root / worker_launch.layout(root)['exit']),
    ):
        if path.is_file():
            data = path.read_bytes()
            if len(data) > max_bytes:
                text = f'... (truncated {len(data) - max_bytes} bytes)\n' + data[-max_bytes:].decode('utf-8', errors='replace')
            else:
                text = data.decode('utf-8', errors='replace')
            text = text.strip()
            if text:
                sections.append(f'--- {label} ---\n{text}')
    return '\n'.join(sections) if sections else '(no worker diagnostics found)'


def inspect_integrity(root, base):
    """Check a stopped root, including committed pages still in its WAL.

    An immutable SQLite open ignores the WAL. Copy both files as inspect-root
    does, so checking integrity cannot mutate or checkpoint the original root.
    Returns `(queued_ids, active_id, persisted_ack)` from `relay.db`.
    """
    assert not (root / 'relay.db-shm').exists(), 'exclusive WAL created a shared-memory file'
    with tempfile.TemporaryDirectory(dir=base, prefix='integrity-') as temporary:
        copied = Path(temporary) / 'relay.db'
        shutil.copyfile(root / 'relay.db', copied)
        wal = root / 'relay.db-wal'
        if wal.exists():
            shutil.copyfile(wal, Path(str(copied) + '-wal'))
        with sqlite3.connect(copied) as conn:
            conn.execute('PRAGMA locking_mode=EXCLUSIVE')
            assert conn.execute('PRAGMA integrity_check').fetchall() == [('ok',)]
            row = conn.execute(
                "SELECT payload_json FROM state_parts WHERE part='prompt_contexts'"
            ).fetchone()
            assert row is not None, 'missing prompt_contexts state part'
            payload = json.loads(row[0])
            queued_ids = [item['command_id'] for item in payload.get('queued_prompts', [])]
            active = payload.get('active_prompt')
            active_id = active['command_id'] if isinstance(active, dict) else None
            meta = conn.execute('SELECT acknowledged_through FROM meta WHERE id=1').fetchone()
            assert meta is not None, 'missing meta row'
            return queued_ids, active_id, int(meta[0])



ZERO = '0' * 64


def eventually(label, predicate, timeout=30):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        result = predicate()
        if result:
            return result
        time.sleep(0.05)
    raise AssertionError(f'timed out waiting for {label}')


def state(relay):
    return relay.request('status')['data']


def ready(relay):
    return eventually('ACP readiness', lambda: state(relay).get('acp_ready'))


def prompt(relay, ident, text):
    command = {'prompt': [{'type': 'text', 'text': text}]}
    return relay.submit(ident, 'prompt', command), command


def wait_idle(relay):
    return eventually('idle turn', lambda: (s if (s := state(relay)).get('execution') == 'idle'
                                            and not s.get('active_prompt')
                                            and not s.get('queued_prompts') else None), 90)


def checkpoint(relay, prefix):
    barrier = prefix + '-begin'
    # The connection owns the barrier; closing it aborts the checkpoint.
    with Relay(relay.path) as owner:
        owner.hello()
        owner.submit(barrier, 'begin_checkpoint', {'reason': 'relay torture'})
        eventually('checkpoint ready', lambda: (s if (s := state(owner)).get('checkpoint_barrier') == barrier
                                                  and s.get('checkpoint_ready') else None), 90)
        owner.submit(prefix + '-complete', 'complete_checkpoint', {'barrier_command_id': barrier})
        eventually('checkpoint released', lambda: not state(owner).get('checkpoint_barrier'), 90)


class CatchUp:
    def __init__(self):
        self.ordinal, self.digest = 0, ZERO
        self.seen = set()
        self.acknowledged = 0

    def poll(self, relay):
        page = relay.request('attach', {'after_ordinal': self.ordinal,
                                        'after_digest': self.digest})['data']
        for event in page['events']:
            ordinal = event['ordinal']
            assert ordinal == self.ordinal + 1, (self.ordinal, ordinal)
            assert ordinal not in self.seen, ordinal
            self.seen.add(ordinal)
            self.ordinal, self.digest = ordinal, event['digest']
        assert (page['through_ordinal'], page['through_digest']) == (self.ordinal, self.digest), page
        if self.ordinal:
            reply = relay.request('acknowledge', {'through_ordinal': self.ordinal,
                                                   'through_digest': self.digest})['data']
            assert reply['through_ordinal'] == self.ordinal, reply
            self.acknowledged = self.ordinal
        return page


def mail(relay, index):
    text = f'RELAY_TORTURE_MAIL_{index:06d}_END'
    event = {'key': f'torture-{index}', 'source': 'api', 'wake': False,
             'created_at_ms': int(time.time() * 1000),
             'body': {'type': 'plain_text', 'text': text}}
    return relay.submit(f'mail-command-{index}', 'deliver_mailbox_event', {'event': event}), text


def inspect(worker, floor):
    queued_ids, active_id, persisted_ack = inspect_integrity(worker.root, worker.base)
    result = subprocess.run([str(worker.binary), 'worker', 'inspect-root', '--root',
                             str(worker.root), '--mode', 'summary'], env=worker.env,
                            capture_output=True, text=True, timeout=30, check=True)
    summary = json.loads(result.stdout)
    assert summary['present'] and summary['latest_ordinal'] >= floor, summary
    return summary, queued_ids, active_id, persisted_ack


def clean_turn_and_checkpoint(relay, name):
    wait_idle(relay)
    turn_id = name + '-turn'
    prompt(relay, turn_id, f'recorded clean turn {name}')
    eventually('turn dispatch', lambda: (s if (s := state(relay)).get('active_prompt')
                                          or (s.get('turn_completion') or {}).get('command_id') == turn_id
                                          else None), 60)
    settled = wait_idle(relay)
    completion = settled.get('turn_completion') or {}
    assert completion.get('command_id') == turn_id and completion.get('completed_ordinal', 0) > 0, (
        f'turn {turn_id} did not complete successfully: {settled}'
    )
    assert not settled.get('last_error'), settled
    checkpoint(relay, name)


def read_bridge_texts(path):
    if not path.is_file():
        return []
    texts = []
    for line in path.read_text().splitlines():
        try:
            blocks = json.loads(line)
        except json.JSONDecodeError:
            continue
        texts.extend(block.get('text') for block in blocks if block.get('type') == 'text')
    return texts


def sigkill_storm(worker, args):
    rng = random.Random(args.seed)
    cursor, retained, floor = CatchUp(), [], 0
    relay = worker.start()
    ready(relay)
    previous_ack = 0
    verified_steers = set()
    all_prompts = {}
    active_at_crash = set()
    final_queued = []
    for generation in range(args.kills):
        # Each generation runs independent clients until the selected kill point.
        stopping = threading.Event()
        errors = []
        def record_error(error):
            if not stopping.is_set() or not isinstance(error, (OSError, EOFError, json.JSONDecodeError)):
                errors.append(error)
        commands = []
        lock = threading.Lock()
        def traffic():
            local = Relay(worker.root / 'control.sock')
            try:
                local.hello()
                index = 0
                while not stopping.is_set():
                    ident = f'prompt-{generation}-{index}'
                    accepted, command = prompt(local, ident, f'burst {generation} {index}')
                    with lock:
                        commands.append((ident, command, accepted))
                    if index % 2 == 0:
                        try:
                            mail(local, generation * 100000 + index)
                        except RuntimeError as error:
                            if 'checkpoint barrier is already admitted' not in str(error):
                                raise
                    index += 1
                    if index >= 2:
                        time.sleep(0.04)
            except Exception as error:
                record_error(error)
        def catch_up():
            local = Relay(worker.root / 'control.sock')
            try:
                local.hello()
                while not stopping.is_set():
                    cursor.poll(local)
                    time.sleep(0.01)
            except Exception as error:
                record_error(error)
        steer_applied = threading.Event()
        def barriers():
            try:
                if generation == 0:
                    while not stopping.is_set() and not steer_applied.wait(0.01):
                        pass
                    if stopping.is_set():
                        return
                with Relay(worker.root / 'control.sock') as local:
                    local.hello()
                    barrier = f'barrier-{generation}'
                    local.submit(barrier, 'begin_checkpoint', {'reason': 'storm', 'preserves_uncertain_steering': True})
                    while not stopping.wait(0.01):
                        current = state(local)
                        if current.get('checkpoint_barrier') == barrier and current.get('checkpoint_ready'):
                            local.submit(f'complete-{generation}', 'complete_checkpoint',
                                         {'barrier_command_id': barrier})
                            break
            except Exception as error:
                record_error(error)
        def steering():
            local = Relay(worker.root / 'control.sock')
            try:
                local.hello()
                attempt = 0
                while not stopping.wait(0.01):
                    current = state(local)
                    active, queued = current.get('active_prompt'), current.get('queued_prompts')
                    if active and queued:
                        steer_id = f'steer-command-{generation}-{attempt}'
                        attempt += 1
                        try:
                            local.submit(steer_id, 'steer',
                                         {'active_prompt_id': active['command_id'],
                                          'queued_prompt_id': queued[0]['command_id']})
                        except RuntimeError as error:
                            # The queued turn can change between status and submit.
                            if 'Turn or queue changed; refresh the available controls' in str(error):
                                continue
                            raise
                        if generation == 0:
                            # Wait for one steer to commit as applied before the first kill
                            # so at least one delivered steer is guaranteed even for --kills 1.
                            steered_target = queued[0]['command_id']
                            _, sgen, sidx = steered_target.split('-')
                            steered_text = f'burst {sgen} {sidx}'
                            while not stopping.wait(0.01):
                                st = state(local).get('steering') or {}
                                if st.get('command_id') == steer_id and st.get('status') == 'applied':
                                    steer_applied.set()
                                    return
                                if st.get('status') != 'pending' and steered_text in read_bridge_texts(worker.base / 'bridge-steers.jsonl'):
                                    steer_applied.set()
                                    return
                                if st.get('command_id') != steer_id or st.get('status') in ('resolved', 'failed'):
                                    break
                            continue
                        break
            except Exception as error:
                record_error(error)
        threads = [threading.Thread(target=traffic), threading.Thread(target=catch_up),
                   threading.Thread(target=barriers), threading.Thread(target=steering)]
        for thread in threads:
            thread.start()
        try:
            if generation == 0:
                deadline = time.monotonic() + 30
                while not steer_applied.wait(0.05):
                    assert not errors, errors
                    assert time.monotonic() < deadline, 'first generation did not apply a steer before kill'
                time.sleep(rng.uniform(0.05, 0.2))
            else:
                time.sleep(rng.uniform(0.1, 0.4))
            if generation == args.kills - 1:
                # Hold the active bridge turn open so queued prompts cannot drain
                # while remember_children() runs and before SIGKILL arrives.
                (worker.base / 'hold-turn').touch()
                deadline = time.monotonic() + 10
                while len(state(relay).get('queued_prompts', [])) < 2:
                    assert not errors, errors
                    assert time.monotonic() < deadline, 'final generation had fewer than 2 queued prompts before kill'
                    time.sleep(0.01)
            worker.remember_children()
            assert worker.process.poll() is None, f'worker exited before SIGKILL: {worker.process.returncode}'
            stopping.set()
            rc = worker.stop(signal.SIGKILL)
            assert rc == -signal.SIGKILL, f'expected SIGKILL exit, got {rc}'
        finally:
            stopping.set()
            (worker.base / 'hold-turn').unlink(missing_ok=True)
            for thread in threads:
                thread.join(timeout=15)
                assert not thread.is_alive(), 'traffic thread did not exit'
        assert not errors, errors
        for ident, command, _accepted in commands:
            all_prompts[ident] = command['prompt'][0]['text']
        retained.extend(commands)
        retained = retained[-16:]
        summary, queued_at_crash, active_id, persisted_ack = inspect(worker, floor)
        floor = summary['latest_ordinal']
        if active_id and active_id.startswith('prompt-'):
            active_at_crash.add(active_id)
        if floor > previous_ack:
            assert persisted_ack >= previous_ack, (generation, persisted_ack, previous_ack)
        receipts = summary['handled_commands']
        new_steers = {}
        for ident, receipt in receipts.items():
            outcome = receipt.get('outcome') or {}
            if outcome.get('type') == 'steered' and ident not in verified_steers:
                queued_id = outcome['data']['queued_command_id']
                if queued_id.startswith('prompt-') and queued_id in receipts:
                    _, gen, index = queued_id.split('-')
                    expected = f'burst {gen} {index}'
                    assert expected in read_bridge_texts(worker.base / 'bridge-steers.jsonl'), queued_id
                    new_steers[ident] = (queued_id, expected, receipts[queued_id]['accepted_ordinal'])
        relay = worker.start()
        ready(relay)
        post_restart = state(relay)
        # Verify the saved acknowledgement frontier survived restart BEFORE
        # cursor.poll(relay) reissues any acknowledge request.
        assert post_restart['acknowledged_through'] == persisted_ack, (
            generation, post_restart['acknowledged_through'], persisted_ack
        )
        live_ids = {item['command_id'] for item in post_restart.get('queued_prompts', [])}
        if post_restart.get('active_prompt'):
            live_ids.add(post_restart['active_prompt']['command_id'])
        delivered_now = set(read_bridge_texts(worker.base / 'bridge-prompts.jsonl')) | set(
            read_bridge_texts(worker.base / 'bridge-steers.jsonl')
        )
        for queued_id in queued_at_crash:
            if queued_id.startswith('prompt-'):
                _, gen, index = queued_id.split('-')
                expected = f'burst {gen} {index}'
                assert queued_id in live_ids or expected in delivered_now, (
                    f'queued prompt {queued_id} disappeared across restart at generation {generation}'
                )
        if generation == args.kills - 1:
            final_queued = [qid for qid in queued_at_crash if qid.startswith('prompt-')]
        steering_state = post_restart.get('steering') or {}
        if steering_state.get('status') == 'unconfirmed':
            # Crash recovery deliberately holds a possibly delivered steer.
            # The recorded bridge tells us whether it received this prompt.
            eventually('interrupted turn settled', lambda: not state(relay).get('active_prompt'), 60)
            queued_id = steering_state['queued_prompt_id']
            _, gen, index = queued_id.split('-')
            expected = f'burst {gen} {index}'
            if expected in read_bridge_texts(worker.base / 'bridge-steers.jsonl'):
                relay.submit(f'remove-uncertain-{generation}', 'remove_queued_prompt',
                             {'queued_command_id': queued_id})
            else:
                relay.submit(f'resolve-uncertain-{generation}', 'resolve_steering',
                             {'steering_id': steering_state['command_id']})
        for ident, command, accepted in retained:
            assert relay.submit(ident, 'prompt', command) == accepted, ident
        for steer_id, (queued_id, expected, ordinal) in new_steers.items():
            retry, _ = prompt(relay, queued_id, expected)
            assert retry['data']['ordinal'] == ordinal, (steer_id, retry, ordinal)
            verified_steers.add(steer_id)
        cursor.poll(relay)
        assert cursor.acknowledged >= previous_ack
        if generation:
            assert cursor.acknowledged > previous_ack, (generation, previous_ack)
        previous_ack = cursor.acknowledged
        print(f'sigkill-storm: generation {generation + 1}, committed={floor}, persisted_ack={persisted_ack}, acknowledged={previous_ack}, retried={len(retained)}', flush=True)
    assert verified_steers, 'no successfully delivered steer survived a restart'
    wait_idle(relay)
    prompt_texts = read_bridge_texts(worker.base / 'bridge-prompts.jsonl')
    steer_texts = read_bridge_texts(worker.base / 'bridge-steers.jsonl')
    assert final_queued, 'expected at least one queued prompt at the final crash'
    expected_prompts = dict(all_prompts)
    for queued_id in final_queued:
        if queued_id not in expected_prompts:
            _, gen, index = queued_id.split('-')
            expected_prompts[queued_id] = f'burst {gen} {index}'
    delivered_accepted = 0
    for ident, text in expected_prompts.items():
        prompt_hits = prompt_texts.count(text)
        steer_hits = steer_texts.count(text)
        if ident in final_queued or ident not in active_at_crash:
            assert prompt_hits + steer_hits == 1, (
                f'accepted prompt {ident} lost or duplicated across crashes: '
                f'prompt_hits={prompt_hits}, steer_hits={steer_hits}'
            )
            delivered_accepted += 1
        else:
            assert prompt_hits + steer_hits <= 1, (ident, prompt_hits, steer_hits)
    print(f'sigkill-storm: verified {len(verified_steers)} successful steers, '
          f'{delivered_accepted}/{len(expected_prompts)} exact-once accepted prompts ({len(final_queued)} final queued), '
          f'and {args.kills} SIGKILL exit codes', flush=True)
    clean_turn_and_checkpoint(relay, 'final')
    cursor.poll(relay)
    assert worker.stop() == 0, 'clean SIGTERM shutdown failed'
    inspect(worker, floor)


def hook(worker):
    result = subprocess.run([str(worker.binary), 'worker', 'mailbox-hook', '--socket',
                             str(worker.root / 'control.sock'), '--event', 'PostToolBatch'],
                            input='{}', capture_output=True, text=True, env=worker.env,
                            timeout=20, check=True)
    return json.loads(result.stdout)


def percentile(values, n):
    values = sorted(values)
    return values[((len(values) - 1) * n + 99) // 100]


def mailbox_saturation(worker):
    relay = worker.start()
    ready(relay)
    prompt(relay, 'saturation', 'SATURATE')
    eventually('streaming turn', lambda: state(relay).get('active_prompt'))
    stopping, errors = threading.Event(), []
    cursor = CatchUp()
    def catch_up():
        try:
            client = Relay(worker.root / 'control.sock')
            client.hello()
            while not stopping.is_set():
                cursor.poll(client)
        except Exception as error:
            errors.append(error)
    thread = threading.Thread(target=catch_up)
    thread.start()
    try:
        for _ in range(100):
            assert hook(worker) == {}
        delivered = []
        for index in range(20):
            _, token = mail(relay, index)
            output = hook(worker)
            delivered.append(json.dumps(output))
            assert token in delivered[-1], output
            assert hook(worker) == {}
        for index in range(20):
            token = f'RELAY_TORTURE_MAIL_{index:06d}_END'
            assert sum(item.count(token) for item in delivered) == 1, token
    finally:
        stopping.set()
        thread.join(timeout=20)
        (worker.base / 'release').touch()
    assert not thread.is_alive()
    assert not errors, errors
    wait_idle(relay)
    timing = worker.root / 'mailbox-hook-timing.jsonl'
    records = [json.loads(line) for line in timing.read_text().splitlines()]
    assert len(records) >= 140, len(records)
    assert sum(record['delivered_count'] for record in records) == 20, records
    assert all(record['outcome'] in ('empty', 'delivered') for record in records), records
    for name in ('empty', 'delivered'):
        durations = [record['total_us'] for record in records if record['outcome'] == name]
        assert durations, name
        print(f'mailbox-hook-saturation: {name} count={len(durations)} '
              f'p50={percentile(durations, 50)}us p95={percentile(durations, 95)}us '
              f'p99={percentile(durations, 99)}us max={max(durations)}us', flush=True)
    assert worker.stop() == 0


def limit_file_size():
    signal.signal(signal.SIGXFSZ, signal.SIG_IGN)
    resource.setrlimit(resource.RLIMIT_FSIZE, (8 * 1024 * 1024, resource.RLIM_INFINITY))


def sqlite_full(worker):
    relay = worker.start(preexec_fn=limit_file_size)
    ready(relay)
    clean_turn_and_checkpoint(relay, 'baseline')
    cursor = CatchUp()
    cursor.poll(relay)
    acknowledged = cursor.acknowledged
    # Keep this fresh event unacknowledged until after the failed transaction.
    relay.submit('pre-full-marker', 'set_review_open', {'open': True})
    page = relay.request('attach', {'after_ordinal': cursor.ordinal,
                                    'after_digest': cursor.digest})['data']
    assert page['through_ordinal'] > acknowledged, page
    before = state(relay)['latest_ordinal']
    sizes = {p.name: p.stat().st_size for p in worker.root.glob('relay.db*')}
    # The baseline determines the cap. Leave enough space for SQLite to write
    # some frames, but not the single large RPC transaction below.
    soft = max(sizes.values()) + 65536
    subprocess.run(['prlimit', '--pid', str(worker.process.pid),
                    f'--fsize={soft}:unlimited'], check=True, timeout=10)
    print(f'sqlite-full: baseline sizes={sizes}, fsize={soft}, pid={worker.process.pid}', flush=True)
    event = {'key': 'full-event', 'source': 'api', 'wake': False,
             'created_at_ms': int(time.time() * 1000),
             'body': {'type': 'plain_text', 'text': 'x' * 768000}}
    try:
        relay.submit('full-rpc-command', 'deliver_mailbox_event', {'event': event})
    except RuntimeError as error:
        failure = str(error)
    else:
        raise AssertionError('large synchronous RPC unexpectedly fit under the file limit')
    assert any(text in failure.lower() for text in
               ('disk is full', 'disk i/o error', 'file too large')), failure
    assert worker.process.poll() is None, f'worker exited after SQLite write failure: {failure}'
    survived = state(relay)
    assert survived['latest_ordinal'] == before, (before, survived['latest_ordinal'])
    assert survived['acknowledged_through'] >= acknowledged, survived
    ack = relay.request('acknowledge', {'through_ordinal': page['through_ordinal'],
                                        'through_digest': page['through_digest']})['data']
    assert ack['through_ordinal'] > acknowledged, ack
    assert state(relay)['acknowledged_through'] == ack['through_ordinal']
    # The session is idle with no concurrent writes in flight, so copying
    # relay.db + relay.db-wal gives a consistent snapshot for integrity_check.
    inspect_integrity(worker.root, worker.base)
    pid = worker.process.pid
    subprocess.run(['prlimit', '--pid', str(pid), '--fsize=unlimited:unlimited'],
                   check=True, timeout=10)
    relay.submit('after-full', 'set_review_open', {'open': False})
    eventually('post-full commit', lambda: state(relay)['latest_ordinal'] > before, 30)
    assert worker.process.pid == pid and worker.process.poll() is None
    clean_turn_and_checkpoint(relay, 'recovered')
    print(f'sqlite-full: {failure}; acknowledged={ack["through_ordinal"]}; '
          f'same pid={pid} committed and completed a turn', flush=True)
    assert worker.stop() == 0

def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--worker', type=Path, required=True)
    parser.add_argument('--case', choices=('all', 'sigkill-storm', 'mailbox-hook-saturation', 'sqlite-full'), default='all')
    parser.add_argument('--kills', type=int, default=15)
    parser.add_argument('--seed', type=int, default=1)
    parser.add_argument('--evidence', type=Path)
    args = parser.parse_args()
    if os.environ.get('MJ_CHAOS_ISOLATED') != '1':
        parser.error('all cases require MJ_CHAOS_ISOLATED=1 in a disposable container (cleanup may use SIGKILL)')
    if args.kills < 1:
        parser.error('--kills must be positive')
    binary = args.worker.resolve()
    if not binary.is_file() or not os.access(binary, os.X_OK):
        parser.error(f'worker is not executable: {binary}')
    if args.evidence:
        args.evidence.mkdir(parents=True, exist_ok=True)
    cases = ('sigkill-storm', 'mailbox-hook-saturation', 'sqlite-full')
    selected = cases if args.case == 'all' else (args.case,)
    def interrupted(signum, _frame):
        raise KeyboardInterrupt(f'signal {signum}')
    signal.signal(signal.SIGTERM, interrupted)
    signal.signal(signal.SIGINT, interrupted)
    for case in selected:
        with tempfile.TemporaryDirectory(prefix='mj-relay-torture-') as temporary:
            base = Path(temporary)
            worker = Worker(binary, base)
            failed = False
            try:
                if case == 'sigkill-storm':
                    sigkill_storm(worker, args)
                elif case == 'mailbox-hook-saturation':
                    mailbox_saturation(worker)
                else:
                    sqlite_full(worker)
            except BaseException:
                failed = True
                raise
            finally:
                worker.close()
                if args.evidence:
                    destination = args.evidence / case
                    destination.mkdir(parents=True, exist_ok=True)
                    for source in (base / 'worker-output.log', base / 'bridge-pids.jsonl',
                                   worker.root / 'worker.log', worker.root / worker_launch.layout(worker.root)['startup'],
                                   worker.root / worker_launch.layout(worker.root)['exit'],
                                   worker.root / 'mailbox-hook-timing.jsonl',
                                   worker.root / 'mailbox-hook-timing.jsonl.1', base / 'bridge-prompts.jsonl',
                                   base / 'bridge-steers.jsonl'):
                        if source.is_file():
                            shutil.copy2(source, destination / ({worker_launch.layout(worker.root)["startup"]: "worker-startup.json", worker_launch.layout(worker.root)["exit"]: "worker-exit.json"}.get(source.name, source.name)))
                    if failed:
                        print(f'relay-torture: preserved failure evidence for {case} in {destination}',
                              file=sys.stderr, flush=True)
                elif failed:
                    print(f'relay-torture: diagnostics for failed case {case}:\n'
                          f'{format_diagnostics(base, worker.root)}',
                          file=sys.stderr, flush=True)


if __name__ == '__main__':
    main()
