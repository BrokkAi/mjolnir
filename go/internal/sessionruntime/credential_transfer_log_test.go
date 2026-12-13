package sessionruntime

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestCredentialTransferLogTransitions(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)
	old := core.CredentialSnapshot{Present: true, Fingerprint: "old"}
	for _, tc := range []struct {
		snapshot core.CredentialSnapshot
		level    string
	}{
		{old, "DEBUG"},
		{core.CredentialSnapshot{Present: true, Fingerprint: "new"}, "INFO"},
	} {
		logs.Reset()
		logCredentialTransfer("pushed", &core.CredentialSyncTarget{}, &old, &tc.snapshot)
		if !strings.Contains(logs.String(), "level="+tc.level) {
			t.Fatalf("got %s", logs.String())
		}
	}
}
