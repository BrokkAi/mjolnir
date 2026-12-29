package telemetry

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// CompiledDSN can be set by release packaging with -ldflags -X
// github.com/BrokkAi/mjolnir/go/internal/telemetry.CompiledDSN=... .
var CompiledDSN string

// Reason is the stable code for why a telemetry decision collected or
// uploaded as it did. It is not interface text; clients word it themselves.
type Reason string

const (
	ReasonConfigurationError      Reason = "configuration_error"
	ReasonDisabledInConfiguration Reason = "disabled_in_configuration"
	ReasonDoNotTrack              Reason = "do_not_track"
	ReasonCI                      Reason = "ci"
	ReasonDevelopmentDSN          Reason = "development_dsn"
	ReasonNoDevelopmentDSN        Reason = "no_development_dsn"
	ReasonNonDefaultInstance      Reason = "non_default_instance"
	ReasonNoCompiledDSN           Reason = "no_compiled_dsn"
	ReasonCompiledDSN             Reason = "compiled_dsn"
	ReasonConsentNotRecorded      Reason = "consent_not_recorded"
	ReasonSpoolNotOpened          Reason = "spool_not_opened"
)

// Decide determines collection and upload permission for this daemon start.
func Decide(cfg core.TelemetryConfig, configErr error, getenv func(string) string, development bool, instance, compiledDSN string) Decision {
	d := Decision{}
	switch {
	case configErr != nil:
		d.Unavailable = true
		d.Reason = "configuration error"
		d.ReasonCode = ReasonConfigurationError
	case !cfg.Enabled:
		d.Reason = "disabled in configuration"
		d.ReasonCode = ReasonDisabledInConfiguration
	default:
		if code, reason, veto := environmentVeto(getenv); veto {
			d.ReasonCode, d.Reason = code, reason
			break
		}
		d.Collect = true
		switch {
		case development && getenv("MJ_TELEMETRY_DSN") != "":
			d.Upload = true
			d.Reason = "development DSN"
			d.ReasonCode = ReasonDevelopmentDSN
		case development:
			d.Reason = "no development DSN"
			d.ReasonCode = ReasonNoDevelopmentDSN
		case instance != "":
			d.Reason = "non-default instance"
			d.ReasonCode = ReasonNonDefaultInstance
		case compiledDSN == "":
			d.Reason = "no compiled DSN"
			d.ReasonCode = ReasonNoCompiledDSN
		default:
			d.Upload = true
			d.Reason = "compiled DSN"
			d.ReasonCode = ReasonCompiledDSN
		}
	}
	d.Destination = DestinationFor(d.Capture())
	return d
}

// UpdateConsent creates or retires the generation for upload consent.
func UpdateConsent(dataDir string, d Decision) (Decision, error) {
	d.Consent = ""
	path := SpoolPath(dataDir)
	if !d.Upload {
		dir, err := core.ConfinedDirOpenRoot(path)
		if err != nil {
			return d, err
		}
		if dir == nil {
			return d, nil
		}
		defer dir.Close() //nolint:errcheck // read-only directory handle
		if err := dir.RemoveFile("consent"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return d, err
		}
		return d, nil
	}
	dir, err := core.ConfinedDirCreateRoot(path)
	if err != nil {
		return d, err
	}
	defer dir.Close() //nolint:errcheck // read-only directory handle
	value, err := dir.ReadToString("consent")
	if err != nil {
		return d, err
	}
	if value == nil {
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return d, err
		}
		generated := hex.EncodeToString(random[:])
		if err := dir.WriteAtomically("consent", []byte(generated), core.PublishCreateNew); err != nil {
			var exists core.PublishErrorAlreadyExists
			if !errors.As(err, &exists) {
				return d, err
			}
		}
		value, err = dir.ReadToString("consent")
		if err != nil {
			return d, err
		}
	}
	if value == nil || !ValidConsent(*value) {
		return d, fmt.Errorf("invalid telemetry consent")
	}
	d.Consent = *value
	return d, nil
}

// ValidConsent checks the wire representation of a consent generation.
func ValidConsent(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

var startDecision atomic.Value

// SetStartDecision publishes the daemon's one start-time telemetry decision.
func SetStartDecision(d Decision) { startDecision.Store(d) }

// StartDecision returns the daemon's start-time telemetry decision.
func StartDecision() Decision {
	if d := startDecision.Load(); d != nil {
		return d.(Decision)
	}
	return Decision{}
}

// Status is the daemon's telemetry state for a surface to display. Reason is
// omitted when no daemon start decision has been published. PendingEvents is
// nil when PendingError says why pending events could not be counted.
type Status struct {
	Collect       bool   `json:"collect"`
	Upload        bool   `json:"upload"`
	Reason        Reason `json:"reason,omitempty"`
	SpoolPath     string `json:"spool_path"`
	PendingEvents *int   `json:"pending_events,omitempty"`
	PendingError  string `json:"pending_error,omitempty"`
}

// CurrentStatus reports the daemon's start-time decision with its spool path
// and pending event count.
func CurrentStatus(dataDir string) Status {
	d := StartDecision()
	status := Status{
		Collect:   d.Collect,
		Upload:    d.Upload,
		Reason:    d.ReasonCode,
		SpoolPath: SpoolPath(dataDir),
	}
	pending, err := PendingCount(dataDir)
	if err != nil {
		status.PendingError = err.Error()
	} else {
		status.PendingEvents = &pending
	}
	return status
}

func environmentVeto(getenv func(string) string) (Reason, string, bool) {
	if v := getenv("DO_NOT_TRACK"); v != "" && v != "0" {
		return ReasonDoNotTrack, "DO_NOT_TRACK", true
	}
	if v := getenv("CI"); v != "" && v != "false" {
		return ReasonCI, "CI", true
	}
	return "", "", false
}

func EnvironmentVetoes(getenv func(string) string) bool {
	_, _, veto := environmentVeto(getenv)
	return veto
}
