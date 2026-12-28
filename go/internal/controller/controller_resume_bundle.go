// Port of mj-controller/src/controller/resume.rs (the checkpoint bundle
// probes against a configured source, raw-recovery credentials, and the
// conversion archive).

// The second half of resume.rs begins here: probing that a configured source
// still supplies a checkpoint's base commit, and the archive a converting
// resume provisions from.

package controller

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func checkpointBundleImportCommand(repository string, bundle string) core.CommandSpec {
	command := core.NewCommandSpec("git", []string{
		"-C",
		repository,
		"fetch",
		"--no-tags",
		bundle,
		"HEAD",
	}).WithPurpose("validate self-contained checkpoint bundle")
	command.Env["GIT_NO_LAZY_FETCH"] = "1"
	command.Env["GIT_TERMINAL_PROMPT"] = "0"
	return command
}

// fetchUsesGithubToken is whether prepareSourceProbe authenticates with a
// GitHub token. An accepted network source does when it is GitHub over
// HTTPS; SSH keeps its own authentication. Without one, a local repository
// is read by its path, and a configured github.com source is fetched over
// HTTPS with the token.
func fetchUsesGithubToken(repository *core.ProjectRepository, accepted *core.NetworkGitSource) bool {
	if accepted != nil {
		return core.IsGithubHTTPSURL(accepted.FetchURL)
	}
	if repository.Local != nil || repository.Github == nil {
		return false
	}
	github := core.ParseGithubRemote(*repository.Github, core.ShorthandAllowed)
	return github != nil && github.IsDefaultEndpoint()
}

// A probe keeps the checkout's transport settings (#3131) and one token
// for the listing and all fetches.
type checkpointSourceProbe struct {
	executor                core.CommandExecutor
	prepared                core.CheckoutSource
	source, label, checkout string
	token                   *string
}

func prepareSourceProbe(executor core.CommandExecutor, configured *core.ProjectRepository, acceptedSource *core.NetworkGitSource, githubToken core.GithubTokenSource) (*checkpointSourceProbe, error) {
	var token *string
	if fetchUsesGithubToken(configured, acceptedSource) {
		var err error
		token, err = githubToken()
		if err != nil {
			return nil, err
		}
	}
	var source, checkout string
	if acceptedSource != nil {
		source = acceptedSource.FetchURL
		if configured.Local != nil {
			checkout = *configured.Local
		}
	} else if configured.Local != nil {
		source = *configured.Local
	} else {
		if configured.Github == nil {
			return nil, errors.New("repository source is missing")
		}
		configuredSource := *configured.Github
		expanded, err := core.ExpandGithubSource(configuredSource)
		if err != nil {
			return nil, err
		}
		github := core.ParseGithubRemote(configuredSource, core.ShorthandAllowed)
		switch {
		case token != nil:
			source = fmt.Sprintf("https://github.com/%s/%s.git", github.Owner, github.Repository)
		case github != nil && github.IsDefaultEndpoint() && github.Spelling == core.GithubSpellingShorthand:
			source = fmt.Sprintf("git@github.com:%s/%s.git", github.Owner, github.Repository)
		default:
			source = expanded
		}
	}
	return &checkpointSourceProbe{
		executor: executor, checkout: checkout, source: source, label: configured.SourceLabel(), token: token,
	}, nil
}

func (p *checkpointSourceProbe) useScratch(repository string) error {
	prepared, err := core.ScratchCheckoutSource(p.executor, p.checkout, repository, p.source)
	if err != nil {
		return err
	}
	p.prepared = prepared
	return nil
}

func (p *checkpointSourceProbe) run(purpose string, refspecs []string, args ...string) ([]byte, error) {
	var arguments []string
	if p.token != nil {
		arguments = append(arguments, core.GithubTokenCredentialConfig()...)
	}
	arguments = append(arguments, p.prepared.Args...)
	arguments = append(arguments, args...)
	command := core.NewCommandSpec("git", arguments).WithPurpose(purpose)
	if err := core.UnattendedNetworkGit(&command, p.executor); err != nil {
		return nil, err
	}
	if p.token != nil {
		command.Env["GH_TOKEN"] = *p.token
	}
	if len(refspecs) > 0 {
		// A bundle can require more tips than fit on the command line.
		command = command.WithSensitiveStdin([]byte(strings.Join(refspecs, "\n") + "\n"))
	}
	output, err := p.executor.Execute(&command)
	if err != nil {
		return nil, err
	}
	if output.Status != 0 {
		detail := core.RedactGitDiagnostic(strings.TrimSpace(lossyText(output.Stderr)), p.source)
		if p.prepared.Address != "" && p.prepared.Address != p.source {
			detail = core.RedactGitDiagnostic(detail, p.prepared.Address)
		}
		if p.token != nil && *p.token != "" {
			detail = strings.ReplaceAll(detail, *p.token, "[redacted]")
		}
		if detail == "" {
			detail = fmt.Sprintf("git exited with status %d", output.Status)
		}
		return nil, fmt.Errorf("could not check configured source %s: %s", core.RustDebugString(core.DisplayURL(p.label)), detail)
	}
	return output.Stdout, nil
}

// tipRefspecs selects a depth-one fetch only when every prerequisite
// has an advertised name. Never ask the server for an interior object ID.
func tipRefspecs(required []string, tips map[string]string) []string {
	var specs []string
	seen := make(map[string]bool)
	for _, oid := range required {
		name := tips[oid]
		if name == "" {
			return nil
		}
		if !seen[name] {
			seen[name] = true
			specs = append(specs, name+":refs/mj-preflight/tips/"+strconv.Itoa(len(specs)))
		}
	}
	return specs
}

func (p *checkpointSourceProbe) fetchAndCheck(repository string, required, refspecs []string, shallow bool) (string, bool, error) {
	args := []string{"fetch", "--quiet", "--no-tags", "--filter=blob:none", "--refmap=", "--no-recurse-submodules"}
	if shallow {
		args = append(args, "--depth=1")
	} else {
		args = append(args, "--update-shallow")
	}
	args = append(args, "--stdin", "--", p.prepared.Address)
	if _, err := p.run("check checkpoint base commit", refspecs, args...); err != nil {
		return "", false, err
	}
	list := storedObjectsGit(core.ManagedWorktreeTargetLocal{}, repository,
		[]string{"rev-list", "--all"}, "list checkpoint source commits")
	history, err := checkedPreflightGit(p.executor, list)
	if err != nil {
		return "", false, err
	}
	missing := make(map[string]bool, len(required))
	for _, commit := range required {
		missing[commit] = true
	}
	for line := range bytes.Lines(history.Stdout) {
		delete(missing, string(bytes.TrimSpace(line)))
	}
	for _, commit := range required {
		if missing[commit] {
			return commit, true, nil
		}
	}
	return "", false, nil
}

func checkedPreflightGit(executor core.CommandExecutor, command core.CommandSpec) (core.CommandOutput, error) {
	output, err := executor.Execute(&command)
	if err != nil {
		return core.CommandOutput{}, err
	}
	if output.Status != 0 {
		return core.CommandOutput{}, fmt.Errorf("%s: %s", command.Purpose, core.RedactGitDiagnostic(strings.TrimSpace(lossyText(output.Stderr))))
	}
	return output, nil
}

// Resolve GitHub credentials against the selected origin without touching the
// lost checkout. This context is transient and is never persisted.
func rawRecoveryCredentialState(session *core.SessionRecord, conversion *rawToWorkspaceConversion) (core.StateState, error) {
	record := *session
	if err := applyRawToWorkspace(&record, conversion); err != nil {
		return core.StateState{}, err
	}
	if record.Project == nil {
		return core.StateState{}, errors.New("raw conversion project is missing")
	}
	// Copy on write, as `Arc::make_mut` does: the session's own snapshot is
	// shared and must keep naming its configured repository.
	project := *record.Project
	project.Bundle.Repositories = slices.Clone(project.Bundle.Repositories)
	index := slices.IndexFunc(project.Bundle.Repositories, func(repository core.ProjectRepository) bool {
		return repository.ID == conversion.repositoryID
	})
	if index < 0 {
		return core.StateState{}, errors.New("raw conversion primary repository is missing")
	}
	// The selected origin is authoritative even if saved configuration now
	// names a different GitHub repository.
	project.Bundle.Repositories[index].Github = nil
	record.Project = &project
	state := core.NewStateState()
	state.Sessions.Insert(record.ID, record)
	return state, nil
}

// Verify that a legacy linked-worktree archive's base commit / bundle
// prerequisites are available on its network origin before accepting a
// cross-target (`RawToWorkspace`) resume. If the starting commit exists only
// in `source_repository` on the original target, refuse with the ExecPlan's
// exact guidance.
func ensureLegacyWorktreeCrossTargetBaseOnOrigin(previous *core.SessionRecord, worktree *core.ManagedWorktree, archivePath string, archiveManifest *core.ArchiveManifest, executor core.CommandExecutor, githubToken core.GithubTokenSource) error {
	refusal := func() error {
		return core.RefusalPreconditionf(
			"this older session's starting commit exists only in %s on %s; resume it there, push, then move it",
			worktree.SourceRepository,
			previous.TargetTemplateID,
		).Final()
	}
	if len(archiveManifest.Repositories) != 1 {
		return refusal()
	}
	repository := &archiveManifest.Repositories[0]
	origin := strings.TrimSpace(repository.Metadata.Origin)
	if origin == "" || core.ValidateNetworkURL(origin) != nil {
		return refusal()
	}
	bundles, err := checkpoint.ReadCheckpointRepositoryBundles(archivePath)
	if err != nil {
		return err
	}
	index := slices.IndexFunc(bundles, func(bundle checkpoint.CheckpointRepositoryBundle) bool {
		return bundle.Metadata.ID == repository.Metadata.ID
	})
	if index < 0 {
		return refusal()
	}
	archived := bundles[index]
	destination := repository.Metadata.RelativeDestination
	configured := core.ProjectRepository{
		ID:           repository.Metadata.ID,
		Github:       nil,
		Local:        nil,
		GitRef:       nil,
		Destination:  destination,
		MbxNamespace: nil,
	}
	acceptedSource := core.NetworkGitSource{
		FetchURL: origin,
		PushURLs: slices.Clone(repository.Metadata.PushURLs),
	}
	_, missing, err := checkpointSourceMissingCommit(&configured, &acceptedSource, &archived, executor, githubToken)
	if err != nil {
		return err
	}
	if missing {
		return refusal()
	}
	return nil
}

// What the conversation is told when a local session moves into a target.
func conversionNotice(targetID string, checkout string, branch *string, retire *core.ManagedWorktree) l10n.Message {
	// The checkout is on a branch or on a detached head: each is a sentence
	// of its own, and so is each of the two endings.
	if branch == nil {
		if retire != nil {
			return l10n.Msg(
				"This session moved out of %s and into the %s target, where its checkout is on a detached head. Its branch %s stays in %s.",
				checkout,
				targetID,
				retire.Branch,
				retire.SourceRepository,
			)
		}
		return l10n.Msg(
			"This session moved out of %s and into the %s target, where its checkout is on a detached head. The checkout on this machine stays where it is.",
			checkout,
			targetID,
		)
	}
	if retire != nil {
		return l10n.Msg(
			"This session moved out of %s and into the %s target, where its checkout is on %s. Its branch %s stays in %s.",
			checkout,
			targetID,
			*branch,
			retire.Branch,
			retire.SourceRepository,
		)
	}
	return l10n.Msg(
		"This session moved out of %s and into the %s target, where its checkout is on %s. The checkout on this machine stays where it is.",
		checkout,
		targetID,
		*branch,
	)
}

// The archive a converting resume provisions and restores from: the previous
// archive's session, conversation, and native state, with the host checkout's
// snapshot as its only repository.
//
// The snapshot carries network provenance, so this archive is what lets the
// destination clone a real remote and later checkpoint like any other
// isolated session.
func conversionCheckpoint(previousArchive string, snapshot checkpoint.RepositorySnapshot, output string) (metadata core.CheckpointMetadata, manifest core.ArchiveManifest, resultErr error) {
	previous, err := checkpoint.VerifyArchiveStreaming(previousArchive)
	if err != nil {
		return core.CheckpointMetadata{}, core.ArchiveManifest{}, fmt.Errorf("read checkpoint archive %s: %w", previousArchive, err)
	}
	// Native harness state and relay attachments travel byte for byte: a
	// conversion replaces repository content and nothing else.
	parent := filepath.Dir(output)
	if output == "" || parent == output {
		return core.CheckpointMetadata{}, core.ArchiveManifest{}, errors.New("conversion checkpoint has no parent")
	}
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return core.CheckpointMetadata{}, core.ArchiveManifest{}, err
	}
	spool, err := os.MkdirTemp(parent, "conversion-native-")
	if err != nil {
		return core.CheckpointMetadata{}, core.ArchiveManifest{}, err
	}
	defer func() {
		// The spool lives next to the archive being written and is only
		// read while the archive is written, so it goes on every exit path.
		if removeErr := os.RemoveAll(spool); removeErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("remove the conversion spool %s: %w", spool, removeErr))
		}
	}()
	payloadReader, err := checkpoint.CheckpointPayloadReaderOpen(previousArchive)
	if err != nil {
		return core.CheckpointMetadata{}, core.ArchiveManifest{}, err
	}
	defer payloadReader.Close() //nolint:errcheck // read-only handle
	var nativeArtifacts []core.NativeArtifact
	for index := range previous.Manifest.Payloads {
		descriptor := &previous.Manifest.Payloads[index]
		if descriptor.Role.Kind != core.PayloadRoleNativeArtifact {
			continue
		}
		path := filepath.Join(spool, strconv.Itoa(len(nativeArtifacts)))
		file, err := os.Create(path)
		if err != nil {
			return core.CheckpointMetadata{}, core.ArchiveManifest{}, err
		}
		copyErr := payloadReader.CopyPayload(descriptor, file)
		closeErr := file.Close()
		if copyErr != nil {
			return core.CheckpointMetadata{}, core.ArchiveManifest{}, copyErr
		}
		if closeErr != nil {
			return core.CheckpointMetadata{}, core.ArchiveManifest{}, closeErr
		}
		nativeArtifacts = append(nativeArtifacts, core.NativeArtifact{
			RelativePath: descriptor.Role.RelativePath,
			Data:         core.NativeArtifactDataFile(path),
			Mode:         descriptor.Mode,
		})
	}
	canonicalSession := previous.CanonicalSession
	eventFrontier := canonicalSession.EventFrontier
	written, err := checkpoint.WriteArchiveAtomic(output, &checkpoint.ArchiveInput{
		Session: previous.Manifest.Session,
		// Provenance for a person reading the archive; a restore reads
		// nothing from it, so the target it was captured on stands.
		Target: previous.Manifest.Target,
		Bundle: core.BundleManifest{
			ID: previous.Manifest.Bundle.ID,
			// A restore finds the primary repository by this id, and with
			// it the working directory the native transcript is rewritten
			// to, so it has to name the snapshot.
			PrimaryRepository: snapshot.Metadata.ID,
		},
		CanonicalSession: canonicalSession,
		NativeArtifacts:  nativeArtifacts,
		Repositories:     []checkpoint.RepositorySnapshot{snapshot},
	})
	if err != nil {
		return core.CheckpointMetadata{}, core.ArchiveManifest{}, fmt.Errorf("write the conversion archive %s: %w", output, err)
	}
	return core.CheckpointMetadata{
		ArchivePath:   output,
		Sha256:        written.ArchiveSha256,
		CreatedAt:     now(),
		EventFrontier: eventFrontier,
	}, written.Manifest, nil
}
