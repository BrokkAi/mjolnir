// Port of the `#[cfg(test)]` module of mj-controller/src/controller/reviewer.rs.

package controller

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const reviewerTestSessionID = "0123456789abcdef0123456789abcdef"

func reviewerFixture(t *testing.T, directory string, locator core.TargetLocator) (Controller, string) {
	t.Helper()
	sessionID := reviewerTestSessionID
	session := store.CheckpointTestSession(sessionID)
	session.TargetTemplateID = "local"
	session.State = core.SessionStateRunning
	var template core.TargetTemplate = core.TargetTemplateLocalBare{}
	switch locator.(type) {
	case core.TargetLocatorLocalPodman:
		decoded, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"local-podman","image":"test"}`))
		requireNoError(t, err)
		template = decoded
	case core.TargetLocatorLocalDocker:
		decoded, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"local-docker","image":"test"}`))
		requireNoError(t, err)
		template = decoded
	case core.TargetLocatorSshPodman:
		decoded, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"ssh-podman","host":"builder.test","image":"test"}`))
		requireNoError(t, err)
		template = decoded
	default:
	}
	session.Target = locator
	config := core.DefaultConfig()
	config.Targets["local"] = template
	for _, entry := range []struct {
		id   string
		kind core.HarnessKind
	}{{"codex", core.HarnessKindCodex}, {"claude", core.HarnessKindClaude}} {
		home := filepath.Join(directory, entry.id)
		requireNoError(t, os.MkdirAll(home, 0o777))
		profile := core.NewHarnessProfile(entry.kind, home)
		profile.Enabled = true
		profile.Environment = core.EnvironmentFromMap(map[string]string{"EXTRA": "1"})
		profile.MjolnirGuardian = true
		config.Profiles[entry.id] = profile
	}
	controller := Controller{Config: config, State: core.NewStateState()}
	controller.State.Sessions.Insert(sessionID, session)
	return controller, sessionID
}

// The reviewer's profile environment is applied from the live profile at
// launch; a recorded copy would persist resolved secrets.
func TestAReviewerLaunchRecordHoldsNoEnvironmentValues(t *testing.T) {
	directory := t.TempDir()
	containerID, err := core.ResourceName(reviewerTestSessionID)
	requireNoError(t, err)
	podman := core.TargetLocatorLocalPodman{
		BorrowedFrom:     nil,
		ContainerID:      containerID,
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
	}
	controller, sessionID := reviewerFixture(t, directory, podman)
	config, err := controller.ReviewerLaunchConfig(sessionID, "claude", 0, nil)
	requireNoError(t, err)
	if len(config.Environment) != 0 {
		t.Fatalf("environment = %v, want none", config.Environment)
	}
	encoded, err := core.SerdeJSON(config)
	requireNoError(t, err)
	var members map[string]json.RawMessage
	requireNoError(t, json.Unmarshal(encoded, &members))
	if _, present := members["environment"]; present {
		t.Fatalf("the launch record %s holds an environment member", encoded)
	}
}
