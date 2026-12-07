// Test-only items of mj-sessionwiki/src/sessionwiki.rs (#[cfg(test)] in
// Rust since 9f4783d38, when searches moved to the FTS5 matcher). The
// module's tests are not ported yet.

package sessionwiki

import (
	"fmt"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// conversationRoles is Rust's CONVERSATION_ROLES.
var conversationRoles = []brokksessionwiki.Role{brokksessionwiki.RoleUser, brokksessionwiki.RoleAssistant}

// hitTranscript is the matching passages of one loaded session, converted to
// the daemon response shape. Pure, so the conversion can be tested without an
// index.
//
// Tool output never anchors a passage: it is machine chatter the reader did
// not write, a hit buried in it would open the preview on a wall of command
// output, and the preview collapses tool runs anyway. Tool messages still
// appear as context around a real match.
func hitTranscript(session *brokksessionwiki.Session, query string, contextMessages int, perMessageChars int) client.WikiHitTranscript {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs hit_transcript")
}

func roleName(role brokksessionwiki.Role) string {
	switch role {
	case brokksessionwiki.RoleUser:
		return "user"
	case brokksessionwiki.RoleAssistant:
		return "assistant"
	case brokksessionwiki.RoleTool:
		return "tool"
	}
	panic(fmt.Sprintf("unknown role %q", string(role)))
}

// archiveSpaceOverState sizes archives using a State view so borrowed
// owners remain visible (Rust's test-only archive_space_over_state).
func archiveSpaceOverState(sessionsRoot string, state *core.StateState, now time.Time, olderThanDays *uint32) (core.ArchiveSpacePreview, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs archive_space_over_state")
}
