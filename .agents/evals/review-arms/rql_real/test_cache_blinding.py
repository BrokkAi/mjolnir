"""Exercise cache isolation across sealed Git snapshots using real Bifrost."""
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

import seal as sealed_repository

BINARY = os.environ.get('BIFROST_BINARY')
SENTINEL = 'unique_cache_blinding_sentinel_745193'


def run(*args, cwd=None, env=None):
    return subprocess.run(args, cwd=cwd, env=env, check=True, text=True,
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE).stdout


def git(repo, *args):
    return run('git', '-C', str(repo), *args).strip()


def seal(repo, destination, revision):
    destination.mkdir()
    git(destination, 'init', '-q')
    git(destination, 'fetch', '-q', '--no-tags',
        '--upload-pack=git -c uploadpack.allowAnySHA1InWant=true upload-pack',
        str(repo), revision)
    git(destination, 'checkout', '-q', '--detach', 'FETCH_HEAD')
    (destination / '.git' / 'FETCH_HEAD').unlink()


@unittest.skipUnless(BINARY, 'set BIFROST_BINARY to run real Bifrost cache isolation')
class CacheBlinding(unittest.TestCase):
    def test_later_snapshot_cannot_leak_through_shared_cache(self):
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
            source.write_text('pub fn intro_function() {}\n')
            git(repo, 'commit', '-qam', 'intro')
            intro = git(repo, 'rev-parse', 'HEAD')
            source.write_text(f'pub fn {SENTINEL}() {{}}\n')
            git(repo, 'commit', '-qam', 'fix')
            fix = git(repo, 'rev-parse', 'HEAD')
            later, earlier = root / 'later', root / 'earlier'
            seal(repo, later, fix)
            env = dict(os.environ, BIFROST_CACHE_DIR=str(root / 'cache'),
                       BIFROST_CACHE_GC='0', BIFROST_OPEN_PACKS_OFFLINE='1',
                       BIFROST_SEMANTIC_PACK_DOWNLOAD='off')
            def query(tree, tool, arguments):
                result = subprocess.run([BINARY, '--root', str(tree), '--tool', tool,
                                         '--args', json.dumps(arguments)], env=env,
                                        text=True, capture_output=True)
                return json.loads(result.stdout) if result.stdout else {'error': result.stderr, 'exit': result.returncode}
            checks = [
                ('search_symbols', {'patterns': [SENTINEL]}),
                ('query_code', {'match': {'kind': 'function', 'name': SENTINEL}}),
                ('get_symbol_sources', {'symbols': [SENTINEL]}),
                ('get_symbol_sources', {'symbols': [fix + ':src/lib.rs']}),
            ]
            for tool, args in checks[:3]:
                later_result = query(later, tool, args)
                self.assertIn(SENTINEL, json.dumps(later_result['structuredContent']))
                payload = later_result['structuredContent']
                found = payload.get('results', payload.get('files', payload.get('sources')))
                self.assertTrue(found, later_result)
                print('later', tool, json.dumps(later_result))
            self.assertTrue(any((root / 'cache').rglob('*')), 'later queries did not populate cache')
            tree_hash = sealed_repository.seal(repo, earlier, intro, fix, Path(BINARY), root / 'cache')
            self.assertEqual(tree_hash, git(repo, 'rev-parse', intro + '^{tree}'))
            for tool, args in checks:
                result = query(earlier, tool, args)
                # Requests and diagnostic text can echo the query; inspect actual result payloads.
                print(tool, json.dumps(result))
                if 'error' in result:
                    self.assertEqual(tool, 'get_symbol_sources')
                    self.assertEqual(args['symbols'], [fix + ':src/lib.rs'])
                    self.assertIn('not found', result['error'])
                else:
                    self.assertFalse(result['isError'], result)
                if tool == 'get_symbol_sources' and 'error' not in result:
                    self.assertFalse(result['structuredContent']['sources'], result)
                self.assertNotIn('pub fn ' + SENTINEL, json.dumps(result))
                if tool in ('search_symbols', 'query_code'):
                    payload = result['structuredContent']
                    self.assertFalse(payload.get('results', payload.get('files')), result)
            source_at_intro = earlier / 'src/lib.rs'
            for name in ('modified', 'untracked', 'ignored'):
                if name == 'modified':
                    source_at_intro.write_text('pub fn changed() {}\n')
                else:
                    if name == 'ignored':
                        (earlier / '.git/info/exclude').write_text('ignored-file\n')
                    extra = earlier / (name + '-file')
                    extra.write_text('unexpected')
                with self.assertRaisesRegex(ValueError, 'modified, untracked, or ignored'):
                    sealed_repository.validate(repo, earlier, intro, fix)
                if name == 'modified':
                    source_at_intro.write_text('pub fn intro_function() {}\n')
                else:
                    extra.unlink()


class PrewarmIntegration(unittest.TestCase):
    def test_prewarm_selects_changed_rust_file_and_forwards_host_settings(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            repo = root / 'repo'
            repo.mkdir()
            git(repo, 'init', '-q')
            git(repo, 'config', 'user.email', 'test@example.com')
            git(repo, 'config', 'user.name', 'Test')
            (repo / 'src').mkdir()
            source = repo / 'src/lib.rs'
            source.write_text('pub fn before() {}\n')
            git(repo, 'add', '.')
            git(repo, 'commit', '-qm', 'base')
            base = git(repo, 'rev-parse', 'HEAD')
            source.write_text('pub fn intro() {}\n')
            for name in ('a/tests.rs', 'b/test_example.rs', 'c/widget_test.rs', 'd/tests/integration.rs'):
                path = repo / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text('fn test_helper() {}\n')
                git(repo, 'add', name)
            git(repo, 'commit', '-qam', 'intro')
            intro = git(repo, 'rev-parse', 'HEAD')
            source.write_text('pub fn fixed() {}\n')
            git(repo, 'commit', '-qam', 'fix')
            fix = git(repo, 'rev-parse', 'HEAD')
            receipt = root / 'calls.jsonl'
            fake = root / 'fake-bifrost'
            fake.write_text(f'''#!/usr/bin/env python3
import json, os, pathlib, sys
keys = ('BIFROST_OPEN_SEMANTIC_PACK_BUNDLE', 'BIFROST_POLICY_PACK_ROOT',
        'BIFROST_OPEN_PACKS_DISABLE', 'BIFROST_MCP_REQUEST_BUDGET_SECS',
        'BIFROST_OPEN_PACKS_OFFLINE', 'BIFROST_SEMANTIC_PACK_DOWNLOAD')
with pathlib.Path({str(receipt)!r}).open('a') as f:
    f.write(json.dumps({{'args': json.loads(sys.argv[sys.argv.index('--args') + 1]),
                        'env': {{k: os.environ.get(k) for k in keys}}}}) + '\\n')
print(json.dumps({{'isError': False}}))
''')
            fake.chmod(0o755)
            settings = {'BIFROST_OPEN_SEMANTIC_PACK_BUNDLE': '/host/bundle',
                        'BIFROST_POLICY_PACK_ROOT': '/host/policies',
                        'BIFROST_OPEN_PACKS_DISABLE': '1'}
            sealed_repository.seal(repo, root / 'sealed', intro, fix, fake, root / 'cache', base=base, settings=settings)
            calls = [json.loads(line) for line in receipt.read_text().splitlines()]
            self.assertEqual(len(calls), 3)
            self.assertEqual(calls[0]['args'], {'match': {'kind': 'callable'}, 'limit': 1})
            self.assertEqual(calls[1]['args']['where'], ['src/lib.rs'])
            self.assertEqual(calls[1]['args']['match']['kind'], 'callable')
            self.assertEqual(calls[1]['args']['steps'][-1]['op'], 'guarded_paths')
            self.assertEqual(calls[2]['args'], {'base': base, 'target': intro})
            for call in calls:
                self.assertEqual(call['env']['BIFROST_MCP_REQUEST_BUDGET_SECS'], '600')
                self.assertEqual(call['env']['BIFROST_OPEN_PACKS_OFFLINE'], '1')
                self.assertEqual(call['env']['BIFROST_SEMANTIC_PACK_DOWNLOAD'], 'off')
                for key, value in settings.items():
                    self.assertEqual(call['env'][key], value)
            override = {**settings, 'BIFROST_MCP_REQUEST_BUDGET_SECS': '123'}
            sealed_repository.prewarm(root / 'sealed', intro, fake, root / 'cache', settings=override)
            calls = [json.loads(line) for line in receipt.read_text().splitlines()]
            self.assertEqual([row['env']['BIFROST_MCP_REQUEST_BUDGET_SECS'] for row in calls[-2:]], ['123', '123'])
            (repo / 'notes.md').write_text('intro')
            git(repo, 'add', 'notes.md')
            git(repo, 'commit', '-qm', 'documentation intro')
            docs_intro = git(repo, 'rev-parse', 'HEAD')
            (repo / 'notes.md').write_text('fix')
            git(repo, 'commit', '-qam', 'documentation fix')
            docs_fix = git(repo, 'rev-parse', 'HEAD')
            sealed_repository.seal(repo, root / 'docs-sealed', docs_intro, docs_fix, fake, root / 'cache', settings=settings)
            calls = [json.loads(line) for line in receipt.read_text().splitlines()]
            self.assertEqual(len(calls), 6)
            self.assertNotIn('steps', calls[-1]['args'])
            (repo / 'a/tests.rs').write_text('fn changed_test() {}\n')
            git(repo, 'commit', '-qam', 'test-only intro')
            test_intro = git(repo, 'rev-parse', 'HEAD')
            (repo / 'a/tests.rs').write_text('fn fixed_test() {}\n')
            git(repo, 'commit', '-qam', 'test-only fix')
            test_fix = git(repo, 'rev-parse', 'HEAD')
            sealed_repository.seal(repo, root / 'tests-sealed', test_intro, test_fix, fake, root / 'cache', settings=settings)
            calls = [json.loads(line) for line in receipt.read_text().splitlines()]
            self.assertEqual(calls[-1]['args']['where'], ['a/tests.rs'])

    def test_launcher_scope_and_frozen_environment(self):
        from unittest.mock import patch
        import bifrost
        with patch.dict(os.environ, {'BIFROST_SEMANTIC_PACK_CATALOG': '/host/catalog',
                                    'FOO': 'must-not-reach-child', 'RUSTUP_HOME': '/host/rustup',
                                    'CARGO_HOME': '/host/cargo'}):
            settings = bifrost.host_settings()
            env = bifrost.child_environment('/host/cache', settings, '600')
            self.assertEqual(settings['BIFROST_SEMANTIC_PACK_CATALOG'], '/host/catalog')
            self.assertEqual(env['RUSTUP_HOME'], '/host/rustup')
            self.assertEqual(env['CARGO_HOME'], '/host/cargo')
            self.assertNotIn('FOO', env)
            argv = bifrost.command('/host/bifrost', ['--version'], env)
            self.assertEqual(argv[:8], ['systemd-run', '--user', '--scope', '-p', 'MemoryMax=48G',
                                        '-p', 'MemorySwapMax=0', 'env'])
            self.assertIn('BIFROST_SEMANTIC_PACK_CATALOG=/host/catalog', argv)
            self.assertNotIn('FOO=must-not-reach-child', argv)
            self.assertEqual(argv[-2:], ['/host/bifrost', '--version'])
            with patch.dict(os.environ, {'REVIEW_ARMS_TEST_UNSCOPED': '0'}), \
                 patch.object(bifrost.subprocess, 'Popen') as spawn:
                bifrost.launch('/host/bifrost', ['--version'], '/host/cache', settings, '600')
                self.assertEqual(spawn.call_args.args[0], argv)
                self.assertIsNone(spawn.call_args.kwargs['env'])
