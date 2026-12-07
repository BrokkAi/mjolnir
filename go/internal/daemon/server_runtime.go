// Port of mj-daemon/src/server_runtime.rs.

// The phone-oriented remote-control server: its HTTP surface, the controller
// actions phones request, and the concurrency limits that keep them safe.

package daemon

import (
	"errors"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func promptSubmissionError(errorArg error) error {
	var refused client.Refused
	var code sessionruntime.SubmitRefusalCode
	if errors.As(errorArg, &refused) && errors.As(errorArg, &code) && code.Code == core.RelayErrorCodeInvalidState {
		message := lifecycleRootCause(errorArg)
		return &errorContext{message: message, cause: errorArg, value: core.RefusalPrecondition(message)}
	}
	return errorArg
}

type ServerArgs struct {
	bind            string
	tailscaleDetect bool
	tlsCert         *string
	tlsKey          *string
}

// Rust: `From::from` for `ServerArgs`.
func ServerArgsFromPhoneConfig(config *core.PhoneConfig) ServerArgs {
	return ServerArgs{
		bind:            config.Bind,
		tailscaleDetect: config.TailscaleDetect,
		tlsCert:         clonedPointer(config.TLSCert),
		tlsKey:          clonedPointer(config.TLSKey),
	}
}

const tailscaleCommandTimeout time.Duration = 120 * time.Second

const tailscaleRenewInterval time.Duration = 24 * 60 * 60 * time.Second
