package telemetry

import "log/slog"

// Event is one telemetry event, schema version 1. Its fields are the whole
// schema: an event never carries a server name, user, IP address, module
// list, environment data, log message text or raw crash text. A log event has
// Contexts and no Exception; a crash event has Exception and no Contexts.
type Event struct {
	EventID     string          `json:"event_id"`
	Timestamp   string          `json:"timestamp"`
	Platform    string          `json:"platform"`
	Level       string          `json:"level"`
	Release     string          `json:"release"`
	Environment string          `json:"environment"`
	Message     string          `json:"message"`
	Fingerprint []string        `json:"fingerprint"`
	Tags        EventTags       `json:"tags"`
	Contexts    *EventContexts  `json:"contexts,omitempty"`
	Exception   *EventException `json:"exception,omitempty"`
}

// EventTags identify the build and process that produced an event.
type EventTags struct {
	Schema   string `json:"schema"`
	Process  string `json:"process"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Revision string `json:"revision"`
}

// EventContexts holds a log event's call site and its classified details.
type EventContexts struct {
	Mj LogContext `json:"mj"`
}

// LogContext is what a log event keeps of its record: the call site, the
// error classes from the fixed table, and the attributes whose keys and
// values are on the fixed lists.
type LogContext struct {
	File         string            `json:"file"`
	Line         int               `json:"line"`
	ErrorClasses []string          `json:"error_classes"`
	Fields       map[string]string `json:"fields"`
}

// EventException describes a crash and any verified frames, oldest first.
type EventException struct {
	Values []ExceptionValue `json:"values"`
}

type ExceptionValue struct {
	Type       string      `json:"type"`
	Mechanism  Mechanism   `json:"mechanism"`
	Stacktrace *Stacktrace `json:"stacktrace,omitempty"`
}

type Stacktrace struct {
	Frames []CrashFrame `json:"frames"`
}

type CrashFrame struct {
	Function string `json:"function"`
	Filename string `json:"filename"`
	Line     int    `json:"lineno"`
}

type Mechanism struct {
	Type    string `json:"type"`
	Handled bool   `json:"handled"`
}

// Capture levels, as a crash header and the decision name them.
const (
	CaptureOff    = "off"
	CaptureLocal  = "local"
	CaptureUpload = "upload"
)

// Spool directories an event can be written to.
const (
	DestinationLocal   = "local"
	DestinationPending = "pending"
)

// DestinationFor names the spool directory for a capture level, or "" when
// the level captures nothing.
func DestinationFor(capture string) string {
	switch capture {
	case CaptureLocal:
		return DestinationLocal
	case CaptureUpload:
		return DestinationPending
	default:
		return ""
	}
}

// Decision is what the daemon decided about telemetry at start. Collect
// writes events to the spool; Upload also lets them leave the machine.
// Destination is DestinationFor(Capture()). Consent is the upload consent
// generation, empty unless Upload. Reason says why, for the daemon's log;
// ReasonCode is the same reason as a stable code for clients.
type Decision struct {
	Collect, Upload bool
	// Unavailable means collection could not be decided or started; retain crashes.
	Unavailable bool
	Destination string
	Reason      string
	ReasonCode  Reason
	Consent     string
	// InstanceID identifies this daemon to its clients, which bind their
	// crash files to it: a digest of the store's stable instance ID.
	InstanceID string
}

// Capture is the capture level the decision allows.
func (d Decision) Capture() string {
	switch {
	case !d.Collect:
		return CaptureOff
	case d.Upload:
		return CaptureUpload
	default:
		return CaptureLocal
	}
}

// doNotReportKey marks a record whose report is a telemetry event of its
// own, such as the log line for a crash that also becomes a crash event.
const doNotReportKey = "not_reported"

// DoNotReport marks a record the telemetry handler must not turn into an
// event.
func DoNotReport() slog.Attr {
	return slog.Bool(doNotReportKey, true)
}
