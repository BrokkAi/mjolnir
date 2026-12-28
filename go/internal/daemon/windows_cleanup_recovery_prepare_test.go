package daemon

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestRecoveryDestroyPreparesWindowsHelperForDiscoveredOrphanBeforeAdmission(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	const sessionID = "0123456789abcdef0123456789abcdef"
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	commands := filepath.Join(dir, "commands")
	installed := filepath.Join(dir, "installed")
	ownership := `{"version":3,"workspace_id":"default","session_id":"` + sessionID + `","profile_id":"codex","bundle_id":"project","target_template_id":"winbox"}` + "\n\"absent\"\n"
	t.Setenv("MJ_TEST_COMMANDS", commands)
	t.Setenv("MJ_TEST_INSTALLED", installed)
	t.Setenv("MJ_TEST_SESSION", sessionID)
	t.Setenv("MJ_TEST_OWNERSHIP", ownership)
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$MJ_TEST_COMMANDS"
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *tar.exe*) cat >/dev/null; : > "$MJ_TEST_INSTALLED"; exit 0;;
 *--hel-run*)
    if [ ! -e "$MJ_TEST_INSTALLED" ]; then exit 1; fi
    case "$*" in
      *recovery-markers*) printf '.local\share\hel\workers\%s\ownership.json\n' "$MJ_TEST_SESSION"; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
      *ownership*) printf '%s' "$MJ_TEST_OWNERSHIP"; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
      *) printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
    esac;;
 *) exit 0;;
esac
`
	core.InstallFakeCommand(bin, "ssh", script)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	source := filepath.Join(dir, "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	config := core.DefaultConfig()
	config.Targets["winbox"] = core.TargetTemplateSshBare{
		SSH:             core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows},
		Permissions:     core.PermissionModeGuardian,
		WorkspacePrefix: `.local\share\hel\workspaces`,
	}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	request := client.DestroyRecoveryRequest{SessionID: sessionID, TargetID: "winbox", Confirmation: sessionID}
	invalid := request
	invalid.Confirmation = "wrong"
	if _, err := state.DestroyRecovery(t.Context(), invalid); err == nil || !strings.Contains(err.Error(), "--confirm must exactly match") {
		t.Fatalf("invalid confirmation: %v", err)
	}
	if _, err := os.Stat(commands); !os.IsNotExist(err) {
		t.Fatalf("invalid confirmation contacted the host: %v", err)
	}
	// A target with nothing to prepare must still not admit a withdrawn request.
	withdrawn, cancel := context.WithCancel(t.Context())
	cancel()
	unprepared := request
	unprepared.TargetID = "not-windows"
	if _, err := state.DestroyRecovery(withdrawn, unprepared); !errors.Is(err, context.Canceled) {
		t.Fatalf("withdrawn destroy: %v", err)
	}
	if _, err := state.DestroyRecovery(t.Context(), request); err == nil {
		t.Fatal("destroy accepted an orphan without an instance marker")
	}
	if labels := core.UpgradeGate().ActiveLabels(); len(labels) != 0 {
		t.Fatalf("destroy leaked admission: %v", labels)
	}
	data, err := os.ReadFile(commands)
	if err != nil {
		t.Fatal(err)
	}
	log := string(data)
	if !strings.Contains(log, "tar.exe") {
		t.Fatalf("preparation did not publish the helper: %s", log)
	}
	if strings.Count(log, "recovery-markers") < 2 || !strings.Contains(log, "ownership") {
		t.Fatalf("discovery did not rerun after publication: %s", log)
	}
	if !strings.Contains(log, "windows-store") {
		t.Fatalf("candidate host was not prepared: %s", log)
	}

	api := startTestDashboardHTTPAPI(t, state)
	defer api.Stop(t)
	l10n.Configure("fr")
	t.Cleanup(func() { l10n.Configure("") })
	for _, test := range []struct {
		confirmation string
		status       int
		want         string
	}{
		{"wrong", http.StatusBadRequest, "--confirm doit correspondre exactement"},
		{sessionID, http.StatusConflict, "ne porte aucune marque d'instance"},
	} {
		_, err := api.HTTP.DestroyRecovery(t.Context(), sessionID, "winbox", nil, test.confirmation, false)
		var failure *client.HttpApiError
		if !errors.As(err, &failure) || failure.Status != test.status || !strings.Contains(failure.Message, test.want) {
			t.Errorf("confirmation %q: %v", test.confirmation, err)
		}
	}
}
