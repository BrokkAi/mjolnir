package worker

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// grokInitializeAs is Grok Build's recorded `initialize` answer with
// `_meta.grokShell` set as given: false loads the recorded 2.0.31 fixture,
// true loads the recorded 1.0.89 fixture, and nil strips `_meta.grokShell`.
func grokInitializeAs(t *testing.T, grokShell *bool) map[string]any {
	t.Helper()
	if grokShell != nil && !*grokShell {
		data, err := os.ReadFile("testdata/acp/grok_2_0_31_initialize.json")
		if err != nil {
			t.Fatal(err)
		}
		var initialize map[string]any
		if err := json.Unmarshal(data, &initialize); err != nil {
			t.Fatal(err)
		}
		return initialize
	}
	initialize := grokInitialize(t)
	meta, ok := initialize["_meta"].(map[string]any)
	if !ok {
		t.Fatal("the recorded initialize answer has a _meta object")
	}
	if grokShell == nil {
		delete(meta, "grokShell")
	} else {
		meta["grokShell"] = *grokShell
	}
	return initialize
}

func grokShellIs(value bool) *bool { return &value }

// openGrokSession opens one session against a bridge that answers
// `initialize` with the given result and every session request with respond.
// It returns the warnings the worker raised and the error that stopped the
// session from opening, if any.
func openGrokSession(t *testing.T, initialize map[string]any, spec LaunchSpec, respond func(method string, params map[string]any) (any, map[string]any)) ([]string, error) {
	t.Helper()
	client, bridge := acpDriveDuplex(64 * 1024)
	go func() {
		lines := bufio.NewScanner(bridge)
		lines.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for lines.Scan() {
			var request map[string]any
			if err := json.Unmarshal(lines.Bytes(), &request); err != nil {
				panic(err)
			}
			id := request["id"]
			method := jsonString(request["method"])
			var response map[string]any
			switch method {
			case "initialize":
				response = map[string]any{"jsonrpc": "2.0", "id": id, "result": initialize}
			case "session/new", "session/load", "session/resume":
				params, _ := request["params"].(map[string]any)
				result, failure := respond(method, params)
				if failure != nil {
					response = map[string]any{"jsonrpc": "2.0", "id": id, "error": failure}
				} else {
					response = map[string]any{"jsonrpc": "2.0", "id": id, "result": result}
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
	driverDone := make(chan error, 1)
	go func() {
		_, err := drive(context.Background(), client.clientTransport(), spec, requests, eventsQueue, NewShared[*OpenedSession](nil), false)
		driverDone <- err
	}()
	var warnings []string
	collect := func() (started bool) {
		for {
			event, ok, _ := events.TryRecv()
			if !ok {
				return started
			}
			switch event := event.(type) {
			case core.RuntimeEventWarning:
				warnings = append(warnings, event.Message)
			case core.RuntimeEventSessionStarted:
				started = true
			default:
			}
		}
	}
	for started := false; !started; {
		select {
		case <-events.Ready():
			started = collect()
		case err := <-driverDone:
			collect()
			bridge.Close()
			return warnings, err
		case <-time.After(10 * time.Second):
			t.Fatal("the session opens or the worker reports why not")
		}
	}
	requests.rx.Close()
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
	return warnings, nil
}

// grokWireRequest is one session request the fake bridge received.
type grokWireRequest struct {
	method string
	// directories is what `additionalDirectories` held; nil when the request
	// left it off.
	directories []string
}

// grokFake plays Grok Build 2.0 for one home: it enforces the directory
// rules `session/new` applies and the ones `session/resume` applies to the
// workspace paths stored in `meta.json` and the cached `execConfig` row.
type grokFake struct {
	home     string
	nativeID string

	mu       sync.Mutex
	requests []grokWireRequest
}

func grokRPCError(reason string) map[string]any {
	return map[string]any{"code": -32602, "message": "Invalid params", "data": reason}
}

func grokRequestDirectories(params map[string]any) (string, []string) {
	var directories []string
	if list, ok := params["additionalDirectories"].([]any); ok {
		for _, item := range list {
			directories = append(directories, jsonString(item))
		}
	}
	return jsonString(params["cwd"]), directories
}

func (f *grokFake) wireRequests() []grokWireRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func (f *grokFake) respond(method string, params map[string]any) (any, map[string]any) {
	cwd, directories := grokRequestDirectories(params)
	f.mu.Lock()
	f.requests = append(f.requests, grokWireRequest{method: method, directories: directories})
	f.mu.Unlock()
	canonicalCwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return nil, grokRPCError("cwd does not resolve: " + err.Error())
	}
	if method == "session/new" {
		if reason := grokRejectsDirectories(canonicalCwd, directories); reason != "" {
			return nil, grokRPCError(reason)
		}
		return map[string]any{"sessionId": "grok-test"}, nil
	}
	store := filepath.Join(f.home, "agent-host", "sessions", f.nativeID)
	meta, err := os.ReadFile(filepath.Join(store, "meta.json"))
	if errors.Is(err, fs.ErrNotExist) {
		// A 1.0 session: this resume migrates it and it keeps its working
		// directory alone.
		if len(directories) > 0 {
			return nil, grokRPCError("worktree_refused: the session has no workspace paths beyond its cwd")
		}
		if err := os.MkdirAll(store, 0o777); err != nil {
			panic(err)
		}
		body, err := json.Marshal(map[string]any{"schemaVersion": 3, "workspacePaths": []string{canonicalCwd}})
		if err != nil {
			panic(err)
		}
		if err := os.WriteFile(filepath.Join(store, "meta.json"), body, 0o600); err != nil {
			panic(err)
		}
		if err := os.WriteFile(filepath.Join(store, "session.sqlite"), []byte("migrated"), 0o600); err != nil {
			panic(err)
		}
		return map[string]any{}, nil
	}
	if err != nil {
		panic(err)
	}
	var stored struct {
		WorkspacePaths []string `json:"workspacePaths"`
	}
	if err := json.Unmarshal(meta, &stored); err != nil {
		panic(err)
	}
	effective := stored.WorkspacePaths
	if cached, ok := grokCachedExecConfig(f.home, f.nativeID); ok {
		effective = cached
	}
	if len(effective) == 0 || effective[0] != canonicalCwd {
		return nil, grokRPCError(fmt.Sprintf("worktree_refused: the session's workspace %v does not start at %s", effective, canonicalCwd))
	}
	if !slices.Equal(directories, effective[1:]) {
		return nil, grokRPCError(fmt.Sprintf("worktree_refused: additionalDirectories %v must equal %v", directories, effective[1:]))
	}
	grokCacheExecConfig(f.home, f.nativeID, effective)
	return map[string]any{}, nil
}

// grokWithin: path is base or lies below it.
func grokWithin(path, base string) bool {
	relative, err := filepath.Rel(base, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// grokRejectsDirectories is Grok Build 2.0's rule for a new session, spelled
// independently of the worker's: no two of cwd and the directories overlap,
// and they do not all sit directly inside one parent.
func grokRejectsDirectories(canonicalCwd string, directories []string) string {
	all := []string{canonicalCwd}
	for _, directory := range directories {
		resolved, err := filepath.EvalSymlinks(directory)
		if err != nil {
			return "additional directory does not resolve: " + directory
		}
		all = append(all, resolved)
	}
	for i := range all {
		for j := i + 1; j < len(all); j++ {
			if grokWithin(all[i], all[j]) || grokWithin(all[j], all[i]) {
				return "overlaps " + all[j]
			}
		}
	}
	if len(all) > 1 && !slices.ContainsFunc(all, func(path string) bool { return filepath.Dir(path) != filepath.Dir(all[0]) }) {
		return "every folder of the session sits directly in " + filepath.Dir(all[0])
	}
	return ""
}

func grokDataDatabase(home string) *sql.DB {
	directory := filepath.Join(home, "agent-host")
	if err := os.MkdirAll(directory, 0o777); err != nil {
		panic(err)
	}
	db, err := sql.Open("sqlite", core.SQLiteFileURI(filepath.Join(directory, "data.sqlite"), "_pragma=busy_timeout(5000)"))
	if err != nil {
		panic(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`); err != nil {
		panic(err)
	}
	return db
}

func grokCacheExecConfig(home, nativeID string, workspacePaths []string) {
	db := grokDataDatabase(home)
	defer db.Close() //nolint:errcheck // test helper
	value, err := json.Marshal(map[string]any{"workspacePaths": workspacePaths, "model": "grok-test"})
	if err != nil {
		panic(err)
	}
	if _, err := db.Exec(`INSERT INTO ItemTable (key, value) VALUES (?, ?)`, grokExecConfigKey(nativeID), value); err != nil {
		panic(err)
	}
}

func grokCachedExecConfig(home, nativeID string) ([]string, bool) {
	if _, err := os.Stat(filepath.Join(home, "agent-host", "data.sqlite")); err != nil {
		return nil, false
	}
	db := grokDataDatabase(home)
	defer db.Close() //nolint:errcheck // test helper
	var value []byte
	switch err := db.QueryRow(`SELECT value FROM ItemTable WHERE key = ?`, grokExecConfigKey(nativeID)).Scan(&value); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, false
	case err != nil:
		panic(err)
	}
	var config struct {
		WorkspacePaths []string `json:"workspacePaths"`
	}
	if err := json.Unmarshal(value, &config); err != nil {
		panic(err)
	}
	return config.WorkspacePaths, true
}

// grokFixture is one worker root with a staged Grok home and the directories
// a session can be launched with.
type grokFixture struct {
	t         *testing.T
	root      string
	home      string
	base      string
	cwd       string
	sessionID string
	nativeID  string
	// launchHome is the GROK_HOME the launch names; the staged home unless a
	// test points it elsewhere.
	launchHome string
}

func newGrokFixture(t *testing.T) *grokFixture {
	t.Helper()
	temp := t.TempDir()
	f := &grokFixture{
		t:         t,
		base:      filepath.Join(temp, "projects"),
		root:      filepath.Join(temp, "worker"),
		sessionID: "mj-grok-session",
		nativeID:  "0196a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b",
	}
	f.home = filepath.Join(f.root, "profile")
	f.launchHome = f.home
	if err := os.MkdirAll(f.home, 0o777); err != nil {
		t.Fatal(err)
	}
	f.cwd = f.dir("work/checkout")
	return f
}

// dir creates a directory below the fixture's projects directory.
func (f *grokFixture) dir(relative string) string {
	f.t.Helper()
	path := filepath.Join(f.base, filepath.FromSlash(relative))
	if err := os.MkdirAll(path, 0o777); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *grokFixture) canonical(path string) string {
	f.t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		f.t.Fatal(err)
	}
	return resolved
}

func (f *grokFixture) canonicals(paths ...string) []string {
	f.t.Helper()
	var resolved []string
	for _, path := range paths {
		resolved = append(resolved, f.canonical(path))
	}
	return resolved
}

func (f *grokFixture) storeDir() string {
	return filepath.Join(f.home, "agent-host", "sessions", f.nativeID)
}

func (f *grokFixture) metaPath() string { return filepath.Join(f.storeDir(), "meta.json") }

func (f *grokFixture) dataPath() string { return filepath.Join(f.home, "agent-host", "data.sqlite") }

// writeStore writes a 2.0 session store whose meta.json holds these
// workspace paths next to fields this worker does not know.
func (f *grokFixture) writeStore(workspacePaths ...string) {
	f.t.Helper()
	if err := os.MkdirAll(f.storeDir(), 0o777); err != nil {
		f.t.Fatal(err)
	}
	paths, err := json.Marshal(workspacePaths)
	if err != nil {
		f.t.Fatal(err)
	}
	meta := fmt.Sprintf(`{
  "schemaVersion": 3,
  "sessionId": %q,
  "workspacePaths": %s,
  "latestRootBlobIdHex": "00ff",
  "customNumber": 12345678901234567890,
  "futureField": {"nested": [1, 2.5, null]}
}
`, f.nativeID, paths)
	if err := os.WriteFile(f.metaPath(), []byte(meta), 0o600); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.storeDir(), "session.sqlite"), []byte("SQLite format 3\x00 fixture"), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// cacheExecConfig caches the session's execution configuration the way a
// previous run of Grok Build on this home leaves it, beside an unrelated row.
func (f *grokFixture) cacheExecConfig(workspacePaths ...string) {
	f.t.Helper()
	grokCacheExecConfig(f.home, f.nativeID, workspacePaths)
	db := grokDataDatabase(f.home)
	defer db.Close() //nolint:errcheck // test helper
	if _, err := db.Exec(`INSERT INTO ItemTable (key, value) VALUES ('unrelated:key', 'unrelated value')`); err != nil {
		f.t.Fatal(err)
	}
}

func (f *grokFixture) storedWorkspacePaths() []string {
	f.t.Helper()
	body, err := os.ReadFile(f.metaPath())
	if err != nil {
		f.t.Fatal(err)
	}
	var stored struct {
		WorkspacePaths []string `json:"workspacePaths"`
	}
	if err := json.Unmarshal(body, &stored); err != nil {
		f.t.Fatal(err)
	}
	return stored.WorkspacePaths
}

func (f *grokFixture) unrelatedRowSurvives() bool {
	f.t.Helper()
	db := grokDataDatabase(f.home)
	defer db.Close() //nolint:errcheck // test helper
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM ItemTable WHERE key = 'unrelated:key'`).Scan(&count); err != nil {
		f.t.Fatal(err)
	}
	return count == 1
}

// reopenSpec is the launch of a resumed session with a supervisor spec, as a
// real launch has.
func (f *grokFixture) reopenSpec(additional ...string) LaunchSpec {
	f.t.Helper()
	spec := acpDriveSpec("grok", core.HarnessKindGrok, core.ExecutionPolicyConfiguredApprovals, f.cwd)
	spec.AdditionalDirectories = additional
	spec.ResumeSession = &f.nativeID
	environment := map[string]string{"GROK_HOME": f.launchHome, "MJ_SESSION_ID": f.sessionID}
	spec.Environment = environment
	bridgePath := filepath.Join(f.root, "acp-supervisor.json")
	bridge := AcpSupervisorSpec{Command: "grok", Cwd: f.cwd, Environment: environment}
	if err := bridge.writeSpec(bridgePath); err != nil {
		f.t.Fatal(err)
	}
	spec.BridgeSpecPath = &bridgePath
	return spec
}

// reopen prepares the bridge as runBridge does and, only when that succeeds,
// opens the session on a fake bridge for the given binary.
func (f *grokFixture) reopen(spec LaunchSpec, grokShell *bool) ([]string, []grokWireRequest, error) {
	f.t.Helper()
	if err := finalizeSessionBridge(&spec); err != nil {
		return nil, nil, err
	}
	fake := &grokFake{home: f.home, nativeID: f.nativeID}
	warnings, err := openGrokSession(f.t, grokInitializeAs(f.t, grokShell), spec, fake.respond)
	return warnings, fake.wireRequests(), err
}

func (f *grokFixture) mustReopen(spec LaunchSpec) ([]string, []grokWireRequest) {
	f.t.Helper()
	warnings, requests, err := f.reopen(spec, grokShellIs(false))
	if err != nil {
		f.t.Fatal(err)
	}
	return warnings, requests
}

func grokRequireSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("this Windows account cannot create symbolic links: %v", err)
		}
		t.Fatal(err)
	}
}

func grokMentionsDirectories(warnings []string) string {
	for _, warning := range warnings {
		if strings.Contains(warning, "additional directories") {
			return warning
		}
	}
	return ""
}

// The same-home falsifier: Grok Build keeps the cached execConfig row and
// requires `session/resume` to send exactly the stored extras, so a reopen
// that added roots must clear the row and rewrite meta.json first.
func TestAGrok2ReopenThatAddsDirectoriesRewritesTheStoreAndClearsTheCachedConfiguration(t *testing.T) {
	f := newGrokFixture(t)
	ex1, ex2 := f.dir("ex1"), f.dir("ex2")
	f.writeStore(f.canonical(f.cwd))
	f.cacheExecConfig(f.canonical(f.cwd))

	warnings, requests := f.mustReopen(f.reopenSpec(ex1, ex2))

	want := f.canonicals(ex1, ex2)
	if len(requests) != 1 || requests[0].method != "session/resume" || !slices.Equal(requests[0].directories, want) {
		t.Fatalf("requests = %#v, want one resume with %q", requests, want)
	}
	if got := f.storedWorkspacePaths(); !slices.Equal(got, append([]string{f.canonical(f.cwd)}, want...)) {
		t.Fatalf("meta.json workspacePaths = %q", got)
	}
	if notice := grokMentionsDirectories(warnings); notice != "" {
		t.Fatalf("nothing was withheld: %q", notice)
	}
	if !f.unrelatedRowSurvives() {
		t.Fatal("only the session's execConfig row is cleared")
	}
}

func TestAGrok2ReopenThatReplacesAndReordersDirectoriesFollowsTheLaunchWhileTheOldRootExists(t *testing.T) {
	f := newGrokFixture(t)
	ex1, ex2, ex3 := f.dir("ex1"), f.dir("ex2"), f.dir("ex3")
	f.writeStore(f.canonicals(f.cwd, ex1, ex2)...)
	f.cacheExecConfig(f.canonicals(f.cwd, ex1, ex2)...)

	_, requests := f.mustReopen(f.reopenSpec(ex3, ex2))

	want := f.canonicals(ex3, ex2)
	if len(requests) != 1 || !slices.Equal(requests[0].directories, want) {
		t.Fatalf("requests = %#v, want %q", requests, want)
	}
	if got := f.storedWorkspacePaths(); !slices.Equal(got, append([]string{f.canonical(f.cwd)}, want...)) {
		t.Fatalf("meta.json workspacePaths = %q", got)
	}
	if cached, _ := grokCachedExecConfig(f.home, f.nativeID); !slices.Equal(cached, append([]string{f.canonical(f.cwd)}, want...)) {
		t.Fatalf("cached workspace paths = %q", cached)
	}
}

// A moved session arrives with the meta.json of its old home, and no cached
// configuration, at the same checkout path. Its memory root is gone.
func TestAGrok2ReopenAfterAMoveDropsARootTheLaunchNoLongerHas(t *testing.T) {
	f := newGrokFixture(t)
	memory, ex2 := f.dir("memory"), f.dir("ex2")
	f.writeStore(f.canonicals(f.cwd, memory, ex2)...)
	if err := os.RemoveAll(memory); err != nil {
		t.Fatal(err)
	}

	_, requests := f.mustReopen(f.reopenSpec(ex2))

	want := f.canonicals(ex2)
	if len(requests) != 1 || !slices.Equal(requests[0].directories, want) {
		t.Fatalf("requests = %#v, want %q", requests, want)
	}
	if got := f.storedWorkspacePaths(); !slices.Equal(got, append([]string{f.canonical(f.cwd)}, want...)) {
		t.Fatalf("meta.json workspacePaths = %q", got)
	}
}

func TestAGrok2ReopenWithoutAnyDirectoryRemovesTheStoredOnes(t *testing.T) {
	f := newGrokFixture(t)
	ex1 := f.dir("ex1")
	f.writeStore(f.canonicals(f.cwd, ex1)...)
	f.cacheExecConfig(f.canonicals(f.cwd, ex1)...)

	_, requests := f.mustReopen(f.reopenSpec())

	if len(requests) != 1 || requests[0].method != "session/resume" || requests[0].directories != nil {
		t.Fatalf("requests = %#v, want one resume without additionalDirectories", requests)
	}
	if got := f.storedWorkspacePaths(); !slices.Equal(got, f.canonicals(f.cwd)) {
		t.Fatalf("meta.json workspacePaths = %q", got)
	}
}

func TestAGrok2ReopenThatChangesNothingWritesNothing(t *testing.T) {
	f := newGrokFixture(t)
	ex1 := f.dir("ex1")
	f.writeStore(f.canonicals(f.cwd, ex1)...)
	f.cacheExecConfig(f.canonicals(f.cwd, ex1)...)
	past := time.Unix(1_000_000_000, 0)
	files := []string{f.metaPath(), f.dataPath(), filepath.Join(f.storeDir(), "session.sqlite")}
	for _, file := range files {
		if err := os.Chtimes(file, past, past); err != nil {
			t.Fatal(err)
		}
	}
	type snapshot struct {
		body    string
		modTime time.Time
	}
	take := func() map[string]snapshot {
		taken := map[string]snapshot{}
		for _, file := range files {
			body, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(file)
			if err != nil {
				t.Fatal(err)
			}
			taken[file] = snapshot{string(body), info.ModTime()}
		}
		return taken
	}
	before := take()
	names := func(directory string) []string {
		entries, err := os.ReadDir(directory)
		if err != nil {
			t.Fatal(err)
		}
		var found []string
		for _, entry := range entries {
			found = append(found, entry.Name())
		}
		return found
	}
	storeBefore, hostBefore := names(f.storeDir()), names(filepath.Dir(f.dataPath()))

	// Only the worker's preparation runs here: the fake bridge caches the
	// configuration it resumed on, which would rewrite the database.
	spec := f.reopenSpec(ex1)
	if err := finalizeSessionBridge(&spec); err != nil {
		t.Fatal(err)
	}

	if after := take(); !maps.Equal(before, after) {
		t.Fatalf("an unchanged reopen touched the store: before %v, after %v", before, after)
	}
	if !slices.Equal(names(f.storeDir()), storeBefore) || !slices.Equal(names(filepath.Dir(f.dataPath())), hostBefore) {
		t.Fatal("an unchanged reopen left new files behind")
	}
	fake := &grokFake{home: f.home, nativeID: f.nativeID}
	if _, err := openGrokSession(t, grokInitializeAs(t, grokShellIs(false)), spec, fake.respond); err != nil {
		t.Fatal(err)
	}
	if requests := fake.wireRequests(); len(requests) != 1 || !slices.Equal(requests[0].directories, f.canonicals(ex1)) {
		t.Fatalf("requests = %#v", requests)
	}
}

func TestAGrok2ReopenKeepsEveryFieldOfMetaJsonItDoesNotOwn(t *testing.T) {
	f := newGrokFixture(t)
	ex1 := f.dir("ex1")
	f.writeStore(f.canonicals(f.cwd)...)

	f.mustReopen(f.reopenSpec(ex1))

	body, err := os.ReadFile(f.metaPath())
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	for _, kept := range []string{
		`"schemaVersion":3`,
		`"latestRootBlobIdHex":"00ff"`,
		`"customNumber":12345678901234567890`,
		`"futureField":{"nested":[1,2.5,null]}`,
	} {
		if !strings.Contains(text, kept) {
			t.Fatalf("%s is missing from %s", kept, text)
		}
	}
	if strings.Index(text, `"schemaVersion"`) > strings.Index(text, `"workspacePaths"`) ||
		strings.Index(text, `"workspacePaths"`) > strings.Index(text, `"futureField"`) {
		t.Fatalf("members changed order: %s", text)
	}
}

// Every one of these leaves a reopen that cannot be made consistent: the
// worker reports it before any bridge starts and never falls back to stale
// roots or a new thread.
func TestAGrok2ReopenFailsBeforeLaunchWhenTheStoreCannotBeReconciled(t *testing.T) {
	elsewhere := func(t *testing.T, name, body string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cases := []struct {
		name   string
		damage func(t *testing.T, f *grokFixture)
	}{
		{"malformed meta.json", func(t *testing.T, f *grokFixture) {
			if err := os.WriteFile(f.metaPath(), []byte("{not json"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"meta.json that is not an object", func(t *testing.T, f *grokFixture) {
			if err := os.WriteFile(f.metaPath(), []byte("[]"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"symlinked meta.json", func(t *testing.T, f *grokFixture) {
			target := elsewhere(t, "meta.json", `{"workspacePaths": []}`)
			if err := os.Remove(f.metaPath()); err != nil {
				t.Fatal(err)
			}
			grokRequireSymlink(t, target, f.metaPath())
		}},
		{"missing meta.json", func(t *testing.T, f *grokFixture) {
			if err := os.Remove(f.metaPath()); err != nil {
				t.Fatal(err)
			}
		}},
		{"missing session.sqlite", func(t *testing.T, f *grokFixture) {
			if err := os.Remove(filepath.Join(f.storeDir(), "session.sqlite")); err != nil {
				t.Fatal(err)
			}
		}},
		{"symlinked session.sqlite", func(t *testing.T, f *grokFixture) {
			target := elsewhere(t, "session.sqlite", "SQLite format 3")
			link := filepath.Join(f.storeDir(), "session.sqlite")
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			grokRequireSymlink(t, target, link)
		}},
		{"symlinked agent-host directory", func(t *testing.T, f *grokFixture) {
			moved := filepath.Join(t.TempDir(), "agent-host")
			if err := os.Rename(filepath.Join(f.home, "agent-host"), moved); err != nil {
				t.Fatal(err)
			}
			grokRequireSymlink(t, moved, filepath.Join(f.home, "agent-host"))
		}},
		{"symlinked session directory", func(t *testing.T, f *grokFixture) {
			moved := filepath.Join(t.TempDir(), "session")
			if err := os.Rename(f.storeDir(), moved); err != nil {
				t.Fatal(err)
			}
			grokRequireSymlink(t, moved, f.storeDir())
		}},
		{"symlinked data.sqlite", func(t *testing.T, f *grokFixture) {
			f.cacheExecConfig(f.canonical(f.cwd))
			moved := filepath.Join(t.TempDir(), "data.sqlite")
			if err := os.Rename(f.dataPath(), moved); err != nil {
				t.Fatal(err)
			}
			grokRequireSymlink(t, moved, f.dataPath())
		}},
		{"data.sqlite that is not a database", func(t *testing.T, f *grokFixture) {
			if err := os.WriteFile(f.dataPath(), []byte(strings.Repeat("not a database ", 512)), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"a home this session did not stage", func(t *testing.T, f *grokFixture) {
			f.launchHome = f.dir("foreign-home")
		}},
		{"a native session id that is not an id", func(t *testing.T, f *grokFixture) {
			f.nativeID = "../escape"
		}},
		{"a session directory that cannot be written", func(t *testing.T, f *grokFixture) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("this account is not stopped by a read-only directory")
			}
			if err := os.Chmod(f.storeDir(), 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(f.storeDir(), 0o700) }) //nolint:errcheck // restoring the fixture for removal
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newGrokFixture(t)
			ex1 := f.dir("ex1")
			f.writeStore(f.canonical(f.cwd))
			c.damage(t, f)

			_, requests, err := f.reopen(f.reopenSpec(ex1), grokShellIs(false))

			if err == nil {
				t.Fatal("the reopen should have failed")
			}
			if len(requests) != 0 {
				t.Fatalf("a bridge was launched: %#v", requests)
			}
		})
	}
}

// A 1.0 session has no agent-host store yet. Grok Build migrates it on the
// first unified resume, and the directories wait for the reopen after it.
func TestAGrok2ReopenOfALegacySessionMigratesFirstAndAppliesDirectoriesNextTime(t *testing.T) {
	f := newGrokFixture(t)
	ex1 := f.dir("ex1")
	if err := os.MkdirAll(filepath.Join(f.home, "sessions", "encoded-cwd", f.nativeID), 0o777); err != nil {
		t.Fatal(err)
	}

	warnings, requests := f.mustReopen(f.reopenSpec(ex1))

	if len(requests) != 1 || requests[0].method != "session/resume" || requests[0].directories != nil {
		t.Fatalf("first reopen requests = %#v, want a resume without additionalDirectories", requests)
	}
	notice := grokMentionsDirectories(warnings)
	if !strings.Contains(notice, "migrates this session") || !strings.Contains(notice, ex1) {
		t.Fatalf("first reopen notice = %q", notice)
	}
	if _, err := os.Stat(f.metaPath()); err != nil {
		t.Fatalf("the fake migration creates the 2.0 store: %v", err)
	}
	if got := f.storedWorkspacePaths(); !slices.Equal(got, f.canonicals(f.cwd)) {
		t.Fatalf("migrated workspacePaths = %q", got)
	}

	warnings, requests = f.mustReopen(f.reopenSpec(ex1))

	if len(requests) != 1 || !slices.Equal(requests[0].directories, f.canonicals(ex1)) {
		t.Fatalf("second reopen requests = %#v", requests)
	}
	if notice := grokMentionsDirectories(warnings); notice != "" {
		t.Fatalf("second reopen notice = %q", notice)
	}
	if got := f.storedWorkspacePaths(); !slices.Equal(got, append(f.canonicals(f.cwd), f.canonicals(ex1)...)) {
		t.Fatalf("workspacePaths after the second reopen = %q", got)
	}
}

func TestAGrok1BinaryIsRefusedAGrok2SessionStore(t *testing.T) {
	for name, shell := range map[string]*bool{"Grok Build 1.0": grokShellIs(true), "an answer without grokShell": nil} {
		t.Run(name, func(t *testing.T) {
			f := newGrokFixture(t)
			f.writeStore(f.canonical(f.cwd))

			_, requests, err := f.reopen(f.reopenSpec(), shell)

			if err == nil || !strings.Contains(err.Error(), "older than the session store") {
				t.Fatalf("err = %v", err)
			}
			if len(requests) != 0 {
				t.Fatalf("the session was opened: %#v", requests)
			}
		})
	}
}

// Until the 2.0 pin lands, a 1.0 binary reopens a 1.0 session exactly as
// before: the directories are withheld with the existing notice.
func TestAGrok1BinaryReopeningALegacySessionStillGetsNoDirectories(t *testing.T) {
	f := newGrokFixture(t)
	ex1 := f.dir("ex1")
	if err := os.MkdirAll(filepath.Join(f.home, "sessions", "encoded-cwd", f.nativeID), 0o777); err != nil {
		t.Fatal(err)
	}

	warnings, requests, err := f.reopen(f.reopenSpec(ex1), grokShellIs(true))
	if err != nil {
		t.Fatal(err)
	}

	if len(requests) != 1 || requests[0].directories != nil {
		t.Fatalf("requests = %#v", requests)
	}
	if notice := grokMentionsDirectories(warnings); !strings.Contains(notice, "does not accept additional directories over ACP") {
		t.Fatalf("notice = %q", notice)
	}
}
