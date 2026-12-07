#!/usr/bin/env python3
"""Start the server from the session's host-owned assignment."""
import hashlib
import json
import os
from pathlib import Path
import re
import sys

config_path, session = sys.argv[1:]
if not re.fullmatch(r'[0-9a-f]{32}', session):
    sys.exit('invalid session ID')
entry = json.loads(Path(config_path).read_text())['sessions'][session]
if entry['arm'] != 'R-real':
    sys.exit('invalid arm')
binary = Path(entry['binary'])
if hashlib.sha256(binary.read_bytes()).hexdigest() != entry['binary_sha256']:
    sys.exit('Bifrost binary hash changed')
proxy = Path(__file__).resolve().with_name('proxy.py')
command = ['systemd-run', '--user', '--scope', '-p', 'MemoryMax=48G',
           sys.executable, '-B', str(proxy)]
for name in ('binary', 'root', 'cache', 'log', 'diff', 'base', 'intro', 'binary_sha256', 'binary_version'):
    command.extend(['--' + name.replace('_', '-'), entry[name]])
command.extend(['--session', session, '--bifrost-environment',
                json.dumps(entry.get('bifrost_environment', {}))])
os.execvp(command[0], command)
