// Port of mj-session-runtime/src/worker_client/test_fixtures.rs.

// Fixtures shared by the worker client tests here and in mj-daemon, which
// reaches them through the Rust `test-support` feature. They are ordinary
// exported declarations in Go (test files cannot be imported by another
// package's tests). The fixture workers and programs are Python scripts.

package sessionruntime

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

const SessionID = "018f9dd2-a3b4-7c8d-9000-123456789abc"

// SkillsSyncTarget is a Claude session whose skills come from profileHome.
//
// The command only fails if run; tests that collect skills never run it.
func SkillsSyncTarget(profileHome string) core.CredentialSyncTarget {
	return core.CredentialSyncTarget{
		SessionID:          SessionID,
		ProfileID:          "work",
		Harness:            core.HarnessKindClaude,
		ProfileHome:        profileHome,
		SkillSources:       core.SkillSourcesForHome(profileHome),
		AwsCredentials:     nil,
		SkipsLoginFileSync: false,
		SyncGithubToken:    false,
		Github:             core.DefaultGithubConfig(),
		SkillsScope:        core.SkillsScopeLocalhost,
		Spec:               core.NewCommandSpec("sh", []string{"-c", "exit 1"}),
	}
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
    elif method in ("github_token_state", "remove_github_token"):
        if method == "remove_github_token": os.remove(path("github"))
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
	return AwsSyncSessionNamed(home, root, tokenFile, awsCli, SessionID, nil)
}

// AwsSyncSessionNamed is AwsSyncSession for a named session, whose worker may
// wait for a file before answering about its AWS credentials (nil: it does not
// wait).
func AwsSyncSessionNamed(home string, root string, tokenFile string, awsCli string, sessionID string, workerWaitsFor *string) core.CredentialSyncTarget {
	if err := os.MkdirAll(filepath.Join(home, "skills/review"), 0o755); err != nil {
		panic(err)
	}
	if err := os.WriteFile(filepath.Join(home, "skills/review/SKILL.md"), []byte("review"), 0o644); err != nil {
		panic(err)
	}
	// Staged, as launch does, under the profile the host environment names.
	if err := os.WriteFile(filepath.Join(root, "aws-config"), []byte("[profile bedrock]\ncredential_process = cat aws\n"), 0o644); err != nil {
		panic(err)
	}
	target := SkillsSyncTarget(home)
	target.SessionID = sessionID
	target.SkipsLoginFileSync = true
	target.SyncGithubToken = true
	target.Github = core.DefaultGithubConfig()
	target.Github.SessionTokenPath = &tokenFile
	target.SkillsScope = core.SkillsScopeIsolated
	arguments := []string{"-u", "-c", AwsSyncRelay, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10), sessionID, root}
	if workerWaitsFor != nil {
		arguments = append(arguments, *workerWaitsFor)
	}
	target.Spec = core.NewCommandSpec(core.TestPython(), arguments).WithPurpose("AWS sync test relay")
	role := RoleConfig()
	target.AwsCredentials = &core.AwsCredentialSource{
		Environment: map[string]string{
			"PATH":               awsCli,
			"MJ_TEST_AWS_HELPER": "1",
			"MJ_TEST_PYTHON":     core.TestPython(),
			"AWS_PROFILE":        "bedrock",
		},
		Role:  &role,
		Mints: true,
	}
	return target
}

// RoleConfig is the role the AWS sync tests configure.
func RoleConfig() core.AwsRoleConfig {
	return core.AwsRoleConfig{
		RoleARN:           "arn:aws:iam::123456789012:role/mj-bedrock",
		SessionPolicy:     nil,
		SessionPolicyARNs: []string{},
		DurationSeconds:   nil,
		SourceIdentity:    false,
	}
}

// RunWithAWSHelperFixture lets test binaries that use credential sync dispatch the
// private helper request to the per-test fixture while preserving its process
// boundary and cancellation behavior.
func RunWithAWSHelperFixture(run func() int) int {
	if len(os.Args) == 2 && os.Args[1] == targets.AWSHelperArg && os.Getenv("MJ_TEST_AWS_HELPER") == "1" {
		return runAWSFixture()
	}
	return run()
}

func runAWSFixture() int {
	var request struct {
		Profile     string              `json:"profile"`
		Role        *core.AwsRoleConfig `json:"role"`
		SessionName string              `json:"session_name"`
	}
	if err := json.NewDecoder(os.Stdin).Decode(&request); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	args := []string{filepath.Join(os.Getenv("PATH"), "aws")}
	if request.Role == nil {
		args = append(args, "configure", "export-credentials")
	} else {
		args = append(args, "sts", "assume-role", "--role-session-name", request.SessionName)
	}
	if request.Profile != "" {
		args = append(args, "--profile", request.Profile)
	}
	if filepath.Ext(args[0]) == "" { // StandInProgram writes a .py on Windows.
		if _, err := os.Stat(args[0] + ".py"); err == nil {
			args[0] += ".py"
		}
	}
	command := exec.Command(os.Getenv("MJ_TEST_PYTHON"), args...)
	result, err := core.RunWithInput(command, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	_, _ = os.Stdout.Write(result.Stdout)
	_, _ = os.Stderr.Write(result.Stderr)
	return result.Status.ExitCode()
}

// GrantingAwsCli supplies a helper fixture that returns role credentials
// expiring far in the future.
func GrantingAwsCli(dir string) string {
	bin := filepath.Join(dir, "granting-bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		panic(err)
	}
	var recorded map[string]any
	if err := json.Unmarshal([]byte(targets.TestFixturesAssumeRole), &recorded); err != nil {
		panic(err)
	}
	recorded["Credentials"].(map[string]any)["Expiration"] = "2099-01-01T00:00:00+00:00"
	encoded, err := core.SerdeJSON(recorded)
	if err != nil {
		panic(err)
	}
	output := filepath.Join(dir, "granted.json")
	if err := os.WriteFile(output, encoded, 0o644); err != nil {
		panic(err)
	}
	StandInProgram(bin, "aws", fmt.Sprintf("emit(%+q)\n", output))
	return bin
}

// standInPrelude is what every stand-in program starts with: emit copies a
// file to a stream byte for byte, and note appends a line to a file. Neither
// goes through Python's text mode, which writes CRLF on Windows.
const standInPrelude = `import os, sys, time
def emit(path, stream=sys.stdout):
    with open(path, "rb") as source:
        stream.buffer.write(source.read())
    stream.flush()
def note(path, text):
    with open(path, "a", newline="\n") as log:
        log.write(text + "\n")
`

// StandInProgram writes into directory a program called name that runs the
// Python source after standInPrelude, replacing one already there. A command
// finds it by that name when directory is its PATH, and it needs nothing else
// on that PATH: it names its interpreter by absolute path.
//
// On Unix it is one script with an interpreter line. Windows runs no such
// script, so there it is `<name>.py` beside a `<name>.cmd` that starts it:
// the process a command starts is then cmd.exe, and Python is its child.
func StandInProgram(directory string, name string, source string) {
	python := core.TestPython()
	program := filepath.Join(directory, name)
	contents := "#!" + python + "\n" + standInPrelude + source
	if runtime.GOOS == "windows" {
		launcher := fmt.Sprintf("@\"%s\" \"%s.py\" %%*\r\n", python, program)
		if err := os.WriteFile(program+".cmd", []byte(launcher), 0o700); err != nil {
			panic(err)
		}
		program, contents = program+".py", standInPrelude+source
	}
	if err := os.WriteFile(program, []byte(contents), 0o700); err != nil {
		panic(err)
	}
	// WriteFile keeps the mode of a file it replaces.
	if err := os.Chmod(program, 0o700); err != nil {
		panic(err)
	}
}
