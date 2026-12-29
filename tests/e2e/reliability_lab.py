#!/usr/bin/env python3
"""Replayable, isolated Hel runtime reliability scenarios."""

from __future__ import annotations

import argparse
import base64
import contextlib
import http.cookiejar
import json
import os
import pathlib
import pty
import random
import re
import select
import shutil
import signal
import socket
import ssl
import sqlite3
import struct
import subprocess
import sys
import termios
import tempfile
import threading
import time
import unicodedata
import urllib.error
import urllib.parse
import urllib.request

from podman_cleanup import remove_isolated_podman_overlay


# Waits are tuned for an idle host. On a loaded one a daemon or a session can
# take several times longer to come up, so MJ_E2E_TIMEOUT_SCALE multiplies the
# lab's and the tmux harness's waits of 20 seconds or less. The 150-second
# review waits are long enough already. The default, 1, changes nothing.
TIMEOUT_SCALE = float(os.environ.get("MJ_E2E_TIMEOUT_SCALE", "1"))
TIMEOUT = 20.0 * TIMEOUT_SCALE
INTERNED_VIEWER_FIELDS = (
    "available_commands",
    "capabilities",
    "config_options",
    "compatible_resume_targets",
    "incompatible_resume_targets",
)
# Every coding agent Mjolnir can detect on a machine: the command it looks for
# and the prefixes of the variables that name the agent's home, account or key.
# A daemon that detects one adds a profile for it and starts it to read its
# models, so a lab hides them all. `CLIBinaryName`, `HomeEnv` and
# `APIKeyVariable` in go/internal/core/config_harness.go are the source.
HOST_AGENTS = {
    "agy": ("AGY", "ANTIGRAVITY", "GEMINI", "GOOGLE_API_KEY"),
    "claude": ("CLAUDE",),
    "codex": ("CODEX_",),
    "copilot": ("COPILOT_",),
    "dsh": ("DSH_", "DEEPSEEK_"),
    "grok": ("GROK_",),
    "kimi": ("KIMI_",),
    "mcode": ("MINIMAX_",),
    "muse": ("MUSE_",),
    "opencode": ("OPENCODE_",),
    "vibe-acp": ("VIBE_", "MISTRAL_"),
}
HOST_AGENT_VARIABLES = tuple(prefix for prefixes in HOST_AGENTS.values() for prefix in prefixes)
# The worker validates a seeded managed Codex install by the install id in the
# compiler's pin, so the fixture derives it from that same source instead of
# repeating the version. A repeated literal silently stops matching when the
# pin moves, and the worker then tries to install a harness the fixture never
# provided.
_HARNESS_PINS = (
    pathlib.Path(__file__).resolve().parents[2] / "go/internal/core/harness_runtime.go"
).read_text()
MANAGED_CODEX_INSTALL_ID = re.search(
    r'InstallID: "(brokkai-codex-acp-[^"]+)"', _HARNESS_PINS
).group(1)
CODEX_ACP_VERSION = MANAGED_CODEX_INSTALL_ID.split("-acp-")[1].split("_")[0]


def process_is_running(pid: int) -> bool:
    """Whether a process is still running, not merely present in the process table.

    Linux shows the thread-group leader's state for the whole process. A
    leader that has exited reads `Z` while the process's other threads still
    run, so the process has exited only once the leader is its last thread.
    This reads /proc/<pid>/status, whose name field is escaped, rather than
    stat, whose command name can hold spaces, parentheses and newlines.
    """
    try:
        status = pathlib.Path(f"/proc/{pid}/status").read_text()
    except (FileNotFoundError, ProcessLookupError):
        if pathlib.Path("/proc").is_dir():
            return False
        try:
            os.kill(pid, 0)
        except ProcessLookupError:
            return False
        except PermissionError:
            return True
        return True
    except OSError:
        return True
    state, threads = "X", 0
    for line in status.splitlines():
        if line.startswith("State:"):
            state = line.split()[1]
        elif line.startswith("Threads:"):
            threads = int(line.split()[1])
    return not (state == "X" or state == "Z" and threads <= 1)


def process_records():
    """Yield process identity and its set of environment entries, never logging their values."""
    proc = pathlib.Path("/proc")
    if proc.is_dir():
        for entry in proc.iterdir():
            if not entry.name.isdigit():
                continue
            try:
                command = (entry / "cmdline").read_bytes().decode("utf-8", "replace").replace("\0", " ").strip()
            except OSError:
                continue
            # A nondumpable process hides its executable and environment but
            # not its command line, which can still prove ownership.
            try:
                executable = os.readlink(entry / "exe")
            except OSError:
                executable = ""
            try:
                environment = set((entry / "environ").read_bytes().decode("utf-8", "replace").split("\0"))
            except OSError:
                environment = set()
            yield int(entry.name), executable, command, environment
        return
    def table(field: str) -> dict[int, str]:
        output = subprocess.run(["ps", "-axo", f"pid=,{field}="], capture_output=True, text=True, check=True).stdout
        rows = {}
        for line in output.splitlines():
            fields = line.strip().split(None, 1)
            if len(fields) == 2 and fields[0].isdigit():
                rows[int(fields[0])] = fields[1]
        return rows

    # `comm` is the executable as started: a path when started by path, else
    # its name; `command` is the full argument list.
    executables = table("comm")
    for pid, command in table("command").items():
        extended = subprocess.run(["ps", "eww", "-p", str(pid), "-o", "command="], capture_output=True, text=True).stdout
        # `ps eww` appends the environment to the command, separated by spaces.
        yield pid, executables.get(pid, ""), command, set(extended.split())


def render_terminal(raw: bytes, rows: int = 32, columns: int = 140) -> str:
    """Apply the small ANSI subset emitted by crossterm to a fixed screen."""
    text = raw.decode("utf-8", "replace")
    screen = [[" " for _ in range(columns)] for _ in range(rows)]
    row = 0
    column = 0
    index = 0

    def clear() -> None:
        nonlocal screen, row, column
        screen = [[" " for _ in range(columns)] for _ in range(rows)]
        row = 0
        column = 0

    while index < len(text):
        char = text[index]
        if char == "\x1b":
            if index + 1 >= len(text):
                break
            kind = text[index + 1]
            if kind == "[":
                end = index + 2
                while end < len(text) and not ("@" <= text[end] <= "~"):
                    end += 1
                if end >= len(text):
                    break
                parameters = text[index + 2 : end]
                final = text[end]
                plain = parameters.lstrip("?")
                values = [int(value) if value else 0 for value in plain.split(";")] if plain else []
                if final in ("H", "f"):
                    row = max(0, (values[0] if values and values[0] else 1) - 1)
                    column = max(0, (values[1] if len(values) > 1 and values[1] else 1) - 1)
                elif final == "A":
                    row = max(0, row - (values[0] if values and values[0] else 1))
                elif final == "B":
                    row = min(rows - 1, row + (values[0] if values and values[0] else 1))
                elif final == "C":
                    column = min(columns - 1, column + (values[0] if values and values[0] else 1))
                elif final == "D":
                    column = max(0, column - (values[0] if values and values[0] else 1))
                elif final == "G":
                    column = max(0, (values[0] if values and values[0] else 1) - 1)
                elif final == "d":
                    row = min(rows - 1, max(0, (values[0] if values and values[0] else 1) - 1))
                elif final == "X":
                    # Erase characters: blank from the cursor, which stays put.
                    count = values[0] if values and values[0] else 1
                    for position in range(column, min(columns, column + count)):
                        screen[min(row, rows - 1)][position] = " "
                elif final == "P":
                    # Delete characters: the rest of the line shifts left.
                    count = values[0] if values and values[0] else 1
                    line = screen[min(row, rows - 1)]
                    del line[column : column + count]
                    line.extend(" " * (columns - len(line)))
                elif final == "J" and (not values or values[0] in (0, 2, 3)):
                    clear()
                elif final == "K":
                    mode = values[0] if values else 0
                    start = 0 if mode in (1, 2) else column
                    stop = columns if mode in (0, 2) else min(columns, column + 1)
                    for position in range(start, stop):
                        screen[min(row, rows - 1)][position] = " "
                elif final == "h" and "1049" in parameters:
                    clear()
                index = end + 1
                continue
            if kind == "]":
                end = index + 2
                while end < len(text) and text[end] != "\x07":
                    if text[end : end + 2] == "\x1b\\":
                        end += 1
                        break
                    end += 1
                index = min(len(text), end + 1)
                continue
            if kind == "c":
                clear()
            index += 2
            continue
        if char == "\r":
            column = 0
        elif char == "\n":
            row = min(rows - 1, row + 1)
        elif char == "\b":
            column = max(0, column - 1)
        elif char >= " " and char != "\x7f":
            if row < rows and column < columns:
                screen[row][column] = char
            width = 2 if unicodedata.east_asian_width(char) in ("W", "F") else 1
            column = min(columns - 1, column + width)
        index += 1
    return "\n".join("".join(line).rstrip() for line in screen)


def replace_present(text: str, old: str, new: str, count: int = -1) -> str:
    """Replace fixture text, and fail when the text to replace is gone."""
    if old not in text:
        raise ScenarioFailure(f"the fixture no longer contains {old!r}")
    return text.replace(old, new, count)


class ScenarioFailure(RuntimeError):
    pass


def daemon_request(
    data: pathlib.Path, action: dict[str, object], request_id: int = 99, timeout: float = 5 * TIMEOUT_SCALE
) -> object:
    """Send one authenticated request to a daemon in an isolated data directory.

    `timeout` bounds connecting and each read of the reply, in seconds.
    """
    metadata = json.loads((data / "daemon.json").read_text())
    envelope = {
        "protocol_version": metadata["protocol_version"],
        "request_id": request_id,
        "token": metadata["token"],
        "action": action,
    }
    body = json.dumps(envelope, separators=(",", ":")).encode()
    host, port_text = str(metadata["address"]).rsplit(":", 1)
    with socket.create_connection((host, int(port_text)), timeout=timeout) as stream:
        stream.sendall(struct.pack(">I", len(body)) + body)

        def receive_exact(length):
            chunks = bytearray()
            while len(chunks) < length:
                chunk = stream.recv(length - len(chunks))
                if not chunk:
                    raise ScenarioFailure("daemon response frame was truncated")
                chunks.extend(chunk)
            return chunks

        assembled = bytearray()
        while True:
            length = struct.unpack(">I", receive_exact(4))[0]
            response = json.loads(receive_exact(length))
            if response.get("request_id") != request_id or response.get("protocol_version") != metadata["protocol_version"]:
                raise ScenarioFailure("daemon crossed reply fragment identities")
            result = response.get("result")
            if not isinstance(result, dict) or "Ok" not in result:
                raise ScenarioFailure(f"daemon action failed: {response!r}")
            reply = result["Ok"]
            if reply.get("reply") != "reply_chunk":
                if assembled:
                    raise ScenarioFailure("daemon interrupted a chunked reply")
                return reply
            fragment = reply["value"]
            if not fragment["bytes"]:
                raise ScenarioFailure("empty daemon reply fragment")
            encoded = fragment["bytes"]
            assembled.extend(base64.b64decode(encoded) if isinstance(encoded, str) else encoded)
            if fragment["finished"]:
                return json.loads(assembled)



def daemon_http_request(
    data: pathlib.Path,
    method: str,
    path: str,
    body: object | None = None,
    *,
    timeout: float = 5 * TIMEOUT_SCALE,
) -> tuple[int, object | None]:
    """Call the daemon loopback HTTP API published for an isolated data directory.

    `path` includes its `/api/v1` prefix. A non-success HTTP status is an
    ordinary result so callers can handle responses such as a missing record;
    connection failures propagate as OSError.
    """
    endpoint = json.loads((data / "api-endpoint.json").read_text())
    request = urllib.request.Request(
        f"http://{endpoint['address']}{path}",
        data=None if body is None else json.dumps(body).encode(),
        method=method,
        headers={
            "Authorization": "Bearer " + endpoint["token"],
            "Content-Type": "application/json",
        },
    )
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            payload = response.read()
            return response.status, json.loads(payload) if payload else None
    except urllib.error.HTTPError as error:
        payload = error.read()
        try:
            value = json.loads(payload) if payload else None
        except json.JSONDecodeError:
            value = payload.decode("utf-8", "replace")
        return error.code, value


def _require_http(status: int, value: object | None, what: str, expected: int = 200) -> object:
    if status != expected:
        raise ScenarioFailure(f"{what} failed ({status}): {value!r}")
    return value


def session_record(
    data: pathlib.Path, session_id: str, *, timeout: float = 5 * TIMEOUT_SCALE
) -> dict[str, object] | None:
    segment = urllib.parse.quote(session_id, safe="")
    status, value = daemon_http_request(
        data, "GET", f"/api/v1/sessions/{segment}/record", timeout=timeout
    )
    if status == 404:
        return None
    value = _require_http(status, value, f"session record {session_id}")
    if not isinstance(value, dict) or "record" not in value:
        raise ScenarioFailure(f"session record {session_id} carries no record: {value!r}")
    return value["record"]


def web_viewer_access(
    data: pathlib.Path, *, timeout: float = 5 * TIMEOUT_SCALE
) -> object:
    status, value = daemon_http_request(
        data, "GET", "/api/v1/terminal/web-viewer/access", timeout=timeout
    )
    return _require_http(status, value, "web viewer access")


def api_credential(data: pathlib.Path, *, timeout: float = 5 * TIMEOUT_SCALE) -> str:
    status, value = daemon_http_request(
        data, "GET", "/api/v1/terminal/api-credential", timeout=timeout
    )
    return _require_http(status, value, "API credential")


def inspect_web_listener(
    data: pathlib.Path, *, timeout: float = 5 * TIMEOUT_SCALE
) -> list[dict[str, object]]:
    status, value = daemon_http_request(
        data, "GET", "/api/v1/terminal/web-viewer/listeners", timeout=timeout
    )
    return _require_http(status, value, "web listener inspection")


def recover_web_viewer(
    data: pathlib.Path, action: object, *, timeout: float = 5 * TIMEOUT_SCALE
) -> None:
    status, value = daemon_http_request(
        data, "POST", "/api/v1/terminal/web-viewer/recover", {"action": action}, timeout=timeout
    )
    _require_http(status, value, "web viewer recovery")


def submit_session_command(
    data: pathlib.Path,
    session_id: str,
    command_id: str,
    command: object,
    *,
    timeout: float = 5 * TIMEOUT_SCALE,
) -> object:
    segment = urllib.parse.quote(session_id, safe="")
    status, value = daemon_http_request(
        data,
        "POST",
        f"/api/v1/sessions/{segment}/commands",
        {"command_id": command_id, "command": command, "inherited_draft": None},
        timeout=timeout,
    )
    return _require_http(status, value, f"session command {command_id}")


def runtime_changes(
    data: pathlib.Path,
    *,
    cursor: object | None = None,
    wait: bool = False,
    subagent_parents: list[str] | tuple[str, ...] = (),
    timeout: float = 5 * TIMEOUT_SCALE,
) -> object:
    status, value = daemon_http_request(
        data,
        "POST",
        "/api/v1/runtime/changes",
        {"cursor": cursor, "wait": wait, "subagent_parents": list(subagent_parents)},
        timeout=timeout,
    )
    return _require_http(status, value, "runtime changes")


def prepare_move_session(
    data: pathlib.Path, selection: dict[str, object], *, timeout: float = 5 * TIMEOUT_SCALE
) -> dict[str, object]:
    status, value = daemon_http_request(
        data, "POST", "/api/v1/moves/prepare", selection, timeout=timeout
    )
    value = _require_http(status, value, "move preparation")
    if not isinstance(value, dict):
        raise ScenarioFailure(f"move preparation carries no object: {value!r}")
    return value


def move_session(
    data: pathlib.Path,
    preparation: dict[str, object],
    *,
    queue: str | None = None,
    acknowledge_interruption: bool = False,
    timeout: float = 5 * TIMEOUT_SCALE,
) -> dict[str, object]:
    selection = preparation.get("selection")
    if not isinstance(selection, dict) or not isinstance(selection.get("session_id"), str):
        raise ScenarioFailure(f"move preparation has no session id: {preparation!r}")
    segment = urllib.parse.quote(selection["session_id"], safe="")
    body: dict[str, object] = {
        "preparation": preparation,
        "acknowledge_interruption": acknowledge_interruption,
    }
    if queue is not None:
        body["queue"] = queue
    status, value = daemon_http_request(
        data,
        "POST",
        f"/api/v1/sessions/{segment}/lifecycle/move",
        body,
        timeout=timeout,
    )
    value = _require_http(status, value, "move")
    if not isinstance(value, dict):
        raise ScenarioFailure(f"move carries no outcome: {value!r}")
    return value


def restart_session(
    data: pathlib.Path,
    session_id: str,
    *,
    acknowledge_container_recreation: bool = False,
    timeout: float = 5 * TIMEOUT_SCALE,
) -> None:
    segment = urllib.parse.quote(session_id, safe="")
    status, value = daemon_http_request(
        data,
        "POST",
        f"/api/v1/sessions/{segment}/lifecycle/restart",
        {"acknowledge_container_recreation": acknowledge_container_recreation},
        timeout=timeout,
    )
    _require_http(status, value, f"restart session {session_id}", expected=204)


class PtyClient:
    def __init__(self, name: str, command: list[str], env: dict[str, str], capture: pathlib.Path):
        master, slave = pty.openpty()
        os.set_blocking(master, False)
        os.set_blocking(slave, True)
        os.write(slave, b"")
        import fcntl

        # The screen reconstruction in `text` has to replay the byte stream at
        # the size the program was drawing for, so the size travels with the
        # client rather than being assumed by the renderer.
        self.rows = 32
        self.columns = 140
        fcntl.ioctl(
            slave, termios.TIOCSWINSZ, struct.pack("HHHH", self.rows, self.columns, 0, 0)
        )

        def own_terminal() -> None:
            os.setsid()
            fcntl.ioctl(slave, termios.TIOCSCTTY, 0)

        self.name = name
        self.master = master
        self.capture_path = capture
        self.capture = capture.open("wb")
        self.output = bytearray()
        self.lock = threading.Lock()
        self.process = subprocess.Popen(
            command,
            stdin=slave,
            stdout=slave,
            stderr=slave,
            env=env,
            close_fds=True,
            preexec_fn=own_terminal,
        )
        os.close(slave)
        self.reader = threading.Thread(target=self._drain, name=f"{name}-pty-reader", daemon=True)
        self.reader.start()

    def _drain(self) -> None:
        while True:
            ready, _, _ = select.select([self.master], [], [], 0.1)
            if not ready:
                if self.process.poll() is not None:
                    ready, _, _ = select.select([self.master], [], [], 0)
                    if not ready:
                        break
                continue
            try:
                chunk = os.read(self.master, 65536)
            except BlockingIOError:
                continue
            except OSError:
                break
            if not chunk:
                break
            with self.lock:
                self.output.extend(chunk)
            self.capture.write(chunk)
            self.capture.flush()

    def text(self) -> str:
        with self.lock:
            raw = bytes(self.output)
        return render_terminal(raw, self.rows, self.columns)

    def wait_for(self, marker: str, timeout: float = TIMEOUT) -> None:
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if marker in self.text():
                return
            if self.process.poll() is not None:
                raise ScenarioFailure(
                    f"{self.name} exited before displaying {marker!r}: {self.text()[-4000:]}"
                )
            time.sleep(0.05)
        raise ScenarioFailure(
            f"{self.name} did not display {marker!r}: {self.text()[-4000:]}"
        )

    def send(self, data: bytes) -> None:
        os.write(self.master, data)

    def resize(self, rows: int, columns: int) -> None:
        import fcntl

        self.rows = rows
        self.columns = columns
        fcntl.ioctl(
            self.master,
            termios.TIOCSWINSZ,
            struct.pack("HHHH", rows, columns, 0, 0),
        )

    def quit(self) -> float:
        started = time.monotonic()
        # Detach is the prefix chord: ctrl+b arms, then q quits.
        self.send(b"\x02q")
        try:
            self.process.wait(timeout=2 * TIMEOUT_SCALE)
        except subprocess.TimeoutExpired as error:
            raise ScenarioFailure(f"{self.name} did not quit within two seconds") from error
        elapsed = time.monotonic() - started
        self.reader.join(timeout=1 * TIMEOUT_SCALE)
        self.capture.close()
        with contextlib.suppress(OSError):
            os.close(self.master)
        if self.process.returncode != 0:
            raise ScenarioFailure(f"{self.name} exited with {self.process.returncode}")
        return elapsed

    def terminate(self) -> None:
        if self.process.poll() is None:
            with contextlib.suppress(ProcessLookupError):
                os.killpg(self.process.pid, signal.SIGTERM)
            try:
                self.process.wait(timeout=2 * TIMEOUT_SCALE)
            except subprocess.TimeoutExpired:
                with contextlib.suppress(ProcessLookupError):
                    os.killpg(self.process.pid, signal.SIGKILL)
                self.process.wait(timeout=2 * TIMEOUT_SCALE)
        self.reader.join(timeout=1 * TIMEOUT_SCALE)
        if not self.capture.closed:
            self.capture.close()
        with contextlib.suppress(OSError):
            os.close(self.master)


class Lab:
    """One isolated mj instance driven through a reliability scenario."""

    def __init__(self, hel: pathlib.Path, scenario: str, seed: int, *, watchdog: bool = True):
        """Prepare a lab for one scenario, seed and `hel` binary."""
        self.scenario = scenario
        self.seed = seed
        self.repo_root = pathlib.Path(__file__).resolve().parents[2]
        # `target/` may be a managed build directory that the build cache
        # evicts on its own schedule; a campaign that must keep its evidence
        # points this at a directory outside it.
        artifact_override = os.environ.get("MJ_RELIABILITY_ARTIFACTS")
        artifact_parent = (
            pathlib.Path(artifact_override).expanduser().resolve()
            if artifact_override
            else self.repo_root / "target" / "reliability-artifacts"
        )
        artifact_parent.mkdir(parents=True, exist_ok=True)
        stamp = f"{scenario}-seed-{seed}-{os.getpid()}"
        self.root = artifact_parent / stamp
        self.root.mkdir(mode=0o700)
        self.runtime_root = pathlib.Path(tempfile.mkdtemp(prefix=f"hel-r-{os.getpid()}-"))
        self.set_runtime_paths()
        for directory in [self.config, self.data, self.profile, self.project, self.hooks]:
            directory.mkdir()
        (self.profile / "auth.json").write_text(json.dumps({
            "auth_mode": "chatgpt",
            "tokens": {"access_token": "fixture-token"},
        }))
        self.hook_name: str | None = None
        self.trace_path = self.root / "trace.json"
        self.trace: dict[str, object] = {
            "format_version": 1,
            "commit": self.git_output(["rev-parse", "HEAD"]).strip(),
            "scenario": scenario,
            "seed": seed,
            "started_at": self.timestamp(),
            "finished_at": None,
            "actions": [],
            "process_events": [],
            "revisions": {"web": [], "tui-1": [], "tui-2": []},
            "outcome": "running",
            "artifacts": {
                "trace": "trace.json",
                "integrity": "integrity.txt",
                "tui_1": "tui-1.capture",
                "tui_2": "tui-2.capture",
                "browser_transcript": "browser-transcript.json",
                "controller_log": "controller.log",
                "daemon_log": "daemon.log",
                "process_tree": "process-tree.txt",
            },
        }
        self.clients: list[PtyClient] = []
        self.daemon_pid: int | None = None
        self.web_incarnation: str | None = None
        self.titled_sessions: dict[str, str] = {}
        self.cookie_jar = http.cookiejar.CookieJar()
        self.http = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(self.cookie_jar))
        self.base_url = ""
        self.write_trace()
        self.select_binary(hel)
        if watchdog:
            self.arm_watchdog()

    def select_binary(self, path: pathlib.Path) -> None:
        """Keep the watchdog's process matching in sync with the driver."""
        self.hel = path.resolve()
        saved = self.root / "lab.json"
        temporary = saved.with_suffix(".json.new")
        temporary.write_text(
            json.dumps({"hel": str(self.hel), "runtime_root": str(self.runtime_root)}, indent=2) + "\n"
        )
        temporary.replace(saved)

    @classmethod
    def reopen(cls, root: pathlib.Path) -> Lab:
        """The lab whose artifacts are at `root`, as another process left it.

        Nothing is created: this is for cleaning up a lab that a different
        process prepared, such as a manual Luna lab or a driver that died.
        """
        saved = json.loads((root / "lab.json").read_text())
        lab = cls.__new__(cls)
        lab.hel = pathlib.Path(saved["hel"])
        lab.repo_root = pathlib.Path(__file__).resolve().parents[2]
        lab.root = root
        lab.runtime_root = pathlib.Path(saved["runtime_root"])
        lab.set_runtime_paths()
        lab.hook_name = None
        lab.trace_path = root / "trace.json"
        lab.trace = json.loads(lab.trace_path.read_text())
        lab.clients = []
        lab.daemon_pid = None
        return lab

    def set_runtime_paths(self) -> None:
        self.config = self.runtime_root / "config"
        self.data = self.runtime_root / "data"
        self.profile = self.runtime_root / "profile"
        self.project = self.runtime_root / "project"
        self.hooks = self.runtime_root / "hooks"

    def arm_watchdog(self) -> None:
        """Clean up this lab if the driver exits without doing it.

        Daemons and workers detach by design, so they outlive a driver that a
        timeout, a closed terminal, or SIGKILL stops before its own cleanup
        runs. The watchdog holds the read end of a pipe whose only writer is
        this process, so it reads EOF when this process exits for any reason.
        It starts its own session and detaches like the processes it guards,
        so signalling the driver's process group or tree does not reach it.
        Its command line names the artifact root, never the runtime root, so
        it is not one of the lab's owned processes.
        """
        read_end, self.watchdog_pipe = os.pipe()
        with open(self.root / "watchdog.log", "ab") as log:
            launcher = subprocess.Popen(
                [sys.executable, "-c", WATCHDOG, str(pathlib.Path(__file__).resolve().parent), str(self.root)],
                stdin=read_end,
                stdout=log,
                stderr=log,
                start_new_session=True,
            )
        os.close(read_end)
        launcher.wait()

    @staticmethod
    def timestamp() -> str:
        return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())

    def git_output(self, args: list[str], cwd: pathlib.Path | None = None) -> str:
        result = subprocess.run(
            ["git", *args],
            cwd=cwd or self.repo_root,
            check=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        return result.stdout

    def record_action(self, action: str, **details: object) -> None:
        actions = self.trace["actions"]
        assert isinstance(actions, list)
        actions.append({"at": self.timestamp(), "action": action, **details})
        self.write_trace()

    def record_process(self, event: str, name: str, pid: int) -> None:
        events = self.trace["process_events"]
        assert isinstance(events, list)
        events.append({"at": self.timestamp(), "event": event, "name": name, "pid": pid})
        self.write_trace()

    def write_trace(self) -> None:
        temporary = self.trace_path.with_suffix(".json.new")
        temporary.write_text(json.dumps(self.trace, indent=2, sort_keys=True) + "\n")
        temporary.replace(self.trace_path)

    def environment(self) -> dict[str, str]:
        env = os.environ.copy()
        # A shell inside a Mjolnir or Claude Code session carries that
        # session's profile home and instance. A lab daemon that inherits them
        # detects the real profile, offers it for new sessions and reads its
        # quota. Keep only the worker binary, which callers pass on purpose.
        for key in list(env):
            if key.startswith(("MJ_", *HOST_AGENT_VARIABLES)) and key != "MJ_WORKER_BINARY":
                del env[key]
        # An agent installed on this machine would be detected through PATH.
        # Commands that fail, found first, report every agent as missing.
        missing_agents = self.runtime_root / "missing-agents"
        if not missing_agents.exists():
            missing_agents.mkdir(parents=True)
            for name in HOST_AGENTS:
                command = missing_agents / name
                command.write_text("#!/bin/sh\nexit 127\n")
                command.chmod(0o700)
        env["PATH"] = f"{missing_agents}{os.pathsep}{env['PATH']}"
        # The viewer asks for a commit author when the daemon's Git has none.
        # The lab gives its daemon one, apart from the host's own config.
        git_config = self.runtime_root / "gitconfig"
        if not git_config.exists():
            git_config.parent.mkdir(parents=True, exist_ok=True)
            git_config.write_text("[user]\n\tname = Reliability Lab\n\temail = lab@example.invalid\n")
        isolated_home = self.runtime_root / "home"
        isolated_home.mkdir(exist_ok=True)
        env.update(
            {
                "HOME": str(isolated_home),
                "XDG_CONFIG_HOME": str(isolated_home / ".config"),
                "XDG_DATA_HOME": str(isolated_home / ".local" / "share"),
                "GIT_CONFIG_GLOBAL": str(git_config),
                "MJ_CONFIG_DIR": str(self.config),
                "MJ_DATA_DIR": str(self.data),
                # Local-bare workers use the managed harness policy. Keep its
                # cache inside this lab so the deterministic fake ACP can be
                # seeded there without downloading or launching a real Node
                # adapter.
                "XDG_CACHE_HOME": str(self.runtime_root / "cache"),
                "MJ_CHAOS_ISOLATED": "1",
                "RUST_LOG": "hel=debug,mj=debug,mj_controller=debug,mj_daemon=debug,mj_server=debug",
            }
        )
        env.pop("MJ_DAEMON_EXIT_WHEN_IDLE", None)
        if self.hook_name is not None:
            env["MJ_TEST_HOOK"] = self.hook_name
            env["MJ_TEST_HOOK_DIR"] = str(self.hooks)
        return env

    @staticmethod
    def free_port() -> int:
        with socket.socket() as listener:
            listener.bind(("127.0.0.1", 0))
            return int(listener.getsockname()[1])

    def prepare(
        self,
        *,
        phone_tls: bool = False,
        phone_port: int = 0,
        fake_acp_delay_ms: int = 0,
        fake_acp_prompt_delay_ms: int | None = None,
        fake_acp_swallow_prompt: int = 0,
        fake_acp_swallow_banner: bool = False,
        fake_acp_steering: bool = False,
    ) -> int:
        if fake_acp_prompt_delay_ms is None:
            fake_acp_prompt_delay_ms = fake_acp_delay_ms
        # This fixture is a machine that has run a daemon, which is what keeps
        # the first-launch placement question from waiting in the terminal.
        (self.data / "mj.sqlite3").touch()
        self.git_output(["init", "--initial-branch=main"], self.project)
        self.git_output(["config", "user.name", "Hel Reliability"], self.project)
        self.git_output(["config", "user.email", "reliability@invalid"], self.project)
        (self.project / "README.md").write_text("isolated Hel reliability repository\n")
        self.git_output(["add", "README.md"], self.project)
        self.git_output(["commit", "-m", "initial fixture"], self.project)

        bridge = self.runtime_root / "fake_acp.py"
        fixture_bin = self.runtime_root / "bin"
        fixture_bin.mkdir()
        (fixture_bin / "python3").symlink_to(sys.executable)
        (fixture_bin / "sh").symlink_to("/bin/sh")
        # The Python harness needs no Node installation. Answer the runtime's
        # version probe so each isolated cache can stay free of real downloads.
        for name in ["node", "npm", "npx"]:
            tool = fixture_bin / name
            version = 'if [ "$1" = --version ]; then echo v24.0.0; fi\n' if name == "node" else ""
            tool.write_text(f"#!/bin/sh\n{version}exit 0\n")
            tool.chmod(0o700)
        bridge_script = """#!/usr/bin/env python3
import json
import os
import select
import sys
import time

session_id = "reliability-native"
prompts = 0

if sys.argv[1:] == ["--version"]:
    print("@@CODEX_ACP_VERSION@@")
    raise SystemExit(0)

log_path = os.environ["MJ_FAKE_ACP_LOG"]

def send(payload):
    sys.stdout.write(json.dumps(payload, separators=(",", ":")) + "\\n")
    sys.stdout.flush()

def report_execution(status, goal_cleared=False):
    # The pinned adapter reports its execution state, and on a new or loaded
    # session that no goal is set. Without both the worker cannot call a Codex
    # session's goal state synchronized and defers every recovery checkpoint.
    meta = {"execution": {"version": 1, "status": status}}
    if goal_cleared:
        meta["jetbrains"] = {"air": {"goal": None}}
    send({
        "jsonrpc": "2.0",
        "method": "session/update",
        "params": {
            "sessionId": session_id,
            "update": {"sessionUpdate": "session_info_update", "_meta": meta},
        },
    })

def log(payload):
    with open(log_path, "a", encoding="utf-8") as output:
        output.write(json.dumps(payload, sort_keys=True) + "\\n")

def delay():
    delay_ms = int(os.environ.get("MJ_FAKE_ACP_DELAY_MS", "0"))
    if delay_ms > 0:
        time.sleep(delay_ms / 1000)

def wait_for_prompt_cancel():
    delay_ms = int(os.environ.get("MJ_FAKE_ACP_PROMPT_DELAY_MS", "0"))
    if delay_ms <= 0:
        return False
    ready, _, _ = select.select([sys.stdin], [], [], delay_ms / 1000)
    if not ready:
        return False
    cancellation = json.loads(sys.stdin.readline())
    log(cancellation)
    if cancellation.get("method") != "session/cancel":
        raise RuntimeError("expected session/cancel while prompt was delayed")
    return True

def update(value):
    send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": session_id, "update": value}})

def say(text):
    update({"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": text}})

def wait_response(request_id=None, timeout=None):
    deadline = time.monotonic() + timeout if timeout is not None else None
    while True:
        remaining = max(0, deadline - time.monotonic()) if deadline is not None else None
        ready, _, _ = select.select([sys.stdin], [], [], remaining)
        if not ready:
            return None
        line = sys.stdin.readline()
        if not line:
            return None
        incoming = json.loads(line)
        log(incoming)
        if incoming.get("method") == "session/cancel":
            return "cancelled"
        if incoming.get("method") == "_session/steering":
            if os.environ.get("MJ_FAKE_ACP_STEERING"):
                send({"jsonrpc": "2.0", "id": incoming.get("id"), "error": {
                    "code": -32603,
                    "message": "fake harness lost the steering response",
                }})
            else:
                send({"jsonrpc": "2.0", "id": incoming.get("id"), "result": {}})
            continue
        if request_id is not None and incoming.get("id") == request_id:
            return incoming.get("result", {})
        if incoming.get("id") is not None:
            send({"jsonrpc": "2.0", "id": incoming["id"], "result": {}})

def wait_for_steer_or_cancel(timeout):
    # Hold a prompt open until the worker steers it or cancels it. A steering
    # request is answered with an internal error so the worker records an
    # unconfirmed delivery; the scenario then exercises recovery.
    deadline = time.monotonic() + timeout
    while True:
        remaining = max(0, deadline - time.monotonic())
        ready, _, _ = select.select([sys.stdin], [], [], remaining)
        if not ready:
            return "timeout"
        line = sys.stdin.readline()
        if not line:
            return "closed"
        incoming = json.loads(line)
        log(incoming)
        if incoming.get("method") == "session/cancel":
            return "cancelled"
        if incoming.get("method") == "_session/steering":
            send({"jsonrpc": "2.0", "id": incoming.get("id"), "error": {
                "code": -32603,
                "message": "fake harness lost the steering response",
            }})
            return "steered"
        if incoming.get("id") is not None:
            send({"jsonrpc": "2.0", "id": incoming["id"], "result": {}})

def ask_live(form):
    if form:
        method = "elicitation/create"
        params = {"sessionId": session_id, "mode": "form", "message": "Live form: choose the options.", "requestedSchema": {
            "type": "object", "required": ["a_label"], "properties": {
                "a_label": {"type": "string", "title": "Label"},
                "b_enabled": {"type": "boolean", "title": "Enabled", "default": False},
                "c_choice": {"type": "string", "title": "Choice", "oneOf": [{"const": "first", "title": "First"}, {"const": "second", "title": "Second"}]},
                "d_several": {"type": "array", "title": "Several", "items": {"type": "string", "enum": ["Alpha", "Beta", "Gamma"]}},
            }}}
    else:
        method = "session/request_permission"
        params = {"sessionId": session_id, "toolCall": {"toolCallId": "live-permission", "kind": "execute", "status": "pending", "title": "Run live command?", "rawInput": {"command": "echo approved"}}, "options": [{"optionId": "allow", "name": "Allow once", "kind": "allow_once"}, {"optionId": "reject", "name": "Reject once", "kind": "reject_once"}]}
    request_id = "live-question"
    report_execution("waiting")
    send({"jsonrpc": "2.0", "id": request_id, "method": method, "params": params})
    answer = wait_response(request_id)
    report_execution("running")
    if answer is None or answer == "cancelled":
        return {"stopReason": "cancelled"}
    say(("elicitation response: " if form else "permission response: ") + json.dumps(answer))
    return {"stopReason": "end_turn"}

for line in sys.stdin:
    message = json.loads(line)
    log(message)
    method = message.get("method")
    ident = message.get("id")
    if method == "initialize":
        # The pinned adapter advertises goal control; the worker refuses to
        # resume a Codex session whose adapter cannot pause a goal.
        meta = {
            "jetbrains": {"air": {"goal": {
                "version": 1,
                "controlMethod": "_session/goal",
                "actions": ["resume", "pause", "clear"],
                "resumePolicies": ["pause", "preserve"],
            }}},
        }
        if os.environ.get("MJ_FAKE_ACP_STEERING"):
            meta["steering"] = {"supported": True}
        result = {"protocolVersion": 1, "_meta": meta}
    elif method in ("session/new", "session/load"):
        delay()
        rollout_dir = os.path.join(os.environ["CODEX_HOME"], "sessions", "2026", "08", "30")
        os.makedirs(rollout_dir, exist_ok=True)
        rollout = os.path.join(rollout_dir, "rollout-" + session_id + ".jsonl")
        with open(rollout, "a", encoding="utf-8") as output:
            output.write(json.dumps({
                "type": "session_meta",
                "payload": {"session_id": session_id},
            }, separators=(",", ":")) + "\\n")
        result = {
            "sessionId": session_id,
            "modes": {
                "currentModeId": "agent",
                "availableModes": [
                    {"id": "default", "name": "Default"},
                    {"id": "agent", "name": "Agent"},
                    {"id": "agent-full-access", "name": "Full access"},
                ],
            },
        }
    elif method == "session/set_mode":
        result = {}
    elif method == "session/prompt":
        prompts += 1
        blocks = message.get("params", {}).get("prompt", [])
        text = " ".join(block.get("text", "") for block in blocks if block.get("type") == "text")
        memory_end = "</mj-project-memory>"
        if memory_end in text:
            text = text.rsplit(memory_end, 1)[1].strip()
        report_execution("running")
        # Swallow this prompt: accept it, report a successful turn, and do
        # nothing it asked for. The banner variant is the shape issue #970
        # reported, where a bridge streams its own compaction progress into
        # the swallowed prompt's turn.
        if prompts == int(os.environ.get("MJ_FAKE_ACP_SWALLOW_PROMPT", "0")):
            if os.environ.get("MJ_FAKE_ACP_SWALLOW_BANNER"):
                for banner in ("Compacting...", "Compacting completed."):
                    send({
                        "jsonrpc": "2.0",
                        "method": "session/update",
                        "params": {
                            "sessionId": session_id,
                            "update": {
                                "sessionUpdate": "agent_message_chunk",
                                "content": {"type": "text", "text": banner},
                            },
                        },
                    })
            report_execution("idle")
            send({"jsonrpc": "2.0", "id": ident, "result": {"stopReason": "end_turn"}})
            continue
        if "uncertain steer" in text:
            # The prompt already reported that it is running, above. Scripts
            # that extend this fixture insert their code after that one report.
            say("waiting for steering")
            outcome = wait_for_steer_or_cancel(60.0)
            say("steering outcome: " + outcome)
            report_execution("idle")
            send({"jsonrpc": "2.0", "id": ident, "result": {
                "stopReason": "cancelled" if outcome == "cancelled" else "end_turn",
            }})
            continue
        if text in ("live tool call", "live slow turn", "live elicitation", "live permission"):
            if text == "live tool call":
                update({"sessionUpdate": "tool_call", "toolCallId": "live-tool", "title": "Live tool call", "kind": "execute", "status": "in_progress", "rawInput": {"command": "echo live input"}})
                update({"sessionUpdate": "tool_call_update", "toolCallId": "live-tool", "status": "completed", "content": [{"type": "content", "content": {"type": "text", "text": "live tool output"}}]})
                say("tool call finished")
                result = {"stopReason": "end_turn"}
            elif text == "live slow turn":
                say("working on slow turn...")
                cancelled = wait_response(timeout=20.0) == "cancelled"
                if not cancelled:
                    say("slow turn finished")
                result = {"stopReason": "cancelled" if cancelled else "end_turn"}
            else:
                result = ask_live(text == "live elicitation")
            report_execution("idle")
            send({"jsonrpc": "2.0", "id": ident, "result": result})
            continue
        send({
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {
                "sessionId": session_id,
                "update": {
                    "sessionUpdate": "agent_thought_chunk",
                    "content": {"type": "text", "text": "checking deterministic fixture"},
                },
            },
        })
        if wait_for_prompt_cancel():
            result = {"stopReason": "cancelled"}
        else:
            send({
                "jsonrpc": "2.0",
                "method": "session/update",
                "params": {
                    "sessionId": session_id,
                    "update": {
                        "sessionUpdate": "agent_message_chunk",
                        "content": {"type": "text", "text": "reliability reply: " + text},
                    },
                },
            })
            result = {"stopReason": "end_turn"}
    elif ident is None:
        continue
    else:
        result = {}
    if method == "session/prompt":
        report_execution("idle")
    send({"jsonrpc": "2.0", "id": ident, "result": result})
    if method in ("session/new", "session/load"):
        report_execution("idle", goal_cleared=True)
"""
        bridge.write_text(
            bridge_script.replace(
                "@@CODEX_ACP_VERSION@@", f"@brokkai/codex-acp {CODEX_ACP_VERSION}"
            )
        )
        bridge.chmod(0o700)
        # The local bare runtime now resolves the exact managed Codex harness
        # before startup, so PATH alone cannot replace its bridge. Seed the
        # worker's isolated managed cache with the same manifest/entrypoint
        # shape the worker validates, while retaining this Python fake and no
        # network or real-provider dependency.
        managed_install = (
            self.runtime_root
            / "cache"
            / "mjolnir"
            / "harnesses"
            / "codex"
            / MANAGED_CODEX_INSTALL_ID
        )
        managed_entrypoint = managed_install / "node_modules/.bin/codex-acp"
        managed_entrypoint.parent.mkdir(parents=True)
        managed_entrypoint.symlink_to(bridge)
        managed_codex = managed_install / "node_modules/.bin/codex"
        managed_codex.write_text("#!/bin/sh\n# deterministic reliability fixture\nexit 0\n")
        managed_codex.chmod(0o700)
        (managed_install / "mj-harness.json").write_text(
            json.dumps(
                {
                    "schema": 1,
                    "harness": "codex",
                    "install_id": MANAGED_CODEX_INSTALL_ID,
                }
            )
            + "\n"
        )
        # Keep the ambient shim too: it remains useful for any setup/probe
        # command that runs before the worker takes the managed entrypoint.
        (fixture_bin / "codex-acp").symlink_to(bridge)
        # A quota check runs the profile's own `codex` when there is one.
        # Without it each check first prepares the managed Node.js, and the
        # daemon does not wait for a running check when it stops, so the check's
        # `npm --version` could outlive the daemon.
        (fixture_bin / "codex").symlink_to(managed_codex)
        # Let the viewer own allocation. Probing a free port and closing the
        # socket leaves a race with the daemon's other ephemeral sockets.
        port = phone_port
        tls_config = ""
        if phone_tls:
            certificate = self.runtime_root / "viewer-cert.pem"
            private_key = self.runtime_root / "viewer-key.pem"
            result = subprocess.run(
                [
                    "openssl",
                    "req",
                    "-x509",
                    "-newkey",
                    "rsa:2048",
                    "-nodes",
                    "-keyout",
                    str(private_key),
                    "-out",
                    str(certificate),
                    "-days",
                    "1",
                    "-subj",
                    "/CN=127.0.0.1",
                    "-addext",
                    "subjectAltName=IP:127.0.0.1",
                ],
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                check=False,
            )
            if result.returncode != 0:
                raise ScenarioFailure(f"create browser TLS fixture: {result.stderr.strip()}")
            private_key.chmod(0o600)
            tls_context = ssl.create_default_context()
            tls_context.check_hostname = False
            tls_context.verify_mode = ssl.CERT_NONE
            self.http = urllib.request.build_opener(
                urllib.request.HTTPCookieProcessor(self.cookie_jar),
                urllib.request.HTTPSHandler(context=tls_context),
            )
            tls_config = (
                f"tls_cert = {json.dumps(str(certificate))}\n"
                f"tls_key = {json.dumps(str(private_key))}\n"
            )
        config = f'''version = 12

[phone]
enabled = true
bind = "127.0.0.1:{port}"
tailscale_detect = false
{tls_config}

[profiles.fake]
kind = "codex"
home = {json.dumps(str(self.profile))}
environment = {{ HOME = {json.dumps(str(self.runtime_root / "home"))}, XDG_CONFIG_HOME = {json.dumps(str(self.runtime_root / "home" / ".config"))}, XDG_DATA_HOME = {json.dumps(str(self.runtime_root / "home" / ".local" / "share"))}, MJ_FAKE_ACP_LOG = {json.dumps(str(self.runtime_root / "fake-acp.log"))}, MJ_FAKE_ACP_DELAY_MS = {json.dumps(str(fake_acp_delay_ms))}, MJ_FAKE_ACP_PROMPT_DELAY_MS = {json.dumps(str(fake_acp_prompt_delay_ms))}, MJ_FAKE_ACP_SWALLOW_PROMPT = {json.dumps(str(fake_acp_swallow_prompt))}, MJ_FAKE_ACP_SWALLOW_BANNER = {json.dumps("1" if fake_acp_swallow_banner else "")}, MJ_FAKE_ACP_STEERING = {json.dumps("1" if fake_acp_steering else "")}, PATH = {json.dumps(str(fixture_bin))}, XDG_CACHE_HOME = {json.dumps(str(self.runtime_root / "cache"))} }}

[bundles.fixture]
primary_repo = "fixture"

[[bundles.fixture.repositories]]
id = "fixture"
local = {json.dumps(str(self.project))}
destination = "fixture"

[targets.localhost]
kind = "bare"

# The standard local container targets exist whether or not the file names
# them, and by default the daemon refreshes their image on startup. On a host
# with an engine that is a real registry pull, and its notice replaces the
# dashboard's footer. The lab never runs a container, so it never pulls.
[targets.podman]
kind = "podman"
image = "ghcr.io/brokkai/mjolnir/session-base:latest"
pull_policy = "never"

[targets.docker]
kind = "docker"
image = "ghcr.io/brokkai/mjolnir/session-base:latest"
pull_policy = "never"
'''
        (self.config / "config.toml").write_text(config)
        self.record_action("prepared", port=port)
        return port

    def command(self, *args: str, timeout: float = TIMEOUT, check: bool = True) -> subprocess.CompletedProcess[str]:
        result = subprocess.run(
            [str(self.hel), *args],
            env=self.environment(),
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=timeout,
        )
        if check and result.returncode != 0:
            raise ScenarioFailure(
                f"Hel {' '.join(args)} failed ({result.returncode}): {result.stderr.strip()}"
            )
        return result

    def start_tui(self, name: str) -> PtyClient:
        client = PtyClient(
            name,
            [str(self.hel)],
            self.environment(),
            self.root / f"{name}.capture",
        )
        self.clients.append(client)
        self.record_process("started", name, client.process.pid)
        return client

    def wait_daemon_status(self, port: int) -> tuple[str, int]:
        deadline = time.monotonic() + TIMEOUT
        last = ""
        while time.monotonic() < deadline:
            try:
                status = self.daemon_request({"action": "status"})["value"]
                viewer = status["phone_status"]
            except (OSError, ValueError, ScenarioFailure) as error:
                last = str(error)
                time.sleep(0.1)
                continue
            last = str(viewer)
            if viewer.get("state") == "ready":
                url = urllib.parse.urlsplit(viewer["viewer_url"])
                if url.hostname != "127.0.0.1" or not url.port or port not in (0, url.port):
                    raise ScenarioFailure(f"viewer bound an unexpected address: {url.hostname}:{url.port}")
                self.base_url = urllib.parse.urlunsplit((url.scheme, url.netloc, "", "", ""))
                self.record_action("viewer-ready", port=url.port)
                metadata = json.loads((self.data / "daemon.json").read_text())
                self.daemon_pid = int(metadata["pid"])
                self.record_process("observed", "daemon", self.daemon_pid)
                return viewer["viewer_code"], self.daemon_pid
            if viewer.get("state") in ("error", "stopped"):
                raise ScenarioFailure(f"web viewer startup failed: {viewer}")
            time.sleep(0.1)
        raise ScenarioFailure(f"daemon/web viewer did not become ready: {last[-4000:]}")

    def daemon_request(
        self, action: dict[str, object], request_id: int = 99, timeout: float = 5 * TIMEOUT_SCALE
    ) -> object:
        return daemon_request(self.data, action, request_id, timeout)

    def terminal_request(
        self, path: str, body: object, *, timeout: float = 5 * TIMEOUT_SCALE
    ) -> object:
        status, value = daemon_http_request(self.data, "POST", path, body, timeout=timeout)
        if not 200 <= status < 300:
            raise ScenarioFailure(f"terminal request {path} failed ({status}): {value!r}")
        return value

    def session_record(
        self, session_id: str, *, timeout: float = 5 * TIMEOUT_SCALE
    ) -> dict[str, object] | None:
        return session_record(self.data, session_id, timeout=timeout)

    def web_viewer_access(self, *, timeout: float = 5 * TIMEOUT_SCALE) -> object:
        return web_viewer_access(self.data, timeout=timeout)

    def submit_session_command(
        self,
        session_id: str,
        command_id: str,
        command: object,
        *,
        timeout: float = 5 * TIMEOUT_SCALE,
    ) -> object:
        return submit_session_command(
            self.data, session_id, command_id, command, timeout=timeout
        )

    def runtime_changes(
        self,
        *,
        cursor: object | None = None,
        wait: bool = False,
        subagent_parents: list[str] | tuple[str, ...] = (),
        timeout: float = 5 * TIMEOUT_SCALE,
    ) -> object:
        return runtime_changes(
            self.data,
            cursor=cursor,
            wait=wait,
            subagent_parents=subagent_parents,
            timeout=timeout,
        )

    def prepare_move_session(
        self, selection: dict[str, object], *, timeout: float = 5 * TIMEOUT_SCALE
    ) -> dict[str, object]:
        return prepare_move_session(self.data, selection, timeout=timeout)

    def move_session(
        self,
        preparation: dict[str, object],
        *,
        queue: str | None = None,
        acknowledge_interruption: bool = False,
        timeout: float = 5 * TIMEOUT_SCALE,
    ) -> dict[str, object]:
        return move_session(
            self.data,
            preparation,
            queue=queue,
            acknowledge_interruption=acknowledge_interruption,
            timeout=timeout,
        )

    def restart_session(
        self,
        session_id: str,
        *,
        acknowledge_container_recreation: bool = False,
        timeout: float = 5 * TIMEOUT_SCALE,
    ) -> None:
        restart_session(
            self.data,
            session_id,
            acknowledge_container_recreation=acknowledge_container_recreation,
            timeout=timeout,
        )

    def request(
        self, method: str, path: str, body: object | None = None, *, timeout: float = 5 * TIMEOUT_SCALE
    ) -> tuple[int, object | None]:
        data = None if body is None else json.dumps(body).encode()
        request = urllib.request.Request(
            self.base_url + path,
            data=data,
            method=method,
            headers={"Content-Type": "application/json"},
        )
        try:
            with self.http.open(request, timeout=timeout) as response:
                payload = response.read()
                value = json.loads(payload) if payload else None
                return response.status, value
        except urllib.error.HTTPError as error:
            payload = error.read()
            try:
                value = json.loads(payload) if payload else None
            except json.JSONDecodeError:
                value = payload.decode("utf-8", "replace")
            return error.code, value

    def snapshot(self, *, endpoint="/api/v1/snapshot", timeout: float = 5 * TIMEOUT_SCALE) -> dict[str, object]:
        status, value = self.request("GET", endpoint, timeout=timeout)
        if status != 200 or not isinstance(value, dict):
            raise ScenarioFailure(f"invalid snapshot response: {status} {value!r}")
        cursor = value.get("cursor")
        interned = value.get("interned")
        sessions = value.get("sessions")
        if not isinstance(cursor, dict) or not isinstance(interned, dict) or not isinstance(sessions, list):
            raise ScenarioFailure("snapshot is missing its cursor, interned table or session rows")
        if not isinstance(cursor.get("incarnation"), str) or not isinstance(cursor.get("sequence"), int):
            raise ScenarioFailure(f"snapshot has invalid cursor: {cursor!r}")
        for row in sessions:
            if not isinstance(row, dict):
                raise ScenarioFailure(f"snapshot has invalid session row: {row!r}")
            for field in INTERNED_VIEWER_FIELDS:
                reference = row.pop(f"{field}_ref", None)
                if reference is None:
                    continue
                if field in row or not isinstance(reference, str) or reference not in interned:
                    raise ScenarioFailure(f"snapshot has invalid interned reference for {field}")
                row[field] = interned[reference]
        incarnation = cursor["incarnation"]
        sequence = cursor["sequence"]
        revision = value.get("revision")
        if not isinstance(revision, int):
            raise ScenarioFailure(f"snapshot has invalid revision: {revision!r}")
        if revision != sequence:
            raise ScenarioFailure(
                f"snapshot revision {revision} does not match cursor sequence {sequence}"
            )
        revisions = self.trace["revisions"]
        assert isinstance(revisions, dict)
        web = revisions["web"]
        assert isinstance(web, list)
        # Integer `revision` tracks `cursor.sequence`, which starts at 1 per
        # daemon incarnation; cross-restart continuity uses `cursor.incarnation`.
        same_incarnation = bool(web) and self.web_incarnation == incarnation
        if same_incarnation and revision < web[-1]:
            raise ScenarioFailure(
                f"web revision moved backwards from {web[-1]} to {revision} within incarnation {incarnation}"
            )
        if not same_incarnation or revision != web[-1]:
            self.web_incarnation = incarnation
            web.append(revision)
            self.write_trace()
        return value

    def record_client_revision(self, client: str, revision: int) -> None:
        revisions = self.trace["revisions"]
        assert isinstance(revisions, dict)
        observed = revisions[client]
        assert isinstance(observed, list)
        if observed and revision < observed[-1]:
            raise ScenarioFailure(
                f"{client} convergence revision moved backwards from {observed[-1]} to {revision}"
            )
        if not observed or observed[-1] != revision:
            observed.append(revision)
            self.write_trace()

    def wait_snapshot(self, predicate, description: str) -> dict[str, object]:
        deadline = time.monotonic() + TIMEOUT
        last: dict[str, object] = {}
        while time.monotonic() < deadline:
            last = self.snapshot()
            if predicate(last):
                return last
            time.sleep(0.1)
        raise ScenarioFailure(f"timed out waiting for {description}: {json.dumps(last)[:4000]}")

    def session(self, snapshot: dict[str, object], session_id: str) -> dict[str, object] | None:
        sessions = snapshot.get("sessions", [])
        assert isinstance(sessions, list)
        row = next((item for item in sessions if item.get("id") == session_id), None)
        if row is not None:
            return row
        # The viewer feed carries only the sessions a browser keeps live; a
        # stopped session leaves it and is read on demand from its row.
        status, value = self.request("GET", f"/api/v1/sessions/{session_id}/row")
        if status == 404:
            return None
        if status != 200 or not isinstance(value, dict) or not isinstance(value.get("row"), dict):
            raise ScenarioFailure(f"session row returned {status}: {value!r}")
        return value["row"]

    def suspend_when_quiet(self, session_id: str, *, interrupt: bool = False) -> None:
        """Suspend, waiting out work that is settling.

        Suspend refuses a session that is still busy with the documented
        "retry later" hint (the reason before it names the busy fact), so
        that transient refusal is retried; anything else, or the deadline
        passing, fails.
        """
        deadline = time.monotonic() + TIMEOUT
        while True:
            status, value = self.request(
                "POST",
                "/api/v1/actions",
                {"action": "suspend", "session_id": session_id, "discard_untracked": "None", "abort_operations": "None", "without_checkpoint": False, "interrupt": interrupt},
            )
            if status == 202:
                return
            if (
                status != 409
                or "cannot suspend:" not in repr(value)
                or "retry later" not in repr(value)
                or time.monotonic() >= deadline
            ):
                raise ScenarioFailure(f"suspend returned {status}: {value!r}")
            time.sleep(0.1)

    def session_titled(self, snapshot: dict[str, object], title: str) -> dict[str, object] | None:
        """The session with this title, in the feed or stopped and out of it.

        A row leaves the feed when its session stops, so the id is remembered
        from the feed while the session is live and its row is read after.
        """
        sessions = snapshot.get("sessions", [])
        assert isinstance(sessions, list)
        row = next((item for item in sessions if item.get("title") == title), None)
        if row is not None:
            self.titled_sessions[title] = str(row["id"])
            return row
        session_id = self.titled_sessions.get(title)
        return None if session_id is None else self.session(snapshot, session_id)

    def owned_processes(self) -> list[tuple[int, str]]:
        """This run's own Mjolnir processes, each with the command it runs.

        Inheriting the environment is not the same as being ours. A container
        engine started from the daemon's startup image pull leaves background
        helpers of its own behind — rootless Podman's pause process is one —
        and those keep the daemon's environment while belonging to the engine,
        not to this run. So ownership is decided by what a process runs: the
        binary under test with this run's environment, or something under this
        run's runtime root.

        The runtime root alone is enough for the second kind. A worker re-execs
        itself with a cleared environment, so it no longer carries this run's
        directories, yet it runs the copy staged under this run's data
        directory and is exactly the process a worker crash hook names.
        """
        owned: list[tuple[int, str]] = []
        expected = (f"MJ_CONFIG_DIR={self.config}", f"MJ_DATA_DIR={self.data}")
        runtime = f"{self.runtime_root}{os.sep}"
        for pid, executable, command, environment in process_records():
            if pid == os.getpid():
                continue
            ours = executable.startswith(runtime) or str(self.runtime_root) in command
            # macOS reports the name the process was started with (`mj`), not
            # a path; the exact environment entries below still decide.
            same_binary = executable == str(self.hel) or (
                not os.path.isabs(executable) and executable == self.hel.name
            )
            if not ours and same_binary:
                ours = all(item in environment for item in expected)
            if ours:
                owned.append((pid, f"exe={executable} cmd={command}"))
        return sorted(owned)

    def owned_pids(self) -> list[int]:
        return [pid for pid, _ in self.owned_processes()]

    def leak_report(self) -> str | None:
        """The failure sentence for processes that outlived cleanup, or None.

        The command line travels with the pid: a leak is diagnosed from the
        run's own evidence, and by the time anything else looks the process is
        gone.
        """
        owned = self.owned_processes()
        if not owned:
            return None
        listed = ", ".join(f"{pid} ({description})" for pid, description in owned)
        return f"owned processes remained after cleanup: {listed}"

    def capture_process_tree(self) -> None:
        result = subprocess.run(
            ["ps", "-eo", "pid=,ppid=,pgid=,sid=,stat=,etimes=,args="],
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
            check=False,
        )
        (self.root / "process-tree.txt").write_text(result.stdout)

    def preserve_runtime(self) -> None:
        destination = self.root / "runtime"
        if self.runtime_root.exists():
            workers = self.data / "workers"

            # Sockets cannot be copied, and the worker executables staged under
            # the data directory are copies of a binary this run did not build
            # and dwarf everything else: a soak that kept one per iteration ran
            # the runner out of disk. The managed Node.js install (about 200 MB
            # an iteration) is a download of the same kind.
            managed_cache = self.runtime_root / "cache" / "mjolnir"

            def ignore_uncopied(directory: str, names: list[str]) -> list[str]:
                staged = pathlib.Path(directory).is_relative_to(workers)
                in_managed_cache = pathlib.Path(directory) == managed_cache
                return [
                    name
                    for name in names
                    if pathlib.Path(directory, name).is_socket()
                    or (staged and name == "hel")
                    or (in_managed_cache and name == "node")
                ]

            # A worker that is still shutting down removes its own directory,
            # so a file can vanish mid-copy. Keep what was copied and record
            # the rest instead of replacing the run's real outcome. Symlinks
            # stay links, so the fixture's interpreter is not copied either.
            try:
                shutil.copytree(
                    self.runtime_root,
                    destination,
                    symlinks=True,
                    dirs_exist_ok=True,
                    ignore=ignore_uncopied,
                )
            except shutil.Error as error:
                (self.root / "runtime-copy-errors.txt").write_text(
                    "".join(f"{source}: {reason}\n" for source, _, reason in error.args[0])
                )
        daemon_log = self.data / "daemon.log"
        if daemon_log.exists():
            shutil.copy2(daemon_log, self.root / "daemon.log")
        logs = self.data / "logs"
        if logs.is_dir():
            for candidate in logs.glob("*.log"):
                with contextlib.suppress(OSError, UnicodeError):
                    if 'command="daemon-run"' in candidate.read_text():
                        shutil.copy2(candidate, self.root / "controller.log")
                        break

    def remove_runtime(self) -> None:
        if not self.runtime_root.exists():
            return
        try:
            # Stop first, remove second: a process that outlived cleanup may
            # still use these files, Podman layers included. Keep them, since
            # they help explain the leak, and fail the run on it.
            if leaks := self.leak_report():
                raise ScenarioFailure(f"kept {self.runtime_root}: {leaks}")
            store = self.runtime_root / "home" / ".local" / "share" / "containers" / "storage"
            if store.exists():
                # The lab shares the host user's Podman runtime directory, so
                # its pause process is the user's and stays.
                remove_isolated_podman_overlay(store, self.environment(), private_runtime=False)
            shutil.rmtree(self.runtime_root)
        except Exception as error:
            # A run may already have saved "passed". A failed teardown fails
            # it, recorded apart from any failure or abandonment saved first,
            # as ssh_docker_acceptance records its cleanup errors.
            if self.trace.get("outcome") not in ("failed", "abandoned"):
                self.trace["outcome"] = "failed"
            self.trace["cleanup_error"] = str(error)
            self.write_trace()
            raise

    def integrity(self) -> None:
        database = self.data / "mj.sqlite3"
        connection = sqlite3.connect(f"file:{database}?mode=ro", uri=True)
        try:
            result = connection.execute("PRAGMA integrity_check").fetchall()
            foreign_keys = connection.execute("PRAGMA foreign_key_check").fetchall()
        finally:
            connection.close()
        body = f"integrity_check={result!r}\nforeign_key_check={foreign_keys!r}\n"
        (self.root / "integrity.txt").write_text(body)
        if result != [("ok",)] or foreign_keys:
            raise ScenarioFailure(f"SQLite integrity failed: {body}")

    def stop_daemon(self) -> None:
        if self.daemon_pid is None:
            return
        self.command("daemon", "stop", check=False)
        deadline = time.monotonic() + 5 * TIMEOUT_SCALE
        while time.monotonic() < deadline:
            if not process_is_running(self.daemon_pid):
                self.record_process("stopped", "daemon", self.daemon_pid)
                return
            time.sleep(0.05)
        raise ScenarioFailure(f"daemon {self.daemon_pid} did not stop within five seconds")

    def cleanup_owned(self) -> None:
        """Stop every process this run owns.

        One pass is not enough: a daemon or worker that is starting or
        shutting down can fork a detached process after the pass lists what to
        stop. Scan again until a scan finds nothing. Give up after `TIMEOUT` and
        leave any survivor for `leak_report` to name.
        """
        for client in self.clients:
            client.terminate()
        deadline = time.monotonic() + TIMEOUT
        while (pids := self.owned_pids()) and time.monotonic() < deadline:
            for pid in pids:
                with contextlib.suppress(ProcessLookupError, PermissionError):
                    os.kill(pid, signal.SIGTERM)
            grace = time.monotonic() + 2 * TIMEOUT_SCALE
            while pids and time.monotonic() < grace:
                pids = [pid for pid in pids if process_is_running(pid)]
                time.sleep(0.05)
            for pid in pids:
                with contextlib.suppress(ProcessLookupError, PermissionError):
                    os.kill(pid, signal.SIGKILL)

    def run_live_checkpoints(self) -> None:
        """Exercise live mirror publication and recovery with a replayable order."""
        from test_hook_chaos import start_dashboard, login_web, one_workspace, wait_session, finish, published_mirror, resume_session
        from mirror_manifest import read_mirror

        port = self.prepare()
        origin = self.runtime_root / "origin.git"
        self.git_output(["init", "--bare", "--initial-branch=main", str(origin)])
        self.git_output(["remote", "add", "origin", str(origin)], self.project)
        self.git_output(["push", "-u", "origin", "main"], self.project)
        git_port = self.free_port()
        self.git_daemon = subprocess.Popen(
            ["git", "daemon", "--reuseaddr", "--export-all", "--listen=127.0.0.1",
             f"--port={git_port}", f"--base-path={self.runtime_root}", str(self.runtime_root)],
            env=self.environment(), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        origin_url = f"git://127.0.0.1:{git_port}/origin.git"
        deadline = time.monotonic() + TIMEOUT
        while subprocess.run(["git", "ls-remote", origin_url], env=self.environment(),
                             stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode:
            if self.git_daemon.poll() is not None or time.monotonic() >= deadline:
                raise ScenarioFailure("fixture git daemon did not start")
            time.sleep(0.05)
        self.git_output(["remote", "set-url", "origin", origin_url], self.project)
        start_dashboard(self, "initial", create_workspace=True)
        login_web(self, port)
        workspace = one_workspace(self)
        title = f"live-checkpoints-{self.seed}"
        status, body = self.request("POST", "/api/v1/actions", {
            "action": "new", "workspace_id": workspace["id"], "profile_id": "fake",
            "bundle_id": "fixture", "target_id": "localhost", "title": title,
            "project_directory": str(self.project),
        })
        if status != 202:
            raise ScenarioFailure(f"new returned {status}: {body!r}")
        session_id = str(wait_session(self, title, {"running"})["id"])
        checkout = self.project / ".mj" / "clones" / session_id
        raw = self.project / "raw-sentinel"
        raw.write_text("untouched\n")
        campaign = checkout / "campaign.txt"

        def git_state() -> tuple[str, str, bytes]:
            return (self.git_output(["rev-parse", "HEAD"], checkout),
                    self.git_output(["ls-files", "--stage"], checkout),
                    campaign.read_bytes())

        def verify() -> None:
            if raw.read_text() != "untouched\n":
                raise ScenarioFailure("raw project was changed")
            actual = git_state()
            if actual != expected:
                raise ScenarioFailure(f"expected HEAD, index and file {expected!r}, got {actual!r}")
            published_mirror(self, session_id)

        def last_turn() -> dict:
            with sqlite3.connect(f"file:{self.data / 'mj.sqlite3'}?mode=ro", uri=True) as db:
                row = db.execute("SELECT last_turn_outcome_json FROM materialized_sessions WHERE session_id=?",
                                 (session_id,)).fetchone()
            return json.loads(row[0]) if row and row[0] else {}

        def wait_published(completed: int) -> None:
            # An unrelated sync may advance the generation before this turn settles.
            deadline = time.monotonic() + TIMEOUT
            while True:
                mirror = read_mirror(self.data, session_id, live=True)
                ordinal = mirror[2]["worker_fields_ordinal"] if mirror else None
                if ordinal is not None and ordinal >= completed:
                    self.record_action("checkpoint", generation=mirror[0], completed=completed, worker=ordinal)
                    return
                if time.monotonic() >= deadline:
                    raise ScenarioFailure(f"worker ordinal {ordinal} behind completed turn {completed}")
                time.sleep(0.1)

        def turn(prompt: str) -> None:
            previous = last_turn().get("command_id")
            self.submit_prompt(session_id, prompt)
            deadline = time.monotonic() + TIMEOUT
            while time.monotonic() < deadline:
                outcome = last_turn()
                if outcome and outcome["command_id"] != previous:
                    if outcome["outcome"]["kind"] != "completed":
                        raise ScenarioFailure(f"turn failed: {outcome!r}")
                    status, conversation = self.request("GET", f"/api/v1/conversations/{session_id}")
                    if status == 200 and isinstance(conversation, dict):
                        lines = [line for entry in conversation.get("entries", []) for line in entry.get("lines", [])]
                        if f"reliability reply: {prompt}" in lines:
                            wait_published(outcome["completed_ordinal"])
                            return
                time.sleep(0.1)
            raise ScenarioFailure(f"turn did not complete: {prompt}")

        def stage_and_edit(marker: str) -> None:
            campaign.write_text(f"index {marker}\n")
            self.git_output(["add", "campaign.txt"], checkout)
            campaign.write_text(f"dirty {marker}\n")

        stage_and_edit("initial")
        expected = git_state()
        operations = ["turn", "commit", "suspend", "restart", "turn", "suspend"]
        random.Random(self.seed).shuffle(operations)
        for index, action in enumerate(operations):
            marker = f"{self.seed} {index}"
            if action == "turn":
                turn(f"campaign {marker}")
            elif action == "commit":
                campaign.write_text(f"commit {marker}\n")
                self.git_output(["add", "campaign.txt"], checkout)
                self.git_output(["-c", "user.name=Reliability Lab", "-c", "user.email=lab@example.invalid", "commit", "-m", "campaign"], checkout)
                expected = git_state()
            elif action == "suspend":
                stage_and_edit(marker)
                expected = git_state()
                self.suspend_when_quiet(session_id)
                wait_session(self, title, {"suspended"})
                mirror = read_mirror(self.data, session_id)
                if not mirror or not mirror[3]:
                    raise ScenarioFailure("suspended without matching seal")
                if checkout.exists():
                    raise ScenarioFailure(f"suspend retained checkout {checkout}")
                resume_session(self, session_id, workspace["id"])
            else:
                self.stop_daemon()
                self.daemon_pid = None
                start_dashboard(self, f"restart-{index}", create_workspace=False)
                login_web(self, port)
                wait_session(self, title, {"running"})
            verify()
            self.record_action("campaign-step", step=action, index=index)
        worker_root = str(self.data / "workers" / session_id)
        workers = [pid for pid, description in self.owned_processes()
                   if worker_root in description and " worker run " in description]
        if len(workers) != 1:
            raise ScenarioFailure(f"expected one running worker: {workers!r}")
        os.kill(workers[0], signal.SIGKILL)
        self.record_action("kill-worker", pid=workers[0])
        self.stop_daemon()
        self.daemon_pid = None
        start_dashboard(self, "worker-restart", create_workspace=False)
        login_web(self, port)
        wait_session(self, title, {"running"})
        turn(f"worker recovery {self.seed}")
        verify()
        self.record_action("move-unavailable", reason="fixture has one local target")
        finish(self)

    def run(self) -> None:
        """Run the scenario against a freshly prepared isolated instance."""
        port = self.prepare()
        first = self.start_tui("tui-1")
        first.wait_for("Sessions")
        code, _ = self.wait_daemon_status(port)
        status, _ = self.request("POST", "/auth/session", {"code": code})
        if status != 204:
            raise ScenarioFailure(f"web login returned {status}")
        self.record_action("web-login")

        second = self.start_tui("tui-2")
        second.wait_for("Sessions")
        deadline = time.monotonic() + 5 * TIMEOUT_SCALE
        attached = 0
        while time.monotonic() < deadline:
            status_text = self.command("daemon", "status").stdout
            match = re.search(r"; ([0-9]+) attached clients?;", status_text)
            attached = int(match.group(1)) if match else 0
            if attached >= 2:
                break
            time.sleep(0.1)
        if attached < 2:
            raise ScenarioFailure(f"daemon saw only {attached} attached dashboard clients")

        snapshot = self.snapshot()
        workspaces = snapshot.get("workspaces", [])
        if not isinstance(workspaces, list) or len(workspaces) != 1:
            raise ScenarioFailure(f"expected one workspace: {workspaces!r}")
        title = f"reliability-{self.seed}"
        action = {
            "action": "new",
            "workspace_id": workspaces[0]["id"],
            "profile_id": "fake",
            "bundle_id": "fixture",
            "target_id": "localhost",
            "title": title,
            "project_directory": str(self.project),
        }
        status, _ = self.request("POST", "/api/v1/actions", action)
        if status != 202:
            raise ScenarioFailure(f"new action returned {status}")
        self.record_action("new-session", title=title)
        snapshot = self.wait_snapshot(
            lambda value: any(
                item.get("title") == title and item.get("state") == "running" and not item.get("has_error")
                for item in value.get("sessions", [])
            ),
            "running session",
        )
        session = next(item for item in snapshot["sessions"] if item["title"] == title)
        session_id = str(session["id"])
        first.wait_for(title)
        second.wait_for(title)
        revision = int(snapshot["revision"])
        self.record_client_revision("tui-1", revision)
        self.record_client_revision("tui-2", revision)

        prompt = f"prompt seed={self.seed}"
        self.submit_prompt(session_id, prompt)
        reply = f"reliability reply: {prompt}"

        transcript: dict[str, object] = {}
        deadline = time.monotonic() + TIMEOUT
        while time.monotonic() < deadline:
            self.snapshot()
            status, value = self.request("GET", f"/api/v1/conversations/{session_id}")
            if status == 200 and isinstance(value, dict):
                transcript = value
                lines = [line for entry in value.get("entries", []) for line in entry.get("lines", [])]
                if lines.count(prompt) == 1 and lines.count(reply) == 1:
                    break
            time.sleep(0.1)
        else:
            raise ScenarioFailure(f"transcript did not converge exactly once: {transcript!r}")
        (self.root / "browser-transcript.json").write_text(
            json.dumps(transcript, indent=2, sort_keys=True) + "\n"
        )
        first.wait_for(reply)
        second.wait_for(reply)
        converged = self.snapshot()
        revision = int(converged["revision"])
        self.record_client_revision("tui-1", revision)
        self.record_client_revision("tui-2", revision)
        self.record_action("clients-converged", session_id=session_id, clients=3)

        # A review start is answered once the review host has decided, so 202
        # means the review opened. The fixture's turn changed no file, so the
        # review needs no reviewer and closes again on its own. The answer can
        # wait up to two minutes behind the recovery copy the finished turn
        # started, as `mj review start` allows for.
        # The reply can render before the turn's teardown marks the session
        # idle; a review start in that window is refused with 409.
        self.wait_snapshot(
            lambda value: (self.session(value, session_id) or {}).get("chat_phase") == "idle",
            "session idle for a review",
        )
        #
        # The fixture clone sits at the default branch with no reviewed commit
        # and no recorded start, so nothing tells the session's work from
        # earlier history. The first start refuses with 409 and records the
        # current commit as the start. The review needs a commit after that
        # start; an empty commit keeps the trees equal, so no reviewer is
        # needed.
        status, value = self.request(
            "POST",
            "/api/v1/actions",
            {"action": "start-review", "session_id": session_id},
            timeout=150,
        )
        if status != 409 or "No starting point was recorded" not in repr(value):
            raise ScenarioFailure(
                f"first start-review action did not record a start: {status} {value!r}"
            )
        clones = sorted((self.project / ".mj" / "clones").iterdir())
        if len(clones) != 1:
            raise ScenarioFailure(f"expected one session clone: {clones!r}")
        self.git_output(
            [
                "-c", "user.name=Hel Reliability",
                "-c", "user.email=reliability@invalid",
                "commit", "--allow-empty", "-m", "session work",
            ],
            clones[0],
        )
        started = time.monotonic()
        status, value = self.request(
            "POST",
            "/api/v1/actions",
            {"action": "start-review", "session_id": session_id},
            timeout=150,
        )
        if status != 202:
            raise ScenarioFailure(f"start-review action returned {status}: {value!r}")
        self.record_action(
            "review-started", session_id=session_id, seconds=round(time.monotonic() - started, 3)
        )

        # The review commit remains in the clone; preflight confirms the
        # inventory before the viewer submits typed suspend consent.
        status, preflight = self.request(
            "GET", f"/api/v1/sessions/{session_id}/suspend-preflight"
        )
        if status != 200 or not isinstance(preflight, dict):
            raise ScenarioFailure(f"suspend preflight returned {status}: {preflight!r}")
        if any(preflight.get(key) for key in ("untracked", "nested_repositories", "untracked_stashes", "keep_dirs")):
            raise ScenarioFailure(f"expected clean suspend inventory: {preflight!r}")
        # A review's own turn can still be settling when start-review answers.
        # Hard-won: 356497937: checkpoint capture overflowed the daemon stack during suspend.
        self.suspend_when_quiet(session_id)
        self.record_action("close", session_id=session_id)
        self.wait_snapshot(
            lambda value: (self.session(value, session_id) or {}).get("state") == "suspended",
            "suspended session",
        )

        quit_one = first.quit()
        self.record_process("stopped", "tui-1", first.process.pid)
        quit_two = second.quit()
        self.record_process("stopped", "tui-2", second.process.pid)
        self.record_action("dashboards-quit", tui_1_seconds=quit_one, tui_2_seconds=quit_two)
        self.stop_daemon()
        self.integrity()
        leaks = self.leak_report()
        if leaks:
            raise ScenarioFailure(leaks)
        self.capture_process_tree()
        self.trace["finished_at"] = self.timestamp()
        self.trace["outcome"] = "passed"
        self.write_trace()

    def run_active_stop(self) -> None:
        # The prompt outlives the old 30-second close grace period. A passing
        # run therefore proves Stop took the confirmed interruption path; it
        # cannot accidentally pass by waiting for the fake agent to finish.
        port = self.prepare(fake_acp_prompt_delay_ms=60_000)
        client = self.start_tui("tui-1")
        client.wait_for("Sessions")
        code, _ = self.wait_daemon_status(port)
        status, _ = self.request("POST", "/auth/session", {"code": code})
        if status != 204:
            raise ScenarioFailure(f"web login returned {status}")

        workspace = self.snapshot()["workspaces"][0]
        title = f"active-stop-{self.seed}"
        status, _ = self.request(
            "POST",
            "/api/v1/actions",
            {
                "action": "new",
                "workspace_id": workspace["id"],
                "profile_id": "fake",
                "bundle_id": "fixture",
                "target_id": "localhost",
                "title": title,
                "project_directory": str(self.project),
            },
        )
        if status != 202:
            raise ScenarioFailure(f"new action returned {status}")
        running = self.wait_snapshot(
            lambda value: any(
                item.get("title") == title and item.get("state") == "running"
                for item in value.get("sessions", [])
            ),
            "running active-stop session",
        )
        session = next(item for item in running["sessions"] if item["title"] == title)
        session_id = str(session["id"])

        prompt = f"active stop seed={self.seed}"
        status, _ = self.request(
            "POST",
            "/api/v1/actions",
            {"action": "prompt", "session_id": session_id, "text": prompt},
        )
        if status != 202:
            raise ScenarioFailure(f"prompt action returned {status}")
        self.wait_snapshot(
            lambda value: (self.session(value, session_id) or {}).get("chat_phase")
            == "running",
            "active prompt before Stop",
        )

        def acp_messages() -> list[dict[str, object]]:
            log = self.runtime_root / "fake-acp.log"
            if not log.exists():
                return []
            # The fixture appends one JSON line at a time; ignore a line still
            # being written when this reader observes it.
            return [json.loads(line) for line in log.read_text().splitlines(keepends=True)
                    if line.endswith("\n")]

        deadline = time.monotonic() + TIMEOUT
        while time.monotonic() < deadline:
            if any(
                item.get("method") == "session/prompt"
                and any(block.get("text") == prompt for block in item.get("params", {}).get("prompt", []))
                for item in acp_messages()
            ):
                break
            time.sleep(0.05)
        else:
            raise ScenarioFailure("fake harness did not receive the active prompt")
        cancellations_before_stop = sum(
            item.get("method") == "session/cancel" for item in acp_messages()
        )
        self.record_action("active-prompt", session_id=session_id, text=prompt)

        started = time.monotonic()
        status, value = self.request(
            "POST",
            "/api/v1/actions",
            {"action": "suspend", "session_id": session_id, "interrupt": True},
        )
        if status != 202:
            raise ScenarioFailure(f"active close action returned {status}: {value!r}")
        # The Stop commits the record as stopped before its lifecycle
        # completes, and the daemon publishes committed records at once, so
        # a row can read "suspended" while the Stop still owns the session
        # and Resume is refused. The lifecycle owns "the Stop finished".
        stopped = self.wait_snapshot(
            lambda value: (session := self.session(value, session_id) or {}).get("state")
            == "suspended"
            and not session.get("operation"),
            "active Stop to finish without the barrier grace period",
        )
        elapsed = time.monotonic() - started
        if elapsed >= 15:
            raise ScenarioFailure(
                f"active Stop took {elapsed:.3f}s; expected interruption before the old 30s barrier timeout"
            )
        stopped_session = self.session(stopped, session_id) or {}
        if not stopped_session.get("capabilities", {}).get("resume"):
            raise ScenarioFailure(
                "active Stop did not leave a resumable recovery archive: "
                f"{json.dumps(stopped_session)[:4000]}"
            )
        self.record_action("active-stop", session_id=session_id, elapsed_seconds=elapsed)

        deadline = time.monotonic() + 5 * TIMEOUT_SCALE
        while time.monotonic() < deadline:
            if sum(item.get("method") == "session/cancel" for item in acp_messages()) > cancellations_before_stop:
                break
            time.sleep(0.05)
        else:
            raise ScenarioFailure("fake harness did not receive active-turn cancellation")

        status, _ = self.request(
            "POST",
            "/api/v1/actions",
            {
                "action": "resume",
                "session_id": session_id,
                "workspace_id": workspace["id"],
                "profile_id": "fake",
                "target_id": "localhost",
                "queue": "start",
            },
        )
        if status != 202:
            raise ScenarioFailure(f"resume after active Stop returned {status}")
        self.wait_snapshot(
            lambda value: (self.session(value, session_id) or {}).get("state")
            == "running",
            "resumed session running after active Stop archive",
        )
        status = 0
        transcript: object = None
        lines: list[object] = []
        deadline = time.monotonic() + TIMEOUT
        while time.monotonic() < deadline:
            status, transcript = self.request(
                "GET", f"/api/v1/conversations/{session_id}"
            )
            if status == 200 and isinstance(transcript, dict):
                lines = [
                    line
                    for entry in transcript.get("entries", [])
                    for line in entry.get("lines", [])
                ]
                if lines.count(prompt) == 1:
                    break
                if lines.count(prompt) > 1:
                    raise ScenarioFailure(
                        f"interrupted prompt was not recovered exactly once: {lines!r}"
                    )
            time.sleep(0.1)
        else:
            if status != 200 or not isinstance(transcript, dict):
                raise ScenarioFailure(
                    f"resumed transcript returned {status}: {transcript!r}"
                )
            raise ScenarioFailure(
                f"interrupted prompt was not recovered exactly once: {lines!r}"
            )
        (self.root / "browser-transcript.json").write_text(
            json.dumps(transcript, indent=2, sort_keys=True) + "\n"
        )

        status, _ = self.request(
            "POST", "/api/v1/actions", {"action": "suspend", "session_id": session_id}
        )
        if status != 202:
            raise ScenarioFailure(f"cleanup close returned {status}")
        self.wait_snapshot(
            lambda value: (self.session(value, session_id) or {}).get("state") == "suspended",
            "resumed session cleanup",
        )
        client.quit()
        self.record_process("stopped", "tui-1", client.process.pid)
        self.stop_daemon()
        self.integrity()
        leaks = self.leak_report()
        if leaks:
            raise ScenarioFailure(leaks.replace("after cleanup", "after active Stop"))
        self.capture_process_tree()
        self.trace["finished_at"] = self.timestamp()
        self.trace["outcome"] = "passed"
        self.write_trace()


    def run_unanswered_prompt(self) -> None:
        # The fake agent accepts the second prompt, streams the compaction
        # banners a bridge emits while it compacts, and ends the turn without
        # doing anything the prompt asked for. That is the shape issue #970
        # reported, and it is the one a session-wide update counter cannot
        # see. A build without the fix reports this turn as finished.
        port = self.prepare(fake_acp_swallow_prompt=2, fake_acp_swallow_banner=True)
        client = self.start_tui("tui-1")
        client.wait_for("Sessions")
        code, _ = self.wait_daemon_status(port)
        status, _ = self.request("POST", "/auth/session", {"code": code})
        if status != 204:
            raise ScenarioFailure(f"web login returned {status}")

        workspace = self.snapshot()["workspaces"][0]
        title = f"unanswered-{self.seed}"
        status, _ = self.request(
            "POST",
            "/api/v1/actions",
            {
                "action": "new",
                "workspace_id": workspace["id"],
                "profile_id": "fake",
                "bundle_id": "fixture",
                "target_id": "localhost",
                "title": title,
                "project_directory": str(self.project),
            },
        )
        if status != 202:
            raise ScenarioFailure(f"new action returned {status}")
        running = self.wait_snapshot(
            lambda value: any(
                item.get("title") == title and item.get("state") == "running"
                for item in value.get("sessions", [])
            ),
            "running unanswered-prompt session",
        )
        session = next(item for item in running["sessions"] if item["title"] == title)
        session_id = str(session["id"])

        # The first prompt is answered normally, so the run proves the check
        # fires on the swallowed turn rather than on every turn.
        self.submit_prompt(session_id, f"first seed={self.seed}")
        answered = self.command("wait", "--session", session_id, "--timeout", "60")
        if "finished" not in answered.stdout:
            raise ScenarioFailure(f"an answered turn must finish: {answered.stdout!r}")
        self.record_action("answered-turn", session_id=session_id, report=answered.stdout.strip())

        self.submit_prompt(session_id, f"second seed={self.seed}")
        swallowed = self.command(
            "wait", "--session", session_id, "--timeout", "60", check=False
        )
        report = swallowed.stdout.strip()
        if swallowed.returncode == 0:
            raise ScenarioFailure(
                f"a swallowed prompt was reported as success: {report!r}"
            )
        if not report.startswith("error") or "(failed: prompt unanswered)" not in report:
            raise ScenarioFailure(f"wait did not name the unanswered turn: {report!r}")
        if "may never have been acted on" not in report:
            raise ScenarioFailure(f"wait did not explain the unanswered turn: {report!r}")
        self.record_action("unanswered-turn", session_id=session_id, report=report)

        status, value = self.request(
            "POST", "/api/v1/actions", {"action": "suspend", "session_id": session_id}
        )
        if status != 202:
            raise ScenarioFailure(f"close action returned {status}: {value!r}")
        self.wait_snapshot(
            lambda value: (self.session(value, session_id) or {}).get("state") == "suspended",
            "suspended unanswered-prompt session",
        )
        client.quit()
        self.record_process("stopped", "tui-1", client.process.pid)
        self.stop_daemon()
        self.integrity()
        leaks = self.leak_report()
        if leaks:
            raise ScenarioFailure(leaks)
        self.capture_process_tree()
        self.trace["finished_at"] = self.timestamp()
        self.trace["outcome"] = "passed"
        self.write_trace()

    def run_uncertain_steer(self) -> None:
        port = self.prepare(fake_acp_steering=True)
        client = self.start_tui("tui-1")
        client.wait_for("Sessions")
        code, _ = self.wait_daemon_status(port)
        status, _ = self.request("POST", "/auth/session", {"code": code})
        if status != 204:
            raise ScenarioFailure(f"web login returned {status}")

        workspace = self.snapshot()["workspaces"][0]
        title = f"uncertain-steer-{self.seed}"
        status, _ = self.request(
            "POST",
            "/api/v1/actions",
            {
                "action": "new",
                "workspace_id": workspace["id"],
                "profile_id": "fake",
                "bundle_id": "fixture",
                "target_id": "localhost",
                "title": title,
                "project_directory": str(self.project),
            },
        )
        if status != 202:
            raise ScenarioFailure(f"new action returned {status}")
        running = self.wait_snapshot(
            lambda value: any(
                item.get("title") == title and item.get("state") == "running"
                for item in value.get("sessions", [])
            ),
            "running uncertain-steer session",
        )
        session_id = str(
            next(item for item in running["sessions"] if item["title"] == title)["id"]
        )

        hold_text = f"uncertain steer hold seed={self.seed}"
        self.submit_prompt(session_id, hold_text)
        active_snapshot = self.wait_snapshot(
            lambda value: (self.session(value, session_id) or {}).get("active_prompt_id")
            and (self.session(value, session_id) or {}).get("chat_phase") == "running",
            "held turn before steering",
        )
        active = str(
            (self.session(active_snapshot, session_id) or {})["active_prompt_id"]
        )

        queued_text = f"held behind uncertain steer seed={self.seed}"
        status, _ = self.request(
            "POST",
            "/api/v1/actions",
            {"action": "prompt", "session_id": session_id, "text": queued_text},
        )
        if status != 202:
            raise ScenarioFailure(f"queued prompt action returned {status}")
        queued_snapshot = self.wait_snapshot(
            lambda value: bool((self.session(value, session_id) or {}).get("queued_prompts")),
            "queued prompt behind the held turn",
        )
        queued = (self.session(queued_snapshot, session_id) or {}).get("queued_prompts") or []
        target = next(
            (item for item in queued if item.get("id", item.get("command_id"))), None
        )
        if target is None:
            raise ScenarioFailure(f"queued prompt had no id: {queued!r}")
        queued_id = str(target.get("id", target.get("command_id")))

        # Advertising steering makes the worker auto-steer the queued prompt
        # (see advertised_steering_enables_automatic_steering). The fake then
        # loses the steering RPC's answer, so delivery is unconfirmed.
        def steering_status(value: dict[str, object]) -> dict[str, object]:
            return (self.session(value, session_id) or {}).get("steering") or {}

        def unconfirmed(value: dict[str, object]) -> bool:
            steering = steering_status(value)
            return (
                steering.get("status") == "unconfirmed"
                and steering.get("queued_prompt_id") == queued_id
            )

        def unconfirmed_and_idle(value: dict[str, object]) -> bool:
            row = self.session(value, session_id) or {}
            return unconfirmed(value) and row.get("chat_phase") != "running"

        unconfirmed_snapshot = self.wait_snapshot(
            unconfirmed_and_idle, "unconfirmed steering delivery after the held turn"
        )
        before_steering = steering_status(unconfirmed_snapshot)
        self.record_action("uncertain-steer", session_id=session_id,
                           active_prompt_id=active, queued_prompt_id=queued_id,
                           steering=before_steering)

        def acp_messages() -> list[dict[str, object]]:
            log = self.runtime_root / "fake-acp.log"
            if not log.exists():
                return []
            return [json.loads(line) for line in log.read_text().splitlines(keepends=True)
                    if line.endswith("\n")]

        if not any(item.get("method") == "_session/steering" for item in acp_messages()):
            raise ScenarioFailure("fake harness did not receive the steering RPC")
        initializations = sum(item.get("method") == "initialize" for item in acp_messages())

        # Restart replaces the worker in place; the unconfirmed hold and its
        # queued prompt must survive the checkpoint and restore.
        self.command("restart", "--session", session_id, timeout=6 * TIMEOUT)
        after_restart = self.wait_snapshot(
            lambda value: (self.session(value, session_id) or {}).get("state") == "running"
            and unconfirmed(value),
            "restart preserving the unconfirmed steer",
        )
        row_after = self.session(after_restart, session_id) or {}
        if row_after.get("operation"):
            raise ScenarioFailure(f"restart left an operation open: {row_after!r}")
        if not any(
            item.get("id", item.get("command_id")) == queued_id
            for item in row_after.get("queued_prompts") or []
        ):
            raise ScenarioFailure(
                f"restart lost the held queued prompt: {row_after!r}"
            )
        after_steering = steering_status(after_restart)
        if (
            after_steering.get("command_id") != before_steering.get("command_id")
            or after_steering.get("message") != before_steering.get("message")
        ):
            raise ScenarioFailure(
                f"restart changed the steering operation: {before_steering!r} -> {after_steering!r}"
            )
        self.record_action("uncertain-steer-restart", session_id=session_id,
                           steering=after_steering)
        if sum(item.get("method") == "initialize" for item in acp_messages()) <= initializations:
            raise ScenarioFailure("restart did not replace the harness")

        # Suspend also settles the barrier with the hold in place. Resume is
        # not exercised here: the lab's local bundle source is refused when a
        # suspended bundle session has to re-stage its managed clone, which
        # reproduces in the active-stop scenario without any steering.
        status, value = self.request(
            "POST",
            "/api/v1/actions",
            {"action": "suspend", "session_id": session_id, "interrupt": True},
        )
        if status != 202:
            raise ScenarioFailure(f"suspend with an uncertain steer returned {status}: {value!r}")
        suspended = self.wait_snapshot(
            lambda value: (row := self.session(value, session_id) or {}).get("state")
            == "suspended"
            and not row.get("operation")
            and bool(row.get("capabilities", {}).get("resume")),
            "suspended session with an uncertain steer",
        )
        suspended_row = self.session(suspended, session_id) or {}
        if suspended_row.get("last_error"):
            raise ScenarioFailure(f"suspend left an error: {suspended_row!r}")
        self.record_action("uncertain-steer-suspend", session_id=session_id,
                           steering=steering_status(suspended))

        client.quit()
        self.record_process("stopped", "tui-1", client.process.pid)
        self.stop_daemon()
        self.integrity()
        leaks = self.leak_report()
        if leaks:
            raise ScenarioFailure(leaks)
        self.capture_process_tree()
        self.trace["finished_at"] = self.timestamp()
        self.trace["outcome"] = "passed"
        self.write_trace()

    def submit_prompt(self, session_id: str, text: str) -> None:
        # A provisional session can have an idle chat phase while Create
        # still owns it. Wait until the viewer can send a prompt.
        self.wait_snapshot(
            lambda value: (row := self.session(value, session_id) or {}).get("chat_phase") == "idle"
            and row.get("capabilities", {}).get("prompt"),
            "session ready for a prompt",
        )
        deadline = time.monotonic() + TIMEOUT
        while True:
            status, body = self.request(
                "POST",
                "/api/v1/actions",
                {"action": "prompt", "session_id": session_id, "text": text},
            )
            if status == 202:
                break
            if status != 409 or time.monotonic() >= deadline:
                raise ScenarioFailure(f"prompt action returned {status}: {body!r}")
            time.sleep(0.2)
        self.record_action("prompt", session_id=session_id, text=text)


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser()
    parser.add_argument(
        "--scenario",
        choices=["multi-client-happy-path", "active-stop", "unanswered-prompt", "uncertain-steer", "live-checkpoints"],
        required=True,
    )
    parser.add_argument("--seed", required=True, type=int)
    parser.add_argument("--hel", required=True, type=pathlib.Path)
    return parser.parse_args()


# Run by `Lab.arm_watchdog` as `python3 -c WATCHDOG <this directory> <artifact root>`.
# The fork leaves the watchdog without a parent in the driver's process tree.
WATCHDOG = """
import os, sys
if os.fork():
    os._exit(0)
sys.path.insert(0, sys.argv[1])
import reliability_lab
reliability_lab.watch(sys.argv[2])
"""


def watch(root: str) -> None:
    """Wait for the driver to exit, then stop whatever its lab left running.

    A driver that cleaned up leaves nothing owned, and the watchdog exits
    without touching anything. Otherwise it stops the lab's processes and
    records them in the trace. When the driver died before recording an
    outcome, it also saves the runtime evidence and removes the runtime, as a
    failed run does.
    """
    while sys.stdin.buffer.read(65536):
        pass
    lab = Lab.reopen(pathlib.Path(root))
    stopped = lab.owned_processes()
    if not stopped:
        return
    lab.cleanup_owned()
    remaining = lab.leak_report()
    abandoned = lab.trace.get("outcome") == "running"
    if abandoned:
        lab.trace["outcome"] = "abandoned"
        lab.trace["failure"] = "the driver exited without cleaning up its lab"
        lab.trace["finished_at"] = lab.timestamp()
    lab.trace["watchdog"] = {
        "at": lab.timestamp(),
        "stopped": [f"{pid} ({description})" for pid, description in stopped],
        "remaining": remaining,
    }
    lab.write_trace()
    print(f"watchdog: stopped {len(stopped)} processes left by the driver", flush=True)
    if remaining:
        print(f"watchdog: {remaining}", flush=True)
    elif abandoned:
        lab.preserve_runtime()
        lab.remove_runtime()


def main() -> int:
    args = parse_args()
    lab = Lab(args.hel, args.scenario, args.seed)
    print(f"reliability: artifacts={lab.root}", flush=True)
    try:
        if args.scenario == "live-checkpoints":
            lab.run_live_checkpoints()
        elif args.scenario == "active-stop":
            lab.run_active_stop()
        elif args.scenario == "unanswered-prompt":
            lab.run_unanswered_prompt()
        elif args.scenario == "uncertain-steer":
            lab.run_uncertain_steer()
        else:
            lab.run()
    except BaseException as error:
        # Before cleanup, not after: cleanup kills whatever leaked, and a tree
        # captured then shows a tidy machine and explains nothing.
        lab.capture_process_tree()
        lab.trace["finished_at"] = lab.timestamp()
        lab.trace["outcome"] = "failed"
        lab.trace["failure"] = str(error)
        lab.write_trace()
        print(f"reliability: failed: {error}", file=sys.stderr)
        print(
            f"replay: tests/e2e/run-reliability.sh --scenario {args.scenario} "
            f"--seed {args.seed} {args.hel}",
            file=sys.stderr,
        )
        lab.cleanup_owned()
        with contextlib.suppress(Exception):
            lab.integrity()
        lab.preserve_runtime()
        lab.remove_runtime()
        return 1
    lab.preserve_runtime()
    lab.remove_runtime()
    print(
        f"reliability: passed scenario={args.scenario} seed={args.seed} leaks=0",
        flush=True,
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
