#!/usr/bin/env python3
"""Drive the real Hel web viewer concurrently with a terminal dashboard."""

from __future__ import annotations

import argparse
import contextlib
import json
import os
import pathlib
import subprocess
import sys
import time
import tomllib
import traceback

from reliability_lab import Lab, ScenarioFailure, TIMEOUT, TIMEOUT_SCALE


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser()
    parser.add_argument("--seed", required=True, type=int)
    parser.add_argument("--hel", required=True, type=pathlib.Path)
    return parser.parse_args()


def start_dashboard(lab: Lab):
    client = lab.start_tui("tui-1")
    # Startup opens the last workspace directly, including its empty state,
    # and that empty state is what proves the dashboard finished drawing. The
    # footer cannot: any notice, such as the first-launch key hint, replaces
    # its hints for as long as the notice shows.
    client.wait_for("No live session in this workspace.")
    return client


def qr_url(lab: Lab) -> str:
    reply = lab.daemon_request({"action": "status"})
    if not isinstance(reply, dict) or reply.get("reply") != "status":
        raise ScenarioFailure(f"unexpected daemon status reply: {reply!r}")
    phone = reply.get("value", {}).get("phone_status", {})
    url = phone.get("qr_login_url") if isinstance(phone, dict) else None
    if not isinstance(url, str) or not url.startswith("https://"):
        raise ScenarioFailure(f"daemon did not publish an HTTPS QR login URL: {phone!r}")
    return url


def wait_marker_or_exit(marker: pathlib.Path, browser: subprocess.Popen[bytes]) -> None:
    # The browser walks the whole normal operator flow before it goes offline:
    # the quota and targets pages, the four-step new-session wizard, a real
    # provision, and a conversation. That is minutes of honest work, not the
    # single page load this wait was first sized for.
    deadline = time.monotonic() + 300
    while time.monotonic() < deadline:
        if marker.exists():
            return
        code = browser.poll()
        if code is not None:
            raise ScenarioFailure(f"Playwright exited before browser/TUI synchronization ({code})")
        time.sleep(0.05)
    raise ScenarioFailure("Playwright did not reach its offline synchronization point")


# The footer names the keys the focused pane owns, so it is the surface's own
# report of where the keyboard is. Border styles say the same thing, but a
# partially redrawn frame can show two panes bordered alike for one frame,
# whereas the footer is one line that is always rewritten whole.
PANE_RING = ("Sessions", "Prompt", "Targets", "Quota")
# Sessions offers its filter whenever it has the keyboard, selected row or not.
SESSIONS_FOCUSED = "/ search"
# Opening needs a selected session. Nothing is selected until a conversation
# is open, and the arrow keys select a row, which opens it.
SESSION_SELECTED = "Enter open"


def focus_sessions(client, deadline: float) -> None:
    """Put the keyboard on the Sessions pane and prove it landed there.

    Which pane starts with the keyboard depends on the surface's state, so walk
    the ring and read the footer rather than assuming one keystroke is enough.
    """
    for _ in range(len(PANE_RING) * 2):
        remaining(deadline)
        if SESSIONS_FOCUSED in client.text():
            return
        client.send(b"\t")
        focus_deadline = min(deadline, time.monotonic() + 2)
        while time.monotonic() < focus_deadline:
            if SESSIONS_FOCUSED in client.text():
                return
            time.sleep(min(0.05, remaining(deadline)))
    raise ScenarioFailure(
        f"the keyboard never reached the Sessions pane: {client.text()[-4000:]}"
    )


def select_only_session(client, deadline: float) -> None:
    """Select the lab's one session so session commands act on it."""
    if SESSION_SELECTED in client.text():
        return
    client.send(b"\x1b[B")
    client.wait_for(SESSION_SELECTED, timeout=remaining(deadline))


def remaining(deadline: float) -> float:
    left = deadline - time.monotonic()
    if left <= 0:
        raise ScenarioFailure("browser/TUI handshake timed out")
    return left


def stop_from_dashboard(lab: Lab, client, title: str, deadline: float) -> dict[str, object]:
    focus_sessions(client, deadline)
    select_only_session(client, deadline)
    # The palette is a prefix chord (ctrl+b then :); it has no function key.
    client.send(b"\x02:")
    client.wait_for("Search commands", timeout=remaining(deadline))
    client.send(b"suspend session\r")
    # Safe workspaces suspend automatically, so the checking dialog can close
    # between screen reads. Wait for the durable state or an actionable warning.
    last_key = None
    while time.monotonic() < deadline:
        screen = client.text()
        snapshot = lab.snapshot(timeout=remaining(deadline))
        if (lab.session_titled(snapshot, title) or {}).get("state") == "suspended":
            return snapshot
        key = None
        if "Suspension could not complete" in screen:
            # Retry suspension answers r (Cancel is c, and Suspend without
            # checkpoint is s, which would drop the checkpoint). A retry can
            # fail again while the daemon has yet to adopt the session.
            key = b"r"
        elif ("Suspend session?" in screen and "Checking workspace" not in screen
                and "Fixing safe blockers" not in screen):
            # A warning leaves the consent dialog open; Suspend answers s.
            key = b"s"
        # Send a dialog's key again at most every 2 seconds (the scenario's
        # earlier retry interval): a retry can fail and reopen the same dialog
        # between two reads, and a key sent sooner could reach the dashboard
        # while the dialog closes.
        now = time.monotonic()
        if key is not None and (last_key is None or now - last_key >= 2):
            client.send(key)
            last_key = now
        time.sleep(min(0.05, remaining(deadline)))
    raise ScenarioFailure(f"the TUI suspension did not complete: {client.text()[-4000:]}")



def run_layout_matrix(lab: Lab, web_root: pathlib.Path, environment: dict[str, str]) -> None:
    """Run the deterministic Playwright project against the live daemon.

    This runs after the reliability scenario against the same live daemon, so
    it costs one extra browser rather than a second lab. The layout and
    accessibility checks at three viewport widths take the lab environment
    from this call and see real pages with real sessions on them rather than
    an empty shell; the quota and plan-mode interaction cases use controlled
    API fixtures without contacting providers or using live authentication.
    """
    log = (lab.root / "layout.log").open("wb")
    matrix_environment = dict(environment)
    matrix = subprocess.Popen(
        [str(web_root / "node_modules/.bin/playwright"), "test", "--project", "deterministic"],
        cwd=web_root,
        env=matrix_environment,
        stdout=log,
        stderr=subprocess.STDOUT,
        start_new_session=True,
    )
    lab.record_process("started", "playwright-layout", matrix.pid)
    try:
        return_code = matrix.wait(timeout=TIMEOUT * 8)
    except subprocess.TimeoutExpired as error:
        raise ScenarioFailure("the layout matrix did not finish") from error
    finally:
        log.close()
    if return_code != 0:
        raise ScenarioFailure(
            f"the layout matrix failed with exit code {return_code}: "
            f"{(lab.root / 'layout.log').read_text()[-4000:]}"
        )
    lab.record_process("stopped", "playwright-layout", matrix.pid)


def run(lab: Lab) -> None:
    port = lab.prepare(phone_tls=True)
    config_path = lab.config / "config.toml"
    config_path.write_text(config_path.read_text() + '\n[targets.destination]\nkind = "bare"\n')
    dashboard = start_dashboard(lab)
    # Startup can discover installed harnesses. Never let a live test offer a
    # profile whose home points at the operator's credentials.
    profiles = tomllib.loads(config_path.read_text()).get("profiles", {})
    for name, profile in profiles.items():
        home = profile.get("home")
        if home and not pathlib.Path(home).resolve().is_relative_to(lab.runtime_root.resolve()):
            raise ScenarioFailure(f"profile {name} escaped the isolated lab home: {home}")
    code, _ = lab.wait_daemon_status(port)
    status, _ = lab.request("POST", "/auth/session", {"code": code})
    if status != 204:
        raise ScenarioFailure(f"Python observer login returned {status}")
    login_url = qr_url(lab)
    title = f"browser-reliability-{lab.seed}"
    ready_marker = lab.runtime_root / "browser-ready"
    changed_marker = lab.runtime_root / "tui-changed"
    web_root = pathlib.Path(__file__).resolve().parent / "web"
    browser_log = (lab.root / "browser.log").open("wb")
    environment = lab.environment()
    # The lab isolates managed harnesses with XDG_CACHE_HOME. Chromium remains
    # in the caller's installed browser cache, not the empty harness cache.
    environment.setdefault(
        "PLAYWRIGHT_BROWSERS_PATH",
        str(pathlib.Path(os.environ.get("XDG_CACHE_HOME", pathlib.Path.home() / ".cache")) / "ms-playwright"),
    )
    # Four dashboard waits, eight two-second focus attempts, the two resize
    # pauses, and the stop's 60-second preflight/retry plus one state wait.
    handshake_budget = 5 * TIMEOUT + (len(PANE_RING) * 2 * 2 + 0.7 + 60) * TIMEOUT_SCALE
    environment.update(
        {
            "MJ_BROWSER_BASE_URL": lab.base_url,
            "MJ_BROWSER_CODE": code,
            "MJ_BROWSER_QR_URL": login_url,
            "MJ_BROWSER_TITLE": title,
            "MJ_BROWSER_MOVE_TARGET": "destination",
            "MJ_BROWSER_PROJECT_DIRECTORY": str(lab.project),
            "MJ_BROWSER_READY_MARKER": str(ready_marker),
            "MJ_TUI_CHANGED_MARKER": str(changed_marker),
            "MJ_TUI_HANDSHAKE_TIMEOUT_MS": str(handshake_budget * 1000),
            "MJ_BROWSER_TRACE": str(lab.root / "browser-trace.zip"),
            "MJ_BROWSER_SCREENSHOT": str(lab.root / "browser-failure.png"),
        }
    )
    browser = subprocess.Popen(
        [str(web_root / "node_modules/.bin/playwright"), "test", "--project", "lab"],
        cwd=web_root,
        env=environment,
        stdout=browser_log,
        stderr=subprocess.STDOUT,
        start_new_session=True,
    )
    lab.record_process("started", "playwright", browser.pid)
    try:
        wait_marker_or_exit(ready_marker, browser)
        # The file timestamp is the browser's start; convert its age to a
        # monotonic deadline so scheduling delays consume the same budget.
        deadline = time.monotonic() + handshake_budget - (time.time() - ready_marker.stat().st_mtime)
        dashboard.wait_for(title, timeout=remaining(deadline))
        dashboard.resize(18, 72)
        time.sleep(min(0.2, remaining(deadline)))
        # Keep the pane-specific footer visible for focus_sessions; narrower
        # layouts intentionally drop that group before the global shortcuts.
        dashboard.resize(40, 200)
        time.sleep(min(0.5, remaining(deadline)))
        dashboard.wait_for(title, timeout=remaining(deadline))
        lab.record_action("dashboard-resized", rows=40, columns=200)
        # The stopped session leaves the feed, so name it while it is live.
        session = lab.session_titled(lab.snapshot(timeout=remaining(deadline)), title)
        if session is None:
            raise ScenarioFailure(f"the browser's session {title} is not in the feed")
        snapshot = stop_from_dashboard(lab, dashboard, title, deadline)
        remaining(deadline)
        changed_marker.write_text("TUI stop reached durable state\n")
        lab.record_action("tui-stopped-session", session_id=session["id"])
        try:
            # The browser drives a full resume after the TUI stop — navigate to
            # the resume page, resume the session, wait for it to provision,
            # then stop it again — so it needs materially longer here than the
            # single reconnect this wait was originally sized for.
            return_code = browser.wait(timeout=TIMEOUT * 8)
        except subprocess.TimeoutExpired as error:
            raise ScenarioFailure("Playwright did not finish after SSE reconnection") from error
        if return_code != 0:
            raise ScenarioFailure(f"Playwright failed with exit code {return_code}")
        lab.record_process("stopped", "playwright", browser.pid)
        run_layout_matrix(lab, web_root, environment)
        (lab.root / "browser-transcript.json").write_text(
            json.dumps(snapshot, indent=2, sort_keys=True) + "\n"
        )
        quit_elapsed = dashboard.quit()
        lab.record_process("stopped", "tui-1", dashboard.process.pid)
        if quit_elapsed >= 2:
            raise ScenarioFailure(f"dashboard quit took {quit_elapsed:.3f}s")
        lab.stop_daemon()
        lab.integrity()
        leaks = lab.leak_report()
        if leaks:
            raise ScenarioFailure(leaks)
        lab.trace["finished_at"] = lab.timestamp()
        lab.trace["outcome"] = "passed"
        lab.write_trace()
    finally:
        if browser.poll() is None:
            with contextlib.suppress(ProcessLookupError):
                os.killpg(browser.pid, 15)
            with contextlib.suppress(subprocess.TimeoutExpired):
                browser.wait(timeout=2)
        browser_log.close()


def main() -> int:
    args = parse_args()
    lab = Lab(args.hel, "browser-tui-convergence", args.seed)
    print(f"browser reliability: artifacts={lab.root}", flush=True)
    try:
        run(lab)
    except BaseException as error:
        (lab.root / "failure-traceback.txt").write_text(traceback.format_exc())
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
        print(f"browser reliability: failed: {error}", file=sys.stderr)
        return 1
    lab.capture_process_tree()
    lab.preserve_runtime()
    lab.remove_runtime()
    print("browser reliability: passed clients=2 sse_reconnect=1 leaks=0", flush=True)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
