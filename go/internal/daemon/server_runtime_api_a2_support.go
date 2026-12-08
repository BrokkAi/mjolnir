// Helpers for the second half of mj-daemon/src/server_runtime/api.rs.
//
// The Rust file spells these inline: `json!` objects, `Path::components`
// kinds, `entry["key"] = value`. They sit here so the ported functions in
// server_runtime_api.go read as the Rust does.

package daemon

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// jsonObjectSet is `entry[key] = value` on a `serde_json::Value` that holds an
// object: an existing member keeps its place, a new one is appended
// (serde_json is built with `preserve_order` here). Rust panics when the value
// is not an object, as `IndexMut` does.
func jsonObjectSet(entry any, key string, value any) {
	object, ok := entry.(*jsonvalue.Object)
	if !ok {
		panic(fmt.Sprintf("cannot access key %q in a JSON value that is not an object: %T", key, entry))
	}
	object.Set(key, value)
}

// pathComponentIsRoot is whether a component `core.PathComponents` returned is
// Rust's `RootDir` or, on Windows, `Prefix`.
func pathComponentIsRoot(component string) bool {
	if component == "/" {
		return true
	}
	if runtime.GOOS == "windows" {
		return component == `\` || filepath.VolumeName(component) != ""
	}
	return false
}

// pathComponentIsNormal is whether a component `core.PathComponents` returned
// is Rust's `Normal`: not a root, prefix, `.` or `..`.
func pathComponentIsNormal(component string) bool {
	return component != "." && component != ".." && !pathComponentIsRoot(component)
}

// pathHasRoot is `Path::has_root`.
func pathHasRoot(path string) bool {
	return slices.ContainsFunc(core.PathComponents(path), func(component string) bool {
		return component == "/" || (runtime.GOOS == "windows" && component == `\`)
	})
}

// alternateInner is `.map_err(|error| format!("{error:#}"))` on a backend's
// inner result: the value, or the whole error chain as the inner failure.
func alternateInner[T any](value T, err error) server.InnerResult[T, string] {
	if err != nil {
		return server.InnerErr[T, string](alternateText(err))
	}
	return server.InnerOk[T, string](value)
}

// profileKindPair is one `(String, HarnessKind)` of the profile selection code.
type profileKindPair = struct {
	V0 string
	V1 core.HarnessKind
}

// profileReasonPair is one `(String, String)`: a profile and why it is out.
type profileReasonPair = struct {
	V0 string
	V1 string
}

// profileKindPairs are the catalogue's candidates as the selection code
// takes them.
func profileKindPairs(candidates []profilecatalog.ProfileCandidate) []profileKindPair {
	pairs := make([]profileKindPair, 0, len(candidates))
	for _, candidate := range candidates {
		pairs = append(pairs, profileKindPair{candidate.ID, candidate.Kind})
	}
	return pairs
}

// unavailableReasonPairs are `(profile, reason)` pairs as the candidates carry
// them.
func unavailableReasonPairs(reasons []profileReasonPair) [][2]string {
	pairs := make([][2]string, 0, len(reasons))
	for _, reason := range reasons {
		pairs = append(pairs, [2]string{reason.V0, reason.V1})
	}
	return pairs
}

// unavailableReasons is the inverse of unavailableReasonPairs.
func unavailableReasons(pairs [][2]string) []profileReasonPair {
	reasons := make([]profileReasonPair, 0, len(pairs))
	for _, pair := range pairs {
		reasons = append(reasons, profileReasonPair{pair[0], pair[1]})
	}
	return reasons
}

// capabilityAnswer is what one profile's capability lookup concluded.
type capabilityAnswer struct {
	id      string
	choices []core.ProfileConfig
	err     error
}

// capabilityStream starts one capability lookup per profile and delivers each
// answer as it arrives (Rust's `FuturesUnordered` of lookups). Calling the
// returned cancel function drops the lookups still running, as dropping the
// stream does.
func (a *ApiBackend) capabilityStream(ctx context.Context, ids []profileKindPair) (<-chan capabilityAnswer, context.CancelFunc) {
	streamCtx, cancel := context.WithCancel(ctx)
	answers := make(chan capabilityAnswer, len(ids))
	for _, entry := range ids {
		go func() {
			choices, err := a.profileCatalogField.Capabilities(streamCtx, []string{entry.V0})
			answers <- capabilityAnswer{id: entry.V0, choices: choices, err: err}
		}()
	}
	return answers, cancel
}

// mailboxReceipt is a mailbox event's delivery state and what is uncertain
// about it, as one blocking read returns them.
type mailboxReceipt struct {
	state       store.MailboxDeliveryState
	uncertainty *string
}

// rustUTF8Error is the text of the error Rust's `String::from_utf8` reports
// for data, "invalid utf-8 sequence of N bytes from index I" or "incomplete
// utf-8 byte sequence from index I", or "" when data is valid UTF-8.
func rustUTF8Error(data []byte) string {
	index := 0
	for index < len(data) {
		first := data[index]
		if first < 0x80 {
			index++
			continue
		}
		width := 0
		switch {
		case first >= 0xC2 && first <= 0xDF:
			width = 2
		case first >= 0xE0 && first <= 0xEF:
			width = 3
		case first >= 0xF0 && first <= 0xF4:
			width = 4
		}
		if width == 0 {
			return fmt.Sprintf("invalid utf-8 sequence of 1 bytes from index %d", index)
		}
		low, high := byte(0x80), byte(0xBF)
		switch first {
		case 0xE0:
			low = 0xA0
		case 0xED:
			high = 0x9F
		case 0xF0:
			low = 0x90
		case 0xF4:
			high = 0x8F
		}
		for offset := 1; offset < width; offset++ {
			if index+offset >= len(data) {
				return fmt.Sprintf("incomplete utf-8 byte sequence from index %d", index)
			}
			next := data[index+offset]
			if offset == 1 && (next < low || next > high) || offset > 1 && (next < 0x80 || next > 0xBF) {
				return fmt.Sprintf("invalid utf-8 sequence of %d bytes from index %d", offset, index)
			}
		}
		index += width
	}
	return ""
}

// sessionHandleOf is `SessionHandle` with the live actor's absence as a flag
// rather than a nil handle: Rust's `Result<Option<SessionHandle>>` read as a
// value and whether it is there.
func (a *ApiBackend) sessionHandleOf(ctx context.Context, sessionID string) (client.SessionHandle, bool, error) {
	handle, err := a.SessionHandle(ctx, sessionID)
	if err != nil || handle == nil {
		return client.SessionHandle{}, false, err
	}
	return *handle, true, nil
}

// ApiBackend is the daemon's server.SubagentBackend, as Rust's
// `impl SubagentBackend for ApiBackend`.
var _ server.SubagentBackend = (*ApiBackend)(nil)

// SubagentHandedBack is the trait's default: ApiBackend does not override
// `subagent_handed_back`, and the default reads the child's report through
// the backend's own `subagent_report`.
func (a *ApiBackend) SubagentHandedBack(ctx context.Context, childSessionID string) (bool, error) {
	return server.DefaultSubagentHandedBack(ctx, a, childSessionID)
}
