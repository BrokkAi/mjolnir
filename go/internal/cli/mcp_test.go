// Port of mj-cli/tests/mcp.rs. Rust runs the built `mj` binary; this runs the
// same command lines through the parser and the command, in a child process
// with its own MJ_CONFIG_DIR and MJ_DATA_DIR.

package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
			runErr = runCommand(context.Background(), parsed.command, parsed.workspace, parsed.noSplash, nil, DaemonHooks{})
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

// The command of `mcp add` is clap's trailing var arg: options may come before
// and between the name and the command, but from the command's first word on
// every word is the command's. Every expectation below is what clap 4.6.1
// parses the same `AddArgs` to (the Rust mj's arguments, with the global
// `--instance` and `--no-splash`), including `mj mcp add ctx npx -y pkg` and
// `mj mcp add ctx npx --env K=V`, which cobra read as options.
func TestMcpAddReadsItsCommandWordsAsClapDoes(t *testing.T) {
	// `--instance` and `--no-splash` also read MJ_INSTANCE and MJ_NO_SPLASH,
	// which a session's shell exports; the expectations are for neither set.
	unsetHelpEnvironment(t)
	parse := func(arguments ...string) (cli, error) {
		return parseCommandLine(append([]string{"mcp", "add"}, arguments...))
	}
	type added struct {
		name          string
		env           []string
		envFromEnv    []string
		envFromSecret []string
		command       []string
		instance      string
		noSplash      bool
	}
	for _, test := range []struct {
		arguments []string
		want      added
	}{
		{[]string{"ctx", "npx", "-y", "pkg"}, added{name: "ctx", command: []string{"npx", "-y", "pkg"}}},
		{[]string{"ctx", "npx", "--env", "K=V"}, added{name: "ctx", command: []string{"npx", "--env", "K=V"}}},
		{[]string{"ctx", "--env", "K=V", "npx", "-y", "pkg"}, added{name: "ctx", env: []string{"K=V"}, command: []string{"npx", "-y", "pkg"}}},
		{[]string{"ctx", "-y", "pkg"}, added{name: "ctx", command: []string{"-y", "pkg"}}},
		{[]string{"ctx", "--", "npx", "-y", "pkg"}, added{name: "ctx", command: []string{"npx", "-y", "pkg"}}},
		{[]string{"ctx", "--", "-weird"}, added{name: "ctx", command: []string{"-weird"}}},
		{[]string{"ctx", "--env=K=V", "--", "npx"}, added{name: "ctx", env: []string{"K=V"}, command: []string{"npx"}}},
		{
			[]string{"ctx", "--env", "K=V", "--env-from-env", "X=Y", "--env-from-secret", "S", "--", "npx", "--env", "Z"},
			added{name: "ctx", env: []string{"K=V"}, envFromEnv: []string{"X=Y"}, envFromSecret: []string{"S"}, command: []string{"npx", "--env", "Z"}},
		},
		{[]string{"--env", "K=V", "ctx", "npx"}, added{name: "ctx", env: []string{"K=V"}, command: []string{"npx"}}},
		{[]string{"ctx", "npx", "--", "extra"}, added{name: "ctx", command: []string{"npx", "--", "extra"}}},
		{[]string{"ctx", "--", "--", "x"}, added{name: "ctx", command: []string{"--", "x"}}},
		{[]string{"ctx", "--bogus", "npx"}, added{name: "ctx", command: []string{"--bogus", "npx"}}},
		{[]string{"ctx", "--env", "-x", "npx"}, added{name: "ctx", env: []string{"-x"}, command: []string{"npx"}}},
		{[]string{"ctx", "-", "npx"}, added{name: "ctx", command: []string{"-", "npx"}}},
		{[]string{"ctx", "--instance", "foo", "npx"}, added{name: "ctx", command: []string{"npx"}, instance: "foo"}},
		{[]string{"--instance=foo", "ctx", "npx"}, added{name: "ctx", command: []string{"npx"}, instance: "foo"}},
		{[]string{"ctx", "-i", "bar", "npx"}, added{name: "ctx", command: []string{"npx"}, instance: "bar"}},
		{[]string{"ctx", "npx", "--instance", "foo"}, added{name: "ctx", command: []string{"npx", "--instance", "foo"}}},
		{[]string{"ctx", "--no-splash", "npx"}, added{name: "ctx", command: []string{"npx"}, noSplash: true}},
		{[]string{"ctx", "npx", "-h"}, added{name: "ctx", command: []string{"npx", "-h"}}},
		{[]string{"ctx", "npx", "--help"}, added{name: "ctx", command: []string{"npx", "--help"}}},
	} {
		parsed, err := parse(test.arguments...)
		if err != nil {
			t.Fatalf("mcp add %q: %v", test.arguments, err)
		}
		add, ok := parsed.command.(commandMcp).args.command.(mcpCommandAdd)
		if !ok {
			t.Fatalf("mcp add %q: parsed %#v", test.arguments, parsed.command)
		}
		got := added{name: add.name, env: add.env, envFromEnv: add.envFromEnv, envFromSecret: add.envFromSecret,
			command: add.command, noSplash: parsed.noSplash}
		if parsed.instance != nil {
			got.instance = *parsed.instance
		}
		// An absent list equals an empty one.
		if !core.ValueEqual(got, test.want) {
			t.Fatalf("mcp add %q parsed to %+v, want %+v", test.arguments, got, test.want)
		}
	}

	for _, test := range []struct {
		arguments []string
		want      string
		kind      ErrorKind
	}{
		{[]string{"ctx"}, "the following required arguments were not provided:\n  <COMMAND>...", ErrorKindMissingRequiredArgument},
		{nil, "the following required arguments were not provided:\n  <NAME>\n  <COMMAND>...", ErrorKindMissingRequiredArgument},
		{[]string{"--"}, "the following required arguments were not provided:\n  <NAME>\n  <COMMAND>...", ErrorKindMissingRequiredArgument},
		{[]string{"ctx", "--env"}, "a value is required for '--env <KEY=VALUE>' but none was supplied", ErrorKindInvalidValue},
		{[]string{"ctx", "--env", "--env", "npx"}, "a value is required for '--env <KEY=VALUE>' but none was supplied", ErrorKindInvalidValue},
		{[]string{"ctx", "--env", "--", "npx"}, "a value is required for '--env <KEY=VALUE>' but none was supplied", ErrorKindInvalidValue},
		{[]string{"ctx", "-i"}, "a value is required for '--instance <NAME>' but none was supplied", ErrorKindInvalidValue},
		{[]string{"ctx", "--instance", "--no-splash", "npx"}, "a value is required for '--instance <NAME>' but none was supplied", ErrorKindInvalidValue},
		{[]string{"--bogus", "ctx", "npx"}, "unexpected argument '--bogus' found", ErrorKindUnknownArgument},
		{[]string{"-x"}, "unexpected argument '-x' found", ErrorKindUnknownArgument},
		{[]string{"ctx", "--no-splash=1", "npx"}, "unexpected value '1' for '--no-splash' found; no more were expected", ErrorKindTooManyValues},
		{[]string{"ctx", "--no-splash=true", "npx"}, "unexpected value 'true' for '--no-splash' found; no more were expected", ErrorKindTooManyValues},
	} {
		_, err := parse(test.arguments...)
		var usage *UsageError
		if !errors.As(err, &usage) || usage.Message != test.want {
			t.Fatalf("mcp add %q: error %v, want %q", test.arguments, err, test.want)
		}
		if usage.Kind != test.kind {
			t.Fatalf("mcp add %q: %s, want %s", test.arguments, usage.Kind, test.kind)
		}
	}

	// A help flag before the command asks for the help; after it, it is the
	// command's.
	for _, arguments := range [][]string{{"ctx", "-h", "npx"}, {"ctx", "--help", "npx"}, {"--help"}, {"ctx", "--env", "K=V", "-h"}} {
		if _, err := parse(arguments...); err == nil || !strings.Contains(err.Error(), "asked for help") {
			t.Fatalf("mcp add %q: %v, want a help request", arguments, err)
		}
	}
}

// clap refuses any value attached to a flag that takes none, `=true` as much
// as `=1`; the same command lines without a value parse.
func TestAFlagThatTakesNoValueRefusesAnyAttachedValue(t *testing.T) {
	for _, arguments := range [][]string{{"mcp", "list", "--json"}, {"--no-splash", "mcp", "list"}} {
		if _, err := parseCommandLine(arguments); err != nil {
			t.Fatalf("%q: %v", arguments, err)
		}
	}
	for _, test := range []struct {
		arguments []string
		flag      string
		value     string
	}{
		{[]string{"mcp", "list", "--json=true"}, "--json", "true"},
		{[]string{"mcp", "list", "--json=false"}, "--json", "false"},
		{[]string{"mcp", "list", "--json="}, "--json", ""},
		{[]string{"--no-splash=true", "mcp", "list"}, "--no-splash", "true"},
	} {
		_, err := parseCommandLine(test.arguments)
		var usage *UsageError
		want := "unexpected value '" + test.value + "' for '" + test.flag + "' found; no more were expected"
		if !errors.As(err, &usage) || usage.Message != want {
			t.Fatalf("%q: error %v, want %q", test.arguments, err, want)
		}
		if usage.Kind != ErrorKindTooManyValues {
			t.Fatalf("%q: %s, want %s", test.arguments, usage.Kind, ErrorKindTooManyValues)
		}
	}
}
