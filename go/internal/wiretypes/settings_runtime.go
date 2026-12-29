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
	// Blocks is whether this reason stops what the machine answered from
	// being recorded at all, such as a Windows host that still has a
	// container runtime: a summary of what the machine runs still gives it.
	Blocks bool `json:"blocks,omitempty"`
	// WorkspaceBlocked marks a usable host runtime excluded by the draft
	// directory. Detect reports it. The machine page omits it only when
	// another runtime already runs.
	WorkspaceBlocked bool `json:"-"`
}

func (r *RejectedRuntime) UnmarshalJSON(data []byte) error {
	type plain RejectedRuntime
	return FeedDecodeStruct(data, (*plain)(r), false, "kind", "label", "detail")
}
