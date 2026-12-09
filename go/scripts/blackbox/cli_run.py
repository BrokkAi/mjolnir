#!/usr/bin/env python3
"""Black-box comparison of two mj builds' commands that need no model.

Each build runs the same sequence of command lines against its own fresh
named instance (`--instance bbx-...`) under its own scratch HOME and XDG
directories, with a clean environment, one build after the other. The
script records standard output, standard error and exit status of every
step and the files each build left in its configuration and data
directories, normalises what cannot be equal (paths, ids, ports, times,
process ids, build identity, load figures) and reports the differences. It
stops the daemon it started and checks that the process is gone.

    cli_run.py --rust MJ --go MJ --out DIR [--scenario fresh|config|session]
    cli_run.py --rust MJ --go MJ --out DIR --mixed rust-cli-go-daemon|go-cli-rust-daemon

The scenarios: `fresh` is an instance with no configuration file, `config`
configuration files that are malformed, unreadable or of the wrong shape,
and `session` one session on the local machine with the OpenCode harness
that is never prompted, so no model is used (the daemon installs the pinned
OpenCode into the scratch cache). A mixed run pairs one build's commands
with the other build's daemon on one instance and compares it with the
all-Rust run; both builds must then carry the same build identity (see the
README beside this script).
"""
from __future__ import annotations

import argparse
import difflib
import json
import os
import pathlib
import re
import shutil
import signal
import stat
import subprocess
import sys
import time

INSTANCE = "bbx-run"


def clean_path() -> str:
    """The caller's PATH without what belongs to a Mjolnir session or names an
    installed mj: a session's tool and credential shims, and ~/.local/bin."""
    home = os.path.expanduser("~")
    kept = []
    for entry in os.environ.get("PATH", "").split(":"):
        if not entry or "/mjolnir/workers/" in entry or entry in (f"{home}/.local/bin", f"{home}/bin"):
            continue
        if entry not in kept:
            kept.append(entry)
    return ":".join(kept)


PATH = clean_path()


def clean_environment(root: pathlib.Path) -> dict[str, str]:
    env = {
        "HOME": str(root / "home"),
        "USER": os.environ.get("USER", "user"),
        "LOGNAME": os.environ.get("LOGNAME", os.environ.get("USER", "user")),
        "SHELL": "/bin/bash",
        "PATH": PATH,
        "LANG": "C.UTF-8",
        "LC_ALL": "C.UTF-8",
        "LANGUAGE": "en",
        "TERM": "dumb",
        "NO_COLOR": "1",
        "XDG_CONFIG_HOME": str(root / "xdg-config"),
        "XDG_DATA_HOME": str(root / "xdg-data"),
        "XDG_CACHE_HOME": str(root / "xdg-cache"),
        "XDG_STATE_HOME": str(root / "xdg-state"),
        "TMPDIR": str(root / "tmp"),
    }
    for keep in ("XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"):
        if keep in os.environ:
            env[keep] = os.environ[keep]
    for sub in ("home", "xdg-config", "xdg-data", "xdg-cache", "xdg-state", "tmp", "work"):
        (root / sub).mkdir(parents=True, exist_ok=True)
    return env


class Build:
    def __init__(self, name: str, mj: str, root: pathlib.Path):
        self.name, self.mj, self.root = name, mj, root
        self.env = clean_environment(root)
        self.results: list[dict] = []
        self.daemon_exes: list[str] = []

    @property
    def config_dir(self) -> pathlib.Path:
        return self.root / "xdg-config/mjolnir/instances" / INSTANCE

    @property
    def data_dir(self) -> pathlib.Path:
        return self.root / "xdg-data/mjolnir/instances" / INSTANCE

    def run(self, label: str, args: list[str], *, mj: str | None = None, env: dict | None = None, stdin: bytes | None = None,
            timeout: float = 120, instance: bool = True, cwd: str | None = None) -> dict:
        command = [mj or self.mj]
        if instance:
            command += ["--instance", INSTANCE]
        command += [a.replace("{ROOT}", str(self.root)).replace("{SESSION}", getattr(self, "session", "nosession")) for a in args]
        environment = dict(self.env)
        if env:
            environment.update({k: v.replace("{ROOT}", str(self.root)) for k, v in env.items()})
        started = time.monotonic()
        process = subprocess.Popen(command, stdin=subprocess.PIPE if stdin is not None else subprocess.DEVNULL,
                                   stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=environment,
                                   cwd=cwd or str(self.root / "work"), start_new_session=True)
        try:
            out, err = process.communicate(stdin, timeout=timeout)
            code: object = process.returncode
        except subprocess.TimeoutExpired:
            os.killpg(process.pid, signal.SIGKILL)
            out, err = process.communicate()
            code = "TIMEOUT"
        result = {"label": label, "args": args, "code": code, "stdout": out.decode("utf-8", "replace"),
                  "stderr": err.decode("utf-8", "replace"), "seconds": round(time.monotonic() - started, 2)}
        self.results.append(result)
        return result

    def daemon_pid(self) -> int | None:
        try:
            return int(json.loads((self.data_dir / "daemon.json").read_text())["pid"])
        except (OSError, ValueError, KeyError):
            return None

    def wait_viewer(self, mj: str | None = None) -> None:
        """Wait until the daemon reports its web viewer as serving: the daemon
        answers commands a few tens of milliseconds before the viewer binds,
        and only the faster CLI can observe that window."""
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline:
            result = self.run("(wait) daemon status", ["daemon", "status"], mj=mj)
            self.results.pop()
            if "web viewer starting" not in result["stdout"]:
                return
            time.sleep(0.05)

    def wait_hosts(self, mj: str | None = None) -> None:
        """Wait for the daemon's first host reading, which it samples in the
        background after it starts answering."""
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline:
            result = self.run("(wait) hosts", ["hosts"], mj=mj)
            self.results.pop()
            if result["code"] != 0 or "unavailable" not in result["stdout"]:
                return
            time.sleep(0.1)

    def daemon_exe(self) -> str:
        """The executable the instance's daemon runs."""
        pid = self.daemon_pid()
        try:
            return os.readlink(f"/proc/{pid}/exe") if pid else "no daemon"
        except OSError as error:
            return f"unreadable: {error}"

    def stop_daemon(self, mj: str | None = None) -> None:
        pid = self.daemon_pid()
        self.run("(cleanup) daemon stop", ["daemon", "stop"], mj=mj)
        if pid is None:
            return
        deadline = time.monotonic() + 30
        while pathlib.Path(f"/proc/{pid}").exists() and time.monotonic() < deadline:
            time.sleep(0.1)
        if pathlib.Path(f"/proc/{pid}").exists():
            print(f"!! {self.name}: daemon {pid} still running after stop; killing", flush=True)
            os.kill(pid, signal.SIGKILL)

    def leftovers(self) -> list[str]:
        listing = subprocess.run(["ps", "-eo", "pid,args"], capture_output=True, text=True).stdout
        own = {str(os.getpid()), str(os.getppid())}
        return [line.strip()[:200] for line in listing.splitlines()
                if str(self.root) in line and "cli_run.py" not in line and line.split()[0] not in own]

    def files(self) -> dict[str, dict]:
        """Every file under the instance's configuration and data directories."""
        found = {}
        for kind, base in (("config", self.config_dir), ("data", self.data_dir)):
            if not base.exists():
                continue
            for path in sorted(base.rglob("*")):
                info = path.lstat()
                relative = f"{kind}/{path.relative_to(base)}"
                entry = {"mode": stat.filemode(info.st_mode)}
                if stat.S_ISREG(info.st_mode) and info.st_size < 200_000 and not re.search(r"\.(db|sqlite|log)(-wal|-shm)?$|\.lock$", path.name):
                    try:
                        entry["content"] = path.read_text()
                    except (OSError, UnicodeDecodeError):
                        entry["content"] = "<binary>"
                found[relative] = entry
        return found


HEX = r"[0-9a-f]"
KEEP_LOG_LINES = False


def normalise(text: str, build: Build, others: list[str]) -> str:
    text = text.replace(str(build.root), "<ROOT>")
    text = re.sub(r"/[^\s\"']*/(?:debug|bin)/mj-worker\b", "<WORKER>", text)
    for other in others:
        text = text.replace(other, "<BINARY>")
    text = re.sub(r"/[^\s\"']*/(?:debug|bin)/mj\b", "<MJ>", text)
    text = re.sub(r"\b\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})", "<TIME>", text)
    text = re.sub(r"\b\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)? UTC\b", "<TIME>", text)
    text = re.sub(r"\b\d{8}T\d{6}(?:\.\d+)?Z(?:-\d+)?", "<STAMP>", text)
    text = re.sub(rf"\b{HEX}{{64}}\b", "<HEX64>", text)
    text = re.sub(rf"\b{HEX}{{40}}\b", "<HEX40>", text)
    text = re.sub(rf"\b{HEX}{{32}}\b", "<HEX32>", text)
    # A build names itself: `3.1.0+<identity>.rust`, "Rust build", `mj 3.1.0 (go)`.
    text = re.sub(r"\b(\d+\.\d+\.\d+)\+(?:<HEX40>|[0-9a-f]{8})(?:\.c\d+)?(?:\.m\d+)?(?:\.(?:rust|go)\b)?", r"\1+<BUILD>", text)
    text = re.sub(r"\b(?:Rust|Go) build\b", "<NAME> build", text)
    text = re.sub(r"(\b\d+\.\d+\.\d+) \((?:rust|go)\)", r"\1 (<name>)", text)
    text = re.sub(r"\bchecked \d+s ago\b", "checked <N>s ago", text)
    text = re.sub(r"viewer code \d{6}", "viewer code <CODE>", text)
    text = re.sub(r"https://[A-Za-z0-9.-]+:(\d+)/", r"https://<HOST>:\1/", text)
    text = re.sub(r'(_epoch_seconds"?: ?)\d+', r"\1<EPOCH>", text)
    text = re.sub(r'("(?:cpu_percent|memory_used_bytes|available_bytes)": ?)\d+', r"\1<LOAD>", text)
    text = re.sub(r"\b(127\.0\.0\.1|0\.0\.0\.0|localhost|\[::1\]):\d+", r"\1:<PORT>", text)
    text = re.sub(r"\b([Dd]aemon|pid|PID) (\d{3,})\b", r"\1 <PID>", text)
    text = re.sub(r"\(pid \d+\)", "(pid <PID>)", text)
    text = re.sub(r'"pid": ?\d+', '"pid": <PID>', text)
    text = re.sub(r"\(\d+ ms\)", "(<MS> ms)", text)
    text = re.sub(r"\b\d+(?:\.\d+)?%", "<PCT>", text)
    text = re.sub(r"\b\d+(?:\.\d+)?[KMGT] free of \d+(?:\.\d+)?[KMGT]\b", "<FREE>", text)
    text = re.sub(r"\(\d+(?:\.\d+)?[KMGT]/\d+(?:\.\d+)?[KMGT]\)", "(<USED>)", text)
    text = re.sub(r'"waiter_pid": ?\d+', '"waiter_pid": <PID>', text)
    text = re.sub(r'(_ms"?: ?)\d{12,}', r"\1<MS>", text)
    text = re.sub(r"<PCT> +", "<PCT> ", text)
    if not KEEP_LOG_LINES:
        # The daemon's log lines, which a failed start quotes: compared apart.
        text = re.sub(r"^\s*<TIME>\s+(?:TRACE|DEBUG|INFO|WARN|ERROR) .*\n", "", text, flags=re.M)
    # Printed only when the waiter is slower than the stop.
    text = re.sub(r"^waiting for the daemon exit waiter.*\n", "", text, flags=re.M)
    return text


def normalise_name(name: str) -> str:
    name = re.sub(rf"{HEX}{{64}}", "<HEX64>", name)
    name = re.sub(rf"{HEX}{{32}}", "<HEX32>", name)
    name = re.sub(r"\d{8}T\d{6}(?:\.\d+)?Z(?:-\d+(?=\.log))?", "<STAMP>", name)
    return name


def scenario_fresh(b: Build, mj: dict[str, str]) -> None:
    """A fresh instance with no configuration file."""
    cli = mj["cli"]
    r = lambda label, *args, **kw: b.run(label, list(args), mj=kw.pop("mj", cli), **kw)
    r("status before any daemon", "daemon", "status")
    r("stop before any daemon", "daemon", "stop")
    r("endpoint existing before any daemon", "daemon", "endpoint", "--json", "--existing")
    r("unfence before any daemon", "daemon", "unfence")
    r("sessions", "sessions", mj=mj["daemon"])  # the first command starts the daemon
    b.wait_viewer(cli)
    b.daemon_exes.append(b.daemon_exe())
    r("no command, no terminal", timeout=60)
    r("workspaces, no terminal", "workspaces", timeout=60)
    r("daemon status", "daemon", "status")
    b.snapshot = b.files()
    b.snapshot.pop("data/power-ranking-cache.json", None)  # fetched in the background
    r("sessions --json", "sessions", "--json")
    r("sessions --all", "sessions", "--all")
    r("sessions --all --json", "sessions", "--all", "--json")
    r("sessions --target", "sessions", "--target", "localhost")
    r("sessions --target unknown", "sessions", "--target", "nosuchtarget")
    r("sessions --host", "sessions", "--host", "local")
    r("sessions --host unknown", "sessions", "--host", "nosuchhost")
    r("sessions --session unknown", "sessions", "--session", "nosuchsession")
    r("sessions --session unknown --json", "sessions", "--session", "nosuchsession", "--json")
    r("sessions --workspace unknown", "sessions", "--workspace", "nosuch")
    r("workspaces list", "workspaces", "list")
    r("workspaces list --json", "workspaces", "list", "--json")
    r("workspaces create", "workspaces", "create", "alpha")
    r("workspaces create again", "workspaces", "create", "alpha")
    r("workspaces create --json", "workspaces", "create", "beta", "--json")
    r("workspaces create empty", "workspaces", "create", "")
    r("workspaces create long", "workspaces", "create", "x" * 300)
    r("workspaces list after", "workspaces", "list")
    r("sessions --workspace", "sessions", "--workspace", "alpha")
    r("sessions --workspace --json", "sessions", "--workspace", "alpha", "--json")
    r("root --workspace sessions", "--workspace", "alpha", "sessions")
    r("api-info", "api-info")
    r("api-info --json", "api-info", "--json")
    r("api-token", "api-token")
    r("daemon endpoint", "daemon", "endpoint", "--json")
    r("daemon endpoint existing", "daemon", "endpoint", "--json", "--existing")
    r("afk status", "daemon", "afk", "status")
    r("afk on", "daemon", "afk", "on")
    r("afk status on", "daemon", "afk", "status")
    r("afk off", "daemon", "afk", "off")
    r("afk status off", "daemon", "afk", "status")
    r("quota", "quota")
    r("quota --json", "quota", "--json")
    r("quota --profile unknown", "quota", "--profile", "nosuch")
    r("hosts", "hosts")
    r("hosts --json", "hosts", "--json")
    r("hosts --host unknown", "hosts", "--host", "nosuch")
    r("models", "models")
    r("models --json", "models", "--json")
    r("models --profile unknown", "models", "--profile", "nosuch")
    r("mcp list", "mcp", "list")
    r("mcp list --json", "mcp", "list", "--json")
    r("mcp add", "mcp", "add", "ctx", "--env", "A=1", "--env-from-env", "B", "--env-from-secret", "C=S", "--", "npx", "-y", "pkg")
    r("mcp add duplicate", "mcp", "add", "ctx", "--", "true")
    r("mcp add bad env", "mcp", "add", "two", "--env", "novalue", "--", "true")
    r("mcp add bad name", "mcp", "add", "bad name!", "--", "true")
    r("mcp add relative", "mcp", "add", "rel", "nosuchprogram-bbx", "--flag")
    r("mcp list after add", "mcp", "list")
    r("mcp list --json after add", "mcp", "list", "--json")
    r("mcp remove", "mcp", "remove", "ctx")
    r("mcp remove again", "mcp", "remove", "ctx")
    r("mcp list after remove", "mcp", "list")
    for command in ("usage", "transcript", "destroy", "suspend", "resume", "wait", "diff", "events", "elicitations",
                    "interrupt-turn", "restart", "clear-queue", "notices", "export", "move-sources",
                    "upgrade-container", "purge-untracked", "stop-task"):
        extra = ["--all"] if command == "stop-task" else []
        r(f"{command} unknown session", command, "--session", "nosuchsession", *extra)
    for command in ("usage", "transcript", "wait", "diff", "elicitations", "notices", "resume", "suspend", "destroy"):
        r(f"{command} unknown session --json", command, "--session", "nosuchsession", "--json")
    r("usage --parent unknown", "usage", "--parent", "nosuchsession")
    r("resume --history unknown", "resume", "--history", "nosuchhistory")
    r("suspend without session", "suspend")
    r("suspend positional", "suspend", "nosuchsession")
    r("purge-untracked", "purge-untracked")
    r("move unknown", "move", "--session", "nosuchsession", "--target", "localhost")
    r("move without destination", "move", "--session", "nosuchsession")
    r("move cancel unknown", "move", "--session", "nosuchsession", "--cancel")
    r("prompt unknown", "prompt", "--session", "nosuchsession", "hello")
    r("prompt no text", "prompt", "--session", "nosuchsession")
    r("prompt stdin", "prompt", "--session", "nosuchsession", "-", stdin=b"hello\n")
    r("prompt missing file", "prompt", "--session", "nosuchsession", "--prompt-file", "{ROOT}/nosuchfile")
    r("message unknown", "message", "--session", "nosuchsession", "hello")
    r("message no text", "message", "--session", "nosuchsession")
    r("event unknown", "event", "--session", "nosuchsession", "--help")
    r("respond unknown", "respond", "--session", "nosuchsession", "--elicitation", "e1", "{}")
    r("respond bad json", "respond", "--session", "nosuchsession", "--elicitation", "e1", "{not json")
    r("put-file unknown", "put-file", "--session", "nosuchsession", "--path", "a.txt", "-", stdin=b"data")
    r("put-file missing source", "put-file", "--session", "nosuchsession", "--path", "a.txt", "{ROOT}/nosuchfile")
    r("fetch unknown", "fetch", "--session", "nosuchsession", "--path", "a.txt")
    r("fetch unknown --ls", "fetch", "--session", "nosuchsession", "--path", ".", "--ls")
    r("set-config unknown", "set-config", "--session", "nosuchsession", "model", "x")
    r("review status unknown", "review", "status", "--session", "nosuchsession")
    r("review show unknown", "review", "show", "--session", "nosuchsession")
    r("review start unknown", "review", "start", "--session", "nosuchsession")
    r("ui show unknown", "ui", "show", "nosuchsession")
    r("ui show unknown --json", "ui", "show", "nosuchsession", "--json")
    r("ui pane", "ui", "pane", "sessions", "minimized")
    r("ui pane --json", "ui", "pane", "targets", "maximized", "--json")
    r("ui settings", "ui", "settings", "notify.bell=false")
    r("ui settings bad", "ui", "settings", "novalue")
    r("ui settings unknown key", "ui", "settings", "no.such.key=1")
    r("new nothing", "new")
    r("new unknown profile", "new", "--profile", "nosuch", "--target", "localhost", "--workspace", "alpha", "--project-directory", "{ROOT}/work")
    r("new unknown target", "new", "--profile", "nosuch", "--target", "nosuch", "--workspace", "alpha", "--project-directory", "{ROOT}/work")
    r("new unknown workspace", "new", "--profile", "nosuch", "--target", "localhost", "--workspace", "nosuch", "--project-directory", "{ROOT}/work")
    r("new missing directory", "new", "--profile", "nosuch", "--target", "localhost", "--workspace", "alpha", "--project-directory", "{ROOT}/nosuchdir")
    r("new bad subagents", "new", "--subagents", "zzz")
    r("new effort without model", "new", "--subagent-straightforward-effort", "high")
    r("new --json nothing", "new", "--json")
    r("acp no workspace", "acp")
    r("acp unknown workspace", "acp", "--workspace", "nosuch")
    r("go no terminal", "go")
    r("go missing folder", "go", "{ROOT}/nosuchdir")
    r("simple no terminal", "simple")
    r("login", "login")
    r("login unknown profile", "login", "--profile", "nosuch")
    r("login setup-token", "login", "--setup-token")
    r("image status", "image", "status")
    r("image status unknown bundle", "image", "status", "--bundle", "nosuch")
    r("image build", "image", "build")
    r("image base unpinned", "image", "base", "--base", "debian:stable", "--platform", "linux/amd64")
    r("image base", "image", "base", "--base", "docker.io/library/debian@sha256:" + "a" * 64, "--platform", "linux/amd64")
    r("image base arm64", "image", "base", "--base", "docker.io/library/debian@sha256:" + "a" * 64, "--platform", "linux/arm64", "--user", "dev", "--workdir", "/w")
    r("image base bad platform", "image", "base", "--base", "docker.io/library/debian@sha256:" + "a" * 64, "--platform", "plan9/mips")
    r("recover scan", "recover", "scan")
    r("github-token bad repo", "github-token", "--repo", "notaslash")
    r("import claude latest", "import", "claude", "--latest")
    r("import claude unknown", "import", "claude", "--session", "00000000-0000-0000-0000-000000000000")
    r("import opencode latest", "import", "opencode", "--latest")
    r("doctor", "doctor", timeout=300)
    r("doctor instructions linux", "doctor", "instructions", "--platform", "linux")
    r("doctor instructions macos", "doctor", "instructions", "--platform", "macos")
    r("setup instructions", "setup", "instructions", "--platform", "linux")
    r("checkpoint (removed)", "checkpoint", "--session", "x")
    r("close (removed)", "close", "x")
    r("cancel-turn (removed)", "cancel-turn")
    r("daemon status before restart", "daemon", "status")
    r("daemon restart", "daemon", "restart", mj=mj["daemon"], timeout=180)
    b.wait_viewer(cli)
    b.daemon_exes.append(b.daemon_exe())
    r("daemon status after restart", "daemon", "status")
    r("workspaces list after restart", "workspaces", "list")
    r("mcp list after restart", "mcp", "list")
    r("daemon stop", "daemon", "stop")
    r("daemon status stopped", "daemon", "status")
    r("daemon stop again", "daemon", "stop")
    r("daemon stop --force stopped", "daemon", "stop", "--force")
    r("daemon fence", "daemon", "fence", "--to", "other-host")
    r("daemon status fenced", "daemon", "status")
    r("sessions fenced", "sessions")
    r("daemon fence again", "daemon", "fence", "--to", "third-host")
    r("daemon unfence", "daemon", "unfence")
    r("daemon unfence again", "daemon", "unfence")
    r("sessions after unfence", "sessions", mj=mj["daemon"])
    b.wait_viewer(cli)
    r("daemon status after unfence", "daemon", "status")


def write_config(b: Build, text: str, mode: int = 0o600) -> None:
    b.config_dir.mkdir(parents=True, exist_ok=True)
    path = b.config_dir / "config.toml"
    if path.exists():
        path.chmod(0o600)
    path.write_text(text.replace("{ROOT}", str(b.root)))
    path.chmod(mode)


def scenario_config(b: Build, mj: dict[str, str]) -> None:
    """Configuration files: malformed, unreadable, wrong shapes, then a valid one with profiles and targets."""
    cli = mj["cli"]
    r = lambda label, *args, **kw: b.run(label, list(args), mj=kw.pop("mj", cli), **kw)

    def probe(tag: str) -> None:
        r(f"{tag}: daemon status", "daemon", "status")
        r(f"{tag}: sessions", "sessions", mj=mj["daemon"])
        r(f"{tag}: mcp list", "mcp", "list")
        r(f"{tag}: quota", "quota")
        r(f"{tag}: models", "models")
        b.wait_hosts(cli)
        r(f"{tag}: hosts", "hosts")
        r(f"{tag}: login", "login")
        r(f"{tag}: doctor", "doctor", timeout=300)
        r(f"{tag}: mcp add", "mcp", "add", "ctx", "--", "true")
        r(f"{tag}: daemon stop", "daemon", "stop")

    write_config(b, "this is not = [toml\n")
    probe("malformed")
    write_config(b, "version = 23\n[profiles.p]\nkind = \"no-such-harness\"\nhome = \"{ROOT}/home\"\n")
    probe("unknown kind")
    write_config(b, "version = 23\nprofiles = 3\n")
    probe("wrong type")
    write_config(b, "version = 99999\n")
    probe("future version")
    write_config(b, "version = 23\nno_such_key = true\n[no_such_table]\nx = 1\n")
    probe("unknown keys")
    write_config(b, "")
    probe("empty")
    write_config(b, "version = 23\n", mode=0o000)
    probe("unreadable")
    (b.config_dir / "config.toml").chmod(0o600)
    (b.root / "ochome/opencode").mkdir(parents=True, exist_ok=True)
    (b.root / "ochome/opencode/opencode.json").write_text("{}\n")
    write_config(b, """version = 23

[profiles.oc]
kind = "open-code"
home = "{ROOT}/ochome/opencode"

[profiles.oc.environment]
DEEPSEEK_API_KEY = "bbx-placeholder"

[profiles.off]
kind = "open-code"
home = "{ROOT}/ochome/opencode"
enabled = false

[targets.localhost]
kind = "bare"
""")
    r("valid: sessions", "sessions", mj=mj["daemon"])
    b.wait_viewer(cli)
    r("valid: daemon status", "daemon", "status")
    r("valid: quota", "quota")
    r("valid: quota --json", "quota", "--json")
    r("valid: quota --profile", "quota", "--profile", "oc")
    r("valid: quota --profile disabled", "quota", "--profile", "off")
    b.wait_hosts(cli)
    r("valid: hosts", "hosts")
    r("valid: hosts --json", "hosts", "--json")
    r("valid: hosts --host", "hosts", "--host", "localhost")
    r("valid: sessions --target", "sessions", "--target", "localhost")
    r("valid: login", "login")
    r("valid: login --profile", "login", "--profile", "oc")
    r("valid: login --profile disabled", "login", "--profile", "off")
    r("valid: login --profile --method", "login", "--profile", "oc", "--method", "nosuch")
    r("valid: workspaces create", "workspaces", "create", "alpha")
    r("valid: new bad model", "new", "--model", "nosuchmodel", "--target", "localhost", "--workspace", "alpha", "--project-directory", "{ROOT}/work")
    r("valid: mcp add", "mcp", "add", "ctx", "--env", "A=1", "--", "true")
    r("valid: mcp list --json", "mcp", "list", "--json")
    b.snapshot = b.files()
    b.snapshot.pop("data/power-ranking-cache.json", None)
    r("valid: mcp remove", "mcp", "remove", "ctx")
    r("valid: image status", "image", "status")
    r("valid: doctor", "doctor", timeout=600)
    r("valid: daemon stop", "daemon", "stop")


VALID_CONFIG = """version = 23

[profiles.oc]
kind = "open-code"
home = "{ROOT}/ochome/opencode"

[profiles.oc.environment]
DEEPSEEK_API_KEY = "bbx-placeholder"

[targets.localhost]
kind = "bare"
"""


def wait_state(b: Build, cli: str, wanted: tuple[str, ...], timeout: float = 180) -> str:
    """Poll the session until its state is one of wanted; the last state seen."""
    deadline = time.monotonic() + timeout
    state = "?"
    while time.monotonic() < deadline:
        result = b.run("(wait) session", ["sessions", "--session", "{SESSION}", "--json"], mj=cli)
        b.results.pop()
        try:
            document = json.loads(result["stdout"])
            state = str(document.get("state"))
            if state == "running" and document.get("is_idle") and document.get("chat_phase") == "idle":
                state = "idle"
        except ValueError:
            state = (result["stdout"] + result["stderr"]).strip()[:200]
        if state in wanted:
            return state
        time.sleep(0.3)
    return state


def scenario_session(b: Build, mj: dict[str, str]) -> None:
    """A session on the local machine with the OpenCode harness, never prompted: no model is used."""
    cli = mj["cli"]
    r = lambda label, *args, **kw: b.run(label, list(args), mj=kw.pop("mj", cli), **kw)
    (b.root / "ochome/opencode").mkdir(parents=True, exist_ok=True)
    (b.root / "ochome/opencode/opencode.json").write_text("{}\n")
    project = b.root / "work/project"
    project.mkdir(parents=True, exist_ok=True)
    git_env = {**b.env, "GIT_AUTHOR_NAME": "bbx", "GIT_AUTHOR_EMAIL": "bbx@example.invalid",
               "GIT_COMMITTER_NAME": "bbx", "GIT_COMMITTER_EMAIL": "bbx@example.invalid",
               "GIT_AUTHOR_DATE": "2026-01-01T00:00:00Z", "GIT_COMMITTER_DATE": "2026-01-01T00:00:00Z"}
    (project / "README.md").write_text("bbx\n")
    for command in (["git", "init", "-q", "-b", "main"], ["git", "add", "."], ["git", "commit", "-q", "-m", "first"]):
        subprocess.run(command, cwd=project, env=git_env, check=True)
    write_config(b, VALID_CONFIG)
    r("sessions", "sessions", mj=mj["daemon"])
    b.wait_viewer(cli)
    b.daemon_exes.append(b.daemon_exe())
    r("models", "models", timeout=300)
    r("models --profile", "models", "--profile", "oc", timeout=300)
    r("login --profile", "login", "--profile", "oc", timeout=300)
    r("quota", "quota")
    r("workspaces create", "workspaces", "create", "alpha")
    created = r("new", "new", "--profile", "oc", "--target", "localhost", "--workspace", "alpha",
                "--project-directory", "{ROOT}/work/project", "--title", "bbx session", timeout=300)
    match = re.search(r"session ([0-9a-f]{32})", created["stdout"])
    if not match:
        return
    b.session = match.group(1)
    b.state_after_new = wait_state(b, cli, ("idle", "failed", "lost"))
    r("sessions", "sessions")
    r("sessions --json", "sessions", "--json")
    r("sessions --session", "sessions", "--session", "{SESSION}")
    r("sessions --session --json", "sessions", "--session", "{SESSION}", "--json")
    r("sessions --workspace", "sessions", "--workspace", "alpha")
    r("sessions --target", "sessions", "--target", "localhost")
    r("workspaces list", "workspaces", "list")
    r("transcript", "transcript", "--session", "{SESSION}")
    r("transcript --json", "transcript", "--session", "{SESSION}", "--json")
    r("usage", "usage", "--session", "{SESSION}")
    r("usage --json", "usage", "--session", "{SESSION}", "--json")
    r("usage --parent", "usage", "--parent", "{SESSION}")
    r("elicitations", "elicitations", "--session", "{SESSION}")
    r("diff", "diff", "--session", "{SESSION}")
    r("diff --json", "diff", "--session", "{SESSION}", "--json")
    r("notices", "notices", "--session", "{SESSION}")
    r("review status", "review", "status", "--session", "{SESSION}")
    r("review show", "review", "show", "--session", "{SESSION}")
    r("ui show", "ui", "show", "{SESSION}")
    r("wait (no turn)", "wait", "--session", "{SESSION}", "--timeout", "2", timeout=60)
    r("interrupt-turn (no turn)", "interrupt-turn", "--session", "{SESSION}")
    r("clear-queue (empty)", "clear-queue", "--session", "{SESSION}")
    r("stop-task --all (none)", "stop-task", "--session", "{SESSION}", "--all")
    r("stop-task unknown", "stop-task", "--session", "{SESSION}", "nosuchtask")
    r("respond unknown elicitation", "respond", "--session", "{SESSION}", "--elicitation", "nosuch", '{"action":"decline"}')
    r("put-file", "put-file", "--session", "{SESSION}", "--path", "notes/a.txt", "-", stdin=b"hello bbx\n")
    r("put-file exists", "put-file", "--session", "{SESSION}", "--path", "notes/a.txt", "-", stdin=b"again\n")
    r("put-file escape", "put-file", "--session", "{SESSION}", "--path", "../escape.txt", "-", stdin=b"x")
    r("fetch --stdout", "fetch", "--session", "{SESSION}", "--path", "notes/a.txt", "--stdout")
    r("fetch --ls", "fetch", "--session", "{SESSION}", "--path", "notes", "--ls")
    r("fetch --json", "fetch", "--session", "{SESSION}", "--path", "notes/a.txt", "--json")
    r("fetch missing", "fetch", "--session", "{SESSION}", "--path", "nosuch.txt")
    r("fetch escape", "fetch", "--session", "{SESSION}", "--path", "/etc/hostname")
    r("diff after put", "diff", "--session", "{SESSION}")
    r("diff path", "diff", "--session", "{SESSION}", "notes/a.txt")
    r("export patch", "export", "--session", "{SESSION}")
    r("export bundle", "export", "--session", "{SESSION}", "--kind", "bundle", "--out", "{ROOT}/work/out.bundle")
    r("set-config bad", "set-config", "--session", "{SESSION}", "nosuchoption", "x")
    r("move same target", "move", "--session", "{SESSION}", "--target", "localhost", "--dry-run")
    r("move-sources", "move-sources", "--session", "{SESSION}")
    r("upgrade-container", "upgrade-container", "--session", "{SESSION}")
    r("purge-untracked", "purge-untracked", "--session", "{SESSION}")
    r("events (2s)", "events", "--session", "{SESSION}", timeout=4)
    r("daemon status", "daemon", "status")
    r("daemon restart", "daemon", "restart", mj=mj["daemon"], timeout=180)
    b.wait_viewer(cli)
    b.daemon_exes.append(b.daemon_exe())
    b.state_after_restart = wait_state(b, cli, ("idle", "failed", "lost"))
    r("sessions after restart", "sessions")
    r("restart session", "restart", "--session", "{SESSION}", timeout=180)
    b.state_after_session_restart = wait_state(b, cli, ("idle", "failed", "lost"))
    r("sessions after session restart", "sessions")
    r("suspend --dry-run", "suspend", "--session", "{SESSION}", "--dry-run", timeout=180)
    r("suspend", "suspend", "--session", "{SESSION}", "--discard-untracked", timeout=300)
    b.state_after_suspend = wait_state(b, cli, ("suspended", "stopped", "failed", "lost"))
    r("sessions after suspend", "sessions")
    r("sessions --all after suspend", "sessions", "--all")
    r("sessions --session after suspend --json", "sessions", "--session", "{SESSION}", "--json")
    r("transcript after suspend", "transcript", "--session", "{SESSION}")
    r("suspend again", "suspend", "--session", "{SESSION}", timeout=180)
    r("resume", "resume", "--session", "{SESSION}", timeout=300)
    b.state_after_resume = wait_state(b, cli, ("idle", "failed", "lost"))
    r("sessions after resume", "sessions")
    r("fetch after resume", "fetch", "--session", "{SESSION}", "--path", "README.md", "--stdout")
    r("destroy", "destroy", "--session", "{SESSION}", timeout=300)
    deadline = time.monotonic() + 120
    while time.monotonic() < deadline:  # destruction finishes in the background
        listed = b.run("(wait) sessions", ["sessions", "--all", "--json"], mj=cli)
        b.results.pop()
        if '"id"' not in listed["stdout"]:
            break
        time.sleep(0.2)
    r("notices after destroy", "notices", "--session", "{SESSION}")
    r("sessions after destroy", "sessions", "--all")
    r("usage after destroy", "usage", "--session", "{SESSION}")
    r("transcript after destroy", "transcript", "--session", "{SESSION}")
    r("daemon stop", "daemon", "stop")


SCENARIOS = {"fresh": scenario_fresh, "config": scenario_config, "session": scenario_session}


def compare(out: pathlib.Path, builds: dict[str, Build], binaries: list[str]) -> int:
    rust, go = builds["rust"], builds["go"]
    differences = []
    lines = []
    for a, b in zip(rust.results, go.results):
        assert a["label"] == b["label"]
        na = {f: normalise(str(a[f]), rust, binaries) for f in ("code", "stdout", "stderr")}
        nb = {f: normalise(str(b[f]), go, binaries) for f in ("code", "stdout", "stderr")}
        if na != nb:
            differences.append(a["label"])
            lines.append("=" * 100)
            lines.append(f"{a['label']}: mj {' '.join(a['args'])}")
            for f in ("code", "stdout", "stderr"):
                if na[f] != nb[f]:
                    lines.append(f"--- {f}")
                    lines += list(difflib.unified_diff(na[f].splitlines(), nb[f].splitlines(), "rust", "go", lineterm="", n=2))
    # Files.
    for which in ("snapshot", "final"):
        fa = getattr(rust, which + "_files", None) or {}
        fb = getattr(go, which + "_files", None) or {}
        names_a = {normalise_name(n): n for n in fa}
        names_b = {normalise_name(n): n for n in fb}
        for name in sorted(set(names_a) | set(names_b)):
            ea, eb = fa.get(names_a.get(name, "")), fb.get(names_b.get(name, ""))
            if ea is None or eb is None:
                differences.append(f"file {name}")
                lines.append(f"FILE [{which}] {name}: only in {'rust' if eb is None else 'go'}")
                continue
            if ea["mode"] != eb["mode"]:
                differences.append(f"mode {name}")
                lines.append(f"FILE [{which}] {name}: mode rust {ea['mode']} go {eb['mode']}")
            ca = normalise(ea.get("content", ""), rust, binaries)
            cb = normalise(eb.get("content", ""), go, binaries)
            if ca != cb:
                differences.append(f"content {name}")
                lines.append(f"FILE [{which}] {name}: content differs")
                lines += list(difflib.unified_diff(ca.splitlines(), cb.splitlines(), "rust", "go", lineterm="", n=2))
    (out / "differences.txt").write_text("\n".join(lines) + "\n")
    print(f"steps: {len(rust.results)}  differing steps and files: {len(differences)}")
    for d in differences:
        print("  -", d)
    return len(differences)


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--rust", required=True)
    ap.add_argument("--go", required=True)
    ap.add_argument("--out", required=True)
    ap.add_argument("--scenario", default="fresh", choices=sorted(SCENARIOS))
    ap.add_argument("--worker-binary", help="MJ_WORKER_BINARY for the second run: the worker its daemon launches")
    ap.add_argument("--mixed", choices=["rust-cli-go-daemon", "go-cli-rust-daemon", "all-rust"],
                    help="run one instance with one build's CLI against the other build's daemon, and compare with the all-Rust run")
    args = ap.parse_args()
    out = pathlib.Path(args.out)
    if out.exists():
        shutil.rmtree(out)
    out.mkdir(parents=True)
    binaries = [args.rust, args.go]
    plan = {"rust": {"cli": args.rust, "daemon": args.rust}, "go": {"cli": args.go, "daemon": args.go}}
    if args.mixed == "rust-cli-go-daemon":
        plan["go"] = {"cli": args.rust, "daemon": args.go}
    elif args.mixed == "go-cli-rust-daemon":
        plan["go"] = {"cli": args.go, "daemon": args.rust}
    elif args.mixed == "all-rust":
        plan["go"] = {"cli": args.rust, "daemon": args.rust}
    builds = {}
    for name in ("rust", "go"):
        build = Build(name, plan[name]["cli"], out / name)
        build.snapshot = None
        if name == "go" and args.worker_binary:
            build.env["MJ_WORKER_BINARY"] = args.worker_binary
        builds[name] = build
        try:
            SCENARIOS[args.scenario](build, plan[name])
            build.snapshot_files = build.snapshot
        finally:
            listed = build.run("(cleanup) sessions", ["sessions", "--all", "--json"], mj=plan[name]["cli"])
            try:
                left = [s.get("id") or s.get("session_id") for s in json.loads(listed["stdout"]).get("sessions", [])]
            except ValueError:
                left = []
            for session in left:
                build.run("(cleanup) destroy", ["destroy", "--session", str(session)], mj=plan[name]["cli"], timeout=300)
            build.results = [x for x in build.results if not x["label"].startswith("(cleanup)")]
            build.stop_daemon(plan[name]["daemon"])
            build.results = [x for x in build.results if not x["label"].startswith("(cleanup)")]
            build.final_files = build.files()
            for line in build.leftovers():
                print(f"!! {name}: LEFTOVER {line}", flush=True)
        (out / f"{name}.json").write_text(json.dumps(build.results, indent=1))
        (out / f"{name}-files.json").write_text(json.dumps({"snapshot": build.snapshot_files, "final": build.final_files}, indent=1))
        states = {k: v for k, v in vars(build).items() if k.startswith("state_")}
        states["daemons"] = ["go" if "/go" in exe else "rust" if "/debug/" in exe else exe for exe in build.daemon_exes]
        print(f"{name}: {len(build.results)} steps in {sum(r['seconds'] for r in build.results):.0f}s {states}", flush=True)
    sys.exit(1 if compare(out, builds, binaries) else 0)


if __name__ == "__main__":
    main()
