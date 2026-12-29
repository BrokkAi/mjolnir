// Port of mj-setup/src/doctor/tests.rs: the SSH connectivity, host limit,
// storage, GitHub access and remote Apple container tests.

package setup

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func f3Remediation(t *testing.T, check DoctorCheck) string {
	t.Helper()
	if check.Remediation == nil {
		t.Fatalf("check has no remediation: %+v", check)
	}
	return *check.Remediation
}

func f3Ptr[T any](value T) *T { return &value }

func f3CheckIDs(checks []DoctorCheck) []string {
	ids := []string{}
	for _, check := range checks {
		ids = append(ids, check.ID)
	}
	return ids
}

func TestHostLimitsSayADropInMayOverrideAnUnreadMaxStartups(t *testing.T) {
	limits := parseHostLimits([]byte("keys.used=10\nkeys.quota=4096\nmaxstartups.unreadable=1\n"))

	if !limits.maxStartupsUnreadable {
		t.Fatal("max_startups_unreadable not set")
	}
	if limits.keyringIsUnderPressure() {
		t.Fatal("keyring under pressure")
	}
	sentence := limits.maxStartupsSentence()
	if !strings.Contains(sentence, "unreadable drop-in") {
		t.Fatal(sentence)
	}
	if strings.Contains(sentence, "10:30") {
		t.Fatal(sentence)
	}

	readableDefault := parseHostLimits([]byte("keys.used=10\nkeys.quota=4096\n"))
	if readableDefault.maxStartupsUnreadable {
		t.Fatal("max_startups_unreadable set")
	}
	if got := readableDefault.maxStartupsSentence(); got != "sshd MaxStartups is not set in sshd_config, so sshd's default applies." {
		t.Fatal(got)
	}

	explicit := parseHostLimits([]byte("maxstartups=10:30:60\n"))
	if got := explicit.maxStartupsSentence(); got != "sshd MaxStartups is 10:30:60." {
		t.Fatal(got)
	}

	empty := parseHostLimits([]byte(""))
	if !empty.isEmpty() {
		t.Fatalf("%+v", empty)
	}
}

// Hard-won: #1019: SSH Podman provisioning failed under load as the host keyring quota filled without a useful warning.
func TestHostLimitsReportPressureWhenKeysReachTheQuota(t *testing.T) {
	limits := parseHostLimits([]byte("keys.used=3300\nkeys.quota=4096\n"))

	if !limits.keyringIsUnderPressure() {
		t.Fatal("keyring not under pressure")
	}
	if got := limits.keyringSentence("dev@example.test"); !strings.Contains(got, "3300 of its 4096") {
		t.Fatal(got)
	}
}

// Hard-won: #1540: mj-made EC2 hosts kept Ubuntu's inotify default, and tests
// starting file watchers failed with EMFILE at about 30 containers.
func TestHostLimitsWarnWhenInotifyInstancesAreLow(t *testing.T) {
	low := parseHostLimits([]byte("keys.used=10\nkeys.quota=4096\ninotify.max_user_instances=128\n"))
	if low.inotifyMaxUserInstances == nil || *low.inotifyMaxUserInstances != 128 {
		t.Fatalf("%v", low.inotifyMaxUserInstances)
	}
	if got := low.inotifySentence("dev@example.test"); !strings.Contains(got, "is 128") {
		t.Fatal(got)
	}
	executor := newFakeExecutor(respond(output(
		"keys.used=10\nkeys.quota=4096\ninotify.max_user_instances=128\nmaxstartups=10:30:100\n",
	)))
	ssh := core.SshTargetFromSshConnection(f3Ptr(sshConnection()))
	check := sshPodmanLimitsCheck("remote-podman", &ssh, executor)
	if check.Status != CheckStatusWarning {
		t.Fatalf("%+v", check)
	}
	if !strings.Contains(check.Detail, "Too many open files") {
		t.Fatal(check.Detail)
	}
	if check.Remediation == nil || !strings.Contains(*check.Remediation, "8192") {
		t.Fatalf("%v", check.Remediation)
	}

	healthy := parseHostLimits([]byte("inotify.max_user_instances=8192\n"))
	if healthy.inotifyMaxUserInstances != nil && *healthy.inotifyMaxUserInstances < inotifyInstancesHealthy {
		t.Fatalf("%v", healthy.inotifyMaxUserInstances)
	}
}

func TestSSHPodmanChecksSkipHostLimitsWhenTheHostIsUnreachable(t *testing.T) {
	executor := newFakeExecutor(respond(failed("dev@example.test: Permission denied (publickey).")))
	config := configWith(targetEntry{"remote", core.TargetTemplateSshPodman{
		SSH:               sshConnection(),
		ContainerTemplate: container("ubuntu:24.04"),
	}})

	checks := sshPodmanChecks(configStatus{Value: &config}, newSSHReachability(executor), executor, false)

	if len(checks) != 1 {
		t.Fatalf("%+v", checks)
	}
	if checks[0].ID != "runtime.ssh-podman:remote" {
		t.Fatal(checks[0].ID)
	}
	if checks[0].Status != CheckStatusFixable {
		t.Fatalf("%+v", checks[0])
	}
	if got := len(executor.seen()); got != 1 {
		t.Fatal(got)
	}
}

// Known enabled, known disabled and unverified user lingering are distinct
// durability states for a remote Podman worker.
func TestSSHPodmanCheckExplainsWhenDurabilityCannotBeVerified(t *testing.T) {
	ssh := core.SshTargetFromSshConnection(f3Ptr(sshConnection()))

	readyExecutor := sshPodmanProbeExecutor(t, lingerProbe{0, "yes\n", ""})
	ready, _ := sshPodmanCheck("remote", &ssh, "ubuntu:24.04", newSSHReachability(readyExecutor), readyExecutor, false)
	if ready.ID != "runtime.ssh-podman:remote" {
		t.Fatal(ready.ID)
	}
	if ready.Title != "Remote Podman for target remote" {
		t.Fatal(ready.Title)
	}
	if ready.Status != CheckStatusReady {
		t.Fatalf("%+v", ready)
	}
	if !strings.Contains(ready.Detail, "Remote rootless Podman 5.4.2") {
		t.Fatal(ready.Detail)
	}
	if !strings.Contains(ready.Detail, "dev@example.test") {
		t.Fatal(ready.Detail)
	}
	commands := readyExecutor.seen()
	if len(commands) != 2 {
		t.Fatal(len(commands))
	}
	if got := commands[0].Args[len(commands[0].Args)-1]; got != "'true'" {
		t.Fatal(got)
	}
	for _, command := range commands[1:] {
		if command.Program != "ssh" {
			t.Fatal(command.Program)
		}
		if !slices.Contains(command.Args, "dev@example.test") {
			t.Fatal(command.Args)
		}
	}
	if !strings.Contains(commands[1].Args[len(commands[1].Args)-1], "loginctl show-user") {
		t.Fatal(commands[1].Args)
	}

	disabledExecutor := sshPodmanProbeExecutor(t, lingerProbe{0, "no\n", ""})
	disabled, _ := sshPodmanCheck("remote", &ssh, "ubuntu:24.04", newSSHReachability(disabledExecutor), disabledExecutor, false)
	if disabled.Status != CheckStatusWarning {
		t.Fatalf("%+v", disabled)
	}
	if !AllReady([]DoctorCheck{disabled}) {
		t.Fatalf("%+v", disabled)
	}
	if !strings.Contains(disabled.Detail, "Podman 5.4.2 is available") {
		t.Fatal(disabled.Detail)
	}
	if !strings.Contains(disabled.Detail, "last SSH connection closes") {
		t.Fatal(disabled.Detail)
	}
	if !strings.Contains(f3Remediation(t, disabled), "sudo loginctl enable-linger") {
		t.Fatal(f3Remediation(t, disabled))
	}

	unknownExecutor := sshPodmanProbeExecutor(t, lingerProbe{127, "", "sh: loginctl: not found\n"})
	unknown, _ := sshPodmanCheck("remote", &ssh, "ubuntu:24.04", newSSHReachability(unknownExecutor), unknownExecutor, false)
	if unknown.Status != CheckStatusWarning {
		t.Fatalf("%+v", unknown)
	}
	if !AllReady([]DoctorCheck{unknown}) {
		t.Fatalf("%+v", unknown)
	}
	for _, expected := range []string{"durability check is unavailable", "may not use systemd", "cannot verify"} {
		if !strings.Contains(unknown.Detail, expected) {
			t.Fatalf("%q: %s", expected, unknown.Detail)
		}
	}
	remediation := f3Remediation(t, unknown)
	if !strings.Contains(remediation, "service manager") {
		t.Fatal(remediation)
	}
	if strings.Contains(remediation, "sudo loginctl enable-linger") {
		t.Fatal(remediation)
	}
}

// Permission denied on the SSH connection probe stops dependent Podman
// probes and reports the shared SSH remediation.
func TestSSHPodmanCheckReportsTheSharedSSHRemediationBeforeProbingPodman(t *testing.T) {
	executor := newFakeExecutor(respond(failed("dev@example.test: Permission denied (publickey).")))

	ssh := core.SshTargetFromSshConnection(f3Ptr(sshConnection()))
	check, _ := sshPodmanCheck("remote", &ssh, "ubuntu:24.04", newSSHReachability(executor), executor, false)

	if check.Status != CheckStatusFixable {
		t.Fatalf("%+v", check)
	}
	if got := f3Remediation(t, check); got != "Install your public key on the host with `ssh-copy-id dev@example.test`." {
		t.Fatal(got)
	}
	if got := len(executor.seen()); got != 1 {
		t.Fatal(got)
	}
}

// precision-3260 had 0 B free for its user while `df` showed ~23 GB "free"
// behind ext4's root reserve. Doctor says so plainly, with the reserve.
// Hard-won: 540c9202: a real full-root incident caused repeated worker replacement attempts while users saw only unreachable.
func TestStorageCheckReportsAFullDiskAndItsRootReserve(t *testing.T) {
	full := output("home=/home/dev\n" +
		"storage=0\t491134172\t467026656\t/\t.local/share/hel/workers\n" +
		"storage=41943040\t976762584\t900000000\t/home/dev/Projects\t/home/dev/Projects\n")
	roomy := output("home=/home/dev\nstorage=41943040\t491134172\t100000000\t/\t/tmp\n")
	executor := newFakeExecutor(respond(full))
	config := sshBareConfig()
	checks := storageChecks(configStatus{Value: &config}, newSSHReachability(executor), executor)
	if len(checks) != 1 {
		t.Fatalf("%+v", checks)
	}
	if checks[0].ID != "storage:ssh:example.test" {
		t.Fatal(checks[0].ID)
	}
	if checks[0].Status != CheckStatusFixable {
		t.Fatalf("%+v", checks[0])
	}
	want := "Disk full on /: /: 0 B free, 24.69 GB reserved for root (full); " +
		"/home/dev/Projects: 42.95 GB free, 35.66 GB reserved for root. " +
		"Mjolnir refuses writes there, and sessions that write there wait instead of restarting."
	if checks[0].Detail != want {
		t.Fatalf("%q\n%q", checks[0].Detail, want)
	}
	// The probe measures the paths Mjolnir writes to on that host.
	probe := executor.seen()[0]
	remote := probe.Args[len(probe.Args)-1]
	for _, path := range []string{
		".local/share/hel/workers",
		".local/share/hel/profiles",
		".cache/mjolnir",
		".cache/mbx",
		"/tmp",
	} {
		if !strings.Contains(remote, path) {
			t.Fatalf("%s in %s", path, remote)
		}
	}

	executor = newFakeExecutor(respond(roomy))
	checks = storageChecks(configStatus{Value: &config}, newSSHReachability(executor), executor)
	if len(checks) == 0 || checks[0].Status != CheckStatusReady {
		t.Fatalf("%+v", checks)
	}
}

// A host that two logins reach is measured through both, and the readings
// merge as the daemon merges them (#3233): bob's Podman storage on /srv of
// its own is checked beside alice's paths, and on `/`, which both measure,
// the login with less room describes it. A connection that fails, or whose
// probe finds no filesystem, is named beside what the others measured, with
// the targets that use it when another connection shares its destination
// but never its `ssh` arguments, which can hold secrets. A connection that
// does not answer is named too. The probes run at once, and their answers are
// read in probe order.
func TestStorageCheckMeasuresEveryConnectionToAHost(t *testing.T) {
	const (
		alice = "alice@example.test"
		bob   = "bob@example.test"
		// alicePort is the route alice-port configures to alice, as the
		// executor tells it apart.
		alicePort = "alice@example.test -p 2222"
	)
	bobTarget := targetEntry{"bob", core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "example.test", User: f3Ptr("bob"), ExtraArgs: []string{}}}}
	alicePortTarget := targetEntry{"alice-port", core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "example.test", User: f3Ptr("alice"), ExtraArgs: []string{"-p", "2222", "-o", "SetEnv=SECRET_TOKEN=s3cr3t"}}, Permissions: core.PermissionModeYolo}}
	roomy := output("home=/home/bob\nstorage=41943040\t100000000\t58056960\t/\t/tmp\n")
	answers := map[string]core.CommandOutput{
		alice: output("home=/home/alice\n" +
			"storage=41943040\t100000000\t58056960\t/\t.local/share/hel/workers\n" +
			"storage=41943040\t100000000\t58056960\t/\t/tmp\n"),
		bob: output("home=/home/bob\n" +
			"storage=40000000\t100000000\t60000000\t/\t/tmp\n" +
			"storage=0\t976762584\t976762584\t/srv\t.local/share/containers\n"),
	}
	stale := failed("df: /srv: Stale file handle")
	unreachable := core.CommandOutput{Status: 255, Stdout: []byte{}, Stderr: []byte("ssh: connect to host example.test port 22: Connection refused")}
	full := "Free at least " + core.FormatBytes(core.WriteReserveBytes) + " on /srv of example.test."
	for _, c := range []struct {
		name string
		// second is the other target on the host, bob unless named.
		second      *targetEntry
		replies     map[string]core.CommandOutput
		status      CheckStatus
		detail      string
		remediation string
	}{
		{"every connection answers", nil, map[string]core.CommandOutput{}, CheckStatusFixable,
			"Disk full on /srv: /: 40.96 GB free; /srv: 0 B free (full). Mjolnir refuses writes there, and sessions that write there wait instead of restarting.",
			full},
		{"one connection fails", nil, map[string]core.CommandOutput{bob: stale}, CheckStatusWarning,
			"/: 42.95 GB free. Could not measure free space through bob@example.test: df: /srv: Stale file handle",
			"Check that `df` runs on the host."},
		{"the first connection fails", nil, map[string]core.CommandOutput{alice: stale}, CheckStatusFixable,
			"Disk full on /srv: /: 40.96 GB free; /srv: 0 B free (full). Mjolnir refuses writes there, and sessions that write there wait instead of restarting. " +
				"Could not measure free space through alice@example.test: df: /srv: Stale file handle",
			full + " Check that `df` runs on the host."},
		{"a connection fails without saying why", nil, map[string]core.CommandOutput{bob: failed("")}, CheckStatusWarning,
			"/: 42.95 GB free. Could not measure free space through bob@example.test: the probe exited with status 1",
			"Check that `df` runs on the host."},
		{"one connection does not answer", nil, map[string]core.CommandOutput{bob: unreachable}, CheckStatusWarning,
			"/: 42.95 GB free. Could not measure free space through bob@example.test: ssh: connect to host example.test port 22: Connection refused",
			"Check that the host is reachable and `df` runs on it."},
		{"the first connection does not answer", nil, map[string]core.CommandOutput{alice: unreachable, bob: roomy}, CheckStatusWarning,
			"/: 42.95 GB free. Could not measure free space through alice@example.test: ssh: connect to host example.test port 22: Connection refused",
			"Check that the host is reachable and `df` runs on it."},
		{"the first connection does not answer and the other's disk is full", nil, map[string]core.CommandOutput{alice: unreachable}, CheckStatusFixable,
			"Disk full on /srv: /: 40.96 GB free; /srv: 0 B free (full). Mjolnir refuses writes there, and sessions that write there wait instead of restarting. " +
				"Could not measure free space through alice@example.test: ssh: connect to host example.test port 22: Connection refused",
			full + " Check that the host is reachable and `df` runs on it."},
		{"every connection fails", nil, map[string]core.CommandOutput{alice: stale, bob: stale}, CheckStatusWarning,
			"Could not measure free space through alice@example.test: df: /srv: Stale file handle; " +
				"Could not measure free space through bob@example.test: df: /srv: Stale file handle",
			"Check that `df` runs on the host."},
		{"a connection finds no filesystem", nil, map[string]core.CommandOutput{alice: output("home=/home/alice\n"), bob: roomy}, CheckStatusWarning,
			"/: 42.95 GB free. Could not measure free space through alice@example.test: The probe reported no filesystem.",
			"Check that `df -Pk` runs on the host."},
		{"a connection that shares a destination fails", &alicePortTarget, map[string]core.CommandOutput{alicePort: stale}, CheckStatusWarning,
			"/: 42.95 GB free. Could not measure free space through alice@example.test (alice-port): df: /srv: Stale file handle",
			"Check that `df` runs on the host."},
		{"the other connection that shares the destination fails", &alicePortTarget, map[string]core.CommandOutput{alice: stale}, CheckStatusWarning,
			"/: 42.95 GB free. Could not measure free space through alice@example.test (alice): df: /srv: Stale file handle",
			"Check that `df` runs on the host."},
	} {
		t.Run(c.name, func(t *testing.T) {
			second, want := bobTarget, []string{alice, bob}
			if c.second != nil {
				second, want = *c.second, []string{alice, alicePort}
			}
			config := configWith(
				targetEntry{"alice", core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "example.test", User: f3Ptr("alice"), ExtraArgs: []string{}}, Permissions: core.PermissionModeYolo}},
				second,
			)
			// Each probe answers only once both have started, so probes
			// run one after another fail.
			var lock sync.Mutex
			var probed []string
			started := make(chan struct{})
			executor := &executorFunc{run: func(command *core.CommandSpec) (core.CommandOutput, error) {
				connection := *command.SSHDestination
				if slices.Contains(command.SSHSession.Target.SSHArgs, "2222") {
					connection += " -p 2222"
				}
				lock.Lock()
				probed = append(probed, connection)
				if len(probed) == len(want) {
					close(started)
				}
				lock.Unlock()
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					return core.CommandOutput{}, errors.New("the probes ran one after another")
				}
				if reply, ok := c.replies[connection]; ok {
					return reply, nil
				}
				return answers[*command.SSHDestination], nil
			}}
			checks := storageChecks(configStatus{Value: &config}, newSSHReachability(executor), executor)
			if slices.Sort(probed); !slices.Equal(probed, want) {
				t.Errorf("probed %v", probed)
			}
			if len(checks) != 1 {
				t.Fatalf("%+v", checks)
			}
			check := checks[0]
			remediation := ""
			if check.Remediation != nil {
				remediation = *check.Remediation
			}
			if check.ID != "storage:ssh:example.test" || check.Status != c.status || check.Detail != c.detail || remediation != c.remediation {
				t.Fatalf("got  %s %s %q %q\nwant %s %q %q", check.ID, check.Status, check.Detail, remediation, c.status, c.detail, c.remediation)
			}
			for _, secret := range []string{"SetEnv", "s3cr3t"} {
				if strings.Contains(check.Detail+check.Title+remediation, secret) {
					t.Fatalf("%q in %+v", secret, check)
				}
			}
		})
	}
}

// Two targets reach alice through different connections (identity keys), each
// probed on its own. The connection that fails is named as unmeasured, and the
// host is still measured through the one that works.
func TestStorageCheckMeasuresAHostThroughItsWorkingConnection(t *testing.T) {
	config := configWith(
		targetEntry{"alice-first", core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "example.test", User: f3Ptr("alice"), ExtraArgs: []string{"-i", "/keys/first"}}, Permissions: core.PermissionModeYolo}},
		targetEntry{"alice-second", core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "example.test", User: f3Ptr("alice"), ExtraArgs: []string{"-i", "/keys/second"}}, Permissions: core.PermissionModeYolo}},
	)
	var lock sync.Mutex
	var probed []string
	executor := &executorFunc{run: func(command *core.CommandSpec) (core.CommandOutput, error) {
		lock.Lock()
		probed = append(probed, strings.Join(command.SSHSession.Target.SSHArgs, " "))
		lock.Unlock()
		if slices.Contains(command.SSHSession.Target.SSHArgs, "/keys/first") {
			return failed("df: /srv: Stale file handle"), nil
		}
		return output("home=/home/alice\nstorage=41943040\t100000000\t58056960\t/\t/tmp\n"), nil
	}}
	checks := storageChecks(configStatus{Value: &config}, newSSHReachability(executor), executor)
	if len(probed) != 2 {
		t.Errorf("probed %v, want both connections", probed)
	}
	if len(checks) != 1 || checks[0].Status != CheckStatusWarning ||
		!strings.HasPrefix(checks[0].Detail, "/: 42.95 GB free. Could not measure free space through alice@example.test (alice-first): df: /srv: Stale file handle") {
		t.Fatalf("%+v", checks)
	}
}

// Doctor decides once per run whether each SSH connection reaches its host,
// and the storage check reads that answer instead of guessing it from the
// storage probe's exit status 255 (#3240). The access checks of two targets
// that share a connection ask `ssh true` once. A target that configures the
// same connection for Windows asks its own question, with its own probe. A
// connection whose access check failed is not probed for free space, so its
// error is not repeated and costs no second probe deadline, but the paths it
// leaves unmeasured keep the check from passing; a host no connection
// reaches gets no storage check. A connection that passed its access check
// and then drops during the storage probe is named, even when every
// connection to the host drops. bob is a Podman target whose Podman check
// fails while SSH works, which says nothing about whether the host answers.
// No other check probes a connection whose access check failed either: each
// one it would have probed says it was not checked and which access check
// failed (#3245).
func TestDoctorJudgesEachSSHConnectionsReachabilityOnce(t *testing.T) {
	const (
		alice = "alice@example.test"
		bob   = "bob@example.test"
		// aliceWindows is the connection alice-windows configures for
		// Windows, as the executor tells it apart.
		aliceWindows = "alice@example.test (windows)"
	)
	timedOut := core.CommandOutput{Status: 255, Stdout: []byte{}, Stderr: []byte("ssh: connect to host example.test port 22: Connection timed out")}
	dropped := core.CommandOutput{Status: 255, Stdout: []byte{}, Stderr: []byte("Connection closed by 192.0.2.7 port 22")}
	roomy := output("home=/home/bob\nstorage=41943040\t100000000\t58056960\t/\t/tmp\n")
	config := "[machines.a]\nkind = \"ssh\"\nhost = \"example.test\"\nuser = \"alice\"\nbuild_cache.remote = \"s3://example-cache\"\n\n" +
		"[machines.b]\nkind = \"ssh\"\nhost = \"example.test\"\nuser = \"bob\"\n\n" +
		"[machines.w]\nkind = \"ssh\"\nhost = \"example.test\"\nuser = \"alice\"\nos = \"windows\"\n\n" +
		"[targets.alice]\nmachine = \"a\"\nkind = \"bare\"\n\n" +
		"[targets.alice-windows]\nmachine = \"w\"\nkind = \"bare\"\n\n" +
		"[targets.alice-podman]\nmachine = \"a\"\nkind = \"podman\"\nimage = \"example.invalid/podman\"\n\n" +
		"[targets.alice-nitro]\nmachine = \"a\"\nkind = \"nitro\"\n\n" +
		"[targets.bob]\nmachine = \"b\"\nkind = \"podman\"\nimage = \"example.invalid/podman\"\n\n" +
		// The Nitro remote build cache check reads a bundle's namespace.
		"[bundles.app]\nprimary_repo = \"app\"\n[[bundles.app.repositories]]\nid = \"app\"\ngithub = \"BrokkAi/mjolnir\"\ndestination = \"app\"\n"
	// The checks that would probe alice's or bob's connection.
	aliceProbed := []string{"build-cache.host:ssh:" + alice, "build-cache.remote:alice-nitro", "git.ssh-bare:alice", "sshd:alice", "sshd:alice-nitro", "sshd:alice-podman", "worker.target:alice"}
	bobProbed := []string{"build-cache.host:ssh:" + bob, "sshd:bob"}
	windowsProbed := []string{"git.ssh-bare:alice-windows", "worker.target:alice-windows"}
	windowsFix := "Verify `ssh alice@example.test git --version` succeeds, then run `" + core.MjCommand("doctor") + "` again."
	const (
		posixName   = "alice@example.test (alice, alice-nitro, alice-podman)"
		windowsName = "alice@example.test (alice-windows)"
	)
	for _, c := range []struct {
		name string
		// unreachable are the connections whose access probe fails.
		unreachable []string
		// storage are the storage probes' answers by connection.
		storage map[string]core.CommandOutput
		// probed are the connections the storage check probes.
		probed []string
		// status is the storage check's, empty for none.
		status      CheckStatus
		detail      string
		remediation string
		// notChecked are the checks that say they probed nothing because
		// an access check failed.
		notChecked []string
	}{
		{"an unreachable connection is not probed again", []string{alice},
			map[string]core.CommandOutput{aliceWindows: failed("Access denied"), bob: roomy}, []string{aliceWindows, bob},
			CheckStatusWarning,
			"/: 42.95 GB free. Free space through " + posixName + " was not measured because its SSH access check failed; " +
				"Could not measure free space through " + windowsName + ": Windows storage login query exited with status 1",
			"Fix the failed SSH access check for this host first. " + windowsFix, aliceProbed},
		{"a Windows login's failure is its own", []string{aliceWindows},
			map[string]core.CommandOutput{alice: roomy, bob: roomy}, []string{alice, bob},
			CheckStatusWarning, "/: 42.95 GB free. Free space through " + windowsName + " was not measured because its SSH access check failed",
			"Fix the failed SSH access check for this host first.", windowsProbed},
		{"every connection drops after its access check", nil,
			map[string]core.CommandOutput{alice: dropped, aliceWindows: dropped, bob: dropped}, []string{alice, aliceWindows, bob},
			CheckStatusWarning,
			"Could not measure free space through " + posixName + ": Connection closed by 192.0.2.7 port 22; " +
				"Could not measure free space through " + windowsName + ": Windows storage login query exited with status 255; " +
				"Could not measure free space through bob@example.test: Connection closed by 192.0.2.7 port 22",
			"Check that the host is reachable and `df` runs on it. " + windowsFix, nil},
		{"one connection drops after its access check", nil,
			map[string]core.CommandOutput{alice: roomy, aliceWindows: dropped, bob: roomy}, []string{alice, aliceWindows, bob},
			CheckStatusWarning,
			"/: 42.95 GB free. Could not measure free space through " + windowsName + ": Windows storage login query exited with status 255",
			windowsFix, nil},
		{"no connection reaches the host", []string{alice, aliceWindows, bob},
			nil, nil, "", "", "", slices.Concat(aliceProbed, windowsProbed, bobProbed)},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			f2ConfigAt(t, config, path)
			var lock sync.Mutex
			var accessed, probed, unreachableProbes []string
			executor := &executorFunc{run: func(command *core.CommandSpec) (core.CommandOutput, error) {
				if command.SSHDestination == nil {
					return failed(""), nil
				}
				destination := *command.SSHDestination
				posix := !command.IsWindowsCommand()
				if !posix {
					destination = aliceWindows
				}
				lock.Lock()
				defer lock.Unlock()
				switch command.Purpose {
				case "verify SSH connectivity":
					accessed = append(accessed, destination)
					if slices.Contains(c.unreachable, destination) {
						return timedOut, nil
					}
					return output(""), nil
				case "measure deployment host free space":
					probed = append(probed, destination)
					return c.storage[destination], nil
				}
				if slices.Contains(c.unreachable, destination) {
					unreachableProbes = append(unreachableProbes, command.Purpose+" through "+destination)
				}
				// A POSIX host says it is one, so the platform probe does
				// not go on to ask whether it is Windows.
				if command.Purpose == "detect target platform" && posix {
					return output("Linux x86_64\n"), nil
				}
				return failed(""), nil
			}}
			checks := RunWithConfigPath(path, executor, targets.ApplePlatform{Kind: targets.ApplePlatformLinux}, DoctorOptions{})
			if slices.Sort(accessed); !slices.Equal(accessed, []string{alice, aliceWindows, bob}) {
				t.Errorf("access probes %v", accessed)
			}
			if slices.Sort(probed); !slices.Equal(probed, c.probed) {
				t.Errorf("storage probes %v, want %v", probed, c.probed)
			}
			if len(unreachableProbes) > 0 {
				t.Errorf("probed connections whose access check failed: %q", unreachableProbes)
			}
			statuses := map[string]CheckStatus{}
			for _, check := range checks {
				statuses[check.ID] = check.Status
			}
			notChecked := []string{}
			for _, check := range checks {
				if !strings.HasPrefix(check.Detail, "Not checked because") {
					continue
				}
				notChecked = append(notChecked, check.ID)
				// A check that probed nothing is not a pass, and every
				// access check it names failed in this run.
				named := strings.Split(check.Detail, "`")
				if check.Status != CheckStatusUnsupported || len(named) < 3 {
					t.Errorf("%s: %s %s", check.ID, check.Status, check.Detail)
				}
				for index := 1; index < len(named); index += 2 {
					if statuses[named[index]] != CheckStatusFixable {
						t.Errorf("%s names %s, which is %q", check.ID, named[index], statuses[named[index]])
					}
				}
			}
			if slices.Sort(notChecked); !slices.Equal(notChecked, slices.Sorted(slices.Values(c.notChecked))) {
				t.Errorf("not checked %q, want %q", notChecked, slices.Sorted(slices.Values(c.notChecked)))
			}
			for _, check := range checks {
				if !strings.HasPrefix(check.ID, "runtime.ssh-") {
					continue
				}
				target := check.ID[strings.Index(check.ID, ":")+1:]
				unreachable := slices.Contains(c.unreachable, map[string]string{"alice": alice, "alice-nitro": alice, "alice-podman": alice, "alice-windows": aliceWindows, "bob": bob}[target])
				if unreachable != strings.Contains(check.Detail, "Connection timed out") || check.Status == CheckStatusReady && target != "alice" && target != "alice-windows" {
					t.Errorf("%s: %s %s", check.ID, check.Status, check.Detail)
				}
			}
			index := slices.IndexFunc(checks, func(check DoctorCheck) bool { return check.ID == "storage:ssh:example.test" })
			if c.status == "" {
				if index >= 0 {
					t.Fatalf("%+v", checks[index])
				}
				return
			}
			if index < 0 {
				t.Fatalf("no storage check for example.test: %v", f3CheckIDs(checks))
			}
			check := checks[index]
			remediation := ""
			if check.Remediation != nil {
				remediation = *check.Remediation
			}
			if check.Status != c.status || check.Detail != c.detail || remediation != c.remediation {
				t.Fatalf("got  %s %q %q\nwant %s %q %q", check.Status, check.Detail, remediation, c.status, c.detail, c.remediation)
			}
		})
	}
}

// A Windows connection is measured in two commands, a login query and one
// batch of Git for Windows' tools whose operands travel on stdin, and its
// failure details carry the exit status, never the host's own output. Paths
// the batch could not measure (a missing drive makes xargs exit 123) are named
// without their paths beside what was measured: a healthy disk is then a
// warning and a full one stays fixable.
func TestDoctorMeasuresAWindowsConnectionThroughGitTools(t *testing.T) {
	const login = "USERPROFILE=C:\\Users\\dev\r\nLOCALAPPDATA=C:\\Users\\dev\\AppData\\Local\r\nTMP=C:\\Windows\\Temp\r\nTEMP=C:\\Windows\\Temp\r\nSYSTEMROOT=C:\\Windows\r\nGIT=C:\\Program Files\\Git\\cmd\\git.exe*C:\\Program Files\\Git\r\n"
	units := utf16.Encode([]rune(login))
	encoded := make([]byte, 0, 2*len(units))
	for _, unit := range units {
		encoded = append(encoded, byte(unit), byte(unit>>8))
	}
	const (
		roomy = "\t2ccca6e200000000\t4096\t124721407\t79885893\t79885893\x00"
		full  = "\t2ccca6e200000000\t4096\t124721407\t0\t0\x00"
		// The unmeasured advice for the connection.
		unmeasuredClause = "Some configured paths through alice@example.test were not measured"
		unmeasuredAdvice = "Check the configured drives and shares under that login."
	)
	for _, c := range []struct {
		name string
		// rows is each measured operand's row; missingD omits the D drive.
		rows     string
		missingD bool
		status   CheckStatus
		// detail and absent are substrings of the detail and remediation.
		detail, absent []string
	}{
		{"every path measures", roomy, false, CheckStatusReady, nil, []string{unmeasuredClause}},
		{"a missing drive leaves the others measured", roomy, true, CheckStatusWarning, []string{"volume 2ccca6e200000000:", " free", unmeasuredClause}, []string{"D:", "git --version"}},
		{"a missing drive does not hide a full disk", full, true, CheckStatusFixable, []string{"Disk full on volume 2ccca6e200000000", "0 B free", unmeasuredClause}, []string{"D:", "git --version"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			f2ConfigAt(t, "[machines.w]\nkind = \"ssh\"\nhost = \"example.test\"\nuser = \"alice\"\nos = \"windows\"\nworkspace_prefix = 'D:\\work'\n\n[targets.w]\nmachine = \"w\"\nkind = \"bare\"\n", path)
			var lock sync.Mutex
			var measured []core.CommandSpec
			executor := &executorFunc{run: func(command *core.CommandSpec) (core.CommandOutput, error) {
				if command.Purpose == "verify SSH connectivity" {
					return output(""), nil
				}
				if command.Purpose != "measure deployment host free space" {
					return failed(""), nil
				}
				lock.Lock()
				defer lock.Unlock()
				measured = append(measured, *command)
				input, ok := command.SensitiveStdin()
				if !ok {
					return core.CommandOutput{Status: 0, Stdout: encoded, Stderr: []byte{}}, nil
				}
				var rows strings.Builder
				status := 0
				for operand := range strings.SplitSeq(strings.TrimSuffix(string(input), "\x00"), "\x00") {
					if c.missingD && strings.HasPrefix(operand, "D:") {
						// stat omits an operand it cannot read, and xargs
						// then exits 123.
						status = 123
						continue
					}
					rows.WriteString(operand + c.rows)
				}
				return core.CommandOutput{Status: status, Stdout: []byte(rows.String()), Stderr: []byte{}}, nil
			}}
			checks := RunWithConfigPath(path, executor, targets.ApplePlatform{Kind: targets.ApplePlatformLinux}, DoctorOptions{})
			index := slices.IndexFunc(checks, func(check DoctorCheck) bool { return check.ID == "storage:ssh:example.test" })
			if index < 0 {
				t.Fatalf("no storage check: %v", f3CheckIDs(checks))
			}
			check := checks[index]
			remediation := ""
			if check.Remediation != nil {
				remediation = *check.Remediation
			}
			if check.Status != c.status {
				t.Fatalf("%s %q %q, want %s", check.Status, check.Detail, remediation, c.status)
			}
			for _, want := range c.detail {
				if !strings.Contains(check.Detail, want) {
					t.Errorf("detail %q lacks %q", check.Detail, want)
				}
			}
			if c.missingD && !strings.Contains(remediation, unmeasuredAdvice) {
				t.Errorf("remediation %q lacks %q", remediation, unmeasuredAdvice)
			}
			for _, unwanted := range c.absent {
				if strings.Contains(check.Detail, unwanted) || strings.Contains(remediation, unwanted) {
					t.Errorf("%q must not appear in %q or %q", unwanted, check.Detail, remediation)
				}
			}
			if len(measured) != 2 {
				t.Fatalf("%d storage commands, want login query and stat batch", len(measured))
			}
			for index := range measured {
				if strings.Contains(strings.Join(measured[index].Args, " "), "mj-storage") {
					t.Fatalf("POSIX probe ran on a Windows connection: %q", measured[index].Args)
				}
			}
		})
	}
}

// Hard-won: 9ef0cd60: a timed-out SSH probe was wrongly diagnosed as a missing OpenSSH installation.
func TestSSHBareCheckProbeTimeoutRecommendsCheckingTheHostIsReachable(t *testing.T) {
	executor := newFakeExecutor(respondErr(&core.CommandTimedOut{
		Program: "ssh",
		Purpose: "verify SSH connectivity",
		Timeout: 15 * time.Second,
	}))

	config := sshBareConfig()
	checks := sshBareChecks(configStatus{Value: &config}, newSSHReachability(executor), executor)

	if checks[0].Status != CheckStatusFixable {
		t.Fatalf("%+v", checks[0])
	}
	remediation := f3Remediation(t, checks[0])
	if !strings.Contains(remediation, "example.test is up and reachable") {
		t.Fatal(remediation)
	}
	if strings.Contains(remediation, "openssh-client") {
		t.Fatal(remediation)
	}
	if !strings.Contains(checks[0].Detail, "did not answer within 15 seconds") {
		t.Fatal(checks[0].Detail)
	}
}

// Hard-won: 9ef0cd60: OpenSSH connection-timeout output was wrongly diagnosed as a missing client instead of an unreachable host.
func TestSSHBareCheckConnectTimeoutRecommendsCheckingTheHostIsReachable(t *testing.T) {
	executor := newFakeExecutor(respond(failed("ssh: connect to host example.test port 22: Connection timed out")))

	config := sshBareConfig()
	checks := sshBareChecks(configStatus{Value: &config}, newSSHReachability(executor), executor)

	remediation := f3Remediation(t, checks[0])
	if !strings.Contains(remediation, "example.test is up and reachable") {
		t.Fatal(remediation)
	}
}

// A host-key mismatch offers key installation only with a fingerprint check.
func TestSSHBareCheckHostKeyFailureRecommendsKeyscanWithAFingerprintCaution(t *testing.T) {
	executor := newFakeExecutor(respond(failed("Host key verification failed.\nNo ECDSA host key is known for example.test")))

	config := sshBareConfig()
	checks := sshBareChecks(configStatus{Value: &config}, newSSHReachability(executor), executor)

	if checks[0].Status != CheckStatusFixable {
		t.Fatalf("%+v", checks[0])
	}
	remediation := f3Remediation(t, checks[0])
	if !strings.Contains(remediation, "ssh-keyscan -H example.test >> ~/.ssh/known_hosts") {
		t.Fatal(remediation)
	}
	if !strings.Contains(remediation, "Verify the fingerprint") {
		t.Fatal(remediation)
	}
}

// An unrecognized SSH result stays visible instead of being misreported as
// a known reachability or installation problem.
func TestSSHBareCheckFallsBackToQuotingAnUnrecognizedSSHFailure(t *testing.T) {
	executor := newFakeExecutor(respond(failed("kex_exchange_identification: read: Connection reset by peer")))

	config := sshBareConfig()
	checks := sshBareChecks(configStatus{Value: &config}, newSSHReachability(executor), executor)

	remediation := f3Remediation(t, checks[0])
	if !strings.Contains(remediation, "Connection reset by peer") {
		t.Fatal(remediation)
	}
	if !strings.Contains(remediation, "Run `ssh dev@example.test true` by hand") {
		t.Fatal(remediation)
	}
}

// An untyped launch failure must not turn into incorrect OpenSSH install
// advice.
func TestSSHBareCheckOtherLaunchFailureFallsBackToRunningSSHByHand(t *testing.T) {
	executor := newFakeExecutor(respondErr(errors.New("operation cancelled while verify SSH connectivity")))

	config := sshBareConfig()
	checks := sshBareChecks(configStatus{Value: &config}, newSSHReachability(executor), executor)

	if checks[0].Status != CheckStatusFixable {
		t.Fatalf("%+v", checks[0])
	}
	remediation := f3Remediation(t, checks[0])
	if !strings.Contains(remediation, "Run `ssh dev@example.test true` by hand") {
		t.Fatal(remediation)
	}
	if strings.Contains(remediation, "openssh-client") {
		t.Fatal(remediation)
	}
}

func TestRemoteAppleContainerCheckReportsAStoppedDaemonAndAPresentImage(t *testing.T) {
	ssh := core.SshTarget{Destination: "dev@mac.example.test", SSHArgs: []string{}}
	ready := newFakeExecutor(
		respond(output("")),
		respond(output("Darwin arm64\n")),
		respond(output("26.1\n")),
		respond(output("container 1.2.3\n")),
		respond(output(`{"status":"running"}`)),
		respond(output("")),
	)
	check := sshAppleContainerCheck("mac-apple", &ssh, "example.invalid/agent:latest", newSSHReachability(ready), ready, false)
	if check.Status != CheckStatusReady {
		t.Fatalf("%+v", check)
	}
	if check.ID != "runtime.ssh-apple-container:mac-apple" {
		t.Fatal(check.ID)
	}
	if !strings.Contains(check.Detail, "1.2.3") {
		t.Fatal(check.Detail)
	}
	if !strings.Contains(check.Detail, "present") {
		t.Fatal(check.Detail)
	}
	for _, command := range ready.seen() {
		if command.Program != "ssh" {
			t.Fatal(command.Program)
		}
	}

	stopped := newFakeExecutor(
		respond(output("")),
		respond(output("Darwin arm64\n")),
		respond(output("26.1\n")),
		respond(output("container 1.2.3\n")),
		respond(core.CommandOutput{Status: 1, Stdout: []byte(`{"status":"unregistered"}`), Stderr: []byte{}}),
	)
	check = sshAppleContainerCheck("mac-apple", &ssh, "example.invalid/agent:latest", newSSHReachability(stopped), stopped, false)
	if check.Status != CheckStatusWarning {
		t.Fatalf("%+v", check)
	}
	if !strings.Contains(check.Detail, "service is stopped") {
		t.Fatal(check.Detail)
	}
	if check.Remediation != nil {
		t.Fatal(*check.Remediation)
	}
	commands := stopped.seen()
	if len(commands) != 5 {
		t.Fatal(len(commands))
	}
	if last := commands[4].Args[len(commands[4].Args)-1]; !strings.HasSuffix(last, "'status' '--format' 'json'") {
		t.Fatal(last)
	}
}

// A host that does not answer has one problem, not two: its GitHub check
// waits for the SSH check to pass, and then runs on the host under the same
// strict host-key checking.
func TestSSHBareGithubCheckRunsOnlyOnAReachableHost(t *testing.T) {
	config := sshBareConfig()
	unreachable := newFakeExecutor(respond(failed("ssh: connect to host example.test port 22: Connection timed out")))
	checks := sshBareChecks(configStatus{Value: &config}, newSSHReachability(unreachable), unreachable)
	if got := f3CheckIDs(checks); !slices.Equal(got, []string{"runtime.ssh-bare:builder"}) {
		t.Fatal(got)
	}

	reachable := newFakeExecutor(
		respond(output("")),
		// Git on the host rewrites neither SSH spelling, so SSH decides.
		respond(output("git@github.com:octocat/hello-world.git")),
		respond(output("ssh://git@github.com/octocat/hello-world.git")),
		respond(failed("Hi octocat! You've successfully authenticated, but GitHub does not provide shell access.")),
	)
	checks = sshBareChecks(configStatus{Value: &config}, newSSHReachability(reachable), reachable)
	if len(checks) < 2 {
		t.Fatalf("%+v", checks)
	}
	if checks[1].ID != "github.ssh-bare:builder" {
		t.Fatal(checks[1].ID)
	}
	if checks[1].Status != CheckStatusReady {
		t.Fatalf("%+v", checks[1])
	}
	commands := reachable.seen()
	if got := commands[3].Args[:2]; !slices.Equal(got, []string{"-o", "StrictHostKeyChecking=yes"}) {
		t.Fatal(got)
	}
	if last := commands[3].Args[len(commands[3].Args)-1]; !strings.Contains(last, "'StrictHostKeyChecking=yes' '-o' 'ConnectTimeout=5' 'git@github.com'") {
		t.Fatalf("%q", commands[3].Args)
	}
}

// Hard-won: e32a6aeef: the default localhost target, not saved in config.toml, got no GitHub check.
func TestTheDefaultLocalTargetGetsAGithubCheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		return
	}
	config := core.DefaultConfig()
	checks := localBareGithubChecks(configStatus{Value: &config}, alwaysFailingExecutor())
	if got := f3CheckIDs(checks); !slices.Equal(got, []string{"github.local-bare:localhost"}) {
		t.Fatal(got)
	}
}

func TestLocalGithubSSHProbeRunsThroughGuard(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "called")
	core.InstallFakeCommand(dir, "ssh", "printf called > \"$MJ_TEST_DOCTOR_SSH_MARKER\"\necho \"Hi octocat! You've successfully authenticated, but GitHub does not provide shell access.\" >&2\nexit 1\n")
	core.InstallFakeCommand(dir, "git", "for last; do :; done\nprintf '%s\\n' \"$last\"\n")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MJ_TEST_DOCTOR_SSH_MARKER", marker)
	config := core.DefaultConfig()
	checks := localBareGithubChecks(configStatus{Value: &config}, core.ProcessExecutor{})
	if len(checks) != 1 || checks[0].ID != "github.local-bare:localhost" || checks[0].Status != CheckStatusReady {
		t.Fatalf("checks=%+v", checks)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("ssh did not run: %v", err)
	}
}

func TestSSHDoctorAdviceNamesInstance(t *testing.T) {
	defer l10n.Configure(string(l10n.Active()))
	ssh := core.SshTargetFromSshConnection(f3Ptr(sshConnection()))
	config := core.DefaultConfig()
	config.Targets["remote"] = core.TargetTemplateSshNitro{SSH: sshConnection(), ContainerTemplate: container("ubuntu:24.04")}
	for _, tc := range []struct{ language, instance, command string }{
		{"en", "", "mj"},
		{"en", "-work", "mj --instance=-work"},
		{"es", "-work", "mj --instance=-work"},
	} {
		t.Run(tc.language+tc.instance, func(t *testing.T) {
			t.Setenv("MJ_INSTANCE", tc.instance)
			l10n.Configure(tc.language)
			probe := MachineProbe{MachineID: "remote", Machine: core.MachineSsh{SSH: sshConnection()},
				Outcome: MachineProbeOutcomeAnswered{Value: []RuntimeProbe{{Kind: RuntimeKindBare, Status: CheckStatusReady}}}}
			if advice := f3Remediation(t, machineRuntimeCheck(probe)); !strings.Contains(advice, "`"+tc.command+"`") {
				t.Errorf("missing dashboard command in %q", advice)
			}
			want := func(text, args string) {
				t.Helper()
				command := "`" + tc.command + " " + args + "`"
				if !strings.Contains(text, command) {
					t.Errorf("missing %q in %q", command, text)
				}
			}
			sshd := newFakeExecutor(respond(output("maxsessions 10\nmaxstartups 10:30:100\n")))
			want(f3Remediation(t, sshdCheck("remote", &ssh, sshd)), "doctor")
			noPassword := f3Exit(128, "", "no password")
			for _, responses := range [][]fakeResponse{
				{f3Rewritten(), f3Unrewritten(), f3Greeting(), noPassword},
				{f3Rewritten(), f3Unrewritten(), f3Denied(), f3Credential()},
				{f3Unrewritten(), f3Unrewritten(), f3Denied(), noPassword},
			} {
				check, _ := f3RunGithubAccess(responses...)
				want(f3Remediation(t, check), "doctor")
			}

			want(notChecked("ds8bit", "offline").Detail, "doctor")
			large := catalogOpenrouter(LargeCatalog + 1)
			want(f3Remediation(t, catalogCheckOf(t, nil, large)), "models --profile ds8bit --unrestricted")
			profile := catalogProfile("missing")
			want(f3Remediation(t, catalogCheck("-work", &profile, &large)), "models --profile=-work --unrestricted")

			podman := sshPodmanProbeExecutor(t, lingerProbe{0, "yes\n", ""})
			ready, _ := sshPodmanCheck("remote", &ssh, "ubuntu:24.04", newSSHReachability(podman), podman, false)
			want(ready.Detail, "doctor --json --smoke")
			limits := newFakeExecutor(respond(output("keys.used=10\nkeys.quota=4096\ninotify.max_user_instances=128\nmaxstartups=10:30:100\n")))
			advice := f3Remediation(t, sshPodmanLimitsCheck("remote", &ssh, limits))
			want(advice, "ec2 create")
			want(advice, "ec2 tune")

			nitro := func(firecracker string, inspect ...fakeResponse) DoctorCheck {
				executor := newFakeExecutor(append([]fakeResponse{respond(output("")), respond(output(nitroReport(49152, firecracker)))}, inspect...)...)
				return sshNitroCheck(&config, "remote", &ssh, newSSHReachability(executor), executor, false)
			}
			want(nitro("1.18.0", respond(output("sha256:0123"))).Detail, "doctor --json --smoke")
			inspectFailure := nitro("1.18.0", respond(failed("inspect failed")))
			want(f3Remediation(t, inspectFailure), "doctor")
			missing := nitro("")
			want(missing.Detail, "ec2 create --runtime nitro")
			want(f3Remediation(t, missing), "ec2 create --runtime nitro")
		})
	}
}
