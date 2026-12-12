#!/usr/bin/env python3
"""Exercise workspace/session commands by mouse in an isolated real terminal.

Build mj and mj-worker with go/scripts/build.sh (or pass ``--hel``/``--mj``
and ``--worker-binary`` for another build), then run this script with tmux
on PATH. Navigation and
submission primarily use SGR clicks; text fields use ordinary keyboard editing.
Evidence and captures are retained under target/reliability-artifacts.
"""

from __future__ import annotations

import argparse
import os
import pathlib
import shlex
import shutil
import sqlite3
import sys
import time

from reliability_lab import TIMEOUT_SCALE, Lab, ScenarioFailure
from tui_components_chat import COMPOSER_BORDER
from tui_components_tmux import Evidence, REPO_ROOT, TmuxController, locate_text

RESIZE_DIMENSIONS = ((79, 30), (80, 30), (140, 40), (200, 60))


def exercise(lab: Lab, tmux: TmuxController, evidence: Evidence, port: int) -> None:
    def click(label: str, *, last: bool = True) -> None:
        tmux.wait_for(label)
        # A control takes clicks once the frame that drew it has registered
        # it; clicking in the same instant the label appears can land
        # before that (the components harness settles the same way).
        # Re-locate after the settle too: filtering or resizing can move
        # the control between the wait and the click.
        time.sleep(0.3 * TIMEOUT_SCALE)
        x, y = locate_text(tmux.capture(), label, last=last)
        tmux.mouse_click(x + max(1, len(label) // 2), y)

    def absent(label: str) -> None:
        tmux.wait_until(lambda: label not in tmux.capture(), f"{label!r} dismissed")

    def record(label: str, interaction: str, expected: str | None = None) -> None:
        expected = expected or interaction
        screen = tmux.capture()
        evidence.event(label, interaction, expected, expected,
                       evidence.capture(label, screen))

    def name(value: str) -> None:
        tmux.send_key("C-a")
        tmux.send_key("C-k")
        tmux.send_raw("\x1b[200~" + value + "\x1b[201~")

    def workspace_manager() -> None:
        click("≡")
        tmux.wait_for("New workspace")
        tmux.wait_for("Current", "workspace manager finishes loading")

    def dismiss_modal(title: str) -> None:
        # No dialog carries a Close button any more; the title bar's × is the
        # mouse-driven way out of every one of them.
        screen = tmux.wait_for(f"× {title}")
        x, y = locate_text(screen, f"× {title}")
        tmux.mouse_click(x, y)

    def close_workspace_manager() -> None:
        dismiss_modal("Workspaces")
        absent("New workspace")

    def workspace_name(value: str) -> None:
        name(value)

    tmux.run("new-session", "-d", "-s", "mouse-commands", "-x", "140", "-y", "40",
             "-c", str(lab.project), "--", shlex.quote(str(tmux.binary)))
    tmux.session = "mouse-commands"
    screen = tmux.wait_for_any(
        ("Sessions", "No live session"),
        "combined dashboard after direct startup",
    )
    code, _ = lab.wait_daemon_status(port)
    status, _ = lab.request("POST", "/auth/session", {"code": code})
    if status != 204:
        raise ScenarioFailure(f"fixture viewer login returned {status}")

    # Workspace management opens from the pinned hamburger. Rename the fixture,
    # verify that draft actions stay hidden without drafts, then create a tab.
    workspace_manager()
    click("Rename")
    tmux.wait_for("Workspaces · Rename")
    workspace_name("Mouse renamed")
    click("Save")
    lab.wait_snapshot(
        lambda value: any(row["name"] == "Mouse renamed" for row in value["workspaces"]),
        "workspace rename persisted",
    )
    tmux.wait_until(lambda: "Working:" not in tmux.capture(), "workspace rename completes in manager")
    close_workspace_manager()

    workspace_manager()
    if "Drafts" in tmux.capture():
        raise ScenarioFailure("workspace with no drafts exposed a Drafts action")
    record("workspace-recover-guard", "open workspace menu", "draft actions stay hidden when no detached drafts exist")
    close_workspace_manager()

    workspace_manager()
    click("New workspace")
    tmux.wait_for("Workspaces · New")
    workspace_name("Mouse secondary")
    click("Create")
    created_workspaces = lab.wait_snapshot(
        lambda value: any(row["name"] == "Mouse secondary" for row in value["workspaces"]),
        "workspace create persisted",
    )
    secondary_id = next(
        row["id"] for row in created_workspaces["workspaces"] if row["name"] == "Mouse secondary"
    )
    tmux.wait_for("Mouse secondary")
    absent("New workspace")
    record("workspace-created", "≡; New workspace; name; Create", "Create adds a durable workspace tab and selects it")

    # Confirm the selected tab through the manager's initial selection, rather
    # than waiting for a name that was already visible on an inactive tab.
    for label in ("Mouse renamed", "Mouse secondary"):
        click(label, last=False)
        workspace_manager()
        tmux.wait_for(f"{label}  Current", "workspace manager follows the clicked tab")
        close_workspace_manager()
    record("workspace-tab-selection", "click both workspace tabs", "the workspace manager confirms each selected tab")

    # Open (the resume dialog) remains a top sidebar control even when there
    # are no stopped rows.
    click("Open")
    tmux.wait_for("No live sessions")
    click("Cancel")
    absent("No live sessions")
    record("resume-empty", "click Open; click Cancel", "the empty resume dialog closes cleanly")

    # Wait for local target availability probes (Podman/Docker) to finish
    # before opening the wizard so it starts on its settled initial step
    # rather than auto-advancing mid-click.
    lab.wait_snapshot(
        lambda value: bool(value.get("targets"))
        and all(
            (target.get("availability") or {}).get("status") != "unknown"
            for target in value.get("targets", [])
        ),
        "target availability probed",
    )
    before = {row["id"] for row in lab.snapshot()["sessions"]}
    # The header button is the first "Create" on screen; later matches are
    # the empty-state and splash texts, which take no click. With a single
    # configured profile the wizard starts at target (when Podman/Docker is
    # available) or jumps straight to 1/1 local project (single bare target,
    # skipping both target and review).
    click("Create", last=False)
    wizard = tmux.wait_for_any(
        ("New session · 1/3 target", "local project"),
        "new session wizard opened",
    )
    steps: list[str] = []
    if "New session · 1/3 target" in wizard:
        time.sleep(0.3 * TIMEOUT_SCALE)
        settled = tmux.capture()
        if "New session · 1/3 target" in settled:
            steps.append("target")
            x, y = locate_text(settled, "  Next  ", last=True)
            tmux.mouse_click(x + max(1, len("  Next  ") // 2), y)
        tmux.wait_for("local project")
    steps.append("local project")
    name(str(lab.project))
    submit_screen = tmux.wait_for_any(
        ("  Next  ", "  Create  "),
        "local project submit control",
    )
    if "  Next  " in submit_screen:
        steps.append("review")
        click("  Next  ")
        tmux.wait_for("review")
    click("  Create  ")
    absent("New session · ")
    snapshot = lab.wait_snapshot(
        lambda value: any(
            row["id"] not in before and row["state"] == "running"
            for row in value["sessions"]
        ),
        "wizard session running",
    )
    added = [row for row in snapshot["sessions"] if row["id"] not in before]
    if len(added) != 1:
        raise ScenarioFailure(f"Create produced {len(added)} sessions")
    if added[0]["workspace_id"] != secondary_id:
        raise ScenarioFailure("tab selection did not scope the new session to Mouse secondary")
    record(
        "wizard-session",
        f"click Create; complete {' -> '.join(steps)}",
        "explicit Create opens and completes the session wizard",
    )

    click(" ⋯ ", last=False)
    tmux.wait_for("Rename…")
    tmux.wait_until(lambda: "a session transition is in progress" not in tmux.capture(), "session commands become available after creation")
    # A palette row runs its command on a single click; there is no separate
    # select-then-Run step.
    click("Rename…")
    tmux.wait_for("╭ × Rename session", "rename editor")
    name("Mouse session")
    click("  Save  ")
    lab.wait_snapshot(lambda value: any(row.get("title") == "Mouse session" for row in value["sessions"]), "session renamed")
    record("session-actions", "session row menu renames the clicked session")

    # Collapse support panes using their existing title controls before the
    # width-boundary checks; the combined surface requires 80 columns.
    for title in ("Targets", "Profiles"):
        screen = tmux.wait_for(title)
        row, line = next((row, line) for row, line in enumerate(screen.splitlines())
                         if title in line and "▁" in line)
        tmux.mouse_click(line.rindex("▁"), row)
        tmux.wait_until(lambda: "Host / fleet" not in tmux.capture() if title == "Targets"
                        else "Harness" not in tmux.capture(), title + " minimized")

    for width, height in ((59, 18), *RESIZE_DIMENSIONS):
        tmux.resize(width, height)
        if width < 60:
            tmux.wait_for("Terminal too small", f"dashboard width guard at {width} columns")
            record(f"minimum-{width}x{height}", "resize below 60 columns", "the explicit terminal-width guard is rendered")
            continue
        def layout_matches() -> bool:
            screen = tmux.capture()
            lines = screen.splitlines()
            if len(lines) != height or "╭ Sessions" not in screen or "╭ Browse | Conversation" not in screen:
                return False
            sx, sy = locate_text(screen, "╭ Sessions")
            cx, cy = locate_text(screen, "╭ Browse | Conversation")
            # Confirm the TUI actually repainted to the requested width
            # (a stale 80-column frame leaves the right corner short of width-1).
            if len(lines[cy]) != width or not lines[cy].endswith("╮"):
                return False
            if width < 80:
                return sy < cy and cx == sx
            return cx > sx and cy < sy

        tmux.wait_until(
            layout_matches,
            f"dashboard layout ({'stacked' if width < 80 else 'side-by-side'}) at {width}x{height}",
        )
        if width < 80:
            record(f"stacked-{width}x{height}", "resize between 60 and 79 columns", "the Sessions list stacks above the conversation")
        tmux.send_prefix(":")
        tmux.wait_for("Commands")
        dismiss_modal("✦ Commands")
        absent("Search commands…")
        record(f"commands-{width}x{height}", "Commands stays clickable and closes at this terminal size")

    tmux.send_prefix(":")
    tmux.wait_for("Commands")
    tmux.wait_for("Search commands…")
    # Filter to the sole match so it is the selected row: a broader query
    # ("web") matches several commands and paste filtering can leave
    # another match selected for Run. Clicking the row itself would run
    # the command immediately (no Run button left to click).
    name("web viewer")
    tmux.wait_for("Web viewer")
    click("  Run  ")
    tmux.wait_for("Web viewer")
    dismiss_modal("Web viewer")
    absent("Web viewer")
    record("palette-run", "open the palette, search web viewer, and Run", "the Web viewer opens from the palette and closes by mouse")

    # Notices have a four-second minimum reading period before input dismisses them.
    time.sleep(4.1)
    # The composer's top border starts with its microphone chip; click just
    # inside it to give the composer focus, then prefix+u must still reach
    # the dashboard instead of the composer.
    # First match is the Sessions row; the footer notice naming the rename
    # is a later match that must not take the click.
    click("Mouse session", last=False)
    tmux.send_key("Enter")
    tmux.wait_for(COMPOSER_BORDER)
    # Enter already focused the composer, so move keyboard focus back to
    # the Sessions pane first: clicking its header focuses the pane (the
    # footer switches from composer hints to Sessions hints). Only then
    # does clicking into the composer prove the mouse click itself
    # transfers focus.
    click("Sessions")
    tmux.wait_for("Enter open", "focus moved off the composer to Sessions")
    time.sleep(0.3 * TIMEOUT_SCALE)
    x, y = locate_text(tmux.capture(), COMPOSER_BORDER, last=True)
    tmux.mouse_click(x + 2, y + 1)
    # Prove the mouse click transferred keyboard focus to the composer before
    # testing prefix+u (which would also open the viewer from the dashboard).
    tmux.send_text("composer-focus-check")
    tmux.wait_for("composer-focus-check", "composer received focus from mouse click")
    tmux.send_prefix("u")
    tmux.wait_for("Web viewer")
    dismiss_modal("Web viewer")
    absent("Web viewer")
    record("composer-shortcut", "focus the composer by mouse; prefix+u", "the web viewer opens while the composer has focus")

    # Deleting the active workspace suspends its live session and preserves
    # its history while the dashboard falls back to the surviving tab.
    workspace_manager()
    click("Delete…")
    tmux.wait_for("Suspend 1 session")
    click("Delete workspace")
    lab.wait_snapshot(
        lambda value: all(
            row["name"] != "Mouse secondary" for row in value["workspaces"]
        ),
        "workspace removed from snapshot",
    )
    # The stopped session keeps its store row (state and workspace link) even
    # though the deleted workspace no longer scopes it in the snapshot, so
    # the preservation half of the contract is checked in the database.
    deadline = time.monotonic() + 15 * TIMEOUT_SCALE
    while True:
        connection = sqlite3.connect(f"{(lab.data / 'mj.sqlite3').as_uri()}?mode=ro", uri=True)
        try:
            context = connection.execute(
                "SELECT workspace_id FROM session_contexts WHERE session_id = ?",
                (added[0]["id"],),
            ).fetchone()
            state = connection.execute(
                "SELECT state FROM sessions WHERE session_id = ?",
                (added[0]["id"],),
            ).fetchone()
        finally:
            connection.close()
        if context == (secondary_id,) and state == ("stopped",):
            break
        if time.monotonic() > deadline:
            raise ScenarioFailure(
                f"session after workspace delete: context={context!r} state={state!r}"
            )
        time.sleep(0.1)
    tmux.wait_until(
        lambda: "Working:" not in tmux.capture(),
        "workspace delete completes in manager",
    )
    # Confirm in the open manager that the deleted workspace is gone and the
    # surviving workspace became the active (Current) tab before closing.
    tmux.wait_until(
        lambda: "Mouse renamed  Current" in (s := tmux.capture())
        and "Mouse secondary" not in s,
        "surviving workspace became current after delete",
    )
    close_workspace_manager()
    tmux.wait_for("Mouse renamed")
    record("workspace-delete", "≡; Delete; confirm suspension; ×", "the workspace is removed, its session is stopped, and the remaining tab stays open")



def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--seed", type=int, default=908)
    parser.add_argument(
        "--hel",
        "--mj",
        dest="hel",
        type=pathlib.Path,
        default=REPO_ROOT / "go/bin/mj",
        help="actual mj executable (default: go/bin/mj)",
    )
    parser.add_argument(
        "--worker-binary",
        "--worker",
        dest="worker_binary",
        type=pathlib.Path,
        default=None,
        help="mj-worker executable the daemon runs (default: $MJ_WORKER_BINARY or the sibling mj-worker beside --mj)",
    )
    args = parser.parse_args()
    binary = args.hel.resolve()
    if not binary.is_file() or not os.access(binary, os.X_OK):
        raise SystemExit(f"executable is missing or not executable: mj {binary}")
    if args.worker_binary is not None:
        worker = args.worker_binary.resolve()
        if not worker.is_file() or not os.access(worker, os.X_OK):
            raise SystemExit(f"executable is missing or not executable: mj-worker {worker}")
        # The lab daemon inherits this run's environment, so publishing the
        # explicit choice here reaches both the daemon and the tmux pane.
        # Without the flag the environment is left untouched and a copied
        # --hel keeps finding its sibling worker by the daemon's own lookup.
        os.environ["MJ_WORKER_BINARY"] = str(worker)
    elif os.environ.get("MJ_WORKER_BINARY"):
        worker = pathlib.Path(os.environ["MJ_WORKER_BINARY"]).resolve()
        os.environ["MJ_WORKER_BINARY"] = str(worker)
    else:
        # No explicit worker: leave MJ_WORKER_BINARY unset everywhere so
        # mj finds its sibling mj-worker beside the chosen executable.
        worker = None
    terminal_binary = shutil.which("tmux")
    if terminal_binary is None:
        raise SystemExit("tmux must be on PATH")
    lab = Lab(binary, "mouse-commands", args.seed)
    evidence = Evidence(lab.root, binary, args.seed, RESIZE_DIMENSIONS)
    tmux = None
    result = 1
    print(f"mouse-commands: artifacts={lab.root}", flush=True)
    try:
        port = lab.prepare(fake_acp_delay_ms=100)
        # The daemon's profile gate requires the Codex login file to exist;
        # the fixture bridge never reads it. Without it the fake profile is
        # reported unavailable and the create wizard cannot advance.
        (lab.profile / "auth.json").write_text(
            '{"auth_mode":"apikey","OPENAI_API_KEY":"mj-fixture"}\n', encoding="utf-8"
        )
        home = lab.runtime_root / "home"
        home.mkdir()
        environment = lab.environment()
        for key in ("OPENAI_API_KEY", "CODEX_API_KEY", "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "KIMI_API_KEY"):
            environment.pop(key, None)
        environment.update(HOME=str(home), CODEX_HOME=str(lab.profile),
                           TERM="xterm-256color", LC_ALL="C.UTF-8",
                           PATH=f"{lab.runtime_root / 'bin'}:{pathlib.Path(terminal_binary).parent}:/usr/bin:/bin")
        if worker is not None:
            environment["MJ_WORKER_BINARY"] = str(worker)
        else:
            environment.pop("MJ_WORKER_BINARY", None)
        tmux_config = lab.root / "tmux.conf"
        tmux_config.write_text("set -g status off\nset -g mouse off\nset -g default-terminal xterm-256color\n")
        tmux = TmuxController(lab.runtime_root / "tmux.sock", tmux_config, environment, binary)
        exercise(lab, tmux, evidence, port)
        result = 0
    except Exception as error:
        if tmux and tmux.session:
            evidence.capture("failure", tmux.capture())
        evidence.finish("failed", str(error))
        print(f"mouse-commands: failed: {error}", file=sys.stderr)
    finally:
        errors = []
        operations = [("tmux", lambda: tmux.release() if tmux and tmux.session else None),
                      ("daemon", lab.stop_daemon), ("owned processes", lab.cleanup_owned),
                      ("integrity", lab.integrity), ("preserve runtime", lab.preserve_runtime)]
        for label, operation in operations:
            try:
                operation()
            except Exception as error:
                errors.append(f"{label}: {error}")
        # Retain working files if stopping their owners failed.
        if not errors:
            try:
                lab.remove_runtime()
            except Exception as error:
                errors.append(f"remove runtime: {error}")
        if errors:
            evidence.finish("failed", "; ".join(errors))
            print("; ".join(errors), file=sys.stderr)
            result = 1
        elif result == 0:
            # Passed only once its teardown has too.
            evidence.finish("passed")
            print("mouse-commands: passed", flush=True)
    return result


if __name__ == "__main__":
    raise SystemExit(main())
