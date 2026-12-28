package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// RevalidateSourceTags runs under lifecycle exclusion before removing a
// clone. The source checkout and its tags can change without an MJ write.
func RevalidateSourceTags(ctx context.Context, session *core.SessionRecord) bool {
	if !session.CanArchivePublishedWork() || session.Publication.SourceTags == nil {
		return false
	}
	proof := session.Publication.SourceTags
	executor := core.CancellableProcessExecutorWithTimeout(15 * time.Second).WithCancellation(ctx)
	clone := session.ManagedWorktree
	if !proof.Matches(clone) {
		return false
	}
	worker, err := publicationWorker(executor, clone.Target)
	if err != nil {
		return false
	}
	cmd := publicationProbeCommand(clone.Target, worker, clone.SourceRepository, proof.Origin, true)
	out, err := executor.Execute(&cmd)
	return err == nil && out.Status == 0 && verifySourceTags(executor, clone, proof) == nil
}

// Only tags kept in the user's own independent repository can substitute
// for tags absent from the remote. This never proves a branch or HEAD.
func verifySourceTags(executor core.CommandExecutor, checkout *core.ManagedWorktree, proof *core.SourceTagEvidence) error {
	if !proof.Matches(checkout) {
		return errors.New("missing local source tag evidence")
	}
	if err := independentTagSource(executor, checkout); err != nil {
		return err
	}
	// Read the raw object ID (including the annotation) and force Git to
	// inspect the object and its target without replacements or lazy fetches.
	// Matches accepted only a clone on this machine.
	list := storedObjectsGit(checkout.Target, proof.Repository, []string{
		"for-each-ref",
		"--format=%(refname)%09%(objectname)%09%(objecttype)%09%(*objecttype)%09%(*objectname)%09%(symref)%09%(type)", "refs/tags/",
	}, "check independent source tags")
	output, err := executor.Execute(&list)
	if err != nil {
		return err
	}
	listing, err := commandStdout(output, list.Purpose)
	if err != nil {
		return err
	}
	gitDir := filepath.Join(proof.Repository, ".git")
	matched := 0
	for _, line := range rustLines(listing) {
		fields := strings.Split(line, "\t")
		if len(fields) != 7 || fields[5] != "" || fields[2] == "" {
			continue
		}
		name, oid := fields[0], fields[1]
		if proof.Tags[name] != oid || oid == "" {
			continue
		}
		objects := []string{oid}
		if fields[2] == "tag" {
			// %(type) names the direct target. Starred fields can peel
			// past intermediate tags whose storage we haven't verified.
			if fields[6] == "tag" || fields[3] == "" || fields[6] != fields[3] || !core.IsObjectID(fields[4]) {
				return errors.New("cannot verify the annotated tag target")
			}
			objects = append(objects, fields[4])
		}
		// A packed tag or object has no loose file. If a loose path
		// exists, it too must be independent of a session's checkout.
		if err := core.RejectSymlinks(gitDir, filepath.FromSlash(name), true); err != nil {
			return err
		}
		for _, id := range objects {
			if err := core.RejectSymlinks(gitDir, filepath.Join("objects", id[:2], id[2:]), true); err != nil {
				return err
			}
		}
		matched++
	}
	if matched != len(proof.Tags) {
		return errors.New("saved tags do not match the independent source repository")
	}
	return nil
}

// Restrict the exception to ordinary working repositories with their own
// .git directory. A linked worktree, cache, or shared object store could
// lose its tags or objects to this or a later session's cleanup.
func independentTagSource(executor core.CommandExecutor, checkout *core.ManagedWorktree) error {
	source := checkout.SourceRepository
	root, err := core.Canonicalize(source)
	if err != nil {
		return err
	}
	for _, path := range []string{source, root} {
		normalized := strings.ToLower(filepath.ToSlash(path)) + "/"
		if core.IsManagedProjectCheckout(normalized) || strings.Contains(normalized, "/.mj/worktrees/") ||
			strings.Contains(normalized, "/.cache/mjolnir/git/") || strings.Contains(normalized, "/run/hel/git-cache/") ||
			core.ManagedCheckoutPathStartsWith(checkout.Target, path, core.CurrentDataLayout().Root()) {
			return errors.New("tag source belongs to MJ")
		}
	}
	if filepath.Dir(checkout.WorktreeRoot) != filepath.Join(source, ".mj", "clones") {
		return errors.New("clone is outside its declared source")
	}
	if err := core.RejectSymlinks(root, filepath.Join(".mj", "clones", filepath.Base(checkout.WorktreeRoot)), true); err != nil {
		return err
	}

	gitDir := filepath.Join(root, ".git")
	objects := filepath.Join(gitDir, "objects")
	// Each path is asked for alone: Git prints it as it is, followed by a
	// line break, and a name may hold line breaks too (#3297).
	for _, storage := range []struct {
		option []string
		wanted string
	}{
		{[]string{"--show-toplevel"}, root},
		{[]string{"--absolute-git-dir"}, gitDir},
		{[]string{"--git-common-dir"}, gitDir},
		{[]string{"--git-path", "objects"}, objects},
	} {
		printed, err := managedGitPath(executor, checkout.Target, source,
			append([]string{"rev-parse", "--path-format=absolute"}, storage.option...), "locate source Git storage")
		if err != nil {
			return err
		}
		if resolved, err := core.CanonicalGitOutputPath(printed); err != nil || !core.HostPathEqual(resolved, storage.wanted) {
			return errors.New("source Git storage is not independent")
		}
	}
	for _, path := range []string{"packed-refs", "reftable", "objects/pack", "objects/info"} {
		if err := core.RejectSymlinks(gitDir, filepath.FromSlash(path), true); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(filepath.Join(objects, "info", "alternates")); !errors.Is(err, os.ErrNotExist) || os.Getenv("GIT_ALTERNATE_OBJECT_DIRECTORIES") != "" {
		return errors.New("source Git objects may depend on an alternate store")
	}
	for _, path := range []string{filepath.Join(objects, "pack"), filepath.Join(gitDir, "reftable")} {
		files, err := os.ReadDir(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, file := range files {
			if core.ModeIsLink(file.Type()) {
				return errors.New("source Git storage contains a linked file")
			}
		}
	}
	return nil
}

// managedGitPath is the one path Git printed: managedGitStdout without its
// removal of every trailing line break, which a path may end in (#3297).
func managedGitPath(executor core.CommandExecutor, target core.ManagedWorktreeTarget, directory string, args []string, purpose string) (string, error) {
	command := managedGitCommand(core.SshTrafficClassControl, target, directory, args, purpose)
	output, err := executor.Execute(&command)
	if err != nil {
		return "", err
	}
	if output.Status != 0 {
		return "", fmt.Errorf("%s failed with status %d: %s", purpose, output.Status, strings.TrimSpace(lossyText(output.Stderr)))
	}
	stdout, err := stringFromUTF8(output.Stdout)
	if err != nil {
		return "", fmt.Errorf("%s produced non-UTF-8 output: %w", purpose, err)
	}
	return core.GitOutputLine(stdout), nil
}
