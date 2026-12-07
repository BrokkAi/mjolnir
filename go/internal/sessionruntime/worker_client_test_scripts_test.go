// The scripts of the stand-in workers of mj-session-runtime/src/worker_client/tests.rs, byte for byte.

package sessionruntime

// skillsFormatRelay plays a worker for one skills push: it reports a stale tree, then installs
// whatever archive it is sent, keeps a copy at the path in its third
// argument, and reports the fingerprint of the archive's uncompressed
// content, as a worker does.
const skillsFormatRelay = `
import base64, gzip, hashlib, json, sys
protocol, session, received = int(sys.argv[1]), sys.argv[2], sys.argv[3]
for line in sys.stdin:
    req = json.loads(line)
    method = req["request"]["method"]
    if method == "hello":
        payload = {"type": "hello", "data": {"negotiated": protocol, "relay_version": "skills-format-fixture", "session_id": session}}
    elif method == "skills_state":
        payload = {"type": "skills_state", "data": {"present": True, "fingerprint": "stale"}}
    elif method == "install_skills":
        archive = base64.b64decode(req["request"]["params"]["data"])
        with open(received, "wb") as out:
            out.write(archive)
        body = archive[8:]
        if archive[:8] == b"HELSKIL2":
            body = gzip.decompress(body)
        fingerprint = hashlib.sha256(b"HELSKIL1" + body).hexdigest()
        payload = {"type": "skills_state", "data": {"present": True, "fingerprint": fingerprint}}
    else:
        raise AssertionError(method)
    print(json.dumps({"request_id": req["request_id"], "protocol_version": protocol, "result": "ok", "payload": payload}), flush=True)
`

// credentialRelay plays a worker for a credential sync: it reports the credential copy and
// the skills fingerprint it is given, and keeps any credential file it is
// sent at the path in its last argument.
const credentialRelay = `
import base64, hashlib, json, os, sys
protocol, session, fingerprint, freshness, skills, received = int(sys.argv[1]), sys.argv[2], sys.argv[3], int(sys.argv[4]), sys.argv[5], sys.argv[6]
# Optional: the first connection ever made fails, to play a flaky worker.
fail_first = sys.argv[7] if len(sys.argv) > 7 else ""
canonical_path = sys.argv[8] if len(sys.argv) > 8 else ""
new_canonical_path = sys.argv[9] if len(sys.argv) > 9 else ""
worker_refresh_path = sys.argv[10] if len(sys.argv) > 10 else ""
for line in sys.stdin:
    req = json.loads(line)
    method = req["request"]["method"]
    if method == "hello":
        if fail_first and not os.path.exists(fail_first):
            open(fail_first, "w").close()
            sys.exit(1)
        payload = {"type": "hello", "data": {"negotiated": protocol, "relay_version": "credential-fixture", "session_id": session}}
    elif method == "status" and os.environ.get("MJ_TEST_CREDENTIAL_ACTOR_STATE"):
        payload = {"type": "status", "data": json.loads(os.environ["MJ_TEST_CREDENTIAL_ACTOR_STATE"])}
    elif method == "attach" and os.environ.get("MJ_TEST_CREDENTIAL_ACTOR_STATE"):
        state = json.loads(os.environ["MJ_TEST_CREDENTIAL_ACTOR_STATE"])
        payload = {"type": "attached", "data": {"state": state, "events": [], "through_ordinal": 0, "through_digest": state["latest_digest"]}}
    elif method == "acknowledge" and os.environ.get("MJ_TEST_CREDENTIAL_ACTOR_STATE"):
        state = json.loads(os.environ["MJ_TEST_CREDENTIAL_ACTOR_STATE"])
        payload = {"type": "acknowledged", "data": {"through_ordinal": 0, "through_digest": state["latest_digest"]}}
    elif method == "history_requests" and os.environ.get("MJ_TEST_CREDENTIAL_ACTOR_STATE"):
        payload = {"type": "history_requests", "data": {"requests": []}}
    elif method == "subagent_requests" and os.environ.get("MJ_TEST_CREDENTIAL_ACTOR_STATE"):
        payload = {"type": "subagent_requests", "data": {"requests": [], "results": []}}
    elif method == "credential_state":
        if os.environ.get("MJ_TEST_CREDENTIAL_WAITING"):
            import time
            waiting = os.environ["MJ_TEST_CREDENTIAL_WAITING"]
            release = os.environ["MJ_TEST_CREDENTIAL_RELEASE"]
            open(waiting, "w").close()
            while os.path.isdir(os.path.dirname(release)) and not os.path.exists(release):
                time.sleep(0.01)
        if os.path.exists(received):
            data = open(received, "rb").read()
            login = json.loads(data)
            if isinstance(login, dict) and login.get("last_refresh"):
                import datetime
                fingerprint = hashlib.sha256(data).hexdigest()
                freshness = int(datetime.datetime.fromisoformat(login["last_refresh"].replace("Z", "+00:00")).timestamp() * 1000)
        payload = {"type": "credential_state", "data": {"present": True, "fingerprint": fingerprint, "freshness_epoch_ms": freshness}}
    elif method == "skills_state":
        payload = {"type": "skills_state", "data": {"present": True, "fingerprint": skills}}
    elif method == "aws_credentials_state":
        import pathlib
        current = pathlib.Path(received)
        data = current.read_bytes() if current.exists() else b""
        payload = {"type": "credential_state", "data": {"present": bool(data), "fingerprint": hashlib.sha256(data).hexdigest() if data else "", "freshness_epoch_ms": None}}
    elif method == "aws_credentials_scope":
        scope_file = received + ".scope"
        scope = json.load(open(scope_file)) if os.path.exists(scope_file) else None
        # The AWS profile the session was staged with outlives the credentials.
        profile_file = received + ".profile"
        profile = open(profile_file).read() if os.path.exists(profile_file) else None
        payload = {"type": "aws_credentials_scope", "data": {"scope": scope, "profile": profile}}
    elif method == "read_credentials":
        payload = {"type": "credentials", "data": {"data": base64.b64encode(open(received, "rb").read()).decode()}}
        if canonical_path and new_canonical_path:
            import shutil
            shutil.copyfile(new_canonical_path, canonical_path)
    elif method == "remove_aws_credentials":
        import pathlib
        pathlib.Path(received).unlink(missing_ok=True)
        pathlib.Path(received + ".scope").unlink(missing_ok=True)
        payload = {"type": "credential_state", "data": {"present": False, "fingerprint": "", "freshness_epoch_ms": None}}
    elif method in ("install_credentials", "install_aws_credentials"):
        data = base64.b64decode(req["request"]["params"]["data"])
        if method == "install_credentials" and os.environ.get("MJ_TEST_CREDENTIAL_INSTALLS"):
            with open(os.environ["MJ_TEST_CREDENTIAL_INSTALLS"], "a") as attempts:
                attempts.write("install\n")
        if method == "install_credentials" and worker_refresh_path:
            data = open(worker_refresh_path, "rb").read()
            worker_refresh_path = ""
        with open(received, "wb") as out:
            out.write(data)
        if method == "install_aws_credentials":
            open(received + ".profile", "w").write(json.loads(data)["Profile"])
            scope = req["request"]["params"].get("scope")
            if scope:
                json.dump(scope, open(received + ".scope", "w"))
        installed_freshness = None
        if method == "install_credentials":
            import datetime
            login = json.loads(data)
            refreshed = login.get("last_refresh")
            installed_freshness = int(datetime.datetime.fromisoformat(refreshed.replace("Z", "+00:00")).timestamp() * 1000) if refreshed else None
            fingerprint, freshness = hashlib.sha256(data).hexdigest(), installed_freshness
        payload = {"type": "credential_state", "data": {"present": True, "fingerprint": hashlib.sha256(data).hexdigest(), "freshness_epoch_ms": installed_freshness}}
    else:
        break
    print(json.dumps({"request_id": req["request_id"], "protocol_version": protocol, "result": "ok", "payload": payload}), flush=True)
`
