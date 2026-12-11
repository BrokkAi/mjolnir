#!/usr/bin/env python3
"""Native Windows regression: runner death kills suspended and spawned children."""
import ctypes
from ctypes import wintypes
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time

import claude_stripped_credentials as check


def wait_file(path, runner, expected):
    deadline = time.monotonic() + 15
    while True:
        if path.exists():
            values = path.read_text().split()
            if len(values) == expected and all(value.isdecimal() for value in values):
                return values
        if runner.poll() is not None:
            raise AssertionError(f"runner exited early: {runner.returncode}")
        if time.monotonic() >= deadline:
            raise AssertionError(f"runner did not write {path}")
        time.sleep(0.05)


def run_fixture(mode, directory):
    ready = directory / "ready"
    if mode == "before-assignment":
        original = check.windows_job_for
        def barrier(process):
            ready.write_text(str(process.pid))
            time.sleep(60)
            return original(process)
        check.windows_job_for = barrier
        code = "import time; time.sleep(60)"
        check.Jsonl([sys.executable, "-c", code], directory, os.environ.copy())
    else:
        code = ("import os,pathlib,subprocess,sys,time; "
                "p=subprocess.Popen([sys.executable,'-c','import time; time.sleep(60)']); "
                "pathlib.Path(sys.argv[1]).write_text(str(os.getpid())+' '+str(p.pid)); time.sleep(60)")
        check.Jsonl([sys.executable, "-c", code, str(ready)], directory, os.environ.copy())
        time.sleep(60)


def main():
    if os.name != "nt":
        print("skip: Windows job objects required")
        return
    if len(sys.argv) == 3 and sys.argv[1] == "--runner":
        run_fixture(sys.argv[2], Path(os.environ["MJ_TEST_JOB_DIRECTORY"]))
        return
    kernel = ctypes.WinDLL("kernel32", use_last_error=True)
    kernel.OpenProcess.argtypes = [wintypes.DWORD, wintypes.BOOL, wintypes.DWORD]
    kernel.OpenProcess.restype = wintypes.HANDLE
    kernel.WaitForSingleObject.argtypes = [wintypes.HANDLE, wintypes.DWORD]
    kernel.WaitForSingleObject.restype = wintypes.DWORD
    kernel.TerminateProcess.argtypes = [wintypes.HANDLE, wintypes.UINT]
    kernel.TerminateProcess.restype = wintypes.BOOL
    kernel.CloseHandle.argtypes = [wintypes.HANDLE]
    with tempfile.TemporaryDirectory(prefix="claude-job-check-") as temp:
        directory = Path(temp)
        for mode in ("before-assignment", "after-grandchild"):
            ready = directory / "ready"
            ready.unlink(missing_ok=True)
            env = {**os.environ, "MJ_TEST_JOB_DIRECTORY": str(directory)}
            runner = subprocess.Popen([sys.executable, __file__, "--runner", mode], env=env)
            handles = []
            try:
                for pid in wait_file(ready, runner, 1 if mode == "before-assignment" else 2):
                    handle = kernel.OpenProcess(0x100001, False, int(pid))  # SYNCHRONIZE | TERMINATE
                    if not handle:
                        raise ctypes.WinError(ctypes.get_last_error())
                    handles.append(handle)
                runner.kill()
                runner.wait(timeout=10)
                for handle in handles:
                    if kernel.WaitForSingleObject(handle, 10000) != 0:
                        raise AssertionError(f"{mode}: child survived runner termination")
            finally:
                if runner.poll() is None:
                    runner.kill()
                    runner.wait(timeout=10)
                for handle in handles:
                    if kernel.WaitForSingleObject(handle, 0) != 0:
                        kernel.TerminateProcess(handle, 1)
                        kernel.WaitForSingleObject(handle, 10000)
                    kernel.CloseHandle(handle)
    print("ok: runner death terminates suspended and descendant processes")


if __name__ == "__main__":
    main()
