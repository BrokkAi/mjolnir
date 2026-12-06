"""Integration checks for the session proxy and a real Bifrost process."""
import json
import os
from pathlib import Path
import selectors
import subprocess
import sys
import tempfile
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
                first = request(3, 'tools/call', {'name':'search_symbols','arguments':{'patterns':['intro_function']}})
                self.assertIn('intro_function', json.dumps(first['result']))
                missing = request(4, 'tools/call', {'name':'get_symbol_sources','arguments':{'symbols':[fix + ':src/lib.rs']}})
                self.assertNotIn('pub fn later_secret', json.dumps(missing))
                rejected = request(5, 'tools/call', {'name':'activate_workspace','arguments':{}})
                self.assertIn('error', rejected)
                rejected = request(6, 'tools/call', {'name':'analyze_diff','arguments':{'target':fix}})
                self.assertIn('error', rejected)
                request(7, 'tools/call', {'name':'analyze_diff','arguments':{}})
            finally:
                process.stdin.close()
                process.wait(timeout=120)
                self.assertEqual(process.returncode, 0, process.stderr.read().decode())
            rows = [json.loads(line) for line in log.read_text().splitlines()]
            self.assertTrue(any(row.get('event') == 'ready' for row in rows))
            self.assertEqual([row['rpc_id'] for row in rows if row.get('status')], [8,3,4,5,6,7])
            self.assertEqual(rows[-2]['arguments'], {'base':base,'target':intro})
            first_row = next(row for row in rows if row.get('rpc_id') == 3)
            self.assertEqual(first_row['status'], 'is_error' if first['result'].get('isError') else 'ok')
            self.assertTrue(first_row['delivered'])
            self.assertGreater(first_row['response_bytes'], 0)


class ProxyBackpressure(unittest.TestCase):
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
            output, error = process.communicate(('\n'.join(map(json.dumps, messages)) + '\n').encode(), timeout=15)
            self.assertEqual(process.returncode, 0, error.decode())
            response = json.loads(output)
            self.assertEqual(len(response['result']['structuredContent']['results'][0]), 131072)
            rows = [json.loads(line) for line in log.read_text().splitlines()]
            row = next(x for x in rows if x.get('rpc_id') == 1)
            self.assertGreater(row['response_bytes'], 65536)
            self.assertTrue(row['delivered'])
