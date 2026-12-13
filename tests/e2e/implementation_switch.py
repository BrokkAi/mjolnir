#!/usr/bin/env python3
"""Hand one store's daemon and session from the Rust build to the Go build, one way.

A Rust install moves to the Go build when its update check installs the Go
build in place and restarts into it. Both builds of a release share version,
revision and commit time, so the build whose executable file was written last
is the newer one: the Go build replaces the running daemon, keeps the running
session, and replaces its worker with its own once the session is quiet.

The move is one way. The Go daemon upgrades the store to a revision the Rust
build does not support, so a Rust `mj` that meets the store afterwards, still
open in some terminal or installed again on top, must refuse it, say why, and
leave the Go daemon and its session alone.

This drives exactly that with two installed bundles (the release archives
unpacked: `mj` beside `mj-worker-<target triple>`) in an isolated fixture
whose agent is a scripted ACP harness, so it needs no model, login or network.
Installing a build is modelled as what both installers do to it: its files are
written last. The release workflow runs it on the tag's two x86_64 archives
and publishes the Go build only when it passes.

    python3 tests/e2e/implementation_switch.py --rust DIR --go DIR
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import pathlib
import platform
import re
import shutil
import sys
import time
import urllib.error
import urllib.request

from reliability_lab import (
    MANAGED_CODEX_INSTALL_ID,
    TIMEOUT,
    TIMEOUT_SCALE,
    Lab,
    ScenarioFailure,
    process_is_running,
)

# The daemon's upgrade coordinator looks at quiet sessions every second and
# gives one worker swap at most WORKER_UPGRADE_TIMEOUT, 15 minutes
# (go/internal/daemon/worker_upgrade.go); past that the daemon itself reports the
# swap failed. A swap takes seconds when it works.
WORKER_SWAP_TIMEOUT = 15 * 60 + TIMEOUT
WORKER_TRIPLES = {"x86_64": "x86_64-unknown-linux-musl", "aarch64": "aarch64-unknown-linux-musl"}
WORKER_TRIPLE = WORKER_TRIPLES.get(platform.machine(), "")


def digest(path: pathlib.Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


class SwitchLab(Lab):
    def __init__(self, sources: dict[str, pathlib.Path]):
        super().__init__(sources["rust"] / "mj", "implementation-switch", 0)
        self.bundles: dict[str, pathlib.Path] = {}
        self.workers: dict[str, tuple[int, str]] = {}
        for name, source in sources.items():
            bundle = self.runtime_root / name
            bundle.mkdir()
            for binary in ["mj", f"mj-worker-{WORKER_TRIPLE}"]:
                if not (source / binary).is_file():
                    raise ScenarioFailure(f"{source} has no {binary}")
                shutil.copyfile(source / binary, bundle / binary)
                (bundle / binary).chmod(0o755)
            worker = bundle / f"mj-worker-{WORKER_TRIPLE}"
            self.workers[name] = (worker.stat().st_size, digest(worker))
            self.bundles[name] = bundle
        if self.workers["rust"] == self.workers["go"]:
            raise ScenarioFailure("the two bundles carry the same worker")
        # Installs happen in this order, each written after the last.
        self.clock = time.time() - 3600
        self.token = ""

    def prepare(self) -> int:
        port = super().prepare()
        # The lab seeds one managed Codex install, under the Go build's pin.
        # Each build needs its own pin's install, or its worker installs the
        # harness with npm, which the lab only fakes; and a build's daemon
        # collects every managed install but its own pin's. Keep the seeded
        # install as a template and seed each build's pin before it runs.
        self.codex_template = self.runtime_root / "codex-install-template"
        shutil.copytree(self.managed_codex / MANAGED_CODEX_INSTALL_ID, self.codex_template, symlinks=True)
        self.seed_codex_install("rust")
        return port

    @property
    def managed_codex(self) -> pathlib.Path:
        return self.runtime_root / "cache/mjolnir/harnesses/codex"

    def seed_codex_install(self, name: str) -> None:
        """Seed the managed Codex install the `name` build pins, unless it is there."""
        install = self.pinned_codex_install(name)
        target = self.managed_codex / install
        if target.exists():
            return
        shutil.copytree(self.codex_template, target, symlinks=True)
        manifest = target / "mj-harness.json"
        manifest.write_text(manifest.read_text().replace(MANAGED_CODEX_INSTALL_ID, install))

    def pinned_codex_install(self, name: str) -> str:
        """The managed Codex install id the `name` build was compiled with."""
        found: set[str] = set()
        for binary in self.bundles[name].iterdir():
            found.update(
                match.decode()
                for match in re.findall(rb"brokkai-codex-acp-[0-9.]+_codex-[0-9.]+_pkg[0-9]+", binary.read_bytes())
            )
        if len(found) != 1:
            raise ScenarioFailure(f"the {name} build names {len(found)} managed Codex installs: {sorted(found)}")
        return found.pop()

    def install(self, name: str) -> None:
        """Make `name` the build installed last, as installing it in place does."""
        self.clock += 60
        for path in self.bundles[name].iterdir():
            os.utime(path, (self.clock, self.clock))
        self.record_action("installed", build=name)
        print(f"installed the {name} build", flush=True)

    def run_as(self, name: str, *args: str) -> str:
        self.hel = self.bundles[name] / "mj"
        return self.command(*args).stdout

    def daemon(self) -> tuple[str, int]:
        """Which build the instance's daemon runs, and its process."""
        pid = int(json.loads((self.data / "daemon.json").read_text())["pid"])
        executable = os.readlink(f"/proc/{pid}/exe")
        for name, bundle in self.bundles.items():
            if executable == str(bundle / "mj"):
                return name, pid
        raise ScenarioFailure(f"daemon {pid} runs {executable}, which is neither build's mj")

    def expect_daemon(self, name: str, *, replacing: int | None = None, keeping: int | None = None) -> int:
        running, pid = self.daemon()
        if running != name:
            raise ScenarioFailure(f"the daemon runs the {running} build, not the {name} build")
        if keeping is not None and pid != keeping:
            raise ScenarioFailure(f"the {name} daemon {keeping} was replaced by {pid}")
        if replacing is not None:
            if pid == replacing:
                raise ScenarioFailure(f"daemon {replacing} was not replaced")
            # The handoff waits for the old daemon to exit before the new one
            # serves; allow its process a moment to be reaped.
            deadline = time.monotonic() + TIMEOUT
            while process_is_running(replacing):
                if time.monotonic() > deadline:
                    raise ScenarioFailure(f"the replaced daemon {replacing} is still running beside {pid}")
                time.sleep(0.05)
        self.daemon_pid = pid
        return pid

    def session_workers(self) -> list[tuple[int, str]]:
        """Every worker process of this lab, with the build it runs."""
        found = []
        for pid, _ in self.owned_processes():
            try:
                size = os.stat(f"/proc/{pid}/exe").st_size
                for name, (worker_size, worker_digest) in self.workers.items():
                    if size == worker_size and digest(pathlib.Path(f"/proc/{pid}/exe")) == worker_digest:
                        found.append((pid, name))
            except OSError:
                continue
        return found

    def expect_worker(self, name: str) -> None:
        deadline = time.monotonic() + WORKER_SWAP_TIMEOUT
        workers: list[tuple[int, str]] = []
        while time.monotonic() < deadline:
            workers = self.session_workers()
            if workers and all(build == name for _, build in workers):
                print(f"the session's worker runs the {name} build ({workers[0][0]})", flush=True)
                return
            time.sleep(0.5)
        raise ScenarioFailure(f"the session's worker did not move to the {name} build: {workers}")

    def api(self, path: str, body: object, timeout: float = TIMEOUT) -> dict:
        request = urllib.request.Request(
            self.base_url + "/api/v1" + path, json.dumps(body).encode(),
            headers={"Content-Type": "application/json", "Authorization": "Bearer " + self.token},
        )
        try:
            with self.http.open(request, timeout=timeout) as response:
                return json.load(response)
        except urllib.error.HTTPError as error:
            raise ScenarioFailure(f"{path}: {error.code} {error.read().decode()}") from error

    def connect(self, port: int) -> None:
        """Find the running daemon's viewer and API, which a new daemon moves."""
        self.wait_daemon_status(port)
        self.token = (self.data / "api-token").read_text().strip()

    def finish_turn(self, session: str, text: str) -> None:
        accepted = self.api(f"/sessions/{session}/prompt", {"text": text})
        answer = self.api(
            f"/sessions/{session}/wait",
            {"turn_id": accepted["turn_id"], "timeout_secs": int(TIMEOUT * 3)},
            timeout=TIMEOUT * 3 + 5,
        )
        if answer["outcome"] != "finished":
            raise ScenarioFailure(f"the turn '{text}' did not finish: {answer}")
        print(f"the session finished the turn '{text}'", flush=True)

    def listed(self, name: str, session: str) -> None:
        sessions = json.loads(self.run_as(name, "sessions", "--json"))
        if session not in json.dumps(sessions):
            raise ScenarioFailure(f"the {name} build does not list session {session}: {sessions}")


def refused(lab: SwitchLab, old: str, new: str, pid: int, when: str) -> None:
    """The `old` build must refuse the store `new` upgraded and leave its daemon running."""
    lab.hel = lab.bundles[old] / "mj"
    result = lab.command("sessions", "--json", check=False)
    if result.returncode == 0:
        raise ScenarioFailure(f"the {old} build {when} read the store the {new} build upgraded")
    # The refusal says why, so a person can tell which build to run: the store's
    # revision and what this build supports, or, once the new build's wire
    # protocol is past the old one's (the pinned Rust build speaks 130), that
    # the daemon uses a newer protocol, naming both builds.
    if not re.search(
        r"database schema \d+ requires at least build schema \d+"
        r"|the daemon uses a newer protocol \(\d+\) than this client \(\d+\)",
        result.stderr,
    ):
        raise ScenarioFailure(f"the {old} build {when} failed without saying why: {result.stderr.strip()}")
    lab.expect_daemon(new, keeping=pid)
    print(f"the {old} build {when} refused the store and left the {new} daemon {pid} running", flush=True)


def switch(lab: SwitchLab, port: int, session: str, old: str, new: str) -> None:
    """Install `new` over `old`, as the update check does, and check the one-way handoff."""
    previous = lab.daemon_pid
    # The old build's daemon collected the new build's managed install, as it
    # collects every install but its own; an upgrade would download it again.
    lab.seed_codex_install(new)
    lab.install(new)
    lab.listed(new, session)
    pid = lab.expect_daemon(new, replacing=previous)
    print(f"the {new} build replaced the {old} daemon {previous} with {pid}", flush=True)
    # The old build, still open in another terminal, is now the older one.
    refused(lab, old, new, pid, "still open in another terminal")
    lab.connect(port)
    lab.expect_worker(new)
    lab.finish_turn(session, f"after switching to {new}")
    # Installed again on top, the old build is the one written last. It must
    # still not take the store back: its daemon could not open it.
    lab.install(old)
    refused(lab, old, new, pid, "installed again")
    lab.listed(new, session)
    lab.expect_daemon(new, keeping=pid)
    lab.finish_turn(session, f"after the {old} build was installed again")


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--rust", type=pathlib.Path, required=True, help="the Rust bundle's directory")
    parser.add_argument("--go", type=pathlib.Path, required=True, help="the Go bundle's directory")
    parser.add_argument("--keep", action="store_true", help="keep the runtime directory for inspection")
    args = parser.parse_args()
    if sys.platform != "linux":
        parser.error("the Go build is published for Linux only")
    if not WORKER_TRIPLE:
        parser.error(f"the Go build is published for x86_64 and aarch64, not {platform.machine()}")
    lab = SwitchLab({"rust": args.rust.resolve(), "go": args.go.resolve()})
    passed = False
    try:
        port = lab.prepare()
        # The person has the Rust build, and its daemon runs a session.
        lab.install("go")
        lab.install("rust")
        lab.run_as("rust", "sessions", "--json")
        lab.expect_daemon("rust")
        lab.connect(port)
        workspace = lab.api("/workspaces", {"name": "switch"})["workspace"]["id"]
        session = lab.api("/sessions", {
            "workspace_id": workspace, "profile_id": "fake", "target_id": "localhost",
            "bundle_id": "fixture", "title": "switch", "project_directory": str(lab.project),
            "prompt": "before the switch",
        })["session_id"]
        answer = lab.api(f"/sessions/{session}/wait", {"timeout_secs": int(TIMEOUT * 3)}, timeout=TIMEOUT * 3 + 5)
        if answer["outcome"] != "finished":
            raise ScenarioFailure(f"the first turn did not finish: {answer}")
        lab.expect_worker("rust")
        print(f"the rust daemon {lab.daemon_pid} runs session {session}", flush=True)

        switch(lab, port, session, "rust", "go")

        lab.stop_daemon()
        lab.integrity()
        passed = True
    finally:
        lab.cleanup_owned()
        leaked = lab.leak_report()
        if args.keep or not passed:
            lab.preserve_runtime()
            print(f"artifacts: {lab.root}", flush=True)
        lab.remove_runtime()
        if leaked:
            print(leaked, file=sys.stderr)
            passed = False
    print("PASS: the daemon and session moved from Rust to Go, and Rust could not take them back" if passed else "FAIL", flush=True)
    return 0 if passed else 1


if __name__ == "__main__":
    sys.exit(main())
