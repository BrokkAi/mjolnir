package daemon

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"net/netip"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// startPprofListener serves the Go pprof handlers when MJ_DAEMON_PPROF_ADDR
// names a loopback address, for example 127.0.0.1:6061. It is a diagnostic
// switch and stays off otherwise. The handlers live on their own mux, apart
// from the daemon's API. The returned function stops the listener and is safe
// to call when nothing was started.
func startPprofListener(ctx context.Context) func() {
	address, set := core.EnvOverride("DAEMON_PPROF_ADDR")
	if !set || address == "" {
		return func() {}
	}
	parsed, err := netip.ParseAddrPort(address)
	if err != nil {
		slog.Error("MJ_DAEMON_PPROF_ADDR must be a loopback IP address and port such as 127.0.0.1:6061; pprof is off",
			"address", address, "error", err)
		return func() {}
	}
	if !parsed.Addr().IsLoopback() {
		slog.Error("MJ_DAEMON_PPROF_ADDR must be a loopback address; pprof is off", "address", address)
		return func() {}
	}
	listener, err := net.Listen("tcp", parsed.String())
	if err != nil {
		slog.Warn("could not listen for pprof; the daemon continues without it", "address", address, "error", err)
		return func() {}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	// No write timeout: a CPU profile or trace holds the response open for its duration.
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	slog.Info("pprof listening", "address", listener.Addr().String())
	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			slog.Warn("pprof server stopped", "error", err)
		}
	}()
	stop := func() { _ = server.Close() }
	go func() {
		<-ctx.Done()
		stop()
	}()
	return stop
}
