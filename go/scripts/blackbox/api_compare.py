#!/usr/bin/env python3
"""Black-box comparison of two mj builds' daemon HTTP API.

Each build's daemon runs in its own fresh scratch instance (see cli_run.py),
one after the other. The routes come from mj-server/src (routes.py). Every
route is called with the same requests: with and without the bearer token,
with a wrong token, with a method the route does not take, and for the
routes that take a body with an empty one, an empty object, an unknown
member, malformed JSON and a non-JSON content type. Path parameters name
things that do not exist, so on an empty store nothing but the store's own
small records (a workspace, a setting) can change. The script compares
status, the headers a client acts on, and the body after normalising what
cannot be equal.

    api_compare.py --rust MJ --go MJ --routes routes.json --out DIR [--daemon-of rust|go --client-note ...]
"""
from __future__ import annotations

import argparse
import difflib
import http.client
import json
import pathlib
import re
import shutil
import socket
import sys
import time

sys.path.insert(0, str(pathlib.Path(__file__).parent))
import cli_run  # noqa: E402
from cli_run import Build, normalise  # noqa: E402

HEADERS = ["content-type", "cache-control", "www-authenticate", "allow", "vary", "location", "set-cookie",
           "access-control-allow-origin", "access-control-allow-methods", "access-control-allow-headers",
           "access-control-allow-credentials", "access-control-expose-headers", "access-control-max-age",
           "mj-api-version", "x-content-type-options", "x-frame-options", "content-security-policy",
           "referrer-policy", "content-encoding", "transfer-encoding", "connection", "etag", "content-disposition",
           "retry-after", "x-accel-buffering", "pragma", "expires", "accept-ranges"]
STREAMS = {"/events", "/viewer/events", "/wiki/sync/watch", "/runtime/changes", "/login-terminal"}
SESSION = "0123456789abcdef0123456789abcdef"


def fill(path: str) -> str:
    def one(match):
        name = match.group(1)
        if name in ("session_id", "id", "workspace_id", "draft_id", "child_id", "wiki_id", "client_id", "terminal_id"):
            return SESSION
        if name == "*path":
            return "nosuch/asset.js"
        return "nosuch"
    return re.sub(r"\{([^}]+)\}", one, path)


def request(address: tuple[str, int], method: str, path: str, *, token: str | None, body: bytes | None = None,
            content_type: str | None = None, extra: dict | None = None, stream: bool = False) -> dict:
    headers = {"Host": f"{address[0]}:{address[1]}", "Accept": "*/*", "User-Agent": "bbx"}
    if token is not None:
        headers["Authorization"] = f"Bearer {token}"
    if body is not None:
        headers["Content-Length"] = str(len(body))
    if content_type:
        headers["Content-Type"] = content_type
    if extra:
        headers.update(extra)
    connection = http.client.HTTPConnection(*address, timeout=3 if stream else 30)
    try:
        connection.request(method, path, body=body, headers=headers)
        response = connection.getresponse()
        try:
            data = response.read(4096) if stream else response.read()
        except (socket.timeout, TimeoutError):
            data = b"<stream timed out>"
        got = {k.lower(): v for k, v in response.getheaders()}
        return {"status": response.status, "headers": {k: got[k] for k in HEADERS if k in got},
                "other_headers": sorted(k for k in got if k not in HEADERS and k not in ("date", "content-length")),
                "content_length": got.get("content-length"), "body": data.decode("utf-8", "replace")}
    except (socket.timeout, TimeoutError):
        return {"status": "TIMEOUT", "headers": {}, "other_headers": [], "content_length": None, "body": ""}
    except (OSError, http.client.HTTPException) as error:
        return {"status": f"ERROR {type(error).__name__}", "headers": {}, "other_headers": [], "content_length": None, "body": ""}
    finally:
        connection.close()


def cases(routes: list[dict]) -> list[dict]:
    listed = []

    def add(label, method, path, **kw):
        listed.append({"label": label, "method": method, "path": path, **kw})

    for prefix in ("/api/v1",):
        for route in routes:
            if route["file"] == "server/routes.rs":
                continue
            path = prefix + fill(route["path"])
            stream = route["path"] in STREAMS
            methods = [m.upper() for m in route["methods"]]
            for method in methods:
                tag = f"{method} {route['path']}"
                if method in ("GET", "DELETE"):
                    add(f"{tag}", method, path, token="good", stream=stream)
                    add(f"{tag} [no token]", method, path, token=None)
                    add(f"{tag} [bad token]", method, path, token="bad")
                    if method == "GET" and not stream:
                        add(f"{tag} [query]", method, path + "?limit=zzz&after_seq=-1&zzz=1", token="good")
                else:
                    add(f"{tag} [empty object]", method, path, token="good", body=b"{}", content_type="application/json", stream=stream)
                    add(f"{tag} [no body]", method, path, token="good", stream=stream)
                    add(f"{tag} [unknown member]", method, path, token="good", body=b'{"zzz_unknown":1}', content_type="application/json", stream=stream)
                    add(f"{tag} [malformed]", method, path, token="good", body=b"{not json", content_type="application/json")
                    add(f"{tag} [array]", method, path, token="good", body=b"[]", content_type="application/json", stream=stream)
                    add(f"{tag} [text/plain]", method, path, token="good", body=b"{}", content_type="text/plain", stream=stream)
                    add(f"{tag} [no token]", method, path, token=None, body=b"{}", content_type="application/json")
            wrong = next(m for m in ("PUT", "PATCH", "GET", "POST") if m not in methods)
            add(f"{wrong} {route['path']} [wrong method]", wrong, path, token="good", body=b"{}" if wrong != "GET" else None,
                content_type="application/json" if wrong != "GET" else None)
    api = "/api/v1"
    add("unknown route", "GET", api + "/nosuch/route", token="good")
    add("unknown route [no token]", "GET", api + "/nosuch/route", token=None)
    add("api root", "GET", api, token="good")
    add("api root slash", "GET", api + "/", token="good")
    add("trailing slash", "GET", api + "/sessions/", token="good")
    add("double slash", "GET", api + "//sessions", token="good")
    add("server root", "GET", "/", token="good")
    add("server root [no token]", "GET", "/", token=None)
    add("HEAD sessions", "HEAD", api + "/sessions", token="good")
    add("OPTIONS sessions", "OPTIONS", api + "/sessions", token="good")
    add("OPTIONS preflight", "OPTIONS", api + "/sessions", token=None,
        extra={"Origin": "https://example.invalid", "Access-Control-Request-Method": "POST", "Access-Control-Request-Headers": "authorization,content-type"})
    add("GET with origin", "GET", api + "/sessions", token="good", extra={"Origin": "https://example.invalid"})
    add("basic auth", "GET", api + "/sessions", token=None, extra={"Authorization": "Basic Zm9vOmJhcg=="})
    add("bearer lower case", "GET", api + "/sessions", token=None, extra={"Authorization": "bearer GOODTOKEN"})
    add("token in query", "GET", api + "/sessions?token=GOODTOKEN", token=None)
    add("api version header", "GET", api + "/sessions", token="good", extra={"mj-api-version": "999"})
    add("accept json", "GET", api + "/sessions", token="good", extra={"Accept": "application/json"})
    add("accept html", "GET", api + "/sessions", token="good", extra={"Accept": "text/html"})
    add("huge id", "GET", api + "/sessions/" + "a" * 5000, token="good")
    add("odd id", "GET", api + "/sessions/..%2F..%2Fetc", token="good")
    add("unicode id", "GET", api + "/sessions/%C3%A9%00", token="good")
    # A few real writes on the empty store, then reads of what they wrote.
    add("create workspace", "POST", api + "/workspaces", token="good", body=b'{"name":"alpha"}', content_type="application/json")
    add("create workspace again", "POST", api + "/workspaces", token="good", body=b'{"name":"alpha"}', content_type="application/json")
    add("create workspace empty name", "POST", api + "/workspaces", token="good", body=b'{"name":""}', content_type="application/json")
    add("create workspace wrong type", "POST", api + "/workspaces", token="good", body=b'{"name":3}', content_type="application/json")
    add("create workspace null", "POST", api + "/workspaces", token="good", body=b'{"name":null}', content_type="application/json")
    add("create workspace duplicate key", "POST", api + "/workspaces", token="good", body=b'{"name":"b","name":"c"}', content_type="application/json")
    add("create workspace trailing", "POST", api + "/workspaces", token="good", body=b'{"name":"d"} x', content_type="application/json")
    add("create workspace charset", "POST", api + "/workspaces", token="good", body=b'{"name":"e"}', content_type="application/json; charset=utf-8")
    add("create workspace no content type", "POST", api + "/workspaces", token="good", body=b'{"name":"f"}')
    add("list workspaces after", "GET", api + "/workspaces", token="good")
    add("list sessions after", "GET", api + "/sessions", token="good")
    add("snapshot after", "GET", api + "/snapshot", token="good")
    add("options after", "GET", api + "/options", token="good")
    add("settings after", "GET", api + "/settings", token="good")
    add("create session empty", "POST", api + "/sessions", token="good", body=b'{}', content_type="application/json")
    add("create session unknown profile", "POST", api + "/sessions", token="good",
        body=b'{"profile_id":"nosuch","target_id":"localhost","workspace":"alpha","project_directory":"/nonexistent"}', content_type="application/json")
    add("prompt unknown session", "POST", api + f"/sessions/{SESSION}/prompt", token="good", body=b'{"text":"hi"}', content_type="application/json")
    add("prompt bad id", "POST", api + "/sessions/bad id/prompt".replace(" ", "%20"), token="good", body=b'{"text":"hi"}', content_type="application/json")
    add("respond bad action", "POST", api + f"/sessions/{SESSION}/elicitations/e1", token="good", body=b'{"action":"zzz"}', content_type="application/json")
    add("respond missing action", "POST", api + f"/sessions/{SESSION}/elicitations/e1", token="good", body=b'{}', content_type="application/json")
    add("action unknown", "POST", api + "/actions", token="good", body=b'{"action":"zzz"}', content_type="application/json")
    add("large body", "POST", api + "/workspaces", token="good", body=b'{"name":"' + b"x" * 3_000_000 + b'"}', content_type="application/json")
    return listed


def run_build(build: Build, mj: str, listed: list[dict]) -> list[dict]:
    build.run("sessions", ["sessions"])
    build.wait_viewer()
    info = build.run("api-info", ["api-info", "--json"])
    token = build.run("api-token", ["api-token"])["stdout"].strip()
    try:
        base = json.loads(info["stdout"])
        url = base.get("base_url") or base.get("url") or ""
    except ValueError:
        url = re.search(r"http://\S+", info["stdout"]).group(0)
    host, port = re.match(r"http://([^:/]+):(\d+)", url).groups()
    address = (host, int(port))
    build.api_address, build.api_token = address, token
    results = []
    for case in listed:
        kwargs = {k: case[k] for k in ("body", "content_type", "extra", "stream") if k in case}
        bearer = {"good": token, "bad": "0" * 64, None: None}[case.get("token")]
        path = case["path"].replace("GOODTOKEN", token)
        extra = kwargs.get("extra")
        if extra:
            kwargs["extra"] = {k: v.replace("GOODTOKEN", token) for k, v in extra.items()}
        results.append(request(address, case["method"], path, token=bearer, **kwargs))
    return results


def canonical(text: str) -> str:
    try:
        return json.dumps(json.loads(text), sort_keys=True)
    except ValueError:
        return text


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--rust", required=True)
    ap.add_argument("--go", required=True)
    ap.add_argument("--routes", required=True)
    ap.add_argument("--out", required=True)
    args = ap.parse_args()
    out = pathlib.Path(args.out)
    if out.exists():
        shutil.rmtree(out)
    out.mkdir(parents=True)
    routes = json.loads(pathlib.Path(args.routes).read_text())["routes"]
    listed = cases(routes)
    answers = {}
    builds = {}
    for name, mj in (("rust", args.rust), ("go", args.go)):
        build = Build(name, mj, out / name)
        builds[name] = build
        try:
            answers[name] = run_build(build, mj, listed)
        finally:
            build.stop_daemon()
            for line in build.leftovers():
                print(f"!! {name}: LEFTOVER {line}")
        (out / f"{name}.json").write_text(json.dumps(answers[name], indent=1))
        print(f"{name}: {len(answers[name])} requests", flush=True)
    binaries = [args.rust, args.go]
    lines, counts = [], {"same": 0, "status": 0, "headers": 0, "body": 0, "key order": 0}
    by_kind: dict[str, list[str]] = {}
    for case, a, b in zip(listed, answers["rust"], answers["go"]):
        na = {"status": a["status"], "headers": a["headers"], "other": a["other_headers"],
              "body": normalise(a["body"], builds["rust"], binaries).replace(builds["rust"].api_token, "<TOKEN>")}
        nb = {"status": b["status"], "headers": b["headers"], "other": b["other_headers"],
              "body": normalise(b["body"], builds["go"], binaries).replace(builds["go"].api_token, "<TOKEN>")}
        if len(a["body"]) == len(b["body"]) or case["method"] == "HEAD":
            # The length header, where the bodies themselves are as long.
            na["headers"] = {**na["headers"], "content-length": a["content_length"]}
            nb["headers"] = {**nb["headers"], "content-length": b["content_length"]}
        if na == nb:
            counts["same"] += 1
            continue
        kinds = []
        if na["status"] != nb["status"]:
            kinds.append("status")
        if na["headers"] != nb["headers"] or na["other"] != nb["other"]:
            kinds.append("headers")
        if na["body"] != nb["body"]:
            kinds.append("key order" if canonical(na["body"]) == canonical(nb["body"]) else "body")
        for kind in kinds:
            counts[kind] += 1
        by_kind.setdefault("+".join(kinds), []).append(case["label"])
        lines.append("=" * 100)
        lines.append(f"{case['label']}: {case['method']} {case['path'][:200]}  [{'+'.join(kinds)}]")
        if na["status"] != nb["status"]:
            lines.append(f"  status: rust {na['status']}  go {nb['status']}")
        for key in sorted(set(na["headers"]) | set(nb["headers"])):
            if na["headers"].get(key) != nb["headers"].get(key):
                lines.append(f"  header {key}: rust {na['headers'].get(key)!r}  go {nb['headers'].get(key)!r}")
        if na["other"] != nb["other"]:
            lines.append(f"  other headers: rust {na['other']}  go {nb['other']}")
        if na["body"] != nb["body"]:
            lines += ["  " + l for l in difflib.unified_diff(na["body"][:4000].splitlines(), nb["body"][:4000].splitlines(), "rust", "go", lineterm="", n=1)][:40]
    (out / "differences.txt").write_text("\n".join(lines) + "\n")
    print(f"requests: {len(listed)}  {counts}")
    for kind, labels in sorted(by_kind.items(), key=lambda kv: -len(kv[1])):
        print(f"  {len(labels):5d} {kind}: e.g. {labels[:3]}")
    sys.exit(1 if len(listed) != counts["same"] else 0)


if __name__ == "__main__":
    main()
