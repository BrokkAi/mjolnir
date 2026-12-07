"""Serve an empty MCP catalog locally or connect an assigned writer over SSH."""

import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import sys

from protocol import mcp_preflight, serve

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
    replies = mcp_preflight(command, readiness=bool(expected_tools), startup_seconds=STARTUP_SECONDS,
                            readiness_seconds=READINESS_SECONDS, readiness_id=READINESS_ID)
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
