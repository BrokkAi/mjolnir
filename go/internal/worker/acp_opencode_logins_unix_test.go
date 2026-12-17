//go:build !windows

package worker

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The Windows launch imports OpenCode's staged logins itself instead of
// through a shell wrapper. The helper runs a direct child with the supervisor
// spec's executable and environment, so a Unix fixture can exercise it.
func TestImportOpencodeLoginsUsesSupervisorExecutableAndEnvironment(t *testing.T) {
	root := t.TempDir()
	out := filepath.Join(root, "out")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(root, "opencode")
	script := "#!/bin/sh\n" +
		"set -eu\n" +
		"printf '%s\\n' \"$@\" > \"$MJ_TEST_OUT/args\"\n" +
		"printf '%s' \"${XDG_CONFIG_HOME:-}\" > \"$MJ_TEST_OUT/xdg\"\n" +
		"printf '%s' \"${MJ_TEST_EXCLUDED:-}\" > \"$MJ_TEST_OUT/excluded\"\n" +
		"if [ \"${MJ_TEST_FAIL:-}\" = 1 ]; then echo 'bad login file' >&2; exit 3; fi\n"
	if err := os.WriteFile(executable, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	logins := filepath.Join(root, "staged", "mjolnir-credentials.json")
	if err := os.MkdirAll(filepath.Dir(logins), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logins, []byte("[]"), 0o644); err != nil {
		t.Fatal(err)
	}
	specPath := filepath.Join(root, "acp-supervisor.json")
	spec := AcpSupervisorSpec{
		Command: executable,
		Args:    []string{"acp"},
		Environment: map[string]string{
			"MJ_TEST_OUT":     out,
			"XDG_CONFIG_HOME": "/spec/home",
		},
		ExcludedEnvironment: []string{"MJ_TEST_EXCLUDED"},
		Cwd:                 root,
	}
	if err := spec.writeSpec(specPath); err != nil {
		t.Fatal(err)
	}
	launch := LaunchSpec{
		Command:        "/wrong/wrapper",
		Environment:    map[string]string{"MJ_TEST_OUT": out, "XDG_CONFIG_HOME": "/launch/home", "MJ_TEST_EXCLUDED": "1"},
		BridgeSpecPath: &specPath,
		Cwd:            root,
	}
	if err := importOpencodeLogins(context.Background(), &launch, logins); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(filepath.Join(out, "args"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Split(strings.TrimSuffix(string(args), "\n"), "\n"), []string{"auth", "import", "--standalone", logins}; !slices.Equal(got, want) {
		t.Fatalf("auth import args = %q, want %q", got, want)
	}
	home, err := os.ReadFile(filepath.Join(out, "xdg"))
	if err != nil || string(home) != "/spec/home" {
		t.Fatalf("XDG_CONFIG_HOME = %q, err = %v", home, err)
	}
	if excluded, err := os.ReadFile(filepath.Join(out, "excluded")); err != nil || string(excluded) != "" {
		t.Fatalf("excluded variable = %q, err = %v", excluded, err)
	}
	if err := os.Remove(filepath.Join(out, "args")); err != nil {
		t.Fatal(err)
	}
	if err := importOpencodeLogins(context.Background(), &launch, filepath.Join(root, "missing.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, "args")); !os.IsNotExist(err) {
		t.Fatalf("import ran without a staged login file: %v", err)
	}
	spec.Environment["MJ_TEST_FAIL"] = "1"
	if err := spec.writeSpec(specPath); err != nil {
		t.Fatal(err)
	}
	if err := importOpencodeLogins(context.Background(), &launch, logins); err == nil ||
		!strings.Contains(err.Error(), "bad login file") {
		t.Fatalf("failed import = %v", err)
	}
	// Hard-won: #1825: model discovery named no supervisor spec, so the import
	// ran on the worker itself and every Windows OpenCode profile had no models.
	launch.BridgeSpecPath = nil
	launch.Command = executable
	if err := os.Remove(filepath.Join(out, "args")); err != nil {
		t.Fatal(err)
	}
	if err := importOpencodeLogins(context.Background(), &launch, logins); err == nil {
		t.Fatal("import ran without a supervisor spec")
	}
	if _, err := os.Stat(filepath.Join(out, "args")); !os.IsNotExist(err) {
		t.Fatalf("import ran the launch's own command: %v", err)
	}
}
