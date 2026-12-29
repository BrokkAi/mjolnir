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
	return crashEvent(sample, process, current, func(h CrashHeader) *os.File {
		if process != "daemon" || h.Executable != crashExecutable() {
			return nil
		}
		path, err := core.RunningExecutablePath()
		if err != nil {
			return nil
		}
		image, _ := os.Open(path)
		return image
	})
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
	invalid := func(field string) (Event, string, bool) {
		slog.Warn("invalid crash header", "field", field)
		return Event{}, "", false
	}
	i := bytes.IndexByte(sample, '\n')
	if i < 0 || !bytes.HasPrefix(sample, []byte("mj-crash ")) {
		return invalid("header")
	}
	var h CrashHeader
	if json.Unmarshal(sample[len("mj-crash "):i], &h) != nil {
		return invalid("header")
	}
	switch {
	case h.Schema != 1:
		return invalid("schema")
	case h.OS != "linux" && h.OS != "darwin" && h.OS != "windows":
		return invalid("os")
	case h.Arch != "amd64" && h.Arch != "arm64":
		return invalid("arch")
	case !versionPattern.MatchString(h.Version):
		return invalid("version")
	case !revisionPattern.MatchString(h.Revision):
		return invalid("revision")
	case h.Channel != "release" && h.Channel != "checkout" && h.Channel != "development":
		return invalid("channel")
	case h.Capture != CaptureOff && h.Capture != CaptureLocal && h.Capture != CaptureUpload:
		return invalid("capture")
	case !consentPattern.MatchString(h.Consent):
		return invalid("consent")
	}
	category, hasCrash := CrashCategory(sample)
	if !hasCrash || strings.HasPrefix(category, "signal/") || h.Capture == CaptureOff || current.Capture() == CaptureOff {
		return Event{}, "", false
	}
	destination = DestinationLocal
	if h.Capture == CaptureUpload && current.Capture() == CaptureUpload && h.Consent != "" && h.Consent == current.Consent {
		destination = DestinationPending
	}
	// Both readers take a prefix. At the limit even an apparent final
	// newline could be in the middle of a longer trace.
	var stack *Stacktrace
	if len(sample) < crashSampleSize {
		stack = crashFrames(h, process, sample[i+1:], open)
	}
	hash := sha256.Sum256([]byte("crash:" + h.Launch))
	return Event{
		EventID: fmt.Sprintf("%x", hash[:16]), Timestamp: time.Now().UTC().Format(time.RFC3339), Platform: "go", Level: "fatal", Release: "mjolnir@" + h.Version, Environment: h.Channel,
		Message: "crash " + process + " " + category, Fingerprint: []string{"crash", process, category},
		Tags:      EventTags{Schema: "1", Process: process, OS: h.OS, Arch: h.Arch, Revision: h.Revision},
		Exception: &EventException{Values: []ExceptionValue{{Type: category, Mechanism: Mechanism{Type: "go_crash"}, Stacktrace: stack}}},
	}, destination, true
}
