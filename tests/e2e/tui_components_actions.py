"""Real dialog submissions: verify both domain effects and modal dismissal."""
import json
import re
import time
import tomllib
import sqlite3

from reliability_lab import TIMEOUT_SCALE, ScenarioFailure


def record(tmux, evidence, label, inputs, expected):
    screen = tmux.capture()
    evidence.event(label, inputs, expected, expected, evidence.capture(label, screen))


def _locate_session_row(screen: str, title: str) -> tuple[int, int] | None:
    if not title:
        return None
    lines = screen.splitlines()
    top = None
    left = -1
    for row, line in enumerate(lines):
        for marker in ("╭ Sessions", "╭ S · "):
            col = line.find(marker)
            if col >= 0:
                top = row
                left = col
                break
        if top is not None:
            break
    if top is None:
        return None
    right = lines[top].find("╮", left)
    if right <= left + 1:
        return None
    bottom = next(
        (
            row
            for row in range(top + 1, len(lines))
            if len(lines[row]) > left and lines[row][left] == "╰"
        ),
        None,
    )
    if bottom is None:
        return None
    for row in range(top + 1, bottom):
        segment = lines[row][left + 1 : right]
        col = segment.find(title)
        if col >= 0:
            return min(left + 1 + col + 2, right - 1), row
    min_prefix = min(len(title), 4)
    for row in range(top + 1, bottom):
        segment = lines[row][left + 1 : right]
        for end in range(len(title) - 1, min_prefix - 1, -1):
            col = segment.find(title[:end] + "…")
            if col >= 0:
                return min(left + 1 + col + 2, right - 1), row
    return None


def _wait_session_row(tmux, title: str) -> tuple[int, int]:
    deadline = time.monotonic() + 30 * TIMEOUT_SCALE
    last_screen = ""
    while time.monotonic() < deadline:
        last_screen = tmux.capture()
        pos = _locate_session_row(last_screen, title)
        if pos is not None:
            return pos
        time.sleep(0.1)
    raise ScenarioFailure(f"could not locate session row {title!r} in Sessions pane:\n{last_screen}")


def select_fixture_session(tmux, seed):
    # After a restart the Priority view may be selected instead of a session.
    title = f"live-components-{seed}"
    tmux.mouse_click(*_wait_session_row(tmux, title))
    tmux.wait_until(lambda: title in tmux.capture().splitlines()[0], "fixture conversation selected")


def click(tmux, label):
    from tui_components_tmux import locate_text
    tmux.wait_for(label)
    # A control takes clicks once the frame that drew it has registered it.
    # Right after a step changes, a click on the first letter can land before
    # that, so let the dashboard settle.
    time.sleep(0.3 * TIMEOUT_SCALE)
    x, y = locate_text(tmux.wait_for(label), label, last=True)
    tmux.mouse_click(x + 2, y)


def absent(tmux, marker):
    tmux.wait_until(lambda: marker not in tmux.capture(), f"{marker!r} dialog dismissed")


def open_current(tmux, open_dialog, close, shown, description):
    """Open a dialog that shows what the daemon has already saved.

    A dialog keeps the values the dashboard knew when it opened, and the
    dashboard hears of a change after the daemon saves it. Reopen the dialog
    until it shows the saved values.
    """
    deadline = time.monotonic() + 30 * TIMEOUT_SCALE
    while True:
        open_dialog()
        try:
            tmux.wait_until(shown, description, timeout=2)
            return
        except ScenarioFailure:
            if time.monotonic() >= deadline:
                raise
        close()


def command(tmux, query, dialog):
    tmux.send_prefix(":")
    tmux.wait_for("Commands")
    tmux.send_text(query)
    tmux.wait_for(query.capitalize())
    tmux.send_key("Enter")
    tmux.wait_for(dialog)


def palette_viewport(tmux, evidence):
    """Exercise fit, overflow, filtering, and resize in the actual palette."""
    def popup_text():
        rows = tmux.capture().splitlines()
        top = next(index for index, line in enumerate(rows) if " Commands " in line)
        left = rows[top].index("╭")
        right = rows[top].index("╮", left)
        bottom = next(index for index in range(top + 1, len(rows))
                      if len(rows[index]) > right and rows[index][left] == "╰" and rows[index][right] == "╯")
        return "\n".join(line[left:right + 1] for line in rows[top:bottom + 1])

    # The palette lists a "Recent" group first, then every command in its
    # group: about 85 rows, so a roomy terminal has to be tall.
    tmux.resize_dashboard(140, 100)
    # Palette groups follow the focused pane; use Sessions for this viewport probe.
    click(tmux, "Sessions")
    tmux.send_prefix(":")
    tmux.wait_for("Open settings")
    screen = popup_text()
    # Open settings is also listed under Recent, so look at its last place.
    settings = re.search(r"Settings\s+─", screen)
    anywhere = re.search(r"Anywhere\s+─", screen)
    order = [
        settings.start() if settings else -1,
        screen.rfind("Open settings"),
        anywhere.start() if anywhere else -1,
    ]
    if -1 in order or order != sorted(order):
        raise ScenarioFailure(f"Open settings is not in its Settings section:\n{screen}")
    if "Review settings…" in screen:
        raise ScenarioFailure("obsolete review settings palette entry remains")
    tmux.wait_for("Detach from this terminal")
    if "▐" in popup_text():
        raise ScenarioFailure("roomy palette unnecessarily shows a scrollbar")
    record(tmux, evidence, "palette-roomy", "Ctrl+B : at 140x100", "Settings and the final commands fit together")
    tmux.resize(100, 18)
    tmux.wait_for("Commands")
    tmux.wait_until(lambda: "▐" in popup_text(), "overflow palette scrollbar")
    # Tab moves from the query to the shared list; End must reveal its tail.
    tmux.send_key("Tab")
    tmux.send_key("End")
    tmux.wait_for("Detach from this terminal")
    tmux.wait_until(lambda: "› Dictation" in popup_text(), "the final Dictation command selected after End")
    record(tmux, evidence, "palette-scroll-end", "resize 100x18; Tab, End", "the final command rows remain reachable")
    tmux.send_key("BTab")
    tmux.send_text("open settings")
    tmux.wait_for("Open settings")
    tmux.wait_until(lambda: "▐" not in popup_text(), "filtered palette fits without scrollbar")
    record(tmux, evidence, "palette-filter-small", "Shift-Tab; type open settings", "filtered settings entry fits in the short palette")
    tmux.send_key("Enter")
    tmux.wait_for("× Settings")
    # Settings has no Cancel button; Escape closes it (through the dirty guard).
    tmux.send_key("Escape")
    absent(tmux, "× Settings")
    tmux.resize_dashboard(140, 40)


def open_review_settings(tmux):
    tmux.send_prefix("s")
    tmux.wait_for("Code Review")
    # One click on a Settings row opens its page.
    click(tmux, "Code Review")
    tmux.wait_for("Add reviewer")


def save_review_settings(lab, tmux, evidence):
    """Review runs before push exactly when reviewers are configured."""
    original = lab.snapshot()["review_config"]
    if original["reviewers"]:
        raise ScenarioFailure("the review settings scenario starts without reviewers")
    open_review_settings(tmux)
    # Autoconfigure only picks models it knows to be supported, which a fixture
    # profile's are not, so add the first advertised model by hand.
    click(tmux, "Add reviewer")
    click(tmux, "Save Settings")
    absent(tmux, "× Settings")
    lab.wait_snapshot(lambda value: value["review_config"]["trigger"] == "push", "review turned on by its reviewers")
    record(
        tmux,
        evidence,
        "review-save-dismissed",
        "Add a reviewer and click Save",
        "settings close and review runs before push",
    )

    def close():
        click(tmux, "  Cancel  ")
        absent(tmux, "× Settings")

    open_current(
        tmux, lambda: open_review_settings(tmux), close,
        lambda: "Remove" in tmux.capture(), "review settings list the saved reviewer",
    )
    for _ in lab.snapshot()["review_config"]["reviewers"]:
        click(tmux, "Remove")
    click(tmux, "Save Settings")
    absent(tmux, "× Settings")
    lab.wait_snapshot(lambda value: value["review_config"] == original, "original review settings restored")


def open_target_actions(tmux, target):
    from tui_components_tmux import locate_text
    # A host row groups runtimes. Select the fixture runtime in the dialog.
    row = f"{target:<24} local bare"

    def open_dialog():
        tmux.mouse_click(*locate_text(tmux.capture(), "localhost", last=True))
        tmux.send_key("Enter")
        tmux.wait_for("Target actions")

    def close():
        tmux.send_key("Escape")
        absent(tmux, "Target actions")

    open_current(tmux, open_dialog, close, lambda: row in tmux.capture(), f"Target actions lists {target}")
    click(tmux, row)


def save_target_id(lab, tmux, evidence):
    for old, new in [("rename-probe", "renamed-probe"), ("renamed-probe", "rename-probe")]:
        open_target_actions(tmux, old)
        click(tmux, "  Rename  ")
        tmux.wait_for("Rename target ID")
        tmux.wait_for(f"Current target ID: {old}")
        tmux.send_key("C-u")
        tmux.send_key("Enter")
        tmux.wait_for("Configuration ID cannot be empty")
        tmux.send_text(new)
        tmux.wait_for(new)
        click(tmux, "  Save  ")
        absent(tmux, "Rename target ID")
        absent(tmux, "Target actions")
        def persisted():
            targets = tomllib.loads((lab.config / "config.toml").read_text())["targets"]
            return old not in targets and new in targets
        tmux.wait_until(persisted, "target ID persisted")
        tmux.wait_for(new)
        record(tmux, evidence, "target-id-save-" + new, "empty validation; type ID; Save", "Save closes the ID editor and its parent; config contains the new ID")


def save_container_settings(lab, tmux, evidence):
    # Read the daemon's own host capacity limits for this session's target
    # rather than probing OS APIs separately in Python.
    def target_limits(snapshot):
        sessions = snapshot.get("sessions") or []
        if not sessions:
            return None
        target_id = sessions[0].get("target_id")
        for target in snapshot.get("targets") or []:
            if target.get("id") == target_id:
                limits = target.get("container_host_limits")
                if isinstance(limits, dict):
                    return target_id, limits
        return None

    snapshot = lab.wait_snapshot(
        lambda value: target_limits(value) is not None,
        "daemon reported container host limits for target",
    )
    target_id, limits = target_limits(snapshot)
    limit_cpus = int(limits.get("cpus") or 0)
    limit_mem = int(limits.get("memory_bytes") or 0)
    if limit_cpus < 2 or limit_mem < 4 * 1024**3:
        raise ScenarioFailure(
            f"container settings probe requires target capacity >= 2 CPUs and 4 GiB RAM "
            f"(daemon reported {limit_cpus} CPUs, {limit_mem / 1024**3:.2f} GiB for {target_id!r})"
        )
    cpus = min(4, limit_cpus)
    memory_gib = 4

    def editor_shows() -> bool:
        screen = tmux.capture()
        return (
            re.search(rf"│CPUs: {cpus}\s+│", screen) is not None
            and re.search(rf"│Memory \(GiB\): {memory_gib}\s+│", screen) is not None
        )

    command(tmux, "container settings", "Edit container")
    tmux.send_text(str(cpus))
    tmux.send_key("Tab")
    tmux.send_text(str(memory_gib))
    tmux.wait_until(editor_shows, f"container editor shows {cpus} CPUs and {memory_gib} GiB")
    click(tmux, "  Save  ")
    absent(tmux, "Edit container")
    # Notices can be replaced by attach progress. Check the durable write
    # itself before reopening, rather than depending on a transient notice.
    def persisted():
        with sqlite3.connect(f"{(lab.data / 'mj.sqlite3').as_uri()}?mode=ro", uri=True) as db:
            rows = db.execute("SELECT resource_allocation FROM sessions").fetchall()
        def allocation(value):
            if isinstance(value, dict):
                if value.get("cpus") == cpus and value.get("memory_bytes") == memory_gib * 1024**3:
                    return True
                return any(allocation(item) for item in value.values())
            if isinstance(value, list):
                return any(allocation(item) for item in value)
            return False
        return len(rows) == 1 and any(
            allocation(json.loads(row[0])) for row in rows if row[0]
        )
    tmux.wait_until(persisted, "container settings persisted")

    def close():
        click(tmux, "  Cancel  ")
        absent(tmux, "Edit container")

    open_current(
        tmux, lambda: command(tmux, "container settings", "Edit container"), close,
        editor_shows, f"reopened container editor shows {cpus} CPUs and {memory_gib} GiB",
    )
    record(tmux, evidence, "container-save-reopen", f"Save {cpus} CPUs / {memory_gib} GiB; reopen settings", "Save closes the editor and reopening loads the stored settings")
    close()


def stop_and_resume(lab, tmux, evidence, session_id, dialogs_only=False):
    tmux.send_prefix(":")
    tmux.wait_for("Commands")
    tmux.send_text("suspend session")
    tmux.wait_for("Suspend session")
    tmux.send_key("Escape")
    absent(tmux, " Commands ")
    if not any(row["id"] == session_id and row["state"] == "running" for row in lab.snapshot()["sessions"]):
        raise ScenarioFailure("Closing the palette suspended the session")
    tmux.send_prefix(":")
    tmux.wait_for("Commands")
    tmux.send_text("suspend session")
    tmux.wait_for("Suspend session")
    # Enter runs the entry. An idle session takes the plain confirmation;
    # a still-busy one takes the interrupt confirmation — and submitting
    # the plain one can still transition into the interrupt dialog if the
    # session is busy when the request lands (the plain dialog dismisses
    # on refusal before the interrupt one draws). Loop on the drawn
    # buttons until the session actually suspends instead of choosing
    # only once.
    tmux.send_key("Enter")
    from tui_components_tmux import locate_text

    deadline = time.monotonic() + 30 * TIMEOUT_SCALE
    confirm_labels = ("Interrupt & suspend", "Continue anyway", "  Suspend  ")
    def suspended(snapshot):
        row = lab.session(snapshot, session_id)
        return row is not None and row["state"] == "suspended"

    confirmed = False
    while time.monotonic() < deadline:
        if suspended(lab.snapshot()):
            if not confirmed:
                raise ScenarioFailure("session suspended before any confirmation button was clicked")
            break
        screen = tmux.capture()
        # The dialog can show plain Suspend, Continue anyway (preflight warning
        # on an active turn), or Interrupt & suspend, and can dismiss or
        # transition between this capture and the click landing; press from a
        # fresh capture each time and treat a vanished button as "re-check".
        try:
            label = next((candidate for candidate in confirm_labels if candidate in screen), None)
            if label is not None:
                time.sleep(0.3 * TIMEOUT_SCALE)
                x, y = locate_text(tmux.capture(), label, last=True)
                tmux.mouse_click(x + 2, y)
                confirmed = True
            else:
                time.sleep(0.1)
        except ScenarioFailure:
            continue
    else:
        raise ScenarioFailure("session did not suspend after confirmations")
    def suspend_dismissed() -> bool:
        screen = tmux.capture()
        return all(marker not in screen for marker in (*confirm_labels, "Suspend session?"))

    tmux.wait_until(suspend_dismissed, "suspend confirmation dismissed")
    lab.wait_snapshot(suspended, "session suspended with recovery copy")
    record(tmux, evidence, "stop-command-dismissed", "Close palette; reopen, Enter on Suspend session, confirm", "Closing the palette retains the session; running the command and confirming suspends it")
    from tui_review_discovery import exercise_offline_cancel
    if not dialogs_only:
        exercise_offline_cancel(lab, tmux, evidence)
    tmux.send_prefix("g")
    # A suspended session is on the Mjolnir tab, the second of the picker.
    tmux.wait_for("Live sessions")
    tmux.send_key("Right")
    # "No suspended sessions" shows while the list loads; the title with
    # the sort order replaces it once the rows are there.
    tmux.wait_for("Suspended sessions · newest first")
    # The arrow left the focus on the tab strip, so use the button.
    click(tmux, "  Resume  ")
    tmux.wait_for_any(("Resume · 1/3 profile", "Resume · 1/2 profile"), "resume profile")
    tmux.send_key("Enter")
    target = "Resume · 2/3 new target"
    previous = "Resume · 1/2 profile"
    review = "Resume · 2/2 review"
    if target in tmux.wait_for_any((target, review), "resume target or review"):
        previous = target
        review = "Resume · 3/3 review"
        record(tmux, evidence, "resume-target-before-next", "advance Profile", "target selector and Next visible")
        click(tmux, "  Next  ")
        tmux.wait_for(review)
    record(tmux, evidence, "resume-first-review", "advance to review", "review visible before Back")
    click(tmux, "  Back  ")
    tmux.wait_for(previous)
    record(tmux, evidence, "resume-back", "click Back", previous)
    click(tmux, "  Next  ")
    tmux.wait_for(review)
    # Next and Resume share the same button origin; dashboard_input suppresses a
    # second click at the same cell within DOUBLE_CLICK_INTERVAL (500 ms) of a
    # modal layer transition so a double-click on Next cannot accidentally submit.
    time.sleep(0.55)
    click(tmux, "  Resume  ")
    absent(tmux, review)
    lab.wait_snapshot(lambda value: any(row["id"] == session_id and row["state"] == "running" for row in value["sessions"]), "same session resumed")
    record(tmux, evidence, "resume-submit-dismissed", "Back, Next, Resume", "final Resume closes its wizard and the same session runs again")


def destroy_confirmation(lab, tmux, evidence):
    sessions = lab.snapshot()["sessions"]
    if len(sessions) != 1:
        raise ScenarioFailure("destructive fixture probe requires exactly one owned session")
    session_id = sessions[0]["id"]
    # A confirmation names the session by its title, and by id only without one.
    named = f"Session: {sessions[0]['title']}"
    # Destroying is confirmed by naming it: Cancel and the default Enter keep
    # the session, and only the destroy button removes it.
    command(tmux, "destroy session", "Destroy session?")
    tmux.wait_for(named)
    click(tmux, "  Cancel  ")
    absent(tmux, "Destroy session?")
    if not any(row["id"] == session_id for row in lab.snapshot()["sessions"]):
        raise ScenarioFailure("Cancel destroyed the fixture session")
    command(tmux, "destroy session", "Destroy session?")
    tmux.send_key("Enter")
    absent(tmux, "Destroy session?")
    if not any(row["id"] == session_id for row in lab.snapshot()["sessions"]):
        raise ScenarioFailure("The default confirmation destroyed the fixture session")
    command(tmux, "destroy session", "Destroy session?")
    tmux.wait_for(named)
    click(tmux, "  Destroy session  ")
    absent(tmux, "Destroy session?")
    lab.wait_snapshot(lambda value: not any(row["id"] == session_id for row in value["sessions"]), "confirmed destruction removes only the owned fixture session")
    record(tmux, evidence, "destroy-confirmation-dismissed", "Cancel; default Enter; reopen and Destroy session", "Cancel and default Enter retain the session; Destroy session closes the dialog and removes the fixture session")


def create_through_dialog(lab, tmux, evidence):
    before = {row["id"] for row in lab.snapshot().get("sessions", [])}
    tmux.send_key("C-b")
    tmux.send_key("c")
    tmux.wait_for_any(("New session · 1/4 profile", "New session · 1/3 profile"), "new session profile")
    tmux.send_key("Home")
    tmux.send_key("Enter")
    target = "New session · 2/4 target"
    project = "New session · 2/3 local project"
    review = "New session · 3/3 review"
    if target in tmux.wait_for_any((target, project), "target or local project"):
        click(tmux, "  Next  ")
        project = "New session · 3/4 local project"
        review = "New session · 4/4 review"
        tmux.wait_for(project)
    # Clear the launch-directory default before checking empty-input validation.
    tmux.send_key("C-u")
    tmux.send_key("Enter")
    tmux.wait_for("Project directory cannot be empty")
    tmux.send_text("relative")
    tmux.send_key("Enter")
    tmux.wait_for("Enter an absolute path or a path starting with ~/")
    record(tmux, evidence, "new-invalid-project", "submit empty and relative paths", "validation stays in the editable project step")
    tmux.send_key("C-u")
    tmux.send_raw("\x1b[200~" + str(lab.project) + "\x1b[201~")
    tmux.wait_for(str(lab.project))
    click(tmux, "  Next  ")
    tmux.wait_for(review)
    click(tmux, "  Back  ")
    tmux.wait_for(project)
    tmux.wait_for(str(lab.project))
    click(tmux, "  Next  ")
    tmux.wait_for(review)
    tmux.wait_for("Sub-agents")
    tmux.wait_for("Set up workers in Settings → Sub-agents.")
    click(tmux, "☐ Workers")
    for grant in ("Workers", "Orchestrators", "Oracle"):
        tmux.wait_for("☐ " + grant)
    record(tmux, evidence, "create-delegation-disabled", "click Workers", "unconfigured grants stay unchecked with setup guidance")
    click(tmux, "  Create  ")
    lab.wait_snapshot(lambda value: any(row["id"] not in before for row in value.get("sessions", [])), "Create creates a durable session")
    record(tmux, evidence, "new-create-effect", "click Create on final review", "a new durable session exists")
    absent(tmux, review)
    time.sleep(0.2)
    added = [row for row in lab.snapshot().get("sessions", []) if row["id"] not in before]
    if len(added) != 1:
        raise ScenarioFailure(f"Create produced {len(added)} sessions")
    record(tmux, evidence, "new-create-dismissed", "wait after Create", "review dialog closes and exactly one session was created")
    if not before:
        tmux.wait_for("Select a session to open its conversation.")
        record(tmux, evidence, "new-create-keeps-selection", "wait for background creation", "Create leaves the conversation empty until explicitly selected")
        title = added[0]["title"]
        # Match inside the Sessions pane (supporting truncated titles while
        # Starting) so the footer launch notice cannot hijack the click (#1897).
        _wait_session_row(tmux, title)
        time.sleep(0.3 * TIMEOUT_SCALE)
        x, y = _wait_session_row(tmux, title)
        tmux.mouse_click(x, y)
        tmux.send_key("Enter")
    return added[0]["id"]
