// Shared fixtures for the tests of mj-cli/src/dashboard/tests.rs that belong
// to the cli-rest unit. The names carry a "rest" prefix so they cannot clash
// with the helpers of the other dashboard test files in this package.

package cli

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// skipWhileUnported runs setup and skips the test when it reaches a body
// that another unit has not ported yet (a `panic("unported: ...")`), naming
// that dependency. The test runs as soon as the dependency lands. Any other
// panic is a failure.
func skipWhileUnported(t *testing.T, dependency string, setup func()) {
	t.Helper()
	defer func() {
		if recovered := recover(); recovered != nil {
			if message, ok := recovered.(string); ok && strings.HasPrefix(message, "unported: ") {
				t.Skipf("needs %s (not yet ported): %s", dependency, message)
			}
			panic(recovered)
		}
	}()
	setup()
}

// restLiveSession is tests.rs's live_session: a running Codex session of
// the default workspace.
func restLiveSession(id, createdAt string) core.SessionRecord {
	return core.SessionRecord{
		Oracle:           true,
		WorkspaceID:      core.DefaultWorkspaceID,
		ID:               id,
		Title:            id,
		HarnessKind:      core.HarnessKindCodex,
		LastProfile:      "codex-1",
		BundleID:         "hel",
		TargetTemplateID: "podman",
		AdditionalMounts: []core.AdditionalMount{},
		State:            core.SessionStateRunning,
		CreatedAt:        createdAt,
		UpdatedAt:        createdAt,
	}
}
