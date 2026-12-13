package telemetry

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// CompiledDSN can be set by release packaging with -ldflags -X
// github.com/BrokkAi/mjolnir/go/internal/telemetry.CompiledDSN=... .
var CompiledDSN string

// Decide determines collection and upload permission for this daemon start.
func Decide(cfg core.TelemetryConfig, configErr error, getenv func(string) string, development bool, instance, compiledDSN string) Decision {
	d := Decision{}
	switch {
	case configErr != nil:
		d.Unavailable = true
		d.Reason = "configuration error"
	case !cfg.Enabled:
		d.Reason = "disabled in configuration"
	case getenv("DO_NOT_TRACK") != "" && getenv("DO_NOT_TRACK") != "0":
		d.Reason = "DO_NOT_TRACK"
	case getenv("CI") != "" && getenv("CI") != "false":
		d.Reason = "CI"
	default:
		d.Collect = true
		switch {
		case development && getenv("MJ_TELEMETRY_DSN") != "":
			d.Upload = true
			d.Reason = "development DSN"
		case development:
			d.Reason = "no development DSN"
		case instance != "":
			d.Reason = "non-default instance"
		case compiledDSN == "":
			d.Reason = "no compiled DSN"
		default:
			d.Upload = true
			d.Reason = "compiled DSN"
		}
	}
	d.Destination = DestinationFor(d.Capture())
	return d
}

// UpdateConsent creates or retires the generation for upload consent.
func UpdateConsent(dataDir string, d Decision) (Decision, error) {
	d.Consent = ""
	path := filepath.Join(dataDir, "telemetry")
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
