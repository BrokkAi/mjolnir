package store

import (
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestMoveDecodeLogLevels(t *testing.T) {
	var kind core.HarnessKind
	err := json.Unmarshal([]byte(`"removed-harness"`), &kind)
	if err == nil || moveDecodeLogLevel(err) != slog.LevelDebug {
		t.Fatalf("unknown harness: %v", err)
	}
	if moveDecodeLogLevel(errors.New("malformed")) != slog.LevelWarn {
		t.Fatal("malformed data must warn")
	}
}
