// Port of mj-daemon/src/daemon/browser.rs.

// Browser-only facts captured alongside the terminal projection.

package daemon

import (
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

type conversationPreview struct {
	key             conversationProjectionKey
	lastMessageAtMs *int64
	lines           []string
}

// Rust: `ConversationPreview::of`.
func conversationPreviewOf(key conversationProjectionKey, transcriptArg *client.WebBrowserTranscript) conversationPreview {
	panic("unported: mj-daemon/src/daemon/browser.rs ConversationPreview::of")
}

type resolvedProjectSource struct {
	key    projectSourceKey
	source core.ProjectSourceIdentity
}

// Rust derives: Clone, Default
type browserInputs struct {
	conversations     core.SnapshotMap[string, conversationPreview]
	launchFailures    core.SharedSnapshot[[]server.ViewerLaunchFailure]
	actionErrors      core.SnapshotMap[string, string]
	projectSources    core.SnapshotMap[string, resolvedProjectSource]
	retiredSessionIDs core.SharedSnapshot[map[string]struct{}]
	notices           core.SharedSnapshot[[]client.RuntimeNotice]
}

// Preserve the last web action error until a later successful action for
// the same session. Retain launch notices even if provisioning rolled
// back its provisional record.
func (b *browserInputs) recordAction(id *string, errorArg *string, launchFailure *server.ViewerLaunchFailure) bool {
	panic("unported: mj-daemon/src/daemon/browser.rs BrowserInputs::record_action")
}

func (b *browserInputs) sameAs(other *browserInputs) bool {
	panic("unported: mj-daemon/src/daemon/browser.rs BrowserInputs::same_as")
}

type browserState struct {
	inputs      browserInputs
	transcripts *sessionruntime.WatchSender[core.SnapshotMap[string, client.WebBrowserTranscript]]
}

// Rust: `Default::default` for `BrowserState`.
func defaultBrowserState() browserState {
	panic("unported: mj-daemon/src/daemon/browser.rs BrowserState::default")
}

func (b *browserState) capture(owner *runtimeStateOwner, before *client.RuntimeProjection, records *core.SnapshotMap[string, core.SessionRecord]) browserInputs {
	panic("unported: mj-daemon/src/daemon/browser.rs BrowserState::capture")
}

func (r *RuntimeState) browserConversations() *sessionruntime.WatchReceiver[core.SnapshotMap[string, client.WebBrowserTranscript]] {
	panic("unported: mj-daemon/src/daemon/browser.rs RuntimeState::browser_conversations")
}

func (r *RuntimeState) installBrowserConversation(id string, key conversationProjectionKey, transcriptArg client.WebBrowserTranscript) {
	panic("unported: mj-daemon/src/daemon/browser.rs RuntimeState::install_browser_conversation")
}

func (r *RuntimeState) installBrowserProjectSource(id string, resolved resolvedProjectSource) {
	panic("unported: mj-daemon/src/daemon/browser.rs RuntimeState::install_browser_project_source")
}

func (r *RuntimeState) recordBrowserAction(id *string, errorArg *string, launchFailure *server.ViewerLaunchFailure) {
	panic("unported: mj-daemon/src/daemon/browser.rs RuntimeState::record_browser_action")
}
