//go:build !windows

package daemon

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestStoppedPatchExportRefusesADisappearingBase(t *testing.T) {
	dir := t.TempDir()
	origin := controller.CommittedRepository(t)
	checkout := filepath.Join(dir, "checkout")
	store.TestGit(dir, []string{"clone", origin, checkout})
	base := store.TestGit(origin, []string{"rev-parse", "HEAD"})
	captured, err := checkpoint.CaptureSessionSnapshot(checkpoint.SystemGit{}, []checkpoint.RepositoryInput{{
		ID: "project", Checkout: checkout, Ownership: checkpoint.CheckoutOwnershipManaged(), OriginOverride: &origin, PackPath: filepath.Join(dir, "origin.pack"), Exclusions: checkpoint.ExclusionSource{Kind: checkpoint.ExclusionSourceOrigin},
	}}, checkpoint.SessionCaptureConsent{Repositories: map[string]checkpoint.CaptureConsent{"project": {}}})
	if err != nil {
		t.Fatal(err)
	}
	snap := captured.Repositories["project"]
	repo := checkpoint.RepositorySnapshot{Metadata: core.RepositoryMetadata{ID: "project", RelativeDestination: "project", Origin: origin, BaseCommit: base, HeadCommit: base, OriginDelta: &snap.Metadata}, OriginDeltaPack: snap.Pack}
	record := store.CheckpointTestSession("stopped-1")
	record.State = core.SessionStateStopped
	archive := controller.WriteCheckpointArchiveInput(dir, record.ID, controller.CheckpointArchiveInput(record.ID, 0, []checkpoint.RepositorySnapshot{repo}, nil))
	record.Checkpoint = &archive

	// Only the diff's final resolution fails. Restore and the availability check use real Git.
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", git)
	const shim = `#!/bin/sh
case "$*" in
  *"rev-parse --verify --end-of-options "*"^{commit}") exit 128 ;;
esac
exec "$REAL_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(shim), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := netip.MustParseAddrPort(listener.Addr().String())
	options := viewerTestOptions(t, address)
	options.SetSubagentBackend(&ApiBackend{exports: stoppedExports{record: record}})
	options.SetLoopbackToken("direct")
	options.SetAPIToken("public")
	done := make(chan error, 1)
	go func() { done <- server.RunServerOnListener(context.Background(), options, listener) }()
	defer func() {
		options.ShutdownCancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	for _, token := range []string{"direct", "public"} {
		for lang, advice := range map[string]string{"en": "choose one with", "fr": "Choisissez-en une avec"} {
			t.Run(token+"/"+lang, func(t *testing.T) {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+address.String()+"/api/v1/sessions/"+record.ID+"/export", strings.NewReader(`{"kind":"patch"}`))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept-Language", lang)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				var body struct{ Error string }
				if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
					t.Fatal(resp.Status, err)
				}
				if resp.StatusCode != http.StatusConflict || !strings.Contains(body.Error, advice+" `mj diff --base <commit>`") || strings.Contains(body.Error, "mj-export-") || strings.Contains(body.Error, dir) || strings.Contains(body.Error, origin) {
					t.Errorf("%s: %s", resp.Status, body.Error)
				}
			})
		}
	}
}
