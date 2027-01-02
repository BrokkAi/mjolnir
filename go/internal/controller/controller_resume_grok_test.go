package controller

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestGrokResumeRequiresHistoryUnlessUnused(t *testing.T) {
	t.Parallel()
	var archive verifiedResumeArchive
	archive.Manifest.Session = core.SessionManifest{HarnessKind: core.HarnessKindGrok, NativeSessionID: "id"}
	canonical := &core.CanonicalSessionSnapshot{Transcript: []core.CanonicalTranscriptItem{{Position: 1, Body: core.CanonicalTranscriptBodyUser{}}}}
	archive.CanonicalSession = canonical
	for _, name := range []string{"meta.json", "session.sqlite"} {
		archive.Manifest.Payloads = []core.PayloadDescriptor{{Role: core.PayloadRole{Kind: core.PayloadRoleNativeArtifact, RelativePath: "agent-host/sessions/id/" + name}}}
		if err := archive.validateNativeHistory(true); err == nil || !strings.Contains(err.Error(), "Grok native session history") {
			t.Fatalf("only %s: %v", name, err)
		}
		if _, err := archive.resolveNativeContinuity(true, true); err == nil || !strings.Contains(err.Error(), "Grok native session history") {
			t.Fatalf("mirror only %s: %v", name, err)
		}
		if err := archive.validateNativeHistory(false); err != nil {
			t.Fatal(err)
		}
		if continuity, err := archive.resolveNativeContinuity(false, true); err != nil || continuity {
			t.Fatalf("cross-profile mirror only %s: continuity=%v err=%v", name, continuity, err)
		}
	}
	archive.Manifest.Payloads = []core.PayloadDescriptor{
		{Role: core.PayloadRole{Kind: core.PayloadRoleNativeArtifact, RelativePath: "agent-host/sessions/id/meta.json"}},
		{Role: core.PayloadRole{Kind: core.PayloadRoleNativeArtifact, RelativePath: "agent-host/sessions/id/session.sqlite"}},
	}
	if continuity, err := archive.resolveNativeContinuity(true, true); err != nil || !continuity {
		t.Fatalf("complete mirror: continuity=%v err=%v", continuity, err)
	}
	archive.Manifest.Payloads = []core.PayloadDescriptor{
		{Role: core.PayloadRole{Kind: core.PayloadRoleNativeArtifact, RelativePath: "agent-host/sessions/id/meta.json"}},
	}
	canonical.Transcript = nil
	canonical.NativeUseEvidence = &core.NativeSessionUseEvidence{Version: 1, NativeSessionID: "id", Usage: core.NativeSessionUseUnused}
	if err := archive.validateNativeHistory(true); err != nil {
		t.Fatal(err)
	}
	if continuity, err := archive.resolveNativeContinuity(true, true); err != nil || continuity {
		t.Fatalf("unused mirror: continuity=%v err=%v", continuity, err)
	}
	if id, ok := archive.nativeSessionToLoad(true); ok || id != "" {
		t.Fatalf("loading unused session %q", id)
	}
	canonical.NativeUseEvidence.NativeSessionID = "other"
	if archive.validateNativeHistory(true) == nil {
		t.Fatal("trusted unused evidence for another session")
	}
}
