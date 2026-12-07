// Port of mj-daemon/src/server_runtime.rs.

// The phone-oriented remote-control server: its HTTP surface, the controller
// actions phones request, and the concurrency limits that keep them safe.

package daemon

import (
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func promptSubmissionError(errorArg error) error {
	panic("unported: mj-daemon/src/server_runtime.rs prompt_submission_error")
}

type ServerArgs struct {
	bind            string
	tailscaleDetect bool
	tlsCert         *string
	tlsKey          *string
}

// Rust: `From::from` for `ServerArgs`.
func ServerArgsFromPhoneConfig(config *core.PhoneConfig) ServerArgs {
	panic("unported: mj-daemon/src/server_runtime.rs ServerArgs::from")
}

const tailscaleCommandTimeout time.Duration = 120 * time.Second

const tailscaleRenewInterval time.Duration = 24 * 60 * 60 * time.Second
