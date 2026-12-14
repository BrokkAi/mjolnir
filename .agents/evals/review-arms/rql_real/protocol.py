"""Newline-delimited MCP framing shared by the local and SSH endpoints."""

import json
import os
import selectors
import subprocess
import time
import sys


PROTOCOLS = ("2025-11-25", "2025-06-18", "2025-03-26")


def encode(value):
    return json.dumps(value, separators=(",", ":"), ensure_ascii=True, allow_nan=False)


def serve(tools, call=None, *, close_after_list=False):
    for line in sys.stdin:
        try:
            request = json.loads(line, parse_constant=invalid_constant)
        except ValueError:
            reply(None, error={"code": -32700, "message": "Parse error"})
            continue
        if not isinstance(request, dict) or request.get("jsonrpc") != "2.0":
            reply(None, error={"code": -32600, "message": "Invalid request"})
            continue
        if "id" not in request:
            continue
        request_id, method = request["id"], request.get("method")
        if request_id is not None and type(request_id) not in {str, int}:
            reply(None, error={"code": -32600, "message": "Invalid request ID"})
            continue
        params = request.get("params", {})
        if method == "initialize" and isinstance(params, dict):
            version = params.get("protocolVersion")
            reply(request_id, {
                "protocolVersion": version if version in PROTOCOLS else PROTOCOLS[0],
                "capabilities": {"tools": {}},
                "serverInfo": {"name": "rql_mock", "version": "1"},
            })
        elif method == "tools/list":
            reply(request_id, {"tools": tools() if callable(tools) else tools})
            if close_after_list:
                return
        elif method == "tools/call" and call is not None:
            reply(request_id, call(params if isinstance(params, dict) else {}))
        elif method == "ping":
            reply(request_id, {})
        else:
            reply(request_id, error={"code": -32601, "message": "Method not found"})


def invalid_constant(token):
    raise ValueError(f"invalid JSON constant: {token}")


def reply(request_id, result=None, *, error=None):
    callback = None
    if isinstance(result, dict):
        callback = result.pop("_after_write", None)
    response = {"jsonrpc": "2.0", "id": request_id}
    if error is None:
        response["result"] = result
    else:
        response["error"] = error
    try:
        sys.stdout.write(encode(response) + "\n")
        sys.stdout.flush()
    except (OSError, BrokenPipeError):
        if callback:
            callback(False)
        raise
    if callback:
        callback(True)


def mcp_preflight(command=None, *, process=None, env=None, readiness=False, startup_seconds=60, readiness_seconds=600,
                  readiness_id="__review_arms_preflight__"):
    """Read the MCP handshake and optional readiness response before closing stdin."""
    messages = [
        {"id": 1, "method": "initialize", "params": {
            "protocolVersion": "2025-06-18", "capabilities": {},
            "clientInfo": {"name": "rql-preflight", "version": "1"},
        }},
        {"method": "notifications/initialized"},
        {"id": 3, "method": "ping"},
        {"id": 2, "method": "tools/list"},
    ]
    request = "".join(json.dumps({"jsonrpc": "2.0", **message}) + "\n" for message in messages)
    if process is None:
        process = subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=env)
    selector = selectors.DefaultSelector()
    selector.register(process.stdout, selectors.EVENT_READ)
    replies = {}
    buffer = b""
    deadline = time.monotonic() + startup_seconds
    try:
        process.stdin.write(request.encode())
        process.stdin.flush()
        while not {1, 2, 3} <= replies.keys():
            remaining = deadline - time.monotonic()
            if remaining <= 0 or not selector.select(remaining):
                raise ValueError("MCP preflight timed out")
            chunk = os.read(process.stdout.fileno(), 65536)
            if not chunk:
                raise ValueError("MCP process exited during preflight")
            buffer += chunk
            while b"\n" in buffer:
                line, buffer = buffer.split(b"\n", 1)
                response = json.loads(line)
                if "id" in response:
                    replies[response["id"]] = response["result"]
        if readiness:
            probe = {"jsonrpc": "2.0", "id": readiness_id, "method": "tools/call",
                     "params": {"name": "query_code", "arguments": {"match": {"kind": "callable"}, "limit": 1}}}
            process.stdin.write((json.dumps(probe) + "\n").encode())
            process.stdin.flush()
            deadline = time.monotonic() + readiness_seconds
            while True:
                remaining = deadline - time.monotonic()
                if remaining <= 0 or not selector.select(remaining):
                    raise ValueError("Bifrost readiness probe timed out before writer admission")
                chunk = os.read(process.stdout.fileno(), 65536)
                if not chunk:
                    raise ValueError("Bifrost connection closed during readiness probe")
                buffer += chunk
                found = False
                while b"\n" in buffer:
                    line, buffer = buffer.split(b"\n", 1)
                    response = json.loads(line)
                    if response.get("id") != readiness_id:
                        continue
                    result = response.get("result", {})
                    reasons = result.get("_meta", {}).get("io.bifrost/incomplete", {}).get("completion", {}).get("reasons", [])
                    if "workspace_not_ready" in reasons:
                        time.sleep(min(1, max(0, deadline - time.monotonic())))
                        process.stdin.write((json.dumps(probe) + "\n").encode())
                        process.stdin.flush()
                    elif response.get("error") or result.get("isError"):
                        raise ValueError("Bifrost readiness probe failed: " + json.dumps(response))
                    else:
                        found = True
                if found:
                    break
    finally:
        process.stdin.close()
        try:
            process.wait(timeout=startup_seconds)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()
        process.stdout.close()
        selector.close()
    if process.returncode:
        raise ValueError(f"MCP process exited {process.returncode}")
    return replies
