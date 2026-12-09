#!/usr/bin/env python3
"""Verify unified selection across real TUI startup, clicks, filters and restart.

Build mj and mj-worker in the dev profile first (or pass ``--mj`` and
``--worker-binary`` for other builds, e.g. ``go/bin/mj``). Runs only in the
named selection-consistency instance with the existing lab's disposable
directories.
"""

from __future__ import annotations

import argparse
import os
import pathlib

from reliability_lab import Lab, ScenarioFailure
from tui_components_tmux import REPO_ROOT, TmuxController, locate_text

INSTANCE = "selection-consistency"


class SelectionLab(Lab):
    def __init__(self, hel, scenario, seed, worker_binary=None):
        super().__init__(hel, scenario, seed)
        self.worker_binary = worker_binary

    def environment(self):
        env = super().environment()
        worker = self.worker_binary
        if worker is None and os.environ.get("MJ_WORKER_BINARY"):
            worker = pathlib.Path(os.environ["MJ_WORKER_BINARY"]).resolve()
        env.update({
            "MJ_INSTANCE": INSTANCE,
            "MJOLNIR_NO_UPDATE_CHECK": "1",
            "SESSIONWIKI_DATA": str(self.runtime_root / "sessionwiki"),
            "TERM": "xterm-256color",
        })
        # Only an explicitly supplied worker is injected; otherwise leave
        # MJ_WORKER_BINARY unset so mj finds its sibling mj-worker.
        if worker is not None:
            env["MJ_WORKER_BINARY"] = str(worker)
        else:
            env.pop("MJ_WORKER_BINARY", None)
        return env

    def command(self, *args, **kwargs):
        return super().command("--instance", INSTANCE, *args, **kwargs)


class SelectionTerminal(TmuxController):
    def __init__(self, *args, project):
        super().__init__(*args)
        self.project = project

    def start(self, session, columns=180, rows=44):
        self.run("new-session", "-d", "-s", session, "-x", str(columns),
                 "-y", str(rows), "-c", str(self.project), "--",
                 str(self.binary), "--instance", INSTANCE)
        self.session = session


def exercise(lab, terminal):
    port = lab.prepare()
    with (lab.config / "config.toml").open("a") as config:
        config.write('\n[review]\nenabled = false\n')
    terminal.start("selection-setup")
    terminal.wait_for("Sessions")
    code, _ = lab.wait_daemon_status(port)
    status, _ = lab.request("POST", "/auth/session", {"code": code})
    if status != 204:
        raise ScenarioFailure(f"login failed: {status}")
    workspace = lab.snapshot()["workspaces"][0]["id"]
    for title, marker in [("Selection A", "alpha-selection-marker"),
                          ("Selection B", "beta-selection-marker")]:
        status, result = lab.request("POST", "/api/v1/actions", {
            "action": "new", "workspace_id": workspace, "profile_id": "fake",
            "bundle_id": "fixture", "target_id": "localhost", "title": title,
            "project_directory": str(lab.project),
        })
        if status != 202:
            raise ScenarioFailure(f"create failed: {status} {result}")
        snapshot = lab.wait_snapshot(lambda value: any(
            s.get("title") == title and s.get("state") == "running"
            for s in value.get("sessions", [])), f"{title} running")
        session = next(s for s in snapshot["sessions"] if s["title"] == title)
        status, result = lab.request("POST", "/api/v1/actions", {
            "action": "prompt", "session_id": session["id"], "text": marker,
        })
        if status != 202:
            raise ScenarioFailure(f"prompt failed: {status} {result}")
        def replied():
            status, value = lab.request("GET", f"/api/v1/conversations/{session['id']}")
            return status == 200 and any(
                f"reliability reply: {marker}" in line
                for entry in value.get("entries", []) for line in entry.get("lines", []))
        terminal.wait_until(replied, f"{title} replied")
    terminal.release()

    def assert_selected(title, marker, label):
        def matches():
            screen = terminal.capture()
            lines = screen.splitlines()
            if not lines:
                return False
            boundary = lines[0].find("╮") + 1
            if boundary <= 0:
                return False
            return (any("›" in line[:boundary] and title in line[:boundary] for line in lines)
                    and marker in "\n".join(line[boundary:] for line in lines))
        terminal.wait_until(matches, f"{title} marker and conversation agree")
        (lab.root / f"{label}.txt").write_text(terminal.capture())

    def click_row(title):
        x, y = locate_text(terminal.capture(), title)
        terminal.mouse_click(x + 2, y)

    terminal.start("selection-fresh")
    assert_selected("Selection B", "beta-selection-marker", "fresh-start")
    click_row("Selection A")
    assert_selected("Selection A", "alpha-selection-marker", "list-click")
    # Split A into a pin and an empty Browse, then select B in the new pane.
    terminal.send_key("C-b")
    terminal.send_key("v")
    terminal.wait_until(lambda: "◆" in terminal.capture(), "A pinned by split")
    click_row("Selection B")
    assert_selected("Selection B", "beta-selection-marker", "split-browse")
    # Click A's conversation body, excluding the sidebar's transcript preview.
    lines = terminal.capture().splitlines()
    boundary = lines[0].find("╮") + 1
    y, line = next((y, line) for y, line in enumerate(lines)
                   if "alpha-selection-marker" in line[boundary:])
    x = line.index("alpha-selection-marker", boundary)
    terminal.mouse_click(x + 2, y)
    assert_selected("Selection A", "alpha-selection-marker", "conversation-click")
    # A remains the selected row even when the list filter matches only B.
    click_row("Selection A")
    terminal.send_key("/")
    terminal.send_text("Selection B")
    terminal.wait_for("Outside filter")
    assert_selected("Selection A", "alpha-selection-marker", "filtered-active")
    # One Escape clears the query and leaves filter editing when no state filter
    # is active; wait for the filter UI to clear before sending the detach chord.
    terminal.send_key("Escape")
    terminal.wait_until(
        lambda: "Outside filter" not in (screen := terminal.capture())
        and "Filter: ____" in screen
        and "/Selection B" not in screen,
        "sessions filter cleared",
    )
    terminal.release()
    terminal.start("selection-restored")
    assert_selected("Selection A", "alpha-selection-marker", "restored-start")
    terminal.wait_for("beta-selection-marker")
    terminal.release()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--mj", type=pathlib.Path, default=REPO_ROOT / "target/debug/mj")
    parser.add_argument(
        "--worker-binary",
        "--worker",
        dest="worker_binary",
        type=pathlib.Path,
        default=None,
        help="mj-worker executable the daemon runs (default: $MJ_WORKER_BINARY or the sibling mj-worker beside --mj)",
    )
    args = parser.parse_args()
    worker = args.worker_binary.resolve() if args.worker_binary is not None else None
    if worker is not None and (not worker.is_file() or not os.access(worker, os.X_OK)):
        parser.error(f"executable is missing or not executable: mj-worker {worker}")
    mj = args.mj.resolve()
    if not mj.is_file() or not os.access(mj, os.X_OK):
        parser.error(f"executable is missing or not executable: mj {mj}")
    lab = SelectionLab(args.mj, "unified-selection", 1, worker_binary=worker)
    config = lab.root / "tmux.conf"
    config.write_text("set -g status off\nset -g mouse off\nset -g default-terminal xterm-256color\n")
    terminal = SelectionTerminal(lab.runtime_root / "tmux.sock", config, lab.environment(), args.mj.resolve(), project=lab.project)
    print(f"selection-consistency: artifacts={lab.root}", flush=True)
    try:
        exercise(lab, terminal)
        lab.trace["outcome"] = "passed"
    except BaseException as error:
        lab.trace["outcome"] = "failed"
        lab.trace["failure"] = str(error)
        (lab.root / "failure.txt").write_text(terminal.capture())
        raise
    finally:
        lab.trace["finished_at"] = lab.timestamp()
        lab.write_trace()
        # Stop owners before preserving or removing any working files.
        errors = []
        for cleanup in [terminal.release, lab.stop_daemon, lab.cleanup_owned,
                        lab.integrity, lab.preserve_runtime]:
            try:
                cleanup()
            except Exception as error:
                errors.append(str(error))
        if errors:
            raise ScenarioFailure("cleanup: " + "; ".join(errors))

    print("selection-consistency: passed", flush=True)
