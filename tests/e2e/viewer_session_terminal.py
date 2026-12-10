#!/usr/bin/env python3
"""A session's terminal is one real shell that its worker owns.

Build mj and mj-worker first (`go/scripts/build.sh`). The run uses its own
configuration and data directories; no host instance is touched. With a real
daemon, a real worker and the fake harness, it checks what the desktop app's
terminal relies on:

- the shell starts in the session's working directory on a pseudo-terminal of
  the size the viewer asked for;
- the API token, which agents can hold, cannot attach to one;
- a second attachment is given the same shell, with what it printed before;
- the shell outlives `mj daemon restart`: the same process answers afterwards,
  what it printed while no viewer was attached arrives, and what a viewer
  already had is not sent again;
- the shell's exit status is reported, and ending a shell ends its process.
"""
import argparse
import base64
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
    """One attachment to a session terminal: the shell's id, and its output as it arrives."""

    def __init__(self, opener, base, session, cols, rows, terminal=None, after=None):
        body = {"cols": cols, "rows": rows}
        if terminal is not None:
            body.update({"terminal_id": terminal, "after": after})
        request = urllib.request.Request(
            f"{base}/api/v1/viewer/sessions/{session}/terminal",
            data=json.dumps(body).encode(),
            headers={"content-type": "application/json"},
        )
        self.opener = opener
        self.url = f"{base}/api/v1/viewer/sessions/{session}/terminal"
        try:
            self.response = opener.open(request, timeout=WAIT)
        except urllib.error.HTTPError as error:
            raise AssertionError(f"attach answered {error.code}: {error.read().decode(errors='replace')}") from error
        self.id = self.response.headers[TERMINAL_ID_HEADER]
        assert self.id, dict(self.response.headers)
        self.text = ""
        # The offset of the first output byte this attachment lacks.
        self.next = after or 0
        self.resets = 0
        # How much the shell had printed when this attachment was made; the
        # first frame says.
        self.live_from = None
        self.frames = queue.Queue()
        threading.Thread(target=self._read, daemon=True).start()

    def _read(self):
        try:
            for line in self.response:
                self.frames.put(json.loads(line))
            self.frames.put({"cut": "the response ended"})
        except Exception as error:  # A cut connection is one of the outcomes under test.
            self.frames.put({"cut": repr(error)})

    def send(self, text):
        request = urllib.request.Request(
            f"{self.url}/{self.id}/input",
            data=json.dumps({"Bytes": list(text.encode())}).encode(),
            headers={"content-type": "application/json"},
        )
        with self.opener.open(request, timeout=WAIT) as response:
            assert response.status == 204, response.status

    def end(self):
        request = urllib.request.Request(f"{self.url}/{self.id}", method="DELETE")
        with self.opener.open(request, timeout=WAIT) as response:
            assert response.status == 204, response.status

    def until(self, done, description):
        """Collect frames until `done(frame)` is true; frames of output update `text` first."""
        deadline = time.monotonic() + WAIT
        while time.monotonic() < deadline:
            try:
                frame = self.frames.get(timeout=0.2)
            except queue.Empty:
                continue
            if "live_from" in frame:
                assert self.live_from is None and not frame.get("data"), frame
                self.live_from = frame["live_from"]
            if "offset" in frame:
                assert self.live_from is not None, f"output before the frame that says where history ends: {frame}"
                data = base64.b64decode(frame.get("data", ""))
                if frame.get("reset"):
                    self.resets += 1
                    self.text = ""
                else:
                    assert frame["offset"] == self.next, (frame["offset"], self.next)
                self.text += data.decode(errors="replace")
                self.next = frame["offset"] + len(data)
            if done(frame):
                return frame
        raise AssertionError(f"timed out waiting for {description}: {self.text[-400:]!r}")

    def until_text(self, pattern, description):
        self.until(lambda frame: re.search(pattern, self.text), description)
        return re.search(pattern, self.text)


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
        # `mj new` answers once the session is registered; the terminal needs
        # its worker, which is up when the session is running.
        deadline = time.monotonic() + WAIT
        while json.loads(cli("sessions", "--session", session, "--json"))["state"] != "running":
            assert time.monotonic() < deadline, "the session did not start"
            time.sleep(0.2)
        with opener.open(f"{base}/api/v1/sessions/{session}/working-context", timeout=WAIT) as response:
            cwd = json.load(response)["cwd"].rstrip("/")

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
        first.send('echo "at=$PWD size=$(stty size) pid=$$"\n')
        started = first.until_text(r"at=(\S+) size=30 100 pid=(\d+)", "the shell's first answer")
        assert started.group(1) == cwd, (started.group(1), cwd)
        shell = int(started.group(2))

        # A second attachment: the same shell, and what it printed before.
        second = Terminal(opener, base, session, 80, 24)
        assert second.id == first.id, (second.id, first.id)
        second.until_text(rf"pid={shell}\b", "the replay to a second viewer")
        # What the second viewer was sent first is history, and it is told so.
        # (The first viewer may not have read the shell's newest prompt yet.)
        assert second.live_from >= first.next > 0 and first.live_from == 0, (second.live_from, first.next, first.live_from)

        # The daemon restarts. Both attachments are cut; the shell is not.
        first.send("export KEPT=across-the-restart\n")
        first.until_text(r"KEPT=across-the-restart", "the export's echo")
        cli("daemon", "restart")
        assert "cut" in first.until(lambda frame: "cut" in frame, "the restart to cut the stream")
        assert reliability_lab.process_is_running(shell), f"shell {shell} died with the daemon"
        # While nobody is attached, the shell keeps printing.
        status = cli("daemon", "status")
        base = re.search(r"web viewer (http://[^/;\s]+)", status).group(1)
        code = re.search(r"viewer code (\d+)", status).group(1)
        with opener.open(urllib.request.Request(f"{base}/auth/session", data=json.dumps({"code": code}).encode(),
                                                headers={"content-type": "application/json"}), timeout=WAIT) as response:
            assert response.status == 204, response.status
        resumed = Terminal(opener, base, session, 100, 30, terminal=first.id, after=first.next)
        assert resumed.id == first.id, (resumed.id, first.id)
        resumed.send('echo "again pid=$$ kept=$KEPT"\n')
        resumed.until_text(rf"again pid={shell} kept=across-the-restart", "the same shell after the restart")
        assert resumed.resets == 0 and "at=" not in resumed.text, resumed.text
        assert resumed.live_from >= first.next, (resumed.live_from, first.next)

        resumed.send("exit 3\n")
        exited = resumed.until(lambda frame: "exited" in frame or "gone" in frame or "cut" in frame, "the shell's exit")
        assert exited.get("exited") == 3, exited

        # The next attachment starts a new shell, and ending it ends its process.
        third = Terminal(opener, base, session, 80, 24)
        assert third.id != first.id
        third.send('echo "pid=$$"\n')
        doomed = int(third.until_text(r"pid=(\d+)", "the new shell's pid").group(1))
        third.end()
        ended = third.until(lambda frame: "exited" in frame or "gone" in frame or "cut" in frame, "the ended shell's last frame")
        assert "cut" not in ended, ended
        deadline = time.monotonic() + WAIT
        while reliability_lab.process_is_running(doomed) and time.monotonic() < deadline:
            time.sleep(0.05)
        assert not reliability_lab.process_is_running(doomed), f"shell {doomed} outlived its end"
        print(json.dumps({"session": session, "cwd": cwd, "artifacts": str(lab.root)}))
    finally:
        if environment is not None and (lab.data / "daemon.json").exists():
            subprocess.run([str(args.mj.resolve()), "daemon", "stop"], env=environment, capture_output=True, timeout=WAIT)
        if (lab.data / "daemon.log").exists():
            (lab.root / "daemon.log").write_bytes((lab.data / "daemon.log").read_bytes())
        lab.cleanup_owned()


if __name__ == "__main__":
    main()
