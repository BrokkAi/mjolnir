// Port of mj-cli/tests/mcp.rs. Rust runs the built `mj` binary; this runs the
// same command lines through the parser and the command, in a child process
// with its own MJ_CONFIG_DIR and MJ_DATA_DIR.

package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfiguredMcpServersRoundTripThroughTheCli(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_MCP_CHILD") {
		return
	}
	check(t, os.Unsetenv("MJ_INSTANCE"))
	mcp := func(args ...string) (string, error) {
		t.Helper()
		parsed, err := parseCommandLine(append([]string{"mcp"}, args...))
		check(t, err)
		var runErr error
		stdout := captureStdout(t, func() error {
			runErr = runCommand(context.Background(), parsed.command, parsed.workspace, parsed.noSplash)
			return nil
		})
		return stdout, runErr
	}
	if _, err := mcp("add", "context7", "--env", "CONTEXT7_API_KEY=literal", "--env-from-secret", "CONTEXT7_SECRET",
		"--", "npx", "-y", "@upstash/context7-mcp"); err != nil {
		t.Fatal(err)
	}
	listed, err := mcp("list", "--json")
	check(t, err)
	want := `[{"name":"context7","command":"npx","args":["-y","@upstash/context7-mcp"],"env":["CONTEXT7_API_KEY","CONTEXT7_SECRET"]}]` + "\n"
	if listed != want {
		t.Fatalf("list --json = %q, want %q", listed, want)
	}
	written, err := os.ReadFile(filepath.Join(os.Getenv("MJ_CONFIG_DIR"), "config.toml"))
	check(t, err)
	if !strings.Contains(string(written), `from_secret = "CONTEXT7_SECRET"`) || !strings.Contains(string(written), "literal") {
		t.Fatalf("config.toml: %s", written)
	}
	if _, err := mcp("remove", "context7"); err != nil {
		t.Fatal(err)
	}
	if listed, err := mcp("list"); err != nil || !strings.Contains(listed, "no configured MCP servers") {
		t.Fatalf("list = %q, %v", listed, err)
	}
	if _, err := mcp("add", "mj-agents", "--", "false"); err == nil || !strings.Contains(err.Error(), "reserved by Mjolnir") {
		t.Fatalf("a reserved name was accepted: %v", err)
	}
}
