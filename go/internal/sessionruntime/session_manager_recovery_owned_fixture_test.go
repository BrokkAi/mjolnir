package sessionruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type smLockedLog struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *smLockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *smLockedLog) count(level, message string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	found := 0
	for _, line := range strings.Split(l.text.String(), "\n") {
		if strings.Contains(line, "level="+level+" ") && strings.Contains(line, message) {
			found++
		}
	}
	return found
}

func checkDirectoryFailureWarning(t *testing.T, logs *smLockedLog, id, diagnostic, obstruction string) {
	t.Helper()
	// The text handler escapes Windows backslashes and quoted POSIX paths.
	failure := fmt.Sprintf("failure=%q", diagnostic)
	current := logs.count("WARN", "current_obstruction=") == 0
	if obstruction != "" {
		current = logs.count("WARN", fmt.Sprintf("current_obstruction=%q", obstruction)) == 1
	}
	if logs.count("WARN", "") != 1 || logs.count("WARN", "session_id="+id+" ") != 1 || logs.count("WARN", failure) != 1 || !current {
		logs.mu.Lock()
		defer logs.mu.Unlock()
		t.Fatalf("want one session warning with failure %q and current obstruction %q: %s", diagnostic, obstruction, logs.text.String())
	}
}

// Each fixture owns its isolated store; fence commands are answered by the
// stand-in while all other commands exercise the real recovery plan.
func ownedRecoveryChild(t *testing.T) bool {
	t.Helper()
	const marker = "MJ_OWNED_RECOVERY_FIXTURE"
	if os.Getenv(marker) != t.Name() {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", t.Name())).Env(marker, t.Name()).IsolatedStore(t.TempDir()).Run(t)
		return false
	}
	return true
}

type ownedRecoveryFixture struct {
	offer         DeadWorkerPark
	missingTarget MissingTargetHandler
	t             *testing.T
	plan          sessiontypes.WorkerRecoveryPlan
	record        worker.LaunchRecord
	initial       worker.LaunchRecord
	settings      []byte
	wrap          func(core.CancellableProcessExecutor) core.CommandExecutor
	gate          *core.RecoveryGate
	// deferRestart runs recovery as the actor does while a restart waits.
	deferRestart bool
}

func newOwnedRecoveryFixture(t *testing.T, plan sessiontypes.WorkerRecoveryPlan) *ownedRecoveryFixture {
	t.Helper()
	writer := store.InstallIsolatedTestWriter()
	t.Cleanup(func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	})
	RegisterLeasedRelaySession()
	return configureOwnedRecoveryFixture(t, plan)
}
func configureOwnedRecoveryFixture(t *testing.T, plan sessiontypes.WorkerRecoveryPlan) *ownedRecoveryFixture {
	t.Helper()
	id := core.LeasedRelaySession
	session, err := store.ReadDurableSessionRecord(id)
	if err != nil || session == nil {
		t.Fatalf("session: %v", err)
	}
	session.Target = plan.SourceTarget
	if ssh, ok := plan.SourceTarget.(core.TargetLocatorSshBare); ok {
		runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
		runtime.Kind = "ssh-bare"
		connection := core.SshConnection{Host: ssh.Host}
		if plan.WindowsProbeLocator != nil {
			connection.Os = core.SshHostOsWindows
		}
		runtime.Connection = core.TargetConnectionSsh{SSH: connection}
		session.TargetRuntime = &runtime
	}
	if err := store.SaveSession(session); err != nil {
		t.Fatal(err)
	}
	config, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	locator, err := targets.BackendLocator(session.Target, session, &config)
	if err != nil {
		t.Fatal(err)
	}
	root, err := core.WorkerRoot(&locator, id)
	if err != nil {
		t.Fatal(err)
	}
	plan.LaunchLocator, plan.LaunchRoot = locator, root
	settings := []byte(`{"fixture":"exact launch settings"}`)
	if plan.LaunchRefresh == nil {
		plan.LaunchRefresh = &sessiontypes.WorkerLaunchRefreshPlan{}
	}
	plan.LaunchRefresh.Settings = settings
	return &ownedRecoveryFixture{t: t, plan: plan, settings: settings}
}
func (f *ownedRecoveryFixture) run(restart bool) (WorkerRecoveryOutcome, error) {
	f.t.Helper()
	// Each call models a dead legacy or previously accepted worker.
	f.record = f.initial
	id := core.LeasedRelaySession
	gate := f.gate
	if gate == nil {
		gate = core.NewRecoveryGate()
	}
	return recoverWithPark(context.Background(), gate, f.plan, restart, !f.deferRestart, &id, func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		var underlying core.CommandExecutor = executor
		if f.wrap != nil {
			underlying = f.wrap(executor)
		}
		return &ownedRecoveryExecutor{CommandExecutor: underlying, f: f}
	}, f.offer, f.missingTarget)
}
func (f *ownedRecoveryFixture) expect(restart bool, want WorkerRecoveryOutcomeKind) {
	f.t.Helper()
	got, err := f.run(restart)
	if err != nil || got.Kind != want {
		f.t.Fatalf("outcome = %+v, %v; want %v", got, err, want)
	}
}

type ownedRecoveryExecutor struct {
	core.CommandExecutor
	f *ownedRecoveryFixture
}

func (e *ownedRecoveryExecutor) Execute(c *core.CommandSpec) (core.CommandOutput, error) {
	args := strings.Join(c.Args, " ")
	switch {
	case strings.Contains(args, "finish-cutover"):
		return core.CommandOutput{Stdout: []byte(worker.LaunchPublished)}, nil
	case c.Purpose == "inspect worker launch state":
		if e.f.record.State == "" {
			// Each host's probe prints its own line with its "not found".
			if c.IsWindowsCommand() {
				return core.CommandOutput{Status: 1, Stdout: []byte(core.WindowsHomeEntered + "\r\n")}, nil
			}
			return core.CommandOutput{Status: 1, Stdout: []byte("absent\n")}, nil
		}
		return core.CommandOutput{}, nil
	case c.Purpose == "read worker launch state" && !strings.Contains(args, "read-launch"):
		b, err := json.Marshal(e.f.record)
		return core.CommandOutput{Stdout: b}, err
	case strings.Contains(args, "read-launch"):
		b, err := json.Marshal(e.f.record)
		return core.CommandOutput{Stdout: b}, err
	case strings.Contains(args, "build-id"):
		return core.CommandOutput{Stdout: []byte(core.WorkerBuildID())}, nil
	case strings.Contains(args, "revoke-launch") && e.f.record.State == worker.LaunchAccepted:
		return core.CommandOutput{Stdout: []byte(worker.LaunchAlreadyAccepted)}, nil
	case c.Purpose == "start detached Mjolnir worker":
		if e.f.record.State != worker.LaunchPending || e.f.record.OperationID == "" || e.f.record.BootInputs == "" || !strings.Contains(args, e.f.record.OperationID) || !strings.Contains(args, "--launch-revision") || !strings.Contains(args, e.f.record.BootInputs) {
			return core.CommandOutput{}, fmt.Errorf("invalid fenced start: %v", c.Args)
		}
		_, err := e.f.plan.Restart.Execute(e.CommandExecutor, workerstaging.ControlWorker{})
		return core.CommandOutput{}, err
	default:
		return e.CommandExecutor.Execute(c)
	}
}
func (e *ownedRecoveryExecutor) ExecuteWithStdin(c *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	b, err := io.ReadAll(input)
	if err != nil {
		return core.CommandOutput{}, err
	}
	if !bytes.Equal(b, e.f.settings) {
		return core.CommandOutput{}, fmt.Errorf("wrong settings %q", b)
	}
	digest := sha256.Sum256(b)
	args := strings.Join(c.Args, " ")
	if !strings.Contains(args, "publish-launch") || !strings.Contains(args, hex.EncodeToString(digest[:])) {
		return core.CommandOutput{}, fmt.Errorf("invalid publication %v", c.Args)
	}
	// Local and SSH commands both carry the operation id as an argument.
	id, err := store.LoadWorkerRestart(core.LeasedRelaySession)
	if err != nil || id == nil {
		return core.CommandOutput{}, fmt.Errorf("missing intent: %v", err)
	}
	if !strings.Contains(args, id.OperationID) {
		return core.CommandOutput{}, fmt.Errorf("wrong operation: %v", c.Args)
	}
	e.f.record = worker.LaunchRecord{Revision: 1, OperationID: id.OperationID, State: worker.LaunchPending, BuildID: core.WorkerBuildID(), BootInputs: e.f.plan.LaunchRoot + "/fixture-boot"}
	return core.CommandOutput{Stdout: []byte("published")}, nil
}
