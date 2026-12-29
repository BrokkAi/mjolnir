package telemetry

import (
	"crypto/sha256"
	"regexp"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const (
	ProcessTUI = "tui"
	ProcessCLI = "cli"
)

// ClientCrashInstanceID derives the daemon identity clients bind their crash
// files to from the store's stable instance ID, without disclosing that ID.
func ClientCrashInstanceID(storeInstanceID string) string {
	digest := sha256.Sum256([]byte("mj-client-crash:" + storeInstanceID))
	return core.LowerHex(digest[:16])
}

func clientProcess(p string) bool { return p == ProcessCLI || p == ProcessTUI }

// ClientCrash carries only the facts needed to build an event on the daemon.
type ClientCrash struct {
	Process  string       `json:"process"`
	Launch   string       `json:"launch"`
	Version  string       `json:"version"`
	Revision string       `json:"revision"`
	Channel  string       `json:"channel"`
	OS       string       `json:"os"`
	Arch     string       `json:"arch"`
	Capture  string       `json:"capture"`
	Consent  string       `json:"consent"`
	Category string       `json:"category"`
	Frames   []CrashFrame `json:"frames,omitempty"`
	// InstanceID is the header's daemon binding; the client compares it
	// with the policy and never sends it.
	InstanceID string `json:"-"`
}

type ClientCrashPolicy struct {
	Capture string `json:"capture"`
	Consent string `json:"consent,omitempty"`
	// InstanceID identifies the answering daemon (Decision.InstanceID).
	InstanceID  string `json:"instance_id,omitempty"`
	Unavailable bool   `json:"unavailable,omitempty"`
	Outcome     string `json:"outcome,omitempty"`
}

// Deliberate reports whether the policy is a daemon's decision a client can
// capture under: a known level, bound to a daemon, with consent only and
// always for upload. Anything else, including an unavailable decision, says
// nothing about what the user chose.
func (p ClientCrashPolicy) Deliberate() bool {
	if p.Unavailable || !consentPattern.MatchString(p.InstanceID) || p.InstanceID == "" {
		return false
	}
	switch p.Capture {
	case CaptureOff, CaptureLocal:
		return p.Consent == ""
	case CaptureUpload:
		return ValidConsent(p.Consent)
	}
	return false
}

type ClientCrashRequest struct {
	Report *ClientCrash `json:"report,omitempty"`
}

type ClientCrashVerdict int

const (
	ClientCrashEmpty ClientCrashVerdict = iota
	ClientCrashRetire
	ClientCrashReport
)

func ReadClientCrash(sample []byte, process, launch string) (ClientCrash, string, ClientCrashVerdict) {
	category, hasCrash := CrashCategory(sample)
	if !hasCrash {
		return ClientCrash{}, category, ClientCrashEmpty
	}
	h, body, field := parseCrashHeader(sample)
	if field != "" || h.Process != process || h.Launch != launch || !clientProcess(process) {
		return ClientCrash{}, category, ClientCrashRetire
	}
	if h.Capture == CaptureOff || strings.HasPrefix(category, "signal/") {
		return ClientCrash{}, category, ClientCrashRetire
	}
	c := ClientCrash{Process: process, Launch: launch, Version: h.Version, Revision: h.Revision, Channel: h.Channel, OS: h.OS, Arch: h.Arch, Capture: h.Capture, Consent: h.Consent, Category: category, InstanceID: h.InstanceID}
	if stack := crashFrames(h, process, body, len(sample) >= CrashSampleSize, runningExecutableOpener(process)); stack != nil {
		c.Frames = stack.Frames
	}
	return c, category, ClientCrashReport
}

func validCrashCategory(category string) bool {
	if strings.HasPrefix(category, "signal/") {
		return false
	}
	for _, group := range crashCategories {
		if category == group.category+group.other {
			return true
		}
		for _, entry := range group.entries {
			if category == group.category+entry.category {
				return true
			}
		}
	}
	return category == "unknown"
}

var clientFunction = regexp.MustCompile(`^((?:internal|cmd)(?:/[A-Za-z0-9_-]+)*)\.[A-Za-z0-9_.()*-]+$`)
var clientFilename = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*\.go$`)

func clientStack(frames []CrashFrame) *Stacktrace {
	if len(frames) == 0 {
		return nil
	}
	for _, f := range frames {
		m := clientFunction.FindStringSubmatch(f.Function)
		if m == nil || f.Line <= 0 {
			return nil
		}
		base, ok := strings.CutPrefix(f.Filename, m[1]+"/")
		if !ok || !clientFilename.MatchString(base) {
			return nil
		}
	}
	return &Stacktrace{Frames: frames}
}

func ClientCrashEvent(c ClientCrash, current Decision) (Event, string, bool, string) {
	h := CrashHeader{Schema: 1, Process: c.Process, Launch: c.Launch, Version: c.Version, Revision: c.Revision, Channel: c.Channel, OS: c.OS, Arch: c.Arch, Capture: c.Capture, Consent: c.Consent}
	if !clientProcess(c.Process) {
		return Event{}, "", false, "process"
	}
	if c.Launch == "" || !consentPattern.MatchString(c.Launch) {
		return Event{}, "", false, "launch"
	}
	if field := validHeaderFields(h); field != "" {
		return Event{}, "", false, field
	}
	if !validCrashCategory(c.Category) {
		return Event{}, "", false, "category"
	}
	destination := crashDestination(h.Capture, h.Consent, current)
	if destination == "" {
		return Event{}, "", false, ""
	}
	return newCrashEvent(h, c.Process, c.Category, clientStack(c.Frames)), destination, true, ""
}
