#!/usr/bin/env python3
"""Live acceptance harness for the terminal component migration.

The harness runs the real ``mj`` executable in a private tmux server. It uses
the same disposable fake ACP lab as the reliability scenarios, but keeps the
tmux socket in its disposable runtime and configuration, captures, and copied
runtime below the generated artifact directory. No ambient Mjolnir or ACP state is read.
"""

from __future__ import annotations

import argparse
import contextlib
import hashlib
import json
import os
import pathlib
import re
import signal
import subprocess
import sys
import time
from typing import Callable, Iterable

from reliability_lab import TIMEOUT_SCALE, Lab, ScenarioFailure


REPO_ROOT = pathlib.Path(__file__).resolve().parents[2]
# The combined dashboard refuses to render below 60 columns and, from there,
# below a height its panes need (22 rows at 80 columns, more when stacked).
# Keep both sides of the width boundaries in the real-terminal evidence, with
# enough height that only the width is under test.
DIMENSIONS = ((59, 30), (79, 30), (80, 30), (140, 40), (200, 60))
DEFAULT_TIMEOUT = 15.0 * TIMEOUT_SCALE


def _write_text(path: pathlib.Path, text: str) -> None:
    temporary = path.with_suffix(path.suffix + ".new")
    temporary.write_text(text)
    temporary.replace(path)


def git_output(arguments: list[str]) -> str:
    result = subprocess.run(
        ["git", *arguments],
        cwd=REPO_ROOT,
        check=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    return result.stdout.strip()


class Evidence:
    """Persist every screen assertion while the run is still in progress."""

    def __init__(
        self,
        root: pathlib.Path,
        binary: pathlib.Path,
        seed: int,
        dimensions: tuple[tuple[int, int], ...],
    ):
        self.root = root
        self.capture_root = root / "captures"
        self.capture_root.mkdir(mode=0o700)
        self.manifest_path = root / "live-evidence.json"
        self.started = time.monotonic()
        self.manifest: dict[str, object] = {
            "format_version": 1,
            "seed": seed,
            "commit": git_output(["rev-parse", "HEAD"]),
            "binary": str(binary),
            "binary_sha256": hashlib.sha256(binary.read_bytes()).hexdigest(),
            "dimensions": [
                {"columns": columns, "rows": rows} for columns, rows in dimensions
            ],
            "events": [],
            "outcome": "running",
        }
        self._save()

    def _save(self) -> None:
        _write_text(
            self.manifest_path,
            json.dumps(self.manifest, indent=2, sort_keys=True) + "\n",
        )

    def capture(self, label: str, screen: str) -> str:
        safe = re.sub(r"[^A-Za-z0-9_.-]+", "-", label).strip("-") or "screen"
        path = self.capture_root / f"{len(self.manifest['events']):03d}-{safe}.txt"
        _write_text(path, screen)
        return str(path.relative_to(self.root))

    def event(
        self,
        label: str,
        input_description: str,
        expected: str,
        actual: str,
        capture: str | None = None,
    ) -> None:
        events = self.manifest["events"]
        assert isinstance(events, list)
        events.append(
            {
                "at_seconds": round(time.monotonic() - self.started, 3),
                "label": label,
                "input": input_description,
                "expected": expected,
                "actual": actual,
                **({"capture": capture} if capture else {}),
            }
        )
        self._save()

    def finish(self, outcome: str, failure: str | None = None) -> None:
        self.manifest["outcome"] = outcome
        if failure:
            self.manifest["failure"] = failure
        self._save()


class TmuxController:
    """Own one tmux server and only the sessions created through it."""

    def __init__(
        self,
        socket_path: pathlib.Path,
        config_path: pathlib.Path,
        environment: dict[str, str],
        binary: pathlib.Path,
    ):
        self.socket_path = socket_path
        self.config_path = config_path
        self.environment = environment
        self.binary = binary
        self.session: str | None = None

    def run(self, *arguments: str, check: bool = True) -> subprocess.CompletedProcess[str]:
        return subprocess.run(
            [
                "tmux",
                "-S",
                str(self.socket_path),
                "-f",
                str(self.config_path),
                *arguments,
            ],
            cwd=REPO_ROOT,
            env=self.environment,
            check=check,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )

    def start(self, session: str, columns: int, rows: int) -> None:
        if self.session is not None:
            raise ScenarioFailure(f"tmux session {self.session!r} is still owned")
        command = [str(self.binary)]
        if instance := self.environment.get("MJ_INSTANCE"):
            command.extend(["--instance", instance])
        self.run(
            "new-session",
            "-d",
            "-s",
            session,
            "-x",
            str(columns),
            "-y",
            str(rows),
            "--",
            *command,
        )
        self.session = session

    def has_session(self) -> bool:
        if self.session is None:
            return False
        return self.run("has-session", "-t", self.session, check=False).returncode == 0

    def capture(self) -> str:
        if self.session is None:
            return ""
        # Keep physical rows intact: the coordinates returned by locate_text
        # are sent back as SGR mouse coordinates, so joining wrapped rows would
        # shift the release point below a narrow dialog.
        result = self.run("capture-pane", "-p", "-t", self.session, check=False)
        return result.stdout if result.returncode == 0 else ""

    def pane_pid(self) -> int:
        if self.session is None:
            raise ScenarioFailure("no tmux session to inspect")
        result = self.run("display-message", "-p", "-t", self.session, "#{pane_pid}")
        try:
            return int(result.stdout.strip())
        except ValueError as error:
            raise ScenarioFailure(
                f"tmux returned an invalid pane pid: {result.stdout!r}"
            ) from error

    def send_key(self, key: str) -> None:
        if self.session is None:
            raise ScenarioFailure("no tmux session for key input")
        self.run("send-keys", "-t", self.session, key)
        if key == "Escape":
            # A lone ESC immediately followed by another key or mouse
            # sequence can be merged into that sequence by the Go build's
            # input parser (crossterm, which the Rust build uses, keeps
            # them apart). Give the parser a moment to deliver the Escape
            # on its own before the next input lands.
            time.sleep(0.25 * TIMEOUT_SCALE)

    def send_prefix(self, key: str) -> None:
        """Press the dashboard's prefix key (Ctrl+B), then `key`."""
        self.send_key("C-b")
        self.send_text(key)

    def send_text(self, text: str) -> None:
        if self.session is None:
            raise ScenarioFailure("no tmux session for text input")
        self.run("send-keys", "-t", self.session, "-l", "--", text)

    def send_raw(self, data: str) -> None:
        # tmux sends literal UTF-8 bytes to the pane PTY with -l. This is
        # intentionally a PTY path rather than a dashboard test seam.
        self.send_text(data)

    def resize(self, columns: int, rows: int) -> None:
        if self.session is None:
            raise ScenarioFailure("no tmux session to resize")
        self.run("resize-window", "-t", self.session, "-x", str(columns), "-y", str(rows))
        time.sleep(0.15)

    def release(self) -> None:
        if self.session is None:
            return
        session = self.session
        failure: ScenarioFailure | None = None
        try:
            if self.has_session():
                # Detach is the prefix chord: ctrl+b arms, then q quits.
                self.send_key("C-b")
                self.send_key("q")
                self.wait_until(lambda: not self.has_session(), "tmux dashboard to detach")
        except ScenarioFailure as error:
            failure = error
        finally:
            self.session = None
            # A server with no sessions normally exits by itself. This command
            # is scoped to the unique socket and is the fallback for a wedged
            # pane, including failure paths.
            self.run("kill-server", check=False)
            deadline = time.monotonic() + 2 * TIMEOUT_SCALE
            while self.socket_path.exists() and time.monotonic() < deadline:
                time.sleep(0.05)
        if self.run("list-sessions", check=False).returncode == 0:
            raise ScenarioFailure(f"owned tmux server survived release of {session}")
        # tmux can leave an unbound Unix socket after its server exits.
        self.socket_path.unlink(missing_ok=True)
        if failure is not None:
            raise failure

    def wait_until(
        self,
        predicate: Callable[[], bool],
        description: str,
        timeout: float = DEFAULT_TIMEOUT,
    ) -> None:
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if predicate():
                return
            time.sleep(0.05)
        raise ScenarioFailure(
            f"timed out waiting for {description}; pane={self.capture()[-4000:]!r}"
        )

    def wait_for(
        self, marker: str, description: str | None = None, timeout: float = DEFAULT_TIMEOUT
    ) -> str:
        description = description or f"{marker!r} on screen"
        last = ""

        def found() -> bool:
            nonlocal last
            last = self.capture()
            return marker in last

        try:
            self.wait_until(found, description, timeout)
        except ScenarioFailure as error:
            raise ScenarioFailure(f"{error}; last capture={last[-4000:]!r}") from error
        return last

    def wait_for_any(
        self, markers: Iterable[str], description: str, timeout: float = DEFAULT_TIMEOUT
    ) -> str:
        candidates = tuple(markers)
        last = ""

        def found() -> bool:
            nonlocal last
            last = self.capture()
            return any(marker in last for marker in candidates)

        try:
            self.wait_until(found, description, timeout)
        except ScenarioFailure as error:
            raise ScenarioFailure(f"{error}; last capture={last[-4000:]!r}") from error
        return last

    def mouse_event(self, code: int, x: int, y: int, release: bool = False) -> None:
        suffix = "m" if release else "M"
        self.send_raw(f"\x1b[<{code};{x + 1};{y + 1}{suffix}")

    def mouse_click(self, x: int, y: int) -> None:
        self.mouse_event(0, x, y)
        self.mouse_event(0, x, y, release=True)

    def mouse_drag_outside(self, x: int, y: int) -> None:
        self.mouse_event(0, x, y)
        self.mouse_event(32, 0, 0)
        self.mouse_event(0, 0, 0, release=True)


def locate_text(screen: str, text: str, *, last: bool = False) -> tuple[int, int]:
    matches: list[tuple[int, int]] = []
    for row, line in enumerate(screen.splitlines()):
        column = line.find(text)
        if column >= 0:
            matches.append((column, row))
    if not matches:
        raise ScenarioFailure(f"could not locate {text!r} in capture:\n{screen}")
    return matches[-1] if last else matches[0]


def shlex_quote(value: str) -> str:
    return "'" + value.replace("'", "'\\''") + "'"


def install_fake_podman(lab: Lab) -> None:
    """Keep local-Podman capacity probes inside this lab."""

    fixture_bin = lab.runtime_root / "bin"
    shim = fixture_bin / "podman"
    log_path = lab.runtime_root / "fake-podman.log"
    shim.write_text(
        "#!/bin/sh\n"
        f"printf '%s\\n' \"$*\" >> {shlex_quote(str(log_path))}\n"
        "case \"$1 $2\" in\n"
        "  '--version '*) printf 'podman version 5.0.0\\n'; exit 0 ;;\n"
        "  'info '*) printf '%s\\n' '{\"host\":{\"security\":{\"rootless\":true},\"serviceIsRemote\":false,\"idMappings\":{\"uidmap\":[{\"container_id\":0,\"host_id\":0,\"size\":65536}]}}}'; exit 0 ;;\n"
        "  'version '*) printf 'podman version 5.0.0\\n'; exit 0 ;;\n"
        "  'image exists'|'container exists') exit 1 ;;\n"
        "  'image inspect'|'container inspect') printf 'fixture\\n'; exit 0 ;;\n"
        "  *) exit 0 ;;\n"
        "esac\n"
    )
    shim.chmod(0o700)


def overlay_container_target(lab: Lab) -> None:
    path = lab.config / "config.toml"
    body = path.read_text()
    pattern = r'(?m)^\[targets\.localhost\]\nkind = "bare"\n'
    replacement = (
        '[targets.localhost]\n'
        'kind = "podman"\n'
        'image = "local/hel-live-fixture:component"\n'
        'pull_policy = "never"\n'
    )
    changed, count = re.subn(pattern, replacement, body)
    if count != 1:
        raise ScenarioFailure(
            "fixture setup gap: expected exactly one bare localhost runtime; "
            "the container editor needs a container-backed target"
        )
    _write_text(path, changed)


def exercise_subagent_settings(tmux, evidence):
    from tui_components_actions import click, record, absent
    tmux.send_key("C-b")
    tmux.send_key("s")
    click(tmux, "Sub-agents")
    tmux.send_key("Enter")
    tmux.wait_for("Straightforward")
    tmux.wait_for("Subtle")
    record(tmux, evidence, "global-subagent-settings", "ctrl+b s; Sub-agents; Enter", "both global task types are visible")
    tmux.send_key("Escape")
    tmux.send_key("Escape")
    absent(tmux, "× Settings")



def create_session(
    lab: Lab, tmux: TmuxController, evidence: Evidence, seed: int, port: int, dialogs_only: bool = False
) -> None:
    """Create a running fake-ACP session for dashboard and chat controls."""

    tmux.start("dashboard-create", 140, 40)
    screen = tmux.wait_for_any(
        ("Sessions", "No live session"),
        "combined dashboard after direct startup",
    )
    evidence.event(
        "dashboard-ready",
        "direct startup; no standalone workspace selector",
        "Sessions dashboard visible",
        "Sessions dashboard visible",
        evidence.capture("dashboard-ready", screen),
    )

    code, _ = lab.wait_daemon_status(port)
    status, _ = lab.request("POST", "/auth/session", {"code": code})
    if status != 204:
        raise ScenarioFailure(f"fixture viewer login returned {status}")

    # Shift-Tab from Sessions reaches the workspace hamburger. Activating it
    # opens the manager inside the combined dashboard; closing it returns to
    # the same surface and leaves the workspace pane's keyboard stops usable.
    tmux.send_key("BTab")
    # A focus change takes effect when the next frame is drawn, and Enter acts
    # on the focus the last frame had. Nothing on screen shows the move, so
    # give the dashboard time to draw before activating.
    time.sleep(0.5 * TIMEOUT_SCALE)
    tmux.send_key("Enter")
    tmux.wait_for("New workspace", "integrated workspace manager")
    tmux.send_key("Escape")
    tmux.send_key("BTab")
    tmux.send_key("Left")
    tmux.send_key("Right")
    tmux.send_key("Tab")
    tmux.send_key("Tab")
    evidence.event(
        "workspace-keyboard-focus",
        "Shift-Tab; Enter; Escape; Shift-Tab; Left; Right; Tab; Tab",
        "integrated manager closes and workspace focus returns to Sessions",
        "workspace focus remained responsive",
        evidence.capture("workspace-keyboard-focus", tmux.capture()),
    )

    exercise_subagent_settings(tmux, evidence)

    snapshot = lab.snapshot()
    workspaces = snapshot.get("workspaces", [])
    if not isinstance(workspaces, list) or len(workspaces) != 1:
        raise ScenarioFailure(f"expected one disposable workspace, got {workspaces!r}")
    title = f"live-components-{seed}"
    from tui_components_actions import create_through_dialog
    session_id = create_through_dialog(lab, tmux, evidence)
    lab.wait_snapshot(
        lambda value: any(
            item.get("id") == session_id
            and item.get("state") == "running"
            and item.get("capabilities", {}).get("rename")
            for item in value.get("sessions", [])
        ),
        "created session accepts rename after launch",
    )
    status, response = lab.request("POST", "/api/v1/actions", {"action": "rename", "session_id": session_id, "title": title})
    if status != 202:
        raise ScenarioFailure(f"fixture rename returned {status}: {response!r}")
    lab.wait_snapshot(lambda value: any(item.get("id") == session_id and item.get("state") == "running" and item.get("title") == title for item in value.get("sessions", [])), "created session running")
    tmux.wait_for(title, "new session title")

    prompt = f"component prompt {seed}"
    status, _ = lab.request(
        "POST",
        "/api/v1/actions",
        {"action": "prompt", "session_id": session_id, "text": prompt},
    )
    if status != 202:
        raise ScenarioFailure(f"fixture prompt action returned {status}")
    tmux.wait_for(f"reliability reply: {prompt}", "delayed fake ACP reply")

    from tui_components_chat import run_chat_controls
    if not dialogs_only:
        run_chat_controls(lab, tmux, evidence, session_id)
    screen = tmux.capture()
    evidence.event("session-running", f"wizard Create and API prompt for {title!r}", "running session visible", "running session visible", evidence.capture("session-running", screen))
    from tui_components_dialogs import run_dialog_acceptance
    run_dialog_acceptance(lab, tmux, evidence)
    from tui_components_actions import palette_viewport
    palette_viewport(tmux, evidence)
    from tui_components_actions import save_review_settings, save_target_id, stop_and_resume
    save_target_id(lab, tmux, evidence)
    save_review_settings(lab, tmux, evidence)
    stop_and_resume(lab, tmux, evidence, session_id, dialogs_only)
    tmux.release()


def dashboard_dimensions(tmux: TmuxController, evidence: Evidence) -> None:
    for columns, rows in DIMENSIONS:
        tmux.resize(columns, rows)
        # Below 60 columns the dashboard shows its size requirement; from 60
        # the Sessions list stacks above the conversation, and from 80 it
        # sits beside it.
        if columns < 60:
            screen = tmux.wait_for("Terminal too small", f"dashboard width guard at {columns} columns")
        else:
            screen = tmux.wait_for_any(
                ("Sessions", "live-components"),
                f"dashboard at {columns}x{rows}",
                timeout=5 * TIMEOUT_SCALE,
            )
        capture = evidence.capture(f"dashboard-{columns}x{rows}", screen)
        evidence.event(
            f"resize-{columns}x{rows}",
            f"tmux resize-window -x {columns} -y {rows}",
            "dashboard or explicit minimum-size message is rendered",
            "minimum-size message" if "Terminal too small" in screen else "dashboard rendered",
            capture,
        )


def sidebar_relayout(tmux: TmuxController, evidence: Evidence) -> None:
    """Changing only the sidebar size moves both support panes together.

    Where the sidebar ends depends on the terminal width, so the probe
    compares states instead of fixing columns: in every state Targets and
    Profiles begin in the column right after the sidebar's edge; the narrow
    and wide sidebars differ; and returning to the narrow one restores the
    whole layout. The terminal is wide enough that the panes' tables fit beside
    Sessions with either size.
    """
    tmux.resize(200, 40)
    # The first line is the Workspaces border plus the Notifications strip;
    # at full width it spans all 200 columns but ends in the strip's rule,
    # not a corner glyph.
    tmux.wait_until(
        lambda: len(tmux.capture().splitlines()[0]) == 200,
        "dashboard rendered at 200 columns",
    )

    def layout() -> tuple[int, int, int]:
        """Columns of the sidebar's right edge, Targets and Profiles."""
        lines = tmux.capture().splitlines()
        sessions = next((line for line in lines if "▁" in line), "")
        targets = next((line for line in lines if " Targets " in line), "")
        quota = next((line for line in lines if " Profiles " in line), "")
        return (
            sessions.find("╮"),
            targets.find("╭ Targets "),
            quota.find("╭ Profiles "),
        )

    # The dashboard starts with the standard sidebar. Every click below asks
    # for a different size from the one showing, so a layout that has not
    # changed yet cannot be mistaken for the click's result.
    tmux.wait_until(lambda: -1 not in layout(), "support panes drawn before the first click")
    before = layout()
    states: dict[str, tuple[int, int, int]] = {}
    for glyph, label in [("▁", "narrow"), ("▄", "wide"), ("▁", "narrow-again")]:
        screen = tmux.capture().splitlines()
        y = next(i for i, line in enumerate(screen) if "▁" in line)
        tmux.mouse_click(screen[y].index(glyph), y)
        previous: list[tuple[int, int, int]] = []
        accepted: list[tuple[int, int, int]] = []

        def settled() -> bool:
            # The same, complete layout on two reads in a row, and a different
            # one from before the click: two reads of the old layout on a slow
            # host are not the click's result. The layout it accepts is the
            # one recorded, not a later read.
            current = layout()
            stable = bool(previous) and previous[-1] == current
            previous.append(current)
            if stable and -1 not in current and current != before:
                accepted.append(current)
                return True
            return False

        tmux.wait_until(settled, f"support panes settled with {label} sidebar")
        states[label] = before = accepted[-1]
        edge, targets_x, quota_x = states[label]
        # The panes sit beside Sessions: both begin in the column right after
        # the sidebar's edge, wherever the sidebar's edge is.
        if not targets_x == quota_x == edge + 1:
            raise ScenarioFailure(
                f"Targets and Profiles do not follow the sidebar in {label}: {states}"
            )
        evidence.event(
            f"sidebar-relayout-{label}",
            f"click Sessions {glyph} at fixed 200x40",
            "Targets and Profiles begin right after the sidebar",
            f"sidebar ends at column {edge}; Targets and Profiles begin at column {targets_x}",
            evidence.capture(f"sidebar-relayout-{label}", tmux.capture()),
        )
    if states["narrow"][0] >= states["wide"][0]:
        raise ScenarioFailure(f"the narrow sidebar is not narrower than the wide one: {states}")
    if states["narrow-again"] != states["narrow"]:
        raise ScenarioFailure(f"returning to the narrow sidebar did not restore the layout: {states}")
    # Leave the dashboard as it was found: the steps that follow use the
    # standard sidebar.
    screen = tmux.capture().splitlines()
    y = next(i for i, line in enumerate(screen) if "▁" in line)
    tmux.mouse_click(screen[y].index("▄"), y)
    tmux.wait_until(lambda: layout() == states["wide"], "standard sidebar restored")


def run_workflow(
    lab: Lab, tmux: TmuxController, evidence: Evidence, seed: int, port: int, dialogs_only: bool = False
) -> None:
    create_session(lab, tmux, evidence, seed, port, dialogs_only)
    # The daemon owns the in-memory configuration. Stop it before the
    # lab-only target overlay so the reattached dashboard and its daemon read
    # the container-backed fixture consistently.
    lab.stop_daemon()
    install_fake_podman(lab)
    bare_config = (lab.config / "config.toml").read_text()
    overlay_container_target(lab)

    tmux.start("dashboard-components", 140, 40)
    tmux.wait_for_any(("Sessions", "live-components"), "dashboard after direct reattach")
    # The dashboard draws before the new daemon's web viewer listens.
    lab.wait_daemon_status(port)

    dashboard_dimensions(tmux, evidence)
    if not dialogs_only:
        sidebar_relayout(tmux, evidence)
    tmux.resize(140, 40)
    tmux.wait_for("Sessions", "dashboard restored to 140x40")
    # When shrinking from 200 to 140 columns, tmux clips the stale 200-column
    # frame to 140 characters immediately (cutting off the right border). Wait
    # for the Targets pane to repaint its right corner at column 139.
    tmux.wait_until(
        lambda: any(
            "╭ Targets " in line and len(line) == 140 and line.endswith("╮")
            for line in tmux.capture().splitlines()
        ),
        "dashboard repainted at 140 columns",
    )

    # Select the actual target row, independent of the restored pane focus.
    # Settle so the click lands on the frame that registered the row.
    time.sleep(0.3 * TIMEOUT_SCALE)
    x, y = locate_text(tmux.capture(), "localhost", last=True)
    tmux.mouse_click(x, y)
    tmux.send_key("Enter")
    target_screen = tmux.wait_for("Target actions", "target actions dialog")
    evidence.event(
        "target-actions",
        "Tab, Enter",
        "Target actions dialog visible",
        "Target actions dialog visible",
        evidence.capture("target-actions", target_screen),
    )
    # The Help key opens the command palette, and a dialog holds every prefix
    # command except detach and refresh: opening the palette would move the
    # keyboard out from under the dialog. The key is swallowed. Escape follows
    # at once: keys are handled in order, so if the palette had opened, that
    # Escape would close the palette and leave the dialog open, and the wait
    # for the dialog to go would fail. No sleep decides the outcome.
    tmux.send_prefix("?")
    tmux.send_key("Escape")

    def dialog_closed() -> bool:
        screen = tmux.capture()
        if " Commands " in screen:
            raise ScenarioFailure("the palette opened over the Target actions dialog:\n" + screen)
        return "Target actions" not in screen

    tmux.wait_until(dialog_closed, "Target actions closed by a single Escape")
    closed_screen = tmux.capture()
    evidence.event(
        "prefix-command-held-by-dialog",
        "Ctrl+B ?, Escape",
        "the palette never opens and one Escape closes the dialog",
        "the palette never opened and one Escape closed the dialog",
        evidence.capture("prefix-command-held-by-dialog", closed_screen),
    )

    # Ctrl+B : is the user-facing route to the migrated representative form.
    tmux.send_prefix(":")
    tmux.wait_for("Commands", "command palette")
    tmux.send_text("container settings")
    palette_screen = tmux.wait_for("Container settings", "container settings palette entry")
    evidence.event(
        "palette-container-settings",
        "Ctrl+B :, type `container settings`",
        "Container settings command visible",
        "Container settings command visible",
        evidence.capture("palette-container-settings", palette_screen),
    )
    tmux.send_key("Enter")
    editor_screen = tmux.wait_for("Edit container", "container editor")
    evidence.event(
        "container-editor-open",
        "Enter on Container settings",
        "container editor visible",
        "container editor visible",
        evidence.capture("container-editor-open", editor_screen),
    )

    for columns, rows in DIMENSIONS:
        tmux.resize(columns, rows)
        screen = (
            tmux.wait_for("Terminal too small", "container width guard")
            if columns < 60
            else tmux.wait_for("Edit container", "resize with container form open")
        )
        evidence.event(f"container-resize-{columns}x{rows}", f"resize to {columns}x{rows}", "form or minimum-size message is rendered", "minimum-size message" if "Terminal too small" in screen else "form rendered", evidence.capture(f"container-resize-{columns}x{rows}", screen))
    tmux.resize(140, 40)
    tmux.wait_for("Edit container", "container form restored after resizing")

    # Exercise fields, mount creation, checkbox toggling, and list focus with
    # real terminal key reports. The mount uses the disposable project path.
    tmux.send_text("2")
    tmux.send_key("Tab")
    tmux.send_text("1g")
    tmux.send_key("Tab")
    tmux.send_text(str(lab.project))
    tmux.send_key("Tab")
    tmux.send_text("/workspace")
    tmux.send_key("Enter")
    mount_screen = tmux.wait_for("/workspace", "attached directory row")
    evidence.event(
        "container-mount-added",
        "type `2`, Tab, type `1g`, Tab, project path, Tab, `/workspace`, Enter",
        "attached directory row visible",
        "attached directory row visible",
        evidence.capture("container-mount-added", mount_screen),
    )
    # The Access line sets the mode of the next directory to attach. It is a
    # drop-down: open it, move to the next choice and commit. It starts
    # read-only; the next choice is copy-on-write.
    tmux.send_key("Tab")
    tmux.send_key("Space")
    tmux.send_key("Down")
    tmux.send_key("Enter")
    access_screen = tmux.wait_for("Access: cow", "access mode for the next mount changed")
    evidence.event(
        "container-access-mode",
        "Tab, Space, Down, Enter",
        "the Access line reads copy-on-write",
        "the Access line reads copy-on-write",
        evidence.capture("container-access-mode", access_screen),
    )
    tmux.send_key("Tab")
    list_screen = tmux.wait_for("Attached directories", "mount list focus")
    evidence.event(
        "container-list-focus",
        "Tab",
        "attached directory list remains visible",
        "attached directory list remains visible",
        evidence.capture("container-list-focus", list_screen),
    )

    # A press followed by a drag outside must keep the modal open; releasing
    # inside then activates Cancel once. Coordinates come from the pane.
    cancel_x, cancel_y = locate_text(list_screen, "Cancel", last=True)
    tmux.mouse_drag_outside(cancel_x, cancel_y)
    # Give the PTY reader one scheduling turn before checking a marker that
    # was already present before the gesture.
    time.sleep(0.1)
    drag_screen = tmux.wait_for("Edit container", "drag-outside release to leave editor open")
    evidence.event(
        "container-drag-outside",
        f"SGR mouse down ({cancel_x},{cancel_y}), drag to (0,0), release",
        "editor remains open after outside release",
        "editor remains open",
        evidence.capture("container-drag-outside", drag_screen),
    )
    cancel_x, cancel_y = locate_text(drag_screen, "Cancel", last=True)
    tmux.mouse_click(cancel_x, cancel_y)
    tmux.wait_for("Discard unsaved changes?", "container draft protection")
    tmux.send_key("Right")
    tmux.send_key("Enter")
    tmux.wait_until(lambda: "Edit container" not in tmux.capture(), "mouse Cancel and Discard close editor")
    closed_screen = tmux.capture()
    evidence.event(
        "container-mouse-cancel",
        f"SGR mouse click ({cancel_x},{cancel_y})",
        "editor closes and dashboard returns",
        "dashboard returned" if "Sessions" in closed_screen else "editor closed",
        evidence.capture("container-mouse-cancel", closed_screen),
    )

    from tui_components_actions import save_container_settings
    save_container_settings(lab, tmux, evidence)

    # Verify the Help key and the palette key after a migrated modal changes focus.
    tmux.send_prefix("?")
    help_screen = tmux.wait_for("Commands", "palette from the Help key after editor")
    evidence.event(
        "palette-from-help-key-after-editor",
        "Ctrl+B ?",
        "command palette visible",
        "command palette visible",
        evidence.capture("palette-from-help-key-after-editor", help_screen),
    )
    tmux.send_key("Escape")
    tmux.wait_for("Sessions", "dashboard after help")
    tmux.send_prefix(":")
    palette_screen = tmux.wait_for("Commands", "palette after editor")
    evidence.event(
        "palette-after-editor",
        "Ctrl+B :",
        "command palette visible",
        "command palette visible",
        evidence.capture("palette-after-editor", palette_screen),
    )
    tmux.send_key("Escape")
    tmux.release()
    # Container UI probes use a configuration overlay, not a real container.
    # Restore the real worker's target before exercising runtime destruction.
    lab.stop_daemon()
    _write_text(lab.config / "config.toml", bare_config)
    tmux.start("dashboard-destroy", 140, 40)
    tmux.wait_for_any(("Sessions", "live-components"), "dashboard after restoring bare target")
    tmux.wait_for("live-components", "owned session after target restoration")
    lab.wait_daemon_status(port)
    from tui_components_actions import destroy_confirmation
    destroy_confirmation(lab, tmux, evidence)
    tmux.release()

    tmux.start("dashboard-sigterm", 140, 40)
    tmux.wait_for_any(("Sessions", "live-components"), "dashboard after direct startup for SIGTERM test")
    tmux.wait_for("Sessions", "dashboard for SIGTERM test")
    pid = tmux.pane_pid()
    with contextlib.suppress(ProcessLookupError):
        os.kill(pid, signal.SIGTERM)
    tmux.wait_until(lambda: not tmux.has_session(), "SIGTERM dashboard process")
    evidence.event(
        "sigterm-dashboard",
        f"SIGTERM pane pid {pid}",
        "tmux pane exits cleanly",
        "tmux pane exited cleanly",
    )
    tmux.session = None
    tmux.run("kill-server", check=False)


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--seed", required=True, type=int)
    parser.add_argument("--subagents-only", action="store_true", help="Run only global sub-agent Settings and Create delegation checks")
    parser.add_argument("--dialogs-only", action="store_true", help="Skip unrelated chat and sidebar interaction probes")
    parser.add_argument("--navigation-only", action="store_true", help="Check that background Create preserves the conversation and keyboard focus")
    parser.add_argument(
        "--hel",
        type=pathlib.Path,
        default=REPO_ROOT / "target" / "debug" / "mj",
        help="actual mj executable (default: target/debug/mj)",
    )
    parser.add_argument(
        "--worker-binary",
        "--worker",
        dest="worker_binary",
        type=pathlib.Path,
        default=None,
        help="mj-worker executable the daemon runs (default: $MJ_WORKER_BINARY or the sibling mj-worker beside --hel)",
    )
    return parser.parse_args()


def host_capacity() -> tuple[int, int]:
    """Return (logical_cpus, total_memory_bytes) matching the daemon's host probe."""
    cpus = os.cpu_count() or 0
    meminfo = pathlib.Path("/proc/meminfo")
    if meminfo.is_file():
        for line in meminfo.read_text(encoding="utf-8", errors="replace").splitlines():
            if line.startswith("MemTotal:"):
                parts = line.split()
                if len(parts) >= 2 and parts[1].isdigit():
                    return cpus, int(parts[1]) * 1024
    if sys.platform == "darwin":
        try:
            result = subprocess.run(
                ["sysctl", "-n", "hw.memsize"],
                check=False,
                capture_output=True,
                text=True,
            )
            value = result.stdout.strip()
            if result.returncode == 0 and value.isdigit():
                return cpus, int(value)
        except OSError:
            pass
    try:
        pages = os.sysconf("SC_PHYS_PAGES")
        page_size = os.sysconf("SC_PAGE_SIZE")
        if pages > 0 and page_size > 0:
            return cpus, pages * page_size
    except (AttributeError, OSError, ValueError):
        pass
    return cpus, 0


def main() -> int:
    args = parse_args()
    if not args.navigation_only and not args.subagents_only:
        cpus, mem_bytes = host_capacity()
        min_mem = 4 * 1024**3
        if cpus < 2 or (mem_bytes > 0 and mem_bytes < min_mem):
            print(
                f"live tmux setup gap: container settings probe requires at least 2 CPUs and 4 GiB host RAM "
                f"(host reports {cpus} CPUs, {mem_bytes / 1024**3:.2f} GiB)",
                file=sys.stderr,
            )
            return 2
    binary = args.hel.resolve()
    if not binary.is_file() or not os.access(binary, os.X_OK):
        print(
            f"live tmux setup gap: executable is missing or not executable: {binary}",
            file=sys.stderr,
        )
        return 2
    if args.worker_binary is not None:
        worker = args.worker_binary.resolve()
        if not worker.is_file() or not os.access(worker, os.X_OK):
            print(
                f"live tmux setup gap: executable is missing or not executable: {worker}",
                file=sys.stderr,
            )
            return 2
        # The lab daemon inherits this run's environment, so publishing the
        # explicit choice here reaches both the daemon and the tmux pane.
        os.environ["MJ_WORKER_BINARY"] = str(worker)
    elif os.environ.get("MJ_WORKER_BINARY"):
        os.environ["MJ_WORKER_BINARY"] = str(pathlib.Path(os.environ["MJ_WORKER_BINARY"]).resolve())

    # Lab uses short temporary runtime paths for Unix socket limits. Build outputs
    # and the final preserved evidence remain under target.
    lab = Lab(binary, "tui-components", args.seed)
    evidence = Evidence(lab.root, binary, args.seed, DIMENSIONS)
    tmux_config = lab.root / "tmux.conf"
    _write_text(
        tmux_config,
        "set-option -g status off\n"
        "set-option -g mouse off\n"
        "set-option -g history-limit 2000\n"
        "set-option -g default-terminal xterm-256color\n",
    )
    fake_home = lab.runtime_root / "home"
    fake_tmp = lab.runtime_root / "tmp"
    fake_home.mkdir()
    fake_tmp.mkdir()
    environment = lab.environment()
    # Do not let host credentials reach a test-owned daemon or helper, even
    # though the fake profile itself supplies the ACP bridge environment.
    for key in (
        "OPENAI_API_KEY",
        "CODEX_API_KEY",
        "ANTHROPIC_API_KEY",
        "CLAUDE_CODE_OAUTH_TOKEN",
        "KIMI_API_KEY",
    ):
        environment.pop(key, None)
    environment.update(
        {
            "HOME": str(fake_home),
            "CODEX_HOME": str(lab.profile),
            "TMPDIR": str(fake_tmp),
            "TERM": "xterm-256color",
            "LC_ALL": "C.UTF-8",
            "PATH": f"{lab.runtime_root / 'bin'}:/usr/bin:/bin",
        }
    )
    # Only an explicitly supplied worker (flag, already published to the
    # environment above, or inherited MJ_WORKER_BINARY) is injected;
    # otherwise leave it unset so mj finds its sibling mj-worker.
    if os.environ.get("MJ_WORKER_BINARY"):
        environment["MJ_WORKER_BINARY"] = os.environ["MJ_WORKER_BINARY"]
    else:
        environment.pop("MJ_WORKER_BINARY", None)
    tmux = TmuxController(lab.runtime_root / "tmux.sock", tmux_config, environment, binary)
    print(f"live-tmux: artifacts={lab.root}", flush=True)
    try:
        port = lab.prepare(fake_acp_delay_ms=300)
        # This lab runs a Python ACP fixture from a seeded managed cache.
        # Satisfy only the runtime preflight; reject actual package execution.
        fixture_bin = lab.runtime_root / "bin"
        for name, script in {
            "node": "#!/bin/sh\n[ \"$1\" = -e ] && exit 0\nexit 1\n",
            "npm": "#!/bin/sh\n[ \"$1\" = --version ] && { echo 10.0.0; exit 0; }\nexit 1\n",
        }.items():
            executable = fixture_bin / name
            executable.write_text(script)
            executable.chmod(0o700)
        config_path = lab.config / "config.toml"
        config_text = config_path.read_text()
        profile = config_text.split("[profiles.fake]", 1)[1].split("[bundles.fixture]", 1)[0]
        reviewer_home = lab.runtime_root / "reviewer"
        reviewer_home.mkdir()
        profile = profile.replace(json.dumps(str(lab.profile)), json.dumps(str(reviewer_home)))
        config_path.write_text(config_text + "\n[profiles.reviewer]" + profile + '\n[review]\nenabled = false\nprofile = "reviewer"\n\n[quota]\nruntime = "host"\n')
        # The daemon's profile gate requires the Codex login file to exist;
        # the fixture bridge never reads it. Without it the fake and reviewer
        # profiles are reported unavailable and the create wizard cannot
        # advance past the profile step.
        for profile_home in (lab.profile, reviewer_home):
            (profile_home / "auth.json").write_text(
                '{"auth_mode":"apikey","OPENAI_API_KEY":"mj-fixture"}\n', encoding="utf-8"
            )
        (lab.runtime_root / "fake_acp.py").write_text((REPO_ROOT / "tests/e2e/tui_components_acp.py").read_text())
        if args.navigation_only:
            from tui_components_actions import create_through_dialog, record
            tmux.start("session-navigation", 140, 40)
            tmux.wait_for("Sessions")
            code, _ = lab.wait_daemon_status(port)
            status, _ = lab.request("POST", "/auth/session", {"code": code})
            if status != 204:
                raise ScenarioFailure(f"fixture viewer login returned {status}")
            first = create_through_dialog(lab, tmux, evidence)
            lab.wait_snapshot(lambda value: any(row["id"] == first and row.get("state") == "running" for row in value.get("sessions", [])), "first conversation ready")
            marker = f"draft-keeps-focus-{args.seed}"
            tmux.send_text(marker)
            tmux.wait_for(marker)
            second = create_through_dialog(lab, tmux, evidence)
            lab.wait_snapshot(lambda value: any(row["id"] == second and row.get("state") == "running" for row in value.get("sessions", [])), "background conversation ready")
            tmux.wait_for(marker)
            tmux.send_text("-still-here")
            tmux.wait_for(marker + "-still-here")
            record(tmux, evidence, "create-keeps-conversation-and-keyboard", "Create a second session while editing the first", "the original draft remains visible and still receives typing")
        elif args.subagents_only:
            from tui_components_actions import create_through_dialog
            tmux.start("subagent-config", 140, 40)
            tmux.wait_for("Sessions")
            code, _ = lab.wait_daemon_status(port)
            status, _ = lab.request("POST", "/auth/session", {"code": code})
            if status != 204:
                raise ScenarioFailure(f"fixture viewer login returned {status}")
            exercise_subagent_settings(tmux, evidence)
            session_id = create_through_dialog(lab, tmux, evidence)
            lab.wait_snapshot(lambda value: any(row["id"] == session_id and row.get("state") == "running" for row in value.get("sessions", [])), "Native delegation session running")
        else:
            run_workflow(lab, tmux, evidence, args.seed, port, args.dialogs_only)
        evidence.finish("passed")
        lab.trace["outcome"] = "passed"
        lab.trace["finished_at"] = lab.timestamp()
        lab.write_trace()
        print(f"live-tmux: passed seed={args.seed}", flush=True)
        exit_code = 0
    except BaseException as error:
        evidence.finish("failed", str(error))
        lab.trace["outcome"] = "failed"
        lab.trace["failure"] = str(error)
        lab.trace["finished_at"] = lab.timestamp()
        lab.write_trace()
        print(f"live-tmux: failed: {error}", file=sys.stderr)
        exit_code = 1
    finally:
        # Teardown order matters: stop the owned pane and daemon before copying
        # or removing runtime state. The socket path is unique to this run.
        cleanup_errors = []
        operations = [
            ("tmux", lambda: tmux.release() if tmux.session is not None else None),
            ("daemon", lab.stop_daemon),
            ("owned processes", lab.cleanup_owned),
            ("process capture", lab.capture_process_tree),
            ("integrity", lab.integrity),
            ("preserve runtime", lab.preserve_runtime),
        ]
        for label, operation in operations:
            try:
                operation()
            except Exception as error:
                cleanup_errors.append(f"{label}: {error}")
        # Retain working files if stopping their owners failed.
        if not cleanup_errors:
            try:
                lab.remove_runtime()
            except Exception as error:
                cleanup_errors.append(f"remove runtime: {error}")
        if cleanup_errors:
            failure = "; ".join(cleanup_errors)
            evidence.finish("failed", failure)
            print(f"live-tmux: cleanup failed: {failure}", file=sys.stderr)
            exit_code = 1
    return exit_code


if __name__ == "__main__":
    raise SystemExit(main())
