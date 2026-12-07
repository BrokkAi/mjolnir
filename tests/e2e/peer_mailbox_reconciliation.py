#!/usr/bin/env python3
"""Exercise peer mailbox reconciliation in an isolated instance."""
import argparse
import json
import os
from pathlib import Path
import socket
import signal
import sqlite3
import subprocess
import threading
import time
import uuid
from urllib.request import Request, urlopen

import reliability_lab
from relay_sqlite_torture import Relay


def wait_for(predicate, description):
    deadline = time.monotonic() + 120
    while time.monotonic() < deadline:
        value = predicate()
        if value:
            return value
        time.sleep(.05)
    raise RuntimeError(f"timed out waiting for {description}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--mj", type=Path, required=True)
    parser.add_argument("--worker", type=Path, required=True)
    parser.add_argument("--instance", required=True)
    args = parser.parse_args()
    if args.instance == "default":
        parser.error("use a named test instance")
    lab = reliability_lab.Lab(args.mj, "peer-mailbox-reconciliation", 0)
    sessions = []
    run = None
    paused_pid = None
    try:
        lab.prepare(fake_acp_prompt_delay_ms=60000)
        bridge = lab.runtime_root / "fake_acp.py"
        script = bridge.read_text().replace('session_id = "reliability-native"', 'session_id = __import__("uuid").uuid4().hex')
        script = script.replace('            "sessionId": session_id,\n            "modes":', '            "sessionId": session_id,\n            "configOptions": [{"id":"model","name":"Model","category":"model","type":"select","currentValue":"tiny","options":[{"value":"tiny","name":"Tiny"}]}],\n            "modes":')
        script = script.replace('    elif method == "session/set_mode":', '    elif method == "session/set_config_option":\n        result = {"configOptions": [{"id":"model","name":"Model","category":"model","type":"select","currentValue":"tiny","options":[{"value":"tiny","name":"Tiny"}]}]}\n    elif method == "session/set_mode":')
        bridge.write_text(script)
        (lab.profile / "config.toml").write_text('model_provider = "openai"\n')
        (lab.profile / "auth.json").write_text(json.dumps({"auth_mode": "chatgpt", "tokens": {"access_token": "fixture-token"}}))
        with (lab.config / "config.toml").open("a") as config:
            config.write('\n[jev]\nenabled = false\n[github.watch]\nenabled = false\n[subagents.straightforward]\nmodel = "tiny"\n')
        env = dict(lab.environment(), MJ_INSTANCE=args.instance, MJ_WORKER_BINARY=str(args.worker.resolve()))
        env.pop("MJ_SESSION_ID", None)
        def run(*arguments, check=True):
            result = subprocess.run([str(args.mj.resolve()), "--instance", args.instance, *arguments], env=env, capture_output=True, text=True, timeout=120)
            if check and result.returncode:
                raise RuntimeError(f"{arguments}: {result.stdout} {result.stderr}")
            return result
        def git(path, *arguments):
            subprocess.run(["git", "-C", str(path), *map(str, arguments)], env=env, capture_output=True, text=True, check=True, timeout=120)
        def record(session):
            endpoint = json.loads((lab.data / "api-endpoint.json").read_text())
            request = Request(f"http://{endpoint['address']}/api/v1/sessions/{session}/record", headers={"Authorization": f"Bearer {endpoint['token']}"})
            with urlopen(request, timeout=10) as response:
                return json.load(response)["record"]
        def running(session):
            row = record(session)
            if row["state"] in ("error", "lost", "destroyed-with-data-loss"):
                raise RuntimeError(f"worker startup failed: {row}")
            return row if row["state"] == "running" else None
        def tool(root, action, params):
            request = {"request_id": uuid.uuid4().hex, "created_at_ms": int(time.time() * 1000), "action": {"action": action, "params": params}}
            with socket.socket(socket.AF_UNIX) as conn:
                conn.settimeout(120)
                conn.connect(str(root / "subagents.sock"))
                conn.sendall(json.dumps(request).encode() + b"\n")
                result = json.loads(conn.makefile("rb").readline())["result"]
            if result["is_error"]:
                raise RuntimeError(result["message"])
            return json.loads(result["message"])
        origin = lab.runtime_root / "origin.git"
        git(lab.project, "init", "--bare", "--initial-branch=main", origin)
        git(lab.project, "remote", "add", "origin", origin)
        git(lab.project, "push", "-u", "origin", "main")
        run("workspaces", "create", "Peer reconciliation", "--json")
        parent = json.loads(run("new", "--workspace", "Peer reconciliation", "--profile", "fake", "--target", "localhost", "--project-directory", str(lab.project), "--subagents", "mjolnir", "--json").stdout)["session_id"]
        sessions.append(parent)
        row = wait_for(lambda: running(parent), "parent worker")
        root = Path(row["target"]["worker_root"])
        wait_for(lambda: (root / "subagents.sock").exists(), "parent tool socket")
        with Relay(root / "control.sock") as relay:
            relay.hello()
            relay.submit("prepare-peer-profile", "prompt", {"prompt": [{"type": "text", "text": "Initialize fixture."}]})
        def profile_ready():
            snapshot = lab.terminal_request("/api/v1/runtime/changes", {"cursor": None, "wait": False, "subagent_parents": []})
            profiles = snapshot["Snapshot"]["projection"]["metadata"]["profile_capabilities"]["profiles"]
            return any(profile.get("choices", {}).get("status") == "ready" and profile["choices"].get("value", {}).get("model") == "tiny" for profile in profiles.values())
        wait_for(profile_ready, "fake model catalog")
        child = tool(root, "spawn", {"task_name": "peer test", "task_type": "straightforward", "instructions": "Exercise peer mailbox."})["child_session_id"]
        sessions.append(child)
        child_row = wait_for(lambda: running(child), "child worker")
        child_root = Path(child_row["target"]["worker_root"])
        run("daemon", "stop")
        with Relay(root / "control.sock") as relay:
            relay.hello()
            assert relay.protocol >= 108, relay.protocol
            request_id = uuid.uuid4().hex
            request = {"request_id": request_id, "created_at_ms": int(time.time() * 1000), "action": {"action": "send_message", "params": {"child_session_id": child, "message": "peer accepted before catch-up"}}}
            with socket.socket(socket.AF_UNIX) as conn:
                conn.settimeout(120)
                conn.connect(str(root / "subagents.sock"))
                conn.sendall(json.dumps(request).encode() + b"\n")
                def accepted():
                    try:
                        queue = json.loads((root / "subagents.json").read_text())
                    except (FileNotFoundError, json.JSONDecodeError):
                        return False
                    return request_id in queue.get("peer_accepted_requests", [])
                wait_for(accepted, "peer acceptance")
                claim = relay.request("claim_subagent_requests", {"request_ids": [request_id]})
                data = claim["data"]
                assert request_id in data["claimed"], claim
                assert request_id in data["peer_accepted_request_ids"], claim
                assert request_id in data["peer_may_have_delivered_request_ids"], claim
            original_socket = child_root / "control.sock"
            saved_socket = child_root / "control-test-real.sock"
            original_socket.rename(saved_socket)
            proxy = socket.socket(socket.AF_UNIX)
            try:
                proxy.bind(str(original_socket))
                proxy.listen(1)
                proxy.settimeout(30)
                proxy_errors = []
                def refuse_peer():
                    with proxy.accept()[0] as incoming, socket.socket(socket.AF_UNIX) as target:
                        incoming.settimeout(30)
                        target.settimeout(30)
                        target.connect(str(saved_socket))
                        source = incoming.makefile("rb")
                        real = target.makefile("rb")
                        target.sendall(source.readline())
                        incoming.sendall(real.readline())
                        submit = json.loads(source.readline())
                        assert submit["request"]["method"] == "submit_peer_mailbox", submit
                        reply = {"request_id": submit["request_id"], "protocol_version": submit["protocol_version"], "result": "error", "error": {"code": "invalid_state", "message": "fixture refusal", "retryable": False}}
                        incoming.sendall(json.dumps(reply).encode() + b"\n")
                def guarded_refusal():
                    try:
                        refuse_peer()
                    except Exception as error:
                        proxy_errors.append(error)
                proxy_thread = threading.Thread(target=guarded_refusal, daemon=True)
                proxy_thread.start()
                refused_id = uuid.uuid4().hex
                refused = {"request_id": refused_id, "created_at_ms": int(time.time() * 1000), "action": {"action": "send_message", "params": {"child_session_id": child, "message": "peer explicitly refused"}}}
                with socket.socket(socket.AF_UNIX) as conn:
                    conn.settimeout(120)
                    conn.connect(str(root / "subagents.sock"))
                    conn.sendall(json.dumps(refused).encode() + b"\n")
                    proxy_thread.join(timeout=30)
                    assert not proxy_thread.is_alive(), "target did not receive peer submission"
                    if proxy_errors:
                        raise proxy_errors[0]
                    def refused_route():
                        queue = json.loads((root / "subagents.json").read_text())
                        return refused_id in queue.get("peer_mailbox_routed_requests", []) and refused_id not in queue.get("peer_delivery_unconfirmed", [])
                    wait_for(refused_route, "explicit refusal recorded")
                    refused_claim = relay.request("claim_subagent_requests", {"request_ids": [refused_id]})
                    data = refused_claim["data"]
                    assert refused_id in data["peer_accepted_request_ids"], refused_claim
                    assert refused_id not in data["peer_may_have_delivered_request_ids"], refused_claim
                    relay.request("complete_subagent_request", {"result": {"request_id": refused_id, "completed_at_ms": int(time.time() * 1000), "is_error": True, "message": "fixture refusal"}})
            finally:
                proxy.close()
                original_socket.unlink(missing_ok=True)
                saved_socket.rename(original_socket)
            # Deliver to the real target, then lose its acknowledgement. The
            # route and uncertainty must be reported separately at claim.
            original_socket.rename(saved_socket)
            proxy = socket.socket(socket.AF_UNIX)
            try:
                proxy.bind(str(original_socket))
                proxy.listen(1)
                proxy.settimeout(30)
                proxy_errors = []
                delivered = threading.Event()
                def lose_ack():
                    with proxy.accept()[0] as incoming, socket.socket(socket.AF_UNIX) as target:
                        target.connect(str(saved_socket))
                        source = incoming.makefile("rb")
                        real = target.makefile("rb")
                        target.sendall(source.readline())
                        incoming.sendall(real.readline())
                        target.sendall(source.readline())
                        reply = json.loads(real.readline())
                        assert reply["result"] == "ok", reply
                        delivered.set()
                def guarded_lost_ack():
                    try:
                        lose_ack()
                    except Exception as error:
                        proxy_errors.append(error)
                        delivered.set()
                lost_thread = threading.Thread(target=guarded_lost_ack, daemon=True)
                lost_thread.start()
                lost_id = uuid.uuid4().hex
                lost_request = {"request_id": lost_id, "created_at_ms": int(time.time() * 1000), "action": {"action": "send_message", "params": {"child_session_id": child, "message": "peer acknowledgement lost"}}}
                with socket.socket(socket.AF_UNIX) as conn:
                    conn.settimeout(120)
                    conn.connect(str(root / "subagents.sock"))
                    conn.sendall(json.dumps(lost_request).encode() + b"\n")
                    assert delivered.wait(30), "target did not accept lost-ack message"
                    lost_thread.join(timeout=30)
                    if proxy_errors:
                        raise proxy_errors[0]
                    assert not lost_thread.is_alive(), "lost acknowledgement proxy did not exit"
                    proxy.close()
                    original_socket.unlink()
                    def unconfirmed_claim():
                        try:
                            return relay.request("claim_subagent_requests", {"request_ids": [lost_id]})
                        except RuntimeError as error:
                            if "invalid_state" not in str(error):
                                raise
                            return None
                    lost_claim = wait_for(unconfirmed_claim, "claim after lost acknowledgement")
                    data = lost_claim["data"]
                    assert lost_id in data["peer_accepted_request_ids"], lost_claim
                    assert lost_id in data["peer_may_have_delivered_request_ids"], lost_claim
                    relay.request("complete_subagent_request", {"result": {"request_id": lost_id, "completed_at_ms": int(time.time() * 1000), "is_error": False, "message": json.dumps({"status": "accepted"})}})
            finally:
                proxy.close()
                original_socket.unlink(missing_ok=True)
                saved_socket.rename(original_socket)
            protocol = relay.protocol
            # Hold two real target acknowledgements while the daemon observes
            # the first event and the recipient changes lifecycle state.
            original_socket.rename(saved_socket)
            proxy = socket.socket(socket.AF_UNIX)
            gates = {uuid.uuid4().hex: threading.Event() for _ in range(2)}
            held = {key: threading.Event() for key in gates}
            source_sockets = []
            threads = []
            proxy_errors = []
            try:
                proxy.bind(str(original_socket))
                proxy.listen(2)
                proxy.settimeout(30)
                def hold_ack(incoming):
                    with incoming, socket.socket(socket.AF_UNIX) as target:
                        incoming.settimeout(120)
                        target.settimeout(120)
                        target.connect(str(saved_socket))
                        source = incoming.makefile("rb")
                        real = target.makefile("rb")
                        target.sendall(source.readline())
                        incoming.sendall(real.readline())
                        frame = source.readline()
                        submit = json.loads(frame)
                        key = submit["request"]["params"]["event"]["key"]
                        ident = key.removeprefix("subagent-message-")
                        assert ident in gates, submit
                        target.sendall(frame)
                        reply = real.readline()
                        assert json.loads(reply)["result"] == "ok", reply
                        held[ident].set()
                        if not gates[ident].wait(120):
                            raise RuntimeError("held peer acknowledgement was not released")
                        incoming.sendall(reply)
                def guarded_hold(incoming):
                    try:
                        hold_ack(incoming)
                    except Exception as error:
                        proxy_errors.append(error)
                        for event in held.values():
                            event.set()
                for ident in gates:
                    request = {"request_id": ident, "created_at_ms": int(time.time() * 1000), "action": {"action": "send_message", "params": {"child_session_id": child, "message": "held " + ident}}}
                    conn = socket.socket(socket.AF_UNIX)
                    conn.settimeout(120)
                    conn.connect(str(root / "subagents.sock"))
                    conn.sendall(json.dumps(request).encode() + b"\n")
                    source_sockets.append(conn)
                    incoming, _ = proxy.accept()
                    thread = threading.Thread(target=guarded_hold, args=(incoming,), daemon=True)
                    thread.start()
                    threads.append(thread)
                    assert held[ident].wait(30), "target did not accept held message"
                    if proxy_errors:
                        raise proxy_errors[0]
                proxy.close()
                original_socket.unlink()
                saved_socket.rename(original_socket)
                paused_pid = int((child_root / "worker.pid").read_text())
                os.kill(paused_pid, signal.SIGSTOP)
                run("sessions", "--json")  # Start the daemon; the target cannot acknowledge catch-up.
                def row_for(ident):
                    with sqlite3.connect(f"file:{lab.data / 'mj.sqlite3'}?mode=ro", uri=True) as db:
                        return db.execute("SELECT o.failure,a.uncertain_reason FROM mailbox_outbox o JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key WHERE o.event_key=?", ("subagent-message-" + ident,)).fetchone()
                first = wait_for(lambda: row_for(request_id), "catch-up before suspend")
                assert first == (None, None), first
                run("suspend", "--session", child, "--without-checkpoint", "--yes", "--interrupt")
                def state():
                    with sqlite3.connect(f"file:{lab.data / 'mj.sqlite3'}?mode=ro", uri=True) as db:
                        return db.execute("SELECT state,close_kind FROM sessions WHERE session_id=?", (child,)).fetchone()
                wait_for(lambda: state() == ("closing", "suspend"), "suspend intent")
                before_close, after_close = gates
                gates[before_close].set()
                pending = wait_for(lambda: row_for(before_close), "catch-up during suspend")
                assert pending == (None, None), pending
                os.kill(paused_pid, signal.SIGCONT)
                paused_pid = None
                wait_for(lambda: state() == ("stopped", "suspend"), "child suspension")
                assert row_for(request_id) == (None, None), row_for(request_id)
                assert row_for(before_close) == (None, None), row_for(before_close)
                tool(root, "close_agent", {"child_session_id": child})
                wait_for(lambda: state() == ("stopped", "close"), "permanent child close")
                def uncertain(ident):
                    row = row_for(ident)
                    return row if row and row[0] is None and row[1] is not None else None
                wait_for(lambda: uncertain(request_id), "settlement of first attempt")
                wait_for(lambda: uncertain(before_close), "settlement of second attempt")
                assert row_for(after_close) is None, "last catch-up ran before close"
                gates[after_close].set()
                wait_for(lambda: uncertain(after_close), "catch-up after permanent close")
                for thread in threads:
                    thread.join(timeout=30)
                    assert not thread.is_alive(), "peer proxy did not exit"
                if proxy_errors:
                    raise proxy_errors[0]
            finally:
                for gate in gates.values():
                    gate.set()
                for conn in source_sockets:
                    conn.close()
                proxy.close()
                if saved_socket.exists():
                    original_socket.unlink(missing_ok=True)
                    saved_socket.rename(original_socket)
        print(json.dumps({"result": "passed", "protocol": protocol, "peer_accepted": True, "peer_refused": True, "peer_unconfirmed": True, "suspend": "pending in both orders", "permanent_close": "uncertain in both orders"}), flush=True)

    finally:
        errors = []
        if paused_pid is not None:
            os.kill(paused_pid, signal.SIGCONT)
        try:
            if run:
                for session in reversed(sessions):
                    result = run("destroy", "--session", session, check=False)
                    if result.returncode:
                        errors.append(f"destroy failed: {result.stderr}")
                result = run("daemon", "stop", check=False)
                if result.returncode:
                    errors.append(f"daemon stop failed: {result.stderr}")
        finally:
            lab.cleanup_owned()
            leak = lab.leak_report()
            if leak:
                errors.append(leak)
            if errors:
                raise RuntimeError("; ".join(errors))
            print(json.dumps({"cleanup": "passed", "leaked_processes": 0}))


if __name__ == "__main__":
    main()
