#!/usr/bin/env python3
"""Exercise daemon restart from a session using isolated real workers."""
import argparse
import json
import os
import re
from pathlib import Path
import shlex
import shutil
import socket
import subprocess
import time
from urllib.request import Request, urlopen

import reliability_lab

WAIT = 120


def wait_for(predicate, description):
    deadline = time.monotonic() + WAIT
    while time.monotonic() < deadline:
        result = predicate()
        if result:
            return result
        time.sleep(.1)
    raise RuntimeError(f"timed out waiting for {description}")


def ancestry(pid):
    parents = []
    while pid > 1:
        stat = Path(f"/proc/{pid}/stat").read_text()
        pid = int(stat.rsplit(")", 1)[1].split()[1])
        parents.append(pid)
    return parents


def submit_shell(root, command, command_id):
    with socket.socket(socket.AF_UNIX) as connection:
        connection.connect(str(root / "control.sock"))
        reader = connection.makefile("rb")
        def request(method, params, protocol):
            envelope = {"request_id": method, "protocol_version": protocol,
                        "request": {"method": method, "params": params}}
            connection.sendall(json.dumps(envelope).encode() + b"\n")
            result = json.loads(reader.readline())
            assert result["result"] == "ok", result
            return result
        hello = request("hello", {"controller_version": "t1718",
                        "supported": {"min": 1, "max": 4294967295}}, 1)
        request("submit", {"command_id": command_id,
                "command": {"type": "run_user_shell", "data": {"command": command}}},
                hello["protocol_version"])


# Hard-won: #1718: a session-launched replacement daemon was adopted by its worker.
def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--mj", type=Path, required=True)
    parser.add_argument("--worker", type=Path, required=True)
    parser.add_argument("--instance", required=True)
    args = parser.parse_args()
    if args.instance == "default":
        parser.error("use an isolated instance")
    lab = reliability_lab.Lab(args.mj, "daemon-ancestry", 1718)
    # Exercise systemd argument expansion with a real instance data directory.
    literal_parent = lab.runtime_root / "${HOME}" / "%h"
    literal_parent.mkdir(parents=True)
    lab.data.rename(literal_parent / "data")
    lab.data = literal_parent / "data"
    sessions, started_pids, product_units = [], set(), set()
    def capture_units():
        logs = lab.data / "logs"
        if logs.exists():
            for log in logs.iterdir():
                try:
                    product_units.update(re.findall(r'unit="?(mj-daemon-[0-9a-f]+)' , log.read_text(errors="replace")))
                except FileNotFoundError:
                    pass
    def stop_product_units():
        capture_units()
        runtime = f"/run/user/{os.getuid()}"
        bus_env = {"HOME": os.environ["HOME"], "PATH": os.environ["PATH"], "USER": os.environ["USER"],
                   "XDG_RUNTIME_DIR": runtime, "DBUS_SESSION_BUS_ADDRESS": f"unix:path={runtime}/bus"}
        for unit in product_units:
            info = subprocess.run(["systemctl", "--user", "show", unit, "--property=Description", "--value"], env=bus_env, capture_output=True, text=True)
            if info.returncode == 0 and info.stdout.strip() == f"Mjolnir daemon waiter ({args.instance})":
                subprocess.run(["systemctl", "--user", "stop", unit], env=bus_env, check=True)
                subprocess.run(["systemctl", "--user", "reset-failed", unit], env=bus_env, check=False)
                active = subprocess.run(["systemctl", "--user", "is-active", "--quiet", unit], env=bus_env)
                assert active.returncode != 0, f"test waiter unit is still active: {unit}"
    try:
        lab.prepare()
        env = dict(lab.environment(), MJ_INSTANCE=args.instance,
                   MJ_WORKER_BINARY=str(args.worker.resolve()))
        def cli(*arguments, check=True):
            result = subprocess.run([str(args.mj.resolve()), "--instance", args.instance, *arguments],
                                    env=env, capture_output=True, text=True, timeout=WAIT)
            if check:
                assert result.returncode == 0, (arguments, result.stdout, result.stderr)
            return result
        def record(session):
            endpoint = json.loads((lab.data / "api-endpoint.json").read_text())
            request = Request(f"http://{endpoint['address']}/api/v1/sessions/{session}/record",
                              headers={"Authorization": f"Bearer {endpoint['token']}"})
            with urlopen(request, timeout=WAIT) as response:
                return json.load(response)["record"]
        def daemon_pid():
            return json.loads((lab.data / "daemon.json").read_text())["pid"]
        cli("workspaces", "create", "Ancestry", "--json")
        for title in ["ancestry-a", "ancestry-b"]:
            session = json.loads(cli("new", "--workspace", "Ancestry", "--profile", "fake", "--target", "localhost", "--project-directory", str(lab.project), "--subagents", "none", "--title", title, "--json").stdout)["session_id"]
            sessions.append(session)
            wait_for(lambda: record(session)["state"] == "running", f"{title} running")
        a, b = sessions
        root_a = Path(record(a)["target"]["worker_root"])
        root_b = Path(record(b)["target"]["worker_root"])
        worker_a = int((root_a / "worker.pid").read_text())
        worker_b = int((root_b / "worker.pid").read_text())
        started_pids.update([worker_a, worker_b, daemon_pid()])
        session_env = "/usr/bin/env -i " + " ".join(
            f"{key}={shlex.quote(env[key])}" for key in
            ["HOME", "PATH", "USER", "MJ_CONFIG_DIR", "MJ_DATA_DIR", "MJ_INSTANCE", "MJ_WORKER_BINARY"])
        # An older client can still start a daemon directly under a worker.
        # The startup warning and both diagnostic surfaces must report it.
        cli("daemon", "stop")
        marker = lab.runtime_root / "legacy-daemon.pid"
        # Fill each marker under another name: the wait below only checks that
        # it exists. The session shell's PATH has no system directories, so
        # name mv by its absolute path.
        staged = marker.with_suffix(".tmp")
        publish = shlex.quote(shutil.which("mv") or "/bin/mv")
        legacy = (f"{session_env} {shlex.quote(str(args.mj.resolve()))} --instance {shlex.quote(args.instance)} "
                  f"daemon-run > {shlex.quote(str(lab.runtime_root / 'legacy-daemon.stderr'))} 2>&1 & "
                  f"printf '%s' $! > {shlex.quote(str(staged))} && "
                  f"{publish} {shlex.quote(str(staged))} {shlex.quote(str(marker))}; wait $!")
        submit_shell(root_a, legacy, "t1718-legacy-start")
        wait_for(marker.exists, "legacy daemon launch")
        legacy_pid = int(marker.read_text())
        started_pids.add(legacy_pid)
        wait_for(lambda: (lab.data / "daemon.json").exists() and daemon_pid() == legacy_pid,
                 "legacy daemon ready")
        assert worker_a in ancestry(legacy_pid)
        warning = "the daemon is a descendant of session"
        assert warning in cli("daemon", "status").stdout
        assert warning in cli("doctor", check=False).stdout
        assert any(warning in log.read_text(errors="replace") for log in (lab.data / "logs").iterdir() if log.is_file())
        cli("daemon", "restart")
        assert reliability_lab.process_is_running(worker_b)
        runtime = Path(f"/run/user/{os.getuid()}")
        manager = (runtime / "systemd/private").exists() and (Path("/var/lib/systemd/linger") / os.environ["USER"]).is_file()
        for number, background in enumerate([False, True]):
            before = daemon_pid()
            marker = lab.runtime_root / f"restart-{number}.result"
            staged = marker.with_suffix(".tmp")
            command = f"{session_env} {shlex.quote(str(args.mj.resolve()))} --instance {shlex.quote(args.instance)} daemon restart"
            if background:
                command = f"({command}) & wait $!"
            command = (f"{command}; printf '%s' $? > {shlex.quote(str(staged))} && "
                       f"{publish} {shlex.quote(str(staged))} {shlex.quote(str(marker))}")
            submit_shell(root_a, command, f"t1718-restart-{number}")
            wait_for(marker.exists, "session restart command")
            assert marker.read_text() == "0", marker.read_text()
            pid = wait_for(lambda: (p if (p := daemon_pid()) != before else None), "replacement daemon")
            started_pids.add(pid)
            capture_units()
            environ = Path(f"/proc/{pid}/environ").read_bytes().split(b"\0")
            assert f"MJ_DATA_DIR={lab.data}".encode() in environ, environ
            if manager:
                assert len(product_units) == number + 1, product_units
                assert worker_a not in ancestry(pid), (pid, worker_a, ancestry(pid))
                if number == 0:
                    # A late fallback races an already-started service. Its waiter
                    # treats store ownership as a normal exit; clients retain the owner.
                    loser = subprocess.run(
                        [str(args.mj.resolve()), "--instance", args.instance, "daemon-wait-exit",
                         "--exit-dir", str(lab.data / "daemon-exits"), "--",
                         str(args.mj.resolve()), "--instance", args.instance, "daemon-run"],
                        env=env, capture_output=True, text=True, timeout=WAIT)
                    assert loser.returncode == 0, (loser.stdout, loser.stderr)
                    assert daemon_pid() == pid
                    assert str(pid) in cli("daemon", "status").stdout
            else:
                assert worker_a in ancestry(pid), (pid, worker_a, ancestry(pid))
                assert "the daemon is a descendant of session" in cli("daemon", "status").stdout
                logs = lab.data / "logs"
                assert any("the daemon is a descendant of session" in log.read_text(errors="replace") for log in logs.iterdir() if log.is_file())
        if manager:
            session_daemon = daemon_pid()
            cli("destroy", "--session", a)
            sessions.remove(a)
            assert daemon_pid() == session_daemon
            assert reliability_lab.process_is_running(session_daemon)
            assert reliability_lab.process_is_running(worker_b)
            prompt = "ancestry regression reply"
            cli("message", "--session", b, prompt)
            wait_for(lambda: f"reliability reply: {prompt}" in cli("transcript", "--session", b, "--json").stdout, "B reply")
            cli("daemon", "restart")
            pid = wait_for(lambda: (p if (p := daemon_pid()) != session_daemon else None), "outside restart")
            started_pids.add(pid)
            assert reliability_lab.process_is_running(worker_b)
    finally:
        if "cli" in locals():
            for session in sessions:
                cli("destroy", "--session", session, check=False)
            cli("daemon", "stop", check=False)
        stop_product_units()
        lab.cleanup_owned()
        assert not lab.owned_pids(), lab.leak_report()
        assert all(not reliability_lab.process_is_running(pid) for pid in started_pids), started_pids


if __name__ == "__main__":
    main()
