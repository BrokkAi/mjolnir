// Port of the tests in mj-core/src/harness_runtime.rs.

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDshFallbackRecognizesPersistedPreBakedLaunchScripts(t *testing.T) {
	legacy := LegacyDshACPLaunchScript()
	previousPin, ok := dshACPLaunchScriptForVersion("0.8.1", true)
	if !ok {
		t.Fatal("no 0.8.1 launch script")
	}
	previousLegacy, ok := dshACPLaunchScriptForVersion("0.8.1", false)
	if !ok {
		t.Fatal("no 0.8.1 legacy launch script")
	}
	if strings.Contains(legacy, BakedHarnessRoot) || legacy == DshACPLaunchScript() {
		t.Fatal(legacy)
	}
	if previousPin == DshACPLaunchScript() {
		t.Fatal("the previous pin's script equals the current one")
	}
	for _, policy := range []ExecutionPolicy{ExecutionPolicyConfiguredApprovals, ExecutionPolicyUnconstrained} {
		command, args := FallbackLaunch(HarnessKindDsh, policy)
		if !IsFallbackLaunch(HarnessKindDsh, policy, command, args) {
			t.Fatal("the current launch is not the fallback")
		}
		for _, saved := range []string{legacy, previousPin, previousLegacy} {
			if !IsFallbackLaunch(HarnessKindDsh, policy, "sh", []string{"-c", saved}) {
				t.Fatalf("a persisted generated launch is not the fallback: %s", saved)
			}
		}
		if IsFallbackLaunch(HarnessKindDsh, policy, "sh", []string{"-c", "exec custom-dsh"}) {
			t.Fatal("a custom launch was taken for the fallback")
		}
		if IsFallbackLaunch(HarnessKindDsh, policy, "sh", []string{"-c", "set -- npx -y " + DshACPPackage + "@0.8.1; exec custom-dsh"}) {
			t.Fatal("a custom launch naming the previous pin was taken for the fallback")
		}
	}
}

func TestDshACPHostVersionGateComparesPatchInRustAndShell(t *testing.T) {
	skipUnlessUnix(t)
	// The pin is 0.8.2; 0.8.1 omits native DSH per-turn usage.
	if DshACPVersion != "0.8.2" {
		t.Fatal("update the cases with the pin")
	}
	cases := []struct {
		output   string
		expected bool
	}{
		{"dsh-acp 0.8.0", false},
		{"dsh-acp 0.8.1", false},
		{"dsh-acp 0.8.2", true},
		{"dsh-acp 0.8.3", true},
		{"dsh-acp 0.9.0", true},
		{"dsh-acp 1.0.0", true},
		{"dsh-acp 0.7.9", false},
		{"dsh-acp 0.8", false},
		{"dsh-acp 0.8.x", false},
		{"dsh-acp 0.9.0-rc.1", false},
		{"dsh-acp ", false},
		{"dsh-acp", false},
		{"0.8.2", false},
		{"other 0.9.0", false},
		{"", false},
		{"garbage", false},
	}
	script := DshACPVersionSupportedScript()
	root := t.TempDir()
	for _, testCase := range cases {
		if got := DshACPVersionSupported(testCase.output); got != testCase.expected {
			t.Fatalf("rust: %q: got %v, want %v", testCase.output, got, testCase.expected)
		}
		bin := filepath.Join(root, "bin")
		if err := os.MkdirAll(bin, 0o777); err != nil {
			t.Fatal(err)
		}
		InstallFakeCommand(bin, "dsh-acp", fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '%s'\n", testCase.output))
		command := exec.Command("/bin/sh", "-c", script)
		command.Env = []string{"PATH=" + bin}
		err := command.Run()
		var exitErr *exec.ExitError
		if err != nil && !errors.As(err, &exitErr) {
			t.Fatal(err)
		}
		if (err == nil) != testCase.expected {
			t.Fatalf("shell: %q: success %v, want %v", testCase.output, err == nil, testCase.expected)
		}
	}
}

func TestDshLaunchPrecedenceIsPathThenBakedThenNpx(t *testing.T) {
	script := DshACPLaunchScript()
	bakedEntry := fmt.Sprintf("%s/harnesses/%s/%s/%s", BakedHarnessRoot, HarnessKindDsh.ID(), Pin(HarnessKindDsh).InstallID, Pin(HarnessKindDsh).Entrypoint)
	if !strings.Contains(script, fmt.Sprintf("[ -x '%s' ]", bakedEntry)) || !strings.Contains(script, fmt.Sprintf("set -- '%s'", bakedEntry)) {
		t.Fatalf("the baked launcher %s is not in %s", bakedEntry, script)
	}
	path := strings.Index(script, "command -v dsh-acp")
	baked := strings.Index(script, "/opt/mj-harnesses/")
	npx := strings.Index(script, "set -- npx")
	if path < 0 || baked < 0 || npx < 0 || path >= baked || baked >= npx {
		t.Fatalf("PATH at %d, baked at %d, npx at %d", path, baked, npx)
	}
}

func TestManagedCacheRootPrefersXdgAndFallsBackWhenItIsEmpty(t *testing.T) {
	// `TempDir` is absolute on every target; a hardcoded Unix-style
	// `/custom-cache` is relative on Windows and trips the absolute-path
	// guard the function promises on all platforms.
	xdg := filepath.Join(os.TempDir(), "mj-xdg-cache")
	home := filepath.Join(os.TempDir(), "mj-home")
	xdgRoot, err := ManagedHarnessCacheRoot(xdg, home)
	if err != nil {
		t.Fatalf("absolute XDG cache root: %v", err)
	}
	if want := filepath.Join(xdg, managedRuntimesDir, managedHarnessesDir); xdgRoot != want {
		t.Fatalf("%q, want %q", xdgRoot, want)
	}

	homeRoot, err := ManagedHarnessCacheRoot("", home)
	if err != nil {
		t.Fatalf("HOME fallback: %v", err)
	}
	if want := filepath.Join(home, ".cache", managedRuntimesDir, managedHarnessesDir); homeRoot != want {
		t.Fatalf("%q, want %q", homeRoot, want)
	}
	nodeRoot, err := ManagedNodeCacheRoot(xdg, home)
	if err != nil {
		t.Fatalf("managed Node cache root: %v", err)
	}
	if want := filepath.Join(xdg, managedRuntimesDir, managedNodeDir); nodeRoot != want {
		t.Fatalf("%q, want %q", nodeRoot, want)
	}

	if _, err := ManagedHarnessCacheRoot("relative-cache", home); err == nil {
		t.Fatal("a relative XDG cache root stays rejected on every target")
	}
}

func TestManagedManifestRejectsADifferentInstallID(t *testing.T) {
	install := ManagedHarnessInstallDir(t.TempDir(), HarnessKindCodex)
	if err := os.MkdirAll(install, 0o755); err != nil {
		t.Fatal(err)
	}
	matches, err := ManagedHarnessManifestMatches(install, HarnessKindCodex, Pin(HarnessKindCodex).InstallID)
	if err != nil || matches {
		t.Fatalf("missing manifest: %v %v", matches, err)
	}

	manifest := ManagedHarnessManifestForHarness(HarnessKindCodex)
	body, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(install, ManifestFile), body, 0o644); err != nil {
		t.Fatal(err)
	}
	matches, err = ManagedHarnessManifestMatches(install, HarnessKindCodex, Pin(HarnessKindCodex).InstallID)
	if err != nil || !matches {
		t.Fatalf("matching manifest: %v %v", matches, err)
	}
	matches, err = ManagedHarnessManifestMatches(install, HarnessKindCodex, "other-install")
	if err != nil || matches {
		t.Fatalf("different install id: %v %v", matches, err)
	}
}
