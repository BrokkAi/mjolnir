// Port of mj-worker/src/acp/session_directories_tests.rs.

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// grokInitialize is what Grok Build 1.0.89 answers to `initialize`,
// recorded from the pinned binary: its `sessionCapabilities` has no
// `additionalDirectories`.
func grokInitialize(t *testing.T) map[string]any {
	t.Helper()
	data, err := os.ReadFile("testdata/acp/grok_1_0_89_initialize.json")
	if err != nil {
		t.Fatal(err)
	}
	var initialize map[string]any
	if err := json.Unmarshal(data, &initialize); err != nil {
		t.Fatal(err)
	}
	return initialize
}

// openSessionWithDirectories opens a session against a bridge that answers
// `initialize` with the given result and rejects a non-empty
// `additionalDirectories` the way Grok does, unless that result advertises
// the capability. A result whose `_meta.grokShell` is false is Grok Build 2.0,
// which takes directories within its own limits (grokUnifiedRefusal). Returns the warnings the worker raised and the directory
// lists the bridge received on the session request.
func openSessionWithDirectories(t *testing.T, initialize map[string]any, spec LaunchSpec) ([]string, []any) {
	t.Helper()
	client, bridge := acpDriveDuplex(64 * 1024)
	_, acceptsDirectories := jsonAt(initialize, "agentCapabilities", "sessionCapabilities", "additionalDirectories").(map[string]any)
	grokShell, hasGrokShell := jsonAt(initialize, "_meta", "grokShell").(bool)
	unified := hasGrokShell && !grokShell
	seenDone := make(chan []any, 1)
	go func() {
		var seen []any
		defer func() { seenDone <- seen }()
		lines := bufio.NewScanner(bridge)
		lines.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for lines.Scan() {
			var request map[string]any
			if err := json.Unmarshal(lines.Bytes(), &request); err != nil {
				panic(err)
			}
			id := request["id"]
			var response map[string]any
			switch jsonString(request["method"]) {
			case "initialize":
				response = map[string]any{"jsonrpc": "2.0", "id": id, "result": initialize}
			case "session/new", "session/load", "session/resume":
				directories := jsonAt(request, "params", "additionalDirectories")
				seen = append(seen, directories)
				list, _ := directories.([]any)
				refusal := ""
				switch {
				case acceptsDirectories || len(list) == 0:
				case !unified:
					refusal = "additionalDirectories is not supported: a session works only in its cwd"
				case jsonString(request["method"]) == "session/new":
					refusal = grokUnifiedRefusal(jsonString(jsonAt(request, "params", "cwd")), list)
				default:
					refusal = "this session's additional directories are not the ones it was created with"
				}
				if refusal != "" {
					response = map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{
						"code": -32602, "message": "Invalid params", "data": refusal}}
				} else {
					response = map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"sessionId": "grok-test"}}
				}
			default:
				continue
			}
			encoded, err := json.Marshal(response)
			if err != nil {
				panic(err)
			}
			if _, err := bridge.Write(append(encoded, '\n')); err != nil {
				break
			}
		}
	}()
	requests := newCommandChannel(4)
	eventsQueue := newRuntimeEventQueue(32)
	events := eventsQueue.rx
	driverDone := make(chan struct{})
	go func() {
		defer close(driverDone)
		_, _ = drive(context.Background(), client.clientTransport(), spec, requests, eventsQueue, NewShared[*OpenedSession](nil), false)
	}()
	var warnings []string
	for opened := false; !opened; {
		select {
		case <-events.Ready():
			event, _, _ := events.TryRecv()
			switch event := event.(type) {
			case core.RuntimeEventWarning:
				warnings = append(warnings, event.Message)
			case core.RuntimeEventSessionStarted:
				opened = true
			default:
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the session opens or the worker reports why not")
		}
	}
	requests.rx.Close()
	// Rust drops the event receiver: nothing more is read.
	go func() {
		for {
			if _, ok := events.Recv(context.Background()); !ok {
				return
			}
		}
	}()
	select {
	case <-driverDone:
	case <-time.After(10 * time.Second):
	}
	bridge.Close()
	var seen []any
	select {
	case seen = <-seenDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the bridge did not finish")
	}
	return warnings, seen
}

func specWithDirectories(t *testing.T) LaunchSpec {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	spec := acpDriveSpec("fake", core.HarnessKindGrok, core.ExecutionPolicyConfiguredApprovals, cwd)
	spec.Environment = map[string]string{"MJ_TOOL_CACHE_DIR": directoriesTestPath("/cache/tools")}
	spec.ProjectMemory = &core.ProjectMemoryLaunchConfig{
		ProjectKey:      "project",
		Root:            directoriesTestPath("/profile/memory"),
		RepositoryRoots: map[string]string{},
		MCPDelivery:     core.ProjectMemoryMcpDeliveryAcp,
	}
	spec.AdditionalDirectories = []string{
		directoriesTestPath("/workspace/second"), directoriesTestPath("/profile/memory"), directoriesTestPath("/cache/tools"),
	}
	return spec
}

// directoriesTestPath is a path absolute on this machine, which is where a
// worker reads its directories: a drive path on Windows.
func directoriesTestPath(path string) string {
	if runtime.GOOS == "windows" {
		return `C:` + filepath.FromSlash(path)
	}
	return path
}

// Hard-won: #1433: Grok Build rejects additionalDirectories and the session
// never started; the worker sent the memory root and tool cache to every
// harness that is not Claude or Muse.
func TestAnAgentWithoutTheAdditionalDirectoriesCapabilityGetsNoneAndThePersonIsTold(t *testing.T) {
	initialize := grokInitialize(t)
	if _, present := jsonAt(initialize, "agentCapabilities", "sessionCapabilities").(map[string]any)["additionalDirectories"]; present {
		t.Fatal("the recorded Grok response is the one that lacks the capability")
	}

	warnings, seen := openSessionWithDirectories(t, initialize, specWithDirectories(t))

	// An empty list is left off the wire.
	if len(seen) != 1 || seen[0] != nil {
		t.Fatalf("seen = %#v", seen)
	}
	var notice string
	for _, message := range warnings {
		if strings.Contains(message, "additional directories") {
			notice = message
			break
		}
	}
	if notice == "" {
		t.Fatalf("the dropped directories are reported: %#v", warnings)
	}
	if !strings.HasPrefix(notice, "Grok Build does not accept") {
		t.Fatal(notice)
	}
	for _, named := range []string{
		"workspace directory " + directoriesTestPath("/workspace/second"),
		"project memory " + directoriesTestPath("/profile/memory"),
		"tool cache " + directoriesTestPath("/cache/tools"),
	} {
		if !strings.Contains(notice, named) {
			t.Fatalf("%s missing from: %s", named, notice)
		}
	}
}

func TestAnAgentThatAdvertisesTheCapabilityReceivesEveryDirectory(t *testing.T) {
	initialize := grokInitialize(t)
	jsonAt(initialize, "agentCapabilities", "sessionCapabilities").(map[string]any)["additionalDirectories"] = map[string]any{}
	spec := specWithDirectories(t)
	expected := make([]any, len(spec.AdditionalDirectories))
	for i, directory := range spec.AdditionalDirectories {
		expected[i] = directory
	}

	warnings, seen := openSessionWithDirectories(t, initialize, spec)

	if len(seen) != 1 || !jsonEqual(seen[0], expected) {
		t.Fatalf("seen = %#v, want [%#v]", seen, expected)
	}
	for _, message := range warnings {
		if strings.Contains(message, "additional directories") {
			t.Fatalf("%#v", warnings)
		}
	}
}

// grokUnifiedRefusal is why Grok Build 2.0.31 refuses the directories of a
// `session/new`, or "" when it takes them: it resolves symlinks, and refuses a
// list in which two directories overlap or in which the working directory and
// every additional directory sit directly in one parent directory.
func grokUnifiedRefusal(cwd string, additional []any) string {
	all := []string{cwd}
	for _, directory := range additional {
		all = append(all, jsonString(directory))
	}
	for index, directory := range all {
		if resolved, err := filepath.EvalSymlinks(directory); err == nil {
			all[index] = resolved
		}
	}
	separator := string(filepath.Separator)
	for i := range all {
		for j := i + 1; j < len(all); j++ {
			a, b := all[i]+separator, all[j]+separator
			if strings.HasPrefix(a, b) || strings.HasPrefix(b, a) {
				return "directories overlap: " + all[i] + " and " + all[j]
			}
		}
	}
	parent := filepath.Dir(all[0])
	for _, directory := range all[1:] {
		if filepath.Dir(directory) != parent {
			return ""
		}
	}
	return "every directory is directly inside " + parent
}

// grokUnifiedInitialize is what Grok Build 2.0 answers to `initialize`: the
// 1.0.89 answer with `grokShell` false, which is what tells the versions
// apart (its `sessionCapabilities` still lack `additionalDirectories`).
func grokUnifiedInitialize(t *testing.T) map[string]any {
	t.Helper()
	initialize := grokInitialize(t)
	meta, ok := jsonAt(initialize, "_meta").(map[string]any)
	if !ok {
		t.Fatal("the recorded Grok response has _meta")
	}
	meta["grokShell"] = false
	meta["agentVersion"] = "2.0.31"
	return initialize
}

// grokUnifiedDirectoriesSpec is a Grok launch in cwd with the additional
// directories, whose GROK_HOME is its own empty directory.
func grokUnifiedDirectoriesSpec(t *testing.T, cwd string, additional ...string) LaunchSpec {
	t.Helper()
	spec := acpDriveSpec("fake", core.HarnessKindGrok, core.ExecutionPolicyConfiguredApprovals, cwd)
	spec.Environment = map[string]string{"GROK_HOME": t.TempDir()}
	spec.AdditionalDirectories = additional
	return spec
}

func makeDirectories(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func directoryNotices(warnings []string) []string {
	var notices []string
	for _, message := range warnings {
		if strings.Contains(message, "additional directories") {
			notices = append(notices, message)
		}
	}
	return notices
}

func anyStrings(values []string) []any {
	result := make([]any, len(values))
	for index, value := range values {
		result[index] = value
	}
	return result
}

// Grok Build 2.0 takes additional directories on session/new, but refuses a
// list that overlaps or whose directories all sit in one parent. The worker
// passes what it takes and names what it withholds.
func TestGrokBuild2NewSessionGetsTheDirectoriesItTakesAndTheRestAreNamed(t *testing.T) {
	home, elsewhere, third := t.TempDir(), t.TempDir(), t.TempDir()
	cwd := filepath.Join(home, "work")
	sibling, otherSibling := filepath.Join(home, "sibling"), filepath.Join(home, "other-sibling")
	apart, alsoApart := filepath.Join(elsewhere, "a"), filepath.Join(third, "b")
	child := filepath.Join(cwd, "child")
	alias := filepath.Join(elsewhere, "alias-of-cwd")
	makeDirectories(t, cwd, sibling, otherSibling, apart, alsoApart, child)
	if err := core.InstallDirectoryLink(cwd, alias); err != nil {
		t.Fatal(err)
	}

	for _, row := range []struct {
		name       string
		additional []string
		want       []string
		notice     string
	}{
		{"directories in other parents", []string{apart, alsoApart}, []string{apart, alsoApart}, ""},
		{"a sibling and a directory elsewhere", []string{sibling, apart}, []string{sibling, apart}, ""},
		{"siblings only", []string{sibling, otherSibling}, nil, "sit directly in the same parent directory"},
		{"a directory inside the working directory", []string{child, apart}, []string{apart}, "inside, or around the working directory"},
		{"a link to the working directory", []string{alias}, nil, "inside, or around the working directory"},
	} {
		t.Run(row.name, func(t *testing.T) {
			warnings, seen := openSessionWithDirectories(t, grokUnifiedInitialize(t), grokUnifiedDirectoriesSpec(t, cwd, row.additional...))
			var expected any
			if row.want != nil {
				expected = anyStrings(row.want)
			}
			if len(seen) != 1 || !jsonEqual(seen[0], expected) {
				t.Fatalf("seen = %#v, want [%#v]", seen, expected)
			}
			notices := directoryNotices(warnings)
			if row.notice == "" {
				if len(notices) != 0 {
					t.Fatalf("unexpected notice %#v", notices)
				}
				return
			}
			if len(notices) != 1 || !strings.Contains(notices[0], row.notice) {
				t.Fatalf("notices = %#v, want one with %q", notices, row.notice)
			}
		})
	}
}

// Grok Build 2.0 freezes a session's directories when it creates the session
// and refuses a different non-empty list on resume, so a resume passes none.
// The person hears of the additional directories the session never recorded,
// such as those of a session migrated from Grok Build 1.0, and of nothing else.
func TestGrokBuild2ResumePassesNoDirectoriesAndNamesOnlyTheUnrecordedOnes(t *testing.T) {
	home, elsewhere := t.TempDir(), t.TempDir()
	cwd, recorded, unrecorded := filepath.Join(home, "work"), filepath.Join(elsewhere, "a"), filepath.Join(elsewhere, "b")
	makeDirectories(t, cwd, recorded, unrecorded)
	const sessionID = "0198e3a6-1111-7222-8333-444455556666"
	writeMeta := func(spec *LaunchSpec, paths ...string) {
		dir := filepath.Join(spec.Environment["GROK_HOME"], "agent-host", "sessions", sessionID)
		makeDirectories(t, dir)
		encoded, err := json.Marshal(map[string]any{"workspacePaths": paths})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), encoded, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct {
		name   string
		write  func(spec *LaunchSpec)
		notice []string
	}{
		{"every directory recorded", func(spec *LaunchSpec) { writeMeta(spec, cwd, recorded, unrecorded) }, nil},
		{"one directory unrecorded", func(spec *LaunchSpec) { writeMeta(spec, cwd, recorded) }, []string{unrecorded}},
		{"no record of the session", func(spec *LaunchSpec) {}, []string{recorded, unrecorded}},
	} {
		t.Run(row.name, func(t *testing.T) {
			spec := grokUnifiedDirectoriesSpec(t, cwd, recorded, unrecorded)
			id := sessionID
			spec.ResumeSession = &id
			row.write(&spec)
			warnings, seen := openSessionWithDirectories(t, grokUnifiedInitialize(t), spec)
			if len(seen) != 1 || seen[0] != nil {
				t.Fatalf("a resume must pass no directories, seen = %#v", seen)
			}
			notices := directoryNotices(warnings)
			if len(row.notice) == 0 {
				if len(notices) != 0 {
					t.Fatalf("unexpected notice %#v", notices)
				}
				return
			}
			if len(notices) != 1 || !strings.Contains(notices[0], "keeps the directories a resumed session was created with") {
				t.Fatalf("notices = %#v", notices)
			}
			for _, named := range []string{recorded, unrecorded} {
				if want := slices.Contains(row.notice, named); strings.Contains(notices[0], named) != want {
					t.Fatalf("%s named = %v, want %v in: %s", named, !want, want, notices[0])
				}
			}
		})
	}
}

// A missing or non-boolean `grokShell` is unknown, and unknown keeps the
// directories from the agent, as Grok Build 1.0 needs.
func TestGrokWithoutABooleanGrokShellStillGetsNoDirectories(t *testing.T) {
	root, elsewhere := t.TempDir(), t.TempDir()
	cwd, apart := filepath.Join(root, "work"), filepath.Join(elsewhere, "a")
	makeDirectories(t, cwd, apart)
	for name, value := range map[string]any{"missing": nil, "not a boolean": "false"} {
		t.Run(name, func(t *testing.T) {
			initialize := grokUnifiedInitialize(t)
			meta := jsonAt(initialize, "_meta").(map[string]any)
			if value == nil {
				delete(meta, "grokShell")
			} else {
				meta["grokShell"] = value
			}
			warnings, seen := openSessionWithDirectories(t, initialize, grokUnifiedDirectoriesSpec(t, cwd, apart))
			if len(seen) != 1 || seen[0] != nil {
				t.Fatalf("seen = %#v", seen)
			}
			if len(directoryNotices(warnings)) != 1 {
				t.Fatalf("the person is told: %#v", warnings)
			}
		})
	}
}
