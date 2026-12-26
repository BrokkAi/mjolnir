package mjimport

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

var errImportSourceUnavailable = errors.New("could not verify import source")

// ls-remote supplies both the tag object and its peeled target. Fetch
// by advertised name even when an older server rejects requests by ID.
func advertisedImportRefs(output string) map[string]string {
	refs := make(map[string]string)
	for _, line := range importLines(output) {
		oid, ref, ok := strings.Cut(line, "\t")
		if !ok || !core.IsObjectID(oid) || !(strings.HasPrefix(ref, "refs/heads/") || strings.HasPrefix(ref, "refs/tags/")) {
			continue
		}
		name, peeled := strings.CutSuffix(ref, "^{}")
		if peeled || refs[name] == "" {
			refs[name] = oid
		}
	}
	byID := make(map[string]string)
	for name, oid := range refs {
		if prev := byID[oid]; prev == "" || name < prev {
			byID[oid] = name
		}
	}
	return byID
}

func importNetworkFailure(url string, out core.CommandOutput, err error) string {
	detail := strings.TrimSpace(core.LossyUTF8(out.Stderr))
	if err != nil {
		detail = err.Error()
	}
	return core.RedactGitDiagnostic(detail, url)
}

// A restore starts from a clone. Even a successful fetch by SHA would
// not prove that the clone has local after a deletion or force push.
// local is the base the checkout's refs suggest, empty when they suggest
// none; it is never empty for a branch with no commit.
func liveImportBase(path, url, local string, network core.CommandExecutor) (string, error) {
	scratch, err := os.MkdirTemp("", "import-base-")
	if err != nil {
		return "", err
	}
	defer core.RemoveAllLeftover(scratch, core.LeftoverScratch)
	if err := initImportScratch(path, scratch); err != nil {
		return "", err
	}
	// Both network commands read the same configuration, so the fetch
	// reaches the source the listing read.
	source, err := core.ScratchCheckoutSource(network, path, scratch, url)
	if network.CancellationRequested() {
		return "", errImportCancelled
	}
	if err != nil {
		return "", err
	}
	list, err := core.UnattendedRemoteGit(url, slices.Concat(source.Args, []string{"ls-remote", "--", source.Address, "refs/heads/*", "refs/tags/*"}), network)
	var out core.CommandOutput
	if err == nil {
		out, err = network.ExecuteWithStdin(&list, bytes.NewReader(nil))
	}
	if network.CancellationRequested() {
		return "", errImportCancelled
	}
	if err != nil || out.Status != 0 {
		slog.Warn("could not list source refs, falling back to the checkout's refs", "repository", path, "source", core.DisplayURL(url), "status", out.Status, "error", importNetworkFailure(url, out, err))
		return "", errImportSourceUnavailable
	}
	refs := advertisedImportRefs(string(out.Stdout))
	var tips bytes.Buffer
	for oid := range refs {
		tips.WriteString(oid + "\n")
	}
	head, hasHead, err := gitOptionalText(path, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	// Capture deltas from the merge base of HEAD and the base, so a local
	// base that shares no history with HEAD is never kept, even when the
	// source has it. A branch with no commit deltas from the base itself.
	keepLocal := local != "" && !hasHead
	if local != "" && hasHead {
		merged, err := checkpoint.MergeBase(checkpoint.SystemGit{}, path, local)
		if err != nil {
			return "", err
		}
		keepLocal = merged != nil
	}
	// Only fetch if known commits cannot establish containment.
	var exclusions []byte
	for fetched := false; ; fetched = true {
		types, err := gitOutput(scratch, tips.Bytes(), "cat-file", "--batch-check=%(objectname) %(objecttype)")
		if err != nil {
			return "", err
		}
		exclusions = nil
		var missing bytes.Buffer
		for _, line := range importLines(types) {
			oid, kind, _ := strings.Cut(line, " ")
			switch kind {
			case "commit":
				exclusions = append(exclusions, "^"+oid+"\n"...)
			case "missing":
				missing.WriteString(refs[oid] + "\n")
			}
		}
		if keepLocal && len(exclusions) > 0 {
			outside, err := gitText(scratch, exclusions, "rev-list", "--max-count=1", "--stdin", local)
			if err != nil {
				return "", err
			}
			if outside == "" {
				return local, nil
			}
		}
		if missing.Len() == 0 {
			break
		}
		// A ref can move between ls-remote and fetch.
		if fetched {
			slog.Warn("advertised commits still missing after fetch, falling back to the checkout's refs", "repository", path, "source", core.DisplayURL(url))
			return "", errImportSourceUnavailable
		}
		fetch, err := core.UnattendedRemoteGit(url, slices.Concat(source.Args, []string{"fetch", "--filter=tree:0", "--no-tags", "--no-write-fetch-head", "--refmap=", "--no-recurse-submodules", "--stdin", "--", source.Address}), network)
		var result core.CommandOutput
		if err == nil {
			result, err = network.ExecuteWithStdin(&fetch, &missing)
		}
		if network.CancellationRequested() {
			return "", errImportCancelled
		}
		if err != nil || result.Status != 0 {
			slog.Warn("could not fetch source refs, falling back to the checkout's refs", "repository", path, "source", core.DisplayURL(url), "status", result.Status, "error", importNetworkFailure(url, result, err))
			return "", errImportSourceUnavailable
		}
	}
	// A branch with no commit walks from the local base instead: every
	// boundary is then an ancestor of it, which delta capture can resolve in
	// the checkout, and is on a live ref, which a clone has.
	anchor := head
	if !hasHead {
		anchor = local
	}
	if anchor != "" && len(exclusions) > 0 {
		base, ok, err := nearestBoundary(scratch, anchor, exclusions)
		if err != nil || ok {
			return base, err
		}
	}
	return "", fmt.Errorf("repository %s shares no history with the branches and tags of its selected network source", path)
}

// Borrow checkout objects read-only, including a linked worktree's
// shared object store. All writes from fetch stay in scratch.
func initImportScratch(path, scratch string) error {
	format, err := gitText(path, nil, "rev-parse", "--show-object-format")
	if err != nil {
		return err
	}
	common, err := gitOutput(path, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	common = strings.TrimSuffix(common, "\n")
	if _, err := gitText(scratch, nil, "init", "--bare", "--object-format="+format); err != nil {
		return err
	}
	objects := filepath.ToSlash(filepath.Join(common, "objects"))
	if strings.ContainsAny(objects, "\r\n") {
		return fmt.Errorf("invalid alternate object directory %q", objects)
	}
	if err := os.WriteFile(filepath.Join(scratch, "objects", "info", "alternates"), []byte(objects+"\n"), 0600); err != nil {
		return err
	}
	shallow, err := os.ReadFile(filepath.Join(common, "shallow"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(scratch, "shallow"), shallow, 0600)
}
