// Port of the tests in mj-worker/src/worker_runtime/project_tools.rs.
//
// Unix only: a Windows worker installs no project tools, it drops the
// launch's recipe roots (worker_runtime_project_tools_windows.go; #1964).

//go:build unix

package worker

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestFailingProjectRecipeRecordsNoticeAndContinuesPreparation(t *testing.T) {
	root := t.TempDir()
	checkout := filepath.Join(root, "checkout")
	bin := filepath.Join(root, "bin")
	for _, directory := range []string{checkout, bin} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(checkout, "mise.toml"), []byte("[tools]\nmissing = '1'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mise := filepath.Join(bin, "mise")
	// More than 64KB catches pipe truncation/deadlocks; both streams belong
	// in the log even when installation exits unsuccessfully.
	if err := os.WriteFile(mise, []byte("#!/bin/sh\n/usr/bin/head -c 131072 /dev/zero\nprintf 'recipe failed\\n' >&2\nexit 42\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	relay := preparationTestRelay(t, root)
	status := async.NewWatchCell(preparationSnapshot{})
	config := launchConfig(root)
	if config.Environment == nil {
		config.Environment = map[string]string{}
	}
	config.Environment["PATH"] = bin
	config.Environment["MISE_DATA_DIR"] = filepath.Join(root, "mise")
	_, install, err := prepareProjectTools(context.Background(), root, []string{checkout}, &config, map[string]string{}, status, relay)
	if err != nil {
		t.Fatal(err)
	}
	// mise failing its status commands falls back to naming the recipe
	// files; the installation then runs after preparation returns.
	if install == nil {
		t.Fatal("installation planned")
	}
	install.run(context.Background(), root, relay)
	relay.Write(func(guard *DurableRelay) {

		payload, err := guard.DrainMailbox("PostToolBatch", nil)
		if err != nil {
			t.Fatal(err)
		}
		drained, ok := payload.(core.RelayResponsePayloadMailboxDrained)
		if !ok || drained.Text == nil {
			t.Fatalf("drain returned another payload: %#v", payload)
		}
		text := *drained.Text
		if drained.Count != 2 {
			t.Fatalf("%d items: %s", drained.Count, text)
		}
		started := strings.Index(text, "being installed in the background")
		finished := strings.Index(text, "did not finish")
		if started < 0 || finished < 0 || started >= finished {
			t.Fatal(text)
		}
		if !strings.Contains(text, "mise.toml") || !strings.Contains(text, "second message") {
			t.Fatal(text)
		}
		if !strings.Contains(text, "42") || !strings.Contains(text, "project-tools.log") || !strings.Contains(text, "rerun `mise install`") {
			t.Fatal(text)
		}
		events, err := guard.EventsAfter(0, core.RelayEventGenesisDigest)
		if err != nil {
			t.Fatal(err)
		}
		var notices []string
		for _, event := range events {
			if notice, ok := event.Observation.(core.RelayObservationNotice); ok {
				notices = append(notices, notice.Message)
			}
		}
		if len(notices) != 2 {
			t.Fatalf("notices %#v", notices)
		}
		found := false
		for _, message := range notices {
			found = found || (strings.Contains(message, "mise install") && strings.Contains(message, "42") && strings.Contains(message, "project-tools.log"))
		}
		if !found {
			t.Fatalf("notices %#v", notices)
		}
		log, err := os.ReadFile(filepath.Join(root, projectToolsLogFile))
		if err != nil {
			t.Fatal(err)
		}
		if len(log) <= 262144 {
			t.Fatalf("the log holds %d bytes", len(log))
		}
		if !strings.Contains(string(log), "recipe failed") {
			t.Fatal("the log lacks the recipe's stderr")
		}
	})
}

// Hard-won: review of 562a30751: an image whose tools were current skipped `mise install`, and with it a changed postinstall hook.
func TestPostinstallHookRunsUnlessTheImageWasBuiltFromThisRecipe(t *testing.T) {
	checkout := t.TempDir()
	baked := t.TempDir()
	recipe := "[tools]\nnode = \"24\"\n[hooks]\npostinstall = \"npx playwright@1.62.1 install\"\n"
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	pending := func(baked string) *string {
		t.Helper()
		hook, err := pendingPostinstallHook(context.Background(), checkout, baked)
		if err != nil {
			t.Fatal(err)
		}
		return hook
	}
	isHook := func(hook *string, expected string) bool {
		return hook != nil && *hook == expected
	}
	write(filepath.Join(checkout, "mise.toml"), recipe)
	write(filepath.Join(checkout, ".nvmrc"), "24\n")
	write(filepath.Join(baked, "mise.toml"), recipe)
	// Same hook, but the image lacks a recipe file the checkout has.
	if hook := pending(baked); !isHook(hook, "mise.toml") {
		t.Fatalf("hook = %v", hook)
	}
	write(filepath.Join(baked, ".nvmrc"), "24\n")
	if hook := pending(baked); hook != nil {
		t.Fatalf("hook = %v", *hook)
	}
	write(filepath.Join(checkout, "mise.toml"), strings.ReplaceAll(recipe, "1.62.1", "1.63.0"))
	if hook := pending(baked); !isHook(hook, "mise.toml") {
		t.Fatalf("hook = %v", hook)
	}
	if hook := pending(filepath.Join(baked, "absent")); !isHook(hook, "mise.toml") {
		t.Fatalf("hook = %v", hook)
	}
}

// Hard-won: review of a045f704a: a version mismatch was not counted, so a recipe pinning a package the image has at another version skipped `apply`.
func TestPackageVersionMismatchesNeedApplyExceptForAnyVersion(t *testing.T) {
	// Output of mise 2026.11.9 on Ubuntu noble.
	status, err := jsonvalue.Parse([]byte(`{"apt": {"available": true, "packages": [
            {"package": "curl", "requested_version": "latest", "desired_state": "present",
             "state": "installed", "installed_version": "8.5.0-2ubuntu10.16"},
            {"package": "git", "requested_version": "1:2.30.0-1", "desired_state": "present",
             "state": "version_mismatch", "installed_version": "1:2.43.0-1ubuntu7.4"},
            {"package": "cowsay", "requested_version": "latest", "desired_state": "present",
             "state": "missing", "installed_version": ""},
            {"package": "make", "requested_version": "*", "desired_state": "present",
             "state": "version_mismatch", "installed_version": "4.3-4.1build2"}
        ]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := unsatisfiedPackages(status); !slices.Equal(got, []string{"apt:git=1:2.30.0-1", "apt:cowsay"}) {
		t.Fatalf("unsatisfied = %q", got)
	}
}

// Hard-won: review of b0f32d6: restoring the mise shims put them ahead of the build-cache launchers, bypassing mbx for mise-installed cmake.
func TestBuildCacheLaunchersStayAheadOfProjectShims(t *testing.T) {
	environment := map[string]string{
		"PATH":              "/managed-node/bin:/worker/bin:/wrap:/usr/bin",
		"MJ_BUILD_TOOL_BIN": "/wrap",
		"MJ_GITHUB_CLI_BIN": "/worker/bin",
		"MBX_SHIMS_DIR":     "/worker/mbx-shims",
		"MISE_DATA_DIR":     "/data",
	}
	if err := projectToolsApplyEnvironment(environment, []string{"/workspace/repo"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := environment["PATH"]; got != "/wrap:/worker/bin:/data/shims:/managed-node/bin:/usr/bin" {
		t.Fatalf("PATH = %s", got)
	}
}
