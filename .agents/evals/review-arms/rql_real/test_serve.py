"""Exercise the no-PAM forced command's user-bus environment."""
import os
from pathlib import Path
import socket
import subprocess
import tempfile
import unittest


class ForcedCommandEnvironment(unittest.TestCase):
    def test_missing_default_user_bus_reports_exact_path(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            fake_id = root / 'id'
            fake_id.write_text('#!/bin/sh\ncase "$1" in -u) echo 4294900000;; -un) echo study-user;; esac\n')
            fake_id.chmod(0o755)
            env = {key: value for key, value in os.environ.items()
                   if key not in ('XDG_RUNTIME_DIR', 'DBUS_SESSION_BUS_ADDRESS')}
            env.update(PATH=str(root) + os.pathsep + os.environ['PATH'], SSH_ORIGINAL_COMMAND='session')
            script = Path(__file__).with_name('serve-bifrost.sh')
            result = subprocess.run([str(script), 'config', 'session'], env=env, text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn('/run/user/4294900000/bus', result.stderr)
            self.assertIn('loginctl enable-linger study-user', result.stderr)

    def test_configured_runtime_defaults_bus_and_exports_both_variables(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            runtime = root / 'runtime'
            runtime.mkdir()
            receipt = root / 'environment'
            fake_python = root / 'python3'
            fake_python.write_text('#!/bin/sh\nprintf "%s\\n%s\\n" "$XDG_RUNTIME_DIR" "$DBUS_SESSION_BUS_ADDRESS" > "$TEST_RECEIPT"\n')
            fake_python.chmod(0o755)
            env = {key: value for key, value in os.environ.items() if key != 'DBUS_SESSION_BUS_ADDRESS'}
            env.update(PATH=str(root) + os.pathsep + os.environ['PATH'], XDG_RUNTIME_DIR=str(runtime),
                       SSH_ORIGINAL_COMMAND='session', TEST_RECEIPT=str(receipt))
            script = Path(__file__).with_name('serve-bifrost.sh')
            with socket.socket(socket.AF_UNIX) as bus:
                bus.bind(str(runtime / 'bus'))
                result = subprocess.run([str(script), 'config', 'session'], env=env, text=True, capture_output=True)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(receipt.read_text().splitlines(), [str(runtime), f'unix:path={runtime}/bus'])
                env['DBUS_SESSION_BUS_ADDRESS'] = f'unix:path={runtime}/bus'
                result = subprocess.run([str(script), 'config', 'session'], env=env, text=True, capture_output=True)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(receipt.read_text().splitlines(), [str(runtime), env['DBUS_SESSION_BUS_ADDRESS']])
            (runtime / 'bus').unlink()
            result = subprocess.run([str(script), 'config', 'session'], env=env, text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(str(runtime / 'bus'), result.stderr)
            self.assertIn('loginctl enable-linger', result.stderr)
