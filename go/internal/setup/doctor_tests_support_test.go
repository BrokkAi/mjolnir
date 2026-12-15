// Port of mj-setup/src/doctor/tests.rs: the fixtures the doctor tests share
// (the scripted and failing executors, output builders and the small
// configurations the checks run against).

package setup

import (
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// executorFunc is a command executor whose Execute is a function. Rust's test
// executors override `execute` and forward the `*_without_deadline` methods to
// it; embedding the defaults supplies the rest of the trait.
type executorFunc struct {
	core.CommandExecutorDefaults
	run func(command *core.CommandSpec) (core.CommandOutput, error)
}

func (e *executorFunc) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.run(command)
}

func (e *executorFunc) ExecuteWithStdin(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *executorFunc) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *executorFunc) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *executorFunc) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *executorFunc) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *executorFunc) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e *executorFunc) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

var _ core.CommandExecutor = (*executorFunc)(nil)

// fakeResponse is one scripted answer: Rust's `Result<CommandOutput>`.
type fakeResponse struct {
	output core.CommandOutput
	err    error
}

// respond is Rust's `Ok(output)`.
func respond(output core.CommandOutput) fakeResponse {
	return fakeResponse{output: output}
}

// respondErr is Rust's `Err(error)`.
func respondErr(err error) fakeResponse {
	return fakeResponse{err: err}
}

// fakeExecutor answers each command with the next scripted response and
// records the commands it saw (Rust's `FakeExecutor`).
type fakeExecutor struct {
	executorFunc
	mu        sync.Mutex
	commands  []core.CommandSpec
	responses []fakeResponse
	inputs    [][]byte
}

func newFakeExecutor(responses ...fakeResponse) *fakeExecutor {
	executor := &fakeExecutor{responses: responses}
	executor.run = func(command *core.CommandSpec) (core.CommandOutput, error) {
		executor.mu.Lock()
		defer executor.mu.Unlock()
		executor.commands = append(executor.commands, *command)
		// Rust's `Vec::remove(0)` panics when the script ran out.
		if len(executor.responses) == 0 {
			panic("fakeExecutor: no scripted response left for " + command.Program)
		}
		response := executor.responses[0]
		executor.responses = executor.responses[1:]
		return response.output, response.err
	}
	return executor
}

func (f *fakeExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	data, err := io.ReadAll(input)
	if err != nil {
		return core.CommandOutput{}, err
	}
	f.mu.Lock()
	f.inputs = append(f.inputs, data)
	f.mu.Unlock()
	return f.Execute(command)
}

// seen is a copy of the commands the executor has run.
func (f *fakeExecutor) seen() []core.CommandSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]core.CommandSpec(nil), f.commands...)
}

// alwaysFailingExecutor answers every command with a plain failure, for a
// whole-run test whose subject is the reporting rather than any external
// tool.
func alwaysFailingExecutor() core.CommandExecutor {
	return &executorFunc{run: func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte{}}, nil
	}}
}

func output(stdout string) core.CommandOutput {
	return core.CommandOutput{Status: 0, Stdout: []byte(stdout), Stderr: []byte{}}
}

func failed(stderr string) core.CommandOutput {
	return core.CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte(stderr)}
}

// Hard-won: #1266: a working Claude Bedrock profile was reported as needing subscription login.
const rootlessDockerInfo = `{"ServerVersion":"27.5.1","OSType":"linux","CgroupDriver":"systemd","CgroupVersion":"2","SecurityOptions":["name=rootless"],"CpuCfsQuota":false,"MemoryLimit":true}`

func container(image string) core.ContainerTemplate {
	return core.ContainerTemplate{Image: image}
}

func sshConnection() core.SshConnection {
	user := "dev"
	return core.SshConnection{Host: "example.test", User: &user, ExtraArgs: []string{}}
}

// targetEntry is one `(&'static str, TargetTemplate)` pair of Rust's
// `config_with`.
type targetEntry struct {
	id     string
	target core.TargetTemplate
}

func configWith(targets ...targetEntry) core.Config {
	config := core.DefaultConfig()
	config.Targets = map[string]core.TargetTemplate{}
	for _, entry := range targets {
		config.Targets[entry.id] = entry.target
	}
	return config
}

func sshBareConfig() core.Config {
	user := "dev"
	identity := "/home/dev/.ssh/id_ed25519"
	return configWith(targetEntry{"builder", core.TargetTemplateSshBare{
		SSH: core.SshConnection{
			Host:         "example.test",
			User:         &user,
			IdentityFile: &identity,
			ExtraArgs:    []string{},
		},
		Permissions:     core.PermissionModeYolo,
		WorkspacePrefix: ".local/share/hel/workspaces",
	}})
}

func rootlessPodmanInfo(t testing.TB) string {
	t.Helper()
	mapping := []map[string]any{
		{"container_id": 0, "host_id": 1000, "size": 1},
		{"container_id": 1, "host_id": 100000, "size": 65536},
	}
	body, err := json.Marshal(map[string]any{
		"host": map[string]any{
			"security":        map[string]any{"rootless": true},
			"serviceIsRemote": false,
			"idMappings":      map[string]any{"uidmap": mapping, "gidmap": mapping},
		},
	})
	if err != nil {
		t.Fatalf("rootless podman info: %v", err)
	}
	return string(body)
}

// lingerProbe is the `(status, stdout, stderr)` triple of Rust's
// `ssh_podman_probe_executor(linger)`.
type lingerProbe struct {
	status int
	stdout string
	stderr string
}

func sshPodmanProbeExecutor(t testing.TB, linger lingerProbe) *fakeExecutor {
	t.Helper()
	probes := targets.SSHPodmanProbeFixture([]targets.ProbeFixture{
		{Name: "version", Status: 0, Stdout: "podman version 5.4.2\n"},
		{Name: "info", Status: 0, Stdout: rootlessPodmanInfo(t)},
		{Name: "linger", Status: linger.status, Stdout: linger.stdout, Stderr: linger.stderr},
	})
	return newFakeExecutor(respond(output("")), respond(output(string(probes))))
}
