package sessionruntime

import (
	"context"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestRetireFinishedKeysUnsupportedProtocol(t *testing.T) {
	client := &RelayClient{protocolVersion: core.RelayRetireFinishedKeysProtocol - 1}
	if err := client.RetireFinishedKeys(context.Background(), []core.FinishedKeyPin{{EventKey: "subagent-finished-test", PinID: "pin"}}); err != nil {
		t.Fatal(err)
	}
}
