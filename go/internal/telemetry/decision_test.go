package telemetry

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestDecide(t *testing.T) {
	for _, tc := range []struct {
		name            string
		enabled         bool
		configErr       error
		env             map[string]string
		dev             bool
		instance, dsn   string
		collect, upload bool
		reason          Reason
	}{
		{name: "config error", enabled: true, configErr: errors.New("bad"), dsn: "x", reason: ReasonConfigurationError},
		{name: "disabled overrides dev DSN", env: map[string]string{"MJ_TELEMETRY_DSN": "x"}, dev: true, reason: ReasonDisabledInConfiguration},
		{name: "do not track overrides dev DSN", enabled: true, env: map[string]string{"DO_NOT_TRACK": "1", "MJ_TELEMETRY_DSN": "x"}, dev: true, reason: ReasonDoNotTrack},
		{name: "CI overrides dev DSN", enabled: true, env: map[string]string{"CI": "true", "MJ_TELEMETRY_DSN": "x"}, dev: true, reason: ReasonCI},
		{name: "allowed env", enabled: true, env: map[string]string{"DO_NOT_TRACK": "0", "CI": "false"}, dsn: "x", collect: true, upload: true, reason: ReasonCompiledDSN},
		{name: "no DSN", enabled: true, collect: true, reason: ReasonNoCompiledDSN},
		{name: "instance named default", enabled: true, instance: "default", dsn: "x", collect: true, reason: ReasonNonDefaultInstance},
		{name: "named instance", enabled: true, instance: "other", dsn: "x", collect: true, reason: ReasonNonDefaultInstance},
		{name: "release ignores env DSN", enabled: true, env: map[string]string{"MJ_TELEMETRY_DSN": "x"}, collect: true, reason: ReasonNoCompiledDSN},
		{name: "dev ignores compiled DSN", enabled: true, dev: true, dsn: "x", collect: true, reason: ReasonNoDevelopmentDSN},
		{name: "dev DSN named instance", enabled: true, dev: true, instance: "other", env: map[string]string{"MJ_TELEMETRY_DSN": "x"}, collect: true, upload: true, reason: ReasonDevelopmentDSN},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Decide(core.TelemetryConfig{Enabled: tc.enabled}, tc.configErr, func(k string) string { return tc.env[k] }, tc.dev, tc.instance, tc.dsn)
			if d.Unavailable != (tc.configErr != nil) || d.Collect != tc.collect || d.Upload != tc.upload || d.Destination != DestinationFor(d.Capture()) || d.Reason == "" || d.ReasonCode != tc.reason {
				t.Fatalf("decision: %+v", d)
			}
		})
	}
}

func TestConsentGeneration(t *testing.T) {
	dir := t.TempDir()
	if _, err := UpdateConsent(dir, Decision{}); err != nil {
		t.Fatal(err)
	}
	d := Decision{Collect: true, Upload: true}
	first, err := UpdateConsent(dir, d)
	if err != nil || !ValidConsent(first.Consent) {
		t.Fatalf("create: %+v %v", first, err)
	}
	second, err := UpdateConsent(dir, d)
	if err != nil || second.Consent != first.Consent {
		t.Fatalf("reuse: %+v %v", second, err)
	}
	if _, err = UpdateConsent(dir, Decision{}); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(dir, "telemetry", "consent")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("not deleted: %v", err)
	}
	third, err := UpdateConsent(dir, d)
	if err != nil || third.Consent == first.Consent {
		t.Fatalf("renew: %+v %v", third, err)
	}
}
