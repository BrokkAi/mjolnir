// Part of the port of mj-worker-bin/src/main.rs: install_stderr_logging,
// the worker's tracing-subscriber setup.
//
// Rust logs through tracing with an fmt subscriber (no ANSI) behind an
// EnvFilter read from RUST_LOG, writing to core.StderrWriter. The handler
// and the filter language are in go/internal/logfmt; this file installs
// them for the worker.

package workerbin

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync/atomic"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/logfmt"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// stderrLoggingInstalled is whether installStderrLogging has set the
// process-wide logger, which tracing allows once.
var stderrLoggingInstalled atomic.Bool

// installStderrLogging installs the worker's slog default: tracing's fmt
// lines on core.StderrWriter, filtered by RUST_LOG, or by
// worker.DefaultWorkerLogFilter when RUST_LOG is unset, not Unicode or
// invalid; the last two are then logged as a warning, "ignored invalid
// RUST_LOG filter", with the error.
func installStderrLogging() error {
	writer := core.StderrWriter()
	handler, err := logfmt.NewTracingHandler(worker.DefaultWorkerLogFilter, writer)
	if err != nil {
		return fmt.Errorf("parse the default worker log filter: %w", err)
	}
	var filterError error
	if value, present := os.LookupEnv("RUST_LOG"); present {
		if !utf8.ValidString(value) {
			filterError = errors.New("environment variable was not valid unicode: " + core.RustOsStrDebug(value))
		} else if parsed, err := logfmt.NewTracingHandler(value, writer); err != nil {
			filterError = err
		} else {
			handler = parsed
		}
	}
	if !stderrLoggingInstalled.CompareAndSwap(false, true) {
		return errors.New("install Mjolnir stderr subscriber: a global default trace dispatcher has already been set")
	}
	slog.SetDefault(slog.New(telemetry.NewHandler(handler, telemetry.QueueWorkerLog, core.BuildIdentity{BuildID: core.BuildID()}, "worker")))
	if filterError != nil {
		slog.Warn("ignored invalid RUST_LOG filter", "error", filterError)
	}
	return nil
}
