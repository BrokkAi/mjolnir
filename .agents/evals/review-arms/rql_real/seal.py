#!/usr/bin/env python3
"""Create and validate a repository containing only the intro and its ancestors."""
import argparse
import json
from pathlib import Path
import subprocess

try:
    from .bifrost import host_settings, launch
except ImportError:  # Standalone CLI.
    from bifrost import host_settings, launch


def git(root, *args, check=True):
    return subprocess.run(['git', '-C', str(root), *args], check=check,
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)


def validate(mirror, root, intro, fix):
    expected = git(mirror, 'rev-parse', f'{intro}^{{tree}}').stdout.strip()
    actual = git(root, 'rev-parse', 'HEAD^{tree}').stdout.strip()
    if actual != expected or git(root, 'rev-parse', 'HEAD').stdout.strip() != intro:
        raise ValueError('sealed repository does not match intro')
    if git(root, 'cat-file', '-e', fix, check=False).returncode == 0:
        raise ValueError('fix is present in sealed repository')
    if git(root, 'for-each-ref').stdout or (root / '.git/objects/info/alternates').exists():
        raise ValueError('sealed repository has refs or alternates')
    if git(root, 'status', '--porcelain', '--untracked-files=all', '--ignored').stdout:
        raise ValueError('sealed repository has modified, untracked, or ignored files')
    if git(root, 'remote').stdout or git(root, 'rev-parse', '--is-shallow-repository').stdout.strip() != 'false':
        raise ValueError('sealed repository has a remote or is shallow')
    return actual


def seal(mirror, root, intro, fix, binary, cache, *, base=None, settings=None, prewarm_before_return=True):
    if git(mirror, 'rev-parse', '--is-shallow-repository').stdout.strip() != 'false':
        raise ValueError('mirror is shallow')
    if git(mirror, 'config', '--get-regexp', r'^remote\..*\.promisor$', check=False).returncode == 0:
        raise ValueError('mirror is partial')
    root.mkdir(parents=True)
    git(root, 'init', '-q')
    git(root, 'fetch', '-q', '--no-tags',
        '--upload-pack=git -c uploadpack.allowAnySHA1InWant=true upload-pack', str(mirror), intro)
    git(root, 'checkout', '-q', '--detach', 'FETCH_HEAD')
    (root / '.git/FETCH_HEAD').unlink()
    tree = validate(mirror, root, intro, fix)
    if prewarm_before_return:
        prewarm(root, intro, binary, cache, base=base, settings=settings)
    return tree


def prewarm(root, intro, binary, cache, *, base=None, settings=None):
    # Step 1 saw 24/52 calls reach 60 seconds; 300 seconds completed them.
    # Prewarming uses 600 seconds unless the host explicitly supplies a budget.
    settings = host_settings() if settings is None else settings
    def run_query(query, tool='query_code'):
        process = launch(binary, ['--root', str(root), '--tool', tool, '--args', json.dumps(query)],
                         cache, settings, '600', stdout=subprocess.PIPE, text=True)
        stdout, _ = process.communicate()
        if process.returncode:
            raise subprocess.CalledProcessError(process.returncode, process.args, output=stdout)
        payload = json.loads(stdout)
        if payload.get('isError'):
            raise RuntimeError(f"Bifrost prewarm query failed: {stdout}")

    run_query({'match': {'kind': 'callable'}, 'limit': 1})
    changed = git(root, 'diff-tree', '--no-commit-id', '--name-only', '-r', '-z', intro).stdout
    rust_files = [name for name in changed.split('\0') if name.endswith('.rs') and (root / name).is_file()]
    def is_test_file(name):
        path = Path(name)
        return ('tests' in path.parts or path.name == 'tests.rs' or path.name.endswith('_test.rs')
                or path.name.startswith('test_'))
    rust_file = next((name for name in rust_files if not is_test_file(name)), None)
    if rust_file is None and rust_files:
        rust_file = rust_files[0]
    if rust_file:
        query = {'where': [rust_file], 'match': {'kind': 'callable'},
                 'steps': [{'op': 'procedure_of'}, {'op': 'guarded_paths', 'event': 'call', 'depth': 0}],
                 'limit': 1}
        run_query(query)
    if base is not None:
        if git(root, 'merge-base', '--is-ancestor', base, intro, check=False).returncode:
            raise ValueError('prewarm base is not an ancestor of intro')
        run_query({'base': base, 'target': intro}, tool='analyze_diff')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ('mirror', 'root', 'binary', 'cache'):
        parser.add_argument('--' + name, type=Path, required=True)
    for name in ('intro', 'fix'):
        parser.add_argument('--' + name, required=True)
    parser.add_argument('--base')
    args = parser.parse_args()
    print(seal(args.mirror.resolve(), args.root.resolve(), args.intro, args.fix,
               args.binary.resolve(), args.cache.resolve(), base=args.base))


if __name__ == '__main__':
    main()
