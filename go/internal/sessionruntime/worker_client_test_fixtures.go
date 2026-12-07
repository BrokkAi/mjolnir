// Port of mj-session-runtime/src/worker_client/test_fixtures.rs.

// Fixtures shared by the worker client tests here and in mj-daemon, which
// reaches them through the Rust `test-support` feature. They are ordinary
// exported declarations in Go (test files cannot be imported by another
// package's tests). Unix only: the fixture worker is a Python script.

package sessionruntime

import "github.com/BrokkAi/mjolnir/go/internal/core"

const SessionID = "018f9dd2-a3b4-7c8d-9000-123456789abc"

// SkillsSyncTarget is a Claude session whose skills come from profileHome.
//
// The command only fails if run; tests that collect skills never run it.
func SkillsSyncTarget(profileHome string) core.CredentialSyncTarget {
	panic("unported: mj-session-runtime/src/worker_client/test_fixtures.rs skills_sync_target")
}

// AwsSyncRelay plays a worker that keeps, in the directory named by its third
// argument, the AWS credentials, GitHub token and skills it is sent, and
// starts with a stale skills tree. Any request it does not expect fails the
// exchange.
const AwsSyncRelay = `
import base64, gzip, hashlib, json, os, sys, time
protocol, session, root = int(sys.argv[1]), sys.argv[2], sys.argv[3]
# A slow worker: its first AWS answer waits for this file, or fails the exchange.
wait_for = sys.argv[4] if len(sys.argv) > 4 else ""
# A slow login step: the first skills request announces itself and waits for this file.
login_hold = sys.argv[5] if len(sys.argv) > 5 else ""
def path(name): return os.path.join(root, name)
def hold():
    # The first AWS request of a slow worker announces itself and then waits.
    if not wait_for: return
    open(path("waiting"), "w").close()
    tries = 0
    while not os.path.exists(wait_for):
        tries += 1
        if tries > 200: sys.exit(1)
        time.sleep(0.05)
def state(name):
    # Provider files missing or different: the worker reports the credentials
    # absent although the secret file may still be there.
    if name == "aws" and os.path.exists(path("provider-files-broken")):
        return {"present": False, "fingerprint": "", "freshness_epoch_ms": None}
    if not os.path.exists(path(name)):
        return {"present": False, "fingerprint": "", "freshness_epoch_ms": None}
    data = open(path(name), "rb").read()
    return {"present": True, "fingerprint": hashlib.sha256(data).hexdigest(), "freshness_epoch_ms": None}
for line in sys.stdin:
    req = json.loads(line)
    method = req["request"]["method"]
    params = req["request"].get("params", {})
    if method == "hello":
        payload = {"type": "hello", "data": {"negotiated": protocol, "relay_version": "aws-sync-fixture", "session_id": session}}
    elif method in ("credential_state", "slopcop_login_state"):
        name = "login" if method == "credential_state" else "slopcop"
        payload = {"type": "credential_state", "data": state(name)}
    elif method == "install_credentials":
        open(path("login"), "wb").write(base64.b64decode(params["data"]))
        payload = {"type": "credential_state", "data": state("login")}
    elif method == "remove_slopcop_login":
        os.remove(path("slopcop"))
        payload = {"type": "credential_state", "data": state("slopcop")}
    elif method == "aws_credentials_state":
        hold()
        payload = {"type": "credential_state", "data": state("aws")}
    elif method == "install_aws_credentials":
        hold()
        if os.path.exists(path("install-fails")): sys.exit(1)
        secret = base64.b64decode(params["data"])
        open(path("aws"), "wb").write(secret)
        # The scope record sits beside the secret, bound to it by fingerprint.
        if params.get("scope"):
            json.dump({"scope": params["scope"], "secret_fingerprint": hashlib.sha256(secret).hexdigest()}, open(path("aws-scope.json"), "w"))
        elif os.path.exists(path("aws-scope.json")):
            os.remove(path("aws-scope.json"))
        # The staged AWS configuration names the profile; withdrawing the
        # credentials leaves it.
        open(path("aws-config"), "w").write("[profile " + json.loads(secret)["Profile"] + "]\ncredential_process = cat aws\n")
        payload = {"type": "credential_state", "data": state("aws")}
    elif method == "aws_credentials_scope":
        hold()
        scope = None
        if os.path.exists(path("aws-scope.json")) and os.path.exists(path("aws")):
            stored = json.load(open(path("aws-scope.json")))
            if stored["secret_fingerprint"] == hashlib.sha256(open(path("aws"), "rb").read()).hexdigest():
                scope = stored["scope"]
        payload = {"type": "aws_credentials_scope", "data": {"scope": scope, "profile": None}}
    elif method == "remove_aws_credentials":
        if os.path.exists(path("remove-fails")): sys.exit(1)
        for name in ("aws", "aws-scope.json"):
            if os.path.exists(path(name)): os.remove(path(name))
        payload = {"type": "credential_state", "data": state("aws")}
    elif method == "github_token_state":
        s = state("github")
        payload = {"type": "github_token_state", "data": {"present": s["present"], "fingerprint": s["fingerprint"]}}
    elif method == "install_github_token":
        open(path("github"), "wb").write(base64.b64decode(params["data"]))
        s = state("github")
        payload = {"type": "github_token_state", "data": {"present": True, "fingerprint": s["fingerprint"]}}
    elif method == "skills_state":
        if login_hold:
            open(path("login-holding"), "w").close()
            tries = 0
            while not os.path.exists(login_hold):
                tries += 1
                if tries > 200: sys.exit(1)
                time.sleep(0.05)
        payload = {"type": "skills_state", "data": {"present": True, "fingerprint": open(path("skills")).read() if os.path.exists(path("skills")) else "stale"}}
    elif method == "install_skills":
        archive = base64.b64decode(params["data"])
        body = archive[8:]
        if archive[:8] == b"HELSKIL2":
            body = gzip.decompress(body)
        fingerprint = hashlib.sha256(b"HELSKIL1" + body).hexdigest()
        open(path("skills"), "w").write(fingerprint)
        payload = {"type": "skills_state", "data": {"present": True, "fingerprint": fingerprint}}
    else:
        raise AssertionError(method)
    print(json.dumps({"request_id": req["request_id"], "protocol_version": protocol, "result": "ok", "payload": payload}), flush=True)
`

// AwsSyncSession is a Claude session on AwsSyncRelay whose profile names a
// role, whose GitHub token comes from tokenFile and whose skills come from
// home.
func AwsSyncSession(home string, root string, tokenFile string, awsCli string) core.CredentialSyncTarget {
	panic("unported: mj-session-runtime/src/worker_client/test_fixtures.rs aws_sync_session")
}

// AwsSyncSessionNamed is AwsSyncSession for a named session, whose worker may
// wait for a file before answering about its AWS credentials (nil: it does not
// wait).
func AwsSyncSessionNamed(home string, root string, tokenFile string, awsCli string, sessionID string, workerWaitsFor *string) core.CredentialSyncTarget {
	panic("unported: mj-session-runtime/src/worker_client/test_fixtures.rs aws_sync_session_named")
}

// RoleConfig is the role the AWS sync tests configure.
func RoleConfig() core.AwsRoleConfig {
	panic("unported: mj-session-runtime/src/worker_client/test_fixtures.rs role_config")
}

// GrantingAwsCli is an `aws` that answers every `sts assume-role` with the
// recorded output, expiring far in the future.
func GrantingAwsCli(dir string) string {
	panic("unported: mj-session-runtime/src/worker_client/test_fixtures.rs granting_aws_cli")
}
