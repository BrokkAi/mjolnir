// Port of mj-client/src/settings/runtime.rs.

package wiretypes

// RejectedRuntime is a container runtime that detection found but cannot
// use, carrying the reason so the Settings notice can name it.
type RejectedRuntime struct {
	// Kind is the runtime kind as a runtime stores it (`bare`, `podman`,
	// `docker`, `apple-container`).
	Kind        string  `json:"kind"`
	Label       string  `json:"label"`
	Detail      string  `json:"detail"`
	Remediation *string `json:"remediation"`
	// Unsupported is whether the machine's platform cannot run this kind at
	// all, such as Apple container on Linux: nothing to fix, so a summary
	// of what a machine runs leaves it out. An older daemon omits it.
	Unsupported bool `json:"unsupported,omitempty"`
	// Configured is whether the machine can run it and only the machine's own
	// settings stand in the way, so the machine's page says why even when it
	// runs something else. The client decides that against its draft.
	Configured bool `json:"-"`
}

func (r *RejectedRuntime) UnmarshalJSON(data []byte) error {
	type plain RejectedRuntime
	return FeedDecodeStruct(data, (*plain)(r), false, "kind", "label", "detail")
}
