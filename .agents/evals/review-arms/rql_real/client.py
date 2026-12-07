"""Serve an empty MCP catalog locally or connect an assigned writer over SSH."""

import argparse
import json
import os
from pathlib import Path
import re
import selectors
import time
import subprocess
import sys

from protocol import serve

TOOLS = frozenset("query_code query_code_diagnostics flow_query analyze_diff blast_radius search_symbols get_symbol_locations get_symbol_sources get_summaries scan_usages_by_location get_declarations_by_location get_definitions_by_location get_type_by_location usage_graph get_symbol_ancestors list_function_sources".split())


# The overlay gives MCP startup this same timeout. The explicit preflight also
# needs a deadline because it runs outside Codex.
STARTUP_SECONDS = 60
# A cold index was measured at 179 seconds; allow more than three cold builds
# for the session-bound probe, including connection and scheduling time.
READINESS_SECONDS = 600
READINESS_ID = "__review_arms_preflight__"


def assigned_arm(session):
    assignment_dir = os.environ.get("RQL_SESSION_ASSIGNMENT_DIR")
    if not session or not assignment_dir:
        return None
    if not re.fullmatch(r"[0-9a-f]{32}", session):
        raise ValueError("expected a Mjolnir session ID")
    try:
        path = Path(assignment_dir) / f"{session}.json"
        assignment = json.loads(path.read_text(encoding="utf-8"))
    except FileNotFoundError:
        return None
    arm = assignment["arm"]
    if assignment["session_id"] != session or arm not in {"none", "R-real"}:
        raise ValueError("invalid RQL assignment for this session")
    return arm


def connect_args(session, key):
    return [
        "ssh", "-F", os.environ["RQL_SSH_CONFIG"],
        "-o", f'UserKnownHostsFile="{os.environ["RQL_SSH_KNOWN_HOSTS"]}"',
        "-i", key, "--", os.environ["RQL_SSH_TARGET"], session,
    ]


def preflight(command, expected_tools):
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
    process = subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE)
    selector = selectors.DefaultSelector()
    selector.register(process.stdout, selectors.EVENT_READ)
    replies = {}
    buffer = b""
    deadline = time.monotonic() + STARTUP_SECONDS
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
        if expected_tools:
            probe = {"jsonrpc": "2.0", "id": READINESS_ID, "method": "tools/call",
                     "params": {"name": "query_code", "arguments": {"match": {"kind": "function"}, "limit": 1}}}
            process.stdin.write((json.dumps(probe) + "\n").encode())
            process.stdin.flush()
            deadline = time.monotonic() + READINESS_SECONDS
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
                    if response.get("id") != READINESS_ID:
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
            process.wait(timeout=STARTUP_SECONDS)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()
        process.stdout.close()
        selector.close()
    if process.returncode:
        raise ValueError(f"MCP process exited {process.returncode}")
    tools = [tool["name"] for tool in replies[2]["tools"]]
    if (set(tools) != set(expected_tools) or replies[3] != {}
            or (not expected_tools and replies[1]["serverInfo"]["name"] != "rql_mock")):
        raise ValueError("unexpected MCP handshake")
    return tools


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--preflight", action="store_true")
    try:
        options = parser.parse_args()
        session = os.environ.get("MJ_SESSION_ID", "")
        arm = assigned_arm(session)
        has_tool = arm in {"R-real"}
        if options.preflight:
            tools = preflight([sys.executable, "-B", __file__], sorted(TOOLS) if has_tool else [])
            print(json.dumps({"session_id": session, "tools": tools}))
        elif not has_tool:
            # A launch can publish its record after Codex starts. Reconnect
            # replaces this stopped client with one that reads the record.
            serve([], close_after_list=bool(session) and arm is None)
        else:
            key = os.environ["RQL_SSH_KEY"]
            if not os.access(key, os.R_OK):
                raise ValueError("writer key has not been published")
            command = connect_args(session, key)
            os.execvp(command[0], command)
    except (OSError, ValueError, TypeError, KeyError, subprocess.TimeoutExpired) as error:
        sys.exit(f"rql client: {error}")


if __name__ == "__main__":
    main()
