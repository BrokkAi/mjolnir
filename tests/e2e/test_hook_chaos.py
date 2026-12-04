#!/usr/bin/env python3
"""Kill Hel at compiled-in durability boundaries and validate restart safety."""

from __future__ import annotations

import argparse
import contextlib
import hashlib
import json
import os
import pathlib
import signal
import sqlite3
import sys
import threading
import time
import tomllib

from reliability_lab import Lab, ScenarioFailure, TIMEOUT


HOOKS = [
    "daemon_metadata_before_listening",
    "journal_append_before_snapshot_publication",
    "config_replacement_before_reference_migration",
    "lifecycle_reservation_before_result_publication",
    "relay_projection_before_revision_publication",
    "live_sync_published_before_cleanup",
    "live_sync_build_before_publish",
    "live_sync_worker_prepared",
]


def wait_hook(lab: Lab, hook: str) -> int:
    marker = lab.hooks / f"{hook}.reached"
    deadline = time.monotonic() + TIMEOUT
    while time.monotonic() < deadline:
        with contextlib.suppress(OSError, ValueError):
            line = marker.read_text().strip()
            pid = int(line.removeprefix("pid="))
            if pathlib.Path(f"/proc/{pid}").exists():
                lab.record_action("hook-reached", hook=hook, pid=pid)
                return pid
        time.sleep(0.02)
    raise ScenarioFailure(f"timed out waiting for test hook {hook}")


def kill_hook_owner(lab: Lab, hook: str, pid: int) -> None:
    deadline = time.monotonic() + 2
    while pid not in lab.owned_pids():
        if time.monotonic() >= deadline:
            raise ScenarioFailure(f"hook {hook} named unowned process {pid}")
        time.sleep(0.02)
    os.kill(pid, signal.SIGKILL)
    deadline = time.monotonic() + 5
    while time.monotonic() < deadline:
        status = pathlib.Path(f"/proc/{pid}/stat")
        try:
            fields = status.read_text().split()
        except FileNotFoundError:
            break
        if len(fields) > 2 and fields[2] == "Z":
            break
        time.sleep(0.02)
    else:
        raise ScenarioFailure(f"hook owner {pid} survived SIGKILL")
    lab.record_process("killed", hook, pid)
    (lab.hooks / f"{hook}.continue").write_text("continue after first crash\n")


def start_dashboard(lab: Lab, name: str, create_workspace: bool) -> object:
    client = lab.start_tui(name)
    deadline = time.monotonic() + TIMEOUT
    while time.monotonic() < deadline:
        screen = client.text()
        if "Sessions" in screen:
            return client
        if "Workspaces" in screen:
            client.send(b"\r\r" if create_workspace else b"\r")
            client.wait_for("Sessions")
            return client
        if client.process.poll() is not None:
            raise ScenarioFailure(f"{name} exited before reaching the dashboard")
        time.sleep(0.05)
    raise ScenarioFailure(f"{name} did not reach a workspace screen: {client.text()[-4000:]}")


def login_web(lab: Lab, port: int) -> None:
    code, pid = lab.wait_daemon_status(port)
    lab.daemon_pid = pid
    status, _ = lab.request("POST", "/auth/session", {"code": code})
    if status != 204:
        raise ScenarioFailure(f"web login returned {status}")


def restart_after_daemon_crash(lab: Lab, port: int, ordinal: int) -> object:
    client = start_dashboard(lab, f"restart-{ordinal}", create_workspace=False)
    login_web(lab, port)
    lab.record_action("daemon-restarted", pid=lab.daemon_pid)
    return client


def one_workspace(lab: Lab) -> dict[str, object]:
    snapshot = lab.snapshot()
    workspaces = snapshot.get("workspaces", [])
    if not isinstance(workspaces, list) or len(workspaces) != 1:
        raise ScenarioFailure(f"expected one workspace: {workspaces!r}")
    return workspaces[0]


def start_session(lab: Lab, title: str) -> str:
    workspace = one_workspace(lab)
    status, _ = lab.request(
        "POST",
        "/api/v1/actions",
        {
            "action": "new",
            "workspace_id": workspace["id"],
            "profile_id": "fake",
            "bundle_id": "fixture",
            "target_id": "localhost",
            "title": title,
            "project_directory": str(lab.project),
        },
    )
    if status != 202:
        raise ScenarioFailure(f"new action returned {status}")
    lab.record_action("new-session", title=title)
    return title


def start_daemon_lifecycle_session(lab: Lab, title: str) -> str:
    workspace = one_workspace(lab)
    reply = lab.terminal_request(
        "/api/v1/sessions/create",
        {
            "workspace_id": workspace["id"],
            "profile_id": "fake",
            "bundle_id": "fixture",
            "project_directory": str(lab.project),
            "target_template_id": "localhost",
            "additional_mounts": [],
            "resource_allocation": None,
            "title": title,
            "session_title_override": title,
        },
    )
    if not isinstance(reply, dict):
        raise ScenarioFailure(f"unexpected start-create reply: {reply!r}")
    session = reply.get("session", {})
    session_id = session.get("id")
    if not isinstance(session_id, str):
        raise ScenarioFailure(f"start-create reply omitted its session id: {reply!r}")
    lab.record_action("new-daemon-session", title=title, session_id=session_id)
    return session_id


def wait_session(lab: Lab, title: str, states: set[str]) -> dict[str, object]:
    snapshot = lab.wait_snapshot(
        lambda value: any(
            item.get("title") == title and item.get("state") in states
            for item in value.get("sessions", [])
        ),
        f"session {title} in {sorted(states)}",
    )
    return next(item for item in snapshot["sessions"] if item["title"] == title)


def crash_and_restart_daemon(lab: Lab, hook: str, port: int, ordinal: int) -> object:
    pid = wait_hook(lab, hook)
    kill_hook_owner(lab, hook, pid)
    if lab.daemon_pid == pid:
        lab.daemon_pid = None
    return restart_after_daemon_crash(lab, port, ordinal)


def run_hook(lab: Lab, hook: str) -> None:
    port = lab.prepare()
    first = lab.start_tui("initial")

    if hook == "daemon_metadata_before_listening":
        pid = wait_hook(lab, hook)
        kill_hook_owner(lab, hook, pid)
        first.terminate()
        start_dashboard(lab, "restart-1", create_workspace=True)
        login_web(lab, port)
        one_workspace(lab)
        lab.record_action("restart-validated", hook=hook)
        return

    first.wait_for("Workspaces")
    first.send(b"\r\r")
    first.wait_for("Sessions")
    login_web(lab, port)

    if hook == "config_replacement_before_reference_migration":
        outcome: list[object] = []

        def rename() -> None:
            try:
                outcome.append(
                    lab.terminal_request(
                        "/api/v1/setup/targets/rename",
                        {"old_id": "localhost", "new_id": "local-renamed"},
                    )
                )
            except BaseException as error:
                outcome.append(error)

        thread = threading.Thread(target=rename, name="rename-target")
        thread.start()
        marker = lab.hooks / f"{hook}.reached"
        deadline = time.monotonic() + TIMEOUT
        while time.monotonic() < deadline and not marker.exists():
            if not thread.is_alive():
                thread.join()
                raise ScenarioFailure(
                    f"rename request completed before reaching its durability hook: {outcome!r}"
                )
            time.sleep(0.02)
        crash_and_restart_daemon(lab, hook, port, 1)
        thread.join(timeout=5)
        if thread.is_alive():
            raise ScenarioFailure("rename request did not unblock after daemon crash")
        snapshot = lab.snapshot()
        target_ids = {item["id"] for item in snapshot.get("targets", [])}
        # `localhost` is a standard local target the daemon always offers, so
        # the snapshot lists it again once the configured entry is renamed
        # away. The config file is what says the rename itself finished.
        with (lab.config / "config.toml").open("rb") as config_file:
            configured = set(tomllib.load(config_file).get("targets", {}))
        if (
            "local-renamed" not in target_ids
            or "local-renamed" not in configured
            or "localhost" in configured
        ):
            raise ScenarioFailure(
                f"config rename did not recover: served={sorted(target_ids)} "
                f"configured={sorted(configured)}"
            )
        lab.record_action("restart-validated", hook=hook)
        return

    title = f"hook-{hook[:18]}"

    if hook == "lifecycle_reservation_before_result_publication":
        start_daemon_lifecycle_session(lab, title)
        crash_and_restart_daemon(lab, hook, port, 1)
        wait_session(lab, title, {"running"})
        lab.record_action("restart-validated", hook=hook)
        return

    start_session(lab, title)

    if hook == "live_sync_worker_prepared":
        pid = wait_hook(lab, hook)
        raw = lab.project / "raw-sentinel"
        raw.write_text("raw directory survives\n")
        with sqlite3.connect(f"file:{lab.data / 'mj.sqlite3'}?mode=ro", uri=True) as db:
            if db.execute("SELECT 1 FROM session_mirrors").fetchone() is not None:
                raise ScenarioFailure("worker staged first generation after publication")
        kill_hook_owner(lab, hook, pid)
        lab.stop_daemon()
        lab.daemon_pid = None
        restart_after_daemon_crash(lab, port, 1)
        session = wait_session(lab, title, {"running", "error"})
        if raw.read_text() != "raw directory survives\n":
            raise ScenarioFailure("worker crash changed the raw project")
        with sqlite3.connect(f"file:{lab.data / 'mj.sqlite3'}?mode=ro", uri=True) as db:
            if db.execute("SELECT 1 FROM session_mirrors").fetchone() is not None:
                raise ScenarioFailure("worker staged data became a published generation")
        lab.record_action("restart-validated", hook=hook, state=session["state"])
        return

    if hook in {"live_sync_published_before_cleanup", "live_sync_build_before_publish"}:
        if hook == "live_sync_build_before_publish":
            wait_hook(lab, hook)
            with sqlite3.connect(f"file:{lab.data / 'mj.sqlite3'}?mode=ro", uri=True) as db:
                if db.execute("SELECT 1 FROM session_mirrors").fetchone() is not None:
                    raise ScenarioFailure("unpublished first build was already visible")
        crash_and_restart_daemon(lab, hook, port, 1)
        session = wait_session(lab, title, {"running"})
        session_id = str(session["id"])
        deadline = time.monotonic() + TIMEOUT
        row = None
        while row is None and time.monotonic() < deadline:
            with sqlite3.connect(f"file:{lab.data / 'mj.sqlite3'}?mode=ro", uri=True) as db:
                row = db.execute("SELECT build_dir, manifest_json FROM session_mirrors WHERE session_id=?", (session_id,)).fetchone()
            if row is None:
                time.sleep(0.05)
        if row is None:
            raise ScenarioFailure("no published generation after restart")
        build, manifest_json = row
        directory = lab.data / "session-mirrors" / session_id
        manifest = json.loads(manifest_json)
        if json.loads((directory / build / "manifest.json").read_text()) != manifest:
            raise ScenarioFailure("published manifest differs from durable build")
        for entry in manifest["files"]:
            data = (directory / entry["storage"]).read_bytes()[:entry["len"]]
            if len(data) != entry["len"]:
                raise ScenarioFailure(f"truncated published file: {entry['path']}")
            if entry["sha256"] and hashlib.sha256(data).hexdigest() != entry["sha256"]:
                raise ScenarioFailure(f"published hash mismatch: {entry['path']}")
            if entry["chunk_hashes"]:
                chunks = [hashlib.sha256(data[i:i + 1048576]).hexdigest() for i in range(0, len(data), 1048576)]
                if chunks != entry["chunk_hashes"]:
                    raise ScenarioFailure(f"published chunk mismatch: {entry['path']}")
        lab.record_action("restart-validated", hook=hook, build=build)
        return

    if hook == "journal_append_before_snapshot_publication":
        pid = wait_hook(lab, hook)
        kill_hook_owner(lab, hook, pid)
        # The create may recover the target or fail safely. It must settle,
        # retain a responsive daemon, and leave SQLite internally consistent.
        deadline = time.monotonic() + TIMEOUT
        while time.monotonic() < deadline:
            snapshot = lab.snapshot()
            session = next(
                (item for item in snapshot.get("sessions", []) if item.get("title") == title),
                None,
            )
            if session is None or session.get("state") in {"running", "error", "suspended"}:
                break
            time.sleep(0.1)
        else:
            raise ScenarioFailure("worker journal crash left provisioning permanently active")
        lab.record_action("restart-validated", hook=hook)
        return

    if hook == "relay_projection_before_revision_publication":
        crash_and_restart_daemon(lab, hook, port, 1)
        wait_session(lab, title, {"running"})
        lab.record_action("restart-validated", hook=hook)
        return

    raise ScenarioFailure(f"unimplemented hook scenario {hook}")


def finish(lab: Lab) -> None:
    snapshot = lab.snapshot()
    for session in snapshot.get("sessions", []):
        if session.get("state") == "suspended":
            continue
        session_id = str(session["id"])
        status, _ = lab.request(
            "POST", "/api/v1/actions", {"action": "suspend", "session_id": session_id}
        )
        if status != 202:
            raise ScenarioFailure(f"close action for {session_id} returned {status}")
        lab.wait_snapshot(
            lambda value, selected=session_id: any(
                item.get("id") == selected and item.get("state") == "suspended"
                for item in value.get("sessions", [])
            ),
            f"stopped session {session_id}",
        )
    for client in lab.clients:
        client.terminate()
    if lab.daemon_pid is not None:
        lab.stop_daemon()
    lab.integrity()
    leaks = lab.leak_report()
    if leaks:
        raise ScenarioFailure(leaks)
    lab.capture_process_tree()
    lab.trace["finished_at"] = lab.timestamp()
    lab.trace["outcome"] = "passed"
    lab.write_trace()


def run_one(binary: pathlib.Path, hook: str, seed: int) -> None:
    lab = Lab(binary, f"test-hook-{hook}", seed)
    lab.hook_name = hook
    print(f"hook-chaos: hook={hook} artifacts={lab.root}", flush=True)
    try:
        run_hook(lab, hook)
        finish(lab)
    except BaseException as error:
        lab.trace["finished_at"] = lab.timestamp()
        lab.trace["outcome"] = "failed"
        lab.trace["failure"] = str(error)
        lab.write_trace()
        # Before cleanup, not after: cleanup kills whatever leaked, and a tree
        # captured then shows a tidy machine and explains nothing.
        lab.capture_process_tree()
        lab.cleanup_owned()
        with contextlib.suppress(Exception):
            lab.integrity()
        lab.preserve_runtime()
        lab.remove_runtime()
        print(f"hook-chaos: failed hook={hook}: {error}", file=sys.stderr)
        raise
    lab.preserve_runtime()
    lab.remove_runtime()
    print(f"hook-chaos: passed hook={hook} leaks=0", flush=True)


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--hook", choices=["all", *HOOKS], default="all")
    parser.add_argument("--seed", type=int, default=1)
    parser.add_argument("hel", type=pathlib.Path)
    args = parser.parse_args()
    if os.environ.get("MJ_CHAOS_ISOLATED") != "1":
        parser.error("set MJ_CHAOS_ISOLATED=1 only for a disposable test root")
    selected = HOOKS if args.hook == "all" else [args.hook]
    for index, hook in enumerate(selected):
        run_one(args.hel.resolve(), hook, args.seed + index)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
