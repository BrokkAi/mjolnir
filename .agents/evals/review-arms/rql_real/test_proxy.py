"""Integration checks for the session proxy and a real Bifrost process."""
import json
import os
from pathlib import Path
import selectors
import subprocess
import sys
import tempfile
import time
import unittest

from test_cache_blinding import BINARY, git, seal


@unittest.skipUnless(BINARY, 'set BIFROST_BINARY to run real Bifrost integration')
class ProxyIntegration(unittest.TestCase):
    def test_catalog_calls_endpoints_and_log(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            repo = root / 'repo'
            repo.mkdir()
            git(repo, 'init', '-q')
            git(repo, 'config', 'user.email', 'test@example.com')
            git(repo, 'config', 'user.name', 'Test')
            (repo / 'Cargo.toml').write_text('[package]\nname="fixture"\nversion="0.1.0"\nedition="2021"\n')
            (repo / 'src').mkdir()
            source = repo / 'src/lib.rs'
            source.write_text('pub fn base_function() {}\n')
            git(repo, 'add', '.')
            git(repo, 'commit', '-qm', 'base')
            base = git(repo, 'rev-parse', 'HEAD')
            source.write_text('pub fn intro_function() {}\n')
            git(repo, 'commit', '-qam', 'intro')
            intro = git(repo, 'rev-parse', 'HEAD')
            source.write_text('pub fn later_secret() {}\n')
            git(repo, 'commit', '-qam', 'fix')
            fix = git(repo, 'rev-parse', 'HEAD')
            tree = root / 'tree'
            seal(repo, tree, intro)
            log = root / 'calls.jsonl'
            proxy = Path(__file__).with_name('proxy.py')
            command = [sys.executable, '-B', str(proxy), '--binary', BINARY, '--root', str(tree),
                       '--cache', str(root / 'cache'), '--log', str(log), '--session', 'test',
                       '--diff', 'test', '--base', base, '--intro', intro, '--binary-sha256', 'test', '--binary-version', 'test-version']
            process = subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            selector = selectors.DefaultSelector()
            selector.register(process.stdout, selectors.EVENT_READ)
            def request(identifier, method, params=None):
                value = {'jsonrpc':'2.0', 'id':identifier, 'method':method, 'params':params or {}}
                process.stdin.write((json.dumps(value) + '\n').encode())
                process.stdin.flush()
                self.assertTrue(selector.select(120), 'proxy did not respond')
                response = json.loads(process.stdout.readline())
                self.assertEqual(response['id'], identifier)
                return response
            try:
                request(1, 'initialize', {'protocolVersion':'2025-06-18', 'capabilities':{}, 'clientInfo':{'name':'test','version':'1'}})
                process.stdin.write(b'{"jsonrpc":"2.0","method":"notifications/initialized"}\n')
                process.stdin.flush()
                self.assertIn('error', request(8, 'resources/list'))
                catalog = request(2, 'tools/list')['result']['tools']
                self.assertEqual({x['name'] for x in catalog}, __import__('proxy').TOOLS)
                deadline = time.monotonic() + 120
                while time.monotonic() < deadline:
                    rows = [json.loads(line) for line in log.read_text().splitlines()]
                    if any(row.get('event') == 'ready' for row in rows):
                        break
                    time.sleep(0.05)
                self.assertTrue(any(row.get('event') == 'ready' for row in rows), 'initialization did not start readiness')
                self.assertFalse(any(row.get('status') == 'forwarded' for row in rows))
                first = request(3, 'tools/call', {'name':'search_symbols','arguments':{'patterns':['intro_function']}})
                self.assertIn('intro_function', json.dumps(first['result']))
                missing = request(4, 'tools/call', {'name':'get_symbol_sources','arguments':{'symbols':[fix + ':src/lib.rs']}})
                self.assertNotIn('pub fn later_secret', json.dumps(missing))
                rejected = request(5, 'tools/call', {'name':'activate_workspace','arguments':{}})
                self.assertIn('error', rejected)
                rejected = request(6, 'tools/call', {'name':'analyze_diff','arguments':{'target':fix}})
                self.assertIn('error', rejected)
                request(7, 'tools/call', {'name':'analyze_diff','arguments':{}})
                blast = request(9, 'tools/call', {'name':'blast_radius','arguments':{}})
            finally:
                process.stdin.close()
                process.wait(timeout=120)
                self.assertEqual(process.returncode, 0, process.stderr.read().decode())
            rows = [json.loads(line) for line in log.read_text().splitlines()]
            self.assertTrue(any(row.get('event') == 'ready' for row in rows))
            self.assertEqual({row['rpc_id'] for row in rows if row.get('status')}, {8,3,4,5,6,7,9})
            forwarded = next(row for row in rows if row.get('rpc_id') == 3 and row.get('status') == 'forwarded')
            self.assertEqual(forwarded['arguments'], {'patterns':['intro_function']})
            self.assertEqual(forwarded['tool'], 'search_symbols')
            self.assertEqual(next(row for row in rows if row.get('rpc_id') == 7 and row.get('status') == 'forwarded')['arguments'], {'base':base,'target':intro})
            blast_row = next(row for row in rows if row.get('rpc_id') == 9 and row.get('delivered') is True)
            analysis = blast['result']['structuredContent']['analysis']
            incomplete = analysis['graph_completion'] == 'incomplete' or bool(analysis['paths_outside_file_graph']) or bool(analysis['incomplete_reasons'])
            self.assertEqual(blast_row['completeness'], 'incomplete' if incomplete else 'complete')
            self.assertEqual(blast_row['incomplete_reasons'], analysis['incomplete_reasons'])
            first_row = next(row for row in rows if row.get('rpc_id') == 3 and row.get('delivered') is True)
            self.assertEqual(first_row['status'], 'is_error' if first['result'].get('isError') else 'ok')
            self.assertTrue(first_row['delivered'])
            self.assertGreater(first_row['response_bytes'], 0)


class ProxyBackpressure(unittest.TestCase):
    def test_catalog_preflight_does_not_wait_for_initialization_probe(self):
        from protocol import mcp_preflight
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            fake, pidfile, probe = root / 'fake', root / 'pid', root / 'probe'
            fake.write_text(f'''#!/usr/bin/env python3
import json, os, pathlib, sys
pathlib.Path({str(pidfile)!r}).write_text(str(os.getpid()))
for line in sys.stdin:
    m = json.loads(line)
    if m.get('id') == '__review_arms_readiness__':
        pathlib.Path({str(probe)!r}).write_text('started')
    elif m.get('method') in ('initialize', 'ping', 'tools/list'):
        result = {{'tools': []}} if m['method'] == 'tools/list' else {{}}
        print(json.dumps({{'jsonrpc':'2.0', 'id':m['id'], 'result':result}}), flush=True)
''')
            fake.chmod(0o755)
            log = root / 'log'
            args = [sys.executable, '-B', str(Path(__file__).with_name('proxy.py')),
                    '--binary', str(fake), '--root', str(root), '--cache', str(root / 'cache'),
                    '--log', str(log), '--session', 'test', '--diff', 'test', '--base', 'base',
                    '--intro', 'intro', '--binary-sha256', 'test', '--binary-version', 'test']
            replies = mcp_preflight(args, startup_seconds=10)
            self.assertEqual(replies[2]['tools'], [])
            self.assertTrue(probe.exists())
            with self.assertRaises(ProcessLookupError):
                os.kill(int(pidfile.read_text()), 0)
            rows = [json.loads(line) for line in log.read_text().splitlines()]
            self.assertTrue(any(row.get('event') == 'exit' and not row.get('failure') for row in rows))
            self.assertFalse(any(row.get('event') == 'ready' for row in rows))

    def test_notification_during_readiness_and_large_response(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            fake = root / 'fake'
            fake.write_text('''#!/usr/bin/env python3
import json, sys
probe = None
notification = False
for line in sys.stdin:
    m = json.loads(line)
    if m.get("id") == "__review_arms_readiness__":
        probe = m["id"]
    elif m.get("method") == "notifications/progress":
        notification = True
    elif m.get("method") == "tools/call":
        print(json.dumps({"jsonrpc":"2.0","id":m["id"],"result":{"structuredContent":{"results":["x" * 131072]}}}), flush=True)
    if probe and notification:
        print(json.dumps({"jsonrpc":"2.0","id":probe,"result":{"structuredContent":{"results":[]}}}), flush=True)
        probe = None
''')
            fake.chmod(0o755)
            log = root / 'log'
            args = [sys.executable, '-B', str(Path(__file__).with_name('proxy.py')),
                    '--binary', str(fake), '--root', str(root), '--cache', str(root / 'cache'),
                    '--log', str(log), '--session', 'test', '--diff', 'test', '--base', 'base',
                    '--intro', 'intro', '--binary-sha256', 'test', '--binary-version', 'test-version']
            process = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            messages = [
                {'jsonrpc':'2.0','id':1,'method':'tools/call','params':{'name':'query_code','arguments':{}}},
                {'jsonrpc':'2.0','method':'notifications/progress','params':{}},
            ]
            process.stdin.write(('\n'.join(map(json.dumps, messages)) + '\n').encode())
            process.stdin.flush()
            selector = selectors.DefaultSelector()
            selector.register(process.stdout, selectors.EVENT_READ)
            self.assertTrue(selector.select(15), 'proxy did not respond')
            response = json.loads(process.stdout.readline())
            process.stdin.close()
            process.wait(timeout=15)
            self.assertEqual(process.returncode, 0, process.stderr.read().decode())
            self.assertEqual(len(response['result']['structuredContent']['results'][0]), 131072)
            rows = [json.loads(line) for line in log.read_text().splitlines()]
            row = next(x for x in rows if x.get('rpc_id') == 1 and x.get('delivered') is True)
            self.assertGreater(row['response_bytes'], 65536)
            self.assertTrue(row['delivered'])

    def test_disconnect_cancels_a_never_ready_child(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            fake = root / 'fake'
            pidfile = root / 'pid'
            fake.write_text(f'''#!/usr/bin/env python3
import os, pathlib, sys
pathlib.Path({str(pidfile)!r}).write_text(str(os.getpid()))
for line in sys.stdin:
    pass
''')
            fake.chmod(0o755)
            args = [sys.executable, '-B', str(Path(__file__).with_name('proxy.py')),
                    '--binary', str(fake), '--root', str(root), '--cache', str(root / 'cache'),
                    '--log', str(root / 'log'), '--session', 'test', '--diff', 'test', '--base', 'base',
                    '--intro', 'intro', '--binary-sha256', 'test', '--binary-version', 'test']
            process = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            process.stdin.write(b'{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query_code"}}\n')
            process.stdin.flush()
            import time
            deadline = time.monotonic() + 5
            while not pidfile.exists() and time.monotonic() < deadline:
                time.sleep(0.01)
            self.assertTrue(pidfile.exists())
            pid = int(pidfile.read_text())
            process.stdin.close()
            process.wait(timeout=10)
            with self.assertRaises(ProcessLookupError):
                os.kill(pid, 0)

    def test_cancelled_call_is_not_forwarded_after_readiness(self):
        import time
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            fake = root / 'fake'
            forwarded = root / 'forwarded'
            probe_seen = root / 'probe'
            fake.write_text(f'''#!/usr/bin/env python3
import json, pathlib, sys
probe = None
for line in sys.stdin:
    m = json.loads(line)
    if m.get("id") == "__review_arms_readiness__":
        probe = m["id"]
        pathlib.Path({str(probe_seen)!r}).write_text("ready")
    elif m.get("method") == "notifications/go":
        print(json.dumps({{"jsonrpc":"2.0","id":probe,"result":{{"structuredContent":{{"results":[]}}}}}}), flush=True)
    elif m.get("method") == "tools/call":
        pathlib.Path({str(forwarded)!r}).write_text(json.dumps(m))
''')
            fake.chmod(0o755)
            log = root / 'log'
            args = [sys.executable, '-B', str(Path(__file__).with_name('proxy.py')),
                    '--binary', str(fake), '--root', str(root), '--cache', str(root / 'cache'),
                    '--log', str(log), '--session', 'test', '--diff', 'test', '--base', 'base',
                    '--intro', 'intro', '--binary-sha256', 'test', '--binary-version', 'test']
            process = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            try:
                message = {'jsonrpc':'2.0','id':11,'method':'tools/call','params':{'name':'query_code'}}
                process.stdin.write((json.dumps(message) + '\n').encode())
                process.stdin.flush()
                deadline = time.monotonic() + 5
                while not probe_seen.exists() and time.monotonic() < deadline:
                    time.sleep(0.01)
                self.assertTrue(probe_seen.exists())
                cancel = {'jsonrpc':'2.0','method':'notifications/cancelled','params':{'requestId':11}}
                process.stdin.write((json.dumps(cancel) + '\n').encode())
                process.stdin.flush()
                deadline = time.monotonic() + 5
                while '"status":"cancelled"' not in log.read_text() and time.monotonic() < deadline:
                    time.sleep(0.01)
                self.assertIn('"status":"cancelled"', log.read_text())
                process.stdin.write(b'{"jsonrpc":"2.0","method":"notifications/go"}\n')
                process.stdin.flush()
                deadline = time.monotonic() + 5
                while '"event":"ready"' not in log.read_text() and time.monotonic() < deadline:
                    time.sleep(0.01)
                self.assertIn('"event":"ready"', log.read_text())
                self.assertFalse(forwarded.exists())
            finally:
                process.stdin.close()
                process.wait(timeout=10)
                process.stdout.close()
                process.stderr.close()

    def test_child_failure_is_reported(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            fake = root / 'fake'
            fake.write_text('#!/bin/sh\nexit 42\n')
            fake.chmod(0o755)
            args = [sys.executable, '-B', str(Path(__file__).with_name('proxy.py')),
                    '--binary', str(fake), '--root', str(root), '--cache', str(root / 'cache'),
                    '--log', str(root / 'log'), '--session', 'test', '--diff', 'test', '--base', 'base',
                    '--intro', 'intro', '--binary-sha256', 'test', '--binary-version', 'test']
            process = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            self.assertNotEqual(process.wait(timeout=10), 0)
            process.stdin.close()
            process.stdout.close()
            process.stderr.close()

    def exercise_delivery_shutdown(self, mode):
        import time
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            fake = root / 'fake'
            started = root / 'started'
            pidfile = root / 'pid'
            log = root / 'log'
            fake.write_text(f'''#!/usr/bin/env python3
import json, os, pathlib, sys
pathlib.Path({str(pidfile)!r}).write_text(str(os.getpid()))
for line in sys.stdin:
    m = json.loads(line)
    if m.get("id") == "__review_arms_readiness__":
        print(json.dumps({{"jsonrpc":"2.0","id":m["id"],"result":{{"structuredContent":{{"results":[]}}}}}}), flush=True)
    elif m.get("method") == "tools/call":
        pathlib.Path({str(started)!r}).write_text("started")
        if {mode!r} == "crash":
            sys.exit(42)
        print(json.dumps({{"jsonrpc":"2.0","id":m["id"],"result":{{"structuredContent":{{"results":["x" * 131072]}}}}}}), flush=True)
''')
            fake.chmod(0o755)
            args = [sys.executable, '-B', str(Path(__file__).with_name('proxy.py')),
                    '--binary', str(fake), '--root', str(root), '--cache', str(root / 'cache'),
                    '--log', str(log), '--session', 'test', '--diff', 'test', '--base', 'base',
                    '--intro', 'intro', '--binary-sha256', 'test', '--binary-version', 'test']
            process = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            if mode == 'delivery_failure':
                process.stdout.close()
            process.stdin.write(b'{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query_code"}}\n')
            process.stdin.flush()
            deadline = time.monotonic() + 10
            while not started.exists() and time.monotonic() < deadline:
                time.sleep(0.01)
            self.assertTrue(started.exists())
            pid = int(pidfile.read_text())
            if mode == 'unread':
                # Wait until the reader has begun writing to the undrained pipe.
                selector = selectors.DefaultSelector()
                selector.register(process.stdout, selectors.EVENT_READ)
                self.assertTrue(selector.select(5))
                process.stdin.close()
            code = process.wait(timeout=10)
            if mode != 'unread':
                self.assertNotEqual(code, 0)
                process.stdin.close()
            else:
                self.assertEqual(code, 0)
                process.stdout.close()
            process.stderr.close()
            with self.assertRaises(ProcessLookupError):
                os.kill(pid, 0)
            rows = [json.loads(line) for line in log.read_text().splitlines()]
            if mode == 'delivery_failure':
                row = next(row for row in rows if row.get('rpc_id') == 1 and row.get('status') == 'disconnected')
                self.assertEqual(row['status'], 'disconnected')
                self.assertFalse(row['delivered'])

    def test_unread_large_response_does_not_block_disconnect(self):
        self.exercise_delivery_shutdown('unread')

    def test_child_crash_during_call_is_reported(self):
        self.exercise_delivery_shutdown('crash')

    def test_failed_delivery_is_logged(self):
        self.exercise_delivery_shutdown('delivery_failure')

    def test_unwritable_log_still_reaps_child(self):
        import time
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            fake, pidfile = root / 'fake', root / 'pid'
            fake.write_text(f'#!/usr/bin/env python3\nimport os, pathlib, time\npathlib.Path({str(pidfile)!r}).write_text(str(os.getpid()))\ntime.sleep(60)\n')
            fake.chmod(0o755)
            args = [sys.executable, '-B', str(Path(__file__).with_name('proxy.py')),
                    '--binary', str(fake), '--root', str(root), '--cache', str(root / 'cache'),
                    '--log', str(root), '--session', 'test', '--diff', 'test', '--base', 'base',
                    '--intro', 'intro', '--binary-sha256', 'test', '--binary-version', 'test']
            process = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            self.assertNotEqual(process.wait(timeout=10), 0)
            self.assertIn('telemetry', process.stderr.read().decode())
            if pidfile.exists():
                with self.assertRaises(ProcessLookupError):
                    os.kill(int(pidfile.read_text()), 0)
            # If the child never reached its PID write, also check for an
            # orphan that is still starting the unique executable.
            for proc in Path('/proc').glob('[0-9]*/cmdline'):
                try:
                    self.assertNotIn(str(fake).encode(), proc.read_bytes().split(b'\0'))
                except (FileNotFoundError, ProcessLookupError, PermissionError):
                    pass
            process.stdin.close()
            process.stdout.close()
            process.stderr.close()

    def test_pipelined_requests_with_unread_stdout_disconnect(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            fake, pidfile = root / 'fake', root / 'pid'
            fake.write_text(f'''#!/usr/bin/env python3
import json, os, pathlib, sys
pathlib.Path({str(pidfile)!r}).write_text(str(os.getpid()))
for line in sys.stdin:
    m = json.loads(line)
    if m.get('id') == '__review_arms_readiness__':
        out = {{'structuredContent': {{'results': []}}}}
    else:
        out = {{'structuredContent': {{'results': ['x' * 131072]}}}}
    print(json.dumps({{'jsonrpc':'2.0', 'id':m.get('id'), 'result':out}}), flush=True)
''')
            fake.chmod(0o755)
            args = [sys.executable, '-B', str(Path(__file__).with_name('proxy.py')),
                    '--binary', str(fake), '--root', str(root), '--cache', str(root / 'cache'),
                    '--log', str(root / 'log'), '--session', 'test', '--diff', 'test', '--base', 'base',
                    '--intro', 'intro', '--binary-sha256', 'test', '--binary-version', 'test']
            process = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            os.set_blocking(process.stdin.fileno(), False)
            written = 0
            payload = b''.join((json.dumps({'jsonrpc':'2.0', 'id':i, 'method':'tools/call',
                                          'params':{'name':'query_code', 'arguments':{}}}) + '\n').encode()
                               for i in range(10000))
            import time
            deadline = time.monotonic() + 10
            while written < len(payload) and time.monotonic() < deadline:
                try:
                    written += os.write(process.stdin.fileno(), payload[written:])
                except BlockingIOError:
                    time.sleep(.01)
                    if written > 1024 * 1024:
                        break
            self.assertGreater(written, 1024 * 1024)
            process.stdin.close()
            self.assertEqual(process.wait(timeout=10), 0, process.stderr.read().decode())
            if pidfile.exists():
                with self.assertRaises(ProcessLookupError):
                    os.kill(int(pidfile.read_text()), 0)
            process.stdout.close()
            process.stderr.close()

    def test_cancellation_is_read_after_large_readiness_queue(self):
        import time
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            fake, seen, probe = root / 'fake', root / 'cancelled-forwarded', root / 'probe'
            fake.write_text(f'''#!/usr/bin/env python3
import json, pathlib, sys
for line in sys.stdin:
    m = json.loads(line)
    if m.get('id') == '__review_arms_readiness__':
        pathlib.Path({str(probe)!r}).write_text('seen')
    elif m.get('method') == 'notifications/go':
        print(json.dumps({{'jsonrpc':'2.0','id':'__review_arms_readiness__','result':{{'structuredContent':{{'results':[]}}}}}}), flush=True)
    elif m.get('method') == 'tools/call' and m.get('id') == 999:
        pathlib.Path({str(seen)!r}).write_text('forwarded')
    elif m.get('method') == 'ping':
        print(json.dumps({{'jsonrpc':'2.0','id':m['id'],'result':{{}}}}), flush=True)
''')
            fake.chmod(0o755)
            log = root / 'log'
            args = [sys.executable, '-B', str(Path(__file__).with_name('proxy.py')),
                    '--binary', str(fake), '--root', str(root), '--cache', str(root / 'cache'),
                    '--log', str(log), '--session', 'test', '--diff', 'test', '--base', 'base',
                    '--intro', 'intro', '--binary-sha256', 'test', '--binary-version', 'test']
            process = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            try:
                calls = [{'jsonrpc':'2.0', 'id':i, 'method':'tools/call',
                          'params':{'name':'query_code', 'arguments':{'where':['x' * 1100]}}}
                         for i in range(1100)]
                process.stdin.write((json.dumps(calls[0]) + '\n').encode())
                process.stdin.flush()
                deadline = time.monotonic() + 10
                while not probe.exists() and time.monotonic() < deadline:
                    time.sleep(.01)
                self.assertTrue(probe.exists())
                data = ''.join(json.dumps(call) + '\n' for call in calls[1:]).encode()
                self.assertGreater(len(data), 1024 * 1024)
                cancel = {'jsonrpc':'2.0', 'method':'notifications/cancelled', 'params':{'requestId':999}}
                data += (json.dumps(cancel) + '\n').encode()
                os.set_blocking(process.stdin.fileno(), False)
                deadline = time.monotonic() + 10
                sent = 0
                while sent < len(data) and time.monotonic() < deadline:
                    try:
                        sent += os.write(process.stdin.fileno(), data[sent:])
                    except BlockingIOError:
                        time.sleep(.01)
                self.assertEqual(sent, len(data), 'proxy stopped reading during readiness')
                os.set_blocking(process.stdin.fileno(), True)
                deadline = time.monotonic() + 10
                while (not log.exists() or '"status":"cancelled"' not in log.read_text()) and time.monotonic() < deadline:
                    time.sleep(.01)
                self.assertIn('"status":"cancelled"', log.read_text())
                self.assertTrue(probe.exists())
                process.stdin.write(b'{"jsonrpc":"2.0","method":"notifications/go"}\n')
                process.stdin.flush()
                deadline = time.monotonic() + 20
                while '"rpc_id":1099' not in log.read_text() and time.monotonic() < deadline:
                    time.sleep(.02)
                self.assertIn('"rpc_id":1099', log.read_text())
                process.stdin.write(b'{"jsonrpc":"2.0","id":"after","method":"ping"}\n')
                process.stdin.flush()
                selector = selectors.DefaultSelector()
                selector.register(process.stdout, selectors.EVENT_READ)
                self.assertTrue(selector.select(20), 'queued calls did not drain')
                self.assertEqual(json.loads(process.stdout.readline())['id'], 'after')
                self.assertFalse(seen.exists())
            finally:
                process.stdin.close()
                process.wait(timeout=10)
                process.stdout.close()
                process.stderr.close()

    def test_host_pack_settings_and_budget_reach_child_and_telemetry(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            fake = root / 'fake'
            fake.write_text('''#!/usr/bin/env python3
import json, os, sys
for line in sys.stdin:
    m = json.loads(line)
    if m.get('method') != 'tools/call':
        continue
    keys = ('BIFROST_OPEN_SEMANTIC_PACK_BUNDLE', 'BIFROST_POLICY_PACK_ROOT',
            'BIFROST_OPEN_PACKS_DISABLE', 'BIFROST_MCP_REQUEST_BUDGET_SECS',
            'BIFROST_SEMANTIC_PACK_CATALOG', 'FOO')
    body = {'results': [], 'environment': {key: os.environ.get(key) for key in keys}}
    print(json.dumps({'jsonrpc':'2.0', 'id':m['id'], 'result':{'structuredContent':body}}), flush=True)
''')
            fake.chmod(0o755)
            settings = {'BIFROST_OPEN_SEMANTIC_PACK_BUNDLE': '/host/bundle',
                        'BIFROST_POLICY_PACK_ROOT': '/host/policies',
                        'BIFROST_OPEN_PACKS_DISABLE': '1',
                        'BIFROST_SEMANTIC_PACK_CATALOG': '/host/catalog'}
            log = root / 'log'
            args = [sys.executable, '-B', str(Path(__file__).with_name('proxy.py')),
                    '--binary', str(fake), '--root', str(root), '--cache', str(root / 'cache'),
                    '--log', str(log), '--session', 'test', '--diff', 'test', '--base', 'base',
                    '--intro', 'intro', '--binary-sha256', 'test', '--binary-version', 'test',
                    '--bifrost-environment', json.dumps(settings)]
            env = dict(os.environ, BIFROST_OPEN_SEMANTIC_PACK_BUNDLE='/wrong',
                       BIFROST_MCP_REQUEST_BUDGET_SECS='999', FOO='must-not-reach-child')
            process = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env)
            try:
                process.stdin.write(b'{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query_code"}}\n')
                process.stdin.flush()
                selector = selectors.DefaultSelector()
                selector.register(process.stdout, selectors.EVENT_READ)
                self.assertTrue(selector.select(15), 'proxy did not respond')
                response = json.loads(process.stdout.readline())
                observed = response['result']['structuredContent']['environment']
                self.assertEqual(observed, {**settings, 'BIFROST_MCP_REQUEST_BUDGET_SECS': '300', 'FOO': None})
            finally:
                process.stdin.close()
                self.assertEqual(process.wait(timeout=10), 0, process.stderr.read().decode())
                process.stdout.close()
                process.stderr.close()
            rows = [json.loads(line) for line in log.read_text().splitlines()]
            self.assertEqual(rows[0]['bifrost']['environment'], settings)
            self.assertEqual(rows[0]['bifrost']['request_budget_secs'], '300')
            settings['BIFROST_MCP_REQUEST_BUDGET_SECS'] = '450'
            args[-1] = json.dumps(settings)
            process = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env)
            try:
                process.stdin.write(b'{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"query_code"}}\n')
                process.stdin.flush()
                selector = selectors.DefaultSelector()
                selector.register(process.stdout, selectors.EVENT_READ)
                self.assertTrue(selector.select(15), 'proxy did not respond with an overridden budget')
                response = json.loads(process.stdout.readline())
                self.assertEqual(response['result']['structuredContent']['environment']['BIFROST_MCP_REQUEST_BUDGET_SECS'], '450')
            finally:
                process.stdin.close()
                self.assertEqual(process.wait(timeout=10), 0, process.stderr.read().decode())
                process.stdout.close()
                process.stderr.close()

    def test_completeness_telemetry_from_recorded_real_responses(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            fake = root / 'fake'
            # Flow and incomplete diff are recorded from mjolnir; the complete
            # diff is Bifrost's output for a tiny repository compared to itself.
            fixture_dir = Path(__file__).with_name('fixtures')
            fake.write_text(f'''#!/usr/bin/env python3
import json, pathlib, sys
root = pathlib.Path({str(fixture_dir)!r})
for line in sys.stdin:
    m = json.loads(line)
    if m.get('method') != 'tools/call':
        continue
    if m.get('id') == '__review_arms_readiness__':
        result = {{'structuredContent': {{'results': []}}}}
    else:
        name = m['params']['arguments']['fixture']
        source = name.replace('-unknown', '-complete')
        result = json.loads((root / (source + '.json')).read_text())
        if name == 'flow-unknown':
            result['structuredContent']['results'] = []
        if name == 'diff-unknown':
            del result['structuredContent']['call_analysis']['target']['complete']
    print(json.dumps({{'jsonrpc':'2.0', 'id':m['id'], 'result':result}}), flush=True)
''')
            fake.chmod(0o755)
            log = root / 'log'
            args = [sys.executable, '-B', str(Path(__file__).with_name('proxy.py')),
                    '--binary', str(fake), '--root', str(root), '--cache', str(root / 'cache'),
                    '--log', str(log), '--session', 'test', '--diff', 'test', '--base', 'base',
                    '--intro', 'intro', '--binary-sha256', 'test', '--binary-version', 'test']
            process = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            expected = {'flow-complete': 'complete', 'flow-incomplete': 'incomplete', 'flow-unknown': 'unknown',
                        'diff-complete': 'complete', 'diff-incomplete': 'incomplete', 'diff-unknown': 'unknown'}
            try:
                selector = selectors.DefaultSelector()
                selector.register(process.stdout, selectors.EVENT_READ)
                for index, name in enumerate(expected, 1):
                    tool = 'flow_query' if name.startswith('flow') else 'analyze_diff'
                    request = {'jsonrpc':'2.0', 'id':index, 'method':'tools/call',
                               'params':{'name':tool, 'arguments':{'fixture':name}}}
                    process.stdin.write((json.dumps(request) + '\n').encode())
                    process.stdin.flush()
                    self.assertTrue(selector.select(15), name)
                    self.assertEqual(json.loads(process.stdout.readline())['id'], index)
            finally:
                process.stdin.close()
                self.assertEqual(process.wait(timeout=10), 0, process.stderr.read().decode())
                process.stdout.close()
                process.stderr.close()
            rows = [json.loads(line) for line in log.read_text().splitlines()]
            actual = {row['arguments']['fixture']: row['completeness'] for row in rows
                      if row.get('delivered') is True and isinstance(row.get('arguments'), dict)
                      and 'fixture' in row['arguments']}
            self.assertEqual(actual, expected)

    def run_inflight_teardown(self, *, state, terminate_signal=None):
        import signal
        import time
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            fake, marker, pidfile = root / 'fake', root / 'marker', root / 'pid'
            fake.write_text(f'''#!/usr/bin/env python3
import json, os, pathlib, sys
pathlib.Path({str(pidfile)!r}).write_text(str(os.getpid()))
for line in sys.stdin:
    m = json.loads(line)
    if m.get('id') == '__review_arms_readiness__':
        if {state!r} == 'queued':
            pathlib.Path({str(marker)!r}).write_text('probe')
        else:
            print(json.dumps({{'jsonrpc':'2.0', 'id':m['id'], 'result':{{'structuredContent':{{'results':[]}}}}}}), flush=True)
    elif m.get('method') == 'tools/call':
        pathlib.Path({str(marker)!r}).write_text('pending')
''')
            fake.chmod(0o755)
            log = root / 'log'
            args = [sys.executable, '-B', str(Path(__file__).with_name('proxy.py')),
                    '--binary', str(fake), '--root', str(root), '--cache', str(root / 'cache'),
                    '--log', str(log), '--session', 'test', '--diff', 'test', '--base', 'base',
                    '--intro', 'intro', '--binary-sha256', 'test', '--binary-version', 'test']
            process = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            try:
                call = {'jsonrpc':'2.0', 'id':42, 'method':'tools/call',
                        'params':{'name':'query_code', 'arguments':{'limit':1}}}
                process.stdin.write((json.dumps(call) + '\n').encode())
                process.stdin.flush()
                deadline = time.monotonic() + 10
                while not marker.exists() and time.monotonic() < deadline:
                    time.sleep(.01)
                self.assertTrue(marker.exists(), state)
                pid = int(pidfile.read_text())
                if terminate_signal is None:
                    process.stdin.close()
                else:
                    os.kill(process.pid, terminate_signal)
                code = process.wait(timeout=10)
                if terminate_signal is None:
                    self.assertEqual(code, 0, process.stderr.read().decode())
                else:
                    self.assertNotEqual(code, 0)
                with self.assertRaises(ProcessLookupError):
                    os.killpg(pid, 0)
                rows = [json.loads(line) for line in log.read_text().splitlines()]
                terminal = [row for row in rows if row.get('rpc_id') == 42 and row.get('status') == 'disconnected']
                self.assertEqual(len(terminal), 1)
                self.assertFalse(terminal[0]['delivered'])
                self.assertEqual(terminal[0]['arguments'], {'limit': 1})
                self.assertEqual(sum(row.get('rpc_id') == 42 and row.get('status') == 'forwarded' for row in rows),
                                 1 if state == 'pending' else 0)
                exit_row = next(row for row in rows if row.get('event') == 'exit')
                if terminate_signal is not None:
                    self.assertIn(str(terminate_signal), exit_row['failure'])
            finally:
                if not process.stdin.closed:
                    process.stdin.close()
                if process.poll() is None:
                    process.kill()
                    process.wait(timeout=10)
                process.stdout.close()
                process.stderr.close()

    def test_signals_disconnect_pending_call_and_reap_group(self):
        import signal
        for signum in (signal.SIGTERM, signal.SIGHUP):
            with self.subTest(signal=signum):
                self.run_inflight_teardown(state='pending', terminate_signal=signum)

    def test_client_eof_disconnects_pending_and_readiness_queued_calls(self):
        for state in ('pending', 'queued'):
            with self.subTest(state=state):
                self.run_inflight_teardown(state=state)

    def test_rejected_reply_is_not_delivered_when_client_pipe_is_closed(self):
        import time
        for request in (
            {'jsonrpc': '2.0', 'id': 31, 'method': 'resources/list'},
            {'jsonrpc': '2.0', 'id': 32, 'method': 'tools/call', 'params': {'name': 'activate_workspace'}},
        ):
            with self.subTest(method=request['method']), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                fake = root / 'fake'
                fake.write_text('#!/bin/sh\nexec sleep 60\n')
                fake.chmod(0o755)
                log = root / 'log'
                args = [sys.executable, '-B', str(Path(__file__).with_name('proxy.py')),
                        '--binary', str(fake), '--root', str(root), '--cache', str(root / 'cache'),
                        '--log', str(log), '--session', 'test', '--diff', 'test', '--base', 'base',
                        '--intro', 'intro', '--binary-sha256', 'test', '--binary-version', 'test']
                process = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
                try:
                    deadline = time.monotonic() + 10
                    while not log.exists() and time.monotonic() < deadline:
                        time.sleep(.01)
                    self.assertTrue(log.exists())
                    process.stdout.close()
                    process.stdin.write((json.dumps(request) + '\n').encode())
                    process.stdin.flush()
                    self.assertNotEqual(process.wait(timeout=10), 0)
                    rows = [json.loads(line) for line in log.read_text().splitlines()]
                    relevant = [row for row in rows if row.get('rpc_id') == request['id']]
                    self.assertTrue(any(row['status'] == 'disconnected' and not row['delivered'] for row in relevant))
                    self.assertFalse(any(row.get('delivered') is True for row in relevant))
                finally:
                    process.stdin.close()
                    if process.poll() is None:
                        process.kill()
                        process.wait(timeout=10)
                    process.stderr.close()
