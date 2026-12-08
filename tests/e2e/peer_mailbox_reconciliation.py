#!/usr/bin/env python3
"""Exercise peer mailbox reconciliation in an isolated instance."""
import argparse
import contextlib
import json
import os
from pathlib import Path
import socket
import signal
import select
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


def peer_accepted(root, ident):
    try:
        queue = json.loads((root / "subagents.json").read_text())
    except (FileNotFoundError, json.JSONDecodeError):
        return False
    return ident in queue.get("peer_accepted_requests", [])


def relay_gate(root, gates, source_sockets):
    original_socket = root / "control.sock"
    saved_socket = root / "control-test-real.sock"
    original_socket.rename(saved_socket)
    proxy = socket.socket(socket.AF_UNIX)
    proxy.bind(str(original_socket))
    proxy.listen(64)
    proxy.settimeout(.2)
    stopped = threading.Event()
    proxy_errors = []
    connections = []
    threads = []
    def forward(incoming):
        try:
            with incoming, socket.socket(socket.AF_UNIX) as target:
                connections.append((incoming, target))
                target.connect(str(saved_socket))
                buffers = {incoming: b"", target: b""}
                withheld = {}
                while not stopped.is_set():
                    ready, _, _ = select.select([incoming, target], [], [], .2)
                    for source in ready:
                        data = source.recv(65536)
                        if not data:
                            return
                        buffers[source] += data
                        while b"\n" in buffers[source]:
                            frame, buffers[source] = buffers[source].split(b"\n", 1)
                            if source is target:
                                message = json.loads(frame)
                                payload = message.get("payload", {})
                                if payload.get("type") == "subagent_queue":
                                    page = payload["data"]["page"]
                                    changes = []
                                    for change in page["changes"]:
                                        ident = change["data"]["request_id"]
                                        if ident in gates and not gates[ident].is_set():
                                            withheld[ident] = change
                                        else:
                                            changes.append(change)
                                    for ident in list(withheld):
                                        if gates[ident].is_set():
                                            changes.append(withheld.pop(ident))
                                    page["changes"] = changes
                                    frame = json.dumps(message).encode()
                            (target if source is incoming else incoming).sendall(frame + b"\n")
        except (BrokenPipeError, ConnectionResetError, OSError) as error:
            if not stopped.is_set() and saved_socket.exists() and not isinstance(error, (BrokenPipeError, ConnectionResetError)):
                proxy_errors.append(error)
        except Exception as error:
            proxy_errors.append(error)
    def accept_connections():
        while not stopped.is_set():
            try:
                incoming, _ = proxy.accept()
            except socket.timeout:
                continue
            except OSError:
                return
            thread = threading.Thread(target=forward, args=(incoming,), daemon=True)
            threads.append(thread)
            thread.start()
    accept_thread = threading.Thread(target=accept_connections, daemon=True)
    accept_thread.start()
    def wake_queue():
        # A normal queue mutation wakes the daemon's change wait and
        # causes another page to carry any newly released entries.
        conn = socket.socket(socket.AF_UNIX)
        conn.connect(str(root / "subagents.sock"))
        conn.sendall(json.dumps({"request_id": uuid.uuid4().hex, "created_at_ms": int(time.time() * 1000), "action": {"action": "list_agents", "params": {}}}).encode() + b"\n")
        source_sockets.append(conn)
    def close():
        stopped.set()
        proxy.close()
        for incoming, target in connections:
            for conn in (incoming, target):
                try:
                    conn.shutdown(socket.SHUT_RDWR)
                except OSError:
                    pass
        accept_thread.join(timeout=5)
        for thread in threads:
            thread.join(timeout=5)
            assert not thread.is_alive(), "relay proxy did not exit"
        if saved_socket.exists():
            original_socket.unlink(missing_ok=True)
            saved_socket.rename(original_socket)
        if proxy_errors:
            raise proxy_errors[0]
    return wake_queue, close


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--mj", type=Path, default=Path("target/debug/mj"))
    parser.add_argument("--worker", type=Path, default=Path("target/debug/mj-worker"))
    parser.add_argument("--instance", default="move-v3b-e2e-" + uuid.uuid4().hex[:12])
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
            assert relay.protocol >= 109, relay.protocol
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
            # Finish accepted peer delivery before simulating a lost submit.
            before_close = uuid.uuid4().hex
            source_sockets = []
            for ident in (before_close,):
                request = {"request_id": ident, "created_at_ms": int(time.time() * 1000), "action": {"action": "send_message", "params": {"child_session_id": child, "message": "gated " + ident}}}
                conn = socket.socket(socket.AF_UNIX)
                conn.settimeout(120)
                conn.connect(str(root / "subagents.sock"))
                conn.sendall(json.dumps(request).encode() + b"\n")
                source_sockets.append(conn)
                wait_for(lambda: peer_accepted(root, ident), "peer acknowledgement")

            # Drop the submit at the transport boundary. The sender cannot
            # know whether the target saw it, so claim must report uncertainty.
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
                        submit = json.loads(source.readline())
                        assert submit["request"]["method"] == "submit_peer_mailbox", submit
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
                    assert delivered.wait(30), "lost-ack proxy did not receive the submit"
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
            finally:
                proxy.close()
                original_socket.unlink(missing_ok=True)
                saved_socket.rename(original_socket)
            protocol = relay.protocol
            gates = {ident: threading.Event() for ident in (before_close, lost_id)}
            after_close = lost_id

            wake_queue, close_gate = relay_gate(root, gates, source_sockets)
            try:
                paused_pid = int((child_root / "worker.pid").read_text())
                os.kill(paused_pid, signal.SIGSTOP)
                run("sessions", "--json")  # Start the daemon; the target cannot acknowledge catch-up.
                def row_for(ident):
                    with sqlite3.connect(f"file:{lab.data / 'mj.sqlite3'}?mode=ro", uri=True) as db:
                        return db.execute("SELECT o.failure,a.uncertain_reason,o.accepted_ordinal FROM mailbox_outbox o LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key WHERE o.event_key=?", ("subagent-message-" + ident,)).fetchone()
                first = wait_for(lambda: row_for(request_id), "catch-up before suspend")
                assert first == (None, None, None), first
                run("suspend", "--session", child, "--without-checkpoint", "--yes", "--interrupt")
                def state():
                    with sqlite3.connect(f"file:{lab.data / 'mj.sqlite3'}?mode=ro", uri=True) as db:
                        return db.execute("SELECT state,close_kind FROM sessions WHERE session_id=?", (child,)).fetchone()
                wait_for(lambda: state() == ("closing", None), "suspend intent")
                gates[before_close].set()
                wake_queue()
                pending = wait_for(lambda: row_for(before_close), "catch-up during suspend")
                assert pending == (None, None, None), pending
                os.kill(paused_pid, signal.SIGCONT)
                paused_pid = None
                wait_for(lambda: state() == ("stopped", "close"), "permanent child close")
                def accepted(ident):
                    row = row_for(ident)
                    return row if row and row[0] is None and row[1] is None and row[2] is not None else None
                wait_for(lambda: accepted(request_id), "projected acceptance before close")
                wait_for(lambda: accepted(before_close), "projected acceptance during close")
                def uncertain(ident):
                    row = row_for(ident)
                    return row if row and row[0] is None and row[1] is not None and row[2] is None else None
                assert row_for(after_close) is None, "last catch-up ran before close"
                gates[after_close].set()
                wake_queue()
                wait_for(lambda: uncertain(after_close), "catch-up after permanent close")
            finally:
                close_gate()
                for conn in source_sockets:
                    conn.close()

        # Reverse the peer relationship: a child sends to its top-level
        # parent, whose real standalone suspension remains resumable.
        child2 = tool(root, "spawn", {"task_name": "suspend peer", "task_type": "straightforward", "instructions": "Exercise parent suspend."})["child_session_id"]
        sessions.append(child2)
        child2_root = Path(wait_for(lambda: running(child2), "second child worker")["target"]["worker_root"])
        run("daemon", "stop")
        p_before = uuid.uuid4().hex
        parent_sockets = []
        # Keep this peer attempt genuinely unconfirmed: the parent worker
        # never receives the submit, so journal replay cannot settle it.
        parent_control = root / "control.sock"
        parent_saved = root / "control-test-real.sock"
        parent_control.rename(parent_saved)
        proxy = socket.socket(socket.AF_UNIX)
        proxy_errors = []
        try:
            proxy.bind(str(parent_control))
            proxy.listen(1)
            proxy.settimeout(30)
            def drop_parent_submit():
                try:
                    with proxy.accept()[0] as incoming, socket.socket(socket.AF_UNIX) as target:
                        target.connect(str(parent_saved))
                        source = incoming.makefile("rb")
                        real = target.makefile("rb")
                        target.sendall(source.readline())
                        incoming.sendall(real.readline())
                        submit = json.loads(source.readline())
                        assert submit["request"]["method"] == "submit_peer_mailbox", submit
                except Exception as error:
                    proxy_errors.append(error)
            drop_thread = threading.Thread(target=drop_parent_submit, daemon=True)
            drop_thread.start()
            conn = socket.socket(socket.AF_UNIX)
            conn.settimeout(120)
            conn.connect(str(child2_root / "subagents.sock"))
            conn.sendall(json.dumps({"request_id": p_before, "created_at_ms": int(time.time() * 1000), "action": {"action": "send_message", "params": {"child_session_id": parent, "message": "suspend " + p_before}}}).encode() + b"\n")
            parent_sockets.append(conn)
            drop_thread.join(timeout=30)
            assert not drop_thread.is_alive(), "parent peer proxy did not receive submit"
            if proxy_errors:
                raise proxy_errors[0]
        finally:
            proxy.close()
            parent_control.unlink(missing_ok=True)
            parent_saved.rename(parent_control)
        suspend_gates = {p_before: threading.Event()}
        wake_queue, close_gate = relay_gate(child2_root, suspend_gates, parent_sockets)
        try:
            previous_logs = set((lab.data / "logs").glob("mj-daemon-*.log"))
            run("sessions", "--json")
            def parent_attached():
                for log in set((lab.data / "logs").glob("mj-daemon-*.log")) - previous_logs:
                    if f"session view publication session_id={parent}" in log.read_text():
                        return True
                return False
            wait_for(parent_attached, "parent actor attachment")
            paused_pid = int((root / "worker.pid").read_text())
            os.kill(paused_pid, signal.SIGSTOP)
            def parent_row(ident):
                with sqlite3.connect(f"file:{lab.data / 'mj.sqlite3'}?mode=ro", uri=True) as db:
                    return db.execute("SELECT o.failure,a.uncertain_reason FROM mailbox_outbox o JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key WHERE o.event_key=?", ("session-message-" + ident,)).fetchone()
            def parent_state():
                with sqlite3.connect(f"file:{lab.data / 'mj.sqlite3'}?mode=ro", uri=True) as db:
                    return db.execute("SELECT state,close_kind FROM sessions WHERE session_id=?", (parent,)).fetchone()
            suspend_gates[p_before].set()
            wake_queue()
            assert wait_for(lambda: parent_row(p_before), "parent catch-up before suspend") == (None, None)
            run("suspend", "--session", parent, "--without-checkpoint", "--yes", "--interrupt")
            wait_for(lambda: parent_state() == ("stopped", "suspend"), "parent suspension")
            with contextlib.suppress(ProcessLookupError):
                os.kill(paused_pid, signal.SIGCONT)
            paused_pid = None
            assert parent_row(p_before) == (None, None), parent_row(p_before)
        finally:
            close_gate()
            for conn in parent_sockets:
                conn.close()
        print(json.dumps({"result": "passed", "protocol": protocol, "peer_accepted": True, "peer_refused": True, "peer_unconfirmed": True, "suspend": "unconfirmed peer attempt pending across suspension", "permanent_close": "projected receipts accepted; unconfirmed catch-up uncertain"}), flush=True)

    finally:
        errors = []
        if paused_pid is not None:
            with contextlib.suppress(ProcessLookupError):
                os.kill(paused_pid, signal.SIGCONT)
        try:
            if run:
                for session in reversed(sessions):
                    result = run("destroy", "--session", session, check=False)
                    if result.returncode and "unknown session" not in result.stderr:
                        errors.append(f"destroy failed: {result.stderr}")
                result = run("daemon", "stop", check=False)
                if result.returncode:
                    errors.append(f"daemon stop failed: {result.stderr}")
        finally:
            lab.cleanup_owned()
            leak = lab.leak_report()
            if leak:
                errors.append(leak)
            else:
                lab.remove_runtime()
            if errors:
                raise RuntimeError("; ".join(errors))
            print(json.dumps({"cleanup": "passed", "leaked_processes": 0}))


if __name__ == "__main__":
    main()
