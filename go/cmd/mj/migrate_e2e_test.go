//go:build unix

// Port of mj-cli/tests/migrate_e2e.rs: `mj migrate` between two isolated
// instances over a real unprivileged sshd.
//
// The tests that Rust compiles only with its `test-hooks` feature run here
// unconditionally: the executable these tests build always carries the
// mjtesthooks tag.

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// noSSHConfig keeps the host's ssh state out of an ssh the fixture runs.
// OpenSSH reads the per-user file from the account's home directory, not from
// $HOME, so a `Host *` rule (User, ProxyJump, ProxyCommand) of whoever runs the
// tests would otherwise apply. An authentication agent inherited through
// SSH_AUTH_SOCK is not offered either: with many keys it would use up sshd's
// MaxAuthTries before OpenSSH tries the fixture's own key.
var noSSHConfig = []string{"-F", "/dev/null", "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none"}

// openSSHQuote is value as one word of OpenSSH's configuration syntax, which
// sshd_config and `ssh -o` both parse: a path with a space would otherwise be
// two words (UserKnownHostsFile takes a list of files). Inside double quotes a
// backslash escapes a quote or a backslash.
func openSSHQuote(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
}

// userKnownHosts is the `ssh -o` option naming the known_hosts file of a
// session that reaches the fixture sshd. The unreachable `.invalid` machines in
// config.toml keep the unquoted form: mj reads their `UserKnownHostsFile=`
// argument itself (to copy it, and to decide a probe is not skipped), and no
// OpenSSH ever opens that file.
func userKnownHosts(path string) string { return "UserKnownHostsFile=" + openSSHQuote(path) }

type sshd struct {
	*groupChild
	directory  string
	key        string
	knownHosts string
	port       int
}

// run is migrate_e2e.rs's run: the command's output, or a test failure.
func run(t testing.TB, command *exec.Cmd) core.ProcessOutput {
	t.Helper()
	output, err := core.RunWithInput(command, nil)
	if err != nil {
		t.Fatalf("run command: %v", err)
	}
	return output
}

func success(t testing.TB, output core.ProcessOutput) {
	t.Helper()
	if !output.Status.Success() {
		t.Fatalf("status: %s\nstdout: %s\nstderr: %s", output.Status, output.Stdout, output.Stderr)
	}
}

// startSshd starts an unprivileged sshd, or skips the test where Rust
// returns None (macOS refusing to run it unprivileged) or where the sshd
// executable is absent.
//
// The port is one a listener held and gave up, so another process can take it
// before sshd binds it. sshd is ready only when its own log says it listens on
// the port, it is still running, and the port accepts a connection: a connect
// alone could reach the other process. A bind collision starts again on a new
// port until the deadline.
func startSshd(t *testing.T) *sshd {
	t.Helper()
	if _, err := os.Stat("/usr/sbin/sshd"); errors.Is(err, os.ErrNotExist) {
		t.Skip("requires /usr/sbin/sshd")
	}
	directory := t.TempDir()
	host := filepath.Join(directory, "host")
	key := filepath.Join(directory, "client")
	for _, path := range []string{host, key} {
		success(t, run(t, newCommand("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", path)))
	}
	authorized := filepath.Join(directory, "authorized_keys")
	publicKey, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authorized, publicKey, 0o666); err != nil {
		t.Fatal(err)
	}
	hostKey, err := os.ReadFile(host + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	knownHosts := filepath.Join(directory, "known_hosts")
	config := filepath.Join(directory, "sshd_config")
	logPath := filepath.Join(directory, "sshd.log")
	deadline := time.Now().Add(10 * time.Second)
	for {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := listener.Addr().(*net.TCPAddr).Port
		_ = listener.Close()
		if err := os.WriteFile(knownHosts, []byte(fmt.Sprintf("[127.0.0.1]:%d %s", port, hostKey)), 0o666); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf("Port %d\nListenAddress 127.0.0.1\nHostKey %s\nPidFile %s\nAuthorizedKeysFile %s\nStrictModes no\nPasswordAuthentication no\nKbdInteractiveAuthentication no\nUsePAM no\nAcceptEnv HOME SESSIONWIKI_DATA MJ_DAEMON_OWNER_PID MJ_CHAOS_ISOLATED MJ_TEST_HOOK MJ_TEST_HOOK_DIR\n",
			port, openSSHQuote(host), openSSHQuote(filepath.Join(directory, "pid")), openSSHQuote(authorized))
		if err := os.WriteFile(config, []byte(body), 0o666); err != nil {
			t.Fatal(err)
		}
		log, err := os.Create(logPath)
		if err != nil {
			t.Fatal(err)
		}
		command := newCommand("/usr/sbin/sshd", "-D", "-e", "-f", config)
		command.Stderr = log
		server := &sshd{groupChild: startGroup(t, command), directory: directory, key: key, knownHosts: knownHosts, port: port}
		listening := fmt.Sprintf("Server listening on 127.0.0.1 port %d.", port)
		retry := false
		for !retry {
			if status := server.tryWait(); status != nil {
				sshdLog, _ := os.ReadFile(logPath)
				collided := strings.Contains(string(sshdLog), "Address already in use") || strings.Contains(string(sshdLog), "Cannot bind any address")
				switch {
				case collided && time.Now().Before(deadline):
					retry = true
					continue
				case runtime.GOOS == "darwin":
					_ = log.Close()
					t.Skipf("unprivileged sshd unavailable: %s: %s", status, sshdLog)
				}
				_ = log.Close()
				t.Fatalf("sshd exited %s: %s", status, sshdLog)
			}
			if sshdLog, _ := os.ReadFile(logPath); strings.Contains(string(sshdLog), listening) {
				if connection, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
					_ = connection.Close()
					t.Cleanup(func() { _ = log.Close() })
					return server
				}
			}
			if !time.Now().Before(deadline) {
				_ = log.Close()
				t.Fatal("sshd did not listen")
			}
			time.Sleep(20 * time.Millisecond)
		}
		_ = log.Close()
	}
}

type world struct {
	t *testing.T
	a *daemonStorage
	b *daemonStorage
	// hooksDir holds the markers the hooks write and wait on.
	hooksDir string
	sshd     *sshd
	// receivers supervises every receiver the destination's launcher runs.
	receivers *receiverControl
	// privateServers is whether each side keeps its store in a PostgreSQL
	// server of its own, as installs do, and not in the tests' server.
	privateServers bool
}

func newWorld(t *testing.T) *world {
	t.Helper()
	return newWorldWith(t, false)
}

func newWorldWith(t *testing.T, privateServers bool) *world {
	t.Helper()
	hooksDir := t.TempDir()
	server := startSshd(t)
	// Each side's storage owns its own root, so one that cannot stop its
	// daemon keeps its directory without holding back the other's removal.
	aroot := newTempRoot(t, "mj-migrate-")
	broot := newTempRoot(t, "mj-migrate-")
	mustMkdirAll(t, filepath.Join(aroot, "config"))
	mustWrite(t, filepath.Join(aroot, "config/config.toml"), []byte("version = 1\n[phone]\nenabled = false\n"), 0o666)
	adata := filepath.Join(aroot, "data")
	aconfig := filepath.Join(aroot, "config")
	bdata := filepath.Join(broot, "data")
	bconfig := filepath.Join(broot, "config")
	// sshd sets HOME from the account database after accepting the client
	// environment. Set it in this temporary launcher before execing the real binary.
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'" }
	launcher := filepath.Join(broot, "receive-mj")
	if err := os.Symlink(core.ScriptOnlyFakeDispatcher(), launcher); err != nil {
		t.Fatal(err)
	}
	a := newDaemonStorage(t, aroot, aconfig, adata)
	b := newDaemonStorage(t, broot, bconfig, bdata)
	a.privateServer, b.privateServer = privateServers, privateServers
	// Every receiver the launcher runs is under the supervisor, this test binary
	// in a mode of its own, which owns the process so the test can kill it
	// without signalling a pid. The control server is created after the
	// destination's storage, so its cleanup runs before the storage is removed.
	receivers := newReceiverControl(t, b)
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mj := quote(mjExecutable(t).executable)
	// sshd passes none of the test's environment on.
	database := ""
	if !privateServers {
		database = "MJ_DATABASE_URL=" + quote(os.Getenv("MJ_TEST_DATABASE_URL"))
	}
	mustWrite(t, filepath.Join(broot, "receive-mj.script"),
		[]byte(fmt.Sprintf("export HOME=%s %s\nexport %s=%s %s=1 %s=%s\nexec %s \"$@\"\n",
			quote(broot), database, receiverControlEnv, quote(receivers.address()), receiverSupervisorEnv, receiverMJEnv, mj, quote(testBinary))), 0o666)
	return &world{t: t, a: a, b: b, hooksDir: hooksDir, sshd: server, receivers: receivers, privateServers: privateServers}
}

func (w *world) wikiDir(destination bool) string {
	root := w.a.path()
	if destination {
		root = w.b.path()
	}
	return filepath.Join(root, "data/sessionwiki")
}

func (w *world) command(destination bool, args ...string) *exec.Cmd {
	root := w.a.path()
	instance := "migration-a"
	if destination {
		root = w.b.path()
		instance = "migration-b"
	}
	command := ownTestDaemons(mjCommand(w.t, append([]string{"--instance", instance}, args...)...))
	agentIsolationUnder(w.t, root).apply(command)
	// AgentIsolation points the XDG directories at `root/data` and
	// `root/config`, which here are the store itself. A daemon that
	// outlives its image refresh delay runs rootless podman, whose
	// storage under `$XDG_DATA_HOME/containers` holds directories this
	// user cannot read, and the migration's walk of the store failed
	// on them with "Permission denied" (seven master CI runs from
	// 2026-11-27, last on 19fe6ee9b). As in a real install, other
	// programs' XDG directories stay beside the store, not inside it.
	setEnv(command, "XDG_DATA_HOME", filepath.Join(root, "xdg/data"))
	setEnv(command, "XDG_CONFIG_HOME", filepath.Join(root, "xdg/config"))
	setEnv(command, "MJ_DATA_DIR", filepath.Join(root, "data"))
	setEnv(command, "MJ_CONFIG_DIR", filepath.Join(root, "config"))
	setEnv(command, "SESSIONWIKI_DATA", w.wikiDir(destination))
	setEnv(command, "MJOLNIR_NO_UPDATE_CHECK", "1")
	if w.privateServers {
		unsetEnv(command, "MJ_DATABASE_URL")
	}
	return command
}

func (w *world) endpoint(destination bool) core.ProcessOutput {
	return run(w.t, w.command(destination, "daemon", "endpoint", "--json"))
}

func (w *world) migrationCommand(extra []string, hook string) *exec.Cmd {
	return w.migrationTo("127.0.0.1", extra, hook)
}

func (w *world) migrationTo(destination string, extra []string, hook string) *exec.Cmd {
	return w.migrationWithSource(destination, extra, hook, true)
}

func (w *world) migrationWithSource(destination string, extra []string, hook string, disconnected bool) *exec.Cmd {
	return w.migrationWithPaths(destination, extra, hook, disconnected, "migration-b",
		filepath.Join(w.b.path(), "data"), filepath.Join(w.b.path(), "config"))
}

func (w *world) migrationWithPaths(destination string, extra []string, hook string, disconnected bool, instance, dataDir, configDir string) *exec.Cmd {
	command := w.command(false)
	command.Args = append(command.Args, "migrate", destination)
	if disconnected {
		command.Args = append(command.Args, "--disconnect-local", "--source-host", "mj-migration-source.invalid")
	}
	command.Args = append(command.Args,
		"--source-machine-id", "migration-source",
		"--dest-instance", instance,
		"--remote-command", filepath.Join(w.b.path(), "receive-mj"),
		"--dest-data-dir", dataDir,
		"--dest-config-dir", configDir)
	// SetEnv takes a word per variable, so each is quoted whole.
	environment := []string{"HOME=" + w.b.path(), "SESSIONWIKI_DATA=" + w.wikiDir(true), fmt.Sprintf("MJ_DAEMON_OWNER_PID=%d", os.Getpid())}
	if hook != "" {
		environment = append(environment, "MJ_CHAOS_ISOLATED=1", "MJ_TEST_HOOK="+hook, "MJ_TEST_HOOK_DIR="+w.hooksDir)
	}
	var setEnv []string
	for _, entry := range environment {
		setEnv = append(setEnv, openSSHQuote(entry))
	}
	for _, arg := range append(slices.Clone(noSSHConfig), []string{
		"-i", w.sshd.key,
		"-p", strconv.Itoa(w.sshd.port),
		"-o", "StrictHostKeyChecking=yes",
		"-o", userKnownHosts(w.sshd.knownHosts),
		"-o", "SetEnv=" + strings.Join(setEnv, " "),
	}...) {
		command.Args = append(command.Args, "--ssh-arg", arg)
	}
	command.Args = append(command.Args, extra...)
	return command
}

func (w *world) migrate(extra ...string) core.ProcessOutput {
	return run(w.t, w.migrationCommand(extra, ""))
}

// storeThere is whether the data directory has a store of its own.
func storeThere(t testing.TB, directory string) bool {
	t.Helper()
	presence, err := store.PresenceIn(directory)
	if err != nil {
		t.Fatal(err)
	}
	return presence != store.PresenceNone
}

func isSymlink(t testing.TB, path string) bool {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode()&os.ModeSymlink != 0
}

func readDirNames(t testing.TB, path string) []string {
	t.Helper()
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func execSQL(t testing.TB, database *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := database.Exec(query, args...); err != nil {
		t.Fatalf("execute %q: %v", query, err)
	}
}

func marshalString(t testing.TB, value any) string {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func seedLocalSessions(t *testing.T, w *world) {
	t.Helper()
	data := filepath.Join(w.a.path(), "data")
	mustMkdirAll(t, data)
	shared := filepath.Join(w.a.path(), ".codex-shared")
	whole := filepath.Join(w.a.path(), ".codex-whole")
	mustMkdirAll(t, shared, whole)
	mustWrite(t, filepath.Join(shared, "auth.json"), []byte(`{"token":"shared"}`), 0o666)
	for _, id := range []string{"linked-auth", "linked-profile"} {
		worker := filepath.Join(data, "workers", id)
		mustMkdirAll(t, worker)
		if id == "linked-auth" {
			mustMkdirAll(t, filepath.Join(worker, "profile"))
			if err := os.Symlink(filepath.Join(shared, "auth.json"), filepath.Join(worker, "profile/auth.json")); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := os.Symlink(whole, filepath.Join(worker, "profile")); err != nil {
				t.Fatal(err)
			}
		}
		session := store.TestSession(id, "bundle")
		session.Checkpoint = nil
		session.TargetTemplateID = "localhost"
		runtimeSettings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
		session.TargetRuntime = &runtimeSettings
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: worker}
		if err := store.SaveSessionTo(filepath.Join(data, "mj.sqlite3"), &session); err != nil {
			t.Fatal(err)
		}
	}
	connection := openStore(t, data)
	if err := store.PinSessionMemoryKeyWith(connection, "linked-auth", "pinned-project-key"); err != nil {
		t.Fatal(err)
	}
}

func seedRichStore(t *testing.T, w *world) {
	t.Helper()
	data := filepath.Join(w.a.path(), "data")
	dbPath := filepath.Join(data, "mj.sqlite3")
	archive := filepath.Join(data, "sessions/archive.hel.zip")
	mustMkdirAll(t, filepath.Dir(archive))
	mustWrite(t, archive, []byte("managed checkpoint fixture"), 0o666)
	suspended := store.TestSession("archived", "bundle")
	suspended.TargetTemplateID = "localhost"
	suspended.Target = nil
	suspended.Checkpoint.ArchivePath = archive
	if err := store.SaveSessionTo(dbPath, &suspended); err != nil {
		t.Fatal(err)
	}
	podman := store.TestSession("podman", "bundle")
	podman.Checkpoint = nil
	podman.TargetTemplateID = "podman"
	podman.Target = core.TargetLocatorLocalPodman{ContainerID: "fixture-container", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	if err := store.SaveSessionTo(dbPath, &podman); err != nil {
		t.Fatal(err)
	}
	db := openStore(t, data)
	placement := store.EnvironmentPlacementFromSession(&podman)
	execSQL(t, db, "INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) VALUES ('fixture-env','podman','reclaimed',$1)", marshalString(t, placement))
	execSQL(t, db, "INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,kind,resource_id,target_template_id) VALUES ('fixture-lease','fixture-env','podman','local-podman','fixture-container','podman')")
	execSQL(t, db, "UPDATE environments SET target_lease_id='fixture-lease' WHERE environment_id='fixture-env'")
	historicalRoot := filepath.Join(data, "workers/historical-worker")
	mustMkdirAll(t, filepath.Join(historicalRoot, "profile"))
	if err := os.Symlink(filepath.Join(w.a.path(), ".codex-shared/auth.json"), filepath.Join(historicalRoot, "profile/auth.json")); err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, "INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,kind,workspace,target_template_id) VALUES ('historical-bare','fixture-env','historical-worker','local-bare',$1,'localhost')", []byte(historicalRoot))
	for _, entry := range [][2]string{{"linked-auth", "completed"}, {"linked-profile", "failed"}} {
		id, phase := entry[0], entry[1]
		target := core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(data, "workers", id)}
		operation := map[string]any{
			"operation_id": "move-" + id, "selection": map[string]any{"session_id": id, "target_template_id": "localhost"},
			"source_profile_id": "codex", "source_target_template_id": "localhost", "source_target": target,
			"source_additional_mounts": []any{}, "destination_target": nil, "configuration_fingerprint": "fixture",
			"source_snapshot": map[string]any{"archive_path": archive, "sha256": strings.Repeat("a", 64)},
			"checkpoint":      suspended.Checkpoint, "queue": "start", "phase": phase,
			"queue_admission_started": false, "queue_admission_finished": false, "cancellation_requested": false,
			"created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z",
		}
		encoded := marshalString(t, operation)
		var parsed core.MoveOperation
		if err := json.Unmarshal([]byte(encoded), &parsed); err != nil {
			t.Fatalf("the move operation fixture is not a MoveOperation: %v", err)
		}
		execSQL(t, db, "INSERT INTO session_moves(session_id,operation_id,operation_json) VALUES ($1,$2,$3)", id, "move-"+id, encoded)
	}
	target := core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(data, "workers/linked-auth")}
	execSQL(t, db, "INSERT INTO worker_restart_intents(session_id,operation_id,target_json,desired_build,phase) VALUES ('linked-auth','fixture-restart',$1,'build','prepared')", marshalString(t, target))
	executeBatch(t, db, `INSERT INTO host_snapshot_cache(session_id,host,sha256,path,written_at) VALUES ('linked-auth','local','a','/a','now');
        INSERT INTO host_container_sizes(host,cpus,memory_bytes) VALUES ('local',1,1) ON CONFLICT (host) DO UPDATE SET cpus = 1, memory_bytes = 1;
        INSERT INTO mount_history(host,source,ordinal) VALUES ('local','\x2F61',0) ON CONFLICT DO NOTHING;
        INSERT INTO detached_drafts(draft_id,workspace_id,session_id,source,owner_pid,saved_at,text,revision) VALUES ('fixture-draft','default','linked-auth','terminal',123,'now','draft',1);`)
	identity := marshalString(t, core.RepositoryIdentityLocal{Root: "/a"})
	execSQL(t, db, "INSERT INTO project_locations(host,directory,checkout_root,repository_root,identity_json,seen_at) VALUES ('local','\\x2F61','\\x2F61','\\x2F61',$1,'now')", identity)
	ec2 := filepath.Join(w.a.path(), "config/ec2/fixture")
	mustMkdirAll(t, ec2)
	mustWrite(t, filepath.Join(ec2, "resources.json"), []byte(`{"state":"active","instance_id":"i-fixture","region":"test-region"}`), 0o666)
	mustWrite(t, filepath.Join(ec2, "key"), []byte("key fixture"), 0o666)
	mustWrite(t, filepath.Join(ec2, "known_hosts"), []byte("known hosts fixture"), 0o666)
}

// Seed a real legacy archive before startup. The destination should receive
// the imported conversation in the main store, never the old index.
func seedMigrationHistory(t *testing.T, w *world) {
	t.Helper()
	path := filepath.Join(w.wikiDir(false), "index.db")
	mustMkdirAll(t, filepath.Dir(path))
	db := openSQLite(t, path)
	executeBatch(t, db, `PRAGMA journal_mode=WAL; CREATE TABLE archive(session_id,path,tool,project,title,started,ended,archived_at,transcript,kind); CREATE TABLE tags(session_id,tag);`)
	execSQL(t, db, `INSERT INTO archive VALUES('retained',?,'mjolnir','local','title',NULL,NULL,'2025-02-01T00:00:00Z','[["user","migrated quokka"]]','main')`, filepath.Join(w.a.path(), "data", "sessions", "retained"))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func assertMigratedHistory(t *testing.T, w *world) {
	t.Helper()
	db := openStore(t, filepath.Join(w.b.path(), "data"))
	if got := queryString(t, db, `SELECT text FROM history_messages WHERE session_id='retained'`); got != "migrated quokka" {
		t.Fatalf("migrated history = %q", got)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestFullMigrationAndDryRunOverRealSshd(t *testing.T) {
	w := newWorld(t)
	seedMigrationHistory(t, w)
	seedLocalSessions(t, w)
	mustMkdirAll(t, filepath.Join(w.a.path(), "personal-profile"))
	mustWrite(t, filepath.Join(w.a.path(), "personal-profile/auth.json"), []byte("profile-secret"), 0o666)
	mustMkdirAll(t, filepath.Join(w.a.path(), "secrets"))
	mustWrite(t, filepath.Join(w.a.path(), "secrets/token"), []byte("github-secret"), 0o666)
	ec2 := filepath.Join(w.a.path(), "config/ec2/fixture")
	mustMkdirAll(t, ec2)
	mustWrite(t, filepath.Join(ec2, "key"), []byte("key fixture"), 0o666)
	mustWrite(t, filepath.Join(ec2, "known_hosts"), []byte("known hosts fixture"), 0o666)
	identity := marshalString(t, filepath.Join(ec2, "key"))
	knownHostsArg := marshalString(t, "UserKnownHostsFile="+filepath.Join(ec2, "known_hosts"))
	mustWrite(t, filepath.Join(w.a.path(), "config/config.toml"), []byte(fmt.Sprintf("version = 1\n[phone]\nenabled = false\n[github]\nsession_token_path = '~/secrets/token'\n[profiles.personal]\nkind = 'codex'\nhome = '~/personal-profile'\n[machines.ec2-box]\nkind = 'ssh'\nhost = 'ec2-box.invalid'\nidentity_file = %s\nextra_args = ['-F', '/dev/null', '-o', %s]\n", identity, knownHostsArg)), 0o666)
	success(t, w.endpoint(false))
	seedRichStore(t, w)
	instanceIdentity, err := os.ReadFile(filepath.Join(w.a.path(), "data/instance-identity"))
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(w.a.path(), "data/custom-user-note.txt"), bytes.Repeat([]byte{42}, 1024*1024+1), 0o666)
	knownHosts := "--source-ssh-arg=UserKnownHostsFile=" + filepath.Join(w.a.path(), "config/ec2/fixture/known_hosts")
	var noConfig []string
	for _, arg := range noSSHConfig {
		noConfig = append(noConfig, "--source-ssh-arg="+arg)
	}
	destinationEntries := readDirNames(t, w.b.path())
	logDir := filepath.Join(w.a.path(), "data/logs")
	logsBefore := readDirNames(t, logDir)
	slices.Sort(logsBefore)
	dry := w.migrate(append([]string{"--dry-run", "--include-history", "--source-ssh-arg=-o", knownHosts}, noConfig...)...)
	success(t, dry)
	stderr := string(dry.Stderr)
	if !strings.Contains(stderr, "Skipping preflight SSH probe for machine ec2-box") {
		t.Fatal(stderr)
	}
	logsAfter := readDirNames(t, logDir)
	slices.Sort(logsAfter)
	if !slices.Equal(logsAfter, logsBefore) {
		t.Fatalf("dry run changed source logs: %v, want %v", logsAfter, logsBefore)
	}
	if !strings.Contains(stderr, fmt.Sprintf("Destination home: %s", w.b.path())) {
		t.Fatal(stderr)
	}
	if exists(filepath.Join(w.b.path(), "data")) {
		t.Fatal("dry run created the destination data directory")
	}
	if exists(filepath.Join(w.b.path(), "config")) {
		t.Fatal("dry run created the destination config directory")
	}
	if entriesAfter := readDirNames(t, w.b.path()); !slices.Equal(entriesAfter, destinationEntries) {
		t.Fatalf("destination entries = %v, want %v", entriesAfter, destinationEntries)
	}
	success(t, w.endpoint(false))
	migration := w.migrate(append([]string{"--include-history", "--source-ssh-arg=-o", knownHosts}, noConfig...)...)
	success(t, migration)
	if !strings.Contains(string(migration.Stderr), "Skipping preflight SSH probe for machine ec2-box") {
		t.Fatal(string(migration.Stderr))
	}
	assertMigratedHistory(t, w)
	if exists(filepath.Join(w.wikiDir(true), "index.db")) {
		t.Fatal("migration copied the legacy index")
	}
	copiedIdentity, err := os.ReadFile(filepath.Join(w.b.path(), "data/instance-identity"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(copiedIdentity, instanceIdentity) {
		t.Fatal("the destination did not keep the source instance identity")
	}
	note, err := os.ReadFile(filepath.Join(w.b.path(), "data/custom-user-note.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(note) != 1024*1024+1 {
		t.Fatalf("copied note length = %d", len(note))
	}
	success(t, w.endpoint(true))
	profileSecret, err := os.ReadFile(filepath.Join(w.b.path(), "personal-profile/auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(profileSecret) != "profile-secret" {
		t.Fatalf("profile secret = %q", profileSecret)
	}
	githubSecret, err := os.ReadFile(filepath.Join(w.b.path(), "secrets/token"))
	if err != nil {
		t.Fatal(err)
	}
	if string(githubSecret) != "github-secret" {
		t.Fatalf("github secret = %q", githubSecret)
	}
	config, err := core.ConfigLoadFrom(filepath.Join(w.b.path(), "config/config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if got := config.Profiles["personal"].Home; got != filepath.Join(w.b.path(), "personal-profile") {
		t.Fatalf("personal profile home = %q", got)
	}
	if got := config.Github.SessionTokenPath; got == nil || *got != filepath.Join(w.b.path(), "secrets/token") {
		t.Fatalf("session token path = %v", got)
	}
	destinationKnownHosts := fmt.Sprintf("UserKnownHostsFile=%s", filepath.Join(w.b.path(), "config/ec2/fixture/known_hosts"))
	thirdHost, ok := config.Machines["ec2-box"].(core.MachineSsh)
	if !ok {
		t.Fatalf("third host must use SSH: %#v", config.Machines["ec2-box"])
	}
	if got := thirdHost.SSH.IdentityFile; got == nil || *got != filepath.Join(w.b.path(), "config/ec2/fixture/key") {
		t.Fatalf("third host identity = %v", got)
	}
	if !slices.Contains(thirdHost.SSH.ExtraArgs, destinationKnownHosts) {
		t.Fatalf("third host args = %v", thirdHost.SSH.ExtraArgs)
	}
	source, ok := config.Machines["migration-source"].(core.MachineSsh)
	if !ok {
		t.Fatalf("source machine must use SSH: %#v", config.Machines["migration-source"])
	}
	if !slices.Contains(source.SSH.ExtraArgs, destinationKnownHosts) {
		t.Fatalf("source machine args = %v", source.SSH.ExtraArgs)
	}
	archived, err := os.ReadFile(filepath.Join(w.b.path(), "data/sessions/archive.hel.zip"))
	if err != nil {
		t.Fatal(err)
	}
	if string(archived) != "managed checkpoint fixture" {
		t.Fatalf("archive = %q", archived)
	}
	for _, name := range []string{"key", "known_hosts", "resources.json"} {
		info, err := os.Stat(filepath.Join(w.b.path(), "config/ec2/fixture", name))
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("destination config/ec2/fixture/%s is not a file: %v", name, err)
		}
	}
	db := openStore(t, filepath.Join(w.b.path(), "data"))
	if leaseKind := queryString(t, db, "SELECT kind FROM environment_workers WHERE lease_id='fixture-lease'"); leaseKind != "ssh-podman" {
		t.Fatalf("lease kind = %q", leaseKind)
	}
	restartTarget := queryString(t, db, "SELECT target_json FROM worker_restart_intents WHERE session_id='linked-auth'")
	if locator, err := core.UnmarshalTargetLocator([]byte(restartTarget)); err != nil {
		t.Fatal(err)
	} else if _, ok := locator.(core.TargetLocatorSshHostBare); !ok {
		t.Fatalf("restart target = %#v", locator)
	}
	var owner sql.NullInt64
	if err := db.QueryRow("SELECT owner_pid FROM detached_drafts WHERE draft_id='fixture-draft'").Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner.Valid {
		t.Fatalf("draft owner = %d, want none", owner.Int64)
	}
	for _, id := range []string{"linked-auth", "linked-profile"} {
		var operation core.MoveOperation
		if err := json.Unmarshal([]byte(queryString(t, db, "SELECT operation_json FROM session_moves WHERE session_id=$1", id)), &operation); err != nil {
			t.Fatal(err)
		}
		if operation.Checkpoint == nil || operation.Checkpoint.ArchivePath != filepath.Join(w.b.path(), "data/sessions/archive.hel.zip") {
			t.Fatalf("%s checkpoint = %+v", id, operation.Checkpoint)
		}
		if operation.SourceSnapshot == nil || operation.SourceSnapshot.ArchivePath != filepath.Join(w.a.path(), "data/sessions/archive.hel.zip") {
			t.Fatalf("%s source snapshot = %+v", id, operation.SourceSnapshot)
		}
	}
	if count := queryInt64(t, db, "SELECT count(*) FROM host_snapshot_cache WHERE host='local'"); count != 0 {
		t.Fatalf("snapshot cache rows for local = %d", count)
	}
	if count := queryInt64(t, db, "SELECT count(*) FROM host_container_sizes WHERE host='mj-migration-source.invalid'"); count != 1 {
		t.Fatalf("container sizes for the old host = %d", count)
	}
	if count := queryInt64(t, db, "SELECT count(*) FROM mount_history WHERE host='mj-migration-source.invalid'"); count != 1 {
		t.Fatalf("mount history for the old host = %d", count)
	}
	if count := queryInt64(t, db, "SELECT count(*) FROM project_locations WHERE host='mj-migration-source.invalid'"); count != 1 {
		t.Fatalf("project locations for the old host = %d", count)
	}
	pinned, err := store.ReadPinnedMemoryKeyWith(db, "linked-auth")
	if err != nil {
		t.Fatal(err)
	}
	if pinned == nil || *pinned != "pinned-project-key" {
		t.Fatalf("pinned memory key = %v", pinned)
	}
	state, err := store.LoadStateWith(db, filepath.Join(w.b.path(), "data/sessions"))
	if err != nil {
		t.Fatal(err)
	}
	linked, ok := state.Sessions.Get("linked-auth")
	if !ok {
		t.Fatal("linked-auth is missing from the destination state")
	}
	if _, ok := linked.Target.(core.TargetLocatorSshHostBare); !ok {
		t.Fatalf("linked-auth target = %#v", linked.Target)
	}
	if isSymlink(t, filepath.Join(w.a.path(), "data/workers/linked-auth/profile/auth.json")) {
		t.Fatal("the source's shared auth file is still a symlink")
	}
	if isSymlink(t, filepath.Join(w.a.path(), "data/workers/historical-worker/profile/auth.json")) {
		t.Fatal("the source's historical auth file is still a symlink")
	}
	if !isSymlink(t, filepath.Join(w.a.path(), "data/workers/linked-profile/profile")) {
		t.Fatal("the source's whole-profile link was replaced")
	}
	if old := w.endpoint(false); old.Status.Success() {
		t.Fatal("source must stay fenced")
	}
}

// An install's sessions are in a PostgreSQL server that Mjolnir runs in the
// data directory. The destination makes one of its own.
func TestMigrationMovesTheSessionsBetweenPrivateServers(t *testing.T) {
	w := newWorldWith(t, true)
	success(t, run(t, w.command(false, "workspaces", "create", "Travelling")))

	// A copy that does not load leaves a database that waits for one. The
	// source goes on, and the other directory can have a store of its own.
	other := filepath.Join(w.b.path(), "other-data")
	otherStorage := newDaemonStorage(t, w.b.path(), filepath.Join(w.b.path(), "other-config"), other)
	otherStorage.privateServer = true
	log := filepath.Join(w.a.path(), "failed-load.log")
	failing := startMigration(t, w.migrationWithPaths("127.0.0.1", nil, "migrate_before_store_load", true, "migration-other", other, otherStorage.config), log)
	marker := filepath.Join(w.hooksDir, "migrate_before_store_load")
	waitForHook(t, failing, marker+".reached", log, "migration exited before the load", "receiver did not reach the load")
	if err := os.Truncate(filepath.Join(other, ".mj-migrate-stage/raw/store/copy"), 1000); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, marker+".continue", []byte("continue"), 0o666)
	if waitChild(t, failing).Success() {
		t.Fatal("half a copy was activated")
	}
	if logged, err := os.ReadFile(log); err != nil || !strings.Contains(string(logged), "load the copied store") {
		t.Fatalf("the migration failed otherwise: %s, %v", logged, err)
	}
	success(t, w.endpoint(false))
	own := setEnv(setEnv(w.command(true, "workspaces", "create", "Own"), "MJ_DATA_DIR", other), "MJ_CONFIG_DIR", otherStorage.config)
	success(t, run(t, own))

	success(t, w.migrate())
	listed := run(t, w.command(true, "workspaces", "list"))
	success(t, listed)
	if !strings.Contains(string(listed.Stdout), "Travelling") {
		t.Fatalf("workspaces of the destination: %s", listed.Stdout)
	}
	status := run(t, w.command(true, "database", "status", "--json"))
	success(t, status)
	if text := string(status.Stdout); !strings.Contains(text, `"private":true`) || !strings.Contains(text, `"fenced":false`) {
		t.Fatalf("the destination's database: %s", text)
	}
	if w.endpoint(false).Status.Success() {
		t.Fatal("the source is not fenced after the cutover")
	}
}

// parseHookPid is the process a test hook's marker names: the hook creates
// the marker before it writes its `pid=<n>\n` record, so a marker that is
// empty, partial or not newline-terminated is not yet a record.
func parseHookPid(body []byte) (int, bool) {
	text, ok := strings.CutSuffix(string(body), "\n")
	if !ok {
		return 0, false
	}
	digits, ok := strings.CutPrefix(text, "pid=")
	if !ok {
		return 0, false
	}
	pid, err := strconv.Atoi(digits)
	return pid, err == nil && pid > 0
}

// waitForHook waits until the hook's marker holds its complete record while
// migration runs, failing with the log of a migration that exits first.
func waitForHook(t testing.TB, migration *groupChild, marker, log, exited, timeout string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		if body, err := os.ReadFile(marker); err == nil {
			if _, complete := parseHookPid(body); complete {
				return
			}
		}
		if status := migration.tryWait(); status != nil {
			logged, _ := os.ReadFile(log)
			t.Fatalf("%s: %s: %s", exited, status, logged)
		}
		if !time.Now().Before(deadline) {
			t.Fatal(timeout)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// supervisorConn is the control connection of one receiver supervisor the
// test granted a start.
type supervisorConn struct {
	conn net.Conn
	// done is closed when the supervisor's side of the connection ends; exited
	// is set before that, and is true only if the supervisor reported the
	// receiver it started gone and reaped.
	done   chan struct{}
	exited bool
}

// receiverControl is the control channel of every receiver the destination's
// launcher runs, each in an ssh session no fixture owns. A receiver runs under
// a supervisor (migrate_receiver_unix_test.go) that starts it only after this
// server grants it, so the grant is the one decision and it is made here: a
// supervisor that sshd launches late finds the listener closed, or is refused,
// and never starts a receiver. The test kills a receiver by asking over the
// connection and learns it is gone when the supervisor answers, so nothing
// signals a pid. Every supervisor answers as its last act, a receiver that
// exited by itself included.
type receiverControl struct {
	storage  *daemonStorage
	listener net.Listener
	// accepted is closed when the accept loop has returned.
	accepted chan struct{}

	mu          sync.Mutex
	closed      bool
	supervisors []*supervisorConn
}

// newReceiverControl opens the control channel for the receivers that work in
// storage. It is registered for cleanup here, so create it after the storage:
// the cleanup then runs after the migrations' (the process groups that hold the
// ssh sessions) and before the storage is removed. It closes the listener
// first, so no receiver starts from then on, and then kills and confirms every
// receiver that did start. The storage is kept when one cannot be confirmed
// gone, since it may still be writing there.
func newReceiverControl(t *testing.T, storage *daemonStorage) *receiverControl {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &receiverControl{storage: storage, listener: listener, accepted: make(chan struct{})}
	go r.acceptLoop(t)
	t.Cleanup(func() { r.teardown(t) })
	return r
}

func (r *receiverControl) address() string { return r.listener.Addr().String() }

// acceptLoop grants each supervisor a start while the channel is open. Granting
// and registering happen under the lock teardown takes to close the channel, so
// a supervisor is either registered before teardown snapshots them or refused.
func (r *receiverControl) acceptLoop(t testing.TB) {
	defer close(r.accepted)
	for {
		conn, err := r.listener.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				t.Errorf("receiver control: accept: %v", err)
			}
			return
		}
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			_ = conn.Close()
			continue
		}
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := conn.Write([]byte{controlGo}); err != nil {
			r.mu.Unlock()
			_ = conn.Close()
			continue
		}
		supervisor := &supervisorConn{conn: conn, done: make(chan struct{})}
		r.supervisors = append(r.supervisors, supervisor)
		r.mu.Unlock()
		go func() {
			defer close(supervisor.done)
			defer func() { _ = conn.Close() }()
			// The supervisor says it is done as its last act; an end of the
			// stream without it is not a confirmation.
			var reply [1]byte
			if _, err := io.ReadFull(conn, reply[:]); err == nil && reply[0] == controlDone {
				supervisor.exited = true
			}
		}()
	}
}

// stop kills the receivers behind the supervisors that are still running and
// waits until every one of them has reported its receiver gone and reaped,
// those that had finished before included.
func (r *receiverControl) stop(supervisors []*supervisorConn) error {
	var failures []error
	// One context for every supervisor: once it expires each wait below sees it.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, supervisor := range supervisors {
		select {
		case <-supervisor.done:
		default:
			_ = supervisor.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			_, _ = supervisor.conn.Write([]byte{controlKill})
		}
	}
	for _, supervisor := range supervisors {
		select {
		case <-supervisor.done:
			if !supervisor.exited {
				failures = append(failures, errors.New("a receiver supervisor ended without confirming its receiver exited"))
			}
		case <-ctx.Done():
			failures = append(failures, errors.New("a receiver did not exit after it was asked to"))
		}
	}
	return errors.Join(failures...)
}

// snapshot is every supervisor granted so far, and those among them still
// running.
func (r *receiverControl) snapshot() (all, running []*supervisorConn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, supervisor := range r.supervisors {
		select {
		case <-supervisor.done:
		default:
			running = append(running, supervisor)
		}
	}
	return slices.Clone(r.supervisors), running
}

// kill crashes the receiver where a hook has paused it, as the test does to a
// destination dying mid-migration. The channel stays open for the retries that
// follow. A hook that never paused a receiver fails the test.
func (r *receiverControl) kill(t testing.TB) {
	t.Helper()
	_, running := r.snapshot()
	if len(running) == 0 {
		t.Fatal("no receiver is running to kill")
	}
	if err := r.stop(running); err != nil {
		t.Fatal(err)
	}
}

// stopRunning confirms every receiver started so far is gone, killing any that
// still runs, for a test that ended its migration from the source side. The
// channel stays open for the retry.
func (r *receiverControl) stopRunning(t testing.TB) {
	t.Helper()
	all, _ := r.snapshot()
	if err := r.stop(all); err != nil {
		t.Errorf("reap the receivers: %v", err)
		r.storage.retainRoot("a receiver could not be confirmed gone")
		t.FailNow()
	}
}

// teardown is the cleanup: it closes the channel for good, then kills and
// confirms every receiver that started.
func (r *receiverControl) teardown(t testing.TB) {
	r.mu.Lock()
	r.closed = true
	_ = r.listener.Close()
	r.mu.Unlock()
	<-r.accepted
	all, _ := r.snapshot()
	if err := r.stop(all); err != nil {
		t.Errorf("reap the receivers: %v", err)
		r.storage.retainRoot("a receiver could not be confirmed gone")
	}
}

// startLockNotice is what a client prints once it has waited out
// startNoticeDelay for the daemon startup lock another client holds.
const startLockNotice = "waiting for another client to finish the daemon handoff"

// waitForStartLockNotice waits until the client says, on its stderr, that it
// is blocked on the startup lock: the evidence that it reached the lock, which
// a fixed sleep cannot give. The notice comes after the client's own delay
// (8 seconds), and a client that exits first fails the test with its output.
func waitForStartLockNotice(t testing.TB, client *groupChild, log string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		logged, _ := os.ReadFile(log)
		if strings.Contains(string(logged), startLockNotice) {
			return
		}
		if status := client.tryWait(); status != nil {
			t.Fatalf("B client must wait for the start lock, but exited %s: %s", status, logged)
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("B client did not report waiting for the start lock: %s", logged)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitChild waits up to 30 seconds for the child to finish.
func waitChild(t testing.TB, c *groupChild) *groupStatus {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if status := c.tryWait(); status != nil {
			return status
		}
		if !time.Now().Before(deadline) {
			t.Fatal("child did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// startMigration starts command in its own process group with its output in
// log (stdout discarded), as the Rust fixtures spawn a migration.
func startMigration(t testing.TB, command *exec.Cmd, log string) *groupChild {
	t.Helper()
	file, err := os.Create(log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	command.Stderr = file
	return startGroup(t, command)
}

func withHook(command *exec.Cmd, name, directory string) *exec.Cmd {
	setEnv(command, "MJ_CHAOS_ISOLATED", "1")
	setEnv(command, "MJ_TEST_HOOK", name)
	setEnv(command, "MJ_TEST_HOOK_DIR", directory)
	return command
}

func TestEmptyDestinationResumesOnlyMatchingMigrationFence(t *testing.T) {
	w := newWorld(t)
	success(t, w.endpoint(false))
	sourceDB := filepath.Join(w.a.path(), "data/mj.sqlite3")
	for _, entry := range [][2]string{{"other-host", "mj migrate"}, {"127.0.0.1", "manual"}} {
		destination, note := entry[0], entry[1]
		success(t, run(t, w.command(false, "daemon", "fence", "--to", destination, "--note", note)))
		fence, err := store.ReadStoreFenceFile(sourceDB)
		if err != nil || fence == nil {
			t.Fatalf("read the source fence: %v, %v", fence, err)
		}
		if result := w.migrate(); result.Status.Success() {
			t.Fatal("unrelated fence must be refused")
		}
		after, err := store.ReadStoreFenceFile(sourceDB)
		if err != nil || after == nil {
			t.Fatalf("read the source fence: %v, %v", after, err)
		}
		if !after.MatchesSnapshot(fence) {
			t.Fatal("the refusal changed the source fence")
		}
		if storeThere(t, filepath.Join(w.b.path(), "data")) {
			t.Fatal("the refusal created the destination database")
		}
	}
	success(t, run(t, w.command(false, "daemon", "unfence")))
	success(t, w.endpoint(false))
	hooks := w.hooksDir
	log := filepath.Join(w.a.path(), "fenced-migration.log")
	// The destination receiver runs in an ssh session of its own, which killing
	// the migration does not end. The retry starts only once the supervisor
	// has confirmed the receiver gone and its lock released.
	migration := startMigration(t, withHook(w.migrationCommand(nil, ""), "migrate_after_fence", hooks), log)
	marker := filepath.Join(hooks, "migrate_after_fence.reached")
	waitForHook(t, migration, marker, log, "migration exited before fencing", "migration did not fence source")
	migration.killGroup()
	if waitChild(t, migration).Success() {
		t.Fatal("the killed migration succeeded")
	}
	w.receivers.stopRunning(t)
	stage := filepath.Join(w.b.path(), "data/.mj-migrate-stage")
	idBytes, err := os.ReadFile(filepath.Join(stage, "stage-id"))
	if err != nil {
		t.Fatal(err)
	}
	id := string(idBytes)
	if len(id) != 32 {
		t.Fatalf("stage id %q is not 32 bytes", id)
	}
	fence, err := store.ReadStoreFenceFile(sourceDB)
	if err != nil || fence == nil {
		t.Fatalf("read the source fence: %v, %v", fence, err)
	}
	if fence.Note == nil || *fence.Note != "mj migrate stage="+id {
		t.Fatalf("fence note = %v", fence.Note)
	}
	if exists(filepath.Join(stage, "publication.json")) {
		t.Fatal("the killed migration had published")
	}

	otherData := filepath.Join(w.b.path(), "other-data")
	otherConfig := filepath.Join(w.b.path(), "other-config")
	otherMigration := func() *exec.Cmd {
		return w.migrationWithPaths("127.0.0.1", nil, "", true, "migration-other", otherData, otherConfig)
	}
	if refusal := run(t, otherMigration()); refusal.Status.Success() {
		t.Fatal("empty second destination must be refused")
	}
	if exists(otherData) {
		t.Fatal("the refused migration created the second data directory")
	}
	if exists(otherConfig) {
		t.Fatal("the refused migration created the second config directory")
	}
	otherID := filepath.Join(otherData, ".mj-migrate-stage/stage-id")
	mustMkdirAll(t, filepath.Dir(otherID))
	mustWrite(t, otherID, []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), 0o666)
	if got, err := os.ReadFile(otherID); err != nil || string(got) == id {
		t.Fatalf("the other stage id equals the first: %q, %v", got, err)
	}
	if refusal := run(t, otherMigration()); refusal.Status.Success() {
		t.Fatal("different staging identity must be refused")
	}
	if got, err := os.ReadFile(otherID); err != nil || string(got) != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("the other stage id changed: %q, %v", got, err)
	}
	if storeThere(t, otherData) {
		t.Fatal("the refused migration created the second database")
	}
	after, err := store.ReadStoreFenceFile(sourceDB)
	if err != nil || after == nil {
		t.Fatalf("read the source fence: %v, %v", after, err)
	}
	if !after.MatchesSnapshot(fence) {
		t.Fatal("the refusals changed the source fence")
	}

	result := w.migrate()
	success(t, result)
	if !strings.Contains(string(result.Stderr), "resuming cutover") {
		t.Fatal(string(result.Stderr))
	}
	success(t, w.endpoint(true))
	if w.endpoint(false).Status.Success() {
		t.Fatal("the source is not fenced after the cutover")
	}
	if refusal := run(t, otherMigration()); refusal.Status.Success() {
		t.Fatal("the activated source must not be migrated to a second destination")
	}
	if storeThere(t, otherData) {
		t.Fatal("the refused migration created the second database")
	}
}

func TestActivatedPublicationResumesWithEmbeddedHistory(t *testing.T) {
	w := newWorld(t)
	seedMigrationHistory(t, w)
	success(t, w.endpoint(false))
	hooks := w.hooksDir
	log := filepath.Join(w.a.path(), "wiki-migration-test.log")
	migration := startMigration(t, w.migrationCommand([]string{"--include-history"}, "migrate_before_activation"), log)
	marker := filepath.Join(hooks, "migrate_before_activation.reached")
	waitForHook(t, migration, marker, log, "migration exited before activation", "receiver did not reach activation")
	w.receivers.kill(t)
	if waitChild(t, migration).Success() {
		t.Fatal("the migration succeeded after its receiver was killed")
	}

	destDB := filepath.Join(w.b.path(), "data/mj.sqlite3")
	fence, err := store.ReadStoreFenceFile(destDB)
	if err != nil || fence == nil {
		t.Fatalf("read the destination fence: %v, %v", fence, err)
	}
	if err := store.ClearStoreFenceFile(destDB, fence); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(w.b.path(), "data/.mj-migrate-stage")
	if !exists(filepath.Join(stage, "publication.json")) {
		t.Fatal("the killed migration left no publication")
	}
	result := w.migrate("--include-history")
	success(t, result)
	if exists(stage) {
		t.Fatal("the resumed migration kept its stage")
	}
	success(t, w.endpoint(true))
	if w.endpoint(false).Status.Success() {
		t.Fatal("the source is not fenced after the cutover")
	}
	assertMigratedHistory(t, w)
}

func TestCrashWindowsAndCompetingBAutostarter(t *testing.T) {
	for _, hook := range []string{"migrate_before_store_load", "migrate_before_dependencies", "migrate_before_activation"} {
		func() {
			w := newWorld(t)
			success(t, w.endpoint(false))
			hooks := w.hooksDir
			log := filepath.Join(w.a.path(), "migration-test.log")
			migration := startMigration(t, w.migrationCommand(nil, hook), log)
			marker := filepath.Join(hooks, hook+".reached")
			waitForHook(t, migration, marker, log, "migration exited before "+hook, "receiver did not reach "+hook)
			var competing *groupChild
			if hook == "migrate_before_activation" {
				command := w.command(true, "daemon", "endpoint", "--json")
				competingLog := filepath.Join(w.a.path(), "competing-test.log")
				competingStderr, err := os.Create(competingLog)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = competingStderr.Close() })
				command.Stderr = competingStderr
				competing = startGroup(t, command)
				waitForStartLockNotice(t, competing, competingLog)
				if exists(filepath.Join(w.b.path(), "data/daemon.json")) {
					t.Fatal("B client published a daemon during the migration")
				}
			} else {
				fence, err := store.ReadStoreFenceFile(filepath.Join(w.b.path(), "data/mj.sqlite3"))
				if err != nil || (fence != nil) != (hook == "migrate_before_dependencies") {
					t.Fatalf("%s: the destination's fence is %v, %v", hook, fence, err)
				}
			}
			w.receivers.kill(t)
			if waitChild(t, migration).Success() {
				t.Fatal("the migration succeeded after its receiver was killed")
			}
			if competing != nil {
				if waitChild(t, competing).Success() {
					t.Fatal("B client must refuse the fenced store")
				}
				if exists(filepath.Join(w.b.path(), "data/daemon.json")) {
					t.Fatal("B client published a daemon for the fenced store")
				}
			}
			if w.endpoint(false).Status.Success() {
				t.Fatal("A must stay fenced")
			}
			if hook == "migrate_before_activation" {
				config := filepath.Join(w.b.path(), "config/config.toml")
				saved := filepath.Join(w.b.path(), "original-config")
				if err := os.Rename(config, saved); err != nil {
					t.Fatal(err)
				}
				mustWrite(t, config, []byte("external replacement"), 0o666)
				if refusal := w.migrate("--dry-run"); refusal.Status.Success() {
					t.Fatal("an externally replaced destination must be refused")
				}
				if got, err := os.ReadFile(config); err != nil || string(got) != "external replacement" {
					t.Fatalf("the refusal changed the replaced config: %q, %v", got, err)
				}
				if err := os.Remove(config); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(saved, config); err != nil {
					t.Fatal(err)
				}
			}
			success(t, w.migrate())
			success(t, w.endpoint(true))
			if w.endpoint(false).Status.Success() {
				t.Fatal("the source is not fenced after the cutover")
			}
		}()
	}
}

func TestMigrationIgnoresLockedLegacyIndex(t *testing.T) {
	w := newWorld(t)
	seedMigrationHistory(t, w)
	success(t, w.endpoint(false))
	mustWrite(t, filepath.Join(w.wikiDir(false), "index.db.bak-v1"), []byte("source backup"), 0600)
	mustMkdirAll(t, w.wikiDir(true))
	locked := openSQLite(t, filepath.Join(w.wikiDir(true), "index.db"))
	executeBatch(t, locked, "CREATE TABLE marker(value TEXT); INSERT INTO marker VALUES ('destination-data'); BEGIN EXCLUSIVE")
	success(t, w.migrate("--include-history", "--overwrite-history", "--no-start"))
	executeBatch(t, locked, "ROLLBACK")
	if err := locked.Close(); err != nil {
		t.Fatal(err)
	}
	assertMigratedHistory(t, w)
	if exists(filepath.Join(w.wikiDir(true), "index.db.bak-v1")) {
		t.Fatal("copied legacy index backup")
	}
	db := openSQLite(t, filepath.Join(w.wikiDir(true), "index.db"))
	if marker := queryString(t, db, "SELECT value FROM marker"); marker != "destination-data" {
		t.Fatalf("destination index changed: %s", marker)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRollbackAndDestinationRefusals(t *testing.T) {
	w := newWorld(t)
	success(t, w.endpoint(false))
	mustMkdirAll(t, filepath.Join(w.b.path(), "config"))
	existing := filepath.Join(w.b.path(), "config/config.toml")
	mustWrite(t, existing, []byte("leave me alone"), 0o666)
	output := w.migrate("--dry-run")
	if output.Status.Success() {
		t.Fatal("a destination with a config was accepted")
	}
	if !strings.Contains(string(output.Stderr), "--dest-instance") {
		t.Fatal(string(output.Stderr))
	}
	if got, err := os.ReadFile(existing); err != nil || string(got) != "leave me alone" {
		t.Fatalf("the refusal changed the config: %q, %v", got, err)
	}
	if err := os.Remove(existing); err != nil {
		t.Fatal(err)
	}
	mustMkdirAll(t, filepath.Join(w.b.path(), "data"))
	existingDB := filepath.Join(w.b.path(), "data/mj.sqlite3")
	mustWrite(t, existingDB, []byte("existing database"), 0o666)
	output = w.migrate("--dry-run")
	if output.Status.Success() {
		t.Fatal("a destination with a database was accepted")
	}
	if !strings.Contains(string(output.Stderr), "--dest-instance") {
		t.Fatal(string(output.Stderr))
	}
	if got, err := os.ReadFile(existingDB); err != nil || string(got) != "existing database" {
		t.Fatalf("the refusal changed the database: %q, %v", got, err)
	}
	success(t, w.endpoint(false))

	w = newWorld(t)
	mustMkdirAll(t, filepath.Join(w.a.path(), "personal-profile"))
	mustWrite(t, filepath.Join(w.a.path(), "personal-profile/auth.json"), []byte("source"), 0o666)
	mustWrite(t, filepath.Join(w.a.path(), "config/config.toml"), []byte("version = 1\n[phone]\nenabled = false\n[profiles.personal]\nkind = 'codex'\nhome = '~/personal-profile'\n"), 0o666)
	success(t, w.endpoint(false))
	mustMkdirAll(t, filepath.Join(w.b.path(), "personal-profile"))
	collision := filepath.Join(w.b.path(), "personal-profile/auth.json")
	mustWrite(t, collision, []byte("destination"), 0o666)
	output = w.migrate("--dry-run")
	if output.Status.Success() {
		t.Fatal("a colliding destination profile was accepted")
	}
	if !strings.Contains(string(output.Stderr), "already exists") {
		t.Fatal(string(output.Stderr))
	}
	if got, err := os.ReadFile(collision); err != nil || string(got) != "destination" {
		t.Fatalf("the refusal changed the profile: %q, %v", got, err)
	}
	success(t, w.endpoint(false))
}

// Dry-run SSH probes must not create cache or known-hosts files on the destination.
func TestDryRunSourceProbeKeepsDestinationUntouched(t *testing.T) {
	w := newWorld(t)
	success(t, w.endpoint(false))
	knownHosts := w.sshd.knownHosts
	command := w.command(false, "migrate", "127.0.0.1", "--dry-run", "--source-host", "127.0.0.1",
		"--source-machine-id", "probe-source", "--dest-instance", "migration-b", "--remote-command",
		filepath.Join(w.b.path(), "receive-mj"),
		"--dest-data-dir", filepath.Join(w.b.path(), "data"),
		"--dest-config-dir", filepath.Join(w.b.path(), "config"))
	for _, arg := range append(slices.Clone(noSSHConfig), "-i", w.sshd.key, "-p", strconv.Itoa(w.sshd.port), "-o", "StrictHostKeyChecking=yes", "-o", userKnownHosts(knownHosts)) {
		command.Args = append(command.Args, "--ssh-arg", arg)
	}
	for _, arg := range append(slices.Clone(noSSHConfig), "-i", w.sshd.key, "-p", strconv.Itoa(w.sshd.port), "-o", userKnownHosts(knownHosts)) {
		command.Args = append(command.Args, "--source-ssh-arg", arg)
	}
	success(t, run(t, command))
	if exists(filepath.Join(w.b.path(), "data")) {
		t.Fatal("dry-run created destination data")
	}
	if exists(filepath.Join(w.b.path(), "config")) {
		t.Fatal("dry-run created destination config")
	}
	// An actual migration honors an explicit SSH policy supplied by the user.
	command = w.command(false, "migrate", "127.0.0.1", "--source-host", "127.0.0.1",
		"--source-machine-id", "probe-source", "--dest-instance", "migration-b", "--no-start", "--remote-command",
		filepath.Join(w.b.path(), "receive-mj"),
		"--dest-data-dir", filepath.Join(w.b.path(), "data"),
		"--dest-config-dir", filepath.Join(w.b.path(), "config"))
	for _, arg := range append(slices.Clone(noSSHConfig), "-i", w.sshd.key, "-p", strconv.Itoa(w.sshd.port), "-o", userKnownHosts(knownHosts)) {
		command.Args = append(command.Args, "--ssh-arg", arg)
	}
	for _, arg := range append(slices.Clone(noSSHConfig), "-i", w.sshd.key, "-p", strconv.Itoa(w.sshd.port), "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null") {
		command.Args = append(command.Args, "--source-ssh-arg", arg)
	}
	success(t, run(t, command))
	if !storeThere(t, filepath.Join(w.b.path(), "data")) {
		t.Fatal("the migration created no destination database")
	}
	if exists(filepath.Join(w.b.path(), "data/daemon.json")) {
		t.Fatal("--no-start started a destination daemon")
	}
}

func TestConfigChangeDuringPresyncRollsBackSource(t *testing.T) {
	w := newWorld(t)
	seedLocalSessions(t, w)
	success(t, w.endpoint(false))
	hooks := w.hooksDir
	logPath := filepath.Join(w.a.path(), "config-change.log")
	migration := startMigration(t, withHook(w.migrationCommand(nil, ""), "migrate_after_phase1", hooks), logPath)
	reached := filepath.Join(hooks, "migrate_after_phase1.reached")
	waitForHook(t, migration, reached, logPath, "migration exited before phase 1 hook", "migration did not reach phase 1 hook")
	config := filepath.Join(w.a.path(), "config/config.toml")
	contents, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	contents = append(contents, "\n# changed while migration was syncing\n"...)
	mustWrite(t, config, contents, 0o666)
	mustWrite(t, filepath.Join(hooks, "migrate_after_phase1.continue"), []byte("continue"), 0o666)
	if waitChild(t, migration).Success() {
		t.Fatal("the migration succeeded after the config changed")
	}
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "config.toml changed during Phase 1 pre-sync") {
		t.Fatal(string(log))
	}
	if storeThere(t, filepath.Join(w.b.path(), "data")) {
		t.Fatal("the rolled-back migration created the destination database")
	}
	if !isSymlink(t, filepath.Join(w.a.path(), "data/workers/linked-auth/profile/auth.json")) {
		t.Fatal("the rollback left the source's shared auth file replaced")
	}
	success(t, w.endpoint(false))
}

func TestLocalSessionAppearingDuringPresyncRequiresSourceProbe(t *testing.T) {
	w := newWorld(t)
	key := filepath.Join(w.a.path(), "config/remote-key")
	mustWrite(t, key, []byte("fixture key"), 0o666)
	config := fmt.Sprintf("version = %d\n[phone]\nenabled = false\n[machines.remote]\nkind = 'ssh'\nhost = 'remote.invalid'\nidentity_file = %s\n", core.ConfigVersion, marshalString(t, key))
	for _, name := range []string{"localhost", "podman", "docker", "apple-container"} {
		config += fmt.Sprintf("[targets.%s]\nkind = 'bare'\nmachine = 'remote'\n", name)
	}
	mustWrite(t, filepath.Join(w.a.path(), "config/config.toml"), []byte(config), 0o666)
	success(t, w.endpoint(false))
	hooks := w.hooksDir
	logPath := filepath.Join(w.a.path(), "new-placement.log")
	migration := startMigration(t, withHook(w.migrationWithSource("127.0.0.1", nil, "", false), "migrate_after_phase1", hooks), logPath)
	reached := filepath.Join(hooks, "migrate_after_phase1.reached")
	waitForHook(t, migration, reached, logPath, "migration exited before phase 1 hook", "migration did not reach phase 1 hook")
	data := filepath.Join(w.a.path(), "data")
	session := store.TestSession("appeared-local", "bundle")
	session.Checkpoint = nil
	session.TargetTemplateID = "appeared-local"
	runtimeSettings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	session.TargetRuntime = &runtimeSettings
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(data, "workers/appeared-local")}
	if err := store.SaveSessionTo(filepath.Join(data, "mj.sqlite3"), &session); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(hooks, "migrate_after_phase1.continue"), []byte("continue"), 0o666)
	if waitChild(t, migration).Success() {
		t.Fatal("the migration succeeded after a local session appeared")
	}
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "a local session or environment appeared during Phase 1 pre-sync") {
		t.Fatal(string(log))
	}
	if storeThere(t, filepath.Join(w.b.path(), "data")) {
		t.Fatal("the rolled-back migration created the destination database")
	}
	success(t, w.endpoint(false))
	db := openStore(t, data)
	if count := queryInt64(t, db, "SELECT count(*) FROM sessions WHERE session_id='appeared-local'"); count != 1 {
		t.Fatalf("appeared-local rows = %d", count)
	}
	fence, err := store.ReadStoreFence(db)
	if err != nil {
		t.Fatal(err)
	}
	if fence != nil {
		t.Fatalf("the source is still fenced: %+v", fence)
	}
}

func TestLocalEngineAppearingDuringPresyncRequiresEngineProbe(t *testing.T) {
	w := newWorld(t)
	success(t, w.endpoint(false))
	hooks := w.hooksDir
	logPath := filepath.Join(w.a.path(), "new-engine.log")
	command := w.migrationWithSource("127.0.0.1", nil, "", false)
	command.Args = append(command.Args, "--source-host", "127.0.0.1")
	for _, arg := range append(slices.Clone(noSSHConfig), "-i", w.sshd.key, "-p", strconv.Itoa(w.sshd.port), "-o", userKnownHosts(w.sshd.knownHosts)) {
		command.Args = append(command.Args, "--source-ssh-arg", arg)
	}
	migration := startMigration(t, withHook(command, "migrate_after_phase1", hooks), logPath)
	reached := filepath.Join(hooks, "migrate_after_phase1.reached")
	waitForHook(t, migration, reached, logPath, "migration exited before phase 1 hook", "migration did not reach phase 1 hook")
	data := filepath.Join(w.a.path(), "data")
	owner := store.TestSession("fixture-owner", "bundle")
	owner.Target = nil
	owner.TargetRuntime = nil
	owner.Checkpoint = nil
	owner.TargetTemplateID = "fixture-remote"
	if err := store.SaveSessionTo(filepath.Join(data, "mj.sqlite3"), &owner); err != nil {
		t.Fatal(err)
	}
	db := openStore(t, data)
	placement := store.EnvironmentPlacementFromSession(&owner)
	execSQL(t, db, "INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) VALUES ('fixture-env','fixture-owner','reclaimed',$1)", marshalString(t, placement))
	execSQL(t, db, "INSERT INTO environment_workers(lease_id,environment_id,worker_session_id,kind,resource_id,target_template_id) VALUES ('fixture-lease','fixture-env','fixture-worker','local-podman','fixture-container','podman')")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(hooks, "migrate_after_phase1.continue"), []byte("continue"), 0o666)
	if waitChild(t, migration).Success() {
		t.Fatal("the migration succeeded after a local engine appeared")
	}
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "a local podman session or environment appeared during Phase 1 pre-sync") {
		t.Fatal(string(log))
	}
	if storeThere(t, filepath.Join(w.b.path(), "data")) {
		t.Fatal("the rolled-back migration created the destination database")
	}
	success(t, w.endpoint(false))
	db = openStore(t, data)
	fence, err := store.ReadStoreFence(db)
	if err != nil {
		t.Fatal(err)
	}
	if fence != nil {
		t.Fatalf("the source is still fenced: %+v", fence)
	}
}

func TestUnavailableAwsIngressCheckWarnsAndContinues(t *testing.T) {
	w := newWorld(t)
	success(t, w.endpoint(false))
	ec2 := filepath.Join(w.a.path(), "config/ec2/fixture")
	mustMkdirAll(t, ec2)
	mustWrite(t, filepath.Join(ec2, "resources.json"), []byte(`{"state":"active","instance_id":"i-unavailable","region":"test-region"}`), 0o666)
	migration := func() *exec.Cmd {
		command := w.migrationTo("203.0.113.10", []string{"--dry-run", "--no-aws-modify"}, "")
		command.Args = append(command.Args, "--ssh-arg", "-o", "--ssh-arg", "HostName=127.0.0.1")
		setEnv(command, "AWS_PROFILE", "fixture-profile-that-does-not-exist")
		setEnv(command, "AWS_CONFIG_FILE", filepath.Join(w.a.path(), "missing-aws-config"))
		setEnv(command, "AWS_SHARED_CREDENTIALS_FILE", filepath.Join(w.a.path(), "missing-aws-credentials"))
		setEnv(command, "AWS_EC2_METADATA_DISABLED", "true")
		return command
	}
	output := run(t, migration())
	success(t, output)
	stderr := string(output.Stderr)
	if !strings.Contains(stderr, "could not check EC2 SSH ingress for i-unavailable in test-region") {
		t.Fatal(stderr)
	}
	if !strings.Contains(stderr, "203.0.113.10/32") {
		t.Fatal(stderr)
	}
	if exists(filepath.Join(w.b.path(), "data")) {
		t.Fatal("dry-run created destination data")
	}
	success(t, w.endpoint(false))

	config := filepath.Join(w.a.path(), "config/config.toml")
	contents, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	contents = append(contents, "\n[machines.blocked]\nkind = 'ssh'\nhost = 'blocked.invalid'\nextra_args = ['-F', '/dev/null']\n"...)
	mustWrite(t, config, contents, 0o666)
	output = run(t, migration())
	if output.Status.Success() {
		t.Fatal("a blocked third host did not fail the dry run")
	}
	stderr = string(output.Stderr)
	ingress := strings.Index(stderr, "could not check EC2 SSH ingress")
	if ingress < 0 {
		t.Fatalf("missing ingress warning: %s", stderr)
	}
	probe := strings.Index(stderr, "destination SSH probes failed")
	if probe < 0 {
		t.Fatalf("missing SSH probe failure: %s", stderr)
	}
	if ingress >= probe {
		t.Fatal(stderr)
	}
	if !strings.Contains(stderr, "blocked.invalid") {
		t.Fatal(stderr)
	}
}

func TestThirdHostsWithoutCopiedCredentialsAreStillProbed(t *testing.T) {
	w := newWorld(t)
	key := filepath.Join(w.a.path(), "config/keys/copied")
	mustMkdirAll(t, filepath.Dir(key))
	mustWrite(t, key, []byte("key fixture"), 0o666)
	identity := marshalString(t, key)
	mustWrite(t, filepath.Join(w.a.path(), "arg-key"), []byte("argument key"), 0o666)
	knownHosts := filepath.Join(w.a.path(), "config/ec2/fixture/known_hosts")
	mustMkdirAll(t, filepath.Dir(knownHosts))
	mustWrite(t, knownHosts, []byte("known hosts fixture"), 0o666)
	knownArg := marshalString(t, "-oUserKnownHostsFile="+knownHosts)
	mustWrite(t, filepath.Join(w.a.path(), "config/config.toml"), []byte(fmt.Sprintf("version = 1\n[phone]\nenabled = false\n[machines.copied]\nkind = 'ssh'\nhost = 'copied.invalid'\nidentity_file = %s\n[machines.arg-key]\nkind = 'ssh'\nhost = 'arg-key.invalid'\nextra_args = ['-i', '~/arg-key']\n[machines.known-only]\nkind = 'ssh'\nhost = 'known-only.invalid'\nextra_args = [%s]\n[machines.ambient]\nkind = 'ssh'\nhost = 'ambient.invalid'\nextra_args = ['-F', '/dev/null']\n", identity, knownArg)), 0o666)
	success(t, w.endpoint(false))
	output := w.migrate("--dry-run")
	if output.Status.Success() {
		t.Fatal("the unreachable third hosts did not fail the dry run")
	}
	stderr := string(output.Stderr)
	for _, machine := range []string{"copied", "arg-key", "known-only"} {
		if !strings.Contains(stderr, "Skipping preflight SSH probe for machine "+machine) {
			t.Fatalf("no skipped probe for %s: %s", machine, stderr)
		}
	}
	if !strings.Contains(stderr, "ambient.invalid") {
		t.Fatal(stderr)
	}
	if exists(filepath.Join(w.b.path(), "data")) {
		t.Fatal("dry-run created destination data")
	}
}

// A configured destination is also an SSH-to-self target: cutover would leave
// sessions on B that reach B through `[machines.<id>]`, so preflight must
// catch a B-to-B hop that fails before the source is fenced.
func TestConfiguredDestinationSshToSelfIsProbedInPreflight(t *testing.T) {
	w := newWorld(t)
	writeConfig := func(withIdentity bool) {
		extraArgs := slices.Clone(noSSHConfig)
		if withIdentity {
			extraArgs = append(extraArgs, "-i", w.sshd.key)
		}
		extraArgs = append(extraArgs, "-p", strconv.Itoa(w.sshd.port), "-o", userKnownHosts(w.sshd.knownHosts))
		mustWrite(t, filepath.Join(w.a.path(), "config/config.toml"),
			[]byte(fmt.Sprintf("version = 1\n[phone]\nenabled = false\n[machines.morannon]\nkind = 'ssh'\nhost = '127.0.0.1'\nextra_args = %s\n", marshalString(t, extraArgs))), 0o666)
	}
	writeConfig(false)
	success(t, w.endpoint(false))
	output := run(t, w.migrationTo("morannon", []string{"--dry-run"}, ""))
	if output.Status.Success() {
		t.Fatal("the destination SSH-to-self hop without an identity did not fail")
	}
	stderr := string(output.Stderr)
	if !strings.Contains(stderr, "destination SSH probes failed") {
		t.Fatal(stderr)
	}
	if !strings.Contains(stderr, "127.0.0.1") {
		t.Fatal(stderr)
	}
	if exists(filepath.Join(w.b.path(), "data")) {
		t.Fatal("dry-run created destination data")
	}

	writeConfig(true)
	output = run(t, w.migrationTo("morannon", []string{"--dry-run"}, ""))
	success(t, output)
	if exists(filepath.Join(w.b.path(), "data")) {
		t.Fatal("dry-run created destination data")
	}
}
