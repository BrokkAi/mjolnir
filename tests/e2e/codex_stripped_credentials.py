#!/usr/bin/env python3
"""Pin check: pinned Codex with a session copy that holds no refresh token.

The daemon is the only refresher of a Codex login (#1874,
`.agents/plans/daemon-only-refresher.md`): every session copy of `auth.json`
holds `"refresh_token": ""` (`core.CredentialCopyForHarness`), and live
credential sync replaces the file with each renewed access token. That is safe
only while the pinned Codex and `@brokkai/codex-acp` bridge behave as follows,
which this script checks against the real pinned binaries:

  1. A copy with `"refresh_token": ""` starts and serves a turn with no
     token-endpoint call and no write, lock file or temporary file.
  2. A missing `refresh_token` key and `null` are rejected, so the strip must
     keep the key; a pin that changes this fails here.
  3. A replaced `auth.json` is adopted without any exchange.
  4. A model 401 fails one turn, and the next turn after the file is replaced
     recovers on the same thread.
  5. The ACP bridge serves a turn on the same CODEX_HOME without a refresh or
     a write.
  6. A process that has served a turn on a login inside its refresh window
     adopts a file delivered since then on its next turn without an exchange.
  7. Inside Codex's 5-minute refresh window a stripped copy posts only the
     empty refresh token, while a control login with a real refresh token does
     reach the stub, so the stub is known to be wired. No other non-empty
     refresh token is sent before the forced renewals in 8.
  8. A forced renewal (`account/read` with `refreshToken: true`, which only
     the daemon's grant refresher sends) exchanges an unexpired login and
     saves the rotated access token, and against a token endpoint that never
     answers it returns within 55 s without changing auth.json: Codex bounds
     the exchange itself, so Mjolnir sets no deadline on it.
  9. Outside the refresh window, a 401 on a cached token makes Codex reread
     auth.json and retry with the delivered token in the same turn.

No credentials and no network: logins are synthetic (unsigned JWT-shaped
tokens), the Responses API, account discovery and token endpoint are local
stubs, and the run has only loopback reachable (as `codex_linked_login.py`).
CODEX_REFRESH_TOKEN_URL_OVERRIDE is set only here; sessions do not get it (D5).
File checks compare contents, mtime and inode at each assertion point; they
do not trace transient opens. Opt-in, like the other tests/e2e scripts:

    python3 tests/e2e/codex_stripped_credentials.py [--bundle <managed codex install>]

The bundle defaults to the managed harness cache entry for the pin; when it is
absent the script prints a skip message and exits 0.
"""

import argparse
import json
import sys
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

sys.dont_write_bytecode = True
import codex_linked_login as codex
from claude_stripped_credentials import Jsonl, terminate_children


class Stub(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def reply(self, status, body, mime="application/json"):
        self.send_response(status)
        self.send_header("Content-Type", mime)
        self.end_headers()
        self.wfile.write(body.encode())

    def do_GET(self):
        if self.path.endswith("/accounts/check"):
            # Discovery requires HTTPS metadata even with a loopback API override.
            account = {"id": "acct-synthetic", "workspace_backend_origin": "https://chatgpt.com",
                       "account_routing_override": "NO_CONSTRAINT"}
            self.reply(200, json.dumps({"accounts": [account]}))
            return
        self.reply(200, '{"items":[],"models":[]}')

    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        if self.path == "/token":
            self.server.refresh.append(json.loads(body).get("refresh_token"))
            if self.server.refresh[-1] == "rotate":
                tokens = codex.synthetic_login("rotated")["tokens"]
                self.server.rotated = tokens["access_token"]
                self.reply(200, json.dumps(tokens))
                return
            if self.server.refresh[-1] == "stall":
                self.connection.recv(1)
                return
            self.reply(400, '{"error":"invalid_grant"}')
        elif self.path.endswith("/responses"):
            auth = self.headers.get("Authorization")
            self.server.model.append(auth)
            if auth == self.server.reject:
                self.reply(401, '{"error":{"message":"invalid token"}}')
                return
            events = [
                {"type": "response.created", "response": {"id": "r1"}},
                {"type": "response.output_item.done", "item": {
                    "type": "message", "role": "assistant", "id": "m1",
                    "content": [{"type": "output_text", "text": "pong"}]}},
                {"type": "response.completed", "response": {"id": "r1", "status": "completed"}},
            ]
            self.reply(200, "".join(f"data: {json.dumps(event)}\n\n" for event in events), "text/event-stream")
        else:
            self.reply(404, "{}")


class Client(Jsonl):
    def call(self, method, **params):
        self.send({"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
        message = self.next(lambda m: m.get("id") == 1 and "method" not in m)
        assert "result" in message, message
        return message["result"]

    def turn(self, thread, expected="completed"):
        self.call("turn/start", threadId=thread, input=[{"type": "text", "text": "ping"}])
        turn = self.next(lambda m: m.get("method") == "turn/completed")["params"]["turn"]
        assert turn["status"] == expected, turn


def snapshot(path):
    assert not (path.parent / "auth.json.lock").exists()
    assert not list(path.parent.glob(".auth-*"))
    return path.read_bytes(), path.stat().st_mtime_ns, path.stat().st_ino


def install(path, name, refresh="", soon=False):
    login = codex.synthetic_login(name)
    tokens = login["tokens"]
    if refresh == "missing":
        del tokens["refresh_token"]
    else:
        tokens["refresh_token"] = refresh
    if soon:
        tokens["access_token"] = codex.jwt({"sub": "user-synthetic", "exp": int(time.time()) + 120, "jti": name})
    new = path.with_suffix(".new")
    new.write_text(json.dumps(login))
    new.chmod(0o600)
    new.replace(path)
    return "Bearer " + tokens["access_token"]


def check(launcher, root, stub):
    url = f"http://127.0.0.1:{stub.server_port}"
    stub.refresh, stub.model, stub.reject = [], [], "unused"

    def start(name, refresh="", soon=False):
        home = root / name
        home.mkdir()
        (home / "config.toml").write_text(
            f'chatgpt_base_url = "{url}"\nopenai_base_url = "{url}/v1"\n'
            'cli_auth_credentials_store = "file"\nmodel = "gpt-5.4"\n')
        path = home / "auth.json"
        bearer = install(path, name, refresh, soon)
        before = snapshot(path)
        env = dict(codex.child_env(), HOME=str(root), CODEX_HOME=str(home),
                   CODEX_PATH=str(launcher), CODEX_REFRESH_TOKEN_URL_OVERRIDE=url + "/token")
        client = Client([str(launcher), "app-server", "--stdio"], root, env)
        client.call("initialize", clientInfo={"name": "stripped-test", "version": "0"})
        client.send({"method": "initialized"})
        return client, path, bearer, before, env

    client, path, bearer, before, env = start("fresh")
    thread = client.call("thread/start", cwd=str(root))["thread"]["id"]
    client.turn(thread)
    assert stub.model == [bearer] and not stub.refresh, (stub.model, stub.refresh)
    assert snapshot(path) == before
    print("fresh stripped login served a turn without refresh, write, lock or temporary file")

    for name, value in (("missing", "missing"), ("null", None)):
        invalid = start(name, value)[0]
        account = invalid.call("account/read", refreshToken=False)
        assert account["account"] is None, account
        print(f"{name} refresh_token rejected")

    replacement = install(path, "replacement")
    before = snapshot(path)
    client.call("account/read", refreshToken=True)
    client.turn(thread)
    assert stub.model[-1] == replacement and not stub.refresh, (stub.model, stub.refresh)
    assert snapshot(path) == before
    print("forced reload adopted replacement without an exchange")

    stub.reject = replacement
    mark = len(stub.model)
    client.turn(thread, "failed")
    assert replacement in stub.model[mark:]
    print(f"401 token attempts: {stub.refresh!r}")
    recovered = install(path, "recovered")
    before = snapshot(path)
    client.turn(thread)
    assert stub.model[-1] == recovered and snapshot(path) == before
    print("401 failed one turn and the next turn recovered after file replacement")

    mark = len(stub.refresh)
    bridge = Client([str(launcher.with_name("codex-acp"))], root, env)
    bridge.call("initialize", protocolVersion=1, clientCapabilities={})
    session = bridge.call("session/new", cwd=str(root), mcpServers=[])["sessionId"]
    mark_model = len(stub.model)
    result = bridge.call("session/prompt", sessionId=session, prompt=[{"type": "text", "text": "ping"}])
    assert result["stopReason"] == "end_turn", result
    # Codex can send a turn's request more than once; every one must carry the
    # stripped login's token.
    assert stub.model[mark_model:] and set(stub.model[mark_model:]) == {recovered}, stub.model[mark_model:]
    assert session and snapshot(path) == before and len(stub.refresh) == mark
    print("ACP served a turn on the same stripped login without refresh or write")

    # The production path: a running Codex holds a login inside its refresh
    # window, and live credential sync has already replaced the file with the
    # daemon's renewal. The next turn must adopt it without any exchange.
    active, path, held, _, _ = start("delivered", "", True)
    running = active.call("thread/start", cwd=str(root))["thread"]["id"]
    active.turn(running)
    assert stub.model[-1] == held, stub.model[-1:]
    mark = len(stub.refresh)
    delivered = install(path, "delivered-renewal")
    before = snapshot(path)
    active.turn(running)
    assert stub.model[-1] == delivered and stub.refresh[mark:] == [], (stub.model[-1:], stub.refresh[mark:])
    assert snapshot(path) == before
    print("inside the refresh window a delivered replacement was adopted without an exchange")

    for name, sent in (("soon", ""), ("control", "synthetic-control")):
        mark = len(stub.refresh)
        active, path, bearer, before, _ = start(name, sent, True)
        active.turn(active.call("thread/start", cwd=str(root))["thread"]["id"])
        terminate_children()
        attempts = stub.refresh[mark:]
        assert attempts and set(attempts) == {sent}, attempts
        assert stub.model[-1] == bearer and snapshot(path) == before
        print(f"{name} refresh window sent only {sent!r} and served a turn without writing")
        if not sent:
            assert set(stub.refresh) == {""}, stub.refresh
    print("only the control sent a non-empty refresh token")

    for mode in ("rotate", "stall"):
        active, path, _, before, _ = start(mode, mode)
        mark = len(stub.refresh)
        started = time.monotonic()
        active.call("account/read", refreshToken=True)
        elapsed = time.monotonic() - started
        assert stub.refresh[mark:] == [mode], stub.refresh[mark:]
        if mode == "rotate":
            assert json.loads(path.read_text())["tokens"]["access_token"] == stub.rotated
        else:
            assert elapsed < 55 and snapshot(path) == before, elapsed
        print(f"forced renewal {mode} returned after {elapsed:.3f}s")

    # Keep the request log exclusive to this app-server.
    terminate_children()
    posts = len(stub.refresh)
    cached, cached_path, old, _, _ = start("old")
    cached_thread = cached.call("thread/start", cwd=str(root))["thread"]["id"]
    cached.turn(cached_thread)
    assert stub.model[-1] == old
    new = install(cached_path, "new")
    stub.reject = old
    mark = len(stub.model)
    cached.turn(cached_thread)
    assert stub.model[mark:] == [old, new] and len(stub.refresh) == posts, (stub.model[mark:], stub.refresh[posts:])
    print("401 on cached token retried with the delivered token in the same turn without exchange")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bundle")
    launcher, bundle = codex.pinned_codex(parser.parse_args().bundle)
    if not launcher:
        print(f"skip: no managed bundle at {bundle}")
        return
    codex.enter_private_network()
    sys.stdout.reconfigure(line_buffering=True)
    codex.NODE_BIN = codex.resolve_node()
    print(f"bundle: {bundle}")
    with tempfile.TemporaryDirectory() as tmp, ThreadingHTTPServer(("127.0.0.1", 0), Stub) as stub:
        threading.Thread(target=stub.serve_forever, daemon=True).start()
        try:
            check(launcher, Path(tmp).resolve(), stub)
        finally:
            terminate_children()
            stub.shutdown()
    print("ok")


if __name__ == "__main__":
    main()
