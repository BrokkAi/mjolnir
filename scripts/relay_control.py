"""Read relay state through a worker's existing control socket or offline inspector."""
import json
import os
import socket
import subprocess
import sys
import threading
import uuid
from pathlib import Path

_FCHDIR_LOCK = threading.Lock()


def _connect_unix(socket_path):
    path = Path(socket_path)
    connection = socket.socket(socket.AF_UNIX)
    try:
        connection.settimeout(30)
        if len(os.fsencode(path)) < 100:
            connection.connect(str(path))
        else:
            parent = os.open(str(path.parent), os.O_RDONLY | os.O_DIRECTORY)
            try:
                proc_dir = f"/proc/self/fd/{parent}"
                if sys.platform == "linux" and os.path.exists(proc_dir):
                    connection.connect(f"{proc_dir}/{path.name}")
                else:
                    with _FCHDIR_LOCK:
                        cwd = os.open(".", os.O_RDONLY)
                        try:
                            os.fchdir(parent)
                            connection.connect(path.name)
                        finally:
                            os.fchdir(cwd)
                            os.close(cwd)
            finally:
                os.close(parent)
        return connection
    except Exception:
        connection.close()
        raise


def live_relay(root, mode="export-events"):
    with _connect_unix(Path(root) / "control.sock") as connection:
        with connection.makefile("rb") as reader:
            protocol = 1

            def request(method, params=None):
                body = {"method": method}
                if params is not None:
                    body["params"] = params
                connection.sendall(json.dumps({"request_id": uuid.uuid4().hex,
                    "protocol_version": protocol, "request": body}).encode() + b"\n")
                line = reader.readline()
                if not line:
                    raise RuntimeError("worker closed control socket")
                return json.loads(line)

            hello = request("hello", {"controller_version": "relay-inspection",
                                     "supported": {"min": 1, "max": 4294967295}})
            if hello["result"] != "ok":
                raise RuntimeError(f"worker hello failed: {hello}")
            protocol = hello["protocol_version"]
            if mode == "summary":
                response = request("status")
                if response["result"] != "ok":
                    raise RuntimeError(f"worker status failed: {response}")
                return {"present": True, **response["payload"]["data"]}
            ordinal, digest = 0, "0" * 64
            events = []
            target = None
            while True:
                response = request("attach", {"after_ordinal": ordinal, "after_digest": digest})
                if response["result"] != "ok":
                    error = response["error"]
                    detail = error.get("detail") or {}
                    if error.get("code") == "desynchronized" and detail.get("kind") == "desynchronized":
                        next_ordinal, next_digest = detail["earliest_available"], detail["earliest_digest"]
                        if next_ordinal > ordinal:
                            ordinal, digest = next_ordinal, next_digest
                            continue
                    raise RuntimeError(f"worker attach failed: {response}")
                page = response["payload"]["data"]
                events.extend(page["events"])
                next_ordinal, next_digest = page["through_ordinal"], page["through_digest"]
                state = page["state"]
                if target is None:
                    target = state["latest_ordinal"]
                if next_ordinal >= target:
                    return {"present": True, "events": events, "state": state}
                if next_ordinal <= ordinal:
                    raise RuntimeError("worker attach did not advance")
                ordinal, digest = next_ordinal, next_digest


def inspect_relay(root, worker, mode="export-events"):
    try:
        return live_relay(root, mode)
    except (FileNotFoundError, ConnectionRefusedError):
        result = subprocess.run([str(worker), "worker", "inspect-root", "--root", str(root),
                                 "--mode", mode], capture_output=True, text=True, check=True)
        return json.loads(result.stdout)


if __name__ == "__main__":
    print(json.dumps(live_relay(sys.argv[1], sys.argv[2] if len(sys.argv) > 2 else "export-events")))
