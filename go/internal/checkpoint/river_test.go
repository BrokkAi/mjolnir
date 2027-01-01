package checkpoint

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestRiverResumeKeepsTheThreadIDWithoutCopyingItsDatabase(t *testing.T) {
	archive := core.ArchiveManifest{Session: core.SessionManifest{HarnessKind: core.HarnessKindRiver}}
	if ArchiveHoldsNativeConversation(&archive) {
		t.Fatal("no thread started")
	}
	archive.Session.NativeSessionID = "6322ccc0-dbda-4153-ad17-4155602d45cc"
	if !ArchiveHoldsNativeConversation(&archive) {
		t.Fatal("resume would create a second RP thread")
	}
	archive.Session.HarnessKind = core.HarnessKindCodex
	if ArchiveHoldsNativeConversation(&archive) {
		t.Fatal("a file-backed harness must still have a rollout")
	}
}
