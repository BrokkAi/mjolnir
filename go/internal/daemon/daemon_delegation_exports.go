// The daemon's runtime as the backend's `ExportRuntime`.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// delegationExports is the runtime as `ExportRuntime`, which Rust implements
// on `RuntimeState` itself (`Arc<RuntimeState>` as `Arc<dyn ExportRuntime>`).
// Go has one method per name, and the runtime has methods of its own named
// like some of the trait's, so the trait's methods are written once with the
// `...2` suffix (server_runtime_api.go) and answered here under the trait's
// names. Every other method of the trait is the runtime's own.
type delegationExports struct {
	*RuntimeState
}

func (e delegationExports) ResolveSuspendBlockers(ctx context.Context, sessionID string) (core.ResolveSuspendBlockersResponse, error) {
	return e.RuntimeState.ResolveSuspendBlockers2(ctx, sessionID)
}

func (e delegationExports) SuspendPreflight(ctx context.Context, sessionID string, dryRun bool, withoutCheckpoint bool, historyOnly bool) (core.SuspendPreflight, error) {
	return e.RuntimeState.SuspendPreflight2(ctx, sessionID, dryRun, withoutCheckpoint, historyOnly)
}

func (e delegationExports) PreviewContainerUpgrade(ctx context.Context, sessionID string) (core.ContainerUpgradePreview, error) {
	return e.RuntimeState.PreviewContainerUpgrade2(ctx, sessionID)
}

func (e delegationExports) ProjectCatalog(ctx context.Context, refresh bool, retry bool) (core.ProjectCatalogView, error) {
	return e.RuntimeState.ProjectCatalog2(ctx, refresh, retry)
}

func (e delegationExports) CloseSubagentRequest(ctx context.Context, sessionID string, parent string, request string) error {
	return e.RuntimeState.CloseSubagentRequest2(ctx, sessionID, parent, request)
}

func (e delegationExports) ParkSubagent(ctx context.Context, sessionID string, completedOrdinal uint64) (core.ParkOutcome, error) {
	return e.RuntimeState.ParkSubagent2(ctx, sessionID, completedOrdinal)
}

func (e delegationExports) UnparkSubagent(ctx context.Context, sessionID string) error {
	return e.RuntimeState.UnparkSubagent2(ctx, sessionID)
}

func (e delegationExports) CloseWorkspace(ctx context.Context, id string, admission *core.UpgradeWork) error {
	return e.RuntimeState.CloseWorkspace2(ctx, id, admission)
}

func (e delegationExports) RemoveProject(ctx context.Context, id string) error {
	return e.RuntimeState.RemoveProject2(ctx, id)
}

func (e delegationExports) WikiSearch(ctx context.Context, query string, limit int, userOnly bool, recent bool, tab client.WikiSearchTab, importable ...[]client.WikiNativeKey) (client.WikiSearchPage, error) {
	return e.RuntimeState.WikiSearch2(ctx, query, limit, userOnly, recent, tab, importable...)
}

func (e delegationExports) WikiBrief(ctx context.Context, wikiID string, maxChars int) (string, bool, error) {
	return e.RuntimeState.WikiBrief2(ctx, wikiID, maxChars)
}

func (e delegationExports) WikiHits(ctx context.Context, wikiID string, query string, contextMessages int, perMessageChars int, userOnly bool) (client.WikiHitTranscript, bool, error) {
	return e.RuntimeState.WikiHits2(ctx, wikiID, query, contextMessages, perMessageChars, userOnly)
}

func (e delegationExports) WikiSession(ctx context.Context, wikiID string) (client.WikiSessionInfo, bool, error) {
	return e.RuntimeState.WikiSession2(ctx, wikiID)
}
