//go:build windows

package worker

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func keepS3Response(_ context.Context, _ *RelayCell, envelope core.RelayRequestEnvelope, _ <-chan connectionFrame) (core.RelayResponseEnvelope, *connectionFrame) {
	return core.RelayResponseEnvelope{RequestID: envelope.RequestID, ProtocolVersion: envelope.ProtocolVersion, Body: core.RelayError(core.RelayErrorCodeInvalidState, "keep S3 is not supported by this worker", false, nil)}, nil
}
