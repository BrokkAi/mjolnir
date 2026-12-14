#!/usr/bin/env python3
"""Publish or revoke a pilot session's RQL assignment."""
import argparse
import fcntl
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import subprocess
import sys
import tempfile
import tomllib
from urllib.parse import urlsplit


HERE = Path(__file__).resolve().parent
TOOLS = frozenset("query_code query_code_diagnostics flow_query analyze_diff blast_radius search_symbols get_symbol_locations get_symbol_sources get_summaries scan_usages_by_location get_declarations_by_location get_definitions_by_location get_type_by_location usage_graph get_symbol_ancestors list_function_sources".split())
DEFAULT_CONFIG = Path.home() / ".config/mjolnir/instances/rql-census-pilot/config.toml"


def atomic_write(path, text):
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, name = tempfile.mkstemp(dir=path.parent, prefix=f".{path.name}.")
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as output:
            output.write(text)
            output.flush()
            os.fsync(output.fileno())
        os.replace(name, path)
    finally:
        Path(name).unlink(missing_ok=True)


def key_pair(directory, sid):
    directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    private = directory / sid / "key"
    if not private.exists():
        with tempfile.TemporaryDirectory(dir=directory) as temp:
            stage = Path(temp) / sid
            stage.mkdir(mode=0o700)
            subprocess.run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "",
                            "-C", f"rql-pilot-{sid}", "-f", str(stage / "key")],
                           check=True, stdout=sys.stderr)
            stage.rename(private.parent)
    public = private.with_suffix(".pub").read_text().split()
    kind, token = public[:2]
    if kind != "ssh-ed25519":
        raise ValueError("expected an Ed25519 writer key")
    return private.read_text(), f"{kind} {token}"


def authorized_entry(transport, sid, public):
    command = shlex.join([str(HERE / "serve-bifrost.sh"), str(transport), sid])
    if "\n" in command or "\r" in command:
        raise ValueError("forced-command paths must fit on one line")
    command = command.replace('"', '\\"')
    return f'restrict,command="{command}" {public} rql-pilot-{sid}'


def host_assignment(assignment, *, revoke):
    sid = assignment["session_id"]
    transport = Path(os.environ["RQL_TRANSPORT_CONFIG"]).resolve()
    auth = Path(os.environ["RQL_AUTHORIZED_KEYS"]).resolve()
    if auth.is_relative_to((Path.home() / ".ssh").resolve()):
        raise ValueError("RQL_AUTHORIZED_KEYS must be a dedicated pilot file outside ~/.ssh")
    key_dir = transport.parent / ".rql-writer-keys"
    transport.parent.mkdir(parents=True, exist_ok=True)
    with transport.with_name(f"{transport.name}.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        config = json.loads(transport.read_text()) if transport.exists() else {}
        sessions = config.setdefault("sessions", {})
        lines = auth.read_text().splitlines() if auth.exists() else []
        tag = f"rql-pilot-{sid}"
        kept = [line for line in lines if not line.rstrip().endswith(f" {tag}")]
        if revoke:
            if kept != lines:
                atomic_write(auth, "".join(f"{line}\n" for line in kept))
            if sid in sessions:
                del sessions[sid]
                atomic_write(transport, json.dumps(config, indent=2) + "\n")
            if (key_dir / sid).exists():
                shutil.rmtree(key_dir / sid)
            return

        required = ("arm", "diff", "intro", "log", "base", "root", "cache", "binary", "binary_sha256", "binary_version")
        entry = {name: assignment[name] for name in required}
        entry["bifrost_environment"] = assignment.get("bifrost_environment", {})
        if (not Path(entry["log"]).is_absolute()
                or not re.fullmatch(r"[0-9a-f]{64}", entry["binary_sha256"])):
            raise ValueError("the RQL assignment requires an absolute log and both frozen input digests")
        Path(entry["log"]).parent.mkdir(parents=True, exist_ok=True)
        private, public = key_pair(key_dir, sid)
        
        sessions[sid] = entry
        atomic_write(transport, json.dumps(config, indent=2) + "\n")
        atomic_write(auth, "".join(f"{line}\n" for line in [*kept, authorized_entry(transport, sid, public)]))
        return private


def client_environment():
    config_path = Path(os.environ.get("RQL_PILOT_CONFIG", DEFAULT_CONFIG))
    config = tomllib.loads(config_path.read_text())
    profiles = [profile for profile in config["profiles"].values()
                if profile.get("kind") == "codex" and profile.get("codex_profile") == "review_arms_bifrost"
                and profile.get("enabled", True)]
    if len(profiles) != 1:
        raise ValueError("the pilot configuration must have exactly one enabled RQL Codex profile")
    return {name: value for name, value in profiles[0]["environment"].items() if name.startswith("RQL_")}


def known_host(target):
    parsed = urlsplit(target if target.startswith("ssh://") else f"ssh://{target}")
    host = parsed.hostname
    if not parsed.username or not host or parsed.password or parsed.path or parsed.query or parsed.fragment:
        raise ValueError("RQL_SSH_TARGET must name a user and a Podman-reachable host")
    # A port-specific rootless pasta forward can make the server reachable
    # on guest loopback. The pinned preflight proves the actual endpoint.
    port = parsed.port or 22
    label = f"[{host}]:{port}" if port != 22 else host
    public = Path(os.environ["RQL_SSH_HOST_PUBLIC_KEY"]).read_text().split()
    kind, token = public[:2]
    return f"{label} {kind} {token}\n"


PUBLISH = """
import json, os, sys, tempfile
from pathlib import Path

environment, local, credentials = json.load(sys.stdin)
assignment = Path(environment["RQL_SESSION_ASSIGNMENT_DIR"]) / (local["session_id"] + ".json")
files = [(Path(path), content) for path, content in credentials]
files.append((assignment, json.dumps(local) + "\\n"))
for path, text in files:
    if not path.is_absolute():
        raise ValueError("RQL client paths must be absolute")
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    fd, name = tempfile.mkstemp(dir=path.parent, prefix=f".{path.name}.")
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as output:
            output.write(text)
            output.flush()
            os.fsync(output.fileno())
        os.replace(name, path)
    finally:
        Path(name).unlink(missing_ok=True)
client = Path(environment["RQL_SSH_CONFIG"]).with_name("client.py")
os.execve(sys.executable, [sys.executable, "-B", str(client), "--preflight"], {**os.environ, **environment})
"""

REVOKE = """
import json, sys
from pathlib import Path

for name in json.load(sys.stdin):
    path = Path(name)
    if not path.is_absolute():
        raise ValueError("RQL client paths must be absolute")
    path.unlink(missing_ok=True)
"""


def revoke(assignment):
    sys.path.insert(0, str(HERE.parent))
    from driver import session_container_id

    sid, arm = assignment["session_id"], assignment["arm"]
    if arm != "none":
        host_assignment(assignment, revoke=True)
    container_id = session_container_id(sid, missing_ok=True)
    if container_id is None:
        return
    environment = client_environment()
    paths = [str(Path(environment["RQL_SESSION_ASSIGNMENT_DIR"]) / f"{sid}.json")]
    if arm != "none":
        paths.extend(environment[name] for name in ("RQL_SSH_KEY", "RQL_SSH_KNOWN_HOSTS"))
    try:
        subprocess.run(
            ["podman", "exec", "--interactive", container_id, "python3", "-B", "-c", REVOKE],
            input=json.dumps(paths), text=True, check=True,
        )
    except subprocess.CalledProcessError:
        # Pilot cleanup can already have accepted Destroy. If it finished
        # while this command ran, there is no container left to clean.
        if session_container_id(sid, missing_ok=True) is not None:
            raise


def publish(assignment):
    sys.path.insert(0, str(HERE.parent))
    from driver import container

    local = {key: assignment[key] for key in ("session_id", "arm")}
    sid, arm = local["session_id"], local["arm"]
    environment = {**client_environment(), "MJ_SESSION_ID": sid}
    credentials = []
    if arm != "none":
        pin = known_host(environment["RQL_SSH_TARGET"])
        key = host_assignment(assignment, revoke=False)
        credentials.extend(((environment["RQL_SSH_KEY"], key), (environment["RQL_SSH_KNOWN_HOSTS"], pin)))
    try:
        # The client allows 60 seconds for startup, 600 for readiness (over
        # three measured cold builds), and up to 60 to stop its transport.
        output = subprocess.run(
            ["podman", "exec", "--interactive", container(sid)["container"], "python3", "-B", "-c", PUBLISH],
            input=json.dumps([environment, local, credentials]), text=True, capture_output=True, timeout=730,
        )
    except subprocess.TimeoutExpired as error:
        raise RuntimeError("Bifrost readiness admission timed out before the writer prompt") from error
    if output.returncode:
        raise RuntimeError("Bifrost readiness admission failed before the writer prompt: " + output.stderr.strip())
    preflight = json.loads(output.stdout)
    if (preflight.get("session_id") != sid
            or set(preflight.get("tools", [])) != (set() if arm == "none" else TOOLS)) :
        raise RuntimeError("the session's RQL client did not confirm its expected tools")
    print(json.dumps({"session_id": sid, "tools": [] if arm == "none" else sorted(TOOLS)}))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--revoke", action="store_true")
    parser.add_argument("assignment", type=Path)
    args = parser.parse_args()
    os.umask(0o077)
    try:
        assignment = json.loads(args.assignment.read_text())
        if (not re.fullmatch(r"[0-9a-f]{32}", assignment["session_id"])
                or assignment["arm"] not in {"R-real", "none"}):
            raise ValueError("invalid pilot session assignment")
        if args.revoke:
            revoke(assignment)
        else:
            publish(assignment)
    except (OSError, ValueError, KeyError, TypeError, RuntimeError, AssertionError, subprocess.SubprocessError) as error:
        sys.exit(f"install RQL assignment: {error}")


if __name__ == "__main__":
    main()
