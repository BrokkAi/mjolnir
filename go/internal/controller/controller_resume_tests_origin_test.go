// Port of the tests of mj-controller/src/controller/resume/tests.rs whose
// first call into resume.rs is one of the repository-origin repair, source
// probe or Move-snapshot functions: the accepted-source repair across a
// reload, the two configured-source probes, and the persisted steering hold
// of a direct Move.
//
// The helpers carry the `resumeOrigin` prefix because the other units that
// port tests.rs define the Rust helpers of the same names in their own files.

package controller

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// resumeOriginTestsInChild runs the calling test alone in a child with its own
// store (Rust: `IsolatedTest::new(..).env(CHILD, "1").isolated_store(..)
// .run()`) and reports whether this is that child.
func resumeOriginTestsInChild(t *testing.T, marker string) bool {
	t.Helper()
	return checkpointTestsInChild(t, marker, func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	})
}

func resumeOriginGit(t *testing.T, repository string, arguments ...string) {
	t.Helper()
	output, err := checkpoint.SystemGit{}.Run(repository, &checkpoint.GitCommand{Arguments: arguments})
	requireNoError(t, err)
	if output.Status != 0 {
		t.Fatalf("git %q: %s", arguments, strings.ToValidUTF8(string(output.Stderr), "�"))
	}
}

func TestRepairingAnAcceptedSourcePreservesRepositoryIdsAndLayoutAcrossReload(t *testing.T) {
	const child = "MJ_ACCEPTED_SOURCE_REPAIR_TEST_CHILD"
	if !resumeOriginTestsInChild(t, child) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	id := "0123456789abcdef0123456789abcdef"
	session := store.CheckpointTestSession(id)
	session.State = core.SessionStateStopped
	sourceExists := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		if cmd.Purpose == "list checkpoint source refs" {
			return core.CommandOutput{Stdout: []byte(NetworkCheckpointRepository(id).Metadata.HeadCommit + "\trefs/heads/main\n")}, nil
		}
		if cmd.Purpose == "list checkpoint source commits" {
			return core.CommandOutput{Stdout: []byte(NetworkCheckpointRepository(id).Metadata.HeadCommit + "\n")}, nil
		}
		return core.CommandOutput{}, nil
	}}
	archive := WriteNetworkCheckpointArchive(directory, id, 0)
	session.Checkpoint = &archive
	bundle := core.ProjectBundle{
		PrimaryRepo: "project",
		Repositories: []core.ProjectRepository{{
			ID:           "project",
			Github:       ctlStr("acme/original"),
			Local:        nil,
			Destination:  "custom-layout",
			GitRef:       nil,
			MbxNamespace: nil,
		}},
	}
	project, err := mjimport.Snapshot(&bundle, sourceExists, true)
	requireNoError(t, err)
	accepted := project
	session.Project = &accepted
	_, err = store.StoreCatalogProject("project", &project, true)
	requireNoError(t, err)
	requireNoError(t, store.SaveSession(&session))
	config := core.DefaultConfig()
	config.Bundles = map[string]core.ProjectBundle{"project": bundle}
	requireNoError(t, config.Save())
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(id, id)
	state.Sessions.Insert(id, session)
	controller := &Controller{Config: config, State: state}
	preflight, err := controller.ReplaceResumeRepositoryOrigin(t.Context(), id, "project", "acme/moved", sourceExists)
	requireNoError(t, err)
	ready, ok := preflight.(core.ResumeRepositorySourcePreflightReady)
	if !ok {
		t.Fatalf("preflight = %#v", preflight)
	}
	if !controller.repositorySourceReceiptIsCurrent(id, &ready.Value, nil) {
		t.Fatalf("replacement receipt rejected for current archive: %q", ready.Value.CheckpointSha256)
	}
	newer := archive
	newer.CreatedAt = "2099-01-01T00:00:00Z"
	if controller.repositorySourceReceiptIsCurrent(id, &ready.Value, restoreSourceLegacyArchive{value: newer}) {
		t.Fatal("replacement receipt accepted for a different archive with the same digest")
	}
	reloaded, err := store.LoadSessionRecord(id)
	requireNoError(t, err)
	if reloaded == nil || reloaded.Project == nil {
		t.Fatalf("the session lost its accepted project: %#v", reloaded)
	}
	repaired := reloaded.Project
	if repaired.Bundle.PrimaryRepo != "project" {
		t.Fatalf("primary repository = %q", repaired.Bundle.PrimaryRepo)
	}
	if repaired.Bundle.Repositories[0].Destination != "custom-layout" {
		t.Fatalf("destination = %q", repaired.Bundle.Repositories[0].Destination)
	}
	if got := repaired.NetworkSources["project"].FetchURL; got != "https://github.com/acme/moved.git" {
		t.Fatalf("fetch url = %q", got)
	}
	if !reflect.DeepEqual(repaired.Identities, project.Identities) {
		t.Fatalf("identities = %#v, want %#v", repaired.Identities, project.Identities)
	}
	// The App token and the GitHub watch follow the repaired source, not the
	// identity it was accepted with.
	if got, want := repaired.GithubRepositories(), []core.GithubRepository{{Owner: "acme", Repository: "moved"}}; !slices.Equal(got, want) {
		t.Fatalf("GitHub repositories = %v, want %v", got, want)
	}
}

func TestRepositoryPreflightDistinguishesTheOriginalSourceFromAReusedName(t *testing.T) {
	skipWhenUnported(t, func() {
		directory := t.TempDir()
		origin := filepath.Join(directory, "original")
		requireNoError(t, os.Mkdir(origin, 0o777))
		resumeOriginGit(t, origin, "init", "-q", "-b", "main")
		resumeOriginGit(t, origin, "config", "user.name", "Hel Test")
		resumeOriginGit(t, origin, "config", "user.email", "hel@example.test")
		resumeOriginGit(t, origin, "commit", "--allow-empty", "-qm", "base")
		source := filepath.Join(directory, "source")
		resumeOriginGit(t, directory, "clone", "-q", origin, "source")
		resumeOriginGit(t, source, "config", "user.name", "Hel Test")
		resumeOriginGit(t, source, "config", "user.email", "hel@example.test")
		resumeOriginGit(t, source, "commit", "--allow-empty", "-qm", "session")
		snapshot, err := checkpoint.CollectGitSnapshot(checkpoint.SystemGit{}, source, &checkpoint.GitCollectionSpec{
			ID:                  "project",
			RelativeDestination: "project",
			History:             checkpoint.GitHistoryModeSessionDelta{},
			OriginOverride:      nil,
		})
		requireNoError(t, err)
		configured := core.ProjectRepository{
			ID:           "project",
			Github:       nil,
			Local:        &origin,
			Destination:  "project",
			GitRef:       nil,
			MbxNamespace: nil,
		}
		archived := checkpoint.CheckpointRepositoryBundle{
			Metadata:        snapshot.Metadata,
			CommittedBundle: snapshot.CommittedBundle,
		}
		missing, found, err := checkpointSourceMissingCommit(&configured, nil, &archived, core.ProcessExecutor{}, core.FixedGithubToken(nil))
		requireNoError(t, err)
		if found {
			t.Fatalf("the original source is missing %s", missing)
		}

		replacement := filepath.Join(directory, "replacement")
		requireNoError(t, os.Mkdir(replacement, 0o777))
		resumeOriginGit(t, replacement, "init", "-q", "-b", "main")
		resumeOriginGit(t, replacement, "config", "user.name", "Hel Test")
		resumeOriginGit(t, replacement, "config", "user.email", "hel@example.test")
		resumeOriginGit(t, replacement, "commit", "--allow-empty", "-qm", "different history")
		configured.Local = &replacement
		archived = checkpoint.CheckpointRepositoryBundle{
			Metadata:        snapshot.Metadata,
			CommittedBundle: snapshot.CommittedBundle,
		}
		if _, found, err := checkpointSourceMissingCommit(&configured, nil, &archived, core.ProcessExecutor{}, core.FixedGithubToken(nil)); err != nil {
			t.Fatal(err)
		} else if !found {
			t.Fatal("a reused name with different history passed the source check")
		}
	})
}

func TestRepositoryPreflightAsksForTheBaseOfABranchWithNoCommit(t *testing.T) {
	directory := t.TempDir()
	source := filepath.Join(directory, "source")
	other := filepath.Join(directory, "other")
	for _, repository := range []string{source, other} {
		requireNoError(t, os.Mkdir(repository, 0o777))
		resumeOriginGit(t, repository, "init", "-q", "-b", "main")
		resumeOriginGit(t, repository, "config", "user.name", "Hel Test")
		resumeOriginGit(t, repository, "config", "user.email", "hel@example.test")
		resumeOriginGit(t, repository, "commit", "--allow-empty", "-qm", filepath.Base(repository))
	}
	base := store.TestGit(source, []string{"rev-parse", "main"})
	resumeOriginGit(t, source, "switch", "-q", "--orphan", "pages")

	check := func(history checkpoint.GitHistoryMode, repository string) (string, bool) {
		t.Helper()
		snapshot, err := checkpoint.CollectGitSnapshot(checkpoint.SystemGit{}, source, &checkpoint.GitCollectionSpec{
			ID: "project", RelativeDestination: "project", History: history,
		})
		requireNoError(t, err)
		missing, found, err := checkpointSourceMissingCommit(
			&core.ProjectRepository{ID: "project", Local: &repository, Destination: "project"}, nil,
			&checkpoint.CheckpointRepositoryBundle{Metadata: snapshot.Metadata, CommittedBundle: snapshot.CommittedBundle},
			core.ProcessExecutor{}, core.FixedGithubToken(nil))
		requireNoError(t, err)
		return missing, found
	}
	fromBase := checkpoint.GitHistoryModeDeltaFrom(base)
	for _, refs := range []string{"no refs", "a review ref"} {
		if refs != "no refs" {
			resumeOriginGit(t, source, "update-ref", "refs/mj/reviewed/test", "main")
		}
		for _, history := range []checkpoint.GitHistoryMode{fromBase, checkpoint.GitHistoryModeNoBundle{}} {
			if missing, found := check(history, source); found {
				t.Fatalf("with %s, the original source is missing %q for %T", refs, missing, history)
			}
		}
		if missing, found := check(fromBase, other); !found || missing != base {
			t.Fatalf("with %s, another repository is missing %q, %t; want the base %s", refs, missing, found, base)
		}
	}
}

func TestRepositoryPreflightChecksDeclaredBoundaryWithoutImportingDeltaBundle(t *testing.T) {
	skipWhenUnported(t, func() {
		prerequisite := strings.Repeat("a", 40)
		head := strings.Repeat("b", 40)
		branch := "main"
		archived := checkpoint.CheckpointRepositoryBundle{
			Metadata: core.RepositoryMetadata{
				OriginDelta:            nil,
				ReviewBaselineRef:      nil,
				ReviewRefsMetadataOnly: false,
				SavedRefs:              nil,
				StashStack:             nil,
				GitOperation:           nil,
				PushURLs:               nil,
				RemoteWorkspace:        false,
				PlainDirectory:         false,
				ID:                     "project",
				RelativeDestination:    "project",
				CheckoutSubdirectory:   nil,
				Origin:                 "https://github.com/archived/should-not-be-contacted.git",
				BaseCommit:             prerequisite,
				HeadCommit:             head,
				Branch:                 &branch,
			},
			CommittedBundle: []byte("# v2 git bundle\n-" + prerequisite + " base\n" + head + " HEAD\n\nPACKnot-read"),
		}
		configured := core.ProjectRepository{
			ID:           "project",
			Github:       ctlStr("configured/project"),
			Local:        nil,
			Destination:  "project",
			GitRef:       nil,
			MbxNamespace: nil,
		}
		var commands []core.CommandSpec
		executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if output, ok := gitSSHCommandUnset(command); ok {
				return output, nil
			}
			commands = append(commands, *command)
			if command.Purpose == "list checkpoint source refs" {
				return core.CommandOutput{Stdout: []byte(prerequisite + "\trefs/heads/main\n")}, nil
			}
			if command.Purpose == "list checkpoint source commits" {
				return core.CommandOutput{Stdout: []byte(prerequisite + "\n")}, nil
			}
			return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
		}}

		token := "secret-token"
		if missing, found, err := checkpointSourceMissingCommit(&configured, nil, &archived, executor, core.FixedGithubToken(&token)); err != nil {
			t.Fatal(err)
		} else if found {
			t.Fatalf("missing commit %s", missing)
		}

		if len(commands) != 4 {
			t.Fatalf("commands: %#v", commands)
		}
		purposes := []string{commands[0].Purpose, commands[1].Purpose, commands[2].Purpose, commands[3].Purpose}
		if !reflect.DeepEqual(purposes, []string{"initialize repository source preflight", "list checkpoint source refs", "check checkpoint base commit", "list checkpoint source commits"}) {
			t.Fatalf("purposes = %q", purposes)
		}
		listing, sourceCheck := &commands[1], &commands[2]
		if !reflect.DeepEqual(listing.Env, sourceCheck.Env) {
			t.Fatal("listing and fetch environments differ")
		}
		if args := listing.Args; len(args) < 6 || !slices.Equal(args[len(args)-6:], []string{"ls-remote", "--", sourceCheck.Args[len(sourceCheck.Args)-1], "HEAD", "refs/heads/*", "refs/tags/*"}) {
			t.Fatalf("listing arguments = %q", args)
		}
		// Ask real Git which helper answers under the check's own configuration.
		// A host that rewrites github.com to a mirror makes Git ask about the
		// mirror; the token must reach only GitHub, and the host's helper must
		// still answer for the mirror.
		directory := t.TempDir()
		configPath := filepath.Join(directory, ".gitconfig")
		requireNoError(t, os.WriteFile(configPath, []byte("[credential]\n\thelper = \"!f() { echo username=host; echo password=host-helper; }; f\"\n"), 0o666))
		var configArguments []string
		for _, argument := range sourceCheck.Args {
			if argument == "-C" {
				break
			}
			configArguments = append(configArguments, argument)
		}
		fill := func(host string) string {
			command := core.NewCommandSpec("git", append(append([]string{}, configArguments...), "credential", "fill")).
				WithSensitiveStdin([]byte("protocol=https\nhost=" + host + "\n\n"))
			command.ClearEnv = true
			for key, value := range sourceCheck.Env {
				command.Env[key] = value
			}
			command.Env["PATH"] = os.Getenv("PATH")
			command.Env["HOME"] = directory
			command.Env["GIT_CONFIG_GLOBAL"] = configPath
			command.Env["GIT_CONFIG_NOSYSTEM"] = "1"
			output, err := core.ProcessExecutor{}.Execute(&command)
			requireNoError(t, err)
			if output.Status != 0 {
				t.Fatalf("%s", output.Stderr)
			}
			return string(output.Stdout)
		}
		// Hard-won: #1460: the base-commit check handed the GitHub token to any host Git asked about.
		github := fill("github.com")
		if !strings.Contains(github, "password=secret-token\n") {
			t.Fatalf("%s", github)
		}
		mirror := fill("mirror.example")
		if !strings.Contains(mirror, "password=host-helper\n") {
			t.Fatalf("%s", mirror)
		}
		if strings.Contains(mirror, "secret-token") {
			t.Fatalf("%s", mirror)
		}
		if got := sourceCheck.Env["GIT_NO_LAZY_FETCH"]; got != "1" {
			t.Fatalf("GIT_NO_LAZY_FETCH = %q", got)
		}
		if got := sourceCheck.Env["GIT_TERMINAL_PROMPT"]; got != "0" {
			t.Fatalf("GIT_TERMINAL_PROMPT = %q", got)
		}
		input, ok := sourceCheck.SensitiveStdin()
		if !ok || !slices.Contains(sourceCheck.Args, "--stdin") || !slices.Contains(sourceCheck.Args, "--depth=1") || string(input) != "refs/heads/main:refs/mj-preflight/tips/0\n" {
			t.Fatalf("fetch arguments = %q, input = %q", sourceCheck.Args, input)
		}
		if args := commands[3].Args; !slices.Equal(args[len(args)-2:], []string{"rev-list", "--all"}) {
			t.Fatalf("list arguments = %q", args)
		}
		for _, argument := range sourceCheck.Args {
			if strings.Contains(argument, "archived") {
				t.Fatalf("the check contacted the archived origin: %q", argument)
			}
		}
	})
}

// resumeOriginClaudePriorSnapshot is `claude_prior_snapshot`.
func resumeOriginClaudePriorSnapshot() core.CanonicalSessionSnapshot {
	bodies := []core.CanonicalTranscriptBody{
		core.CanonicalTranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"text":"work","type":"text"}`)}},
		core.CanonicalTranscriptBodyTool{
			Call:            json.RawMessage(`{"kind":"execute","status":"completed","title":"Run","toolCallId":"tool-a"}`),
			TerminalOutputs: nil,
			TerminalRefs:    nil,
			Presentation:    nil,
		},
	}
	transcriptItems := make([]core.CanonicalTranscriptItem, 0, len(bodies))
	for index, body := range bodies {
		transcriptItems = append(transcriptItems, core.CanonicalTranscriptItem{
			StableID:                  "entry-" + string(rune('0'+index)),
			Position:                  uint64(index) + 1,
			LatestContentEventOrdinal: nil,
			CreatedAtMs:               1_767_225_000_000,
			LastChangedAtMs:           1_767_225_000_000,
			Body:                      body,
		})
	}
	return core.CanonicalSessionSnapshot{
		EventFrontier:       10,
		EventFrontierDigest: strings.Repeat("a", 64),
		Session: core.CanonicalSessionState{
			Execution:        core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
			LastActivityAtMs: nil,
			SessionTitle:     nil,
			Configuration:    core.SessionConfiguration{},
		},
		Transcript:    transcriptItems,
		QueuedPrompts: []core.CanonicalQueuedPrompt{},
	}
}

// resumeOriginMissingNativeHistorySession is `missing_native_history_session`.
func resumeOriginMissingNativeHistorySession(t *testing.T, directory string, sessionID string) (core.SessionRecord, string) {
	t.Helper()
	checkout := filepath.Join(directory, "retained checkout")
	requireNoError(t, os.MkdirAll(checkout, 0o777))
	root := core.LocalPathFixture(filepath.Join("/worker roots", sessionID))
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateError
	session.NativeSessionID = ctlStr("missing-native-thread")
	session.Checkpoint = nil
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	session.TargetTemplateID = "local-bare"
	session.ProjectDirectory = &checkout
	session.LastProfile = "codex"
	return session, checkout
}

func TestDirectMovePersistedHoldReachesDeferredRestoreSeed(t *testing.T) {
	const child = "MJ_TEST_HOLD_RECOVERY_CHILD"
	if !resumeOriginTestsInChild(t, child) {
		return
	}
	installIsolatedWriter(t)
	steering := core.CanonicalUncertainSteering{
		CommandID:      "steer",
		ActivePromptID: "active",
		QueuedPromptID: "mailbox-wake-held",
		Message:        ctlStr("delivery uncertain"),
	}
	snapshot := core.MoveSourceSnapshot{
		ArchivePath: "source.zip",
		Sha256:      "digest",
		Manifest:    nil,
		QueuedPrompts: []core.CanonicalQueuedPrompt{{
			CommandID:  "mailbox-wake-held",
			Content:    []json.RawMessage{json.RawMessage(`{"text":"held","type":"text"}`)},
			QueuedAtMs: 1,
		}},
		Mailbox:           nil,
		UncertainSteering: &steering,
	}
	stored, err := json.Marshal(snapshot)
	requireNoError(t, err)
	var recovered core.MoveSourceSnapshot
	requireNoError(t, json.Unmarshal(stored, &recovered))
	canonical := resumeOriginClaudePriorSnapshot()
	applyMoveSourceSnapshot(&canonical, &recovered)
	seed, err := checkpoint.RelaySeedForRestore(&canonical, core.HarnessKindCodex, true, checkpoint.QueueRestorePolicyDefer)
	requireNoError(t, err)
	if !reflect.DeepEqual(seed.UncertainSteering, &steering) {
		t.Fatalf("uncertain steering = %#v", seed.UncertainSteering)
	}
	if !reflect.DeepEqual(seed.QueuedPrompts, snapshot.QueuedPrompts) {
		t.Fatalf("queued prompts = %#v", seed.QueuedPrompts)
	}
	// The rest runs the parent repair of resume/repair.rs.
	skipWhenUnported(t, func() {
		directory := t.TempDir()
		sessionID := "0123456789abcdef0123456789abcdef"
		session, _ := resumeOriginMissingNativeHistorySession(t, directory, sessionID)
		requireNoError(t, store.SaveSession(&session))
		projection, err := transcript.MaterializedSessionFromCanonical(sessionID, &canonical)
		requireNoError(t, err)
		requireNoError(t, store.SaveMaterializedSession(&projection))
		restored, lost, err := currentParentProjection(sessionID, parentRecoveryCopy{archived: &canonical}, parentRestartNative, checkpoint.QueueRestorePolicyRestore)
		requireNoError(t, err)
		if len(lost) != 0 {
			t.Fatalf("lost = %q", lost)
		}
		if !reflect.DeepEqual(restored.QueuedPrompts, canonical.QueuedPrompts) {
			t.Fatalf("queued prompts = %#v", restored.QueuedPrompts)
		}
		if !reflect.DeepEqual(restored.UncertainSteering, canonical.UncertainSteering) {
			t.Fatalf("uncertain steering = %#v", restored.UncertainSteering)
		}
		discarded, _, err := currentParentProjection(sessionID, parentRecoveryCopy{archived: &canonical}, parentRestartNative, checkpoint.QueueRestorePolicyDiscard)
		requireNoError(t, err)
		if discarded.UncertainSteering != nil {
			t.Fatalf("uncertain steering = %#v", discarded.UncertainSteering)
		}
		withoutHeld := canonical
		withoutHeld.QueuedPrompts = []core.CanonicalQueuedPrompt{}
		projection, err = transcript.MaterializedSessionFromCanonical(sessionID, &withoutHeld)
		requireNoError(t, err)
		requireNoError(t, store.SaveMaterializedSession(&projection))
		removed, _, err := currentParentProjection(sessionID, parentRecoveryCopy{archived: &canonical}, parentRestartNative, checkpoint.QueueRestorePolicyRestore)
		requireNoError(t, err)
		if removed.UncertainSteering != nil {
			t.Fatalf("uncertain steering = %#v", removed.UncertainSteering)
		}
	})
}

func TestResumeOriginRepairOmitsCredentials(t *testing.T) {
	dir, err := core.Canonicalize(t.TempDir())
	requireNoError(t, err)
	const origin = "https://user:secret@example.com/org/repo.git"
	resumeOriginGit(t, dir, "init", "-q")
	resumeOriginGit(t, dir, "remote", "add", "origin", origin)
	resumeOriginGit(t, dir, "config", "remote.origin.pushurl", origin)
	session := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")
	archive := WriteNetworkCheckpointArchive(t.TempDir(), session.ID, 0)
	session.Checkpoint = &archive
	session.Project = &core.ProjectBundleSnapshot{Bundle: core.ProjectBundle{PrimaryRepo: "project", Repositories: []core.ProjectRepository{{ID: "project", Github: ctlStr("acme/original"), Destination: "project"}}}}
	c := &Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
	c.State.Sessions.Insert(session.ID, session)
	// Run Git in the replacement checkout, but stub the network probes.
	// The preflight repository is real, so Git can read it in the
	// checkout's configuration.
	executor := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		inCheckout := len(cmd.Args) >= 2 && cmd.Args[0] == "-C" && cmd.Args[1] == dir
		getURL := slices.Contains(cmd.Args, "--get-url")
		switch {
		case cmd.Purpose == "list checkpoint source refs":
			return core.CommandOutput{Stdout: []byte(NetworkCheckpointRepository(session.ID).Metadata.HeadCommit + "\trefs/heads/main\n")}, nil
		case cmd.Purpose == "list checkpoint source commits":
			return core.CommandOutput{Stdout: []byte(NetworkCheckpointRepository(session.ID).Metadata.HeadCommit + "\n")}, nil
		case slices.Contains(cmd.Args, "fetch") || slices.Contains(cmd.Args, "ls-remote") && !getURL:
			return core.CommandOutput{}, nil
		case getURL && !inCheckout:
			return core.CommandOutput{Stdout: []byte(cmd.Args[len(cmd.Args)-1])}, nil
		case inCheckout || slices.Contains(cmd.Args, "init"):
			return core.ProcessExecutor{}.Execute(cmd)
		}
		return core.CommandOutput{}, nil
	}}
	c.Config.Github.SessionTokenPath = ctlStr(t.TempDir())
	t.Run("GitHub HTTPS", func(t *testing.T) {
		_, err := c.PrepareResumeRepositoryOrigin(t.Context(), session.ID, "project", "https://github.com/acme/moved.git", executor)
		if err == nil || !strings.Contains(alternateErrorText(err), "session_token_path") {
			t.Fatalf("origin error = %v", err)
		}
	})
	for _, tc := range []struct{ name, replacement, want string }{
		{"checkout", dir, "https://example.com/org/repo.git"},
		{"SSH", "ssh://git:secret@example.com/org/repo.git", "ssh://git@example.com/org/repo.git"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := c.PrepareResumeRepositoryOrigin(t.Context(), session.ID, "project", tc.replacement, executor)
			requireNoError(t, err)
			verified, ok := result.(ResumeOriginPreparationVerified)
			if !ok {
				t.Fatalf("preparation = %#v", result)
			}
			project := verified.Value.project
			got := project.NetworkSources["project"]
			if got.FetchURL != tc.want || !slices.Equal(got.PushURLs, []string{tc.want}) {
				t.Errorf("network source = %+v, want fetch and push %q", got, tc.want)
			}
			// The configured source goes into the snapshot and the config.
			for _, github := range []*string{project.Bundle.Repositories[0].Github, verified.Value.replacement.Github} {
				if github != nil && *github != tc.want {
					t.Errorf("recorded configured source = %q, want %q", *github, tc.want)
				}
			}
			requireNoError(t, checkWorkspacePublication(executor, project, nil))
		})
	}
}

// A delta must apply to the history a fresh restore clone actually gets.
// A server may reject direct wants for ancestors (#2727), or serve objects
// that no cloned ref reaches (#2822).
func TestRepositoryPreflightMatchesDeltaRestore(t *testing.T) {
	for _, tc := range []struct {
		name, protocol string
		missing        bool
	}{
		{"interior", "0", false},
		{"branch", "2", false},
		{"tag", "2", false},
		{"detached", "2", false},
		{"detached with branch", "2", false},
		{"hidden HEAD branch", "2", false},
		{"tag only", "2", false},
		{"annotated tag only v0", "0", false},
		{"annotated tag only v2", "2", false},
		{"detached with HEAD topic", "2", false},
		{"deleted blob", "2", false},
		{"moving tip", "2", false},
		{"appearing HEAD", "2", false},
		{"empty", "2", true},
		{"deleted default", "2", false},
		{"renamed default", "2", false},
		{"tree filter denied", "2", false},
		{"reset", "2", true},
		{"pull", "2", true},
		{"shallow", "2", true},
		{"shallow tip", "2", false},
		{"local bare hidden private branch", "2", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GIT_CONFIG_COUNT", "1")
			t.Setenv("GIT_CONFIG_KEY_0", "protocol.version")
			t.Setenv("GIT_CONFIG_VALUE_0", tc.protocol)
			root := t.TempDir()
			source := filepath.Join(root, "source")
			repairGit(t, root, "init", "-q", "-b", "main", source)
			git := func(args ...string) string { return repairGit(t, source, args...) }
			git("config", "user.name", "Test")
			git("config", "user.email", "test@example.test")
			var blob string
			if tc.name == "deleted blob" {
				git("config", "uploadpack.allowFilter", "false")
				requireNoError(t, os.WriteFile(filepath.Join(source, "old"), make([]byte, 2<<20), 0600))
				git("add", "old")
				blob = git("rev-parse", ":old")
			}
			git("commit", "--allow-empty", "-qm", "root")
			if blob != "" {
				git("rm", "old")
			}
			git("commit", "--allow-empty", "-qm", "base")
			base := git("rev-parse", "HEAD")
			git("commit", "--allow-empty", "-qm", "session")
			head := git("rev-parse", "HEAD")
			bundle := filepath.Join(root, "delta.bundle")
			git("bundle", "create", bundle, "HEAD", "^"+base)
			data, err := os.ReadFile(bundle)
			requireNoError(t, err)
			archived := checkpoint.CheckpointRepositoryBundle{
				Metadata:        core.RepositoryMetadata{ID: "project", BaseCommit: base, HeadCommit: head},
				CommittedBundle: data,
			}
			git("reset", "--hard", base)
			fileURL := func(path string) string { return "file:///" + strings.TrimPrefix(filepath.ToSlash(path), "/") }
			switch tc.name {
			case "empty":
				source = filepath.Join(root, "empty")
				repairGit(t, root, "init", "--bare", "-q", source)
			case "appearing HEAD":
				git("branch", "other")
				git("update-ref", "-d", "refs/heads/main")
			case "deleted default", "renamed default":
				git("branch", "other")
			case "deleted blob", "moving tip":
			case "detached", "detached with branch", "detached with HEAD topic":
				git("checkout", "--detach", base)
				git("branch", "-D", "main")
				if tc.name == "detached with branch" {
					git("branch", "other", "HEAD^")
				} else if tc.name == "detached with HEAD topic" {
					git("branch", "HEAD/topic", "HEAD^")
					git("commit", "--allow-empty", "-qm", "detached upstream")
				}
			case "hidden HEAD branch":
				git("branch", "other", "HEAD^")
				git("config", "uploadpack.hideRefs", "refs/heads/main")
			case "tag only", "annotated tag only v0", "annotated tag only v2":
				if tc.name == "tag only" {
					git("tag", "saved")
				} else {
					git("tag", "-am", "saved", "saved")
				}
				git("update-ref", "-d", "refs/heads/main")
			case "tree filter denied":
				git("config", "uploadpack.allowFilter", "true")
				git("config", "uploadpackfilter.tree.allow", "false")
				git("commit", "--allow-empty", "-qm", "upstream")
			case "interior":
				git("config", "uploadpack.allowAnySHA1InWant", "false")
				git("config", "uploadpack.allowReachableSHA1InWant", "false")
				git("commit", "--allow-empty", "-qm", "upstream")
			case "shallow", "shallow tip":
				if tc.missing {
					git("commit", "--allow-empty", "-qm", "upstream")
				}
				shallow := filepath.Join(root, "shallow")
				repairGit(t, root, "clone", "--depth=1", fileURL(source), shallow)
				source = shallow
				git("config", "uploadpack.allowFilter", "true")
			case "local bare hidden private branch":
				git("branch", "private", base)
				git("checkout", "--orphan", "public-main")
				git("commit", "--allow-empty", "-qm", "unrelated public root")
				git("branch", "-M", "main")
				bare := filepath.Join(root, "private-source.git")
				repairGit(t, root, "clone", "--bare", source, bare)
				source = bare
				resolvedBare, err := filepath.EvalSymlinks(bare)
				requireNoError(t, err)
				global := filepath.Join(root, "gitconfig")
				hidden := filepath.Join(root, "hidden-config")
				condition := filepath.ToSlash(resolvedBare) + "/"
				requireNoError(t, os.WriteFile(global, []byte("[includeIf \"gitdir:"+condition+"\"]\n\tpath = "+filepath.ToSlash(hidden)+"\n"), 0600))
				requireNoError(t, os.WriteFile(hidden, []byte("[uploadpack]\n\thideRefs = refs/heads/private\n"), 0600))
				t.Setenv("GIT_CONFIG_GLOBAL", global)
			default:
				switch tc.name {
				case "branch":
					git("branch", "other")
				case "tag":
					git("tag", "saved")
				case "pull":
					git("update-ref", "refs/pull/1/head", base)
				}
				git("reset", "--hard", "HEAD^")
				git("cat-file", "-e", base)
			}

			configured := core.ProjectRepository{ID: "project", Local: &source}
			probe := &preflightObserver{}
			var shallow, full string
			moved := false
			probe.after = func(args []string) {
				if !moved && slices.Contains(args, "ls-remote") {
					switch tc.name {
					case "moving tip":
						git("commit", "--allow-empty", "-qm", "upstream")
					case "appearing HEAD":
						// Keep base reachable throughout the handoff from other to HEAD.
						git("update-ref", "--no-deref", "HEAD", base)
						git("commit", "--allow-empty", "-qm", "detached upstream")
						git("update-ref", "refs/heads/other", base+"^")
					case "deleted default":
						git("update-ref", "-d", "refs/heads/main")
					case "renamed default":
						git("branch", "-m", "renamed")
					default:
						return
					}
					moved = true
				}
				if !slices.Contains(args, "rev-list") {
					return
				}
				dir := args[slices.Index(args, "-C")+1]
				if _, err := os.Stat(filepath.Join(dir, "shallow")); err == nil {
					shallow = dir
				} else if os.IsNotExist(err) {
					full = dir
				} else {
					t.Fatal(err)
				}
				if blob != "" {
					list := storedObjectsGit(core.ManagedWorktreeTargetLocal{}, dir, []string{"cat-file", "--batch-all-objects", "--batch-check=%(objectname)"}, "inspect preflight objects")
					out, err := checkedPreflightGit(core.ProcessExecutor{}, list)
					requireNoError(t, err)
					if strings.Contains(string(out.Stdout), blob) {
						t.Errorf("preflight fetched deleted 2 MiB blob %s", blob)
					}
				}
			}
			missing, found, err := checkpointSourceMissingCommit(&configured, nil, &archived, probe, core.FixedGithubToken(nil))

			// Compare against a fresh clone of the source after any ref changes.
			clone := filepath.Join(root, "restore")
			repairGit(t, root, "clone", fileURL(source), clone)
			restoreErr := checkpoint.RestoreGitSnapshot(checkpoint.SystemGit{}, clone, &checkpoint.RepositorySnapshot{
				Metadata: archived.Metadata, CommittedBundle: data,
			})
			if (restoreErr != nil) != tc.missing || (tc.missing && !strings.Contains(restoreErr.Error(), base)) {
				t.Fatalf("unexpected restore result for base %s: %v", base, restoreErr)
			}
			if (tc.name == "deleted default" || tc.name == "renamed default") && !moved {
				t.Fatal("expected default branch change after ls-remote")
			}
			if tc.name == "moving tip" || tc.name == "appearing HEAD" {
				if !moved || shallow == "" || full == "" || shallow == full {
					t.Errorf("expected isolated shallow and full probes after ref change, moved=%v shallow=%q full=%q", moved, shallow, full)
				}
			} else if blob != "" || strings.HasPrefix(tc.name, "annotated tag only") {
				if shallow == "" || full != "" {
					t.Errorf("expected shallow probe only, shallow=%q full=%q", shallow, full)
				}
			}
			if err != nil || found != tc.missing || (found && missing != base) {
				t.Fatalf("restore error=%v for base %s, preflight missing=%q found=%v err=%v", restoreErr, base, missing, found, err)
			}
		})
	}
}

type preflightObserver struct {
	core.ProcessExecutor
	after func([]string)
}

func (p *preflightObserver) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	out, err := p.ProcessExecutor.Execute(cmd)
	if err == nil && out.Status == 0 {
		p.after(cmd.Args)
	}
	return out, err
}
