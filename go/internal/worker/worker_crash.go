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
func (o *WorkerRootOwner) PrepareCrashOutput() {
	if err := o.prepareCrashOutput(); err != nil {
		slog.Warn("could not prepare worker crash output", "error", err)
	}
}

func (o *WorkerRootOwner) prepareCrashOutput() error {
	capture := os.Getenv("MJ_TELEMETRY_CAPTURE")
	consent := os.Getenv("MJ_TELEMETRY_CONSENT")
	for _, name := range []string{"MJ_TELEMETRY_CAPTURE", "MJ_TELEMETRY_CONSENT"} {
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
