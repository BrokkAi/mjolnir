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
import subprocess
import sys
import threading
import time
import tomllib

from mirror_manifest import read_mirror
from reliability_lab import Lab, ScenarioFailure, TIMEOUT, process_is_running


HOOKS = [
    "daemon_metadata_before_listening",
    "journal_append_before_snapshot_publication",
    "config_replacement_before_reference_migration",
    "lifecycle_reservation_before_result_publication",
    "relay_projection_before_revision_publication",
    "live_sync_published_before_cleanup",
    "live_sync_build_before_publish",
    "live_sync_worker_prepared",
    "live_suspend_published_intent",
    "live_suspend_worker_stopped",
    "live_suspend_seal_committed",
    "live_suspend_cancel_after_publication",
]

SLOW_PROFILE = "slow"


def add_slow_profile(lab: Lab) -> None:
    """Give the daemon a profile whose discovery outlasts the run.

    Its bridge takes ten minutes to open a session, so the probe is in flight
    when a daemon crashes or stops after `wait_slow_probe`, and `leak_report`
    proves that the probe ended with the daemon.
    """
    path = lab.config / "config.toml"
    config = path.read_text()
    fake = config.split("[profiles.fake]", 1)[1].split("\n[", 1)[0]
    slow = fake.replace('MJ_FAKE_ACP_DELAY_MS = "0"', 'MJ_FAKE_ACP_DELAY_MS = "600000"')
    if slow == fake:
        raise ScenarioFailure("the fake profile has no reply delay to raise")
    log = json.dumps(str(lab.runtime_root / "fake-acp.log"))
    if log not in slow:
        raise ScenarioFailure("the fake profile does not name its bridge log")
    slow = slow.replace(log, json.dumps(str(slow_probe_log(lab))))
    path.write_text(f"{config}\n[profiles.{SLOW_PROFILE}]{slow}\n")


def slow_probe_log(lab: Lab) -> pathlib.Path:
    return lab.runtime_root / "slow-acp.log"


def wait_slow_probe(lab: Lab) -> None:
    """Wait until the running daemon's slow probe is opening its session.

    The bridge logs the request before it delays. Removing the log makes the
    next wait see only the next daemon's probe. A run's first probe downloads
    the managed Node.js, which alone can take most of TIMEOUT.
    """
    log = slow_probe_log(lab)
    deadline = time.monotonic() + 3 * TIMEOUT
    while time.monotonic() < deadline:
        with contextlib.suppress(FileNotFoundError):
            if '"session/new"' in log.read_text():
                log.unlink()
                lab.record_action("slow-probe-running")
                return
        time.sleep(0.05)
    raise ScenarioFailure("the slow profile's probe never opened a session")


def check_profiles(lab: Lab) -> None:
    """Fail if the daemon added a profile for an agent this machine has."""
    with (lab.config / "config.toml").open("rb") as config_file:
        detected = set(tomllib.load(config_file)["profiles"]) - {"fake", SLOW_PROFILE}
    if detected:
        raise ScenarioFailure(
            f"the daemon detected this machine's agents: {sorted(detected)}; hide them in HOST_AGENTS"
        )


def wait_hook(lab: Lab, hook: str) -> int:
    marker = lab.hooks / f"{hook}.reached"
    deadline = time.monotonic() + TIMEOUT
    while time.monotonic() < deadline:
        with contextlib.suppress(OSError, ValueError):
            line = marker.read_text().strip()
            pid = int(line.removeprefix("pid="))
            if process_is_running(pid):
                lab.record_action("hook-reached", hook=hook, pid=pid)
                return pid
        time.sleep(0.02)
    raise ScenarioFailure(
        f"timed out waiting for test hook {hook}. Build both mj and mj-worker "
        "with GOFLAGS=-tags=mjtesthooks,testhooks go/scripts/build.sh"
    )


def kill_hook_owner(lab: Lab, hook: str, pid: int) -> None:
    deadline = time.monotonic() + 2
    while pid not in lab.owned_pids():
        if time.monotonic() >= deadline:
            raise ScenarioFailure(f"hook {hook} named unowned process {pid}")
        time.sleep(0.02)
    os.kill(pid, signal.SIGKILL)
    deadline = time.monotonic() + 5
    while time.monotonic() < deadline:
        if not process_is_running(pid):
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
    found: dict[str, object] = {}

    def in_state(value: dict[str, object]) -> bool:
        row = lab.session_titled(value, title)
        if row is None or row.get("state") not in states:
            return False
        found.update(row)
        return True

    lab.wait_snapshot(in_state, f"session {title} in {sorted(states)}")
    return found


def resume_session(lab: Lab, session_id: str, workspace_id: str) -> None:
    """Resume onto localhost and wait until the session runs.

    A session can read as suspended while its suspend still holds admission;
    phone action admission then refuses with SessionBusy (HTTP 409) before
    starting any work, so the unaccepted resume is retried.
    """
    deadline = time.monotonic() + TIMEOUT
    while True:
        status, result = lab.request("POST", "/api/v1/actions", {
            "action": "resume", "session_id": session_id, "workspace_id": workspace_id,
            "profile_id": "fake", "target_id": "localhost", "queue": "start",
        })
        if status == 202:
            break
        if status != 409 or "another operation is already running" not in repr(result) or time.monotonic() >= deadline:
            raise ScenarioFailure(f"resume returned {status}: {result!r}")
        time.sleep(0.1)
    lab.wait_snapshot(
        lambda value: (lab.session(value, session_id) or {}).get("state") == "running",
        f"session {session_id} running",
    )


def logical_mirror_file(directory: pathlib.Path, entry: dict) -> bytes:
    """The bytes a published mirror file stands for, as mj-checkpoint reads them.

    A SQLite file is its base layer overlaid with page patches
    (`openPublishedFile` in go/internal/sessionruntime/live_sync.go); other files are
    their storage limited to the recorded length.
    """
    base = (directory / entry["storage"]).read_bytes()
    if entry["sync_type"] != "sqlite_pages":
        return base[:entry["len"]]
    size = entry["page_size"]
    pages: list[bytes | None] = [base[i:i + size] for i in range(0, len(base) - len(base) % size, size)]
    for patch in entry["patches"]:
        data = (directory / patch["storage"]).read_bytes()
        pages = (pages + [None] * patch["page_count"])[:patch["page_count"]]
        for offset, page in enumerate(patch["pages"]):
            if page >= len(pages):
                raise ScenarioFailure(f"SQLite patch page out of bounds: {entry['path']}")
            start = patch["data_offset"] + offset * size
            pages[page] = data[start:start + size]
    if any(page is None or len(page) != size for page in pages):
        raise ScenarioFailure(f"incomplete SQLite page layers: {entry['path']}")
    return b"".join(pages)


def published_mirror(lab: Lab, session_id: str) -> tuple[int, str] | None:
    """Verify the session's published mirror and return its generation and build.

    Live sync may publish a newer generation and delete the old build while it
    is read. A failure is reported only if the generation read is still the
    current one; otherwise the new generation is verified instead.
    """
    directory = lab.data / "session-mirrors" / session_id

    deadline = time.monotonic() + TIMEOUT
    row = read_mirror(lab.data, session_id, live=True)
    while row is not None:
        generation, build, manifest, _ = row
        try:
            for entry in manifest["files"]:
                data = logical_mirror_file(directory, entry)
                if len(data) != entry["len"]:
                    raise ScenarioFailure(f"truncated published file: {entry['path']}")
                unit = {"sqlite_pages": entry["page_size"], "whole_file": None}.get(entry["sync_type"], 1048576)
                if unit is None:
                    if hashlib.sha256(data).hexdigest() != entry["sha256"]:
                        raise ScenarioFailure(f"published hash mismatch: {entry['path']}")
                else:
                    hashes = entry["page_hashes"] if entry["sync_type"] == "sqlite_pages" else entry["chunk_hashes"]
                    if [hashlib.sha256(data[i:i + unit]).hexdigest() for i in range(0, len(data), unit)] != hashes:
                        raise ScenarioFailure(f"published chunk mismatch: {entry['path']}")
            return generation, build
        except (OSError, ScenarioFailure) as failure:
            row = read_mirror(lab.data, session_id, live=True)
            if row is None or row[0] <= generation or time.monotonic() >= deadline:
                raise ScenarioFailure(f"published generation {generation} is invalid: {failure}") from failure
    return None


def wait_removed(paths: set[pathlib.Path]) -> None:
    deadline = time.monotonic() + TIMEOUT
    while left := [path for path in paths if path.exists()]:
        if time.monotonic() >= deadline:
            raise ScenarioFailure(f"cleanup left paths on disk: {sorted(map(str, left))}")
        time.sleep(0.05)


@contextlib.contextmanager
def crashed_daemon(lab: Lab, hook: str):
    pid = wait_hook(lab, hook)
    wait_slow_probe(lab)
    staged = set((lab.data / "private-staging").glob(f"p{pid}-*"))
    if not staged:
        raise ScenarioFailure("the running slow probe has no staged directory")
    kill_hook_owner(lab, hook, pid)
    lab.daemon_pid = None
    yield
    wait_removed(staged)
    lab.record_action("staging-cleared", count=len(staged))


def crash_and_restart_daemon(lab: Lab, hook: str, port: int, ordinal: int) -> None:
    with crashed_daemon(lab, hook):
        restart_after_daemon_crash(lab, port, ordinal)


def restart_at_publication(
    lab: Lab, hook: str, port: int, session_id: str, expected: tuple[int, str],
    *, old_build: pathlib.Path | None = None,
) -> None:
    with crashed_daemon(lab, hook):
        if old_build is None:
            # Only the first restart should pause the next publication.
            (lab.hooks / f"{hook}.reached").unlink()
            (lab.hooks / f"{hook}.continue").unlink()
        root = lab.data / "workers" / session_id
        wait_removed(set((root / "sync-staging").iterdir()))
        worker = int((root / "worker.pid").read_text())
        if worker not in lab.owned_pids():
            raise ScenarioFailure(f"cannot pause unowned worker {worker}")
        # Do not let reattachment repair a missing generation. The daemon
        # sweeps temporary archives only after finishing the mirror sweep.
        os.kill(worker, signal.SIGSTOP)
        try:
            probe = lab.data / "mirror-archive-temp" / "sweep-probe"
            probe.mkdir(parents=True)
            restart_after_daemon_crash(lab, port, 1 if old_build is None else 2)
            wait_removed({probe})
            current = published_mirror(lab, session_id)
            if current != expected:
                raise ScenarioFailure(f"restart lost publication {expected}, got {current}")
            if old_build is not None and old_build.exists():
                raise ScenarioFailure(f"restart did not clean up {old_build}")
            lab.record_action("restart-validated", hook=hook, published=current)
        finally:
            os.kill(worker, signal.SIGCONT)


def run_hook(lab: Lab, hook: str) -> None:
    port = lab.prepare()
    add_slow_profile(lab)
    if hook.startswith("live_suspend_"):
        origin = lab.runtime_root / "origin.git"
        lab.git_output(["init", "--bare", "--initial-branch=main", str(origin)])
        lab.git_output(["remote", "add", "origin", str(origin)], lab.project)
        lab.git_output(["push", "-u", "origin", "main"], lab.project)
        git_port = lab.free_port()
        lab.git_daemon = subprocess.Popen(
            ["git", "daemon", "--reuseaddr", "--export-all", "--listen=127.0.0.1",
             f"--port={git_port}", f"--base-path={lab.runtime_root}", str(lab.runtime_root)],
            env=lab.environment(), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        origin_url = f"git://127.0.0.1:{git_port}/origin.git"
        deadline = time.monotonic() + TIMEOUT
        while time.monotonic() < deadline:
            result = subprocess.run(["git", "ls-remote", origin_url], env=lab.environment(),
                                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            if result.returncode == 0:
                break
            if lab.git_daemon.poll() is not None:
                raise ScenarioFailure("fixture git daemon exited")
            time.sleep(0.05)
        else:
            raise ScenarioFailure("fixture git daemon did not start")
        lab.git_output(["remote", "set-url", "origin", origin_url], lab.project)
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

    if hook in {"live_suspend_published_intent", "live_suspend_worker_stopped", "live_suspend_seal_committed", "live_suspend_cancel_after_publication"}:
        session = wait_session(lab, title, {"running"})
        session_id = str(session["id"])
        raw = lab.project / "raw-sentinel"
        raw.write_text("raw directory survives\n")
        checkout = lab.project / ".mj" / "clones" / session_id
        (checkout / "restore-sentinel").write_text("last published contents\n")
        lab.git_output(["add", "restore-sentinel"], checkout)
        # The session's startup can still be settling when it reads running.
        lab.suspend_when_quiet(session_id)
        wait_hook(lab, hook)
        with sqlite3.connect(f"file:{lab.data / 'mj.sqlite3'}?mode=ro", uri=True) as db:
            table = "session_mirror_seals" if hook == "live_suspend_seal_committed" else "session_suspend_generations"
            row = db.execute(f"SELECT m.generation, s.generation FROM session_mirrors m JOIN {table} s USING(session_id) WHERE m.session_id=?", (session_id,)).fetchone()
        if row is None or row[0] != row[1]:
            raise ScenarioFailure(f"published intent does not name the mirror: {row!r}")
        if hook == "live_suspend_cancel_after_publication":
            status, result = lab.request("POST", "/api/v1/actions", {
                "action": "cancel", "session_id": session_id,
            })
            # Suspend stays cancellable until its worker stop is requested.
            if status != 202:
                raise ScenarioFailure(f"cancel returned {status}: {result!r}")
            (lab.hooks / f"{hook}.continue").write_text("release after cancel\n")
            deadline = time.monotonic() + TIMEOUT
            while time.monotonic() < deadline:
                with sqlite3.connect(f"file:{lab.data / 'mj.sqlite3'}?mode=ro", uri=True) as db:
                    state = db.execute("SELECT state FROM sessions WHERE session_id=?", (session_id,)).fetchone()[0]
                if state in {"running", "stopped"}:
                    break
                time.sleep(0.05)
            else:
                raise ScenarioFailure("cancelled suspend did not settle")
            if state != "running":
                raise ScenarioFailure(f"cancelled suspend settled {state} instead of rolling back")
            if raw.read_text() != "raw directory survives\n" or not checkout.is_dir():
                raise ScenarioFailure("cancel rollback removed the checkout or changed the raw project")
            if (checkout / "restore-sentinel").read_text() != "last published contents\n":
                raise ScenarioFailure("cancel rollback changed the working tree")
            lab.record_action("cancel-validated", state=state, generation=row[0])
            lab.wait_snapshot(
                lambda value: (item := lab.session(value, session_id) or {}).get("state") == "running"
                and item.get("operation") is None
                and item.get("capabilities", {}).get("suspend"),
                "cancelled suspend to finish",
            )
            lab.suspend_when_quiet(session_id)
        else:
            crash_and_restart_daemon(lab, hook, port, 1)
        wait_session(lab, title, {"suspended"})
        if raw.read_text() != "raw directory survives\n":
            raise ScenarioFailure("suspend changed the raw project")
        with sqlite3.connect(f"file:{lab.data / 'mj.sqlite3'}?mode=ro", uri=True) as db:
            seal = db.execute("SELECT m.generation, s.generation FROM session_mirrors m JOIN session_mirror_seals s USING(session_id) WHERE m.session_id=?", (session_id,)).fetchone()
        if seal is None or seal[0] != seal[1]:
            raise ScenarioFailure(f"suspend recovered without a sealed generation: {seal!r}")
        resume_session(lab, session_id, one_workspace(lab)["id"])
        if (checkout / "restore-sentinel").read_text() != "last published contents\n":
            raise ScenarioFailure("resume did not restore the published working tree")
        lab.record_action("restart-validated", hook=hook, generation=row[0])
        return

    if hook.startswith("live_sync_"):
        # Session creation is asynchronous. Give provisioning its own wait
        # before timing the first sync on attachment.
        session_id = str(wait_session(lab, title, {"running"})["id"])
        pid = wait_hook(lab, hook)
        previous = published_mirror(lab, session_id)
        if hook != "live_sync_published_before_cleanup" and previous is not None:
            raise ScenarioFailure("unpublished first build was already visible")

        if hook == "live_sync_worker_prepared":
            raw = lab.project / "raw-sentinel"
            raw.write_text("raw directory survives\n")
            kill_hook_owner(lab, hook, pid)
            wait_slow_probe(lab)
            lab.stop_daemon()
            lab.daemon_pid = None
            restart_after_daemon_crash(lab, port, 1)
            if raw.read_text() != "raw directory survives\n":
                raise ScenarioFailure("worker crash changed the raw project")
        elif hook == "live_sync_published_before_cleanup":
            if previous is None:
                raise ScenarioFailure("publication hook reached without a published generation")
            old_build = lab.data / "session-mirrors" / session_id / previous[1]
            restart_at_publication(lab, hook, port, session_id, previous)
            wait_session(lab, title, {"running"})
            # Reattachment triggers another sync, held before old-build cleanup.
            wait_hook(lab, hook)
            replacement = published_mirror(lab, session_id)
            if replacement is None or replacement[0] <= previous[0] or replacement[1] == previous[1]:
                raise ScenarioFailure(f"expected a replacement for {previous}, got {replacement}")
            if not old_build.is_dir():
                raise ScenarioFailure(f"old build already removed at publication: {old_build}")
            restart_at_publication(lab, hook, port, session_id, replacement, old_build=old_build)
            wait_session(lab, title, {"running"})
            lab.record_action("replacement-cleaned", previous=previous, published=replacement)
            return
        else:
            crash_and_restart_daemon(lab, hook, port, 1)

        wait_session(lab, title, {"running"})
        deadline = time.monotonic() + TIMEOUT
        while (current := published_mirror(lab, session_id)) is None:
            if time.monotonic() >= deadline:
                raise ScenarioFailure("no published generation after restart")
            time.sleep(0.05)
        lab.record_action("restart-validated", hook=hook, published=current)
        return

    if hook == "journal_append_before_snapshot_publication":
        pid = wait_hook(lab, hook)
        kill_hook_owner(lab, hook, pid)
        # The create may recover the target or fail safely. It must settle,
        # retain a responsive daemon, and leave SQLite internally consistent.
        deadline = time.monotonic() + TIMEOUT
        while time.monotonic() < deadline:
            session = lab.session_titled(lab.snapshot(), title)
            if session is None or session.get("state") in {"running", "error", "suspended"}:
                break
            time.sleep(0.1)
        else:
            raise ScenarioFailure("worker journal crash left provisioning permanently active")
        lab.record_action("restart-validated", hook=hook)
        return

    if hook == "relay_projection_before_revision_publication":
        # The daemon's serving loop is held inside a session publication here.
        # A new connection must still be accepted and answered.
        wait_hook(lab, hook)
        lab.command("daemon", "status", timeout=10)
        lab.record_action("client-served-during-publication", hook=hook)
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
        # A hook can leave a turn in flight; this teardown stops it regardless.
        lab.suspend_when_quiet(session_id, interrupt=True)
        lab.wait_snapshot(
            lambda value, selected=session_id: (lab.session(value, selected) or {}).get("state")
            == "suspended",
            f"stopped session {session_id}",
        )
    for client in lab.clients:
        client.terminate()
    if lab.daemon_pid is not None:
        lab.stop_daemon()
    lab.integrity()
    check_profiles(lab)
    git_daemon = getattr(lab, "git_daemon", None)
    if git_daemon is not None:
        git_daemon.terminate()
        git_daemon.wait(timeout=5)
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
        wait_slow_probe(lab)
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
