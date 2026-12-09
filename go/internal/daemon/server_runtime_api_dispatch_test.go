package daemon

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type reviewDispatchExports struct {
	*recordingExports
	session   string
	path      *string
	overrides []core.ReviewOverride
	commit    string
}

func (e *reviewDispatchExports) OverrideReview(_ context.Context, session string, path *string, overrides []core.ReviewOverride) (any, error) {
	e.session, e.path, e.overrides = session, path, overrides
	return "ok", nil
}

func (e *reviewDispatchExports) SetReviewBaseline(_ context.Context, session, commit string, path *string) (any, error) {
	e.session, e.commit, e.path = session, commit, path
	return "ok", nil
}

// Hard-won: 435b4ed9: one same-harness profile hid models offered by another profile.
func TestLegacyListProfilesIsRefused(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, _ := selectionBackend(t, sameModels)
	result := backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: "request-1", Action: core.SubagentToolActionListProfiles{}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if !result.IsError || !strings.Contains(result.Message, "no longer available") {
		t.Fatalf("result = %+v", result)
	}
}

func TestSubscribeDispatchForwardsSessionAndTarget(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, _ := selectionBackend(t, sameModels)
	target := "acme/repo#42"
	result := backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: "subscribe", CreatedAtMs: 1_700_000_000_123, Action: core.SubagentToolActionSubscribeGithub{Target: &target}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if result.IsError {
		t.Fatal(result.Message)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(result.Message), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"session": "parent-1", "target": target, "requested_at_ms": float64(1_700_000_000_123)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestOverrideReviewDispatchForwardsParentAndPairsToExport(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, base := selectionBackend(t, sameModels)
	exports := &reviewDispatchExports{recordingExports: base}
	backend.exports = exports
	path := "/workspace/linked"
	overrides := []core.ReviewOverride{{Finding: "F", Reason: "finding is unreasonable"}}
	result := backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: "override-review", Action: core.SubagentToolActionOverrideReview{Path: &path, Overrides: overrides}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if result.IsError {
		t.Fatal(result.Message)
	}
	if exports.session != "parent-1" || exports.path == nil || *exports.path != path || !reflect.DeepEqual(exports.overrides, overrides) {
		t.Fatalf("forwarded = %+v", exports)
	}
}

func TestSetReviewBaselineDispatchForwardsParentCommitAndPathToExport(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, base := selectionBackend(t, sameModels)
	exports := &reviewDispatchExports{recordingExports: base}
	backend.exports = exports
	path := "/workspace/linked"
	result := backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: "set-review-baseline", Action: core.SubagentToolActionSetReviewBaseline{Commit: "abc1234", Path: &path}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if result.IsError {
		t.Fatal(result.Message)
	}
	if exports.session != "parent-1" || exports.commit != "abc1234" || exports.path == nil || *exports.path != path {
		t.Fatalf("forwarded = %+v", exports)
	}
}
