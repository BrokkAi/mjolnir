package controller

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// Each upload runs its real remote command here. The uploaded file is a link
// to /dev/full, where every write fails for lack of space, or a directory,
// which no write can replace.
//
// Hard-won: #2553: scp said only "Failure" for a full remote disk, so the host was not recorded as full.
func TestUploadOntoAFullRemoteDiskRecordsOnlyThatFileSystem(t *testing.T) {
	const session = "0123456789abcdef0123456789abcdef"
	targets.InstallNoSpaceObserver()
	bin := t.TempDir()
	core.InstallScriptOnlyFake(bin, "ssh", `for last; do :; done
cd "$HOME" && exec sh -c "$last"
`)
	// The host's `cat` answers in the host's language unless told otherwise.
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	core.InstallScriptOnlyFake(bin, "cat", `[ "$LC_ALL" != C ] || exec `+core.PosixQuote(cat)+`
echo 'cat: Schreibfehler: Auf dem Gerät ist kein Speicherplatz mehr verfügbar' >&2
exit 1
`)
	t.Setenv("LC_ALL", "POSIX")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	core.SetSSHConnectionSharingForTest(&core.SshSharingForTest{Kind: core.SshSharingForTestDisabled})
	t.Cleanup(func() { core.SetSSHConnectionSharingForTest(nil) })
	local := filepath.Join(t.TempDir(), "checkpoint.hel.zip")
	// Larger than the pipe between the two ends.
	if err := os.WriteFile(local, make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	for kind, written := range map[core.TargetsTargetLocatorKind]string{
		core.TargetsTargetLocatorSshBare:     "worker/spec file.json",
		core.TargetsTargetLocatorSshHostBare: "worker/spec file.json",
		core.TargetsTargetLocatorSshPodman:   core.RemoteUploadStaging + "/" + session + "-checkpoint.json",
	} {
		for _, full := range []bool{true, false} {
			t.Run(string(kind)+map[bool]string{true: "/full", false: "/other-error"}[full], func(t *testing.T) {
				home := t.TempDir()
				t.Setenv("HOME", home)
				// The storage board is one per data directory.
				t.Setenv("MJ_DATA_DIR", t.TempDir())
				destination := filepath.Join(home, written)
				if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
					t.Fatal(err)
				}
				var err error
				if full {
					err = os.Symlink("/dev/full", destination)
				} else {
					err = os.Mkdir(destination, 0o700)
				}
				if err != nil {
					t.Fatal(err)
				}
				space := func(mount string) core.FilesystemSpace {
					return core.FilesystemSpace{Mount: mount, AvailableBytes: 40 << 30, TotalBytes: 80 << 30, Paths: []string{mount}}
				}
				locator := core.TargetsTargetLocator{
					Kind: kind, SSH: &core.SshTarget{Destination: "user@build"}, ContainerID: "container",
				}
				connection := core.StorageConnectionOf(locator.SSH)
				targets.RecordSamples([]core.HostStorageSample{{
					Host: "build", Connection: connection, Home: &home, Filesystems: []core.FilesystemSpace{space("/"), space(home)},
				}}, core.EpochSeconds())
				remote := written
				if kind == core.TargetsTargetLocatorSshHostBare {
					remote = destination
				}
				if err := uploadCheckpointSpec(core.ProcessExecutor{}, &locator, session, local, remote); err == nil ||
					strings.Contains(err.Error(), "No space left on device") != full {
					t.Fatalf("error = %v, want the remote cause", err)
				}
				view, _ := targets.View("build", connection)
				if view.UnattributedNoSpace != nil {
					t.Fatalf("the whole host is held: %q", *view.UnattributedNoSpace)
				}
				for _, filesystem := range view.Filesystems {
					want := core.StorageConditionOk
					if full && filesystem.Mount == home {
						want = core.StorageConditionFull
					}
					if filesystem.Condition != want {
						t.Errorf("%s is %s, want %s", filesystem.Mount, filesystem.Condition, want)
					}
				}
			})
		}
	}
}

func TestDiscardedRestartPreservesLiveMbxLaunchers(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_TEST_DISCARD_MBX", func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root).Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher())
	}) {
		return
	}
	installIsolatedWriter(t)
	const id = "0123456789abcdef0123456789abcdef"
	f := newCachedSessionFixture(t, id)
	f.executor.hostMbxPresent = false
	f.executor.execute = func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		if cmd.Purpose == "create container harness preparation staging" {
			return core.CommandOutput{}, context.Canceled
		}
		return f.executor.run(cmd)
	}
	c := f.controller()
	c.Config = ResumeCompatibilityConfig()
	c.Config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, f.home)
	f.session.ProjectDirectory = &f.directory
	f.session.Target = core.TargetLocatorLocalPodman{ContainerID: f.backend.ContainerID, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	c.State.Sessions.Insert(id, f.session)
	c.State.EnvironmentOwners.Insert(id, id)
	const shim = "#!/bin/sh\n# mjolnir-mbx-shim\nexec /cache/mbx\n"
	launcher := filepath.Join(f.localRoot, "bin", "cargo")
	requireNoError(t, os.WriteFile(launcher, []byte(shim), 0755))
	p := c.PrepareRestartWorker(context.Background(), id, f.executor)
	p.Close()
	if !errors.Is(p.Err, context.Canceled) {
		t.Fatalf("expected cancellation during harness staging, got %v", p.Err)
	}
	got, err := os.ReadFile(launcher)
	if err != nil || string(got) != shim {
		t.Fatalf("discarded restart changed live cargo launcher: got %q, err %v", got, err)
	}
}

func TestMbxReplacementChangesLiveCacheOnlyOnPublish(t *testing.T) {
	for _, tc := range []struct {
		name        string
		available   bool
		failPublish bool
	}{{"refresh", true, false}, {"disable", false, false}, {"publication failed", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCachedSessionFixture(t, "replace-cache")
			f.executor.hostMbxPresent = tc.available
			const oldPolicy = "[gc]\nmax_total_size = '1GB'\n"
			const oldShim = "#!/bin/sh\n# mjolnir-mbx-shim\nexec /cache/mbx\n"
			policy := filepath.Join(f.helRoot, "mbx-config/config.toml")
			requireNoError(t, os.MkdirAll(filepath.Dir(policy), 0700))
			requireNoError(t, os.WriteFile(policy, []byte(oldPolicy), 0600))
			launchers := []string{filepath.Join(f.localRoot, "bin/cargo"), filepath.Join(f.localRoot, "bin/mbx")}
			for _, path := range launchers {
				requireNoError(t, os.WriteFile(path, []byte(oldShim), 0755))
			}

			p, err := workerlaunch.PrepareBuildCacheShim(&f.session, &f.backend, &f.launch, f.executor)
			requireNoError(t, err)
			defer p.Close()
			requireFileText(t, policy, oldPolicy)
			for _, path := range launchers {
				requireFileText(t, path, oldShim)
			}
			if notice := f.executor.noticeText(); notice != "" {
				t.Fatalf("notice before acceptance: %s", notice)
			}

			if tc.failPublish {
				f.executor.execute = func(cmd *core.CommandSpec) (core.CommandOutput, error) {
					if cmd.Purpose == "publish the prepared session mbx" {
						return core.CommandOutput{}, errors.New("rename failed")
					}
					return f.executor.run(cmd)
				}
			}
			p.Publish(f.executor)
			// A sibling's working launcher still uses the shared policy.
			if tc.failPublish {
				requireFileText(t, policy, oldPolicy)
			} else {
				requireFileText(t, policy, hostMbxConfig)
			}
			if !tc.available || tc.failPublish {
				if tc.failPublish && !strings.Contains(f.executor.noticeText(), "rename failed") {
					t.Fatalf("missing publication failure notice: %q", f.executor.noticeText())
				}
				for _, path := range launchers {
					if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("expected %s removed, got %v", path, err)
					}
				}
				if notice := f.executor.noticeText(); !strings.Contains(notice, "build cache is unavailable") {
					t.Fatalf("missing disable notice: %q", notice)
				}
				return
			}
			for _, path := range launchers {
				shim, err := os.ReadFile(path)
				requireNoError(t, err)
				if !strings.Contains(string(shim), "exec '"+filepath.Join(f.localRoot, "mbx")+"' \"$@\"") {
					t.Fatalf("%s does not run the live mbx: %s", path, shim)
				}
			}
		})
	}
}
