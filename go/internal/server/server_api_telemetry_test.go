package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

func TestTelemetryStatusRouteReportsTheDaemonsTelemetryState(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("MJ_DATA_DIR", dataDir)
	oldDecision := telemetry.StartDecision()
	t.Cleanup(func() { telemetry.SetStartDecision(oldDecision) })
	telemetry.SetStartDecision(telemetry.Decision{
		Collect:     true,
		Upload:      false,
		Reason:      "no development DSN",
		ReasonCode:  telemetry.ReasonNoDevelopmentDSN,
		Destination: telemetry.DestinationLocal,
	})
	consent := strings.Repeat("a", 32)
	eventDir := filepath.Join(telemetry.SpoolPath(dataDir), telemetry.DestinationPending, consent)
	if err := os.MkdirAll(eventDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(eventDir, strings.Repeat("b", 32)+".json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	server := apiOptionsWithClientState(t, &FakeBackend{profileBackend: true}, nil, absentPreferencesPath(t), nil)
	app := serve(server.options)
	response := getWith(app, "/api/v1/telemetry/status", apiBearer)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	var status telemetry.Status
	if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if !status.Collect || status.Upload || status.Reason != telemetry.ReasonNoDevelopmentDSN ||
		status.SpoolPath != telemetry.SpoolPath(dataDir) || status.PendingEvents == nil ||
		*status.PendingEvents != 1 || status.PendingError != "" {
		t.Fatalf("telemetry status = %+v", status)
	}
	if response := getWith(app, "/api/v1/telemetry/status", nil); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", response.Code)
	}
}
