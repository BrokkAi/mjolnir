// Port of the fixture builder of mj-cli/src/ec2.rs's `tests` module: the fake
// host (ssh, scp, Podman, cloud-init and the AWS HTTP endpoint)
// and the child process that runs a test against it.

package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ec2ScriptLines is the lines of a shell fixture, each ended by a newline.
func ec2ScriptLines(lines ...string) string {
	return strings.Join(lines, "\n") + "\n"
}

// The shell fakes find the fixture directory in MJ_EC2_FIXTURE_SHELL_DIR,
// spelled as their shell spells it (ec2FixtureOutput says why).

// ec2SCPFixture copies the uploaded file into the fake host's home: a
// relative destination is under that home, and an absolute one is the
// fake host's own path for it.
var ec2SCPFixture = ec2ScriptLines(
	`source= remote=`,
	`for argument do source=$remote; remote=$argument; done`,
	`remote=${remote#*:}`,
	`case $remote in /*) destination=$remote ;; *) destination=$MJ_EC2_FIXTURE_SHELL_DIR/remote-home/$remote ;; esac`,
	`mkdir -p -- "${destination%/*}" && cat -- "$source" > "$destination"`,
)

// ec2SSHFixture runs the remote command of an ssh invocation on this
// computer, in the fake host's home.
var ec2SSHFixture = ec2ScriptLines(
	`printf '%s\n' "$*" >> "$MJ_EC2_FIXTURE_SHELL_DIR/ssh-calls"`,
	`case " $* " in *' -O check '*) exit 0 ;; *' ControlMaster=yes '*) exit 0 ;; esac`,
	`export HOME="$MJ_EC2_FIXTURE_SHELL_DIR/remote-home" SHELL=/bin/bash`,
	`cd "$HOME" || exit 1`,
	`export PATH="$MJ_EC2_FIXTURE_SHELL_DIR/remote-bin:$PATH"`,
	`unset XDG_CONFIG_HOME XDG_DATA_HOME`,
	`for remote_command do :; done`,
	// The host's boot ID lives in a fixture file that a reboot replaces.
	// The command names it through the variable, quoted: the path can hold
	// a space.
	`[ -e "$MJ_EC2_FIXTURE_SHELL_DIR/boot_id" ] || echo boot-1 > "$MJ_EC2_FIXTURE_SHELL_DIR/boot_id"`,
	`remote_command=$(printf '%s' "$remote_command" | sed "s#/proc/sys/kernel/random/boot_id#\"\$MJ_EC2_FIXTURE_SHELL_DIR/boot_id\"#g")`,
	`case "$remote_command" in`,
	`*worker-binaries/.upload-*mkdir*|*mkdir*worker-binaries/.upload-*) if [ -e "$MJ_EC2_FIXTURE_SHELL_DIR/parallel-podman" ]; then touch "$HOME/worker-started"; tries=0; while [ ! -e "$HOME/pull-started" ]; do tries=$((tries+1)); [ "$tries" -lt 500 ] || exit 99; sleep 0.01; done; fi; exec sh -c "$remote_command" ;;`,
	`*hel-mbx-stage*) if [ -e "$MJ_EC2_FIXTURE_SHELL_DIR/fail-mbx-upload" ]; then sh -c "$remote_command"; exit 1; fi; exec sh -c "$remote_command" ;;`,
	`*'systemctl --no-block reboot'*) echo boot-2 > "$MJ_EC2_FIXTURE_SHELL_DIR/boot_id" ;;`,
	`*dmesg*) printf '6.18.56-126.188.amzn2023\nnitro_enclaves: CMA pool: 49152 MiB reserved\n' ;;`,
	// `tune` pipes the sysctl script to `sudo bash -s`; capture it
	// instead of running it on the test host.
	`*'sudo bash -s'*) printf 'MJOLNIR-SSH-SESSION-STARTED\n'; cat > "$MJ_EC2_FIXTURE_SHELL_DIR/tune-script" ;;`,
	"*'cat /proc/sys/fs/inotify/max_user_instances'*) printf 'fs.inotify.max_user_instances=8192\nkernel.keys.maxkeys=4096\n' ;;",
	`*microvm*"'image' 'inspect'"*) exit 125 ;;`,
	`*microvm*"'pull'"*) if [ -e "$MJ_EC2_FIXTURE_SHELL_DIR/parallel-pulls" ]; then marker=$(printf '%s' "$remote_command" | cksum | cut -d' ' -f1); mkdir -p "$HOME/pull-barrier"; touch "$HOME/pull-barrier/$marker"; tries=0; while [ "$(ls "$HOME/pull-barrier" | wc -l)" -lt 2 ]; do tries=$((tries+1)); [ "$tries" -lt 500 ] || exit 99; sleep 0.01; done; touch "$HOME/pull-barrier/$marker.done"; fi ;;`,
	`*) exec sh -c "$remote_command" ;;`,
	`esac`,
)

// ec2InstallPythonFake installs, under name in bin, a fake command written in
// Python: program, saved beside it as <name>.py and run by this machine's
// Python 3 under the name this machine gives the file. On Windows the fake
// runs from Git's shell, which rewrites any argument of a native program that
// looks like a POSIX path; MSYS2_ARG_CONV_EXCL keeps the arguments as given.
func ec2InstallPythonFake(t *testing.T, bin, name, program string) {
	t.Helper()
	python := core.TestPython()
	source := filepath.Join(bin, name+".py")
	if err := os.WriteFile(source, []byte(program), 0o666); err != nil {
		t.Fatalf("write the fake %s: %v", name, err)
	}
	core.InstallScriptOnlyFake(bin, name, ec2ScriptLines(
		`export MSYS2_ARG_CONV_EXCL='*'`,
		"exec "+core.PosixQuote(python)+" "+core.PosixQuote(source)+` "$@"`,
	))
}

// ec2WriteExecutable writes an executable fixture. The write and the close
// happen with the fork lock held, so no process this test binary starts
// meanwhile inherits the write descriptor and keeps the file busy (ETXTBSY,
// issue #1036) when the fake host runs it.
func ec2WriteExecutable(t *testing.T, path, body string) {
	t.Helper()
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatalf("make %s executable: %v", path, err)
	}
}

// ec2FixtureChild is Rust's fixture_child: true in the test process, which
// has run the test in a child, and false in the child itself.
func ec2FixtureChild(t *testing.T, expectedWarning string) bool {
	t.Helper()
	return ec2FixtureOutput(t, expectedWarning) != nil
}

// ec2FixtureOutput is Rust's fixture_output. In the test process it builds
// an AWS HTTP endpoint, ssh host and Podman in a temporary directory, runs this
// same test in a child process that sees them, and returns the child's
// output; in the child it returns nil and the test body runs.
func ec2FixtureOutput(t *testing.T, expectedWarning string) *core.ProcessOutput {
	t.Helper()
	if _, child := os.LookupEnv("MJ_EC2_FIXTURE_CHILD"); child {
		return nil
	}
	// The parent only waits for its child, so the fixtures run beside each
	// other.
	t.Parallel()
	directory := t.TempDir()
	bin := filepath.Join(directory, "bin")
	remoteBin := filepath.Join(directory, "remote-bin")
	remoteHome := filepath.Join(directory, "remote-home")
	for _, path := range []string{bin, remoteBin, remoteHome} {
		if err := os.Mkdir(path, 0o777); err != nil {
			t.Fatalf("create %s: %v", path, err)
		}
	}
	ec2WriteExecutable(t, filepath.Join(remoteBin, "uname"), ec2ScriptLines(
		"#!/bin/sh",
		`case "$1" in`,
		`  -sm) printf 'Linux x86_64\n' ;;`,
		`  -s) printf 'Linux\n' ;;`,
		`  -m) printf 'x86_64\n' ;;`,
		`  -r) printf '6.18.56-126.188.amzn2023\n' ;;`,
		`  *) exec /usr/bin/uname "$@" ;;`,
		`esac`,
	))
	// The host's scripts lock with util-linux `flock`, which a Mac lacks.
	// This fake host has one installer at a time, so there it only has to exist.
	ec2WriteExecutable(t, filepath.Join(remoteBin, "flock"), ec2ScriptLines(
		"#!/bin/sh",
		`[ ! -x /usr/bin/flock ] || exec /usr/bin/flock "$@"`,
	))
	// Bootstrap failure diagnostics invoke `sudo -n tail ...`; never reach host sudo.
	ec2WriteExecutable(t, filepath.Join(remoteBin, "sudo"), ec2ScriptLines(
		"#!/bin/sh",
		`echo "fake sudo: $*" >&2`,
	))
	mbxVersion := core.MbxVersion
	cachedMbx := filepath.Join(directory, "data", "mbx", mbxVersion, "x86_64", "mbx")
	if err := os.MkdirAll(filepath.Dir(cachedMbx), 0o777); err != nil {
		t.Fatalf("create the mbx cache: %v", err)
	}
	ec2WriteExecutable(t, cachedMbx, ec2ScriptLines(
		"#!/bin/sh",
		`if [ "$1" = --version ]; then printf 'mbx %s\n' '`+mbxVersion+`'; exit 0; fi`,
		`if [ "$1" = setup ] && [ "$2" = --yes ]; then exit 0; fi`,
		`echo "unexpected mbx invocation: $*" >&2`,
		`exit 1`,
	))
	if err := os.Chmod(cachedMbx, 0o755); err != nil {
		t.Fatalf("make the cached mbx executable: %v", err)
	}
	// The code under test finds these on PATH, so each is a fake command
	// (an executable launcher on Windows); the fake host's shell finds
	// Podman and cloud-init on the same PATH.
	for name, source := range map[string]string{"aws-behavior.py": ec2AWSFixture, "aws-server.py": ec2AWSHTTPFixture} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	credentials := filepath.Join(directory, "credentials")
	config := filepath.Join(directory, "aws-config")
	if err := os.WriteFile(credentials, []byte("[default]\naws_access_key_id = fixture\naws_secret_access_key = fixture-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("[default]\nregion = us-east-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var fixtureLock sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixtureLock.Lock()
		defer fixtureLock.Unlock()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read AWS fixture request: %v", err)
			http.Error(w, "fixture request", 500)
			return
		}
		input, err := json.Marshal(map[string]any{"body": string(body), "headers": map[string]string{
			"Authorization": r.Header.Get("Authorization"), "X-Amz-Target": r.Header.Get("X-Amz-Target"),
		}})
		if err != nil {
			t.Errorf("encode AWS fixture request: %v", err)
			http.Error(w, "fixture request", 500)
			return
		}
		command := exec.Command(core.TestPython(), filepath.Join(bin, "aws-server.py"), bin)
		output, err := core.RunWithInput(command, input)
		if err != nil || !output.Status.Success() {
			t.Errorf("AWS fixture failed: %v\n%s", err, output.Stderr)
			http.Error(w, "fixture failed", 500)
			return
		}
		var response struct {
			Close       bool   `json:"close"`
			Status      int    `json:"status"`
			ContentType string `json:"content_type"`
			Body        string `json:"body"`
		}
		if err := json.Unmarshal(output.Stdout, &response); err != nil {
			t.Errorf("decode AWS fixture response: %v\n%s", err, output.Stdout)
			http.Error(w, "fixture response", 500)
			return
		}
		if response.Close {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("close AWS fixture connection: %v", err)
				return
			}
			if err := conn.Close(); err != nil {
				t.Errorf("close AWS fixture connection: %v", err)
			}
			return
		}
		w.Header().Set("Content-Type", response.ContentType)
		w.WriteHeader(response.Status)
		if _, err := io.WriteString(w, response.Body); err != nil {
			t.Errorf("write AWS fixture response: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	endpoint := server.URL
	ec2InstallPythonFake(t, bin, "podman", ec2PodmanFixture)
	core.InstallScriptOnlyFake(bin, "scp", ec2SCPFixture)
	core.InstallScriptOnlyFake(bin, "ssh", ec2SSHFixture)
	core.InstallScriptOnlyFake(bin, "cloud-init", ec2ScriptLines(`printf 'status: done\n'`))
	paths := []string{bin}
	// The fake host must not find the developer's own mbx (for example
	// in ~/.cargo/bin), which mj refuses to manage; CI has none.
	for _, entry := range filepath.SplitList(os.Getenv("PATH")) {
		if _, err := os.Stat(filepath.Join(entry, "mbx")); err != nil {
			paths = append(paths, entry)
		}
	}
	// The fake host is a POSIX shell here, and its paths are that shell's:
	// on Windows Git's shell spells this machine's paths its own way.
	shellDirectory, err := core.POSIXShellPath(directory)
	if err != nil {
		t.Fatalf("spell %s for the fake host's shell: %v", directory, err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("locate the running test binary: %v", err)
	}
	command := exec.Command(executable, "-test.run=^"+t.Name()+"$", "-test.v", "-test.count=1")
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(key)
		if !strings.HasPrefix(upper, "AWS_") && upper != "HTTP_PROXY" && upper != "HTTPS_PROXY" && upper != "ALL_PROXY" && upper != "NO_PROXY" {
			env = append(env, entry)
		}
	}
	command.Env = append(env,
		"HTTP_PROXY=http://127.0.0.1:1",
		"HTTPS_PROXY=http://127.0.0.1:1",
		"ALL_PROXY=http://127.0.0.1:1",
		"NO_PROXY=127.0.0.1,localhost",
		"AWS_ENDPOINT_URL="+endpoint,
		"AWS_ACCESS_KEY_ID=fixture",
		"AWS_SECRET_ACCESS_KEY=fixture-secret",
		"AWS_REGION=us-east-1",
		"AWS_EC2_METADATA_DISABLED=true",
		"AWS_SHARED_CREDENTIALS_FILE="+credentials,
		"AWS_CONFIG_FILE="+config,
		"MJ_EC2_FIXTURE_CHILD="+directory,
		"MJ_EC2_FIXTURE_SHELL_DIR="+shellDirectory,
		"MJ_CONFIG_DIR="+filepath.Join(directory, "config"),
		"MJ_DATA_DIR="+filepath.Join(directory, "data"),
		"MJ_INSTANCE=ec2-fixture",
		"MJ_WORKER_BINARY="+core.FakeWorkerDispatcher(),
		"MJ_SSH_CONTROL_MASTER=0",
		"PATH="+strings.Join(paths, string(os.PathListSeparator)),
	)
	output, err := ec2Checked(command, nil)
	if err != nil {
		t.Fatalf("the fixture child of %s failed: %v", t.Name(), err)
	}
	// A pattern that matched nothing would pass without running the body.
	if !strings.Contains(string(output.Stdout), "--- PASS: "+t.Name()+" ") {
		t.Fatalf("the fixture child did not run %s\nstdout:\n%s\nstderr:\n%s", t.Name(), output.Stdout, output.Stderr)
	}
	if expectedWarning != "" {
		stderr := string(output.Stderr)
		if !strings.Contains(stderr, expectedWarning) {
			t.Fatalf("stderr lacks %q:\n%s", expectedWarning, stderr)
		}
		if !strings.Contains(stderr, "registry refused the image download") {
			t.Fatalf("stderr lacks the failed download's reason:\n%s", stderr)
		}
	}
	return &output
}

// ec2FixtureDirectory is the temporary directory the parent test made, in
// the child.
func ec2FixtureDirectory(t *testing.T) string {
	t.Helper()
	directory := os.Getenv("MJ_EC2_FIXTURE_CHILD")
	if directory == "" {
		t.Fatal("not running in a fixture child")
	}
	return directory
}

// ec2FixtureCalls returns HTTP operations recorded by the AWS fixture.
func ec2FixtureCalls(t *testing.T, bin string) []jsonvalue.Object {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(bin, "calls"))
	if err != nil {
		t.Fatalf("read the recorded AWS calls: %v", err)
	}
	var calls []jsonvalue.Object
	for _, line := range strings.Split(strings.TrimSuffix(string(body), "\n"), "\n") {
		parsed, err := jsonvalue.Parse([]byte(line))
		if err != nil {
			t.Fatalf("parse the recorded AWS call %q: %v", line, err)
		}
		call, ok := parsed.(jsonvalue.Object)
		if !ok {
			t.Fatalf("recorded AWS call %q is not an object", line)
		}
		calls = append(calls, call)
	}
	return calls
}

// ec2FixtureWrite makes a marker file the AWS fixture looks for.
func ec2FixtureWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o666); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// ec2FixtureRemove deletes a marker file, which must be there.
func ec2FixtureRemove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove %s: %v", path, err)
	}
}

// ec2FixtureExists is whether a file is there.
func ec2FixtureExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ec2FixtureJSON is a JSON file the AWS fixture wrote.
func ec2FixtureJSON(t *testing.T, path string) any {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	value, err := jsonvalue.Parse(body)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return value
}

// ec2Marshal is serde_json::to_vec of a value.
func ec2Marshal(t *testing.T, value any) []byte {
	t.Helper()
	body, err := jsonvalue.Marshal(value)
	if err != nil {
		t.Fatalf("encode %v: %v", value, err)
	}
	return body
}
