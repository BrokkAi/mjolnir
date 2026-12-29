#!/usr/bin/env python3
r"""Recover idle suspend with the last worker before relay protocol 121.

From the repo root, build current binaries with GOFLAGS=-tags=mjtesthooks
go/scripts/build.sh. Build the historical source archive separately so its
stamp overlay never touches the current build.

rev=a0be3ca0360895ee46a7d82059f0c5856aa974c0
old=$(mktemp -d "$PWD/go/bin/old.XXXXXXXX")
git archive "$rev" go | tar -x -C "$old"
GIT_CEILING_DIRECTORIES="$old" MJ_BUILD_REVISION=$rev \
MJ_BUILD_COMMIT_TIME=$(git show -s --format=%ct "$rev") \
MJ_GO_PACKAGES="./cmd/mj ./cmd/mj-worker" GOFLAGS=-tags=mjtesthooks "$old/go/scripts/build.sh"
python3 tests/e2e/old_worker_suspend.py --old-bin "$old/go/bin"
"""
import argparse
import json
import os
from pathlib import Path
import subprocess

import reliability_lab
from mirror_manifest import read_mirror
from origin_delta_suspend import WAIT, wait_for
from test_hook_chaos import kill_hook_owner, wait_hook


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--old-bin", required=True, type=Path)
    parser.add_argument("--mj", type=Path, default=Path("go/bin/mj"))
    parser.add_argument("--worker", type=Path, default=Path("go/bin/mj-worker"))
    args = parser.parse_args()
    lab = reliability_lab.Lab(args.old_bin / "mj", "old-worker-suspend", 0)
    print(lab.runtime_root)
    lab.hook_name = "origin_delta_after_preflight"
    instance = f"old-worker-{os.getpid()}"
    env = dict(lab.environment(), MJ_INSTANCE=instance, MJ_WORKER_BINARY=str(args.old_bin.resolve() / "mj-worker"))

    def run(*command):
        return subprocess.check_output(command, env=env, text=True, timeout=WAIT).strip()

    def mj(*arguments):
        return run(lab.hel, "--instance", instance, *arguments)

    def record():
        return reliability_lab.session_record(lab.data, session)

    def state(expected):
        def check():
            row = record()
            if row.get("last_checkpoint_error") or row.get("last_error"):
                raise AssertionError(row)
            return row if row["state"] == expected else None
        return wait_for(check, expected)

    try:
        lab.prepare()
        with (lab.config / "config.toml").open("a") as config:
            config.write("\n[jev]\nenabled = false\n[github.watch]\nenabled = false\n")
        origin = lab.runtime_root / "origin.git"
        run("git", "clone", "--bare", lab.project, origin)
        run("git", "-C", lab.project, "remote", "add", "origin", origin)
        run("git", "-C", lab.project, "fetch", "origin")
        mj("workspaces", "create", "Upgrade", "--json")
        session = json.loads(mj(
            "new", "--workspace", "Upgrade", "--profile", "fake", "--target", "localhost",
            "--project-directory", lab.project, "--subagents", "none", "--json",
        ))["session_id"]
        before = state("running")
        checkout = Path(before["managed_worktree"]["worktree_root"])
        root = Path(before["target"]["worker_root"])
        binary = root / "hel"
        current = run(args.worker, "worker", "build-id")
        # Closing excludes the background idle upgrade. Recover the accepted
        # suspend with an older live harness before any stop was recorded.
        mj("suspend", "--session", session)
        pid = wait_hook(lab, lab.hook_name)
        if pid != json.loads((lab.data / "daemon.json").read_text())["pid"]:
            raise AssertionError("preflight hook was not reached by the lab daemon")
        assert record()["state"] == "closing"
        kill_hook_owner(lab, lab.hook_name, pid)
        worker_pid = int((root / "worker.pid").read_text())
        assert reliability_lab.process_is_running(worker_pid)
        previous = run(binary, "worker", "build-id")
        print(session, previous, "->", current)
        assert previous == run(env["MJ_WORKER_BINARY"], "worker", "build-id") != current
        lab.select_binary(args.mj)
        lab.hook_name = "live_suspend_published_intent"
        env = dict(lab.environment(), MJ_INSTANCE=instance, MJ_WORKER_BINARY=str(args.worker.resolve()))
        marker = "written while the daemon was offline\n"
        (checkout / "README.md").write_text(marker)
        mj("workspaces", "list", "--json")
        wait_hook(lab, lab.hook_name)
        assert run(binary, "worker", "build-id") == current
        published, _, _, _ = read_mirror(lab.data, session)
        print("verified final sync generation", published, "with", current)
        assert not reliability_lab.process_is_running(worker_pid)
        log = "".join(p.read_text() for p in (lab.data / "logs").glob("mj-daemon-*.log"))
        assert any("suspend worker upgrade confirmed old process tree stopped" in line
                   and session in line for line in log.splitlines())
        (lab.hooks / f"{lab.hook_name}.continue").touch()
        stopped = state("stopped")
        assert stopped.get("checkpoint") is None and not checkout.exists()
        generation, _, manifest, sealed = read_mirror(lab.data, session)
        assert generation == published and sealed and not manifest["history_only"]
        mj("resume", "--session", session, "--queue", "start", "--json")
        resumed = state("running")
        restored = Path(resumed["managed_worktree"]["worktree_root"])
        assert (restored / "README.md").read_text() == marker
        print("restored sealed generation", generation)
        mj("destroy", "--session", session)
    finally:
        lab.cleanup_owned()
    lab.remove_runtime()


if __name__ == "__main__":
    main()
