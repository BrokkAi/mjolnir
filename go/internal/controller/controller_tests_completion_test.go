// Port of the path completion tests of mj-controller/src/controller/tests.rs.
// They run path_completion.rs (ctl-u01) and resolve_target_input_path, and
// sit with controller.rs's tests because Rust keeps them in one file.

package controller

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// completionController is a controller whose only configuration is one target
// template.
func completionController(t *testing.T, targetID string, target string) *Controller {
	t.Helper()
	template, err := core.UnmarshalTargetTemplateJSON([]byte(target))
	requireNoError(t, err)
	config := core.DefaultConfig()
	config.Targets[targetID] = template
	return &Controller{Config: config, State: core.NewStateState()}
}

// completionExecutor answers a remote home probe and one completion listing,
// and records every remote command it was asked to run.
type completionExecutor struct {
	ctlTestExecutor
	mu   sync.Mutex
	seen []string
}

func newCompletionExecutor(t *testing.T, home string, listing string) *completionExecutor {
	executor := &completionExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program != "ssh" {
			t.Errorf("program = %q", command.Program)
		}
		script := command.Args[len(command.Args)-1]
		executor.mu.Lock()
		executor.seen = append(executor.seen, script)
		executor.mu.Unlock()
		stdout := listing
		if strings.Contains(script, "$HOME") {
			stdout = home
		}
		return core.CommandOutput{Status: 0, Stdout: []byte(stdout), Stderr: []byte{}}, nil
	}
	return executor
}

func (e *completionExecutor) scripts() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.seen)
}

// unusedExecutor is a host that must never be asked to run anything.
func unusedExecutor() *ctlTestExecutor {
	return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		panic("a local completion ran " + command.Program)
	}}
}

func TestRemoteCompletionPreservesHomeShorthandAndTrailingSeparator(t *testing.T) {
	controller := completionController(t, "remote", `{"kind":"ssh-podman","host":"builder-shorthand","image":"test"}`)
	executor := newCompletionExecutor(t, "/remote", "/remote/cache/alpha/\n/remote/cache/alpine/\n")

	completion, err := controller.CompletePath(core.CompletionHostTarget{ID: "remote"}, "~/cache/", core.CompletionKindDirectories, executor)
	requireNoError(t, err)

	if !slices.Equal(completion.Candidates, []string{"~/cache/alpha/", "~/cache/alpine/"}) {
		t.Fatalf("candidates = %v", completion.Candidates)
	}
	if completion.Insert == nil || *completion.Insert != "~/cache/alp" {
		t.Fatalf("insert = %v", completion.Insert)
	}
	if completion.Truncated {
		t.Fatal("truncated")
	}
	scripts := executor.scripts()
	if len(scripts) < 2 || !strings.Contains(scripts[1], "'/remote/cache/'") {
		t.Fatalf("%q", scripts)
	}
}

func TestBareSSHTargetCompletesOverSSH(t *testing.T) {
	controller := completionController(t, "remote", `{"kind":"ssh-bare","host":"builder-bare","permissions":"guardian"}`)
	executor := newCompletionExecutor(t, "/remote", "/srv/projects/\n")

	completion, err := controller.CompletePath(core.CompletionHostTarget{ID: "remote"}, "/srv/pr", core.CompletionKindDirectories, executor)
	requireNoError(t, err)

	if !slices.Equal(completion.Candidates, []string{"/srv/projects/"}) {
		t.Fatalf("candidates = %v", completion.Candidates)
	}
	scripts := executor.scripts()
	if len(scripts) != 1 {
		t.Fatalf("an absolute path needs no home probe: %q", scripts)
	}
	if !strings.Contains(scripts[0], "ls -d --") {
		t.Fatalf("%q", scripts)
	}
}

func TestGoldenPathCompletion(t *testing.T) {
	var output strings.Builder
	directory := t.TempDir()
	requireNoError(t, os.Mkdir(filepath.Join(directory, "projects"), 0o777))
	root := directory
	prefix := root + "/pro"

	for _, target := range []struct{ label, template string }{
		{"local-bare", `{"kind":"local-bare"}`},
		{"ec2", `{"kind":"aws-ec2","region":"us-east-1","launch_template":"lt-1","ssh_user":"ubuntu"}`},
	} {
		controller := completionController(t, "host", target.template)
		completion, err := controller.CompletePath(core.CompletionHostTarget{ID: "host"}, prefix, core.CompletionKindDirectories, unusedExecutor())
		requireNoError(t, err)
		// The root as it appears inside a JSON string, where a Windows `\` is
		// escaped.
		escapedRoot, err := core.SerdeJSON(root)
		requireNoError(t, err)
		pretty, err := core.SerdeJSONPretty(completion)
		requireNoError(t, err)
		response := strings.ReplaceAll(string(pretty), strings.Trim(string(escapedRoot), `"`), "/fixture")
		fmt.Fprintf(&output, "=== POST /api/v1/paths/complete: %s (JSON) ===\n%s\n\n", target.label, response)
	}
	text := output.String()
	core.AssertGolden(t, "testdata", "path-completion", text[:len(text)-1])
}

func TestMachineHostCompletesFilesForAnyKind(t *testing.T) {
	machine, err := core.UnmarshalMachineJSON([]byte(`{"kind":"ssh","host":"builder-machine"}`))
	requireNoError(t, err)
	controller := &Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
	executor := newCompletionExecutor(t, "/remote", "/srv/keys/\n/srv/key.pub\n")

	completion, err := controller.CompletePath(core.CompletionHostMachine{Machine: machine}, "/srv/key", core.CompletionKindAny, executor)
	requireNoError(t, err)

	if !slices.Equal(completion.Candidates, []string{"/srv/key.pub", "/srv/keys/"}) {
		t.Fatalf("candidates = %v", completion.Candidates)
	}
	scripts := executor.scripts()
	if len(scripts) == 0 || !strings.Contains(scripts[0], "ls -dp --") {
		t.Fatalf("%q", scripts)
	}
}

func TestRemoteHomeIsProbedOncePerHost(t *testing.T) {
	controller := completionController(t, "remote", `{"kind":"ssh-bare","host":"builder-home-once","permissions":"guardian"}`)
	executor := newCompletionExecutor(t, "/remote", "/remote/cache/alpha/\n")

	for range 2 {
		_, err := controller.CompletePath(core.CompletionHostTarget{ID: "remote"}, "~/cache/", core.CompletionKindDirectories, executor)
		requireNoError(t, err)
	}

	probes := 0
	for _, script := range executor.scripts() {
		if strings.Contains(script, "$HOME") {
			probes++
		}
	}
	if probes != 1 {
		t.Fatalf("probes = %d: %q", probes, executor.scripts())
	}
}

func TestMoreThanFiftyMatchesAreTruncated(t *testing.T) {
	directory := t.TempDir()
	for index := range 60 {
		requireNoError(t, os.Mkdir(filepath.Join(directory, fmt.Sprintf("project-%03d", index)), 0o777))
	}
	controller := completionController(t, "host", `{"kind":"local-bare"}`)

	completion, err := controller.CompletePath(core.CompletionHostTarget{ID: "host"}, directory+"/pro", core.CompletionKindDirectories, unusedExecutor())
	requireNoError(t, err)

	if len(completion.Candidates) != 50 {
		t.Fatalf("candidates = %d", len(completion.Candidates))
	}
	if !completion.Truncated {
		t.Fatal("not truncated")
	}
	if completion.Insert == nil || *completion.Insert != directory+"/project-0" {
		t.Fatalf("insert = %v", completion.Insert)
	}
}

// A directory whose first fifty names share a prefix the rest do not: this is
// `/tmp` on a busy machine, where the dotfiles fill the shown list. Inserting
// their prefix would narrow the field to those dotfiles and make every other
// entry unreachable, so nothing shared is left to insert.
func TestTheSharedPrefixComesFromEveryMatchNotFromTheShownFifty(t *testing.T) {
	directory := t.TempDir()
	for index := range 50 {
		requireNoError(t, os.Mkdir(filepath.Join(directory, fmt.Sprintf(".cache-%03d", index)), 0o777))
	}
	for index := range 10 {
		requireNoError(t, os.Mkdir(filepath.Join(directory, fmt.Sprintf("project-%03d", index)), 0o777))
	}
	controller := completionController(t, "host", `{"kind":"local-bare"}`)

	completion, err := controller.CompletePath(core.CompletionHostTarget{ID: "host"}, directory+"/", core.CompletionKindDirectories, unusedExecutor())
	requireNoError(t, err)

	if !completion.Truncated {
		t.Fatal("not truncated")
	}
	if len(completion.Candidates) != 50 {
		t.Fatalf("candidates = %d", len(completion.Candidates))
	}
	for _, candidate := range completion.Candidates {
		if !strings.Contains(candidate, "/.cache-") {
			t.Fatalf("the shown list is the dotfiles: %v", completion.Candidates)
		}
	}
	if completion.Insert != nil {
		t.Fatalf("the sixty matches share only the directory the user already typed: %q", *completion.Insert)
	}
}

func TestRemotePathResolutionUsesLoginHomeWithoutEvaluatingSuffix(t *testing.T) {
	homeExecutor := func(status int, home string) *ctlTestExecutor {
		return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Program != "ssh" {
				t.Errorf("program = %q", command.Program)
			}
			script := command.Args[len(command.Args)-1]
			if strings.Contains(script, "touch") {
				t.Errorf("script = %q", script)
			}
			if !strings.Contains(script, "$HOME") {
				t.Errorf("script = %q", script)
			}
			return core.CommandOutput{Status: status, Stdout: []byte(home), Stderr: []byte("home lookup failed")}, nil
		}}
	}
	// A resolved home is cached per host, so each case names its own host.
	target := func(host string) core.TargetTemplate {
		template, err := core.UnmarshalTargetTemplateJSON([]byte(fmt.Sprintf(
			`{"kind":"ssh-bare","host":"%s","permissions":"guardian"}`, host)))
		requireNoError(t, err)
		return template
	}
	path := "~/資料/$(touch nope)"
	resolved, err := buildcache.ResolveTargetInputPath(target("builder-home-ok"), path, homeExecutor(0, "/remote user"))
	requireNoError(t, err)
	if resolved != "/remote user/資料/$(touch nope)" {
		t.Fatalf("resolved = %q", resolved)
	}
	_, err = buildcache.ResolveTargetInputPath(target("builder-home-failed"), path, homeExecutor(1, "/remote"))
	requireErrorContains(t, err, "home lookup failed")
	if _, err := buildcache.ResolveTargetInputPath(target("builder-home-empty"), path, homeExecutor(0, "")); err == nil {
		t.Fatal("an empty home was accepted")
	}
	if _, err := buildcache.ResolveTargetInputPath(target("builder-home-relative"), path, homeExecutor(0, "relative")); err == nil {
		t.Fatal("a relative home was accepted")
	}
}
