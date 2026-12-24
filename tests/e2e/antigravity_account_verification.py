#!/usr/bin/env python3
"""Pin check: agy puts Google's account verification URL last in /usage errors.

antigravityVerificationURL in go/internal/accounts/antigravity_usage.go relies
on this undocumented JSON format. Check both Code Assist verification replies
and distinguish them from a Terms of Service appeal and an age restriction.

Opt-in on Linux (agy trusts SSL_CERT_FILE there). Requires openssl and the
pinned agy. Each process gets a fake login and a local HTTPS proxy that
answers requests itself, without contacting Google or using quota.

    python3 tests/e2e/antigravity_account_verification.py [--agy <path to agy>]
"""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import suppress
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import shutil
import ssl
import subprocess
import tempfile
import threading
from urllib.parse import urlsplit

ENV = {"PATH": "/usr/bin:/bin", "AGY_CLI_DISABLE_AUTO_UPDATE": "true"}
URL = "https://accounts.google.com/v3/signin/continue?plt=FAKE&flowName=GlifWebSignIn"
VERIFY = "Verify your account to continue."
KNOWN_KEYS = {
    "conversation_id", "status", "response", "error", "duration_seconds",
    "num_turns", "usage", "finished_reason",
}


def denied(reason: str, message: str, metadata: dict) -> tuple[int, dict]:
    return 403, {"error": {
        "code": 403, "status": "PERMISSION_DENIED", "message": message,
        "details": [{
            "@type": "type.googleapis.com/google.rpc.ErrorInfo",
            "reason": reason, "domain": "cloudcode-pa.googleapis.com", "metadata": metadata,
        }],
    }}


SCENARIOS = {
    "verification tier": (200, {"ineligibleTiers": [{
        "reasonCode": "VALIDATION_REQUIRED", "reasonMessage": VERIFY,
        "tierId": "free-tier", "tierName": "Free",
        "validationErrorMessage": VERIFY, "validationUrlLinkText": "Verify your account",
        "validationUrl": URL,
    }]}),
    "verification 403": denied("VALIDATION_REQUIRED", VERIFY, {
        "validation_url": URL, "validation_url_link_text": "Verify your account",
        "validation_error_message": VERIFY,
    }),
    "appeal": denied("TOS_VIOLATION",
                     "This service has been disabled in this account for violation of Terms of Service.",
                     {"appeal_url": "https://forms.gle/FAKEAPPEAL",
                      "appeal_url_link_text": "Appeal", "uiMessage": "true"}),
    "age": (200, {"ineligibleTiers": [{
        "reasonCode": "RESTRICTED_AGE", "tierId": "free-tier",
        "reasonMessage": "Your current account is not eligible for Antigravity.",
    }]}),
}


def certificate(root: Path) -> ssl.SSLContext:
    # Trust the self-signed server certificate only in these agy processes.
    subprocess.run([
        "openssl", "req", "-new", "-x509", "-nodes", "-newkey", "ec",
        "-pkeyopt", "ec_paramgen_curve:prime256v1", "-days", "1",
        "-subj", "/CN=Fake Code Assist", "-addext", "subjectAltName=DNS:*.googleapis.com",
        "-keyout", "key.pem", "-out", "cert.pem",
    ], cwd=root, check=True, timeout=10, stdout=subprocess.DEVNULL)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(root / "cert.pem", root / "key.pem")
    return context


def check_output(name: str, result: subprocess.CompletedProcess) -> None:
    try:
        data = json.loads(result.stdout)
    except ValueError:
        raise SystemExit(f"{name}: expected one JSON object, got {result.stdout!r}, "
                         f"stderr={result.stderr!r}") from None
    if not isinstance(data, dict):
        raise SystemExit(f"{name}: expected a JSON object, got {data!r}")
    new = data.keys() - KNOWN_KEYS
    if new:
        print(f"{name}: new fields {sorted(new)}. If they contain a typed URL or code, "
              "Mjolnir should read it instead of parsing the error text.")
    error = data.get("error")
    if (result.returncode <= 0 or data.get("status") != "ERROR"
            or not isinstance(error, str) or not error.strip()):
        raise SystemExit(f"{name}: expected nonzero exit and JSON ERROR with error text, "
                         f"got exit {result.returncode}, {data!r}")
    # What Mjolnir reads: everything after the last line feed.
    last = error.rpartition("\n")[2]
    if name == "appeal":
        if urlsplit(last).hostname == "accounts.google.com":
            raise SystemExit(f"{name}: unexpected Google verification link {last!r}")
    elif name == "age":
        if "://" in last:
            raise SystemExit(f"{name}: unexpected URL in {last!r}")
    elif last != URL:
        raise SystemExit(f"{name}: expected last error line {URL!r}, got {last!r}")
    print(f"{name}: passed")


def run_scenario(agy: str, root: Path, context: ssl.SSLContext, name: str) -> None:
    served = threading.Event()

    class CodeAssist(BaseHTTPRequestHandler):
        def log_message(self, *args) -> None:
            pass

        def do_POST(self) -> None:
            self.rfile.read(int(self.headers.get("Content-Length", 0)))
            if self.path.endswith(":loadCodeAssist"):
                status, body = SCENARIOS[name]
            elif self.path.endswith("/userinfo"):
                status, body = 200, {"id": "1", "email": "a@example.com", "name": "A"}
            else:
                status, body = 404, {"error": {"code": 404, "status": "NOT_FOUND"}}
            payload = json.dumps(body).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)
            if self.path.endswith(":loadCodeAssist"):
                served.set()

        do_GET = do_POST

    class Proxy(BaseHTTPRequestHandler):
        def log_message(self, *args) -> None:
            pass

        # agy drops concurrent background requests as soon as eligibility fails.
        def do_CONNECT(self) -> None:
            with suppress(ConnectionResetError, BrokenPipeError, ssl.SSLEOFError):
                self.send_response_only(200)
                self.end_headers()
                with context.wrap_socket(self.connection, server_side=True) as tls:
                    CodeAssist(tls, self.client_address, self.server)

    home = root / name
    login = home / ".gemini/antigravity-cli/antigravity-oauth-token"
    login.parent.mkdir(parents=True)
    login.write_text(json.dumps({
        "auth_method": "consumer",
        "token": {"access_token": "fake", "token_type": "Bearer",
                  "refresh_token": "fake", "expiry": "2099-01-01T00:00:00Z"},
    }))
    with ThreadingHTTPServer(("127.0.0.1", 0), Proxy) as server:
        proxy = f"http://127.0.0.1:{server.server_port}"
        thread = threading.Thread(target=server.serve_forever)
        thread.start()
        try:
            result = subprocess.run(
                [agy, "-p", "/usage", "--output-format", "json"],
                cwd=home, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=30,
                env={**ENV, "HOME": str(home), "TMPDIR": str(home), "SSL_CERT_FILE": str(root / "cert.pem"),
                     "HTTPS_PROXY": proxy, "HTTP_PROXY": proxy},
            )
        except subprocess.TimeoutExpired:
            raise SystemExit(f"{name}: agy /usage timed out after 30 seconds") from None
        finally:
            server.shutdown()
            thread.join()
    if not served.is_set():
        raise SystemExit(f"{name}: agy never reached loadCodeAssist, stdout={result.stdout!r}, "
                         f"stderr={result.stderr!r}")
    check_output(name, result)


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("--agy", default=shutil.which("agy") or str(Path.home() / ".local/bin/agy"))
    arguments = parser.parse_args()
    agy = str(Path(shutil.which(arguments.agy) or arguments.agy).absolute())
    with tempfile.TemporaryDirectory(prefix="agy-verification-") as scratch:
        root = Path(scratch)
        version = subprocess.run([agy, "--version"], cwd=root, env={**ENV, "HOME": scratch},
                                 capture_output=True, text=True, check=True, timeout=10)
        print(f"agy {version.stdout.strip()}")
        context = certificate(root)
        with ThreadPoolExecutor(max_workers=len(SCENARIOS)) as pool:
            runs = [pool.submit(run_scenario, agy, root, context, name) for name in SCENARIOS]
            for run in runs:
                run.result()


if __name__ == "__main__":
    main()
