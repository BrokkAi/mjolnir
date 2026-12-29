package telemetry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

var versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(\+[0-9a-f]{7,40})?$`)
var revisionPattern = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
var consentPattern = regexp.MustCompile(`^([0-9a-f]{32})?$`)

// CrashEvent converts a crash sample to the closed event schema.
func CrashEvent(sample []byte, process string, current Decision) (event Event, destination string, ok bool) {
	return crashEvent(sample, process, current, runningExecutableOpener(process))
}

func runningExecutableOpener(process string) func(CrashHeader) *os.File {
	return func(h CrashHeader) *os.File {
		if (process != "daemon" && !clientProcess(process)) || h.Version+"+"+h.Revision != core.BuildID() || h.Executable != crashExecutable() {
			return nil
		}
		path, err := core.RunningExecutablePath()
		if err != nil {
			return nil
		}
		image, _ := os.Open(path)
		return image
	}
}

// WorkerCrashEvent checks the attempt's binary against the daemon's pins.
// The relay carries only the existing sample, never a worker-supplied symbol table.
func WorkerCrashEvent(ctx context.Context, report core.RelayCrashReport, current Decision, open func(context.Context, string) *os.File) (Event, string, bool) {
	return crashEvent([]byte(report.Sample), "worker", current, func(h CrashHeader) *os.File {
		if h.Launch != report.Attempt {
			return nil
		}
		return open(ctx, h.Executable)
	})
}

func crashEvent(sample []byte, process string, current Decision, open func(CrashHeader) *os.File) (event Event, destination string, ok bool) {
	h, body, field := parseCrashHeader(sample)
	if field != "" {
		slog.Warn("invalid crash header", "field", field)
		return Event{}, "", false
	}
	category, hasCrash := CrashCategory(sample)
	destination = crashDestination(h.Capture, h.Consent, current)
	if !hasCrash || strings.HasPrefix(category, "signal/") || destination == "" {
		return Event{}, "", false
	}
	return newCrashEvent(h, process, category, crashFrames(h, process, body, len(sample) >= CrashSampleSize, open)), destination, true
}

func parseCrashHeader(sample []byte) (CrashHeader, []byte, string) {
	i := bytes.IndexByte(sample, '\n')
	if i < 0 || !bytes.HasPrefix(sample, []byte("mj-crash ")) {
		return CrashHeader{}, nil, "header"
	}
	var h CrashHeader
	if json.Unmarshal(sample[len("mj-crash "):i], &h) != nil {
		return CrashHeader{}, nil, "header"
	}
	return h, sample[i+1:], validHeaderFields(h)
}

func validHeaderFields(h CrashHeader) string {
	switch {
	case h.Schema != 1:
		return "schema"
	case h.OS != "linux" && h.OS != "darwin" && h.OS != "windows":
		return "os"
	case h.Arch != "amd64" && h.Arch != "arm64":
		return "arch"
	case !versionPattern.MatchString(h.Version):
		return "version"
	case !revisionPattern.MatchString(h.Revision):
		return "revision"
	case h.Channel != "release" && h.Channel != "checkout" && h.Channel != "development":
		return "channel"
	case h.Capture != CaptureOff && h.Capture != CaptureLocal && h.Capture != CaptureUpload:
		return "capture"
	case !consentPattern.MatchString(h.Consent):
		return "consent"
	}
	return ""
}

func crashDestination(capture, consent string, current Decision) string {
	if capture == CaptureOff || current.Capture() == CaptureOff {
		return ""
	}
	if capture == CaptureUpload && current.Capture() == CaptureUpload && consent != "" && consent == current.Consent {
		return DestinationPending
	}
	return DestinationLocal
}

func newCrashEvent(h CrashHeader, process, category string, stack *Stacktrace) Event {
	hash := sha256.Sum256([]byte("crash:" + h.Launch))
	return Event{
		EventID: fmt.Sprintf("%x", hash[:16]), Timestamp: time.Now().UTC().Format(time.RFC3339), Platform: "go", Level: "fatal", Release: "mjolnir@" + h.Version, Environment: h.Channel,
		Message: "crash " + process + " " + category, Fingerprint: []string{"crash", process, category},
		Tags:      EventTags{Schema: "1", Process: process, OS: h.OS, Arch: h.Arch, Revision: h.Revision},
		Exception: &EventException{Values: []ExceptionValue{{Type: category, Mechanism: Mechanism{Type: "go_crash"}, Stacktrace: stack}}},
	}
}
