#!/usr/bin/env python3
"""Upgrade from a release whose store was mj.sqlite3, with a turn running.

The old build's daemon runs a session on this computer. The first command of
the new build replaces that daemon, which converts the store to PostgreSQL.
The worker and its turn must not notice, the conversation must be whole, and
the old build must not open the old file again.

    python3 tests/e2e/sqlite_upgrade.py --old-mj OLD/mj --mj go/bin/mj --instance NAME

Each build's mj-worker has to be beside its mj.
"""

import argparse
import json
from pathlib import Path
import subprocess
import time

from reliability_lab import Lab, ScenarioFailure, process_is_running

# Long enough for the new daemon to take over while the turn runs.
TURN_SECONDS = 20
WAIT = 120


class UpgradeLab(Lab):
    def __init__(self, args):
        self.instance = args.instance
        super().__init__(args.mj, "sqlite-upgrade", 1)

    def environment(self):
        env = super().environment()
        env["MJ_INSTANCE"] = self.instance
        env.pop("MJ_WORKER_BINARY", None)
        return env


def wait_for(predicate, description):
    deadline = time.monotonic() + WAIT
    while time.monotonic() < deadline:
        if value := predicate():
            return value
        time.sleep(0.1)
    raise ScenarioFailure(f"timed out waiting for {description}")


def run(lab, args):
    def mj(binary, *command, check=True):
        result = subprocess.run([str(binary.resolve()), "--instance", args.instance, *command],
                                env=lab.environment(), capture_output=True, text=True, timeout=WAIT)
        if check and result.returncode:
            raise ScenarioFailure(f"{binary} {command}: {result.stderr or result.stdout}")
        return result

    def daemon():
        return json.loads((lab.data / "daemon.json").read_text())

    def transcript(binary):
        return mj(binary, "transcript", "--session", session, "--json").stdout

    old, new = args.old_mj, args.mj
    lab.prepare(fake_acp_prompt_delay_ms=TURN_SECONDS * 1000)
    mj(old, "workspaces", "create", "Kept workspace")
    session = json.loads(mj(old, "new", "--workspace", "Kept workspace", "--profile", "fake", "--target", "localhost",
                            "--project-directory", str(lab.project), "--subagents", "none", "--json",
                            "said before the upgrade").stdout)["session_id"]
    wait_for(lambda: "reliability reply: said before the upgrade" in transcript(old), "the first reply")
    assert (lab.data / "mj.sqlite3").stat().st_size, "the old build did not use mj.sqlite3"
    before = daemon()
    worker = int((Path(lab.session_record(session)["target"]["worker_root"]) / "worker.pid").read_text())
    mj(old, "message", "--session", session, "running through the upgrade")
    started = time.monotonic()
    wait_for(lambda: "running through the upgrade" in transcript(old), "the second turn")

    sessions = mj(new, "sessions", "--json").stdout
    handoff = time.monotonic() - started
    assert session in sessions, sessions
    after = daemon()
    assert after["pid"] != before["pid"] and after["build_version"] != before["build_version"], (before, after)
    assert process_is_running(worker), "the upgrade stopped the worker"
    assert lab.has_store() and json.loads(mj(new, "database", "status", "--json").stdout)["private"]
    words = transcript(new)
    assert "reliability reply: said before the upgrade" in words, words
    assert "reliability reply: running through the upgrade" not in words, "the turn ended before the upgrade did"
    wait_for(lambda: "reliability reply: running through the upgrade" in transcript(new), "the reply of the kept turn")
    mj(new, "message", "--session", session, "said after the upgrade")
    wait_for(lambda: "reliability reply: said after the upgrade" in transcript(new), "the reply on the new store")
    assert json.loads(mj(new, "workspaces", "list", "--json").stdout), "the workspace is gone"

    # The old build finds its own file fenced.
    mj(new, "daemon", "stop")
    refused = mj(old, "sessions", "--json", check=False)
    assert refused.returncode, "the old build opened the converted store: " + refused.stdout
    lab.integrity()
    print(json.dumps({"result": "passed", "handoff_seconds": round(handoff, 1),
                      "refusal": (refused.stderr or refused.stdout).strip(), "artifacts": str(lab.root)}))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--old-mj", type=Path, required=True)
    parser.add_argument("--mj", type=Path, required=True)
    parser.add_argument("--instance", required=True)
    args = parser.parse_args()
    if args.instance == "default":
        parser.error("use a separate named test instance")
    lab = UpgradeLab(args)
    try:
        run(lab, args)
    finally:
        lab.command("daemon", "stop", check=False)
        lab.cleanup_owned()
        lab.preserve_runtime()
        lab.remove_runtime()


if __name__ == "__main__":
    main()
