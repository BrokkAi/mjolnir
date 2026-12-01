#!/usr/bin/env python3
"""Colocated parent/child messaging and clean daemon-down handling.

An isolated instance runs one parent and one plain borrowed child worker with
deterministic fake ACP harnesses. The daemon is stopped (and later killed)
while both worker processes stay alive, and the test observes:

  * the child's local `handback` and completed-turn `SubagentFinished`
    reaching the parent's `control.sock` with the daemon dead;
  * the parent's `send_message` reaching the child's `control.sock` and the
    child's Turn 2 completion returning while the daemon is still dead;
  * daemon-only calls failing cleanly with `daemon_unavailable` after the real
    45-second grace and leaving zero ghost requests;
  * one coalesced daemon-return mailbox wake, `mailbox_outbox` catch-up with
    Layer-1 deduplication (zero duplicate turns/notifications), and a retried
    `list_agents` succeeding after the daemon restarts;
  * a real `SIGKILL` of the restarted daemon, with both workers surviving and
    completing a further `send_message` turn and `SubagentFinished` locally
    without waiting out another grace period.
"""

import argparse
import json
import os
import signal
from pathlib import Path
import socket
import sqlite3
import subprocess
import sys
import time
import uuid

import reliability_lab

WAIT_SECONDS = 120
DAEMON_GRACE_SECONDS = 45
HOLD_MARKER = "COLOCATED_HOLD"


def fake_harness_script(version_line: str) -> str:
    """A deterministic Codex ACP harness that holds marked prompts.

    A prompt containing `HOLD_MARKER` parks inside the turn and ends only when
    the test writes `fixture-release` into the turn's private `CODEX_HOME`.
    Everything else answers immediately. Prompts are journaled to
    `MJ_FAKE_ACP_LOG` with their `CODEX_HOME`, which is how the driver waits
    for a turn and releases exactly that turn.
    """
    template = r"""#!@@PYTHON@@
import json
import os
import select
import sys
import time

session_id = __import__("uuid").uuid4().hex
prompts = 0

if sys.argv[1:] == ["--version"]:
@@VERSION_LINE@@
    raise SystemExit(0)

log_path = os.environ["MJ_FAKE_ACP_LOG"]

def send(payload):
    sys.stdout.write(json.dumps(payload, separators=(",", ":")) + "\n")
    sys.stdout.flush()

def report_execution(status, goal_cleared=False):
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
        output.write(json.dumps(payload, sort_keys=True) + "\n")

def update(value):
    send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": session_id, "update": value}})

def say(text):
    update({"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": text}})

def held_turn():
    release = os.path.join(os.environ["CODEX_HOME"], "fixture-release")
    deadline = time.monotonic() + 300
    while not os.path.exists(release):
        if time.monotonic() >= deadline:
            raise RuntimeError("held prompt was never released")
        ready, _, _ = select.select([sys.stdin], [], [], 0.05)
        if ready:
            incoming = json.loads(sys.stdin.readline())
            log(incoming)
            if incoming.get("method") == "session/cancel":
                return True
    os.unlink(release)
    return False

CONFIG_OPTIONS = [
    {
        "id": "model",
        "name": "Model",
        "category": "model",
        "type": "select",
        "currentValue": "tiny",
        "options": [{"value": "tiny", "name": "Tiny fixture"}],
    },
    {
        "id": "effort",
        "name": "Reasoning effort",
        "category": "thought_level",
        "type": "select",
        "currentValue": "high",
        "options": [
            {"value": "high", "name": "High fixture"},
            {"value": "low", "name": "Low fixture"},
        ],
    },
]

for line in sys.stdin:
    message = json.loads(line)
    log(message)
    method = message.get("method")
    ident = message.get("id")
    if method == "initialize":
        result = {
            "protocolVersion": 1,
            "_meta": {
                "jetbrains": {"air": {"goal": {
                    "version": 1,
                    "controlMethod": "_session/goal",
                    "actions": ["resume", "pause", "clear"],
                    "resumePolicies": ["pause", "preserve"],
                }}},
            },
        }
    elif method in ("session/new", "session/load"):
        rollout_dir = os.path.join(os.environ["CODEX_HOME"], "sessions", "2026", "08", "30")
        os.makedirs(rollout_dir, exist_ok=True)
        rollout = os.path.join(rollout_dir, "rollout-" + session_id + ".jsonl")
        with open(rollout, "a", encoding="utf-8") as output:
            output.write(json.dumps({
                "type": "session_meta",
                "payload": {"session_id": session_id},
            }, separators=(",", ":")) + "\n")
        result = {
            "sessionId": session_id,
            "modes": {
                "currentModeId": "agent",
                "availableModes": [
                    {"id": "default", "name": "Default"},
                    {"id": "agent", "name": "Agent"},
                ],
            },
            "configOptions": CONFIG_OPTIONS,
        }
    elif method == "session/set_config_option":
        result = {"configOptions": CONFIG_OPTIONS}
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
        log({"prompt": text, "codex_home": os.environ.get("CODEX_HOME")})
        cancelled = False
        if "@@HOLD_MARKER@@" in text:
            cancelled = held_turn()
        if cancelled:
            result = {"stopReason": "cancelled"}
        else:
            say("fixture reply: " + text)
            result = {"stopReason": "end_turn"}
        report_execution("idle")
        send({"jsonrpc": "2.0", "id": ident, "result": result})
        continue
    elif ident is None:
        continue
    else:
        result = {}
    send({"jsonrpc": "2.0", "id": ident, "result": result})
    if method in ("session/new", "session/load"):
        report_execution("idle", goal_cleared=True)
"""
    return (
        template.replace("@@PYTHON@@", sys.executable)
        .replace("@@VERSION_LINE@@", version_line)
        .replace("@@HOLD_MARKER@@", HOLD_MARKER)
    )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--mj", type=Path, required=True)
    parser.add_argument("--worker", type=Path, required=True)
    parser.add_argument("--instance", required=True)
    args = parser.parse_args()
    if args.instance == "default":
        parser.error("use a separate named test instance")
    if not args.mj.is_file():
        parser.error(f"missing mj binary: {args.mj}")
    if not args.worker.is_file():
        parser.error(f"missing mj-worker binary: {args.worker}")

    lab = reliability_lab.Lab(args.mj, "colocated-p2p", 1171)
    daemon_pid = None
    failed = False

    def finalize(outcome, failure=None):
        lab.trace["finished_at"] = lab.timestamp()
        lab.trace["outcome"] = outcome
        if failure is not None:
            lab.trace["failure"] = failure
        lab.write_trace()

    try:
        port = lab.prepare()

        # Replace the default bridge with one whose marked prompts the driver
        # holds and releases. `prepare` already installed the managed harness
        # manifest and the entrypoint symlink, which both point at this file.
        bridge = lab.runtime_root / "fake_acp.py"
        default = bridge.read_text()
        version_line = next(
            line for line in default.splitlines() if line.strip().startswith('print("@brokkai/codex-acp')
        )
        script = fake_harness_script(version_line)
        compile(script, str(bridge), "exec")
        bridge.write_text(script)
        bridge.chmod(0o700)
        config_path = lab.config / "config.toml"
        config_path.write_text(
            config_path.read_text()
            + '\n[subagents.straightforward]\nmodel = "tiny"\neffort = "high"\n'
        )

        # The fixture profile is an OpenAI-backed Codex profile whose harness
        # never reaches a provider; only the local login marker must exist.
        (lab.profile / "config.toml").write_text('model_provider = "openai"\n')
        (lab.profile / "auth.json").write_text(
            json.dumps(
                {
                    "auth_mode": "chatgpt",
                    "tokens": {"access_token": "fixture-token"},
                }
            )
            + "\n"
        )
        env = lab.environment()
        env.update(MJ_INSTANCE=args.instance, MJ_WORKER_BINARY=str(args.worker.resolve()))
        env.pop("MJ_SESSION_ID", None)

        def cli(*command, check=True):
            result = subprocess.run(
                [str(args.mj.resolve()), "--instance", args.instance, *command],
                env=env,
                capture_output=True,
                text=True,
                timeout=WAIT_SECONDS,
            )
            with (lab.root / "cli.log").open("a") as log:
                log.write(
                    json.dumps(
                        {
                            "command": command,
                            "status": result.returncode,
                            "stdout": result.stdout,
                            "stderr": result.stderr,
                        }
                    )
                    + "\n"
                )
            if check and result.returncode:
                raise RuntimeError(f"{command}: {result.stderr}")
            return result.stdout

        def process_is_running(pid):
            return reliability_lab.process_is_running(pid)

        def wait_until(description, condition, timeout=WAIT_SECONDS):
            deadline = time.monotonic() + timeout
            while time.monotonic() < deadline:
                if condition():
                    return
                time.sleep(0.05)
            raise RuntimeError(f"timed out waiting for {description}")

        def endpoint(session, name="subagents.sock"):
            deadline = time.monotonic() + WAIT_SECONDS
            while time.monotonic() < deadline:
                paths = [p for p in lab.data.rglob(name) if session in p.parts]
                if paths:
                    return paths[0]
                time.sleep(0.05)
            raise RuntimeError(f"no worker {name} for {session}")

        def worker_root(session):
            return endpoint(session).parent

        def tool(session, action, params=None, *, expect_error=False):
            request = {
                "request_id": uuid.uuid4().hex,
                "created_at_ms": int(time.time() * 1000),
                "action": {"action": action},
            }
            if params is not None:
                request["action"]["params"] = params
            started = time.monotonic()
            with socket.socket(socket.AF_UNIX) as connection:
                connection.settimeout(WAIT_SECONDS)
                connection.connect(str(endpoint(session)))
                connection.sendall(json.dumps(request).encode() + b"\n")
                response_line = connection.makefile("rb").readline()
                if not response_line:
                    lab.capture_process_tree()
                    lab.preserve_runtime()
                    raise RuntimeError(
                        f"session tool socket closed without replying: {session}, {action}"
                    )
                reply = json.loads(response_line)
            with (lab.root / "tools.jsonl").open("a") as log:
                log.write(
                    json.dumps(
                        {
                            "session": session,
                            "request": request,
                            "reply": reply,
                            "seconds": time.monotonic() - started,
                        }
                    )
                    + "\n"
                )
            result = reply.get("result")
            assert result is not None, reply
            assert result["is_error"] == expect_error, result
            return request, json.loads(result["message"])

        def worker_status(session):
            with socket.socket(socket.AF_UNIX) as connection:
                connection.settimeout(WAIT_SECONDS)
                connection.connect(str(endpoint(session).with_name("control.sock")))
                with connection.makefile("rb") as reader:
                    hello = {
                        "request_id": uuid.uuid4().hex,
                        "protocol_version": 1,
                        "request": {
                            "method": "hello",
                            "params": {
                                "controller_version": "colocated-p2p-e2e",
                                "supported": {"min": 1, "max": 4294967295},
                            },
                        },
                    }
                    connection.sendall(json.dumps(hello).encode() + b"\n")
                    response = json.loads(reader.readline())
                    assert response["result"] == "ok", response
                    request = {
                        "request_id": uuid.uuid4().hex,
                        "protocol_version": response["protocol_version"],
                        "request": {"method": "status"},
                    }
                    connection.sendall(json.dumps(request).encode() + b"\n")
                    response = json.loads(reader.readline())
                    assert response["result"] == "ok", response
                    assert response["payload"]["type"] == "status", response
                    return response["payload"]["data"]

        def wait_session_running(session):
            # A spawn's tool reply precedes the daemon's create lifecycle
            # commit. Stopping the daemon before that commit makes restart
            # recovery treat the child as an interrupted creation and relaunch
            # it, which is a different scenario from a live worker surviving a
            # daemon outage.
            deadline = time.monotonic() + WAIT_SECONDS
            state = None
            while time.monotonic() < deadline:
                with sqlite3.connect(
                    f"file:{lab.data / 'mj.sqlite3'}?mode=ro", uri=True
                ) as database:
                    row = database.execute(
                        "SELECT state FROM sessions WHERE session_id=?", (session,)
                    ).fetchone()
                state = row[0] if row else None
                if str(state).lower() == "running":
                    return
                time.sleep(0.1)
            raise RuntimeError(
                f"session did not finish provisioning: {session}, state={state}"
            )

        def worker_submit(session, command_id, command):
            with socket.socket(socket.AF_UNIX) as connection:
                connection.settimeout(WAIT_SECONDS)
                connection.connect(str(endpoint(session).with_name("control.sock")))
                with connection.makefile("rb") as reader:
                    hello = {
                        "request_id": uuid.uuid4().hex,
                        "protocol_version": 1,
                        "request": {
                            "method": "hello",
                            "params": {
                                "controller_version": "colocated-p2p-e2e",
                                "supported": {"min": 1, "max": 4294967295},
                            },
                        },
                    }
                    connection.sendall(json.dumps(hello).encode() + b"\n")
                    response = json.loads(reader.readline())
                    assert response["result"] == "ok", response
                    request = {
                        "request_id": uuid.uuid4().hex,
                        "protocol_version": response["protocol_version"],
                        "request": {
                            "method": "submit",
                            "params": {"command_id": command_id, "command": command},
                        },
                    }
                    connection.sendall(json.dumps(request).encode() + b"\n")
                    response = json.loads(reader.readline())
                    assert response["result"] == "ok", response
                    return response

        def wait_worker_ready(session):
            deadline = time.monotonic() + WAIT_SECONDS
            last_error = None
            while time.monotonic() < deadline:
                try:
                    return worker_status(session)
                except (OSError, TimeoutError, json.JSONDecodeError, AssertionError) as error:
                    last_error = error
                    time.sleep(0.05)
            raise RuntimeError(f"worker control socket did not become ready: {session}: {last_error}")

        prompt_log = lab.runtime_root / "fake-acp.log"

        def prompt_records():
            records = []
            if not prompt_log.exists():
                return records
            for line in prompt_log.read_text(errors="replace").splitlines():
                try:
                    value = json.loads(line)
                except json.JSONDecodeError:
                    continue
                if "prompt" in value:
                    records.append(value)
            return records

        def prompt_count(text):
            return sum(text in record["prompt"] for record in prompt_records())

        def wait_prompt(text):
            deadline = time.monotonic() + WAIT_SECONDS
            while time.monotonic() < deadline:
                for record in reversed(prompt_records()):
                    if text in record["prompt"]:
                        return record
                time.sleep(0.05)
            raise RuntimeError(f"worker did not begin prompt: {text}")

        def release(record):
            home = Path(record["codex_home"])
            staged = home / "fixture-release.tmp"
            staged.write_text("release")
            staged.replace(home / "fixture-release")

        def wait_owner(path, description, timeout=WAIT_SECONDS):
            wait_until(description, path.exists, timeout)
            return path

        def relay_text(session):
            root = worker_root(session)
            journal = root / "relay-journal"
            texts = []
            for path in sorted(journal.glob("*")):
                if path.suffix in (".jsonl", ".json"):
                    texts.append(path.read_text(errors="replace"))
            state = root / "relay-state.json"
            if state.exists():
                texts.append(state.read_text(errors="replace"))
            return "\n".join(texts)

        def wait_relay_text(session, text):
            wait_until(
                f"worker journal to record {text!r}",
                lambda: text in relay_text(session),
            )

        def wait_daemon_return_wake(session, tool_names):
            deadline = time.monotonic() + WAIT_SECONDS
            while time.monotonic() < deadline:
                for record in prompt_records():
                    prompt = record["prompt"]
                    if (
                        "collecting this session's requests again" in prompt
                        and all(name in prompt for name in tool_names)
                    ):
                        return record
                time.sleep(0.05)
            raise RuntimeError(
                f"no coalesced daemon-return wake naming {tool_names}: "
                f"{[record['prompt'] for record in prompt_records()]}"
            )

        cli("workspaces", "create", "Colocated P2P")
        created = json.loads(
            cli(
                "new",
                "--workspace",
                "Colocated P2P",
                "--profile",
                "fake",
                "--target",
                "localhost",
                "--project-directory",
                str(lab.project),
                "--subagents",
                "mjolnir",
                "--json",
            )
        )
        parent = created["session_id"]
        lab.wait_daemon_status(port)
        daemon_pid = lab.daemon_pid
        wait_worker_ready(parent)
        peer_required = ["peer.json", "ownership.json"]

        # Healthy daemon: spawn a plain borrowed child and let it start Turn 1.
        _, spawned = tool(
            parent,
            "spawn",
            {
                "task_name": "colocated-child",
                "instructions": f"{HOLD_MARKER} turn one",
                "task_type": "straightforward",
            },
        )
        child = spawned["child_session_id"]
        wait_session_running(child)
        wait_worker_ready(child)
        turn_one = wait_prompt(f"{HOLD_MARKER} turn one")

        for session in (parent, child):
            root = worker_root(session)
            for name in peer_required:
                path = wait_owner(root / name, f"{name} on {session}")
                value = json.loads(path.read_text())
                assert value["session_id"] == session, (name, value)
                if name == "peer.json":
                    if session == child:
                        assert value["parent_session_id"] == parent, value
                        assert value["subagent_kind"] == "worker", value
                    else:
                        assert value.get("parent_session_id") is None, value
                else:
                    assert value.get("instance_id"), value
        parent_ownership = json.loads((worker_root(parent) / "ownership.json").read_text())
        child_ownership = json.loads((worker_root(child) / "ownership.json").read_text())
        assert parent_ownership["instance_id"] == child_ownership["instance_id"]
        lab.record_action("colocated-identities-verified", parent=parent, child=child)

        # The daemon stops; both worker processes must stay alive.
        lab.stop_daemon()
        wait_until("the daemon process to exit", lambda: not process_is_running(daemon_pid))
        wait_worker_ready(parent)
        wait_worker_ready(child)
        lab.record_action("daemon-stopped", pid=daemon_pid)

        # Turn 1: local handback, local settle, direct SubagentFinished.
        _, handback = tool(child, "handback", {"message": "turn one report"})
        assert handback.get("delivered") is True, handback
        release(turn_one)
        wait_relay_text(parent, "turn one report")
        wait_relay_text(parent, "subagent_finished")
        child_state = json.loads(
            wait_owner(worker_root(child) / "relay-state.json", "child relay state").read_text()
        )
        receipts = child_state.get("locally_reported_finishes", [])
        assert receipts, child_state
        assert receipts[-1]["parent_accepted_ordinal"] is not None, receipts[-1]
        lab.record_action("turn-one-reported-while-daemon-down", child=child)

        # Parent -> child over the real control sockets; the child runs Turn 2.
        _, sent = tool(
            parent,
            "send_message",
            {"child_session_id": child, "message": f"{HOLD_MARKER} turn two"},
        )
        assert sent["status"] in ("accepted", "queued"), sent
        assert sent["via"] == "mailbox", sent
        turn_two = wait_prompt(f"{HOLD_MARKER} turn two")
        _, handback = tool(child, "handback", {"message": "turn two report"})
        assert handback.get("delivered") is True, handback
        release(turn_two)
        wait_relay_text(parent, "turn two report")
        assert prompt_count(f"{HOLD_MARKER} turn two") == 1, prompt_records()
        lab.record_action("turn-two-reported-while-daemon-down", child=child)

        # A finished child is parked once the daemon returns, and parking
        # closes its control socket. Keep one held turn running so the child
        # survives the daemon restart; the SIGKILL phase cancels it before
        # Turn 3 is promoted.
        _, keepalive = tool(
            parent,
            "send_message",
            {"child_session_id": child, "message": f"{HOLD_MARKER} keepalive"},
        )
        assert keepalive["status"] in ("accepted", "queued"), keepalive
        assert keepalive["via"] == "mailbox", keepalive
        wait_prompt(f"{HOLD_MARKER} keepalive")
        assert prompt_count(f"{HOLD_MARKER} keepalive") == 1, prompt_records()

        # A daemon-only call waits out the real grace and fails cleanly.
        started = time.monotonic()
        list_request, refused = tool(parent, "list_agents", expect_error=True)
        elapsed = time.monotonic() - started
        assert refused["status"] == "daemon_unavailable", refused
        assert refused["accepted"] is False, refused
        assert refused["will_notify_on_return"] is True, refused
        assert elapsed >= DAEMON_GRACE_SECONDS - 5, elapsed
        # A second daemon-only call fails immediately without joining the queue.
        second_started = time.monotonic()
        _, refused_again = tool(parent, "list_agents", expect_error=True)
        assert refused_again["status"] == "daemon_unavailable", refused_again
        assert time.monotonic() - second_started < 5, "the second call must fail fast"
        parent_queue = json.loads(
            wait_owner(worker_root(parent) / "subagents.json", "parent queue state").read_text()
        )
        queued = parent_queue.get("requests", {})
        queued_ids = set(queued) if isinstance(queued, dict) else {
            entry.get("request_id") for entry in queued
        }
        ghost_ids = {request_id for request_id in queued_ids if request_id == list_request["request_id"]}
        assert not ghost_ids, parent_queue
        lab.record_action(
            "daemon-unavailable-after-grace",
            seconds=round(elapsed, 3),
            ghost_requests=len(ghost_ids),
        )

        # Restart the real daemon in the same isolated instance.
        cli("daemon", "restart")
        lab.wait_daemon_status(port)
        daemon_pid = lab.daemon_pid
        wait_until(
            "the restarted daemon to attach the parent queue",
            lambda: "daemon" in cli("daemon", "status").lower(),
        )
        wake = wait_daemon_return_wake(parent, ["list_agents"])
        assert prompt_count("collecting this session's requests again") == 1, prompt_records()
        lab.record_action("daemon-return-wake", incident=wake["prompt"][:200])

        # A retried daemon-only call succeeds and triggers the daemon's
        # reconciliation of the parent's children.
        _, listed = tool(parent, "list_agents")
        assert any(agent.get("child_session_id") == child for agent in listed["agents"]), listed

        # `mailbox_outbox` catch-up: the parent's send_message is visible, the
        # child's local finishes are recorded as accepted, and no second turns
        # or notifications appeared.
        def outbox_rows(session):
            with sqlite3.connect(f"file:{lab.data / 'mj.sqlite3'}?mode=ro", uri=True) as database:
                return database.execute(
                    "SELECT event_key, accepted_at, accepted_ordinal FROM mailbox_outbox"
                    " WHERE target_session_id=?",
                    (session,),
                ).fetchall()

        wait_until(
            "the parent's send_message to be caught up",
            lambda: any(
                "subagent-message-" in key for key, _, _ in outbox_rows(child)
            ),
        )
        # The child is still running its keepalive turn, so the daemon has no
        # finished turn to reconcile yet; the finish rows are checked after
        # Turn 3. Both earlier local finishes are already delivered to the
        # parent over the peer socket (the rows below prove it).
        with sqlite3.connect(
            f"file:{lab.data / 'mj.sqlite3'}?mode=ro", uri=True
        ) as database:
            delivered_finishes = {
                key
                for (key,) in database.execute(
                    "SELECT event_key FROM mailbox_delivery_state"
                    " WHERE session_id=? AND event_key LIKE 'subagent-finished-%'",
                    (parent,),
                )
            }
        assert len(delivered_finishes) >= 2, delivered_finishes

        # The child's own receipt of the parent's message proves the daemon
        # caught the accelerated request up: the durable row exists, and the
        # target delivered the exact event once (Layer-1 dedup, one Turn 2).
        message_keys = [key for key, _, _ in outbox_rows(child) if "subagent-message-" in key]
        assert message_keys, outbox_rows(child)
        with sqlite3.connect(
            f"file:{lab.data / 'mj.sqlite3'}?mode=ro", uri=True
        ) as database:
            delivered = database.execute(
                "SELECT event_key, count(*) FROM mailbox_delivery_state"
                " WHERE session_id=? AND event_key IN ({}) GROUP BY event_key".format(
                    ",".join("?" for _ in message_keys)
                ),
                (child, *message_keys),
            ).fetchall()
        assert delivered and all(count == 1 for _, count in delivered), delivered
        lab.record_action("list-agents-succeeded-after-return", child=child)

        # SIGKILL while both workers are live. A killed daemon must not cost
        # another 45-second grace on the colocated path: the next message is
        # accelerated straight to the child's control socket and the turn's
        # finish comes straight back.
        os.kill(daemon_pid, signal.SIGKILL)
        wait_until(
            "the SIGKILLed daemon to exit",
            lambda: not process_is_running(daemon_pid),
        )
        wait_worker_ready(parent)
        wait_worker_ready(child)
        lab.record_action("daemon-sigkilled", pid=daemon_pid)

        started = time.monotonic()
        _, sent_three = tool(
            parent,
            "send_message",
            {"child_session_id": child, "message": f"{HOLD_MARKER} turn three"},
        )
        message_seconds = time.monotonic() - started
        assert sent_three["status"] in ("accepted", "queued"), sent_three
        assert sent_three["via"] == "mailbox", sent_three
        assert message_seconds < 15, (
            f"a SIGKILLed daemon added a grace wait to the peer message: {message_seconds}s"
        )
        active = worker_status(child)["active_prompt"]
        assert active is not None, "the keepalive turn must still be running"
        worker_submit(child, "cancel-keepalive-turn", {"type": "cancel_turn"})
        turn_three = wait_prompt(f"{HOLD_MARKER} turn three")
        _, handback = tool(child, "handback", {"message": "turn three report"})
        assert handback.get("delivered") is True, handback
        release(turn_three)
        wait_relay_text(parent, "turn three report")
        child_state = json.loads((worker_root(child) / "relay-state.json").read_text())
        assert len(child_state.get("locally_reported_finishes", [])) >= 3, child_state
        turn_three_key = child_state["locally_reported_finishes"][-1]["event_key"]
        lab.record_action(
            "turn-three-reported-while-daemon-sigkilled",
            child=child,
            seconds=round(message_seconds, 3),
        )

        # The restarted daemon reconciles Turn 3 without a duplicate prompt.
        cli("daemon", "restart")
        lab.wait_daemon_status(port)
        daemon_pid = lab.daemon_pid
        wait_until(
            "the restarted daemon to attach the parent queue",
            lambda: "daemon" in cli("daemon", "status").lower(),
        )
        _, listed = tool(parent, "list_agents")
        assert any(agent.get("child_session_id") == child for agent in listed["agents"]), listed
        deadline = time.monotonic() + WAIT_SECONDS
        finishes = []
        while time.monotonic() < deadline:
            finishes = [
                row for row in outbox_rows(parent) if row[0].startswith("subagent-finished-")
            ]
            if finishes and all(accepted is not None for _, accepted, _ in finishes):
                break
            time.sleep(0.1)
        assert finishes and all(accepted is not None for _, accepted, _ in finishes), finishes
        assert not any(
            accepted is None and key.startswith("subagent-finished-")
            for key, accepted, _ in outbox_rows(parent)
        ), "no duplicate finish may stay pending after the second restart"
        wait_until(
            "Turn 3's finish to reconcile",
            lambda: any(
                key == turn_three_key and accepted is not None
                for key, accepted, _ in outbox_rows(parent)
            ),
        )
        wait_until(
            "the parent to receive Turn 3's report",
            lambda: prompt_count("turn three report") == 1,
        )
        assert prompt_count(f"{HOLD_MARKER} turn three") == 1, prompt_records()
        lab.record_action("list-agents-and-turn-three-reconciled-after-sigkill", child=child)

        print(
            json.dumps(
                {
                    "instance": args.instance,
                    "parent": parent,
                    "child": child,
                    "artifacts": str(lab.root),
                    "result": "passed",
                }
            ),
            flush=True,
        )
    except BaseException as error:
        failed = True
        lab.capture_process_tree()
        lab.preserve_runtime()
        finalize("failed", str(error))
        raise
    finally:
        cleanup_error = None
        try:
            # Terminate every owned process before integrity checks or trace
            # finalization can fail, and always before runtime files are
            # removed: a surviving writer must never see its files deleted.
            try:
                if not failed:
                    lab.integrity()
                    finalize("passed")
            finally:
                lab.cleanup_owned()
            leak = lab.leak_report()
            if leak:
                raise RuntimeError(leak)
        except BaseException as error:
            cleanup_error = error
            if not failed:
                finalize("failed", f"cleanup: {error}")
        finally:
            lab.remove_runtime()
        if cleanup_error is not None and not failed:
            raise cleanup_error


if __name__ == "__main__":
    main()
