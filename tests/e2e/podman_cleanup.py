"""Cleanup for Podman stores under isolated test homes, after workloads stop."""

import os
from pathlib import Path
import shutil
import subprocess


def remove_isolated_podman_overlay(store: Path, env: dict[str, str], *, private_runtime: bool) -> None:
    """Remove rootless overlay children as their mapped owner, leaving host metadata.

    Rootless Podman keeps its user namespace in a pause process recorded under
    XDG_RUNTIME_DIR. When the caller gave Podman a runtime directory of its own
    (private_runtime), that process is the caller's and is stopped here, before
    the directory is deleted. Otherwise it is the host user's shared one, and
    stopping it would take down the user's own containers, so it is left alone.
    """
    mounted = [Path(root) for root, _, _ in os.walk(store, followlinks=False)
               if os.path.ismount(root)]
    if mounted:
        raise RuntimeError("isolated Podman store still has mounted paths: "
                           + ", ".join(str(path) for path in mounted))
    overlay = store / "overlay"
    pause = Path(env["XDG_RUNTIME_DIR"]) / "libpod" / "tmp" / "pause.pid" if private_runtime else None
    if not overlay.is_dir() and (pause is None or not pause.exists()):
        return
    podman = shutil.which("podman", path=env.get("PATH"))
    if not podman:
        raise RuntimeError("isolated rootless Podman store exists but podman is unavailable")

    def run(*args: str) -> None:
        result = subprocess.run(
            [podman, *args], env=env, capture_output=True, text=True, timeout=90,
        )
        if result.returncode:
            raise RuntimeError(result.stderr.strip() or result.stdout.strip()
                               or f"podman {args[0]} exited {result.returncode}")

    # Attempt both steps and report every failure: the pause process must stop
    # even when the removal failed, and neither error may hide the other.
    errors = []
    if overlay.is_dir():
        try:
            # Enumerate after unshare starts: Podman may create more children
            # during startup, and overlay itself can be a namespace mount.
            run("unshare", "find", str(overlay), "-mindepth", "1", "-maxdepth", "1",
                "-exec", "rm", "-rf", "--", "{}", "+")
        except Exception as error:
            errors.append(f"remove overlay: {error}")
    if pause is not None and pause.exists():
        try:
            run("system", "migrate")
            if pause.exists():
                raise RuntimeError(f"Podman pause process still recorded at {pause}")
        except Exception as error:
            errors.append(f"stop pause process: {error}")
    if errors:
        raise RuntimeError("; ".join(errors))
