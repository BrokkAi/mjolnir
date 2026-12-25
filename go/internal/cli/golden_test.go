package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// unsetHelpEnvironment clears the variables whose values the help shows
// (`[env: MJ_INSTANCE=]`), as the Rust captures were taken without them.
func unsetHelpEnvironment(t *testing.T) {
	t.Helper()
	for _, name := range []string{"MJ_INSTANCE", "MJ_NO_SPLASH"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
}

// The expected files were captured from the Rust mj, so these golden tests
// hold the Go build to the same command-line surface.
func TestGoldenRootHelpMatchesTheRustBuild(t *testing.T) {
	unsetHelpEnvironment(t)
	for flag, golden := range map[string]string{"--help": "root-help.golden", "-h": "root-help-short.golden"} {
		var stdout, stderr bytes.Buffer
		if code := Main([]string{flag}, &stdout, &stderr, DaemonHooks{}); code != 0 {
			t.Fatalf("exit %d: %s", code, stderr.String())
		}
		assertGolden(t, golden, stdout.String())
	}
}

func TestGoldenUnknownCommandMatchesTheRustBuild(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := Main([]string{"nosuch"}, &stdout, &stderr, DaemonHooks{}); code != 2 {
		t.Fatalf("exit %d", code)
	}
	assertGolden(t, "unknown-command.golden", stderr.String())
}

// Every command and subcommand, hidden `setup` included, prints the help the
// Rust mj at the pinned commit prints: testdata/help holds `mj <command>
// --help` and testdata/help-short `mj <command> -h`, captured from that build
// with MJ_INSTANCE and MJ_NO_SPLASH unset. They differ where clap has a long
// help (`mj acp`, whose --on-exit values have their own help). `mj help
// <command>` prints the long help.
func TestGoldenHelpOfEveryCommandMatchesTheRustBuild(t *testing.T) {
	unsetHelpEnvironment(t)
	entries, err := os.ReadDir(filepath.Join("testdata", "help"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("no help captures in testdata/help")
	}
	for _, entry := range entries {
		name := strings.TrimSuffix(entry.Name(), ".txt")
		command := strings.Split(name, "_")
		for _, invocation := range []struct {
			args   []string
			golden string
		}{
			{append(slices.Clone(command), "--help"), filepath.Join("help", entry.Name())},
			{append(slices.Clone(command), "-h"), filepath.Join("help-short", entry.Name())},
			{append([]string{"help"}, command...), filepath.Join("help", entry.Name())},
		} {
			t.Run(strings.Join(invocation.args, " "), func(t *testing.T) {
				var stdout, stderr bytes.Buffer
				if code := Main(invocation.args, &stdout, &stderr, DaemonHooks{}); code != 0 {
					t.Fatalf("exit %d: %s", code, stderr.String())
				}
				assertGolden(t, invocation.golden, stdout.String())
			})
		}
	}
}

// The files in testdata/usage-errors were captured from the Rust mj at the
// pinned commit with the same command lines (and MJ_INSTANCE=go-e2e for
// global-from-environment). The command lines are parsed, never run.
//
// Hard-won: 9fca71682: a global option given before the command, or none from the environment, changed the usage line
func TestGoldenUsageErrorsNameTheGlobalsInTheCommandsOwnMatcher(t *testing.T) {
	for _, test := range []struct {
		name, environment string
		args              []string
	}{
		{"global-before-command", "", []string{"--instance", "go-e2e", "usage", "--session", "a", "--parent", "b"}},
		{"global-after-command", "", []string{"usage", "--instance", "go-e2e", "--session", "a", "--parent", "b"}},
		{"global-from-environment", "go-e2e", []string{"usage", "--session", "a", "--parent", "b"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertParseErrorGolden(t, test.name, test.environment, test.args)
		})
	}
}

// Hard-won: 9b162d865: a repeated flag was accepted, and a global given once before and once after a command was refused
func TestGoldenRepeatedArgumentsAreRefusedPerCommandLevel(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
	}{
		{"repeated-flag", []string{"--instance", "go-port-golden", "sessions", "--json", "--json"}},
		{"global-repeated-at-one-level", []string{"--instance", "go-port-golden", "usage", "--no-splash", "--no-splash"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertParseErrorGolden(t, test.name, "", test.args)
		})
	}
	if _, err := parseCommandLine([]string{"--instance", "go-port-golden", "usage", "--instance", "go-port-golden"}); err != nil {
		t.Fatalf("global option at both levels: %v", err)
	}
}

// A usage error repeats the arguments as typed. Their control characters
// must print escaped, so none clears the screen, rings the bell, moves the
// cursor or reorders the text.
func TestGoldenUsageErrorEscapesControlCharactersInArguments(t *testing.T) {
	assertParseErrorGolden(t, "control-characters-in-arguments", "", []string{"--instance", "go-port-golden", "sessions", "a\x1b[2Jb\rc\x07\u202eevil\xff"})
	assertParseErrorGolden(t, "control-characters-in-a-value", "", []string{"--instance", "go-port-golden", "move", "--queue", "x\x1b]0;title\x07"})
}

// Hard-won: 9fd6c692b: an option given no value did not list the values it takes
func TestGoldenMissingValueListsThePossibleValues(t *testing.T) {
	assertParseErrorGolden(t, "missing-value-of-enumerated-option", "", []string{"--instance", "go-port-golden", "move", "--queue"})
}

// The command line is read word by word as clap reads it, and a mistake
// prints clap's tips and the usage of the arguments given. The files were
// captured from the Rust mj built at the same commit, with the same command
// lines and variables. Until the Go build read the command line itself, an
// option took a following option as its value (`mj daemon fence --to --help`
// fenced the store as moved to "--help"), `--help` lost to a later mistake,
// no error carried a tip, and MJ_NO_SPLASH=1 was accepted.
//
// Hard-won: #1885: the first black-box comparison of the two builds found 3501 of 6075 command lines answered differently
func TestGoldenUsageErrorsReadTheCommandLineAsClapDoes(t *testing.T) {
	for _, test := range []struct {
		name        string
		environment map[string]string
		args        []string
	}{
		{"option-then-option", nil, []string{"daemon", "fence", "--to", "--help"}},
		{"option-then-unknown-short", nil, []string{"--instance", "-1", "sessions"}},
		{"repeated-option-before-unknown", nil, []string{"--instance", "a", "--instance", "b", "--zzz"}},
		{"similar-argument", nil, []string{"sessions", "--jsonx", "--all"}},
		{"similar-subcommands", nil, []string{"imag"}},
		{"argument-of-a-later-subcommand", nil, []string{"--json", "sessions"}},
		{"similar-value", nil, []string{"move", "--queue", "star"}},
		{"missing-subcommand", nil, []string{"daemon", "--no-splash"}},
		{"help-of-unknown-subcommand", nil, []string{"help", "daemon", "zzz"}},
		{"help-of-help-subcommand", nil, []string{"help", "help", "zzz"}},
		{"flag-given-a-value-names-the-argument-group", nil, []string{"--no-splash", "--instance=a", "--no-splash=zzz"}},
		{"empty-path", nil, []string{"go", "--path="}},
		{"subcommand-after-escape", nil, []string{"--", "sessions"}},
		{"unknown-short-names-the-escape", nil, []string{"prompt", "-Z"}},
		{"conflict-with-a-group", nil, []string{"move", "--session", "s", "--cancel", "--target", "t"}},
		{"required-when-another-has-a-value", nil, []string{"export", "--session", "s", "--kind", "branch"}},
		{"hyphen-value-of-an-option", nil, []string{"migrate", "--ssh-arg", "-oPort=1", "--zzz"}},
		{"trailing-command-missing-its-option", nil, []string{"daemon-wait-exit", "prog", "--exit-dir", "d"}},
		{"environment-flag-value", map[string]string{"MJ_NO_SPLASH": "1"}, []string{"sessions"}},
		{"environment-flag-counts-as-given", map[string]string{"MJ_NO_SPLASH": "true"}, []string{"daemon"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertParseErrorGoldenIn(t, test.name, test.environment, test.args)
		})
	}
}

// Help and the version answer where they stand on the command line: a
// mistake after them is never read, and one before them wins.
func TestHelpAndVersionAnswerWhereTheyStand(t *testing.T) {
	unsetHelpEnvironment(t)
	for _, test := range []struct {
		args   []string
		golden string
	}{
		{[]string{"--help", "--zzz"}, "root-help.golden"},
		{[]string{"-hZ"}, "root-help-short.golden"},
		{[]string{"--help", "--version"}, "root-help.golden"},
		{[]string{"sessions", "--json", "--help", "--zzz"}, filepath.Join("help", "sessions.txt")},
		{[]string{"help", "sessions"}, filepath.Join("help", "sessions.txt")},
		{[]string{"daemon", "help", "stop"}, filepath.Join("help", "daemon_stop.txt")},
	} {
		var stdout, stderr bytes.Buffer
		if code := Main(test.args, &stdout, &stderr, DaemonHooks{}); code != 0 {
			t.Fatalf("%q: exit %d: %s", test.args, code, stderr.String())
		}
		assertGolden(t, test.golden, stdout.String())
	}
	var stdout, stderr bytes.Buffer
	if code := Main([]string{"--version", "--help", "--zzz"}, &stdout, &stderr, DaemonHooks{}); code != 0 || stdout.String() != "mj "+Version+"\n" {
		t.Fatalf("--version --help --zzz: exit %d, printed %q, %q", code, stdout.String(), stderr.String())
	}
}

// The files in testdata/error-report were captured from the Rust mj at the
// pinned commit, run from this directory with its own MJ_DATA_DIR and
// MJ_CONFIG_DIR and the same command lines. A failed command prints anyhow's
// report: the context, then its cause on its own line under "Caused by:",
// an OS error read as Rust's io::Error ("(os error N)"). The command runs as
// Main runs it, without the process setup around it (runMain), which a test
// binary cannot do: it has no build identity.
//
// Hard-won: 5425a414d: a failed command printed its causes on one line, a file error in Go's words
func TestGoldenFailedCommandsReportTheirErrorsAsTheRustBuild(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_ERROR_REPORT_CHILD") {
		return
	}
	unsetHelpEnvironment(t)
	// The captures ran outside a session; inside one, `mj prompt` refuses.
	for _, name := range []string{"MJ_SESSION_ID", "MJ_SESSION_BASH_ENV"} {
		t.Setenv(name, "")
		check(t, os.Unsetenv(name))
	}
	// An OS error is worded and numbered by the system that raised it, so
	// the two reports that end in one have a second capture, <name>-windows,
	// taken from the Go mj on a Windows host.
	for _, test := range []struct {
		name    string
		args    []string
		windows bool
	}{
		{"missing-prompt-file", []string{"prompt", "--session", "abc", "--prompt-file", "/nonexistent/prompt.txt"}, true},
		{"response-file-is-a-directory", []string{"respond", "--session", "abc", "--elicitation", "e", "--response-file", "testdata/error-report"}, true},
		{"prompt-file-not-utf8", []string{"prompt", "--session", "abc", "--prompt-file", "testdata/error-report/invalid-utf8-prompt"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			parsed, err := parseCommandLine(test.args)
			check(t, err)
			var stderr bytes.Buffer
			result := runCommand(context.Background(), parsed.command, parsed.workspace, parsed.noSplash, nil, DaemonHooks{})
			if code := reportError(&stderr, result); code != 1 {
				t.Fatalf("exit %d: %s", code, stderr.String())
			}
			golden := test.name
			if runtime.GOOS == "windows" && test.windows {
				golden += "-windows"
			}
			assertGolden(t, filepath.Join("error-report", golden+".txt"), stderr.String())
		})
	}
}

// assertParseErrorGolden parses args, which must fail, and compares what mj
// prints for the failure with testdata/usage-errors/<name>.txt.
func assertParseErrorGolden(t *testing.T, name, instance string, args []string) {
	t.Helper()
	environment := map[string]string{}
	if instance != "" {
		environment["MJ_INSTANCE"] = instance
	}
	assertParseErrorGoldenIn(t, name, environment, args)
}

// assertParseErrorGoldenIn is assertParseErrorGolden with the variables the
// command line reads set as environment gives them.
func assertParseErrorGoldenIn(t *testing.T, name string, environment map[string]string, args []string) {
	t.Helper()
	unsetHelpEnvironment(t)
	for variable, value := range environment {
		t.Setenv(variable, value)
	}
	_, err := parseCommandLine(args)
	if err == nil {
		t.Fatalf("%q parsed", args)
	}
	var stderr bytes.Buffer
	if code := reportError(&stderr, err); code != 2 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	assertGolden(t, filepath.Join("usage-errors", name+".txt"), stderr.String())
}

func assertGolden(t *testing.T, name, actual string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	expected, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(expected) != actual {
		t.Errorf("%s differs:\n--- expected\n%s\n--- actual\n%s", name, expected, actual)
	}
}
