// Port of mj-daemon/src/server_runtime/args.rs.

package daemon

import (
	"context"
	"crypto/tls"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

type resolvedServerArgs struct {
	bind      string
	viewerURL string
	tlsFiles  *struct {
		V0 string
		V1 string
	}
	tailscale      *targets.TailscaleTLS
	fallbackReason *string
}

func resolveServerArgs(ctx context.Context, args ServerArgs, termination context.Context) (resolvedServerArgs, error) {
	panic("unported: mj-daemon/src/server_runtime/args.rs resolve_server_args")
}

func tailscaleBind(configuredBind string) string {
	panic("unported: mj-daemon/src/server_runtime/args.rs tailscale_bind")
}

func loopbackServerArgs(bind string, fallbackReason *string) resolvedServerArgs {
	panic("unported: mj-daemon/src/server_runtime/args.rs loopback_server_args")
}

func runTailscaleBlocking[T any](ctx context.Context, termination context.Context, operation func(*core.CancellableProcessExecutor) (T, error)) (T, error) {
	panic("unported: mj-daemon/src/server_runtime/args.rs run_tailscale_blocking")
}

func spawnTailscaleCertRenewer(tailscale targets.TailscaleTLS, rustls *tls.Config, termination context.Context) *core.JoinHandle[struct{}] {
	panic("unported: mj-daemon/src/server_runtime/args.rs spawn_tailscale_cert_renewer")
}
