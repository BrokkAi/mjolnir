// Port of mj-worker/src/acp/session_directories_tests.rs.

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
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
// the capability. Returns the warnings the worker raised and the directory
// lists the bridge received on the session request.
func openSessionWithDirectories(t *testing.T, initialize map[string]any, spec LaunchSpec) ([]string, []any) {
	t.Helper()
	client, bridge := acpDriveDuplex(64 * 1024)
	_, acceptsDirectories := jsonAt(initialize, "agentCapabilities", "sessionCapabilities", "additionalDirectories").(map[string]any)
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
				if list, ok := directories.([]any); !acceptsDirectories && ok && len(list) > 0 {
					response = map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{
						"code": -32602, "message": "Invalid params",
						"data": "additionalDirectories is not supported: a session works only in its cwd"}}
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

// newGrokSession opens a new Grok Build session on a fake that applies the
// 2.0 binary's directory rules, and returns what the worker sent and said.
func newGrokSession(t *testing.T, f *grokFixture, grokShell *bool, additional ...string) ([]string, []grokWireRequest, error) {
	t.Helper()
	spec := acpDriveSpec("grok", core.HarnessKindGrok, core.ExecutionPolicyConfiguredApprovals, f.cwd)
	spec.AdditionalDirectories = additional
	fake := &grokFake{home: f.home, nativeID: f.nativeID}
	warnings, err := openGrokSession(t, grokInitializeAs(t, grokShell), spec, fake.respond)
	return warnings, fake.wireRequests(), err
}

func TestAGrok2NewSessionGetsTheDirectoriesItAccepts(t *testing.T) {
	f := newGrokFixture(t)
	ex1, ex2 := f.dir("ex1"), f.dir("ex2")

	warnings, requests, err := newGrokSession(t, f, grokShellIs(false), ex1, ex2)
	if err != nil {
		t.Fatal(err)
	}

	if len(requests) != 1 || requests[0].method != "session/new" || !slices.Equal(requests[0].directories, f.canonicals(ex1, ex2)) {
		t.Fatalf("requests = %#v", requests)
	}
	if notice := grokMentionsDirectories(warnings); notice != "" {
		t.Fatalf("nothing was withheld: %q", notice)
	}
}

func TestAGrok2NewSessionWithholdsDirectoriesThatOverlapAndSaysWhich(t *testing.T) {
	f := newGrokFixture(t)
	ex1 := f.dir("ex1")
	inside := f.dir("work/checkout/inside")
	parent := filepath.Dir(f.cwd)

	warnings, requests, err := newGrokSession(t, f, grokShellIs(false), inside, parent, ex1, ex1)
	if err != nil {
		t.Fatal(err)
	}

	if len(requests) != 1 || !slices.Equal(requests[0].directories, f.canonicals(ex1)) {
		t.Fatalf("requests = %#v", requests)
	}
	notice := grokMentionsDirectories(warnings)
	if !strings.Contains(notice, "workspace directory "+parent) {
		t.Fatalf("the directory that contains the working directory is named: %q", notice)
	}
	// A directory inside one the agent already reaches loses nothing.
	if strings.Contains(notice, inside) {
		t.Fatalf("a directory inside the working directory is not reported: %q", notice)
	}
}

func TestAGrok2NewSessionWithholdsDirectoriesThatAllShareTheWorkingDirectorysParent(t *testing.T) {
	f := newGrokFixture(t)
	sibling, otherSibling := f.dir("work/sibling"), f.dir("work/other-sibling")

	warnings, requests, err := newGrokSession(t, f, grokShellIs(false), sibling, otherSibling)
	if err != nil {
		t.Fatal(err)
	}

	if len(requests) != 1 || requests[0].directories != nil {
		t.Fatalf("requests = %#v", requests)
	}
	notice := grokMentionsDirectories(warnings)
	for _, named := range []string{"workspace directory " + sibling, "workspace directory " + otherSibling} {
		if !strings.Contains(notice, named) {
			t.Fatalf("%s is missing from %q", named, notice)
		}
	}
}

func TestAGrok2NewSessionKeepsSiblingsWhenOneDirectoryLivesElsewhere(t *testing.T) {
	f := newGrokFixture(t)
	sibling, other := f.dir("work/sibling"), f.dir("other")

	warnings, requests, err := newGrokSession(t, f, grokShellIs(false), sibling, other)
	if err != nil {
		t.Fatal(err)
	}

	if len(requests) != 1 || !slices.Equal(requests[0].directories, f.canonicals(sibling, other)) {
		t.Fatalf("requests = %#v", requests)
	}
	if notice := grokMentionsDirectories(warnings); notice != "" {
		t.Fatalf("nothing was withheld: %q", notice)
	}
}

func TestAGrok2NewSessionWithholdsAnOptionalDirectoryThatDoesNotResolve(t *testing.T) {
	f := newGrokFixture(t)
	ex1 := f.dir("ex1")
	missing := filepath.Join(f.base, "missing")

	warnings, requests, err := newGrokSession(t, f, grokShellIs(false), missing, ex1)
	if err != nil {
		t.Fatal(err)
	}

	if len(requests) != 1 || !slices.Equal(requests[0].directories, f.canonicals(ex1)) {
		t.Fatalf("requests = %#v", requests)
	}
	if notice := grokMentionsDirectories(warnings); !strings.Contains(notice, "workspace directory "+missing) {
		t.Fatalf("the unresolved directory is named: %q", notice)
	}
}

func TestAGrok2NewSessionFailsWhenItsWorkingDirectoryDoesNotResolve(t *testing.T) {
	f := newGrokFixture(t)
	ex1 := f.dir("ex1")
	spec := acpDriveSpec("grok", core.HarnessKindGrok, core.ExecutionPolicyConfiguredApprovals, filepath.Join(f.base, "gone"))
	spec.AdditionalDirectories = []string{ex1}
	fake := &grokFake{home: f.home, nativeID: f.nativeID}

	_, err := openGrokSession(t, grokInitializeAs(t, grokShellIs(false)), spec, fake.respond)

	if err == nil || !strings.Contains(err.Error(), "working directory") {
		t.Fatalf("err = %v", err)
	}
	if requests := fake.wireRequests(); len(requests) != 0 {
		t.Fatalf("a session was requested: %#v", requests)
	}
}

// Only a binary that says it is the 2.0 one takes the list: the 1.0 shell and
// an answer without the flag keep the withholding that protects them.
func TestAGrokBinaryThatIsNotKnownToBe2GetsNoDirectoriesOnANewSession(t *testing.T) {
	for name, shell := range map[string]*bool{"the 1.0 shell": grokShellIs(true), "no grokShell flag": nil} {
		t.Run(name, func(t *testing.T) {
			f := newGrokFixture(t)
			ex1 := f.dir("ex1")

			warnings, requests, err := newGrokSession(t, f, shell, ex1)
			if err != nil {
				t.Fatal(err)
			}

			if len(requests) != 1 || requests[0].directories != nil {
				t.Fatalf("requests = %#v", requests)
			}
			if notice := grokMentionsDirectories(warnings); !strings.HasPrefix(notice, "Grok Build does not accept") {
				t.Fatalf("notice = %q", notice)
			}
		})
	}
}

// grokIdentity resolves a path as the file system of the platform under
// test would: to itself.
func grokIdentity(path string) (string, error) { return path, nil }

func TestGrokWorkspaceSelectionOnWindowsIgnoresCaseInVolumesAndNames(t *testing.T) {
	spec := acpDriveSpec("grok", core.HarnessKindGrok, core.ExecutionPolicyConfiguredApprovals, `C:\Work\Repo`)
	spec.AdditionalDirectories = []string{`c:\work\repo\subdir`, `c:\WORK`, `D:\Tools\`, `d:\tools\cache`}

	cwd, accepted, notice, err := selectGrokWorkspaceDirectoriesOn(&spec, true, grokIdentity)
	if err != nil {
		t.Fatal(err)
	}

	if cwd != `C:\Work\Repo` || !slices.Equal(accepted, []string{`D:\Tools`}) {
		t.Fatalf("cwd = %q, accepted = %q", cwd, accepted)
	}
	if notice == nil || !strings.Contains(notice.English(), `c:\WORK`) || strings.Contains(notice.English(), `subdir`) {
		t.Fatalf("notice = %v", notice)
	}
}

func TestGrokWorkspaceSelectionOnWindowsFindsOneSharedParentAcrossCase(t *testing.T) {
	spec := acpDriveSpec("grok", core.HarnessKindGrok, core.ExecutionPolicyConfiguredApprovals, `C:\Parent\RepoA`)
	spec.AdditionalDirectories = []string{`c:\parent\RepoB`}

	_, accepted, notice, err := selectGrokWorkspaceDirectoriesOn(&spec, true, grokIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if len(accepted) != 0 || notice == nil || !strings.Contains(notice.English(), `c:\parent\RepoB`) {
		t.Fatalf("accepted = %q, notice = %v", accepted, notice)
	}

	spec.AdditionalDirectories = append(spec.AdditionalDirectories, `C:\Elsewhere\Cache`)
	_, accepted, notice, err = selectGrokWorkspaceDirectoriesOn(&spec, true, grokIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(accepted, []string{`c:\parent\RepoB`, `C:\Elsewhere\Cache`}) || notice != nil {
		t.Fatalf("accepted = %q, notice = %v", accepted, notice)
	}
}

func TestGrokWorkspaceSelectionOnUnixKeepsCaseDistinctDirectoriesApart(t *testing.T) {
	spec := acpDriveSpec("grok", core.HarnessKindGrok, core.ExecutionPolicyConfiguredApprovals, "/work/Repo")
	spec.AdditionalDirectories = []string{"/work/repo/inner", "/other/Repo"}

	_, accepted, notice, err := selectGrokWorkspaceDirectoriesOn(&spec, false, grokIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(accepted, []string{"/work/repo/inner", "/other/Repo"}) || notice != nil {
		t.Fatalf("accepted = %q, notice = %v", accepted, notice)
	}
}

func TestGrokWorkspaceSelectionRefusesAnUnresolvableWorkingDirectory(t *testing.T) {
	spec := acpDriveSpec("grok", core.HarnessKindGrok, core.ExecutionPolicyConfiguredApprovals, "/work/Repo")
	spec.AdditionalDirectories = []string{"/other"}
	gone := errors.New("no such directory")

	_, _, _, err := selectGrokWorkspaceDirectoriesOn(&spec, false, func(string) (string, error) { return "", gone })

	if !errors.Is(err, gone) {
		t.Fatalf("err = %v", err)
	}
}
