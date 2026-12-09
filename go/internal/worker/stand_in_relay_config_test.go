package worker

import (
	"encoding/json"
	"strings"
	"testing"
)

// The peer header crosses the Rust and Go stand-ins: Rust's
// `max_protocol: Option<u32>` is null when absent, and a null read back must
// stay absent rather than become protocol 0.
func TestStandInPeerConfigMaxProtocolIsNullWhenAbsentInBothDirections(t *testing.T) {
	absent, err := json.Marshal(standInPeerConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(absent), `"max_protocol":null`) {
		t.Fatalf("an absent limit is written as %s, want null", absent)
	}
	var read standInPeerConfig
	if err := json.Unmarshal(absent, &read); err != nil {
		t.Fatal(err)
	}
	if read.MaxProtocol != nil {
		t.Fatalf("null was read back as %d", *read.MaxProtocol)
	}
	limit := uint32(58)
	present, err := json.Marshal(standInPeerConfig{MaxProtocol: &limit})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(present), `"max_protocol":58`) {
		t.Fatalf("a limit is written as %s, want 58", present)
	}
}
