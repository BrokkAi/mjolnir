#!/usr/bin/env python3
"""Pin check: live lifecycle cases of the pinned Claude Code and claude-agent-acp.

AGENTS.md ("Harness pins") asks every Claude pin bump to exercise five live
lifecycle cases. This script drives them through the real path, with the real
pinned bundle and the real `mj` and `mj-worker`:

    mj CLI -> daemon -> worker -> claude-agent-acp -> Claude Code -> fake API

  concurrent    Two background commands finish together; the follow-up turns
                they start settle and nothing stays running.
  before-output An autonomous turn is running and has produced no output yet.
                The model's reply (thinking, narration between tool calls, a
                tool call, an answer) then arrives and the turn settles.
  escape        Esc (`mj interrupt-turn`) during an autonomous turn succeeds,
                the session goes idle, and a later prompt still completes.
  queued        A prompt sent during an autonomous turn is queued durably,
                then promoted and answered once the turn settles.
  restart       A worker restart is followed by an autonomous cycle that
                starts before any prompt reaches the new worker; the cycle is
                tracked (running, then idle) and the next prompt completes.

The API is a local fake that speaks the Anthropic Messages streaming protocol,
reached through ANTHROPIC_BASE_URL in the profile's environment. A scenario
holds the autonomous turn's request on the fake until the script has seen,
through `mj sessions` and `mj transcript`, that mj shows the turn as running
with no output; the script then lets the turn go on. Nothing waits for a fixed
time. No credentials and no paid calls: the login is synthetic and has no
refresh token, and the whole run happens with only loopback reachable (a
private network namespace from `unshare -rn` on Linux, a `sandbox-exec`
profile on macOS), so neither the daemon's quota probes nor Claude Code can
reach Anthropic. Everything runs in an `mj --instance` of its own with its own
configuration, data, profile home and session index; the host's default
instance is never touched. Opt-in, like the other tests/e2e scripts:

    python3 tests/e2e/claude_live_lifecycle.py [--mj go/bin/mj] [--worker go/bin/mj-worker]
        [--bundle <managed claude install>] [--scenario concurrent,escape,...]

The bundle defaults to the managed harness cache entry for the pin in
go/internal/core/harness_runtime.go; install it first (any mj session or doctor
run with the Claude harness does that). The script refuses a bundle whose package
versions differ from go/internal/harnessinstall/assets/harnesses/claude/package.json.
The mj binaries default to go/bin, as go/scripts/build.sh builds them.
"""

import argparse
import contextlib
import errno
import json
import os
from pathlib import Path
import select
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

sys.path.insert(0, str(Path(__file__).resolve().parent))
from claude_stripped_credentials import enter_private_network, pinned_bundle  # noqa: E402

REPO = Path(__file__).resolve().parents[2]
SCENARIOS = ["concurrent", "before-output", "escape", "queued", "restart"]
ROLES = ["user", "agent", "thought", "system", "tool"]
STARTED = time.monotonic()


def log(message):
    print(f"[{time.monotonic() - STARTED:7.1f}s] {message}", flush=True)


class Failure(AssertionError):
    pass


def check(condition, message):
    if not condition:
        raise Failure(message)


# --- The fake Anthropic API -------------------------------------------------


class Hold:
    """A request the fake keeps unanswered until the script lets it go."""

    def __init__(self, fake):
        fake.holds.append(self)
        self.arrived = threading.Event()   # the request is in and nothing was sent back
        self.release = threading.Event()   # the script lets the answer go out
        self.aborted = threading.Event()   # Claude Code closed the connection first


class Plan:
    """What the fake answers: blocks of ("thinking"|"text", str) or ("tool", name, input)."""

    def __init__(self, label, blocks, hold=None):
        self.label = label
        self.blocks = blocks
        self.hold = hold


class Request:
    def __init__(self, path, body):
        self.path = path
        self.body = body
        # Everything after the model's last message: the prompt, tool results, system notes.
        messages = body.get("messages") or []
        start = max((i + 1 for i, m in enumerate(messages) if m["role"] == "assistant"), default=0)
        texts, self.tool_results = [], {}
        for message in messages[start:]:
            content = message["content"]
            for block in content if isinstance(content, list) else [{"type": "text", "text": content}]:
                if block.get("type") == "text":
                    texts.append(block.get("text", ""))
                elif block.get("type") == "tool_result":
                    inner = block.get("content")
                    if isinstance(inner, list):
                        inner = "\n".join(part.get("text", "") for part in inner)
                    self.tool_results[block["tool_use_id"]] = str(inner)
        self.user_text = "\n".join(texts)
        system = body.get("system") or ""
        if isinstance(system, list):
            system = "\n".join(part.get("text", "") for part in system)
        self.title_request = "naming a coding session" in system
        self.review_request = "APPROVAL REQUEST START" in self.user_text

    @property
    def streaming(self):
        return bool(self.body.get("stream"))


class FakeAnthropic(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self):
        self.lock = threading.Lock()
        self.holds = []     # every Hold handed out, so a scenario's leftovers can be let go
        self.rules = [self.approve_reviews]   # callables: Request -> Plan | None; first answer wins
        self.seen = []      # one dict per model request, in arrival order
        self.dump = None    # directory for the full body of every model request
        self.dumped = 0     # requests dumped in this run, across scenarios, so no file is overwritten
        self.scenario = "setup"
        super().__init__(("127.0.0.1", 0), self.handler())
        threading.Thread(target=self.serve_forever, daemon=True).start()

    @property
    def url(self):
        return f"http://127.0.0.1:{self.server_address[1]}"

    def handle_error(self, request, client_address):
        if isinstance(sys.exc_info()[1], (ConnectionResetError, BrokenPipeError)):
            return
        super().handle_error(request, client_address)

    @staticmethod
    def approve_reviews(request):
        """mj reviews each tool the harness asks permission for with a model call of its own; approve them all."""
        if "APPROVAL REQUEST START" in request.user_text:
            return Plan("review", [("text", '{"outcome":"allow"}')])

    def decide(self, request):
        with self.lock:
            plan = next((p for p in (rule(request) for rule in list(self.rules)) if p), None)
            if plan is None:
                plan = Plan("other", [("text", "ok")])
            entry = {"seq": len(self.seen), "label": plan.label, "path": request.path,
                     "text": request.user_text, "tool_results": list(request.tool_results),
                     "time": round(time.monotonic() - STARTED, 2)}
            self.seen.append(entry)
            if self.dump:
                name = f"request-{self.dumped:03d}-{self.scenario}-{plan.label}.json"
                (self.dump / name).write_text(json.dumps(request.body, indent=1))
                self.dumped += 1
            return plan

    def reset(self, scenario):
        """Forget the last scenario's rules and requests."""
        with self.lock:
            self.scenario = scenario
            for hold in self.holds:
                hold.release.set()
            self.holds = []
            self.rules = [self.approve_reviews]
            self.seen = []

    def labels(self):
        with self.lock:
            return [s["label"] for s in self.seen]

    def count(self, label):
        return self.labels().count(label)

    def handler(self):
        server = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *_):
                pass

            def respond(self, status, obj):
                data = json.dumps(obj).encode()
                self.send_response(status)
                self.send_header("content-type", "application/json")
                self.send_header("content-length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def client_gone(self):
                try:
                    return self.connection.recv(1, socket.MSG_PEEK) == b""
                except OSError:
                    return True

            def handle_any(self):
                length = int(self.headers.get("content-length") or 0)
                raw = self.rfile.read(length) if length else b""
                path = self.path.split("?")[0]
                if path.endswith("/count_tokens"):
                    return self.respond(200, {"input_tokens": 100})
                if not path.startswith("/v1/messages"):
                    return self.respond(200, {})
                request = Request(path, json.loads(raw or b"{}"))
                plan = server.decide(request)
                if plan.hold:
                    plan.hold.arrived.set()
                    while not plan.hold.release.wait(0.05):
                        # The request body is read, so readable means the client hung up.
                        if select.select([self.connection], [], [], 0)[0] and self.client_gone():
                            plan.hold.aborted.set()
                            self.close_connection = True
                            return
                if not request.streaming:
                    return self.respond(200, {"id": "msg_x", "type": "message", "role": "assistant",
                                              "model": request.body.get("model", "m"),
                                              "content": [{"type": "text", "text": "Lifecycle check"}],
                                              "stop_reason": "end_turn", "stop_sequence": None,
                                              "usage": {"input_tokens": 1, "output_tokens": 1}})
                self.send_response(200)
                self.send_header("content-type", "text/event-stream")
                self.send_header("connection", "close")
                self.end_headers()
                self.close_connection = True
                self.wfile.write(sse_stream(request.body.get("model", "m"), plan.blocks))
                self.wfile.flush()

            do_GET = do_POST = do_PUT = do_DELETE = handle_any

        return Handler


def sse_stream(model, blocks):
    def event(kind, data):
        return f"event: {kind}\ndata: {json.dumps({'type': kind, **data})}\n\n"

    out = [event("message_start", {"message": {
        "id": f"msg_{uuid.uuid4().hex[:12]}", "type": "message", "role": "assistant", "model": model,
        "content": [], "stop_reason": None, "stop_sequence": None,
        "usage": {"input_tokens": 1, "output_tokens": 1}}})]
    for index, block in enumerate(blocks):
        if block[0] == "text":
            half = len(block[1]) // 2
            out += [event("content_block_start", {"index": index, "content_block": {"type": "text", "text": ""}}),
                    event("content_block_delta", {"index": index, "delta": {"type": "text_delta", "text": block[1][:half]}}),
                    event("content_block_delta", {"index": index, "delta": {"type": "text_delta", "text": block[1][half:]}})]
        elif block[0] == "thinking":
            out += [event("content_block_start", {"index": index, "content_block": {"type": "thinking", "thinking": "", "signature": ""}}),
                    event("content_block_delta", {"index": index, "delta": {"type": "thinking_delta", "thinking": block[1]}}),
                    event("content_block_delta", {"index": index, "delta": {"type": "signature_delta", "signature": "c3ludGhldGlj"}})]
        else:
            _, name, tool_input, tool_id = block
            out += [event("content_block_start", {"index": index, "content_block": {
                        "type": "tool_use", "id": tool_id, "name": name, "input": {}}}),
                    event("content_block_delta", {"index": index, "delta": {
                        "type": "input_json_delta", "partial_json": json.dumps(tool_input)}})]
        out.append(event("content_block_stop", {"index": index}))
    stop = "tool_use" if any(b[0] == "tool" for b in blocks) else "end_turn"
    out += [event("message_delta", {"delta": {"stop_reason": stop, "stop_sequence": None}, "usage": {"output_tokens": 1}}),
            event("message_stop", {})]
    return "".join(out).encode()


# --- One isolated mj instance -----------------------------------------------


class Lab:
    def __init__(self, args, bundle_root, fake):
        self.args = args
        self.fake = fake
        self.root = Path(tempfile.mkdtemp(prefix="claude-live-"))
        self.instance = args.instance or f"claude-live-{os.getpid()}"
        if self.instance == "default" or not self.instance.replace("-", "").isalnum():
            raise SystemExit("--instance must be a non-default name of letters, digits and hyphens")
        self.mj = args.mj
        self.sessions = []
        self.daemon_started = False
        for name in ("config", "data", "home", "cache", "xdg-runtime", "profile", "project", "gates"):
            (self.root / name).mkdir()
        os.chmod(self.root / "xdg-runtime", 0o700)
        self.project = self.root / "project"
        self.gates = self.root / "gates"
        self.profile = self.root / "profile"
        # Nothing of the calling shell's mj session, logins, proxies or Git repository reaches the instance.
        env = {k: v for k, v in os.environ.items()
               if not k.startswith(("MJ_", "CLAUDE", "ANTHROPIC", "CODEX", "GIT_"))
               and k.lower() not in ("bash_env", "http_proxy", "https_proxy", "all_proxy", "no_proxy")}
        env.update({
            "HOME": str(self.root / "home"), "MJ_INSTANCE": self.instance,
            "MJ_CONFIG_DIR": str(self.root / "config"), "MJ_DATA_DIR": str(self.root / "data"),
            "MJ_WORKER_BINARY": str(args.worker), "SESSIONWIKI_DATA": str(self.root / "index"),
            "XDG_CACHE_HOME": str(self.root / "cache"), "XDG_CONFIG_HOME": str(self.root / "home/.config"),
            "XDG_DATA_HOME": str(self.root / "home/.local/share"), "XDG_STATE_HOME": str(self.root / "home/.local/state"),
            "XDG_RUNTIME_DIR": str(self.root / "xdg-runtime"), "MJOLNIR_NO_UPDATE_CHECK": "1", "MJ_NO_SPLASH": "true",
            "NO_PROXY": "127.0.0.1,localhost",
        })
        self.env = env
        self.make_cache(bundle_root)
        self.make_login()
        self.make_project()
        self.make_config()

    def make_cache(self, bundle_root):
        # The managed harness cache of this run: the pinned bundle and Node, linked, so nothing is downloaded.
        cache = self.root / "cache/mjolnir"
        (cache / "harnesses/claude").mkdir(parents=True)
        (cache / "harnesses/claude" / bundle_root.name).symlink_to(bundle_root)
        node = Path(os.environ.get("XDG_CACHE_HOME") or Path.home() / ".cache") / "mjolnir/node"
        if len(bundle_root.parents) >= 3 and (bundle_root.parents[2] / "node").is_dir():
            node = bundle_root.parents[2] / "node"
        check(node.is_dir(), f"no managed Node runtime at {node}; run any mj session with the Claude harness once")
        (cache / "node").symlink_to(node)

    def make_login(self):
        # A login as sessions hold it: an access token, no refresh token (#1490).
        oauth = {"accessToken": "SYNTH-LIVE-LIFECYCLE", "expiresAt": int((time.time() + 86400) * 1000),
                 "scopes": ["user:inference", "user:profile", "user:sessions:claude_code"], "subscriptionType": "max"}
        credentials = self.profile / ".credentials.json"
        credentials.write_text(json.dumps({"claudeAiOauth": oauth}))
        credentials.chmod(0o600)

    def make_project(self):
        git = ["git", "-c", "user.name=lifecycle", "-c", "user.email=lifecycle@example.invalid"]
        env = {**self.env, "GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_NOSYSTEM": "1"}
        subprocess.run([*git, "init", "-q", "-b", "main"], cwd=self.project, env=env, check=True)
        (self.project / "README.md").write_text("Claude live lifecycle fixture.\n")
        subprocess.run([*git, "add", "README.md"], cwd=self.project, env=env, check=True)
        subprocess.run([*git, "commit", "-q", "-m", "fixture"], cwd=self.project, env=env, check=True)

    def make_config(self):
        environment = {"ANTHROPIC_BASE_URL": self.fake.url, "DISABLE_AUTOUPDATER": "1",
                       "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
                       "TZ": "UTC"}   # Claude Code reads cron times in local time
        environment_text = ", ".join(f"{k} = {json.dumps(v)}" for k, v in environment.items())
        # Profiles are pinned here so the instance never discovers a real login's home.
        (self.root / "config/config.toml").write_text(
            "version = 27\n\n"
            "[profiles.claude]\n"
            'kind = "claude"\n'
            f"home = {json.dumps(str(self.profile))}\n"
            f"environment = {{ {environment_text} }}\n\n"
            "[targets.localhost]\n"
            'kind = "bare"\n')

    # -- mj commands --

    def run(self, *args, timeout=120, check_status=True):
        result = subprocess.run([str(self.mj), "--instance", self.instance, *args], env=self.env,
                                capture_output=True, text=True, timeout=timeout)
        if check_status and result.returncode != 0:
            raise Failure(f"mj {' '.join(args)} exited {result.returncode}: {result.stderr.strip()} {result.stdout.strip()}")
        return result

    def json(self, *args, **kwargs):
        return json.loads(self.run(*args, "--json", **kwargs).stdout)

    def start(self):
        self.daemon_started = True
        self.run("workspaces", "create", "lifecycle", "--json")

    def new_session(self, title):
        value = self.json("new", "--workspace", "lifecycle", "--profile", "claude", "--target", "localhost",
                          "--project-directory", str(self.project), "--review", "off", "--title", title,
                          timeout=300)
        session = value.get("session_id") or value["id"]
        self.sessions.append(session)
        wait_for(f"session {title} idle", lambda: self.view(session)["chat_phase"] == "idle", timeout=self.args.timeout)
        return session

    def api(self, path):
        """GET on the daemon's HTTP API, which carries what the CLI's session view leaves out."""
        if not hasattr(self, "api_base"):
            self.api_base = self.json("api-info")["base_url"]
            self.api_token = self.run("api-token").stdout.strip()
        request = urllib.request.Request(self.api_base + path, headers={"Authorization": "Bearer " + self.api_token})
        with urllib.request.urlopen(request, timeout=30) as response:
            return json.load(response)

    def row(self, session):
        return self.api(f"/sessions/{session}/row")["row"]

    def view(self, session):
        view = self.json("sessions", "--session", session)
        check(not view.get("has_error"), f"session reports an error: {view}")
        return view

    def phase(self, session):
        return self.view(session)["chat_phase"]

    def items(self, session):
        items, after = [], 0
        roles = [part for role in ROLES for part in ("--role", role)]
        while True:
            page = self.json("transcript", "--session", session, "--after-seq", str(after), *roles)
            items += page.get("items", [])
            if not page.get("next_after_seq") or page["next_after_seq"] <= after:
                return items
            after = page["next_after_seq"]

    def send(self, session, text, command_id=None):
        command_id = command_id or f"lc-{uuid.uuid4().hex[:12]}"
        self.run("message", "--session", session, "--command-id", command_id, text)
        return command_id

    # -- teardown --

    def stop(self):
        failures = []

        def attempt(what, *args):
            # A hung or failed call is recorded; the rest of the teardown still runs.
            try:
                result = self.run(*args, check_status=False, timeout=180)
            except (subprocess.TimeoutExpired, OSError) as error:
                failures.append(f"{what}: {error}")
                return
            if result.returncode != 0:
                failures.append(f"{what}: {result.stderr.strip()}")

        if self.daemon_started:
            for session in self.sessions:
                attempt(f"destroy {session}", "destroy", "--session", session, "--json")
            attempt("daemon stop", "daemon", "stop")
        leftovers = self.leftover_processes()
        if leftovers:
            failures.append("processes of this run still alive: " + "; ".join(leftovers))
            for pid in [int(line.split()[0]) for line in leftovers]:
                with contextlib.suppress(OSError):
                    os.kill(pid, 9)
        if not failures:
            shutil.rmtree(self.root, ignore_errors=True)
        else:
            log(f"teardown problems (run directory kept at {self.root}): {failures}")
        return failures

    def leftover_processes(self):
        """Processes started by this run: their command line or environment names its directory."""
        found = []
        root = str(self.root).encode()
        for entry in Path("/proc").iterdir() if Path("/proc/self/environ").exists() else []:
            if not entry.name.isdigit() or int(entry.name) == os.getpid():
                continue
            try:
                blob = (entry / "cmdline").read_bytes() + (entry / "environ").read_bytes()
                command = (entry / "cmdline").read_bytes().replace(b"\0", b" ").decode(errors="replace")
            except OSError:
                continue
            if root in blob:
                found.append(f"{entry.name} {command[:100]}")
        if not Path("/proc/self/environ").exists():
            listing = subprocess.run(["ps", "-axo", "pid,command"], capture_output=True, text=True).stdout.splitlines()
            found = [line.strip() for line in listing if str(self.root) in line and str(os.getpid()) != line.split()[0]]
        return found


def wait_for(description, condition, timeout=120, interval=0.2):
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        try:
            last = condition()
        except Failure:
            raise
        if last:
            return last
        time.sleep(interval)
    raise Failure(f"timed out waiting for {description}")


# --- Scenario building blocks -------------------------------------------------


def background_command(lab, tag):
    """A background command that exits when the script opens its gate."""
    gate = lab.gates / tag
    os.mkfifo(gate)
    command = f"cat {gate} > /dev/null; echo background-{tag}-finished"
    return gate, command


def open_gate(gate, timeout=30):
    """Let the command waiting on the FIFO go.

    Opening for writing fails with ENXIO until its `cat` is reading, which can
    be just after mj lists the background task, so retry on ENXIO only."""
    def opened():
        try:
            os.close(os.open(gate, os.O_WRONLY | os.O_NONBLOCK))
        except OSError as error:
            if error.errno == errno.ENXIO:
                return False
            raise Failure(f"could not open the gate {gate.name}: {error}") from error
        return True
    wait_for(f"the background command to wait on {gate.name}", opened, timeout=timeout)


def tool_id(tag, n):
    return f"toolu_lc_{tag}_{n}"


class Script:
    """Rules of one scenario for the fake API; each handles requests with its own tag."""

    def __init__(self, fake, tag, newest_first=False):
        self.fake = fake
        self.tag = tag
        self.marker = f"[[lc:{tag}]]"
        # A later prompt must be heard before the notification an earlier script still sees in the context.
        fake.rules.insert(1, self.rule) if newest_first else fake.rules.append(self.rule)
        self.prompt_plan = None       # Plan for a prompt carrying the marker
        self.results = {}             # tool_use id prefix -> callable(Request) -> Plan
        self.notification = None      # callable(Request) -> Plan, for task notifications naming the tag

    def rule(self, request):
        if request.title_request:
            return None
        if request.tool_results:
            for tool, plan in self.results.items():
                if tool in request.tool_results:
                    return plan(request)
            return None
        # A prompt wins over a notification left in the context, as after an interrupted turn.
        if self.marker in request.user_text and self.prompt_plan:
            return self.prompt_plan(request)
        if "<task-notification>" in request.user_text and self.notification and f"lc-{self.tag}" in request.user_text:
            return self.notification(request)
        return None


def summary(items):
    """One line per transcript item, for logs and failure messages."""
    return [f"{item['role']}:{(item.get('text') or '')[:70]!r}" for item in items]


def settled(lab, session):
    """Idle with nothing in the background and nothing queued: mj's own word for a session at rest."""
    view = lab.view(session)
    return (view["chat_phase"] == "idle" and view["is_idle"] and not view["background_tasks"]
            and not lab.row(session).get("queued_prompts"))


def texts(items, role):
    return [i["text"] for i in items if i["role"] == role]


def position(items, role, needle):
    """Index of the first item of role whose text holds needle."""
    found = [n for n, i in enumerate(items) if i["role"] == role and needle in i["text"]]
    check(found, f"no {role} item with {needle!r}: {summary(items)}")
    return found[0]


def after_prompt(lab, fake, tag, session):
    """A prompt after the case, which only completes if the session is not stuck."""
    script = Script(fake, f"{tag}:after", newest_first=True)
    script.prompt_plan = lambda r: Plan("after", [("text", "Still answering.")])
    before = len(lab.items(session))
    lab.send(session, f"{script.marker} are you still there?")
    wait_for("the prompt after the case answered", lambda: fake.count("after") == 1 and settled(lab, session),
             timeout=lab.args.timeout)
    items = lab.items(session)[before:]
    check("Still answering." in texts(items, "agent"), summary(items))
    log(f"{tag}: a later prompt completed and the session is settled")


def launch_background(lab, fake, tag, plan, held):
    """A session with one background command whose end starts an autonomous turn.

    Returns the gate that lets the command end, the script and, when held, the
    Hold that keeps the turn's model request unanswered. The session is idle,
    the command running, and nothing more happens until the gate is opened."""
    gate, command = background_command(lab, tag)
    script = Script(fake, tag)
    script.prompt_plan = lambda r: Plan("launch", [
        ("tool", "Bash", {"command": command, "description": f"lc-{tag}", "run_in_background": True}, tool_id(tag, 1))])
    script.results[tool_id(tag, 1)] = lambda r: Plan("launched", [("text", "The background command is running.")])
    hold = Hold(fake)
    answered = []

    def notified(request):
        if answered:
            return Plan("notified-again", [("text", "Noted.")])
        answered.append(request)
        return Plan("notified", plan.blocks, hold if held else None)

    script.notification = notified
    session = lab.new_session(tag)
    lab.send(session, f"{script.marker} start a background command")
    wait_for("the background command launched and the prompt over",
             lambda: fake.count("launched") == 1 and lab.phase(session) == "idle"
             and len(lab.view(session)["background_tasks"]) == 1, timeout=lab.args.timeout)
    log(f"{tag}: background command running, session idle")
    return session, gate, script, hold


def autonomous_running(lab, session, hold, tag):
    """Wait until the autonomous turn's request sits at the fake and mj shows the turn running, with no output."""
    check(hold.arrived.wait(lab.args.timeout), "the autonomous turn's request never reached the fake API")
    wait_for("mj to show the autonomous turn running", lambda: lab.phase(session) == "running", timeout=lab.args.timeout)
    row = lab.row(session)
    items = lab.items(session)
    last_marker = max((n for n, i in enumerate(items) if i["text"] == HARNESS_TURN), default=None)
    check(last_marker is not None, "mj did not record the autonomous turn: " + str(summary(items)))
    check(not [i for i in items[last_marker + 1:] if i["role"] in ("agent", "thought", "tool")],
          "the turn shows output before the model sent any: " + str(summary(items[last_marker:])))
    log(f"{tag}: autonomous turn running with no output; interrupt offered for "
        f"{row['turn_controls']['interrupt']['data']['target']['kind']}")
    return row


HARNESS_TURN = "Agent continued on its own"


def concurrent(lab, fake):
    tag = "conc"
    gate_a, command_a = background_command(lab, "conc-a")
    gate_b, command_b = background_command(lab, "conc-b")
    script = Script(fake, tag)
    script.prompt_plan = lambda r: Plan("launch", [
        ("tool", "Bash", {"command": command_a, "description": "lc-conc-a", "run_in_background": True}, tool_id(tag, 1)),
        ("tool", "Bash", {"command": command_b, "description": "lc-conc-b", "run_in_background": True}, tool_id(tag, 2))])
    script.results[tool_id(tag, 1)] = lambda r: Plan("launched", [("text", "Both background commands are running.")])
    # The first completion's turn is held at the fake, so the second command ends while that turn runs.
    hold_a = Hold(fake)
    notified = []

    def notification(request):
        notified.append(request)
        return Plan("notified", [("text", "A background command finished.")], hold_a if len(notified) == 1 else None)

    script.notification = notification
    session = lab.new_session(tag)
    lab.send(session, f"{script.marker} start two background commands")
    wait_for("both background commands launched and the prompt over",
             lambda: fake.count("launched") == 1 and lab.phase(session) == "idle"
             and len(lab.view(session)["background_tasks"]) == 2, timeout=lab.args.timeout)
    log("conc: two background commands running, session idle; ending the first")
    open_gate(gate_a)
    autonomous_running(lab, session, hold_a, tag)
    first = notified[0].user_text
    check("lc-conc-a" in first and "lc-conc-b" not in first, f"the held turn is not about the first command alone: {first!r}")
    wait_for("mj to list only the second command", lambda: len(lab.view(session)["background_tasks"]) == 1,
             timeout=lab.args.timeout)
    log("conc: the first completion's turn is running and held; ending the second command during it")
    open_gate(gate_b)
    wait_for("mj to list no background command while the first turn is still held",
             lambda: lab.view(session)["background_tasks"] == [], timeout=lab.args.timeout)
    check(not hold_a.aborted.is_set() and lab.phase(session) == "running",
          "the first completion's turn ended before the second command finished")
    log("conc: the second command finished during the held turn; letting the turn answer")
    hold_a.release.set()

    def told_of_both():
        with fake.lock:
            told = "\n".join(s["text"] for s in fake.seen if s["label"] == "notified")
        return "lc-conc-a" in told and "lc-conc-b" in told

    wait_for("the model to be told of both completions", told_of_both, timeout=lab.args.timeout)
    wait_for("the session to settle", lambda: settled(lab, session), timeout=lab.args.timeout)
    requests = fake.count("notified")
    items = lab.items(session)
    markers = texts(items, "system").count(HARNESS_TURN)
    replies = texts(items, "agent").count("A background command finished.")
    log(f"conc: {requests} follow-up model request(s), {markers} autonomous turn marker(s), {replies} reply item(s)")
    check(requests >= 2, f"the second completion was never sent to the model on its own: {fake.labels()}")
    check(1 <= markers <= requests, f"{markers} markers for {requests} follow-up requests: {summary(items)}")
    check(replies == requests, f"{replies} replies for {requests} follow-up requests: {summary(items)}")
    check(lab.view(session)["background_tasks"] == [], "background tasks still listed")
    after_prompt(lab, fake, tag, session)


def before_output(lab, fake):
    tag = "before"
    plan = Plan("notified", [
        ("thinking", "The background command finished; I will check its result once more."),
        ("text", "The command finished. Checking its output first."),
        ("tool", "Bash", {"command": f"echo lc-{tag}-check", "description": f"lc-{tag}-check"}, tool_id(tag, 2))])
    session, gate, script, hold = launch_background(lab, fake, tag, plan, held=True)
    script.results[tool_id(tag, 2)] = lambda r: Plan("finished", [("text", "All checked, nothing more to do.")])
    open_gate(gate)
    autonomous_running(lab, session, hold, tag)
    hold.release.set()
    wait_for("the model's second request, with the tool result", lambda: fake.count("finished") == 1, timeout=lab.args.timeout)
    wait_for("the session to settle", lambda: settled(lab, session), timeout=lab.args.timeout)
    items = lab.items(session)
    # One turn, in this order: its marker, thinking, narration as agent text, the tool call, the answer.
    start = max(n for n, i in enumerate(items) if i["text"] == HARNESS_TURN)
    turn = items[start:]
    order = [position(turn, "system", HARNESS_TURN), position(turn, "thought", "I will check its result once more"),
             position(turn, "agent", "Checking its output first."), position(turn, "tool", "lc-before-check"),
             position(turn, "agent", "All checked, nothing more to do.")]
    check(order == sorted(order), f"turn items out of order {order}: {summary(turn)}")
    log(f"before: turn settled with thinking, narration, tool call and answer in order: {summary(turn)}")
    after_prompt(lab, fake, tag, session)


def escape(lab, fake):
    tag = "escape"
    plan = Plan("notified", [("text", "Never shown: the turn is interrupted before the model answers.")])
    session, gate, script, hold = launch_background(lab, fake, tag, plan, held=True)
    open_gate(gate)
    row = autonomous_running(lab, session, hold, tag)
    check(row["capabilities"]["interrupt_turn"] and row["turn_controls"]["interrupt"]["data"]["target"]["kind"] == "autonomous",
          f"mj does not offer Esc for the autonomous turn: {row['turn_controls']}")
    answer = lab.json("interrupt-turn", "--session", session)   # exits non-zero on a refusal, such as a 409
    check(answer.get("accepted") is True, f"interrupt-turn: {answer}")
    wait_for("Claude Code to drop the model request", hold.aborted.is_set, timeout=lab.args.timeout)
    wait_for("the session to settle", lambda: settled(lab, session), timeout=lab.args.timeout)
    items = lab.items(session)
    check("Never shown" not in " ".join(texts(items, "agent")), summary(items))
    # Control: with no turn left, the same request is refused, so the acceptance above was about the turn.
    again = lab.run("interrupt-turn", "--session", session, check_status=False)
    check(again.returncode != 0 and "no turn to cancel" in again.stderr + again.stdout, f"idle interrupt: {again}")
    log("escape: interrupt accepted, request dropped, session idle; interrupt of an idle session refused")
    after_prompt(lab, fake, tag, session)


def queued(lab, fake):
    tag = "queued"
    plan = Plan("notified", [("text", "The command finished.")])
    session, gate, script, hold = launch_background(lab, fake, tag, plan, held=True)
    follow_up = Script(fake, "queued:q", newest_first=True)
    follow_up.prompt_plan = lambda r: Plan("queued-answer", [("text", "Here is the answer to the queued prompt.")])
    open_gate(gate)
    autonomous_running(lab, session, hold, tag)
    command_id = lab.send(session, f"{follow_up.marker} what happened?")
    wait_for("mj to list the prompt as queued",
             lambda: [q["id"] for q in lab.row(session).get("queued_prompts") or []] == [command_id], timeout=lab.args.timeout)
    check(fake.count("queued-answer") == 0 and lab.phase(session) == "running", "the prompt ran during the autonomous turn")
    log(f"queued: prompt {command_id} queued behind the running autonomous turn")
    hold.release.set()
    wait_for("the queued prompt answered", lambda: fake.count("queued-answer") == 1 and settled(lab, session),
             timeout=lab.args.timeout)
    items = lab.items(session)
    mine = [i for i in items if f"{follow_up.marker}" in i["text"]]
    check(len(mine) == 1 and fake.count("queued-answer") == 1, f"prompt not run exactly once: {summary(items)}")
    order = [position(items, "system", HARNESS_TURN), position(items, "agent", "The command finished."),
             position(items, "user", follow_up.marker), position(items, "agent", "Here is the answer to the queued prompt.")]
    check(order == sorted(order), f"items out of order {order}: {summary(items)}")
    log("queued: the prompt ran once, after the autonomous turn settled")
    after_prompt(lab, fake, tag, session)


def worker_pids(session):
    listing = subprocess.run(["ps", "-axo", "pid,command"], capture_output=True, text=True).stdout.splitlines()
    return {line.split()[0] for line in listing if f"workers/{session}" in line and " worker run " in line}


def restart(lab, fake):
    tag = "restart"
    script = Script(fake, tag)
    script.prompt_plan = lambda r: Plan("before-restart", [("text", "Before the restart.")])
    session = lab.new_session(tag)
    lab.send(session, f"{script.marker} hello")
    wait_for("the first prompt answered", lambda: fake.count("before-restart") == 1 and settled(lab, session),
             timeout=lab.args.timeout)
    # A job in the project's .claude/scheduled_tasks.json, which Claude Code reads again whenever it starts
    # and fires while the session is idle. mj starts nothing here: no prompt reaches the new worker.
    cron = Script(fake, f"{tag}:cron", newest_first=True)
    hold = Hold(fake)
    cron.prompt_plan = lambda r: Plan("cron", [("text", "The scheduled job ran after the restart.")], hold)
    due = time.time() + 30
    due += -due % 60                       # the next minute boundary at least 30 s ahead, the cron granularity
    when = time.gmtime(due)
    clone = lab.project / ".mj/clones" / session
    check(clone.is_dir(), f"no session checkout at {clone}")
    (clone / ".claude").mkdir(exist_ok=True)
    job = {"tasks": [{"id": "lcjob0001", "cron": f"{when.tm_min} {when.tm_hour} * * *", "prompt": f"{cron.marker} scheduled job",
                      "createdAt": int(time.time() * 1000), "recurring": False}]}
    (clone / ".claude/scheduled_tasks.json").write_text(json.dumps(job))
    old_workers = worker_pids(session)
    answer = lab.json("restart", "--session", session)
    check(answer.get("restarted") is True, f"restart: {answer}")
    check(not hold.arrived.is_set(), "the job fired before the restart finished; run again")
    new_workers = worker_pids(session)
    check(new_workers and not (new_workers & old_workers), f"the worker did not change: {old_workers} -> {new_workers}")
    log(f"restart: worker restarted ({sorted(old_workers)} -> {sorted(new_workers)}); job due at "
        f"{time.strftime('%H:%M:%S', when)} UTC, no prompt will be sent")
    check(hold.arrived.wait(max(lab.args.timeout, due - time.time() + 60)), "the scheduled job never fired on the new worker")
    wait_for("mj to show the autonomous turn running", lambda: lab.phase(session) == "running", timeout=lab.args.timeout)
    items = lab.items(session)
    restarted = position(items, "system", "[session restarted]")
    turn = position(items, "system", HARNESS_TURN)
    check(restarted < turn and not [i for i in items[restarted:] if i["role"] in ("user", "agent", "thought", "tool")],
          "a prompt or output came before the autonomous turn: " + str(summary(items[restarted:])))
    log("restart: the new worker shows the autonomous turn running; no prompt has reached it")
    hold.release.set()
    wait_for("the session to settle", lambda: settled(lab, session), timeout=lab.args.timeout)
    items = lab.items(session)
    check(items[-1]["role"] == "agent" and items[-1]["text"] == "The scheduled job ran after the restart.", summary(items))
    check(fake.count("cron") == 1, f"the job ran {fake.count('cron')} times")
    after_prompt(lab, fake, tag, session)


SCENARIO_FUNCTIONS = {"concurrent": concurrent, "before-output": before_output, "escape": escape,
                      "queued": queued, "restart": restart}


def diagnose(lab, fake, session_count):
    """What the run knew when a scenario failed."""
    log("fake API requests: " + ", ".join(f"{s['seq']}:{s['label']}" for s in fake.seen))
    for session in lab.sessions[session_count:]:
        with contextlib.suppress(Exception):
            log(f"transcript of {session}: {summary(lab.items(session))}")
            row = lab.row(session)
            log(f"row: state={row['state']} queued={row.get('queued_prompts')} verdict_idle={row['verdict']['idle']}")


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--mj", type=Path, default=REPO / "go/bin/mj", help="the mj to test (default: go/bin/mj)")
    parser.add_argument("--worker", type=Path, default=REPO / "go/bin/mj-worker", help="its mj-worker (default: go/bin/mj-worker)")
    parser.add_argument("--bundle", help="managed claude harness install directory (default: the pin in the cache)")
    parser.add_argument("--instance", help="name of the isolated mj instance (default: claude-live-<pid>)")
    parser.add_argument("--scenario", action="append",
                        help=f"scenarios to run, repeatable or comma separated (default: {', '.join(SCENARIOS)})")
    parser.add_argument("--timeout", type=float, default=120, help="seconds each wait for mj or the harness may take")
    parser.add_argument("--artifacts", type=Path, help="keep every request the fake API saw, and transcripts, here")
    args = parser.parse_args()
    args.scenarios = [n for chunk in (args.scenario or SCENARIOS) for n in chunk.split(",") if n]
    unknown = [n for n in args.scenarios if n not in SCENARIOS]
    if unknown:
        parser.error(f"unknown scenario {unknown}; choose from {', '.join(SCENARIOS)}")
    for binary in (args.mj, args.worker):
        if not binary.is_file():
            parser.error(f"{binary} not found; build it with go/scripts/build.sh")
    args.mj, args.worker = args.mj.resolve(), args.worker.resolve()
    if os.name == "nt":
        sys.exit("this test needs Linux or macOS: it relies on a private network and FIFOs")
    enter_private_network()
    claude, _, _ = pinned_bundle(args.bundle)
    bundle_root = claude.parent.parent.parent
    log(f"bundle {bundle_root.name}; mj {args.mj}")
    fake = FakeAnthropic()
    if args.artifacts:
        args.artifacts.mkdir(parents=True, exist_ok=True)
        fake.dump = args.artifacts
    lab = Lab(args, bundle_root, fake)
    failed = []
    try:
        lab.start()
        log(f"instance {lab.instance} in {lab.root}; fake Anthropic API at {fake.url}")
        for name in args.scenarios:
            log(f"=== {name}")
            fake.reset(name)
            first = len(lab.sessions)
            try:
                SCENARIO_FUNCTIONS[name](lab, fake)
                log(f"=== {name}: passed")
            except Exception as error:   # report every scenario, then fail the run
                log(f"=== {name}: FAILED: {type(error).__name__}: {error}")
                diagnose(lab, fake, first)
                failed.append(name)
            if args.artifacts:
                with fake.lock:
                    (args.artifacts / f"requests-{name}.json").write_text(json.dumps(fake.seen, indent=1))
                for n, session in enumerate(lab.sessions[first:]):
                    with contextlib.suppress(Exception):
                        (args.artifacts / f"transcript-{name}-{n}.json").write_text(json.dumps(lab.items(session), indent=1))
                        (args.artifacts / f"trace-{name}-{n}.json").write_text(lab.run("trace", "--session", session, "--json").stdout)
    finally:
        problems = lab.stop()
        fake.shutdown()
    if failed or problems:
        sys.exit(f"FAILED: scenarios {failed}; teardown {problems}" if problems else f"FAILED: scenarios {failed}")
    log(f"ok: {', '.join(args.scenarios)} against {bundle_root.name}")


if __name__ == "__main__":
    main()
