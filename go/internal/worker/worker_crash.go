package worker

import (
	"log/slog"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

// PrepareCrashOutput runs only while this process owns the worker root. A
// process that inherited an attempt ID from a login re-exec appends to that
// attempt's file; any other start, even one launched with its login
// environment ready, begins a new attempt.
func (o *WorkerRootOwner) PrepareCrashOutput(capture, consent string) {
	if err := o.prepareCrashOutput(capture, consent); err != nil {
		slog.Warn("could not prepare worker crash output", "error", err)
	}
}

// ConsumeWorkerTelemetry removes worker-only directives before any harness or
// subprocess environment is constructed.
func ConsumeWorkerTelemetry(config *core.WorkerLaunchConfig) (string, string) {
	capture, _ := core.LookupEnvironment(config.TargetEnvironment, core.WorkerTelemetryCapture)
	consent, _ := core.LookupEnvironment(config.TargetEnvironment, core.WorkerTelemetryConsent)
	for _, environment := range []map[string]string{config.TargetEnvironment, config.Environment} {
		removeEnvKey(environment, core.WorkerTelemetryCapture)
		removeEnvKey(environment, core.WorkerTelemetryConsent)
	}
	return capture, consent
}

func (o *WorkerRootOwner) prepareCrashOutput(capture, consent string) error {
	for _, name := range []string{core.WorkerTelemetryCapture, core.WorkerTelemetryConsent} {
		if err := os.Unsetenv(name); err != nil {
			return err
		}
	}
	switch capture {
	case telemetry.CaptureOff, telemetry.CaptureLocal, telemetry.CaptureUpload:
	default:
		capture = telemetry.CaptureOff
	}
	if !telemetry.ValidConsent(consent) {
		consent = ""
	}
	attempt := os.Getenv("MJ_WORKER_ATTEMPT")
	if err := os.Unsetenv("MJ_WORKER_ATTEMPT"); err != nil {
		return err
	}
	reexec := attempt != ""
	if !reexec {
		var err error
		attempt, err = core.NewSessionID()
		if err != nil {
			return err
		}
	}
	o.attempt = attempt
	header := telemetry.NewCrashHeader("worker", attempt)
	header.Capture, header.Consent = capture, consent
	return telemetry.OpenCrashFile(filepath.Join(o.root, "worker-crash-"+attempt+".txt"), header, reexec)
}
