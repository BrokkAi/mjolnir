#!/usr/bin/env python3
"""Pin check: Mjolnir's DSH home patch and staged files work with the pinned DSH.

Mjolnir writes `<dsh-home>/cordis.patch.yml` for every dsh-acp session
(`configureDshHomePatch` in go/internal/worker/worker_runtime_subagents.go)
with the text of `DshSessionHomePatch` (go/internal/core/harness_runtime.go):
the `agent-instructions` row with a larger budget, and the `DshNativeSubagentPluginRows` disabled for
a session that must not delegate natively. The home patch is DSH's supported
deployment seam and applies after every bundle layer of the `sdk` profile
dsh-acp boots. This script checks against the pinned dsh-acp and its pinned
DSH runtime that

  1. every id in DshNativeSubagentPluginRows exists as a row in the
     composed `sdk` profile (`dsh --profile sdk --dump-config`);
  2. with the exact patch text Mjolnir writes, every row ends up
     `disabled: true`, the dump credits the home file with the change, and DSH
     prints no warning about a patch entry that matches no row;
  3. without the suppression the rows stay enabled;
  4. over ACP through the real dsh-acp, the suppressed session's first model
     request carries no "root agent" identity text and none of the
     send_message/list_agents/wait_agent/subagent/subagent_fork/workflow
     tools, while the other session carries the identity and the tools;
  5. an `AGENTS.md` of DshACPInstructionsLimit bytes in `<dsh-home>` reaches
     the model whole beside an equally long `~/.agents/AGENTS.md`, and so does
     a skill in `<dsh-home>/skills`, while text beside `<dsh-home>` or in an
     ACP system prompt does not (`StagedUserPath` and `DeliveredByStaging`);
  6. DSH applies a person's own `profiles/sdk/cordis.patch.yml` before the home
     patch and replaces a row's whole config, so the home patch Mjolnir writes
     for one (`DshSessionHomePatch`) leaves the plugin loaded with the person's
     settings, and the staged `AGENTS.md` still arrives whole, also when the
     person's lists of instruction files do not name it.

The row ids and the patch text come from go/internal/core/harness_runtime.go,
not from a copy here, so an edit there fails this check. No login, quota, or
network: `DEEPSEEK_BASE_URL` points at a local fake Messages API that records
each request and answers one text block, so the composition under test is
DSH's alone. Opt-in, like the other tests/e2e scripts; run it whenever the
dsh-acp pin changes:

    python3 tests/e2e/dsh_native_subagent_patch.py [--dsh-acp <package dir or bin>]
"""

import argparse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import queue
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time

REPO = Path(__file__).resolve().parents[2]
RUNTIME_GO = REPO / "go/internal/core/harness_runtime.go"
# A person's SDK patch, and the home patch Mjolnir writes for it. The Go test
# TestTheDshHomePatchKeepsThePersonsInstructionSettingsGolden keeps them equal
# to what the code does.
PERSONAL_PATCH = REPO / "go/internal/core/testdata/dsh_home_patch/personal.yml"
PERSONAL_HOME_PATCH = REPO / "go/internal/core/testdata/tests/golden/dsh-session-home-patch.txt"

# The delegation tool names the disabled rows register: send_message,
# list_agents and wait_agent come from tool-subagent-control, subagent from
# tool-subagent, subagent_fork from tool-subagent-fork, workflow from
# tool-workflow.
NATIVE_TOOL_NAMES = {"send_message", "list_agents", "wait_agent", "subagent", "subagent_fork", "workflow"}

ROOT_IDENTITY = 'You are the root agent. Your name is "lead".'


def pin_source() -> str:
    return RUNTIME_GO.read_text()


def pinned_dsh_acp_version(source: str) -> str:
    match = re.search(r'^\s*DshACPVersion\s*=\s*"([^"]+)"$', source, re.M)
    if not match:
        raise SystemExit(f"DshACPVersion not found in {RUNTIME_GO}")
    return match.group(1)


def pinned_dsh_acp_install_id(source: str) -> str:
    harness = re.search(r"case HarnessKindDsh:\s*return HarnessPin\{(.*?)\}\n", source, re.S)
    if not harness:
        raise SystemExit(f"HarnessKindDsh pin not found in {RUNTIME_GO}")
    match = re.search(r'InstallID:\s*"([^"]+)"', harness.group(1))
    if not match:
        raise SystemExit(f"DSH InstallID not found in {RUNTIME_GO}")
    return match.group(1)


def native_subagent_rows(source: str) -> list[str]:
    match = re.search(r"var DshNativeSubagentPluginRows = \[\]string\{(.*?)\n\}", source, re.S)
    if not match:
        raise SystemExit(f"DshNativeSubagentPluginRows not found in {RUNTIME_GO}")
    rows = re.findall(r'"([^"]+)"', match.group(1))
    if not rows:
        raise SystemExit("DshNativeSubagentPluginRows parsed empty")
    return rows


# One interpreted Go string literal; the group is its text between the quotes.
GO_STRING = r'"((?:[^"\\\n]|\\.)*)"'


def unescape_go_string(literal: str) -> str:
    return literal.replace("\\n", "\n").replace('\\"', '"').replace("\\\\", "\\")


def instructions_limit(source: str) -> int:
    match = re.search(r"^const DshACPInstructionsLimit = (\d+) \* (\d+)$", source, re.M)
    if not match:
        raise SystemExit(f"DshACPInstructionsLimit not found in {RUNTIME_GO}")
    return int(match.group(1)) * int(match.group(2))


def mjolnir_patch(source: str, rows: list[str], suppress: bool) -> str:
    """The text `DshSessionHomePatch` builds, from the same source."""
    factor = re.search(r"^const DshInstructionsBudget = (\d+) \* DshACPInstructionsLimit$", source, re.M)
    budget = re.search(rf"patch := fmt\.Sprintf\({GO_STRING}, DshInstructionsBudget\)", source)
    if not factor or not budget or budget.group(1).count("%") != 1:
        raise SystemExit("the instruction budget in DshSessionHomePatch was not found")
    patch = unescape_go_string(budget.group(1)).replace(
        "%d", str(int(factor.group(1)) * instructions_limit(source)))
    if not suppress:
        return patch
    function = re.search(r"\nfunc DshNativeSubagentsPatch\(\).*?\n\}\n", source, re.S)
    if not function:
        raise SystemExit(f"DshNativeSubagentsPatch not found in {RUNTIME_GO}")
    body = function.group(0)
    # The header is one string literal or several joined with `+`.
    match = re.search(r"patch\.WriteString\((.*?)\)\n", body, re.S)
    if not match or not re.fullmatch(rf"\s*{GO_STRING}(\s*\+\s*{GO_STRING})*\s*", match.group(1)):
        raise SystemExit("the patch header in DshNativeSubagentsPatch was not found")
    header = "".join(unescape_go_string(part) for part in re.findall(GO_STRING, match.group(1)))
    format_match = re.search(rf"fmt\.Fprintf\(&patch, {GO_STRING}, id\)", body)
    if not format_match or format_match.group(1) != "- id: %s\\n  disabled: true\\n":
        raise SystemExit("the row format in DshNativeSubagentsPatch changed")
    return patch + header + "".join(f"- id: {row}\n  disabled: true\n" for row in rows)


def clean_env(**overrides: str) -> dict:
    env = {key: value for key, value in os.environ.items()
           if not key.startswith(("DSH_", "DEEPSEEK_"))}
    env.update(overrides)
    return env


def default_dsh_acp(pin: str, install_id: str) -> Path:
    """Find the pinned package in managed, baked, or legacy npx installations."""
    cache = Path(os.environ.get("XDG_CACHE_HOME") or Path.home() / ".cache")
    managed_package = cache / "mjolnir/harnesses/dsh" / install_id / "node_modules/@brokkai/dsh-acp"
    baked_package = Path("/opt/mj-harnesses/harnesses/dsh") / install_id / "node_modules/@brokkai/dsh-acp"
    packages = [managed_package, baked_package]
    packages.extend(sorted(Path.home().glob(".npm/_npx/*/node_modules/@brokkai/dsh-acp")))
    for package in packages:
        try:
            version = json.loads((package / "package.json").read_text())["version"]
        except (OSError, json.JSONDecodeError, KeyError):
            continue
        if version == pin:
            return package
    raise SystemExit(
        f"no installed @brokkai/dsh-acp matches the pin {pin}; checked managed cache "
        f"{managed_package}, baked image path {baked_package}, and ~/.npm/_npx; "
        f"pass --dsh-acp with a package directory, managed install root, or launcher path")


def dsh_acp_launcher(candidate: Path) -> Path:
    """Accept a package directory, managed install root, or launcher path."""
    if candidate.is_dir():
        managed_launcher = candidate / "node_modules/@brokkai/dsh-acp/bin/dsh-acp.cjs"
        if managed_launcher.is_file():
            return managed_launcher
        return candidate / "bin/dsh-acp.cjs"
    return candidate


def resolve_dsh_js(node: str, dsh_acp_bin: Path) -> Path:
    """The pinned DSH entry point, resolved the way dsh-acp's launcher does."""
    script = (
        "const {createRequire}=require('node:module');"
        "console.log(createRequire(process.argv[1]).resolve('@deepseek-ai/dsh/package.json'))"
    )
    result = subprocess.run([node, "-e", script, str(dsh_acp_bin)],
                            capture_output=True, text=True)
    if result.returncode != 0:
        raise SystemExit(f"could not resolve @deepseek-ai/dsh from {dsh_acp_bin}: {result.stderr.strip()}")
    dsh_js = Path(result.stdout.strip()).parent / "lib/bin.js"
    if not dsh_js.is_file():
        raise SystemExit(f"@deepseek-ai/dsh has no lib/bin.js at {dsh_js}")
    return dsh_js


class CompositionRow:
    def __init__(self):
        self.disabled = False
        self.section = ""


def run_dump(node: str, dsh_js: Path, home: Path) -> dict[str, CompositionRow]:
    """The composed `sdk` profile's rows, from `dsh --dump-config`."""
    result = subprocess.run(
        [node, str(dsh_js), "--profile", "sdk", "--dump-config"],
        capture_output=True, text=True, timeout=180,
        env=clean_env(DSH_HOME=str(home)))
    if result.returncode != 0:
        raise SystemExit(f"dsh --dump-config failed:\n{result.stderr}")
    patch_warning = re.search(r'patch: entry .* not found', result.stderr)
    if patch_warning:
        raise SystemExit(f"DSH warned about the home patch: {patch_warning.group(0)}\n{result.stderr}")
    rows: dict[str, CompositionRow] = {}
    row = None
    section = ""
    for line in result.stdout.splitlines():
        if line.startswith("# == "):
            section = line[len("# == "):]
            row = None
            continue
        id_match = re.match(r"- id: (\S+)\s*$", line)
        if id_match:
            row = CompositionRow()
            row.section = section
            rows.setdefault(id_match.group(1), row)
            continue
        if line and not line.startswith(" "):
            row = None
            continue
        if row is not None and line == "  disabled: true":
            row.disabled = True
    return rows


class FakeMessages:
    """A local DeepSeek Messages API that records requests and ends each turn."""

    def __init__(self):
        self.bodies: list[dict] = []
        fake = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *args) -> None:
                pass

            def do_GET(self) -> None:
                data = json.dumps({"data": [{"id": "deepseek-flash"}]}).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length") or 0)
                body = json.loads(self.rfile.read(length) or b"{}")
                fake.bodies.append(body)
                events = [
                    ("message_start", {"type": "message_start", "message": {
                        "id": "msg_fake", "type": "message", "role": "assistant",
                        "content": [], "model": body.get("model", "deepseek-flash"),
                        "stop_reason": None, "stop_sequence": None,
                        "usage": {"input_tokens": 1, "output_tokens": 1}}}),
                    ("content_block_start", {"type": "content_block_start", "index": 0,
                                             "content_block": {"type": "text", "text": ""}}),
                    ("content_block_delta", {"type": "content_block_delta", "index": 0,
                                             "delta": {"type": "text_delta", "text": "FAKE OK"}}),
                    ("content_block_stop", {"type": "content_block_stop", "index": 0}),
                    ("message_delta", {"type": "message_delta",
                                       "delta": {"stop_reason": "end_turn", "stop_sequence": None},
                                       "usage": {"output_tokens": 2}}),
                    ("message_stop", {"type": "message_stop"}),
                ]
                data = "".join(f"event: {kind}\ndata: {json.dumps(payload)}\n\n"
                               for kind, payload in events).encode()
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{server.server_address[1]}"
        threading.Thread(target=server.serve_forever, daemon=True).start()


class DshAcp:
    """One dsh-acp ACP process against the fake Messages API."""

    def __init__(self, node: str, dsh_acp_bin: Path, scratch: Path, model: FakeMessages, patch: str,
                 files: dict[str, str]):
        workspace = scratch / "workspace"
        workspace.mkdir()
        data_dir = scratch / "data"
        dsh_home = data_dir / "dsh-home"  # the layout Mjolnir stages into
        dsh_home.mkdir(parents=True)
        (dsh_home / "cordis.patch.yml").write_text(patch, encoding="utf-8")
        user_home = scratch / "user-home"
        user_home.mkdir()
        for name, contents in files.items():
            path = scratch / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(contents, encoding="utf-8")
        env = clean_env(
            HOME=str(user_home),
            DEEPSEEK_API_KEY="fake-key",
            DEEPSEEK_BASE_URL=model.url,
            DSH_ACP_DATA_DIR=str(data_dir),
            DSH_ACP_DSH_HOME=str(dsh_home),
            DSH_ACP_SYSTEM_PROMPT="",  # dsh_acp_script clears a login-shell value
        )
        self.process = subprocess.Popen(
            [node, str(dsh_acp_bin)],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            text=True, env=env)
        self.workspace = workspace
        self.inbox: queue.Queue = queue.Queue()
        self.stderr_lines: list[str] = []
        threading.Thread(target=self.pump, daemon=True).start()
        threading.Thread(target=self.err_pump, daemon=True).start()
        self.next_id = 0
        self.permission_titles: list[str] = []

    def pump(self) -> None:
        for line in self.process.stdout:
            self.inbox.put(json.loads(line))

    def err_pump(self) -> None:
        for line in self.process.stderr:
            self.stderr_lines.append(line)

    def send(self, message: dict) -> None:
        self.process.stdin.write(json.dumps(message) + "\n")
        self.process.stdin.flush()

    def call(self, method: str, params: dict, timeout: float = 300) -> dict:
        self.next_id += 1
        mine = self.next_id
        self.send({"jsonrpc": "2.0", "id": mine, "method": method, "params": params})
        deadline = time.time() + timeout
        while time.time() < deadline:
            try:
                message = self.inbox.get(timeout=1)
            except queue.Empty:
                if self.process.poll() is not None:
                    raise SystemExit(f"dsh-acp exited during {method}:\n{self.stderr()}")
                continue
            if message.get("id") == mine and "method" not in message:
                if "error" in message:
                    raise SystemExit(f"{method} failed: {message['error']}")
                return message["result"]
            self.handle(message)
        raise SystemExit(f"timed out waiting for {method}:\n{self.stderr()}")

    def handle(self, message: dict) -> None:
        method = message.get("method")
        if method == "session/request_permission":
            params = message["params"]
            self.permission_titles.append(params["toolCall"].get("title", ""))
            reject = next(o for o in params["options"] if o["kind"].startswith("reject"))
            self.send({"jsonrpc": "2.0", "id": message["id"],
                       "result": {"outcome": {"outcome": "selected", "optionId": reject["optionId"]}}})
        elif method and "id" in message:
            self.send({"jsonrpc": "2.0", "id": message["id"],
                       "error": {"code": -32601, "message": "unsupported"}})

    def stderr(self) -> str:
        return "".join(self.stderr_lines)

    def run_turn(self, **open_params) -> None:
        """Open a session and run one prompt the fake answers with plain text."""
        self.call("initialize", {"protocolVersion": 1, "clientCapabilities": {}})
        session = self.call("session/new", {
            "cwd": str(self.workspace), "mcpServers": [], **open_params})["sessionId"]
        result = self.call("session/prompt", {"sessionId": session, "prompt": [
            {"type": "text", "text": "Say hi."},
        ]})
        if result.get("stopReason") != "end_turn":
            raise SystemExit(f"the turn did not end cleanly: {result}")
        if self.permission_titles:
            raise SystemExit(f"a plain-text turn asked for permission: {self.permission_titles}")
        patch_warning = re.search(r"patch: entry .* not found", self.stderr())
        if patch_warning:
            raise SystemExit(f"DSH warned about the home patch: {patch_warning.group(0)}")

    def close(self) -> None:
        self.process.stdin.close()
        self.process.terminate()
        try:
            self.process.wait(timeout=10)
        except subprocess.TimeoutExpired:
            self.process.kill()
            self.process.wait()


def request_text(body: dict) -> str:
    """The decoded system prompt and message text of a Messages request."""
    parts = []
    system = body.get("system")
    if isinstance(system, str):
        parts.append(system)
    for message in body.get("messages", []):
        content = message.get("content")
        if isinstance(content, str):
            parts.append(content)
        else:
            for block in content or []:
                if isinstance(block, dict) and block.get("type") == "text":
                    parts.append(block.get("text", ""))
    return "\n".join(parts)


def run_acp_scenario(node: str, dsh_acp_bin: Path, patch: str, files: dict[str, str] | None = None,
                     **open_params) -> tuple[dict, str]:
    with tempfile.TemporaryDirectory(prefix="dsh-native-subagents-") as scratch:
        model = FakeMessages()
        client = DshAcp(node, dsh_acp_bin, Path(scratch), model, patch, files or {})
        try:
            client.run_turn(**open_params)
        finally:
            client.close()
    if not model.bodies:
        raise SystemExit(f"the fake Messages API saw no request:\n{client.stderr()}")
    return model.bodies[0], client.stderr()


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("--dsh-acp",
                        help="path to the package directory, managed install root, or bin/dsh-acp.cjs")
    arguments = parser.parse_args()

    node = shutil.which("node")
    if node is None:
        raise SystemExit("dsh-acp needs Node.js on PATH")
    source = pin_source()
    pin = pinned_dsh_acp_version(source)
    install_id = pinned_dsh_acp_install_id(source)
    rows = native_subagent_rows(source)

    if arguments.dsh_acp:
        dsh_acp_bin = dsh_acp_launcher(Path(arguments.dsh_acp))
    else:
        dsh_acp_bin = default_dsh_acp(pin, install_id) / "bin/dsh-acp.cjs"
    if not dsh_acp_bin.is_file():
        raise SystemExit(f"dsh-acp launcher not found at {dsh_acp_bin}")
    version = subprocess.run([node, str(dsh_acp_bin), "--version"],
                             capture_output=True, text=True).stdout.strip()
    if version != f"dsh-acp {pin}":
        raise SystemExit(f"{dsh_acp_bin} is {version}, not the pinned dsh-acp {pin}")
    dsh_js = resolve_dsh_js(node, dsh_acp_bin)
    dsh_version = json.loads((dsh_js.parent.parent / "package.json").read_text())["version"]
    print(f"dsh-acp {pin} with @deepseek-ai/dsh {dsh_version} ({dsh_js.parent.parent})")

    suppress_patch = mjolnir_patch(source, rows, True)
    native_patch = mjolnir_patch(source, rows, False)
    with tempfile.TemporaryDirectory(prefix="dsh-native-subagents-") as scratch:
        scratch = Path(scratch)
        native_home = scratch / "native-home"
        native_home.mkdir()
        (native_home / "cordis.patch.yml").write_text(native_patch)
        enabled = run_dump(node, dsh_js, native_home)
    missing = [row for row in rows if row not in enabled]
    assert not missing, f"rows missing from the pinned sdk composition: {missing}"
    print(f"all {len(rows)} DshNativeSubagentPluginRows ids exist in the pinned sdk composition")
    still_enabled = [row for row in rows if enabled[row].disabled]
    assert not still_enabled, f"rows already disabled without suppression: {still_enabled}"
    print("without suppression, every native sub-agent row loads enabled")

    with tempfile.TemporaryDirectory(prefix="dsh-native-subagents-") as scratch:
        scratch = Path(scratch)
        suppressed_home = scratch / "suppressed-home"
        suppressed_home.mkdir()
        patch_file = suppressed_home / "cordis.patch.yml"
        patch_file.write_text(suppress_patch)
        suppressed = run_dump(node, dsh_js, suppressed_home)
    not_disabled = [row for row in rows if row not in suppressed or not suppressed[row].disabled]
    assert not not_disabled, f"rows the home patch did not disable: {not_disabled}"
    not_credited = [row for row in rows if str(patch_file) not in suppressed[row].section]
    assert not not_credited, f"rows the dump does not credit to the home patch: {not_credited}"
    print(f"with Mjolnir's patch, every row is disabled: true, credited to {patch_file.name}, with no DSH warning")

    body, _ = run_acp_scenario(node, dsh_acp_bin, native_patch)
    text = request_text(body)
    tools = {tool["name"] for tool in body.get("tools", [])}
    assert ROOT_IDENTITY in text, f"no root-agent identity without suppression:\n{text[:2000]}"
    missing_tools = {"send_message", "list_agents", "subagent"} - tools
    assert not missing_tools, f"native delegation tools missing without suppression: {missing_tools}"
    print("without suppression, the model request carries the root-agent identity and the native delegation tools")

    body, _ = run_acp_scenario(node, dsh_acp_bin, suppress_patch)
    text = request_text(body)
    tools = {tool["name"] for tool in body.get("tools", [])}
    assert "root agent" not in text, f"root-agent identity survived the patch:\n{text[:2000]}"
    leaked = tools & NATIVE_TOOL_NAMES
    assert not leaked, f"native delegation tools survived the patch: {sorted(leaked)}"
    print("with Mjolnir's patch, the model request has no root-agent identity and no native delegation tools")

    limit = instructions_limit(source)

    def filled(marker: str) -> str:
        return f"{marker}-HEAD".ljust(limit - len(f"{marker}-TAIL"), "x") + f"{marker}-TAIL"

    def skill(name: str) -> str:
        return f"---\nname: {name}\ndescription: {name} description\n---\n"

    body, _ = run_acp_scenario(node, dsh_acp_bin, native_patch, {
        "data/dsh-home/AGENTS.md": filled("STAGED"),
        "user-home/.agents/AGENTS.md": filled("SHARED"),
        "data/dsh-home/skills/staged-skill/SKILL.md": skill("staged-skill"),
        "data/AGENTS.md": "BESIDE-HOME",
        "data/skills/unread-skill/SKILL.md": skill("unread-skill"),
    }, systemPrompt={"mode": "append", "content": [{"type": "text", "text": "ACP-SYSTEM-PROMPT"}]})
    request = json.dumps(body)
    for marker in ("STAGED-HEAD", "STAGED-TAIL", "SHARED-HEAD", "SHARED-TAIL", "staged-skill description"):
        assert marker in request, f"{marker} did not reach the model"
    for marker in ("BESIDE-HOME", "unread-skill"):
        assert marker not in request, f"DSH now reads {marker} from dsh-acp's data directory"
    assert "ACP-SYSTEM-PROMPT" not in request, (
        "dsh-acp now delivers an ACP system prompt; remove DSH from DeliveredByStaging")
    print(f"a {limit}-byte AGENTS.md and a skill in dsh-home reach the model whole; "
          "files beside dsh-home and an ACP system prompt do not")

    # The person's patch turns the plugin off in one entry, allows 2 KiB in
    # another, and makes a directory with .hg the project root and "Größe 📦"
    # an instruction file. The workspace is one directory below that root.
    personal, home_patch = (path.read_text(encoding="utf-8") for path in (PERSONAL_PATCH, PERSONAL_HOME_PATCH))
    root_file = {".hg/requires": "", "Größe 📦": "PROJECT-ROOT-INSTRUCTIONS"}
    body, stderr = run_acp_scenario(node, dsh_acp_bin, home_patch, {
        "data/dsh-home/profiles/sdk/cordis.patch.yml": personal,
        "data/dsh-home/AGENTS.md": filled("STAGED"),
        **root_file,
    })
    request = json.dumps(body)
    assert "did not activate" not in stderr, f"DSH refused a plugin's settings:\n{stderr}"
    for marker in ("STAGED-HEAD", "STAGED-TAIL", "PROJECT-ROOT-INSTRUCTIONS"):
        assert marker in request, f"{marker} did not reach the model with a person's own SDK patch"
    body, _ = run_acp_scenario(node, dsh_acp_bin, native_patch, root_file)
    assert "PROJECT-ROOT-INSTRUCTIONS" not in json.dumps(body), "the settings under test are DSH's defaults"
    print("a person's agent-instructions settings apply beside Mjolnir's budget")

    # Those lists choose files in project directories only.
    for names in ("[]", '["OTHER.md"]'):
        lists = f"    instructionFileCandidates: {names}\n    localInstructionFileCandidates: {names}\n"
        body, _ = run_acp_scenario(node, dsh_acp_bin, native_patch + lists, {"data/dsh-home/AGENTS.md": filled("STAGED")})
        request = json.dumps(body)
        for marker in ("STAGED-HEAD", "STAGED-TAIL"):
            assert marker in request, f"{marker} did not reach the model with instruction file lists {names}"
    print("the staged AGENTS.md arrives whatever instruction files the person lists")


if __name__ == "__main__":
    main()
