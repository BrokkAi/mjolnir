#!/usr/bin/env python3
"""Create and validate a repository containing only the intro and its ancestors."""
import argparse
import os
from pathlib import Path
import subprocess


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


def seal(mirror, root, intro, fix, binary, cache):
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
    env = dict(os.environ, BIFROST_CACHE_DIR=str(cache), BIFROST_CACHE_GC='0',
               BIFROST_OPEN_PACKS_OFFLINE='1', BIFROST_SEMANTIC_PACK_DOWNLOAD='off')
    subprocess.run([str(binary), '--root', str(root), '--tool', 'query_code',
                    '--args', '{"match":{"kind":"function"},"limit":1}'],
                   env=env, check=True, stdout=subprocess.DEVNULL)
    return tree


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ('mirror', 'root', 'binary', 'cache'):
        parser.add_argument('--' + name, type=Path, required=True)
    for name in ('intro', 'fix'):
        parser.add_argument('--' + name, required=True)
    args = parser.parse_args()
    print(seal(args.mirror.resolve(), args.root.resolve(), args.intro, args.fix,
               args.binary.resolve(), args.cache.resolve()))


if __name__ == '__main__':
    main()
