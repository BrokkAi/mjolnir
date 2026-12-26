//go:build unix

package controller

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const checkoutSSHURL = "ssh://git@checkout-ssh.invalid/app.git"

func isolateCheckoutSSH(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, name := range []string{"GIT_SSH_COMMAND", "SSH_ASKPASS_REQUIRE"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
}

func recordingCheckoutSSH(t *testing.T, bare string) (string, func(string)) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	script := fmt.Sprintf(`#!/bin/sh
echo "$SSH_ASKPASS_REQUIRE/$SSH_ASKPASS $*" >> '%s'
exec git-upload-pack '%s'
`, log, bare)
	requireNoError(t, os.WriteFile(filepath.Join(dir, "ssh"), []byte(script), 0755))
	return dir, func(args string) {
		t.Helper()
		data, err := os.ReadFile(log)
		requireNoError(t, err)
		if !strings.Contains(string(data), "force/false "+args) {
			t.Fatalf("expected unattended SSH with %q, got %s", args, data)
		}
	}
}

// Resume uses the checkout key while available and batch SSH after the checkout moves.
func TestFetchSourceCommitUsesCheckoutSSH(t *testing.T) {
	isolateCheckoutSSH(t)
	checkout := CommittedRepository(t)
	bare := t.TempDir()
	store.TestGit(checkout, []string{"clone", "--bare", checkout, bare})
	commit := store.TestGit(checkout, []string{"rev-parse", "HEAD"})
	for _, name := range []string{"present", "missing"} {
		t.Run(name, func(t *testing.T) {
			local := checkout
			dir, check := recordingCheckoutSSH(t, bare)
			args := "-i checkout-key"
			if name == "present" {
				store.TestGit(checkout, []string{"config", "core.sshCommand", filepath.Join(dir, "ssh") + " " + args})
			} else {
				local = filepath.Join(t.TempDir(), "missing")
				t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
				args = "-o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=15"
			}
			scratch := t.TempDir()
			store.TestGit(scratch, []string{"init", "--bare"})
			out, err := fetchSourceCommit(core.ProcessExecutor{}, scratch, &core.ProjectRepository{Local: &local}, &core.NetworkGitSource{FetchURL: checkoutSSHURL}, commit, fixedGithubToken(nil))
			requireNoError(t, err)
			if out.Status != 0 {
				t.Fatalf("fetch: %s", out.Stderr)
			}
			check(args)
		})
	}
}

// The same URL can advertise different commits to different checkout keys.
func TestWorkspacePublicationUsesCheckoutSSH(t *testing.T) {
	isolateCheckoutSSH(t)
	project := &core.ProjectBundleSnapshot{NetworkSources: map[string]core.NetworkGitSource{}}
	groups := map[string][]publicationEvidence{}
	checks := map[string]func(string){}
	for _, id := range []string{"one", "two"} {
		checkout := CommittedRepository(t)
		store.TestGit(checkout, []string{"commit", "--allow-empty", "-m", id})
		bare := t.TempDir()
		store.TestGit(checkout, []string{"clone", "--bare", checkout, bare})
		dir, check := recordingCheckoutSSH(t, bare)
		args := "-i " + id
		checks[args] = check
		store.TestGit(checkout, []string{"config", "core.sshCommand", filepath.Join(dir, "ssh") + " " + args})
		project.Bundle.Repositories = append(project.Bundle.Repositories, core.ProjectRepository{ID: id, Local: &checkout})
		project.NetworkSources[id] = core.NetworkGitSource{FetchURL: checkoutSSHURL}
		groups[id] = []publicationEvidence{{origin: checkoutSSHURL, heads: []string{store.TestGit(checkout, []string{"rev-parse", "HEAD"})}}}
	}
	requireNoError(t, checkWorkspacePublication(core.ProcessExecutor{}, project, groups))
	for args, check := range checks {
		check(args)
	}
}
