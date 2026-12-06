#!/usr/bin/env python3
"""Exercise a cut-checked quiesce against an isolated daemon and real worker."""
import argparse
import json
import os
from pathlib import Path
import subprocess
import time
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
    lab = reliability_lab.Lab(args.mj, "cut-checked-quiesce", 0)
    session = None
    worker_pid = None
    run = None
    try:
        lab.prepare()
        with (lab.config / "config.toml").open("a") as config:
            config.write("\n[jev]\nenabled = false\n[github.watch]\nenabled = false\n")
        env = dict(lab.environment(), MJ_INSTANCE=args.instance, MJ_WORKER_BINARY=str(args.worker.resolve()))
        def run(*arguments, check=True):
            result = subprocess.run([str(args.mj.resolve()), "--instance", args.instance, *arguments],
                                    env=env, capture_output=True, text=True, timeout=120)
            if check and result.returncode:
                raise RuntimeError(f"{arguments}: {result.stdout} {result.stderr}")
            return result
        def git(path, *arguments):
            subprocess.run(["git", "-C", str(path), *map(str, arguments)], env=env,
                           capture_output=True, text=True, check=True, timeout=120)
        def record():
            endpoint = json.loads((lab.data / "api-endpoint.json").read_text())
            request = Request(f"http://{endpoint['address']}/api/v1/sessions/{session}/record",
                              headers={"Authorization": f"Bearer {endpoint['token']}"})
            with urlopen(request, timeout=10) as response:
                return json.load(response)["record"]
        origin = lab.runtime_root / "origin.git"
        git(lab.project, "init", "--bare", "--initial-branch=main", origin)
        git(lab.project, "remote", "add", "origin", origin)
        git(lab.project, "push", "-u", "origin", "main")
        run("workspaces", "create", "Cut checked", "--json")
        session = json.loads(run("new", "--workspace", "Cut checked", "--profile", "fake",
                                 "--target", "localhost", "--project-directory", str(lab.project),
                                 "--subagents", "none", "--json").stdout)["session_id"]
        row = wait_for(lambda: row if (row := record())["state"] == "running" else None, "worker ready")
        root = Path(row["target"]["worker_root"])
        checkout = Path(row["managed_worktree"]["worktree_root"])
        worker_pid = int((root / "worker.pid").read_text())
        run("daemon", "stop")
        with Relay(root / "control.sock") as relay:
            relay.hello()
            assert relay.protocol >= 107, relay.protocol
            barrier = "quiesce-e2e-barrier"
            relay.submit(barrier, "begin_checkpoint", {"reason": "cut-checked e2e"})
            state = wait_for(lambda: state if (state := relay.request("status")["data"]).get("checkpoint_barrier") == barrier and state.get("checkpoint_ready") else None, "ready checkpoint")
            expected = state["checkpoint_ready"]
            relay.submit("quiesce-e2e-spoiler", "record_notice", {"text": "spoil the cut"})
            try:
                relay.request("request_quiesce", {"operation": "quiesce-e2e-refused",
                    "checkout": str(checkout), "child_sessions": [], "barrier_command_id": barrier,
                    "expected": expected})
                raise AssertionError("spoiled cut was accepted")
            except RuntimeError as error:
                assert "invalid_state" in str(error), error
            assert not (root / "suspend-request.json").exists()
            assert reliability_lab.process_is_running(worker_pid), "refusal stopped the worker"
            relay.submit("quiesce-e2e-release", "release_checkpoint", {"barrier_command_id": barrier})
            wait_for(lambda: not relay.request("status")["data"].get("checkpoint_barrier"), "released checkpoint")
            barrier = "quiesce-e2e-final-barrier"
            relay.submit(barrier, "begin_checkpoint", {"reason": "cut-checked e2e"})
            state = wait_for(lambda: state if (state := relay.request("status")["data"]).get("checkpoint_barrier") == barrier and state.get("checkpoint_ready") else None, "second ready checkpoint")
            expected = state["checkpoint_ready"]
            (root / "suspend-operation.json").write_text(json.dumps({
                "operation": "quiesce-e2e-operation", "checkout": str(checkout), "child_sessions": []
            }))
            try:
                answer = relay.request("request_quiesce", {"operation": "quiesce-e2e-operation",
                    "checkout": str(checkout), "child_sessions": [], "barrier_command_id": barrier,
                    "expected": expected})
                assert answer["type"] == "quiesce_accepted", answer
            except (RuntimeError, OSError, json.JSONDecodeError):
                # The worker can close the connection after persisting acceptance.
                request = json.loads((root / "suspend-request.json").read_text())
                assert request["operation"] == "quiesce-e2e-operation", request
        receipt_path = root / "suspend-receipt.json"
        receipt = wait_for(lambda: json.loads(receipt_path.read_text()) if receipt_path.exists() else None, "quiescence receipt")
        assert receipt["operation"] == "quiesce-e2e-operation" and not receipt.get("error"), receipt
        wait_for(lambda: not reliability_lab.process_is_running(worker_pid), "worker exit")
        print(json.dumps({"result": "passed", "instance": args.instance, "protocol": 107, "quiescence": "accepted", "spoiled_cut": "refused"}))
    finally:
        cleanup_errors = []
        try:
            if session and run:
                result = run("destroy", "--session", session, check=False)
                if result.returncode:
                    cleanup_errors.append(f"destroy failed: {result.stderr}")
            if run:
                result = run("daemon", "stop", check=False)
                if result.returncode:
                    cleanup_errors.append(f"daemon stop failed: {result.stderr}")
        finally:
            lab.cleanup_owned()
            leak = lab.leak_report()
            if leak:
                cleanup_errors.append(leak)
            if cleanup_errors:
                raise RuntimeError("; ".join(cleanup_errors))
            print(json.dumps({"cleanup": "passed", "leaked_processes": 0}))


if __name__ == "__main__":
    main()
