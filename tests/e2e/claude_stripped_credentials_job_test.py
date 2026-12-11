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


def process_creation_time(handle):
    kernel = ctypes.WinDLL("kernel32", use_last_error=True)
    kernel.GetProcessTimes.argtypes = [wintypes.HANDLE] + [ctypes.POINTER(wintypes.FILETIME)] * 4
    kernel.GetProcessTimes.restype = wintypes.BOOL
    created, exited, kernel_time, user_time = (wintypes.FILETIME() for _ in range(4))
    if not kernel.GetProcessTimes(handle, ctypes.byref(created), ctypes.byref(exited),
                                  ctypes.byref(kernel_time), ctypes.byref(user_time)):
        raise ctypes.WinError(ctypes.get_last_error())
    return created.dwLowDateTime | (created.dwHighDateTime << 32)


def wait_file(path, runner, expected):
    deadline = time.monotonic() + 15
    while True:
        if path.exists():
            text = path.read_text()
            values = text.splitlines()
            if text.endswith("\n") and len(values) == expected and all(len(value.split(":")) == 2 and
                                                all(part.isdecimal() for part in value.split(":"))
                                                for value in values):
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
            ready.write_text(f"{process.pid}:{process_creation_time(int(process._handle))}\n")
            time.sleep(60)
            return original(process)
        check.windows_job_for = barrier
        code = "import time; time.sleep(60)"
        check.Jsonl([sys.executable, "-c", code], directory, os.environ.copy())
    elif mode == "after-grandchild":
        check.Jsonl([sys.executable, __file__, "--fixture-parent", str(ready)], directory, os.environ.copy())
        time.sleep(60)
    else:
        child = check.Jsonl([sys.executable, "-c", "pass"], directory, os.environ.copy())
        created = process_creation_time(int(child.process._handle))
        child.process.wait(timeout=10)
        ready.write_text(f"{child.process.pid}:{created}\n")
        time.sleep(60)


def open_verified_process(kernel, pid, created):
    # SYNCHRONIZE | QUERY_LIMITED_INFORMATION | TERMINATE
    handle = kernel.OpenProcess(0x101001, False, pid)
    if not handle:
        error = ctypes.get_last_error()
        if error == 87:  # ERROR_INVALID_PARAMETER: PID no longer exists.
            return None
        raise ctypes.WinError(error)
    try:
        if process_creation_time(handle) == created:
            return handle
    except Exception:
        kernel.CloseHandle(handle)
        raise
    kernel.CloseHandle(handle)
    return None  # This PID now names a different process.


def require_running_process(kernel, pid, created):
    handle = open_verified_process(kernel, pid, created)
    if handle is None:
        raise AssertionError("fixture process not running before the kill")
    status = kernel.WaitForSingleObject(handle, 0)
    if status == 0xFFFFFFFF:  # WAIT_FAILED is not evidence of termination.
        error = ctypes.WinError(ctypes.get_last_error())
        kernel.CloseHandle(handle)
        raise error
    if status != 258:  # WAIT_TIMEOUT: the process has not exited.
        kernel.CloseHandle(handle)
        raise AssertionError("fixture process not running before the kill")
    return handle


def main():
    if os.name != "nt":
        print("skip: Windows job objects required")
        return
    if len(sys.argv) == 3 and sys.argv[1] == "--fixture-parent":
        kernel = ctypes.WinDLL("kernel32", use_last_error=True)
        kernel.GetCurrentProcess.restype = wintypes.HANDLE
        child = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(60)"])
        parent_id = f"{os.getpid()}:{process_creation_time(kernel.GetCurrentProcess())}"
        child_id = f"{child.pid}:{process_creation_time(int(child._handle))}"
        Path(sys.argv[2]).write_text(parent_id + "\n" + child_id + "\n")
        time.sleep(60)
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
    kernel.GetCurrentProcess.restype = wintypes.HANDLE
    if open_verified_process(kernel, os.getpid(), process_creation_time(kernel.GetCurrentProcess()) + 1) is not None:
        raise AssertionError("reused PID was accepted despite a different creation time")
    with tempfile.TemporaryDirectory(prefix="claude-job-check-") as temp:
        directory = Path(temp)
        for mode in ("before-assignment", "after-grandchild", "early-exit"):
            ready = directory / "ready"
            ready.unlink(missing_ok=True)
            env = {**os.environ, "MJ_TEST_JOB_DIRECTORY": str(directory)}
            runner = subprocess.Popen([sys.executable, __file__, "--runner", mode], env=env)
            handles = []
            try:
                try:
                    for identity in wait_file(ready, runner, 2 if mode == "after-grandchild" else 1):
                        pid, created = (int(value) for value in identity.split(":"))
                        handles.append(require_running_process(kernel, pid, created))
                except AssertionError as error:
                    if mode != "early-exit" or "fixture process not running before the kill" not in str(error):
                        raise
                    continue
                if mode == "early-exit":
                    raise AssertionError("early-exit fixture was incorrectly counted as running")
                if runner.poll() is not None:
                    raise AssertionError("fixture runner exited before the kill")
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
