#!/usr/bin/env python3
"""A signed-in viewer's session terminal is a real shell that ends with its owner.

Build mj and mj-worker first (`go/scripts/build.sh`). The run uses its own
configuration and data directories; no host instance is touched. With a real
daemon, a real worker and the fake harness, it checks what the desktop app's
terminal relies on:

- the shell starts in the session's working directory on a pseudo-terminal of
  the size the viewer asked for, and its exit status is reported;
- the API token, which agents can hold, cannot open one;
- stopping the daemon ends a shell that is still open, and its process with it.
"""
import argparse
import http.cookiejar
import json
import os
from pathlib import Path
import queue
import re
import subprocess
import threading
import time
import urllib.error
import urllib.request

import reliability_lab

WAIT = 60
TERMINAL_ID_HEADER = "x-mjolnir-terminal-id"


class Terminal:
    """One open session terminal: its id, and its output as it arrives."""

    def __init__(self, opener, base, session, cols, rows):
        request = urllib.request.Request(
            f"{base}/api/v1/viewer/sessions/{session}/terminal",
            data=json.dumps({"cols": cols, "rows": rows}).encode(),
            headers={"content-type": "application/json"},
        )
        self.opener = opener
        self.base = base
        self.response = opener.open(request, timeout=WAIT)
        self.id = self.response.headers[TERMINAL_ID_HEADER]
        assert self.id, dict(self.response.headers)
        self.text = ""
        self.frames = queue.Queue()
        threading.Thread(target=self._read, daemon=True).start()

    def _read(self):
        try:
            for line in self.response:
                self.frames.put(json.loads(line))
            self.frames.put({"Ended": "the response ended"})
        except Exception as error:  # A cut connection is one of the outcomes under test.
            self.frames.put({"Ended": repr(error)})

    def send(self, text):
        request = urllib.request.Request(
            f"{self.base}/api/v1/viewer/terminals/{self.id}/input",
            data=json.dumps({"Bytes": list(text.encode())}).encode(),
            headers={"content-type": "application/json"},
        )
        with self.opener.open(request, timeout=WAIT) as response:
            assert response.status == 204, response.status

    def until(self, done, description):
        """Collect output until `done(frame)` is true of a frame that is not bytes, or of the text so far."""
        deadline = time.monotonic() + WAIT
        while time.monotonic() < deadline:
            try:
                frame = self.frames.get(timeout=0.2)
            except queue.Empty:
                continue
            if "Bytes" in frame:
                self.text += bytes(frame["Bytes"]).decode(errors="replace")
                if done(None):
                    return None
            elif done(frame):
                return frame
            else:
                raise AssertionError(f"waiting for {description}, the terminal reported {frame}: {self.text!r}")
        raise AssertionError(f"timed out waiting for {description}: {self.text!r}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--mj", type=Path, required=True)
    parser.add_argument("--worker", type=Path, required=True)
    args = parser.parse_args()
    lab = reliability_lab.Lab(args.mj, "viewer-session-terminal", 1)
    environment = None
    try:
        lab.prepare()
        with (lab.config / "config.toml").open("a") as config:
            config.write("\n[jev]\nenabled = false\n[github.watch]\nenabled = false\n")
        # The login shell must not depend on the host account's startup files.
        environment = {**lab.environment(), "MJ_WORKER_BINARY": str(args.worker.resolve()), "SHELL": "/bin/sh", "ENV": ""}

        def cli(*arguments):
            result = subprocess.run([str(args.mj.resolve()), *arguments], env=environment,
                                    capture_output=True, text=True, timeout=WAIT * 2)
            assert result.returncode == 0, (arguments, result.stdout, result.stderr)
            return result.stdout

        cli("workspaces", "create", "Terminal")
        session = json.loads(cli("new", "--workspace", "Terminal", "--profile", "fake", "--target", "localhost",
                                 "--project-directory", str(lab.project), "--subagents", "none", "--json"))["session_id"]
        status = cli("daemon", "status")
        base = re.search(r"web viewer (http://[^/;\s]+)", status).group(1)
        code = re.search(r"viewer code (\d+)", status).group(1)
        opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
        sign_in = urllib.request.Request(f"{base}/auth/session", data=json.dumps({"code": code}).encode(),
                                         headers={"content-type": "application/json"})
        with opener.open(sign_in, timeout=WAIT) as response:
            assert response.status == 204, response.status
        # `mj new` answers once the session is registered; its target and
        # worker are ready when the daemon can say where the agent works.
        deadline = time.monotonic() + WAIT
        while True:
            try:
                with opener.open(f"{base}/api/v1/sessions/{session}/working-context", timeout=WAIT) as response:
                    cwd = json.load(response)["cwd"].rstrip("/")
                break
            except urllib.error.HTTPError as error:
                if error.code != 503 or time.monotonic() > deadline:
                    raise
                time.sleep(0.2)

        # An agent's credential opens no shell.
        refused = urllib.request.Request(
            f"{base}/api/v1/viewer/sessions/{session}/terminal", data=b'{"cols":80,"rows":24}',
            headers={"content-type": "application/json", "authorization": f"Bearer {cli('api-token').strip()}"})
        try:
            urllib.request.urlopen(refused, timeout=WAIT)
            raise AssertionError("the API token opened a session terminal")
        except urllib.error.HTTPError as error:
            assert error.code == 401, error.code

        first = Terminal(opener, base, session, 100, 30)
        first.send('echo "at=$PWD size=$(stty size)"; exit 3\n')
        exited = first.until(lambda frame: frame is not None and "Exited" in frame, "the shell's exit")
        assert exited == {"Exited": {"code": 3}}, exited
        assert f"at={cwd} size=30 100" in first.text, (cwd, first.text)

        second = Terminal(opener, base, session, 80, 24)
        second.send('echo "pid=$$"\n')
        second.until(lambda frame: frame is None and re.search(r"pid=\d+", second.text), "the shell's pid")
        shell = int(re.search(r"pid=(\d+)", second.text).group(1))
        assert reliability_lab.process_is_running(shell), shell
        cli("daemon", "stop")
        ended = second.until(lambda frame: frame is not None, "the daemon's stop to end the terminal")
        assert "Exited" not in ended, ended
        deadline = time.monotonic() + WAIT
        while reliability_lab.process_is_running(shell) and time.monotonic() < deadline:
            time.sleep(0.05)
        assert not reliability_lab.process_is_running(shell), f"shell {shell} outlived the daemon that owned it"
        print(json.dumps({"session": session, "cwd": cwd, "artifacts": str(lab.root)}))
    finally:
        if environment is not None and (lab.data / "daemon.json").exists():
            subprocess.run([str(args.mj.resolve()), "daemon", "stop"], env=environment, capture_output=True, timeout=WAIT)
        if (lab.data / "daemon.log").exists():
            (lab.root / "daemon.log").write_bytes((lab.data / "daemon.log").read_bytes())
        lab.cleanup_owned()


if __name__ == "__main__":
    main()
