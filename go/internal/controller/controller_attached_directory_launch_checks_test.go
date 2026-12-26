package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// A session record loads a directory saved before the launch checks refused a
// ',' or ':' in a path. A Nitro sandbox attaches no directory, so Move and
// Resume onto it keep that saved directory on the record instead of refusing;
// a target that attaches it, or a directory the request adds, still gets the
// launch checks (#3051).
func TestMoveAndResumeOntoNitroKeepASavedDirectoryTheLaunchChecksRefuse(t *testing.T) {
	if !taInChild(t, "MJ_ATTACHED_DIRECTORY_LAUNCH_CHECKS_CHILD", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	dataDirectory := os.Getenv("MJ_DATA_DIR")
	archiveDirectory := filepath.Join(dataDirectory, "archives")
	requireNoError(t, os.MkdirAll(archiveDirectory, 0o777))
	checkout := t.TempDir()
	store.TestGit(checkout, []string{"init", "-q"})
	store.TestGit(checkout, []string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-q", "--allow-empty", "-m", "initial"})

	config := sshDockerRegistrationConfig(t)
	docker, ok := config.Targets["docker"].(core.TargetTemplateSshDocker)
	if !ok {
		t.Fatalf("the docker target is %T", config.Targets["docker"])
	}
	config.Targets["nitro"] = core.TargetTemplateSshNitro{SSH: docker.SSH, ContainerTemplate: docker.ContainerTemplate}
	config.Bundles["project"] = store.LocalBundle(checkout)
	// The executor refuses every command, so a request that passes the mount
	// check stops at the next step that reaches the destination.
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{}, fmt.Errorf("no destination in this test: %s", command.Purpose)
	}}
	const mountRefusal = "contains a control character, ',' or ':'"

	next := 0
	for _, entry := range []string{"move", "resume"} {
		for _, tc := range []struct {
			name, target, source string
			request              string // omitted, kept or added
			refused              bool
		}{
			{"nitro omitted comma", "nitro", "/srv/a,b", "omitted", false},
			{"nitro kept comma", "nitro", "/srv/a,b", "kept", false},
			{"nitro omitted colon", "nitro", "/srv/a:b", "omitted", false},
			{"nitro kept colon", "nitro", "/srv/a:b", "kept", false},
			{"container omitted comma", "docker", "/srv/a,b", "omitted", true},
			{"container kept colon", "docker", "/srv/a:b", "kept", true},
			// Beside a clean saved directory, and beside a legacy one: the
			// refusal names the added directory, not the saved one.
			{"nitro added comma", "nitro", "/srv/a", "added,", true},
			{"nitro added colon beside a legacy one", "nitro", "/srv/a,b", "added:", true},
		} {
			t.Run(entry+" "+tc.name, func(t *testing.T) {
				next++
				sessionID := fmt.Sprintf("%032x", next)
				saved := []core.AdditionalMount{{Source: tc.source, Destination: "/mnt/a", Access: core.MountAccessRo}}
				requested := map[string]*[]core.AdditionalMount{"omitted": nil, "kept": &saved}[tc.request]
				offender := tc.source
				if strings.HasPrefix(tc.request, "added") {
					offender = "/srv/new" + strings.TrimPrefix(tc.request, "added") + "x"
					mounts := append(slices.Clone(saved), core.AdditionalMount{Source: offender, Destination: "/mnt/new", Access: core.MountAccessRo})
					requested = &mounts
				}
				session := store.CheckpointTestSession(sessionID)
				session.AdditionalMounts = saved
				var err error
				switch entry {
				case "move":
					session.State = core.SessionStateRunning
					requireNoError(t, store.SaveSession(&session))
					controller := preflightController(config, session)
					catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
					profile, target := "codex", tc.target
					selection := core.MoveSelection{
						SessionID:               sessionID,
						ProfileID:               &profile,
						TargetTemplateID:        &target,
						ClearResourceAllocation: true,
						AdditionalMounts:        requested,
						SkipKeepPaths:           []string{},
					}
					_, err = controller.PrepareMoveSessionControlled(context.Background(), catalog, selection, executor, nil)
				case "resume":
					metadata := WriteNetworkCheckpointArchive(archiveDirectory, sessionID, 7)
					archive, archiveErr := checkpoint.VerifyArchiveStreaming(metadata.ArchivePath)
					requireNoError(t, archiveErr)
					projection, projectionErr := transcript.MaterializedSessionFromCanonical(sessionID, &archive.CanonicalSession)
					requireNoError(t, projectionErr)
					session.State = core.SessionStateStopped
					session.Checkpoint = &metadata
					requireNoError(t, store.SaveSession(&session))
					requireNoError(t, store.SaveMaterializedSession(&projection))
					controller := preflightController(config, session)
					err = store.WorkerTestScopeAsync(context.Background(), sessionID, func(ctx context.Context) error {
						_, err := controller.ResumeSessionControlled(ctx, sessionID, "codex", tc.target, store.SessionResumeOptions{AdditionalMounts: requested}, executor)
						return err
					})
					if retained := controller.State.Sessions.GetShared(sessionID); retained == nil || !reflect.DeepEqual(retained.AdditionalMounts, saved) {
						t.Fatalf("the resume left %v saved", retained)
					}
				}
				text := ""
				if err != nil {
					text = alternateErrorText(err)
				}
				if got := strings.Contains(text, mountRefusal); got != tc.refused {
					t.Fatalf("refused by the mount check = %t, want %t: %q", got, tc.refused, text)
				}
				if tc.refused && !strings.Contains(text, strconv.Quote(offender)) {
					t.Fatalf("the refusal does not name %s: %q", offender, text)
				}
			})
		}
	}
}

// A Container Settings save on Nitro keeps a saved directory the launch checks
// refuse, so a size-only change or a removal is accepted, while a directory the
// save adds still gets the launch checks. A target that attaches the saved
// directory still refuses it (#3081).
func TestContainerSettingsKeepLegacyDirectoryOnlyOnNitro(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_CONTAINER_SETTINGS_NITRO_CHILD") {
		return
	}
	installIsolatedWriter(t)
	config := sshDockerRegistrationConfig(t)
	docker := config.Targets["docker"].(core.TargetTemplateSshDocker)
	config.Targets["nitro"] = core.TargetTemplateSshNitro{SSH: docker.SSH, ContainerTemplate: docker.ContainerTemplate}
	saved := []core.AdditionalMount{{Source: "/srv/a,b", Destination: "/mnt/a", Access: core.MountAccessRo}}
	size := core.SessionResourceAllocationContainer{Cpus: 6, MemoryBytes: 12 << 30}
	for _, target := range []string{"docker", "nitro"} {
		session := store.CheckpointTestSession(target)
		session.TargetTemplateID = target
		session.AdditionalMounts = saved
		requireNoError(t, store.SaveSession(&session))
		c := preflightController(config, session)
		save := func(mounts []core.AdditionalMount) error {
			return c.UpdateSessionContainerSettings(session.ID, size, mounts, nil, core.ProcessExecutor{})
		}
		if target == "docker" {
			requireErrorContains(t, save(saved), "/srv/a,b")
			continue
		}
		requireNoError(t, save(saved))
		check := func(want []core.AdditionalMount) {
			t.Helper()
			state, err := store.LoadState()
			requireNoError(t, err)
			got := state.Sessions.Index(session.ID)
			if got.ResourceAllocation != size || !slices.Equal(got.AdditionalMounts, want) {
				t.Fatalf("stored size %#v, directories %v", got.ResourceAllocation, got.AdditionalMounts)
			}
		}
		check(saved)
		requireErrorContains(t, save(append(slices.Clone(saved), core.AdditionalMount{Source: "/srv/new,x", Destination: "/mnt/new", Access: core.MountAccessRo})), "/srv/new,x")
		requireNoError(t, save(nil))
		check(nil)
	}
}
