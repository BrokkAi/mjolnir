#!/usr/bin/env python3
"""Behavior checks for how the reliability lab stops the processes it owns.
Run directly: python3 tests/e2e/reliability_lab.test.py

No Mjolnir binary runs. The stand-ins for daemons and workers are Python
sleepers whose command lines name the lab's runtime, which is one of the ways
a lab recognizes its own processes. Each starts in its own session, as the
real ones detach, so it outlives the process that started it.
"""

from __future__ import annotations

import base64
import json
import socket
import struct
from concurrent.futures import ThreadPoolExecutor
import os
import pathlib
import shutil
import signal
import subprocess
import sys
import tempfile
import textwrap
import time
import unittest

SCRIPT_DIR = pathlib.Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from reliability_lab import Lab, daemon_request, process_is_running  # noqa: E402
from session_cpu_usage import CpuLab  # noqa: E402

HEL = pathlib.Path("/bin/true")
SLEEPER = "import time; time.sleep(300)"
# LEADER_EXITS is a process whose leader thread exits while another thread
# runs on. pthread_exit ends only the calling thread, unlike exit; the other
# thread touches the file named by its argument once it runs.
LEADER_EXITS = textwrap.dedent(
    """
    import ctypes, pathlib, sys, threading, time
    def run():
        pathlib.Path(sys.argv[1]).touch()
        time.sleep(300)
    threading.Thread(target=run).start()
    ctypes.CDLL(None).pthread_exit(None)
    """
)


# zombie is the raw state letter, the leader thread's, on purpose: it checks
# that a stand-in has exited and waits only to be reaped.
def zombie(pid: int) -> bool:
    try:
        stat = pathlib.Path(f"/proc/{pid}/stat").read_text()
    except FileNotFoundError:
        return False
    return stat.rsplit(")", 1)[1].split()[0] == "Z"


def eventually(predicate, timeout: float = 30.0) -> bool:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return True
        time.sleep(0.05)
    return predicate()


def watchdogs(root: pathlib.Path) -> list[int]:
    found = []
    for entry in pathlib.Path("/proc").iterdir():
        if not entry.name.isdigit():
            continue
        try:
            command = (entry / "cmdline").read_bytes().split(b"\0")
        except OSError:
            continue
        if str(root).encode() in command and b"reliability_lab.watch(sys.argv[2])" in b" ".join(command):
            found.append(int(entry.name))
    return found


class LabCleanupTest(unittest.TestCase):
    def setUp(self) -> None:
        self.artifacts = pathlib.Path(tempfile.mkdtemp(prefix="reliability-lab-test-"))
        self.addCleanup(shutil.rmtree, self.artifacts, ignore_errors=True)
        previous = os.environ.get("MJ_RELIABILITY_ARTIFACTS")
        os.environ["MJ_RELIABILITY_ARTIFACTS"] = str(self.artifacts)
        self.addCleanup(self.restore_artifacts, previous)

    @staticmethod
    def restore_artifacts(previous: str | None) -> None:
        if previous is None:
            os.environ.pop("MJ_RELIABILITY_ARTIFACTS", None)
        else:
            os.environ["MJ_RELIABILITY_ARTIFACTS"] = previous

    def discard(self, root: pathlib.Path) -> None:
        lab = Lab.reopen(root)
        lab.cleanup_owned()
        shutil.rmtree(lab.runtime_root, ignore_errors=True)

    def run_driver(self, body: str) -> tuple[subprocess.Popen[str], pathlib.Path, pathlib.Path, int]:
        """Start a driver that prepares a lab, starts one owned sleeper, and
        reports them; `body` then runs with `lab` and `sleeper` in scope."""
        code = textwrap.dedent(
            """
            import pathlib, subprocess, sys, time
            sys.path.insert(0, sys.argv[1])
            from reliability_lab import Lab
            lab = Lab(pathlib.Path(sys.argv[2]), "watchdog-test", 1)
            sleeper = subprocess.Popen(
                [sys.executable, "-c", sys.argv[3], str(lab.runtime_root)], start_new_session=True
            )
            print(lab.root, lab.runtime_root, sleeper.pid, flush=True)
            """
        ) + textwrap.dedent(body)
        driver = subprocess.Popen(
            [sys.executable, "-c", code, str(SCRIPT_DIR), str(HEL), SLEEPER],
            stdout=subprocess.PIPE,
            text=True,
            start_new_session=True,
        )
        self.addCleanup(driver.wait)
        root, runtime, pid = driver.stdout.readline().split()
        driver.stdout.close()
        self.addCleanup(self.discard, pathlib.Path(root))
        return driver, pathlib.Path(root), pathlib.Path(runtime), int(pid)

    # Hard-won: 01c181f: one-time cleanup scans missed child processes started during teardown.
    def test_cleanup_stops_a_process_that_a_stopping_process_starts(self) -> None:
        lab = Lab(HEL, "cleanup-test", 1, watchdog=False)
        self.addCleanup(self.discard, lab.root)
        # Like a supervisor that starts a replacement while it is stopped.
        replacing = textwrap.dedent(
            """
            import signal, subprocess, sys, time
            def replace(*_):
                subprocess.Popen([sys.executable, "-c", sys.argv[1], sys.argv[2]], start_new_session=True)
                sys.exit(0)
            signal.signal(signal.SIGTERM, replace)
            print("ready", flush=True)
            time.sleep(300)
            """
        )
        process = subprocess.Popen(
            [sys.executable, "-c", replacing, SLEEPER, str(lab.runtime_root)],
            stdout=subprocess.PIPE,
            text=True,
            start_new_session=True,
        )
        self.addCleanup(process.wait)
        self.assertEqual(process.stdout.readline().strip(), "ready")
        process.stdout.close()

        lab.cleanup_owned()

        self.assertEqual(lab.owned_processes(), [])

    # Hard-won: 01c181f: killed or timed-out drivers left lab processes and runtime files behind.
    def test_the_watchdog_stops_what_a_killed_driver_left_running(self) -> None:
        driver, root, runtime, sleeper = self.run_driver("time.sleep(300)")

        # Kill the driver's whole process group, as a timeout or a closed
        # terminal does, so none of its own cleanup can run.
        os.killpg(driver.pid, signal.SIGKILL)

        self.assertTrue(eventually(lambda: not process_is_running(sleeper)), "the watchdog left the owned process running")
        self.assertTrue(eventually(lambda: not runtime.exists()), "the watchdog left the abandoned runtime")
        trace = json.loads((root / "trace.json").read_text())
        self.assertEqual(trace["outcome"], "abandoned")
        self.assertTrue(any(entry.startswith(f"{sleeper} ") for entry in trace["watchdog"]["stopped"]))
        self.assertIsNone(trace["watchdog"]["remaining"])

    def test_the_watchdog_leaves_alone_a_lab_its_driver_cleaned_up(self) -> None:
        # A driver that stops its processes but keeps the runtime for
        # diagnosis, as a failed session-move run does.
        driver, root, runtime, sleeper = self.run_driver("lab.cleanup_owned()")
        self.assertEqual(driver.wait(), 0)

        self.assertTrue(eventually(lambda: not watchdogs(root)), "the watchdog did not exit")
        self.assertFalse(process_is_running(sleeper))
        self.assertTrue(runtime.exists(), "the watchdog removed a runtime the driver kept")
        self.assertNotIn("watchdog", json.loads((root / "trace.json").read_text()))

    # Hard-won: 6ba4e2bf8: PID 1 kept a cleanly stopped reliability daemon as a zombie.
    def test_daemon_stop_accepts_an_exited_zombie(self) -> None:
        lab = Lab(HEL, "cleanup-test", 1, watchdog=False)
        self.addCleanup(self.discard, lab.root)
        daemon = subprocess.Popen([sys.executable, "-c", "pass"])
        self.addCleanup(daemon.wait)
        self.assertTrue(eventually(lambda: zombie(daemon.pid)), "child did not become a zombie")

        lab.daemon_pid = daemon.pid
        lab.stop_daemon()

    def test_a_failed_teardown_keeps_the_runtime_and_is_recorded_beside_the_outcome(self) -> None:
        for seed, saved, failure in ((1, "passed", None), (2, "failed", "the scenario failed first")):
            lab = Lab(HEL, "teardown-test", seed, watchdog=False)
            sleeper = subprocess.Popen([sys.executable, "-c", SLEEPER, str(lab.runtime_root)], start_new_session=True)
            self.addCleanup(sleeper.wait)
            self.addCleanup(self.discard, lab.root)
            lab.trace["outcome"] = saved
            if failure is not None:
                lab.trace["failure"] = failure
            lab.write_trace()

            with self.assertRaisesRegex(Exception, "owned processes remained"):
                lab.remove_runtime()

            self.assertTrue(lab.runtime_root.exists())
            trace = json.loads(lab.trace_path.read_text())
            self.assertEqual(trace["outcome"], "failed")
            self.assertIn("owned processes remained", trace["cleanup_error"])
            self.assertEqual(trace.get("failure"), failure)

    # Hard-won: 01c181f: the cleanup runbook missed re-execed workers and removed no runtime state.
    def test_finishing_a_luna_lab_stops_its_processes_and_removes_its_runtime(self) -> None:
        lab = Lab(HEL, "luna-manual", 1, watchdog=False)
        self.addCleanup(self.discard, lab.root)
        sleeper = subprocess.Popen([sys.executable, "-c", SLEEPER, str(lab.runtime_root)], start_new_session=True)
        self.addCleanup(sleeper.wait)

        finished = subprocess.run(
            [sys.executable, str(SCRIPT_DIR / "finish-luna-lab.py"), str(lab.root)],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )

        self.assertEqual(finished.returncode, 0, finished.stderr)
        self.assertTrue(eventually(lambda: not process_is_running(sleeper.pid)))
        self.assertFalse(lab.runtime_root.exists())
        self.assertEqual((lab.root / "leaks.txt").read_text(), "")



class ProcessIsRunningTests(unittest.TestCase):
    # Linux shows the leader thread's state for the whole process, so a
    # process whose leader has exited reads `Z` while its other thread still
    # runs. It has exited only once the leader is its last thread.
    def test_a_process_runs_until_its_last_thread_exits(self) -> None:
        ready = pathlib.Path(tempfile.mkdtemp()) / "ready"
        self.addCleanup(shutil.rmtree, ready.parent)
        child = subprocess.Popen([sys.executable, "-c", LEADER_EXITS, str(ready)])
        self.addCleanup(child.wait)
        self.addCleanup(child.kill)
        self.assertTrue(eventually(lambda: ready.exists() and zombie(child.pid)), "the leader thread did not exit")
        self.assertTrue(process_is_running(child.pid))

        child.kill()
        # Nothing reaps the child until the cleanup's wait, so it stays a
        # zombie with only its leader left.
        self.assertTrue(eventually(lambda: not process_is_running(child.pid)))
        self.assertTrue(zombie(child.pid))

class CpuAcceptanceCleanupTests(unittest.TestCase):
    # Hard-won: e584948ba: shutdown failures skipped process and container cleanup.
    def test_shutdown_failures_do_not_skip_later_cleanup(self):
        calls = []

        class FailedRun:
            def stop_daemon(self):
                calls.append("daemon")
                raise RuntimeError("daemon stop failed")

            def cleanup_owned(self):
                calls.append("processes")
                raise RuntimeError("process cleanup failed")

            def cleanup_cpu_containers(self):
                calls.append("containers")

            def capture_process_tree(self):
                calls.append("evidence")

            def integrity(self):
                calls.append("integrity")

        with self.assertRaisesRegex(RuntimeError, "process cleanup failed"):
            CpuLab.cleanup_cpu_run(FailedRun())
        self.assertEqual(calls, ["daemon", "processes", "containers", "evidence", "integrity"])


class DaemonReplyTests(unittest.TestCase):
    # Hard-won: ee1e226e5: daemon reply byte fragments switched to base64 strings.
    def test_chunked_reply_reassembles_more_than_one_pipe_buffer(self):
        expected = {"reply": "runtime_changes", "value": {"Snapshot": {"projection": {"payload": "large reply " * 20000}}}}
        body = json.dumps(expected).encode()
        self.assertGreater(len(body), 64 * 1024)
        with tempfile.TemporaryDirectory() as root, socket.socket() as listener, ThreadPoolExecutor(max_workers=1) as executor:
            listener.bind(("127.0.0.1", 0))
            listener.listen(1)
            listener.settimeout(5)
            port = listener.getsockname()[1]
            pathlib.Path(root, "daemon.json").write_text(json.dumps({"protocol_version": 1, "token": "fixture", "address": f"127.0.0.1:{port}"}))

            def serve():
                connection, _ = listener.accept()
                with connection:
                    connection.settimeout(5)
                    def receive_exact(length):
                        result = bytearray()
                        while len(result) < length:
                            chunk = connection.recv(length - len(result))
                            if not chunk:
                                raise AssertionError("client disconnected")
                            result.extend(chunk)
                        return result
                    length = struct.unpack(">I", receive_exact(4))[0]
                    request = json.loads(receive_exact(length))
                    self.assertEqual(request["request_id"], 99)
                    for offset in range(0, len(body), 64 * 1024):
                        chunk = body[offset:offset + 64 * 1024]
                        payload = json.dumps({"protocol_version": 1, "request_id": 99, "result": {"Ok": {"reply": "reply_chunk", "value": {"bytes": base64.b64encode(chunk).decode("ascii"), "finished": offset + 64*1024 >= len(body)}}}}).encode()
                        header = struct.pack(">I", len(payload))
                        connection.sendall(header[:2])
                        connection.sendall(header[2:] + payload)

            future = executor.submit(serve)
            self.assertEqual(daemon_request(pathlib.Path(root), {"action": "runtime_changes"}), expected)
            future.result(timeout=5)


if __name__ == "__main__":
    unittest.main()
