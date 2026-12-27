//go:build unix

// The retained-target cleanups run their real sh scripts, which a Windows
// controller does not use for local bare and local Docker targets.

package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Hard-won: #1739: non-Podman retained targets retried cleanup at every daemon start.
func TestRetainedNonPodmanCleanupBlocksUntilARecoveryCopyThenRetires(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	id := "0123456789abcdef0123456789abcdef"
	c := StoppedPodmanCleanupController(id)
	session := c.State.Sessions.IndexMut(id)
	checkout := t.TempDir()
	worker := filepath.Join(t.TempDir(), id)
	profile := targets.LocalNestedProfileRoot(id)
	for _, path := range []string{worker, profile} {
		requireNoError(t, os.MkdirAll(path, 0700))
	}
	session.ProjectDirectory = &checkout
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: worker}
	session.TargetTemplateID = "bare"
	c.Config.Targets["bare"] = core.TargetTemplateLocalBare{}
	PersistControllerFixture(&c)
	cleanup := func() error {
		_, err := lifecycleAScope(t, id, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, c.CleanupStoppedTarget(ctx, id, core.ProcessExecutor{}, nil)
		})
		return err
	}
	if err := cleanup(); err == nil || !strings.Contains(alternateErrorText(err), checkoutKeptFailure) {
		t.Fatalf("cleanup without a recovery copy: %v", err)
	}
	if !c.DeferredCleanupFailureUnchanged(id) {
		t.Fatal("missing recovery copy should block startup retries")
	}
	checkpoint := WriteNetworkCheckpointArchive(t.TempDir(), id, 7)
	c.State.Sessions.IndexMut(id).Checkpoint = &checkpoint
	if c.DeferredCleanupFailureUnchanged(id) {
		t.Fatal("verified recovery copy should unblock cleanup")
	}
	requireNoError(t, cleanup())
	if c.State.Sessions.Index(id).Target != nil {
		t.Fatal("retained target after cleanup")
	}
	for _, path := range []string{worker, profile} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected removal of %s: %v", path, err)
		}
	}
	_, err := os.Stat(checkout)
	requireNoError(t, err)
}

func TestRetainedDockerCleanup(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	core.SetSSHConnectionSharingForTest(&core.SshSharingForTest{Kind: core.SshSharingForTestDisabled})
	defer core.SetSSHConnectionSharingForTest(nil)
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	core.InstallFakeCommand(bin, "ssh", `#!/bin/sh
for arg do remote=$arg; done
exec sh -c "$remote"
`)
	// The owned container exists while the file $OWNED_PRESENT exists, so
	// inspection and listing agree before and after its removal.
	core.InstallFakeCommand(bin, "docker", `#!/bin/sh
echo "$*" >> "$DOCKER_LOG"
case "$1 $2" in
 "container inspect")
    [ "$5" = "$OWNED" ] && [ -e "$OWNED_PRESENT" ] || exit 1
    case "$4" in *Running*) echo false ;; *) echo "true|$SESSION_ID" ;; esac ;;
 "container ls")
    [ ! -e "$OWNED_PRESENT" ] || echo "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef $OWNED|exited" ;;
 "rm --force")
    [ "$3" != "$OWNED" ] || rm -f "$OWNED_PRESENT" ;;
 "info "|"volume ls") exit 0 ;;
 "volume inspect") exit 1 ;;
 *) exit 2 ;;
esac
`)
	for i, tc := range []struct {
		name            string
		remote, present bool
	}{
		{"local-present", false, true},
		{"local-gone", false, false},
		{"ssh-present", true, true},
		{"ssh-gone", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := fmt.Sprintf("%032x", i+1)
			name, err := core.ResourceName(id)
			requireNoError(t, err)
			log := filepath.Join(t.TempDir(), "calls")
			t.Setenv("DOCKER_LOG", log)
			t.Setenv("OWNED", name)
			t.Setenv("SESSION_ID", id)
			present := filepath.Join(t.TempDir(), "present")
			if tc.present {
				requireNoError(t, os.WriteFile(present, nil, 0o600))
			}
			t.Setenv("OWNED_PRESENT", present)
			c := StoppedPodmanCleanupController(id)
			s := c.State.Sessions.IndexMut(id)
			s.TargetTemplateID = "docker"
			template := containerTarget("test:latest", core.ImagePullPolicyAuto)
			if tc.remote {
				s.Target = core.TargetLocatorSshDocker{ContainerID: name, Host: "builder"}
				c.Config.Targets["docker"] = core.TargetTemplateSshDocker{SSH: core.SshConnection{Host: "builder"}, ContainerTemplate: template}
			} else {
				s.Target = core.TargetLocatorLocalDocker{ContainerID: name}
				c.Config.Targets["docker"] = core.TargetTemplateLocalDocker{ContainerTemplate: template}
			}
			checkpoint := WriteNetworkCheckpointArchive(t.TempDir(), id, 7)
			s.Checkpoint = &checkpoint
			s.SetLastFailure(core.SessionFailureDeferredCleanup, "deferred target cleanup failed: session "+id+" retained a non-Podman target after stopping. Review the retained target placement before retrying cleanup.")
			PersistControllerFixture(&c)
			if c.DeferredCleanupFailureUnchanged(id) {
				t.Error("legacy placement failure still blocks retry")
			}
			_, err = lifecycleAScope(t, id, func(ctx context.Context) (struct{}, error) {
				return struct{}{}, c.CleanupStoppedTarget(ctx, id, core.ProcessExecutor{}, nil)
			})
			requireNoError(t, err)
			loaded, err := store.LoadState()
			requireNoError(t, err)
			if got := loaded.Sessions.Index(id); got.Target != nil || got.LastError != nil {
				t.Fatalf("target=%v error=%v", got.Target, got.LastError)
			}
			env, err := store.SessionEnvironment(id)
			requireNoError(t, err)
			if env == nil || env.Phase != store.EnvironmentPhaseReclaimed {
				t.Fatalf("environment not reclaimed: %+v", env)
			}
			calls, err := os.ReadFile(log)
			requireNoError(t, err)
			if !strings.Contains(string(calls), "container inspect") {
				t.Fatalf("no container inspection: %s", calls)
			}
			var removals []string
			for _, line := range strings.Split(string(calls), "\n") {
				if strings.HasPrefix(line, "rm ") || strings.HasPrefix(line, "volume rm ") {
					removals = append(removals, line)
				}
			}
			var want []string
			if tc.present {
				want = []string{"rm --force " + name}
			}
			if !slices.Equal(removals, want) {
				t.Fatalf("want removals %v, got calls %s", want, calls)
			}
		})
	}
}
