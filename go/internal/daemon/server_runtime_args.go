// Port of mj-daemon/src/server_runtime/args.rs.

package daemon

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Rust: `ResolvedServerArgs`. `bind` is a `SocketAddr` there, so it is a
// netip.AddrPort here, the type `server.ServerOptions.Bind` takes; the
// declaration held a string.
type resolvedServerArgs struct {
	bind      netip.AddrPort
	viewerURL string
	tlsFiles  *struct {
		V0 string
		V1 string
	}
	tailscale      *targets.TailscaleTLS
	fallbackReason *string
}

func resolveServerArgs(ctx context.Context, args ServerArgs, termination context.Context) (resolvedServerArgs, error) {
	configuredBind, err := netip.ParseAddrPort(args.bind)
	if err != nil {
		// Rust's `SocketAddr::from_str` error text.
		return resolvedServerArgs{}, fmt.Errorf("parse web viewer bind address: %w", errors.New("invalid socket address syntax"))
	}
	switch {
	case args.tlsCert != nil && args.tlsKey != nil:
		scheme := "https"
		return resolvedServerArgs{
			bind:      configuredBind,
			viewerURL: fmt.Sprintf("%s://%s", scheme, configuredBind),
			tlsFiles: &struct {
				V0 string
				V1 string
			}{*args.tlsCert, *args.tlsKey},
		}, nil
	case args.tlsCert == nil && args.tlsKey == nil:
	default:
		return resolvedServerArgs{}, errors.New("web viewer TLS requires both a certificate and private key")
	}

	if !args.tailscaleDetect {
		reason := "automatic Tailscale detection is disabled"
		return loopbackServerArgs(configuredBind, &reason), nil
	}

	tlsRoot := core.CurrentDataLayout().ViewerDir()
	prepared, err := runTailscaleBlocking(ctx, termination, func(executor *core.CancellableProcessExecutor) (*targets.TailscaleTLS, error) {
		return targets.PrepareTailscaleTLS(tlsRoot, executor)
	})
	switch {
	case err == nil:
		bind := tailscaleBind(configuredBind)
		viewerURL := fmt.Sprintf("https://%s:%d", prepared.CertDomain(), configuredBind.Port())
		return resolvedServerArgs{
			bind:      bind,
			viewerURL: viewerURL,
			tlsFiles: &struct {
				V0 string
				V1 string
			}{prepared.CertPath(), prepared.KeyPath()},
			tailscale: prepared,
		}, nil
	case termination.Err() != nil:
		return resolvedServerArgs{}, err
	default:
		reason := errorChainText(err)
		slog.Debug("Tailscale HTTPS unavailable for web viewer", "error", reason)
		return loopbackServerArgs(configuredBind, &reason), nil
	}
}

func tailscaleBind(configuredBind netip.AddrPort) netip.AddrPort {
	return netip.AddrPortFrom(netip.IPv4Unspecified(), configuredBind.Port())
}

func loopbackServerArgs(bind netip.AddrPort, fallbackReason *string) resolvedServerArgs {
	return resolvedServerArgs{
		bind:           bind,
		viewerURL:      fmt.Sprintf("http://%s", bind),
		fallbackReason: fallbackReason,
	}
}

// runTailscaleBlocking runs a Tailscale operation on a blocking task whose
// executor stops when `termination` ends. ctx stands for the Rust future being
// dropped: the executor stops for it too, so an abandoned call does not leave
// a subprocess running until its deadline (Rust lets the blocking task finish).
func runTailscaleBlocking[T any](ctx context.Context, termination context.Context, operation func(*core.CancellableProcessExecutor) (T, error)) (T, error) {
	var zero T
	cancelled := new(atomic.Bool)
	task := core.SpawnBlockingIn(ctx, func() sessionruntime.Result[T] {
		executor := core.NewCancellableProcessExecutor(cancelled).WithDeadline(tailscaleCommandTimeout)
		value, err := operation(&executor)
		return sessionruntime.Result[T]{Value: value, Err: err}
	})
	select {
	case <-task.Done():
		result, err := task.Join(context.Background())
		if err != nil {
			return zero, fmt.Errorf("Tailscale background task panicked: %w", err)
		}
		return result.Value, result.Err
	case <-termination.Done():
		cancelled.Store(true)
		// The task must have exited before the cancellation is reported:
		// its subprocess is gone then.
		<-task.Done()
		return zero, errors.New("Tailscale operation cancelled during web viewer shutdown")
	case <-ctx.Done():
		cancelled.Store(true)
		<-task.Done()
		return zero, ctx.Err()
	}
}

// reloadableTLS is the certificate pair the web viewer serves, which a renewal
// replaces without restarting the listener (Rust: axum-server's
// `RustlsConfig`, whose `reload_from_pem_file` swaps the pair in place).
type reloadableTLS struct {
	certificate atomic.Pointer[tls.Certificate]
}

// loadReloadableTLS reads the first certificate pair (`RustlsConfig::from_pem_file`).
func loadReloadableTLS(certPath string, keyPath string) (*reloadableTLS, error) {
	reloadable := new(reloadableTLS)
	if err := reloadable.reloadFromPEMFile(certPath, keyPath); err != nil {
		return nil, err
	}
	return reloadable, nil
}

// reloadFromPEMFile makes new connections use the pair on disk now. The old
// pair stays in force when the files cannot be read.
func (r *reloadableTLS) reloadFromPEMFile(certPath string, keyPath string) error {
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return err
	}
	r.certificate.Store(&pair)
	return nil
}

// config is the TLS configuration for `server.ServerOptions.SetTLSConfig`. It
// serves whichever pair was loaded last.
func (r *reloadableTLS) config() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return r.certificate.Load(), nil
		},
	}
}

// spawnTailscaleCertRenewer renews the Tailscale certificate every
// `tailscaleRenewInterval` until `termination` ends. The declaration took a
// `*tls.Config`, which cannot be reloaded in place: it takes the
// `reloadableTLS` that `config` was built from.
func spawnTailscaleCertRenewer(tailscale targets.TailscaleTLS, rustls *reloadableTLS, termination context.Context) *core.JoinHandle[struct{}] {
	return core.Spawn(func() struct{} {
		interval := time.NewTicker(tailscaleRenewInterval)
		defer interval.Stop()
		for {
			select {
			case <-termination.Done():
				return struct{}{}
			case <-interval.C:
			}
			renewing := tailscale
			_, err := runTailscaleBlocking(termination, termination, func(executor *core.CancellableProcessExecutor) (struct{}, error) {
				return struct{}{}, renewing.Renew(executor)
			})
			if err != nil {
				if termination.Err() == nil {
					slog.Warn("Tailscale certificate renewal failed", "error", errorChainText(err))
				}
				continue
			}
			if err := rustls.reloadFromPEMFile(tailscale.CertPath(), tailscale.KeyPath()); err != nil {
				slog.Warn("could not activate renewed Tailscale certificate", "error", err)
			}
		}
	})
}
