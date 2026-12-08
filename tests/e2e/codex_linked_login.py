#!/usr/bin/env python3
"""Pin check: pinned Codex against a symlinked, shared `auth.json`.

Mjolnir links a local Codex session's `auth.json` to the profile's own file
(`link_shared_login`, `HarnessKind::shares_local_login`). That is safe only
while the pinned Codex behaves in three ways, which this script verifies
against the real pinned binary so a pin bump that changes one fails here
(`.agents/docs/login-model/codex-auth-behaviour.md` has the source references):

  1. A refresh replaces the file it resolved the link to: the staged
     `auth.json` is still a symlink afterwards, the new tokens are in the
     profile's file, and no `.auth-*` temporary file is left behind.
  2. A forced refresh rereads the file first: a process whose cached login was
     rotated by another process adopts the new tokens and sends nothing to the
     token endpoint.
  3. Refreshes that start together on one linked file both reach the token
     endpoint, because no lock covers the exchange. This is reported as an
     observation, not asserted either way beyond the file ending up with the
     winner's tokens and the link surviving.

Also checked: Codex's commit lock `auth.json.lock` lives next to the resolved
target (so every linked session and the daemon's probe share it), and the profile
file never changes while another process holds it; once released, a forced refresh commits.
The timing of Codex's own wait on that lock is reported as an observation only.

No credentials and no network: logins are synthetic (unsigned JWT-shaped
tokens), the token endpoint is a local stub reached through
CODEX_REFRESH_TOKEN_URL_OVERRIDE, and the whole run happens with only loopback
reachable (a private network namespace from `unshare -rn` on Linux, a
`sandbox-exec` profile on macOS). Refreshes are forced the way the daemon's
quota probe forces them: `codex app-server --stdio`, `account/read` with
`refreshToken: true`. Opt-in, like the other tests/e2e scripts:

    python3 tests/e2e/codex_linked_login.py [--bundle <managed codex install>]

The bundle defaults to the managed harness cache entry for the pin in
mj-core/src/harness_runtime.rs; any mj session or doctor run with the Codex
harness installs it. When that default is absent the script prints a skip
message and exits 0; an explicit --bundle that is unusable is an error. It refuses a bundle whose package versions differ from
mj-harness-install/assets/harnesses/codex/package.json.
"""

import argparse
import base64
import fcntl
import json
import os
from pathlib import Path
import queue
import re
import shutil
import signal
import socket
import struct
import subprocess
import sys
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

REPO = Path(__file__).resolve().parents[2]
NETNS_MARKER = "CODEX_LINKED_LOGIN_NETNS"

# Everything but loopback is refused (see claude_stripped_credentials.py).
MACOS_LOOPBACK_ONLY = """(version 1)
(allow default)
(deny network-outbound)
(allow network-outbound (remote ip "localhost:*"))
(allow network-outbound (remote unix-socket))
"""


def enter_private_network():
    """Re-execute where only loopback is reachable."""
    if os.environ.get(NETNS_MARKER) != "1":
        os.environ[NETNS_MARKER] = "1"
        if sys.platform == "linux" and shutil.which("unshare"):
            os.execvp("unshare", ["unshare", "-rn", sys.executable, *sys.argv])
        if sys.platform == "darwin":
            os.execv("/usr/bin/sandbox-exec", ["sandbox-exec", "-p", MACOS_LOOPBACK_ONLY, sys.executable, *sys.argv])
        sys.exit("this test needs Linux with unshare(1) or macOS with sandbox-exec for network isolation")
    if sys.platform == "linux":
        sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        flags = struct.unpack("16sH14x", fcntl.ioctl(sock, 0x8913, struct.pack("16sH14x", b"lo", 0)))[1]
        fcntl.ioctl(sock, 0x8914, struct.pack("16sH14x", b"lo", flags | 1))
    for address in (("192.0.2.1", 9), ("1.1.1.1", 443)):
        probe = socket.socket()
        probe.settimeout(2)
        try:
            probe.connect(address)
            sys.exit(f"network is not isolated: reached {address[0]}:{address[1]}")
        except OSError:
            pass


def pinned_codex(explicit):
    """The pinned `codex` launcher, or None when the managed bundle is not installed."""
    expected = json.loads((REPO / "mj-harness-install/assets/harnesses/codex/package.json").read_text())["dependencies"]
    if explicit:
        root = Path(explicit).resolve()
    else:
        install_id = re.search(r'"(brokkai-codex-acp-[\d.]+_codex-[\d.]+_pkg\d+)"',
                               (REPO / "mj-core/src/harness_runtime.rs").read_text()).group(1)
        cache = Path(os.environ.get("XDG_CACHE_HOME") or Path.home() / ".cache")
        root = cache / "mjolnir/harnesses/codex" / install_id
    modules = root / "node_modules"
    launcher = modules / ".bin/codex"
    if not launcher.exists():
        if explicit:
            sys.exit(f"error: --bundle {root} is not a usable Codex install: no {launcher.relative_to(root)}")
        return None, root
    for name, version in expected.items():
        manifest = modules / name / "package.json"
        if not manifest.exists():
            sys.exit(f"error: {root} is incomplete: {manifest.relative_to(root)} is missing")
        have = json.loads(manifest.read_text())["version"]
        assert have == version, f"{name} is {have} in {root}, pinned {version}"
    return launcher, root


def b64(data):
    return base64.urlsafe_b64encode(json.dumps(data).encode()).rstrip(b"=").decode()


def jwt(claims):
    """Unsigned, JWT-shaped; Codex parses claims and never verifies the signature."""
    return f"{b64({'alg': 'none', 'typ': 'JWT'})}.{b64(claims)}.sig"


def synthetic_login(generation):
    """A ChatGPT login whose tokens carry `generation`, valid for an hour so only a forced refresh runs."""
    now = int(time.time())
    auth = {"chatgpt_account_id": "acct-synthetic", "chatgpt_user_id": "user-synthetic", "chatgpt_plan_type": "plus"}
    return {
        "auth_mode": "chatgpt",
        "OPENAI_API_KEY": None,
        "tokens": {
            "id_token": jwt({"email": "synthetic@example.invalid", "exp": now + 3600,
                             "https://api.openai.com/auth": auth}),
            "access_token": jwt({"sub": "user-synthetic", "exp": now + 3600, "jti": f"access-{generation}"}),
            "refresh_token": f"refresh-{generation}",
            "account_id": "acct-synthetic",
        },
        "last_refresh": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(now - 60)),
    }


class TokenEndpoint:
    """Stub OAuth endpoint and record authenticated backend requests."""

    def __init__(self, current, delay=0.0):
        self.lock = threading.Lock()
        self.requests = []  # (refresh token sent, verdict)
        self.answered = 0  # token requests whose reply has been written
        self.backend_requests = []
        self.current = current
        self.rotations = 0
        self.delay = delay
        endpoint = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *_):
                pass

            def do_GET(self):
                with endpoint.lock:
                    endpoint.backend_requests.append((self.path, self.headers.get("Authorization")))
                self.reply(200, {"items": []})

            def do_POST(self):
                length = int(self.headers.get("content-length") or 0)
                body = json.loads(self.rfile.read(length) or b"{}")
                sent = body.get("refresh_token")
                with endpoint.lock:
                    accepted = sent == endpoint.current
                    if accepted:
                        endpoint.rotations += 1
                        endpoint.current = f"refresh-rotated-{endpoint.rotations}"
                        reply = {"access_token": jwt({"sub": "user-synthetic", "exp": int(time.time()) + 3600,
                                                      "jti": f"access-rotated-{endpoint.rotations}"}),
                                 "refresh_token": endpoint.current}
                    endpoint.requests.append((sent, "accepted" if accepted else "reused"))
                time.sleep(endpoint.delay)
                if accepted:
                    self.reply(200, reply)
                else:
                    self.reply(401, {"error": {"code": "refresh_token_reused", "message": "synthetic reuse"}})
                with endpoint.lock:
                    endpoint.answered += 1

            def reply(self, status, obj):
                data = json.dumps(obj).encode()
                self.send_response(status)
                self.send_header("content-type", "application/json")
                self.send_header("content-length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

        self.httpd = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=self.httpd.serve_forever, daemon=True).start()

    @property
    def url(self):
        return f"http://127.0.0.1:{self.httpd.server_address[1]}/oauth/token"

    def count(self):
        with self.lock:
            return len(self.requests)

    def answered_count(self):
        with self.lock:
            return self.answered

    def close(self):
        self.httpd.shutdown()
        self.httpd.server_close()


CHILDREN = []


def terminate_children():
    """Kill and reap every started process group; callers delete files only afterwards."""
    while CHILDREN:
        child = CHILDREN.pop()
        try:
            os.killpg(child.process.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        child.process.wait()


class AppServer:
    """`codex app-server --stdio` on its own CODEX_HOME, speaking JSON-RPC lines."""

    def __init__(self, launcher, codex_home, scratch, endpoint):
        env = {k: v for k, v in os.environ.items() if not k.startswith(("CODEX", "OPENAI", "MJ_"))}
        env.update({"HOME": str(scratch), "CODEX_HOME": str(codex_home),
                    "CODEX_REFRESH_TOKEN_URL_OVERRIDE": endpoint.url})
        self.process = subprocess.Popen([str(launcher), "app-server", "--stdio"], cwd=scratch, env=env,
                                        stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                        text=True, start_new_session=True)
        CHILDREN.append(self)
        self.lines = queue.Queue()
        self.stderr = []
        self.ids = 0
        threading.Thread(target=self.read_stdout, daemon=True).start()
        threading.Thread(target=lambda: self.stderr.extend(self.process.stderr), daemon=True).start()
        self.request("initialize", {"clientInfo": {"name": "codex-linked-login-test", "version": "0"}})
        self.send({"method": "initialized"})

    def read_stdout(self):
        for line in self.process.stdout:
            if line.lstrip().startswith("{"):
                self.lines.put(json.loads(line))

    def send(self, message):
        self.process.stdin.write(json.dumps(message) + "\n")
        self.process.stdin.flush()

    def start(self, method, params):
        self.ids += 1
        self.send({"id": self.ids, "method": method, "params": params})
        return self.ids

    def wait(self, request_id, timeout=60):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            try:
                message = self.lines.get(timeout=1)
            except queue.Empty:
                assert self.process.poll() is None, f"app-server exited: {''.join(self.stderr)[-800:]}"
                continue
            if message.get("id") == request_id and "method" not in message:
                return message
        raise AssertionError(f"no reply to request {request_id}; stderr: {''.join(self.stderr)[-800:]}")

    def request(self, method, params, timeout=60):
        return self.wait(self.start(method, params), timeout)

    def force_refresh(self):
        """Force a refresh and wait for workspace discovery against the local stub."""
        return self.wait(self.start("account/read", {"refreshToken": True}))


class Lab:
    """A scratch tree: one profile home with a login, any number of staged homes linked to it."""

    def __init__(self, delay=0.0):
        self.root = Path(tempfile.mkdtemp(prefix="codex-linked-login-"))
        self.profile = self.root / "profile"
        self.profile.mkdir()
        self.login = self.profile / "auth.json"
        self.login.write_text(json.dumps(synthetic_login("0"), indent=2))
        self.login.chmod(0o600)
        self.endpoint = TokenEndpoint("refresh-0", delay)

    def staged_home(self, name):
        home = self.root / name
        home.mkdir()
        os.symlink(self.login, home / "auth.json")  # absolute, like link_shared_login
        # A distinct path identifies requests from each process.
        (home / "config.toml").write_text(f'chatgpt_base_url = "http://127.0.0.1:{self.endpoint.httpd.server_address[1]}/{name}"\n')
        return home

    def start(self, launcher, home):
        return AppServer(launcher, home, self.root, self.endpoint)

    def stored(self):
        return json.loads(self.login.read_text())["tokens"]["refresh_token"]

    def leftovers(self):
        return sorted(p.name for p in self.profile.iterdir() if p.name.startswith(".auth-"))

    def close(self):
        terminate_children()
        self.endpoint.close()
        shutil.rmtree(self.root, ignore_errors=True)


def with_lab(body, delay=0.0):
    lab = Lab(delay)
    try:
        body(lab)
    finally:
        lab.close()


def assert_link_intact(lab, home):
    link = home / "auth.json"
    assert link.is_symlink(), f"{link} is no longer a symlink (Codex replaced the link itself)"
    assert Path(os.readlink(link)) == lab.login, os.readlink(link)
    assert lab.leftovers() == [], f"temporary files left in the profile home: {lab.leftovers()}"
    assert (lab.login.stat().st_mode & 0o777) == 0o600, oct(lab.login.stat().st_mode)


def linked_refresh_survives(launcher):
    """Check 1, and the lock location (check 4a), and the reload (check 2)."""
    def body(lab):
        first_home, second_home = lab.staged_home("session-a"), lab.staged_home("session-b")
        first, second = lab.start(launcher, first_home), lab.start(launcher, second_home)
        with lab.login.open("rb") as old_file:
            original = old_file.read()
            inode_before = os.fstat(old_file.fileno()).st_ino
            first.force_refresh()
            assert lab.login.stat().st_ino != inode_before, "profile file was not replaced"
            old_file.seek(0)
            assert old_file.read() == original, "old profile inode was modified"
        assert lab.endpoint.requests == [("refresh-0", "accepted")], lab.endpoint.requests
        assert_link_intact(lab, first_home)
        assert lab.stored() == "refresh-rotated-1", lab.stored()
        print("  check 1: link survives; profile file was replaced, preserving the old inode")

        lock = lab.profile / "auth.json.lock"
        assert lock.exists(), f"no commit lock next to the resolved target; profile has {sorted(os.listdir(lab.profile))}"
        assert not (first_home / "auth.json.lock").exists()
        print(f"  check 4a: {lock.name} is in the profile home; staged home holds {sorted(os.listdir(first_home))}")

        # The second process still caches refresh-0. Its forced refresh must reload and adopt.
        before = lab.endpoint.count()
        with lab.endpoint.lock:
            backend_before = len(lab.endpoint.backend_requests)
        second.force_refresh()
        with lab.endpoint.lock:
            requests = lab.endpoint.backend_requests[backend_before:]
        rotated = json.loads(lab.login.read_text())["tokens"]["access_token"]
        checks = [auth for path, auth in requests if path == "/session-b/api/codex/accounts/check"]
        assert f"Bearer {rotated}" in checks, f"second process workspace requests: {checks}"
        assert lab.endpoint.count() == before, f"stale process spent a token: {lab.endpoint.requests}"
        assert lab.stored() == "refresh-rotated-1"
        assert_link_intact(lab, second_home)
        print("  check 2: second process used the rotated access token without spending a refresh token")
    with_lab(body)


def concurrent_refresh(launcher):
    """Check 3: both processes forced at once; the endpoint's single-use rule decides."""
    def body(lab):
        homes = [lab.staged_home("session-a"), lab.staged_home("session-b")]
        servers = [lab.start(launcher, home) for home in homes]
        ids = [server.start("account/read", {"refreshToken": True}) for server in servers]
        for server, request_id in zip(servers, ids):
            server.wait(request_id)
        sent = list(lab.endpoint.requests)
        reached = sum(1 for token, _ in sent if token == "refresh-0")
        for home in homes:
            assert_link_intact(lab, home)
        assert lab.stored() == "refresh-rotated-1", f"profile file does not hold the winner's tokens: {lab.stored()}"
        json.loads(lab.login.read_text())  # whole document, never torn
        print(f"  check 3 (observation): {reached} of 2 concurrent forced refreshes sent the same "
              f"refresh token to the endpoint; endpoint saw {sent}")
        if reached == 2:
            print("    both spent the token: no lock covers the exchange (known gap; the endpoint's single-use "
                  "rule picked the winner)")
        else:
            print("    only one reached the endpoint: the second reloaded the winner's file first")
    with_lab(body, delay=1.5)


def commit_waits_for_lock(launcher):
    """Check 4b: Codex's commit lock protects the profile file, and the lock does not wedge it.

    Asserted (safety facts only):
      1. While this process holds `auth.json.lock` next to the resolved profile `auth.json`,
         the profile file never changes. It is polled throughout the hold; any change fails.
      2. After this process releases the lock, a forced refresh commits: the profile file
         holds a rotated login and the staged link is intact.
    The hold lasts until Codex replies to the refresh. A generous deadline fails the check
    clearly if Codex never replies.

    Observed and printed, never required: whether the token stub received and answered an
    exchange during the hold, and then whether Codex's attempt failed, how long after the
    exchange, and with what reply. Codex polls the lock with a non-blocking try-lock for 5 s
    (`storage_commit.rs`), so no process sits in a blocking flock and /proc/locks lists no
    waiter. The line says "spent then dropped" only when an answered exchange was recorded
    during the hold.
    """
    def body(lab):
        hang_limit = 120  # only bounds a hang: Codex never replied while the lock was held
        home = lab.staged_home("session-a")
        server = lab.start(launcher, home)
        lock_path = lab.profile / "auth.json.lock"
        original = lab.login.read_bytes()
        with open(lock_path, "a+") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            request_id = server.start("account/read", {"refreshToken": True})
            requested = time.monotonic()
            deadline = requested + hang_limit
            exchange_seen_at = None
            answered_at = None
            reply = None
            replied_at = None
            while reply is None:
                assert lab.login.read_bytes() == original, "profile file changed while the lock was held"
                assert server.process.poll() is None, \
                    f"app-server exited while the lock was held: {''.join(server.stderr)[-800:]}"
                assert time.monotonic() < deadline, (
                    f"no reply within {hang_limit}s with the lock held (token requests "
                    f"{lab.endpoint.requests}); Codex never answered while {lock_path.name} was held")
                if exchange_seen_at is None and lab.endpoint.count() > 0:
                    exchange_seen_at = time.monotonic()
                if answered_at is None and lab.endpoint.answered_count() > 0:
                    answered_at = time.monotonic()
                try:
                    message = server.lines.get(timeout=0.02)
                except queue.Empty:
                    continue
                if message.get("id") == request_id and "method" not in message:
                    reply = message
                    replied_at = time.monotonic()
            # The stub counts an answer just after writing it; let that catch up while still holding the lock.
            settle = time.monotonic() + 2
            while lab.endpoint.answered_count() < lab.endpoint.count() and time.monotonic() < settle:
                time.sleep(0.02)
            assert lab.login.read_bytes() == original, "profile file changed while the lock was held"
            received, answered = lab.endpoint.count(), lab.endpoint.answered_count()
            if answered:
                after = replied_at - (answered_at if answered_at is not None else replied_at)
                outcome = (f"exchange answered during the hold, then Codex's attempt "
                           f"{'failed' if 'error' in reply else 'replied without error'} "
                           f"{after:.1f}s after it with {reply.get('error', {}).get('message', reply)!r}")
                if "error" in reply:
                    outcome += " (token spent, file unchanged: spent then dropped)"
            elif received:
                outcome = (f"exchange received but not answered during the hold; reply came "
                           f"{replied_at - requested:.1f}s after the request")
            else:
                outcome = (f"no exchange reached the stub during the hold; reply came "
                           f"{replied_at - requested:.1f}s after the request, so the exchange may wait for the lock")
        # Lock released. The stub accepts the file's token again so the same app server can commit.
        with lab.endpoint.lock:
            lab.endpoint.current = "refresh-0"
        server.force_refresh()
        assert lab.stored() != "refresh-0", "no rotated login was committed after the lock was released"
        assert lab.stored() == f"refresh-rotated-{lab.endpoint.rotations}", (lab.stored(), lab.endpoint.rotations)
        assert_link_intact(lab, home)
        print(f"  check 4b: profile file unchanged for the whole hold; after release a forced refresh "
              f"committed ({lab.stored()}), link intact")
        print(f"    observation: {outcome}")
    with_lab(body)


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--bundle", help="managed codex harness install directory (default: the pin in the cache)")
    args = parser.parse_args()
    launcher, root = pinned_codex(args.bundle)
    if launcher is None:
        print(f"skip: the managed Codex bundle is not installed at {root}; run an mj session "
              "or doctor with the Codex harness to install it")
        return
    enter_private_network()
    print(f"codex: {subprocess.run([str(launcher), '--version'], capture_output=True, text=True).stdout.strip()} ({root.name})")
    linked_refresh_survives(launcher)
    concurrent_refresh(launcher)
    commit_waits_for_lock(launcher)
    print("ok: pinned Codex keeps a linked auth.json linked, reloads before refreshing, and commits under auth.json.lock")


if __name__ == "__main__":
    main()
