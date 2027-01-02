// Port of mj-client/src/daemon.rs.

// Authenticated local daemon protocol and client transport.

package client

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// StoredTranscriptItem is a single-message read. A sealed interface over
// StoredTranscriptItemFound and StoredTranscriptItemMissing.
//
//sumtype:decl
type StoredTranscriptItem interface {
	isStoredTranscriptItem()
}

type StoredTranscriptItemFound struct {
	Item *core.TranscriptItem
}

type StoredTranscriptItemMissing struct{}

func (StoredTranscriptItemFound) isStoredTranscriptItem()   {}
func (StoredTranscriptItemMissing) isStoredTranscriptItem() {}

// ExitStatusDisplay is Rust's ExitStatus Display on this platform ("exit
// status: 1", "signal: 9 (SIGKILL)" on Unix; "exit code: 1" on Windows).
func ExitStatusDisplay(state *os.ProcessState) string { return daemonExitStatus(state) }

// MetadataPath is where a running daemon publishes its endpoint.
func MetadataPath() string {
	return core.CurrentDataLayout().DaemonJSON()
}

// APIEndpointMetadata is the daemon's loopback HTTP API, published in
// api-endpoint.json. Unknown fields are accepted, so a future daemon can add
// some.
type APIEndpointMetadata struct {
	Address         netip.AddrPort `json:"address"`
	Token           string         `json:"token"`
	Pid             uint32         `json:"pid"`
	InstanceID      string         `json:"instance_id"`
	ProtocolVersion uint32         `json:"protocol_version"`
}

func (v APIEndpointMetadata) MarshalJSON() ([]byte, error) {
	type plain APIEndpointMetadata
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *APIEndpointMetadata) UnmarshalJSON(data []byte) error {
	type plain APIEndpointMetadata
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

func APIEndpointPath() string {
	return core.CurrentDataLayout().APIEndpoint()
}

func APIEndpointPathIn(dir string) string {
	return core.DataLayoutAt(dir).APIEndpoint()
}

// ReadAPIEndpoint reads the loopback API endpoint; nil when the daemon has
// published none.
func ReadAPIEndpoint() (*APIEndpointMetadata, error) {
	return ReadAPIEndpointFrom(APIEndpointPath())
}

func ReadAPIEndpointFrom(path string) (*APIEndpointMetadata, error) {
	body, err := core.ReadSharedFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var endpoint APIEndpointMetadata
	if err := json.Unmarshal(body, &endpoint); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &endpoint, nil
}

func WriteAPIEndpoint(metadata *APIEndpointMetadata) error {
	return WriteAPIEndpointTo(APIEndpointPath(), metadata)
}

func WriteAPIEndpointTo(path string, metadata *APIEndpointMetadata) error {
	parent := filepath.Dir(path)
	if err := core.CreateOwnerOnlyDirectory(parent); err != nil {
		return err
	}
	body, err := daemonMarshalPretty(metadata)
	if err != nil {
		return err
	}
	return core.AtomicWriteExisting(path, body)
}

// RemoveAPIEndpointIfMatching removes api-endpoint.json when matches accepts
// it. The caller serializes publication and cleanup with its ownership lock.
func RemoveAPIEndpointIfMatching(matches func(*APIEndpointMetadata) bool) error {
	path := APIEndpointPath()
	endpoint, err := ReadAPIEndpointFrom(path)
	if err != nil {
		return err
	}
	if endpoint != nil && matches(endpoint) {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", path, err)
		}
	}
	return nil
}

// DaemonContainerEnv is the environment variable naming the container a
// daemon was launched in.
const DaemonContainerEnv = core.DaemonContainerEnv

// DaemonContainerRuntimeEnv is the environment variable naming the engine
// that owns the daemon container.
const DaemonContainerRuntimeEnv = "MJ_DAEMON_CONTAINER_RUNTIME"

// DaemonMetadata is the endpoint a daemon publishes in daemon.json.
type DaemonMetadata struct {
	ProtocolVersion uint32         `json:"protocol_version"`
	Pid             uint32         `json:"pid"`
	Address         netip.AddrPort `json:"address"`
	Token           string         `json:"token"`
	StartedAt       string         `json:"started_at"`
	BuildVersion    string         `json:"build_version"`
	// InstanceID is the random per-start identity. It is skipped on disk so
	// older clients keep reading `daemon.json`; clients ask the daemon for it
	// with DaemonActionIdentity.
	InstanceID string `json:"-"`
	// Placement is where this daemon runs. Also skipped on disk: the running
	// daemon is its owner, and a container daemon can report it on every
	// platform.
	Placement DaemonPlacement `json:"-"`
}

func (v DaemonMetadata) MarshalJSON() ([]byte, error) {
	type plain DaemonMetadata
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *DaemonMetadata) UnmarshalJSON(data []byte) error {
	type plain DaemonMetadata
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

const ContainerOwnerSchema uint32 = 1

// ContainerDaemonRecord is the launch credentials for a container daemon,
// including before it is ready.
type ContainerDaemonRecord struct {
	// Schema defaults to ContainerOwnerSchema when absent.
	Schema          uint32             `json:"schema" serde:"default"`
	ProtocolVersion *uint32            `json:"protocol_version,omitempty"`
	Runtime         core.DaemonRuntime `json:"runtime"`
	ContainerID     string             `json:"container_id"`
	ContainerName   string             `json:"container_name"`
	Address         netip.AddrPort     `json:"address"`
	Token           string             `json:"token"`
	StartedAt       string             `json:"started_at"`
	APIAddress      *netip.AddrPort    `json:"api_address,omitempty" serde:"default"`
	APIToken        *string            `json:"api_token,omitempty" serde:"default"`
}

func (v *ContainerDaemonRecord) UnmarshalJSON(data []byte) error {
	type plain ContainerDaemonRecord
	decoded := plain{Schema: ContainerOwnerSchema}
	if err := wiretypes.DaemonDecodeStruct(data, &decoded, false); err != nil {
		return err
	}
	*v = ContainerDaemonRecord(decoded)
	return nil
}

func (v ContainerDaemonRecord) Matches(metadata *DaemonMetadata) bool {
	return v.Address == metadata.Address && v.Token == metadata.Token
}

func ContainerOwnerPath() string {
	return core.CurrentDataLayout().DaemonContainer()
}

// ReadContainerOwner is the recorded container daemon, nil when none is.
func ReadContainerOwner() (*ContainerDaemonRecord, error) {
	return readContainerOwnerAt(ContainerOwnerPath())
}

func readContainerOwnerAt(path string) (*ContainerDaemonRecord, error) {
	body, err := core.ReadSharedFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var record ContainerDaemonRecord
	if err := json.Unmarshal(body, &record); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &record, nil
}

func WriteContainerOwner(record *ContainerDaemonRecord) error {
	path := ContainerOwnerPath()
	parent := filepath.Dir(path)
	if parent == path {
		return errors.New("container owner path has no parent")
	}
	if err := core.CreateOwnerOnlyDirectory(parent); err != nil {
		return err
	}
	body, err := daemonMarshalPretty(record)
	if err != nil {
		return err
	}
	return core.AtomicWriteExisting(path, body)
}

// RemoveContainerOwnerIfMatching removes the record of the container daemon
// at address with token, leaving a replacement's record alone. The caller
// serializes owner changes with the daemon startup lock.
func RemoveContainerOwnerIfMatching(address netip.AddrPort, token string) error {
	return removeContainerOwnerAt(ContainerOwnerPath(), address, token)
}

func removeContainerOwnerAt(path string, address netip.AddrPort, token string) error {
	record, err := readContainerOwnerAt(path)
	if err != nil {
		return err
	}
	if record != nil && record.Address == address && record.Token == token {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", path, err)
		}
	}
	return nil
}

// daemonMarshalPretty encodes v as serde_json::to_vec_pretty does: two-space
// indentation, no HTML escaping, no trailing newline.
func daemonMarshalPretty(v any) ([]byte, error) {
	var buffer strings.Builder
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(v); err != nil {
		return nil, err
	}
	return []byte(strings.TrimSuffix(buffer.String(), "\n")), nil
}

// DaemonEndpoint is the process-private credentials returned by
// `mj daemon endpoint --json`. This is not local PID metadata and must never
// be written to daemon.json.
type DaemonEndpoint struct {
	ConfigPath      *string         `json:"config_path" serde:"default"`
	ProtocolVersion uint32          `json:"protocol_version"`
	BuildVersion    string          `json:"build_version"`
	ControlAddress  netip.AddrPort  `json:"control_address"`
	Token           string          `json:"token"`
	InstanceID      string          `json:"instance_id"`
	APIAddress      *netip.AddrPort `json:"api_address,omitempty" serde:"default"`
	APIToken        *string         `json:"api_token,omitempty" serde:"default"`
}

func (v DaemonEndpoint) MarshalJSON() ([]byte, error) {
	type plain DaemonEndpoint
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *DaemonEndpoint) UnmarshalJSON(data []byte) error {
	type plain DaemonEndpoint
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

// DaemonPlacementKind says where a daemon runs. The zero value is the Rust
// default, DaemonPlacementKindHost.
type DaemonPlacementKind int

const (
	DaemonPlacementKindHost DaemonPlacementKind = iota
	DaemonPlacementKindContainer
)

// DaemonPlacement is where the daemon runs, as the daemon itself reports it.
// Rust's enum (Host, Container{name, runtime}) is a single struct here so
// that the zero value is the default, Host. It encodes internally tagged by
// "placement" in snake_case.
type DaemonPlacement struct {
	Kind DaemonPlacementKind
	// Name is the container name, for a container placement.
	Name string
	// Runtime is the engine that owns the container, when the launcher
	// reported it. Nil is a container daemon from before this action existed.
	Runtime *core.DaemonRuntime
}

// Container is the container name when this placement is a container.
func (p DaemonPlacement) Container() (string, bool) {
	if p.Kind == DaemonPlacementKindContainer {
		return p.Name, true
	}
	return "", false
}

func (p DaemonPlacement) MarshalJSON() ([]byte, error) {
	if p.Kind != DaemonPlacementKindContainer {
		return wiretypes.DaemonInternalJSON("placement", "host", nil)
	}
	type container struct {
		Name    string              `json:"name"`
		Runtime *core.DaemonRuntime `json:"runtime"`
	}
	return wiretypes.DaemonInternalJSON("placement", "container", container{Name: p.Name, Runtime: p.Runtime})
}

func (p *DaemonPlacement) UnmarshalJSON(data []byte) error {
	name, err := wiretypes.DaemonSplitInternal(data, "placement")
	if err != nil {
		return err
	}
	switch name {
	case "host":
		*p = DaemonPlacement{}
		return nil
	case "container":
		var container struct {
			Name    string              `json:"name"`
			Runtime *core.DaemonRuntime `json:"runtime" serde:"default"`
		}
		if err := wiretypes.DaemonDecodeStruct(data, &container, false); err != nil {
			return err
		}
		*p = DaemonPlacement{Kind: DaemonPlacementKindContainer, Name: container.Name, Runtime: container.Runtime}
		return nil
	}
	return wiretypes.DaemonUnknownVariant(name, []string{"host", "container"})
}

// DaemonIdentity is one daemon start, as the daemon reports it to a client.
//
// Unlike the frozen DaemonStatus, this action is not part of the management
// subset. It answers the questions clients used to ask the operating system:
// is this the daemon I connected to before, where does it run, and which
// build is it.
type DaemonIdentity struct {
	InstanceID   string          `json:"instance_id"`
	BuildVersion string          `json:"build_version"`
	Placement    DaemonPlacement `json:"placement"`
}

func (v DaemonIdentity) MarshalJSON() ([]byte, error) {
	type plain DaemonIdentity
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *DaemonIdentity) UnmarshalJSON(data []byte) error {
	type plain DaemonIdentity
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// FirstRunSetupReport is what automatic first-run setup found and configured.
type FirstRunSetupReport struct {
	Agents     []core.HarnessKind `json:"agents"`
	Repository *string            `json:"repository"`
}

func (v FirstRunSetupReport) MarshalJSON() ([]byte, error) {
	type plain FirstRunSetupReport
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *FirstRunSetupReport) UnmarshalJSON(data []byte) error {
	type plain FirstRunSetupReport
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

func (r FirstRunSetupReport) Summary() []string {
	var lines []string
	if len(r.Agents) == 0 {
		lines = append(lines, l10n.T("No coding agent found yet. Mjolnir can install one and sign you in."))
	} else {
		names := make([]string, 0, len(r.Agents))
		for _, kind := range r.Agents {
			names = append(names, kind.DisplayName())
		}
		lines = append(lines, l10n.F("Agents: %s.", strings.Join(names, ", ")))
	}
	if r.Repository != nil {
		lines = append(lines, l10n.F("Project: %s.", *r.Repository))
	}
	return lines
}

// ImportedBundle is a project synthesized while importing a native session.
type ImportedBundle struct {
	BundleID string             `json:"bundle_id"`
	Bundle   core.ProjectBundle `json:"bundle"`
}

func (v ImportedBundle) MarshalJSON() ([]byte, error) {
	type plain ImportedBundle
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *ImportedBundle) UnmarshalJSON(data []byte) error {
	type plain ImportedBundle
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// WikiRow is one session in the user's history index, as a control
// surface shows it.
//
// It is the daemon's own shape rather than the index's row: it carries the
// search snippet that found the row and, for a Mjolnir session this daemon
// still holds, the id that resumes it instead of restoring it.
type WikiRow struct {
	ID      string  `json:"id"`
	Tool    string  `json:"tool"`
	Project string  `json:"project"`
	Title   string  `json:"title"`
	Started *string `json:"started"`
	Ended   *string `json:"ended,omitempty"`
	Msgs    int64   `json:"msgs"`
	Preview *string `json:"preview"`
	// Archived: the tool deleted its own copy and the history index kept the
	// transcript.
	Archived bool `json:"archived"`
	// NativeID is the session id the tool that ran it knows it by, when its
	// stored path carries one. It is what matches a row against an import
	// scan.
	NativeID *string `json:"native_id"`
	// Snippet is the matching text, when this row came from a search.
	Snippet *string `json:"snippet"`
	// HelSessionID is the live Mjolnir session this row describes, when this
	// daemon has it.
	HelSessionID *string `json:"hel_session_id"`
	// Target is the Mjolnir target template the session ran under, when the
	// index carries it. Only Mjolnir's own rows have one: the daemon writes it
	// into the index as an `mj-target:` tag while the session is still known,
	// so an archived row can still say where it ran.
	Target *string `json:"target" serde:"default"`
	// Profile is the Mjolnir harness profile the session last ran under, from
	// the index's `mj-profile:` tag. Only Mjolnir's own rows have one.
	Profile *string `json:"profile" serde:"default"`
	// Harness is the harness kind the session ran (`codex`, `claude`, `kimi`,
	// `grok`, `muse`, `opencode`, or `dsh`), from the index's `mj-harness:`
	// tag. It stays meaningful after the profile id has been removed from the
	// configuration.
	Harness *string `json:"harness" serde:"default"`
}

func (v WikiRow) MarshalJSON() ([]byte, error) {
	type plain WikiRow
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *WikiRow) UnmarshalJSON(data []byte) error {
	type plain WikiRow
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// WikiIndexState is how far along the daemon's history index is when a
// search answers. The zero value is the Rust default, WikiIndexStateIndexing.
type WikiIndexState int

const (
	// WikiIndexStateIndexing: the first full build has not finished yet, so
	// a search can miss sessions that exist. This is the state a fresh index
	// starts in.
	WikiIndexStateIndexing WikiIndexState = iota
	// WikiIndexStateReady: the index has completed one full build; its
	// answers are complete.
	WikiIndexStateReady
	// WikiIndexStateVersionMismatch: the index file on disk was written by a
	// newer SessionWiki schema version. Mjolnir will not open it, because
	// rebuilding it down would only make the newer program rebuild it back.
	// An older index is not this state: the daemon rebuilds it, and it reads
	// as Indexing meanwhile.
	WikiIndexStateVersionMismatch
)

func (s WikiIndexState) MarshalText() ([]byte, error) {
	switch s {
	case WikiIndexStateReady:
		return []byte("ready"), nil
	case WikiIndexStateIndexing:
		return []byte("indexing"), nil
	case WikiIndexStateVersionMismatch:
		return []byte("version_mismatch"), nil
	}
	return nil, fmt.Errorf("invalid WikiIndexState %d", int(s))
}

func (s *WikiIndexState) UnmarshalText(text []byte) error {
	switch string(text) {
	case "ready":
		*s = WikiIndexStateReady
	case "indexing":
		*s = WikiIndexStateIndexing
	case "version_mismatch":
		*s = WikiIndexStateVersionMismatch
	default:
		return wiretypes.DaemonUnknownVariant(string(text), []string{"ready", "indexing", "version_mismatch"})
	}
	return nil
}

// WikiStatus is what a search says about the index it answered from.
type WikiStatus struct {
	State WikiIndexState `json:"state"`
	Error string         `json:"error,omitempty" serde:"default"`
}

func (v WikiStatus) MarshalJSON() ([]byte, error) {
	type plain WikiStatus
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *WikiStatus) UnmarshalJSON(data []byte) error {
	type plain WikiStatus
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// WikiSyncProgress is progress within one adapter of the current sync phase.
type WikiSyncProgress struct {
	Phase    string `json:"phase"`
	Tool     string `json:"tool"`
	Adapter  int    `json:"adapter"`
	Adapters int    `json:"adapters"`
	Done     int    `json:"done"`
	Total    *int   `json:"total"`
}

func (v WikiSyncProgress) MarshalJSON() ([]byte, error) {
	type plain WikiSyncProgress
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *WikiSyncProgress) UnmarshalJSON(data []byte) error {
	type plain WikiSyncProgress
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// WikiSyncOutcome is how a SessionWiki sync ended. Externally tagged in
// snake_case: "succeeded" or {"failed": "<reason>"}.
//
//sumtype:decl
type WikiSyncOutcome interface {
	isWikiSyncOutcome()
}

type WikiSyncOutcomeSucceeded struct{}

type WikiSyncOutcomeFailed struct {
	Reason string
}

func (WikiSyncOutcomeSucceeded) isWikiSyncOutcome() {}
func (WikiSyncOutcomeFailed) isWikiSyncOutcome()    {}

func (WikiSyncOutcomeSucceeded) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonExternalJSON("succeeded", nil)
}

func (v WikiSyncOutcomeFailed) MarshalJSON() ([]byte, error) {
	body, err := wiretypes.DaemonMarshalJSON(v.Reason)
	if err != nil {
		return nil, err
	}
	return wiretypes.DaemonExternalJSON("failed", body)
}

// UnmarshalWikiSyncOutcomeJSON decodes serde's externally tagged form.
func UnmarshalWikiSyncOutcomeJSON(data []byte) (WikiSyncOutcome, error) {
	name, body, err := wiretypes.DaemonSplitExternal(data)
	if err != nil {
		return nil, err
	}
	switch name {
	case "succeeded":
		return WikiSyncOutcomeSucceeded{}, nil
	case "failed":
		var v WikiSyncOutcomeFailed
		if err := wiretypes.DaemonDecodeValue(body, &v.Reason); err != nil {
			return nil, err
		}
		return v, nil
	}
	return nil, wiretypes.DaemonUnknownVariant(name, []string{"succeeded", "failed"})
}

// WikiSyncStatus is one ordered snapshot from the indexer's generation owner.
type WikiSyncStatus struct {
	Epoch      string `json:"epoch"`
	Version    uint64 `json:"version"`
	Requested  uint64 `json:"requested"`
	Started    uint64 `json:"started"`
	Finished   uint64 `json:"finished"`
	Successful uint64 `json:"successful"`
	// Outcome is nil for none (Rust's Option).
	Outcome WikiSyncOutcome   `json:"outcome" serde:"default"`
	Running *WikiSyncProgress `json:"running"`
	Target  *uint64           `json:"target"`
}

func (v WikiSyncStatus) MarshalJSON() ([]byte, error) {
	type plain WikiSyncStatus
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *WikiSyncStatus) UnmarshalJSON(data []byte) error {
	type plain WikiSyncStatus
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// SessionTextMatchKind is where in a session's conversation a text search
// matched. A match in a user message ranks ahead of one in an agent message
// (it orders first); a match only in tool output is not a match at all.
type SessionTextMatchKind int

const (
	SessionTextMatchKindUser SessionTextMatchKind = iota
	SessionTextMatchKindAgent
)

func (k SessionTextMatchKind) MarshalText() ([]byte, error) {
	switch k {
	case SessionTextMatchKindUser:
		return []byte("user"), nil
	case SessionTextMatchKindAgent:
		return []byte("agent"), nil
	}
	return nil, fmt.Errorf("invalid SessionTextMatchKind %d", int(k))
}

func (k *SessionTextMatchKind) UnmarshalText(text []byte) error {
	switch string(text) {
	case "user":
		*k = SessionTextMatchKindUser
	case "agent":
		*k = SessionTextMatchKindAgent
	default:
		return wiretypes.DaemonUnknownVariant(string(text), []string{"user", "agent"})
	}
	return nil
}

// SessionTextMatch is one live session whose conversation contains a search
// query. A SessionTextSearchPage lists matches best match first, by each
// session's best-ranked message.
type SessionTextMatch struct {
	SessionID string               `json:"session_id"`
	Kind      SessionTextMatchKind `json:"kind"`
}

func (v SessionTextMatch) MarshalJSON() ([]byte, error) {
	type plain SessionTextMatch
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *SessionTextMatch) UnmarshalJSON(data []byte) error {
	type plain SessionTextMatch
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

type SessionTextSearchPage struct {
	Matches []SessionTextMatch `json:"matches"`
}

func (v SessionTextSearchPage) MarshalJSON() ([]byte, error) {
	type plain SessionTextSearchPage
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *SessionTextSearchPage) UnmarshalJSON(data []byte) error {
	type plain SessionTextSearchPage
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// WikiSearchTab is the resume-dialog history tab a search answers. The empty
// value requests the untabbed search used by the web viewer and agents.
type WikiSearchTab string

const (
	WikiSearchTabSuspended WikiSearchTab = "suspended"
	WikiSearchTabImport    WikiSearchTab = "import"
	WikiSearchTabArchived  WikiSearchTab = "archived"
)

// WikiSearchPage is one page of search results with the state of the index
// behind them.
type WikiSearchPage struct {
	Rows   []WikiRow  `json:"rows"`
	Status WikiStatus `json:"status"`
}

func (v WikiSearchPage) MarshalJSON() ([]byte, error) {
	type plain WikiSearchPage
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *WikiSearchPage) UnmarshalJSON(data []byte) error {
	type plain WikiSearchPage
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// WikiHitBlock is one message of an indexed transcript, reduced to what a
// search preview shows: the text around the query's matches, with the
// matches located in it.
type WikiHitBlock struct {
	// Role is `user`, `assistant` or `tool`.
	Role string `json:"role"`
	// Text is the message text, redacted, and windowed to the caller's
	// per-message budget when the message is longer than that.
	Text string `json:"text"`
	// Hits are byte ranges of the matches inside Text, on character
	// boundaries, in order. A context message has none.
	Hits [][2]int `json:"hits"`
	// OmittedBefore counts messages between the previous block and this one
	// that no group covered. Non-zero only on the first block of a group.
	OmittedBefore int `json:"omitted_before"`
	// Truncated: Text is a window of the message rather than the whole of it.
	Truncated bool `json:"truncated"`
}

func (v WikiHitBlock) MarshalJSON() ([]byte, error) {
	type plain WikiHitBlock
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *WikiHitBlock) UnmarshalJSON(data []byte) error {
	type plain WikiHitBlock
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// WikiHitTranscript is the matching passages of one indexed transcript.
type WikiHitTranscript struct {
	Blocks []WikiHitBlock `json:"blocks"`
	// OmittedAfter counts messages after the last block that no group
	// covered.
	OmittedAfter int `json:"omitted_after"`
}

func (v WikiHitTranscript) MarshalJSON() ([]byte, error) {
	type plain WikiHitTranscript
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *WikiHitTranscript) UnmarshalJSON(data []byte) error {
	type plain WikiHitTranscript
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// WikiSessionStatus is what one indexed session is, as far as continuing it
// is concerned.
type WikiSessionStatus string

const (
	// WikiSessionStatusMine: a Mjolnir session this daemon still has a
	// record of.
	WikiSessionStatusMine WikiSessionStatus = "mine"
	// WikiSessionStatusArchived: a Mjolnir session whose record the archive
	// job destroyed; only the indexed transcript is left.
	WikiSessionStatusArchived WikiSessionStatus = "archived"
	// WikiSessionStatusNative: another tool's session, which Mjolnir would
	// have to import.
	WikiSessionStatusNative WikiSessionStatus = "native"
)

func (s *WikiSessionStatus) UnmarshalText(text []byte) error {
	switch value := WikiSessionStatus(text); value {
	case WikiSessionStatusMine, WikiSessionStatusArchived, WikiSessionStatusNative:
		*s = value
		return nil
	}
	return wiretypes.DaemonUnknownVariant(string(text), []string{"mine", "archived", "native"})
}

// WikiSessionInfo is one row of the history index, with what Mjolnir
// knows about it.
//
// This is what `mj resume --wiki` branches on and what `mj sessions
// --session` reports when the id names no Mjolnir session.
type WikiSessionInfo struct {
	// WikiID is the history index id of the row.
	WikiID string `json:"wiki_id"`
	// Tool is the tool that produced the session, as SessionWiki names it.
	Tool string `json:"tool"`
	// Path is the transcript path the index stores for the row.
	Path   string            `json:"path"`
	Status WikiSessionStatus `json:"status"`
	// MjolnirSessionID is the Mjolnir session id, for a row Mjolnir itself
	// published.
	MjolnirSessionID *string `json:"mjolnir_session_id"`
	// ProfileID is the profile the session last ran under, from the index's
	// own tags.
	ProfileID *string `json:"profile_id"`
	// TargetTemplateID is the target template the session ran on, from the
	// index's own tags.
	TargetTemplateID *string `json:"target_template_id"`
	// Harness is the harness that drove the session, from the tags for a
	// Mjolnir row and from the tool name for a native one.
	Harness *core.HarnessKind `json:"harness"`
	Title   string            `json:"title"`
	Project string            `json:"project"`
	// NothingToRestore is set for an archived Mjolnir row whose transcript
	// holds no prompt, which `mj resume --wiki` has nothing to restore from.
	// Sent only when set, so a daemon that predates it and a client that
	// predates it both read every other row unchanged.
	NothingToRestore bool `json:"nothing_to_restore,omitempty" serde:"default"`
}

func (v WikiSessionInfo) MarshalJSON() ([]byte, error) {
	type plain WikiSessionInfo
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *WikiSessionInfo) UnmarshalJSON(data []byte) error {
	type plain WikiSessionInfo
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// WikiRestoreRequest starts a new session carrying a compacted hand-off from
// an archived one.
type WikiRestoreRequest struct {
	// WikiID is the history index session id to restore from.
	WikiID           string `json:"wiki_id"`
	WorkspaceID      string `json:"workspace_id"`
	ProfileID        string `json:"profile_id"`
	TargetTemplateID string `json:"target_template_id"`
	// ProjectDirectory is where the new session opens. Nil takes the project
	// the archived session ran in, when that directory still exists.
	ProjectDirectory *string                `json:"project_directory" serde:"default"`
	AdditionalMounts []core.AdditionalMount `json:"additional_mounts" serde:"default"`
	// ResourceAllocation is nil for none (Rust's Option).
	ResourceAllocation core.SessionResourceAllocation `json:"resource_allocation" serde:"default"`
}

func (v WikiRestoreRequest) MarshalJSON() ([]byte, error) {
	type plain WikiRestoreRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *WikiRestoreRequest) UnmarshalJSON(data []byte) error {
	type plain WikiRestoreRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// DashboardStartup is what the terminal dashboard reads from the store before
// it takes the terminal. The daemon assembles it, so a client never opens the
// store, which may live in a container volume the client cannot reach.
type DashboardStartup struct {
	// Runtime is the snapshot and cursor from which the runtime feed
	// continues.
	Runtime             wiretypes.RuntimeBootstrap         `json:"runtime"`
	Metadata            StoredSessionMetadata              `json:"metadata"`
	PaneSizes           map[string]core.PaneSizes          `json:"pane_sizes"`
	ConversationLayouts map[string]core.ConversationLayout `json:"conversation_layouts"`
	QueuedPrompts       map[string][]core.QueuedPrompt     `json:"queued_prompts"`
}

func (v DashboardStartup) MarshalJSON() ([]byte, error) {
	type plain DashboardStartup
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *DashboardStartup) UnmarshalJSON(data []byte) error {
	type plain DashboardStartup
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// WorkspaceLayouts is the stored per-workspace layouts, keyed by workspace id.
type WorkspaceLayouts struct {
	PaneSizes           map[string]core.PaneSizes          `json:"pane_sizes"`
	ConversationLayouts map[string]core.ConversationLayout `json:"conversation_layouts"`
}

func (v WorkspaceLayouts) MarshalJSON() ([]byte, error) {
	type plain WorkspaceLayouts
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *WorkspaceLayouts) UnmarshalJSON(data []byte) error {
	type plain WorkspaceLayouts
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// StoreRevision orders committed snapshots across daemon restarts.
// A zero generation means an older daemon supplied no revision.
type StoreRevision struct {
	Generation, Sequence uint64
}

// StoredSessionMetadata is the store-wide metadata the dashboard keeps beside
// its session rows.
type StoredSessionMetadata struct {
	Revision       StoreRevision                                    `json:"-"`
	MountHistory   core.SnapshotMap[string, []string]               `json:"mount_history"`
	ContainerSizes core.SnapshotMap[string, core.HostContainerSize] `json:"container_sizes"`
}

func (v StoredSessionMetadata) MarshalJSON() ([]byte, error) {
	type plain StoredSessionMetadata
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *StoredSessionMetadata) UnmarshalJSON(data []byte) error {
	type plain StoredSessionMetadata
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// RuntimeSessionViewFromManaged is the runtime feed's view of a managed
// session.
func RuntimeSessionViewFromManaged(sessionID string, view ManagedSessionView) wiretypes.RuntimeSessionView {
	result := wiretypes.RuntimeSessionView{
		SessionID:        sessionID,
		Attention:        view.Attention,
		PolicyConfigKeys: []string{},
		Connected:        view.Connected,
		Error:            view.Error,
	}
	if snapshot := view.Snapshot; snapshot != nil {
		operational := snapshot.Operational
		result.ProjectionOrdinal = snapshot.Materialized.AppliedEventOrdinal
		result.ProjectionDigest = snapshot.Materialized.AppliedEventDigest
		result.Operational = &operational
		result.OperationalArrivedAtMs = snapshot.OperationalArrivedAtMs
		result.LatestCredentialSyncSignal = snapshot.LatestCredentialSyncSignal
	}
	return result
}

type ResumeSessionRequest struct {
	SessionID        string                  `json:"session_id"`
	WorkspaceID      string                  `json:"workspace_id"`
	ProfileID        string                  `json:"profile_id"`
	TargetTemplateID string                  `json:"target_template_id"`
	AdditionalMounts *[]core.AdditionalMount `json:"additional_mounts"`
	// ResourceAllocation is nil for none (Rust's Option).
	ResourceAllocation  core.SessionResourceAllocation      `json:"resource_allocation" serde:"default"`
	DiscardQueue        bool                                `json:"discard_queue"`
	RepositoryPreflight *core.ResumeRepositorySourceReceipt `json:"repository_preflight"`
	// ProjectDirectory is an existing directory on the session's target to
	// resume an attached session in when its recorded directory is confirmed
	// missing. Nil for every other Resume.
	ProjectDirectory        *string `json:"project_directory,omitempty"`
	RestoreUncommittedEdits bool    `json:"restore_uncommitted_edits,omitempty"`
}

func (v ResumeSessionRequest) MarshalJSON() ([]byte, error) {
	type plain ResumeSessionRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *ResumeSessionRequest) UnmarshalJSON(data []byte) error {
	type plain ResumeSessionRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// SessionLifecycleRequest is a lifecycle mutation whose execution belongs to
// the daemon after acceptance. Adjacently tagged by "operation" with its
// fields under "options", in snake_case.
//
//sumtype:decl
type SessionLifecycleRequest interface {
	isSessionLifecycleRequest()
}

type SessionLifecycleRequestSuspend struct {
	SessionID           string              `json:"session_id"`
	Interrupt           bool                `json:"interrupt,omitempty"`
	DiscardUntracked    core.DiscardConsent `json:"discard_untracked" serde:"default"`
	AbortOperations     core.DiscardConsent `json:"abort_operations" serde:"default"`
	WithoutCheckpoint   bool                `json:"without_checkpoint" serde:"default"`
	ConfirmNoCheckpoint bool                `json:"confirm_no_checkpoint,omitempty"`
	HistoryOnly         bool                `json:"history_only,omitempty"`
}

type SessionLifecycleRequestRestart struct {
	SessionID                      string `json:"session_id"`
	AcknowledgeContainerRecreation bool   `json:"acknowledge_container_recreation"`
}

type SessionLifecycleRequestResume struct {
	Request ResumeSessionRequest
}

type SessionLifecycleRequestMove struct {
	Request core.MoveSessionRequest
}

type SessionLifecycleRequestDestroyStopped struct {
	SessionID string `json:"session_id"`
}

type SessionLifecycleRequestForceDestroy struct {
	SessionID string `json:"session_id"`
}

func (SessionLifecycleRequestSuspend) isSessionLifecycleRequest()        {}
func (SessionLifecycleRequestRestart) isSessionLifecycleRequest()        {}
func (SessionLifecycleRequestResume) isSessionLifecycleRequest()         {}
func (SessionLifecycleRequestMove) isSessionLifecycleRequest()           {}
func (SessionLifecycleRequestDestroyStopped) isSessionLifecycleRequest() {}
func (SessionLifecycleRequestForceDestroy) isSessionLifecycleRequest()   {}

func (v SessionLifecycleRequestSuspend) MarshalJSON() ([]byte, error) {
	type plain SessionLifecycleRequestSuspend
	return wiretypes.DaemonAdjacentStruct("operation", "options", "suspend", plain(v))
}

func (v SessionLifecycleRequestRestart) MarshalJSON() ([]byte, error) {
	type plain SessionLifecycleRequestRestart
	return wiretypes.DaemonAdjacentStruct("operation", "options", "restart", plain(v))
}

func (v SessionLifecycleRequestResume) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentValue("operation", "options", "resume", v.Request)
}

func (v SessionLifecycleRequestMove) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentValue("operation", "options", "move", v.Request)
}

func (v SessionLifecycleRequestDestroyStopped) MarshalJSON() ([]byte, error) {
	type plain SessionLifecycleRequestDestroyStopped
	return wiretypes.DaemonAdjacentStruct("operation", "options", "destroy_stopped", plain(v))
}

func (v SessionLifecycleRequestForceDestroy) MarshalJSON() ([]byte, error) {
	type plain SessionLifecycleRequestForceDestroy
	return wiretypes.DaemonAdjacentStruct("operation", "options", "force_destroy", plain(v))
}

// UnmarshalSessionLifecycleRequestJSON decodes a SessionLifecycleRequest by
// its "operation" tag.
func UnmarshalSessionLifecycleRequestJSON(data []byte) (SessionLifecycleRequest, error) {
	name, body, err := wiretypes.DaemonSplitAdjacent(data, "operation", "options")
	if err != nil {
		return nil, err
	}
	switch name {
	case "suspend":
		return wiretypes.DaemonStructVariant[SessionLifecycleRequestSuspend, SessionLifecycleRequest](body, "options")
	case "restart":
		return wiretypes.DaemonStructVariant[SessionLifecycleRequestRestart, SessionLifecycleRequest](body, "options")
	case "resume":
		var v SessionLifecycleRequestResume
		if err := wiretypes.DaemonDecodeRequired(body, "options", &v.Request); err != nil {
			return nil, err
		}
		return v, nil
	case "move":
		var v SessionLifecycleRequestMove
		if err := wiretypes.DaemonDecodeRequired(body, "options", &v.Request); err != nil {
			return nil, err
		}
		return v, nil
	case "destroy_stopped":
		return wiretypes.DaemonStructVariant[SessionLifecycleRequestDestroyStopped, SessionLifecycleRequest](body, "options")
	case "force_destroy":
		return wiretypes.DaemonStructVariant[SessionLifecycleRequestForceDestroy, SessionLifecycleRequest](body, "options")
	}
	return nil, wiretypes.DaemonUnknownVariant(name, []string{"suspend", "restart", "resume", "move",
		"destroy_stopped", "force_destroy"})
}

// SessionLifecycleRequestSessionID is the session the request acts on.
func SessionLifecycleRequestSessionID(request SessionLifecycleRequest) string {
	switch v := request.(type) {
	case SessionLifecycleRequestSuspend:
		return v.SessionID
	case SessionLifecycleRequestRestart:
		return v.SessionID
	case SessionLifecycleRequestDestroyStopped:
		return v.SessionID
	case SessionLifecycleRequestForceDestroy:
		return v.SessionID
	case SessionLifecycleRequestResume:
		return v.Request.SessionID
	case SessionLifecycleRequestMove:
		return v.Request.Preparation.Selection.SessionID
	}
	panic(fmt.Sprintf("unknown SessionLifecycleRequest %T", request))
}

// LifecycleAdmissionUnconfirmed: a lost acceptance reply never proves that
// the daemon refused this mutation.
type LifecycleAdmissionUnconfirmed struct {
	SessionID string
}

func (e LifecycleAdmissionUnconfirmed) Error() string {
	return fmt.Sprintf("Could not confirm daemon acceptance for session %s; inspect session status before retrying", e.SessionID)
}

// LifecycleObservationUnavailable: observation was lost; this says nothing
// about the mutation's outcome.
type LifecycleObservationUnavailable struct {
	Receipt LifecycleReceipt
}

func (e LifecycleObservationUnavailable) Error() string {
	return fmt.Sprintf("Observation of operation %s for session %s is unavailable; inspect session status for its current state",
		e.Receipt.OperationID, e.Receipt.SessionID)
}

// LifecycleReceipt identifies the admitted operation, independently of later
// work on its session.
type LifecycleReceipt struct {
	SessionID   string `json:"session_id"`
	OperationID string `json:"operation_id"`
}

func (v LifecycleReceipt) MarshalJSON() ([]byte, error) {
	type plain LifecycleReceipt
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *LifecycleReceipt) UnmarshalJSON(data []byte) error {
	type plain LifecycleReceipt
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type CreateSessionRequest struct {
	// DirectoryLaunch binds a controller checkout to isolated placement.
	// A target changed to bare must never interpret this path on another host.
	DirectoryLaunch bool `json:"directory_launch,omitempty" serde:"default"`
	// DiscoveredSource is the controller checkout's sanitized remote for
	// HTTP directory launches. Terminal launches use the local checkout.
	DiscoveredSource string `json:"-"`
	// RememberLaunchChoices allows this interactive launch to seed later
	// new-session forms.
	RememberLaunchChoices bool `json:"remember_launch_choices,omitempty" serde:"default"`
	// RememberContainerSize saves this session's container size as the
	// default for its physical host. Independent of the broader interactive
	// launch preferences.
	RememberContainerSize bool  `json:"remember_container_size,omitempty" serde:"default"`
	CreateManagedWorktree *bool `json:"create_managed_worktree" serde:"default"`
	// ManagedWorktreeWhenAvailable asks for a managed worktree when the
	// project folder can have one, and for the folder itself when it has no
	// Git commit. Registration decides from its own reading of the folder and
	// records the answer as CreateManagedWorktree. Requires a bare target and
	// no CreateManagedWorktree.
	ManagedWorktreeWhenAvailable bool `json:"managed_worktree_when_available,omitempty" serde:"default"`
	// At is the full commit object ID to start the workspace at: an exact
	// checkout of the bundle's primary repository, or of a bare target's
	// managed clone, detached unless Branch is given.
	At *string `json:"at,omitempty" serde:"default"`
	// Branch: with At, the new branch created there; otherwise the existing
	// branch to check out in a new isolated workspace.
	Branch *string `json:"branch,omitempty" serde:"default"`
	// Base is the diff base, when it is not At. Without At, also the starting
	// revision for a raw managed worktree.
	Base *string `json:"base,omitempty" serde:"default"`
	// NoLaterHistory: with At, start the workspace with At, Base and their
	// ancestors only: no `origin` remote, remote-tracking refs, tags, or
	// clone-cache objects. Base must then be a full commit object ID, and the
	// bundle must hold one repository. Resume and Move keep this limit: the
	// workspace gets back only that history and the session's own work.
	NoLaterHistory bool `json:"no_later_history,omitempty" serde:"default"`
	// Subagents: omitted uses the selected profile's subagent setting. Also
	// read under its old name, `mjolnir_subagents`, through
	// core.DeserializeOptionalPolicy.
	Subagents    *core.SubagentPolicy `json:"subagents" serde:"default"`
	OracleChoice *core.SubagentChoice `json:"oracle_choice,omitempty" serde:"default"`
	// Review: omitted (nil) follows `[review]`.
	Review core.SessionReview `json:"review,omitempty" serde:"default"`
	// NoProjectMemory starts the session with no project memory. See
	// core.SessionRecord.NoProjectMemory.
	NoProjectMemory bool `json:"no_project_memory,omitempty" serde:"default"`
	// NoGithubEvents excludes this session from GitHub watcher delivery
	// targets. See core.SessionRecord.NoGithubEvents.
	NoGithubEvents bool `json:"no_github_events,omitempty" serde:"default"`
	// NoGithubCredentials withholds GitHub credentials; inherited by
	// children.
	NoGithubCredentials bool `json:"no_github_credentials,omitempty" serde:"default"`
	// NotificationsIgnored starts with notifications ignored; see
	// core.SessionRecord.NotificationsIgnored.
	NotificationsIgnored bool `json:"notifications_ignored,omitempty" serde:"default"`
	// WorkCompleteIgnored starts with answers and work completions ignored
	// in Decisions; see core.SessionRecord.WorkCompleteIgnored.
	WorkCompleteIgnored bool    `json:"work_complete_ignored,omitempty" serde:"default"`
	InitialPrompt       *string `json:"initial_prompt" serde:"default"`
	WorkspaceID         string  `json:"workspace_id"`
	ProfileID           string  `json:"profile_id"`
	// Provider: when ProfileID is empty and this is set, load-balance across
	// enabled profiles belonging to this provider instead of
	// `[[subagents.primary]]`. A named profile with a provider keeps that
	// automatic selection pinned; creation still validates its target
	// eligibility and accounts for its placement. Nil is none.
	Provider core.QuotaProvider `json:"provider,omitempty"`
	// ProviderOfProfile is decided once at admission. The daemon resolves the
	// source profile's provider through the same configuration path and draws
	// from that pool as for Provider. If it cannot start a session, it widens
	// to weaker delegation, then any enabled profile, with one combined notice.
	// Mid-create configuration consistency is the same as Provider (#1970).
	ProviderOfProfile *string                `json:"provider_of_profile,omitempty" serde:"default"`
	BundleID          string                 `json:"bundle_id"`
	ProjectDirectory  *string                `json:"project_directory"`
	TargetTemplateID  string                 `json:"target_template_id"`
	AdditionalMounts  []core.AdditionalMount `json:"additional_mounts"`
	// ResourceAllocation is nil for none (Rust's Option).
	ResourceAllocation   core.SessionResourceAllocation `json:"resource_allocation" serde:"default"`
	Title                string                         `json:"title"`
	SessionTitleOverride *string                        `json:"session_title_override"`
}

func (v CreateSessionRequest) MarshalJSON() ([]byte, error) {
	type plain CreateSessionRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

// UnmarshalJSON reads the request as serde does, including the
// `mjolnir_subagents` alias and core.DeserializeOptionalPolicy for
// Subagents.
func (v *CreateSessionRequest) UnmarshalJSON(data []byte) error {
	members, err := wiretypes.DaemonObject(data)
	if err != nil {
		return err
	}
	raw, present := members["subagents"]
	if alias, aliased := members["mjolnir_subagents"]; aliased {
		if present {
			return errors.New("duplicate field `subagents`")
		}
		raw, present = alias, true
		delete(members, "mjolnir_subagents")
	}
	delete(members, "subagents")
	rest, err := json.Marshal(members)
	if err != nil {
		return err
	}
	type plain CreateSessionRequest
	var decoded plain
	if err := wiretypes.DaemonDecodeStruct(rest, &decoded, true); err != nil {
		return err
	}
	if present {
		if decoded.Subagents, err = core.DeserializeOptionalPolicy(raw); err != nil {
			return err
		}
	}
	*v = CreateSessionRequest(decoded)
	return nil
}

type RegisteredSession struct {
	ProjectNoticeWords      *l10n.Message                                         `json:"-"`
	Session                 core.SessionRecord                                    `json:"session"`
	RememberedContainerSize *wiretypes.DaemonPair[string, core.HostContainerSize] `json:"remembered_container_size"`
}

func (v RegisteredSession) MarshalJSON() ([]byte, error) {
	type plain RegisteredSession
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *RegisteredSession) UnmarshalJSON(data []byte) error {
	type plain RegisteredSession
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// GitIdentity is the commit author in the daemon host's Git configuration.
// Sessions on the host use it directly and container sessions inherit it, so
// without both parts no session can commit.
type GitIdentity struct {
	Name  *string `json:"name"`
	Email *string `json:"email"`
	// PerDirectory: the global configuration picks an identity per directory
	// with `includeIf`, which only applies inside a repository. Writing a
	// plain identity would override those choices, so it is not offered.
	PerDirectory bool `json:"per_directory" serde:"default"`
}

func (v GitIdentity) MarshalJSON() ([]byte, error) {
	type plain GitIdentity
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *GitIdentity) UnmarshalJSON(data []byte) error {
	type plain GitIdentity
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

func (g GitIdentity) IsComplete() bool {
	return g.Name != nil && g.Email != nil
}

// NeedsSetup reports whether a surface should offer to set the identity.
func (g GitIdentity) NeedsSetup() bool {
	return !g.IsComplete() && !g.PerDirectory
}

type DraftPreview struct {
	ID           string  `json:"id"`
	SessionID    *string `json:"session_id"`
	SessionTitle *string `json:"session_title"`
	Preview      string  `json:"preview"`
	Source       string  `json:"source"`
	OwnerPid     *uint32 `json:"owner_pid"`
	SavedAt      string  `json:"saved_at"`
}

func (v DraftPreview) MarshalJSON() ([]byte, error) {
	type plain DraftPreview
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *DraftPreview) UnmarshalJSON(data []byte) error {
	type plain DraftPreview
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// WorkspaceDrafts is one workspace's detached drafts, with bounded previews.
type WorkspaceDrafts struct {
	WorkspaceID string         `json:"workspace_id"`
	Drafts      []DraftPreview `json:"drafts"`
}

func (v WorkspaceDrafts) MarshalJSON() ([]byte, error) {
	type plain WorkspaceDrafts
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *WorkspaceDrafts) UnmarshalJSON(data []byte) error {
	type plain WorkspaceDrafts
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type RecoveryAdoptionRequest struct {
	SessionID string `json:"session_id"`
	TargetID  string `json:"target_id"`
	// Resource is the worker's core.RecoveryCandidate.Resource, needed only
	// when the session has more than one worker on the target.
	Resource     *string `json:"resource,omitempty"`
	Profile      *string `json:"profile"`
	Bundle       *string `json:"bundle"`
	AllInstances bool    `json:"all_instances"`
}

func (v RecoveryAdoptionRequest) MarshalJSON() ([]byte, error) {
	type plain RecoveryAdoptionRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *RecoveryAdoptionRequest) UnmarshalJSON(data []byte) error {
	type plain RecoveryAdoptionRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

// RecoveryAdoptionProgress is what an adoption reports while it runs. A
// sealed interface over RecoveryAdoptionProgressWaiting and
// RecoveryAdoptionProgressInstalled.
//
//sumtype:decl
type RecoveryAdoptionProgress interface {
	isRecoveryAdoptionProgress()
}

type RecoveryAdoptionProgressWaiting struct {
	Blockers       []string
	DestroyCommand *string
}

type RecoveryAdoptionProgressInstalled struct {
	SessionID        string
	GuessedWorkspace string
}

func (RecoveryAdoptionProgressWaiting) isRecoveryAdoptionProgress()   {}
func (RecoveryAdoptionProgressInstalled) isRecoveryAdoptionProgress() {}

// DaemonAction is a request a client sends the daemon. Adjacently tagged by
// "action" with its fields under "arguments", in snake_case.
//
// Ping, Status, and Stop form the frozen management subset: their wire
// encoding — together with RequestEnvelope, ResponseEnvelope, DaemonStatus,
// and WebViewerStatus — must never change shape, because clients and daemons
// of *any* protocol version rely on them to identify, stop, and replace each
// other. PrepareUpgrade and its Done / UpgradePending replies are also frozen
// from protocol 33 onward: they drain accepted work before closing admission
// atomically. Every other action may change freely behind a ProtocolVersion
// bump.
//
//sumtype:decl
type DaemonAction interface {
	isDaemonAction()
}

type DaemonActionProveIdentity struct {
	Nonce string `json:"nonce"`
}

type DaemonActionPing struct{}

// DaemonActionPrepareUpgrade is the frozen upgrade handshake, available from daemon protocol 33
// onward. Busy replies leave every operation and control channel running.
type DaemonActionPrepareUpgrade struct{}

// DaemonActionUpgradeBlockers names the daemon-owned work that is currently holding an
// automatic handoff open, for the CLI's wait notice.
//
// Added after protocol 33, so it is not part of the frozen management
// subset. A daemon that predates it cannot deserialize the frame: it fails
// the request and closes the connection. Callers must therefore treat any
// failure, including a dropped connection or an error frame, as "unknown"
// and say nothing about what the upgrade is waiting for.
type DaemonActionUpgradeBlockers struct{}

// DaemonActionLaunchIdentity is the launch ID of this daemon, if it has an
// exit waiter. Older daemons may close the connection on this unknown
// request; callers must reconnect.
type DaemonActionLaunchIdentity struct{}

// DaemonActionIdentity is this daemon's per-start identity, build and placement. Added
// after protocol 74, so it is deliberately not part of the frozen management
// subset: a client asks only a daemon of its own protocol.
type DaemonActionIdentity struct{}

type DaemonActionStatus struct{}

type DaemonActionStop struct{}

func (DaemonActionProveIdentity) isDaemonAction()   {}
func (DaemonActionPing) isDaemonAction()            {}
func (DaemonActionPrepareUpgrade) isDaemonAction()  {}
func (DaemonActionUpgradeBlockers) isDaemonAction() {}
func (DaemonActionLaunchIdentity) isDaemonAction()  {}
func (DaemonActionIdentity) isDaemonAction()        {}
func (DaemonActionStatus) isDaemonAction()          {}
func (DaemonActionStop) isDaemonAction()            {}

func (v DaemonActionProveIdentity) MarshalJSON() ([]byte, error) {
	type plain DaemonActionProveIdentity
	return wiretypes.DaemonAdjacentStruct("action", "arguments", "prove_identity", plain(v))
}

func (DaemonActionPing) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentJSON("action", "arguments", "ping", nil)
}

func (DaemonActionPrepareUpgrade) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentJSON("action", "arguments", "prepare_upgrade", nil)
}

func (DaemonActionUpgradeBlockers) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentJSON("action", "arguments", "upgrade_blockers", nil)
}

func (DaemonActionLaunchIdentity) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentJSON("action", "arguments", "launch_identity", nil)
}

func (DaemonActionIdentity) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentJSON("action", "arguments", "identity", nil)
}

func (DaemonActionStatus) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentJSON("action", "arguments", "status", nil)
}

func (DaemonActionStop) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentJSON("action", "arguments", "stop", nil)
}

// daemonactionVariantNames lists the wire names in declaration order, for
// unknown-variant errors.
var daemonActionVariantNames = []string{
	"prove_identity",
	"ping",
	"prepare_upgrade",
	"upgrade_blockers",
	"launch_identity",
	"identity",
	"status",
	"stop",
}

// UnmarshalDaemonActionJSON decodes a DaemonAction by its "action" tag, with its
// fields under "arguments".
func UnmarshalDaemonActionJSON(data []byte) (DaemonAction, error) {
	name, body, err := wiretypes.DaemonSplitAdjacent(data, "action", "arguments")
	if err != nil {
		return nil, err
	}
	switch name {
	case "prove_identity":
		return wiretypes.DaemonStructVariant[DaemonActionProveIdentity, DaemonAction](body, "arguments")
	case "ping":
		return DaemonActionPing{}, nil
	case "prepare_upgrade":
		return DaemonActionPrepareUpgrade{}, nil
	case "upgrade_blockers":
		return DaemonActionUpgradeBlockers{}, nil
	case "launch_identity":
		return DaemonActionLaunchIdentity{}, nil
	case "identity":
		return DaemonActionIdentity{}, nil
	case "status":
		return DaemonActionStatus{}, nil
	case "stop":
		return DaemonActionStop{}, nil
	}
	return nil, wiretypes.DaemonUnknownVariant(name, daemonActionVariantNames)
}

type RequestEnvelope struct {
	ProtocolVersion uint32       `json:"protocol_version"`
	RequestID       uint64       `json:"request_id"`
	Token           string       `json:"token"`
	Action          DaemonAction `json:"action"`
}

func (v RequestEnvelope) MarshalJSON() ([]byte, error) {
	type plain RequestEnvelope
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *RequestEnvelope) UnmarshalJSON(data []byte) error {
	type plain RequestEnvelope
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// DaemonRefusal: the daemon answered a request with an error. Unlike a lost
// connection, this is a complete round trip: the daemon read the request and
// said why it did not carry it out.
type DaemonRefusal struct {
	Message string
	// Code names the refusal's reason when the daemon gave one.
	Code string
	// Final marks a refusal that the same request cannot get past.
	Final bool
}

func (e DaemonRefusal) Error() string { return e.Message }

// DeliveryUnconfirmedCode is the code of a daemon answer for a submission
// whose delivery the daemon itself could not confirm.
const DeliveryUnconfirmedCode = "delivery_unconfirmed"

// ElicitationNotPendingCode is the code of the refusal of an answer to an
// elicitation that had already ended on the worker: answered elsewhere,
// withdrawn, or expired.
const ElicitationNotPendingCode = "elicitation_not_pending"

// IsElicitationNotPending is whether err, from a session handle of either
// kind, says the answered elicitation had already ended: the daemon's own
// handle returns the refusal, a client's the HTTP answer that carries its code.
func IsElicitationNotPending(err error) bool {
	if refusal, ok := core.RefusalOf(err); ok {
		code, _ := refusal.Code()
		return code == ElicitationNotPendingCode
	}
	var failure *HttpApiError
	return errors.As(err, &failure) && failure.Code != nil && *failure.Code == ElicitationNotPendingCode
}

// IsWorkspaceLaunchRefusal reports whether the selected harness cannot open the workspace.
func IsWorkspaceLaunchRefusal(err error) bool {
	if refusal, ok := core.RefusalOf(err); ok {
		code, _ := refusal.Code()
		return code == core.WorkspaceLaunchRefusedCode
	}
	var failure *HttpApiError
	var refused DaemonRefusal
	return (errors.As(err, &failure) && failure.Code != nil && *failure.Code == core.WorkspaceLaunchRefusedCode) ||
		(errors.As(err, &refused) && refused.Code == core.WorkspaceLaunchRefusedCode)
}

// IsFinalRefusal is whether err, from a daemon handle of either kind, is a
// refusal that the same request cannot get past, so nothing offers to send it
// again: the daemon's own handle returns the refusal, a client's the HTTP
// answer that marks it final, as it is or read as a DaemonRefusal.
func IsFinalRefusal(err error) bool {
	if refusal, ok := core.RefusalOf(err); ok {
		return refusal.IsFinal()
	}
	var failure *HttpApiError
	var refused DaemonRefusal
	return (errors.As(err, &failure) && failure.Final) || (errors.As(err, &refused) && refused.Final)
}

// IsConfirmedRefusal is whether err is a refusal (RefusalText): HTTP clients
// retain the typed response status, in-process refusals retain core.Refusal.
// Neither is an unconfirmed save.
func IsConfirmedRefusal(err error) bool {
	_, refused := RefusalText(err)
	return refused
}

// RefusalText is the sentence of the refusal err carries, written for the
// person who asked: the daemon's answer without its HTTP status, already in
// the client's language, or an in-process refusal in this process's language.
// refused is false for any other failure, which the caller reports as its own.
func RefusalText(err error) (text string, refused bool) {
	if refusal, ok := core.RefusalOf(err); ok {
		return refusal.MessageIn(l10n.Current()), true
	}
	var response *HttpApiError
	if errors.As(err, &response) && (response.Status >= http.StatusBadRequest && response.Status < http.StatusInternalServerError) && (response.Code == nil || *response.Code != DeliveryUnconfirmedCode) {
		if strings.TrimSpace(response.Message) == "" {
			return response.Error(), true
		}
		return response.Message, true
	}
	return "", false
}

// FailureText is err as text for the person: a refusal as the daemon wrote
// it (RefusalText), any other failure as err.Error().
func FailureText(err error) string {
	if refusal, refused := RefusalText(err); refused {
		return refusal
	}
	return err.Error()
}

// FailureCodeOf is the code a daemon answer carries for err: the fact the
// client decides by, so the answer's words are free to change.
func FailureCodeOf(err error) *string {
	if !errors.As(err, new(DeliveryUnconfirmed)) {
		return nil
	}
	code := DeliveryUnconfirmedCode
	return &code
}

// refusalOf is the refusal for a failed HTTP answer, with its code.
func refusalOf(failure *HttpApiError) DaemonRefusal {
	refusal := DaemonRefusal{Message: failure.Message, Final: failure.Final}
	if failure.Code != nil {
		refusal.Code = *failure.Code
	}
	return refusal
}

// DeliveryUnconfirmed reports whether the daemon itself could not confirm
// delivery: the answer's code says so, never its words.
func (e DaemonRefusal) DeliveryUnconfirmed() bool {
	return e.Code == DeliveryUnconfirmedCode
}

// DaemonTransportLost: the connection to the daemon dropped after the request
// was sent and before an answer arrived. The daemon may or may not have acted
// on it, so only a read-only request may be repeated on that evidence.
// Failing to connect, a protocol mismatch and a refusal are different errors
// and never carry this.
type DaemonTransportLost struct{}

func (DaemonTransportLost) Error() string {
	return "lost the daemon connection before it answered"
}

// transportLost marks a failure of the established stream as a lost
// transport. An error that did not come from the socket (an oversized frame,
// an undecodable reply) stays as it is.
func transportLost(err error) error {
	if err == nil || !daemonIsIOError(err) {
		return err
	}
	return fmt.Errorf("%w: %w", DaemonTransportLost{}, err)
}

// daemonIsIOError is Rust's `error.chain().any(|cause| cause.is::<std::io::Error>())`:
// whether the failure came from the socket.
func daemonIsIOError(err error) bool {
	var netError net.Error
	var syscallError *os.SyscallError
	var pathError *fs.PathError
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.As(err, &netError) || errors.As(err, &syscallError) || errors.As(err, &pathError)
}

type ResponseEnvelope struct {
	ProtocolVersion uint32 `json:"protocol_version"`
	RequestID       uint64 `json:"request_id"`
	// Result is the reply, or the daemon's refusal text.
	Result DaemonResult[DaemonReply] `json:"result"`
	// FailureCode names the reason of a failed Result for a client that
	// decides by it (DeliveryUnconfirmedCode). Written only to a client of
	// FailureCodeProtocol or later.
	FailureCode *string `json:"failure_code,omitempty"`
}

func (v ResponseEnvelope) MarshalJSON() ([]byte, error) {
	type plain ResponseEnvelope
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *ResponseEnvelope) UnmarshalJSON(data []byte) error {
	type plain ResponseEnvelope
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// DaemonReply is the daemon's answer to one DaemonAction. Adjacently tagged
// by "reply" with its value under "value", in snake_case.
//
//sumtype:decl
type DaemonReply interface {
	isDaemonReply()
}

type DaemonReplyIdentityProof struct {
	// Mac is a JSON array of numbers, as serde writes a Vec<u8>.
	Mac []byte `json:"mac"`
}

type DaemonReplyPong struct{}

type DaemonReplyUpgradePending struct{}

// DaemonReplyUpgradeBlockers labels the work holding an automatic handoff open, empty when
// nothing is. It answers DaemonActionUpgradeBlockers.
type DaemonReplyUpgradeBlockers struct {
	Blockers []string
}

// DaemonReplyLaunchIdentity is the daemon's launch ID, nil when it has no
// exit waiter. It answers DaemonActionLaunchIdentity.
type DaemonReplyLaunchIdentity struct {
	ID *string
}

type DaemonReplyIdentity struct {
	Identity DaemonIdentity
}

type DaemonReplyStatus struct {
	Status DaemonStatus
}

type DaemonReplyDone struct{}

func (DaemonReplyIdentityProof) isDaemonReply()   {}
func (DaemonReplyPong) isDaemonReply()            {}
func (DaemonReplyUpgradePending) isDaemonReply()  {}
func (DaemonReplyUpgradeBlockers) isDaemonReply() {}
func (DaemonReplyLaunchIdentity) isDaemonReply()  {}
func (DaemonReplyIdentity) isDaemonReply()        {}
func (DaemonReplyStatus) isDaemonReply()          {}
func (DaemonReplyDone) isDaemonReply()            {}

func (DaemonReplyPong) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentJSON("reply", "value", "pong", nil)
}

func (DaemonReplyUpgradePending) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentJSON("reply", "value", "upgrade_pending", nil)
}

func (v DaemonReplyUpgradeBlockers) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentValue("reply", "value", "upgrade_blockers", v.Blockers)
}

func (v DaemonReplyLaunchIdentity) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentValue("reply", "value", "launch_identity", v.ID)
}

func (v DaemonReplyIdentity) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentValue("reply", "value", "identity", v.Identity)
}

func (v DaemonReplyStatus) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentValue("reply", "value", "status", v.Status)
}

func (DaemonReplyDone) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonAdjacentJSON("reply", "value", "done", nil)
}

// daemonreplyVariantNames lists the wire names in declaration order, for
// unknown-variant errors.
var daemonReplyVariantNames = []string{
	"identity_proof",
	"pong",
	"upgrade_pending",
	"upgrade_blockers",
	"launch_identity",
	"identity",
	"status",
	"done",
}

// UnmarshalDaemonReplyJSON decodes a DaemonReply by its "reply" tag, with its
// fields under "value".
func UnmarshalDaemonReplyJSON(data []byte) (DaemonReply, error) {
	name, body, err := wiretypes.DaemonSplitAdjacent(data, "reply", "value")
	if err != nil {
		return nil, err
	}
	switch name {
	case "identity_proof":
		return decodeDaemonReplyIdentityProof(body)
	case "pong":
		return DaemonReplyPong{}, nil
	case "upgrade_pending":
		return DaemonReplyUpgradePending{}, nil
	case "upgrade_blockers":
		var v DaemonReplyUpgradeBlockers
		if err := wiretypes.DaemonDecodeRequired(body, "value", &v.Blockers); err != nil {
			return nil, err
		}
		return v, nil
	case "launch_identity":
		// An Option payload that is absent reads as None, as serde's
		// missing-field rule gives an adjacently tagged newtype variant.
		var v DaemonReplyLaunchIdentity
		if body != nil {
			if err := wiretypes.DaemonDecodeValue(body, &v.ID); err != nil {
				return nil, err
			}
		}
		return v, nil
	case "identity":
		var v DaemonReplyIdentity
		if err := wiretypes.DaemonDecodeRequired(body, "value", &v.Identity); err != nil {
			return nil, err
		}
		return v, nil
	case "status":
		var v DaemonReplyStatus
		if err := wiretypes.DaemonDecodeRequired(body, "value", &v.Status); err != nil {
			return nil, err
		}
		return v, nil
	case "done":
		return DaemonReplyDone{}, nil
	}
	return nil, wiretypes.DaemonUnknownVariant(name, daemonReplyVariantNames)
}

func (v DaemonReplyIdentityProof) MarshalJSON() ([]byte, error) {
	type wire struct {
		Mac json.RawMessage `json:"mac"`
	}
	return wiretypes.DaemonAdjacentStruct("reply", "value", "identity_proof", wire{Mac: wiretypes.DaemonByteArrayJSON(v.Mac)})
}

func decodeDaemonReplyIdentityProof(body json.RawMessage) (DaemonReply, error) {
	var wire struct {
		Mac json.RawMessage `json:"mac"`
	}
	if body == nil {
		return nil, wiretypes.DaemonMissingField("value")
	}
	if err := wiretypes.DaemonDecodeStruct(body, &wire, false); err != nil {
		return nil, err
	}
	mac, err := wiretypes.DaemonDecodeByteArray(wire.Mac)
	if err != nil {
		return nil, err
	}
	return DaemonReplyIdentityProof{Mac: mac}, nil
}

type InterruptAllResult struct {
	Requested uint64 `json:"requested"`
	// Failures are (session id, error) pairs, serialized as two-element
	// arrays.
	Failures []wiretypes.DaemonPair[string, string] `json:"failures"`
}

func (v InterruptAllResult) MarshalJSON() ([]byte, error) {
	type plain InterruptAllResult
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *InterruptAllResult) UnmarshalJSON(data []byte) error {
	type plain InterruptAllResult
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

// SessionRecordWithVerdict is an on-demand record and its verdict from the
// same capture.
type SessionRecordWithVerdict struct {
	Record  core.SessionRecord       `json:"record"`
	Verdict wiretypes.SessionVerdict `json:"verdict"`
}

func (v *SessionRecordWithVerdict) UnmarshalJSON(data []byte) error {
	type plain SessionRecordWithVerdict
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// ResumeCandidates is what the resume dialog lists, read on demand.
type ResumeCandidates struct {
	// Candidates has one row for every inactive session that is not a
	// sub-agent.
	Candidates []ResumeCandidate `json:"candidates"`
	// Moves are durable moves of those sessions, for "move needs recovery"
	// marks.
	Moves []core.MoveOperation `json:"moves"`
	// AdoptedNativeSessions are native sessions that some record, live or
	// not, already holds. The import list must not offer them again.
	AdoptedNativeSessions []wiretypes.DaemonPair[core.HarnessKind, string] `json:"adopted_native_sessions"`
	// LocalCheckoutRoots are local checkouts that Mjolnir created for its
	// sessions. Every native thread that ran inside one belongs to that
	// session.
	LocalCheckoutRoots []string `json:"local_checkout_roots"`
}

func (v ResumeCandidates) MarshalJSON() ([]byte, error) {
	type plain ResumeCandidates
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *ResumeCandidates) UnmarshalJSON(data []byte) error {
	type plain ResumeCandidates
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// ResumeCandidate is one row of the resume dialog's Mjolnir tab: what the row
// shows, without the rest of the record. A session's title can be tens of
// kilobytes, and most of a store's history is never resumed, so the resume
// wizard fetches the whole record (`GET /api/v1/sessions/{id}/record`) only
// for the row picked.
type ResumeCandidate struct {
	SessionID   string            `json:"session_id"`
	State       core.SessionState `json:"state"`
	LastProfile string            `json:"last_profile"`
	// Title is the listed title, cut to ResumeCandidateTitleChars.
	Title string `json:"title"`
	// Origin is where the session ran, as the session list names it.
	Origin        string `json:"origin"`
	Project       string `json:"project"`
	HasCheckpoint bool   `json:"has_checkpoint"`
	// LastActivityMs is the newest recovery copy's time, or the record's last
	// update without one; nil when neither parses.
	LastActivityMs *int64                 `json:"last_activity_ms"`
	Publication    *core.PublicationState `json:"publication"`
	// CheckpointArchive is the checkpoint archive whose size the row shows.
	// Only a stopped record is described by its checkpoint.
	CheckpointArchive *string `json:"checkpoint_archive"`
	// WorktreeCheckout: whether destroying the session can also delete its
	// worktree branch.
	WorktreeCheckout bool `json:"worktree_checkout"`
}

func (v ResumeCandidate) MarshalJSON() ([]byte, error) {
	type plain ResumeCandidate
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *ResumeCandidate) UnmarshalJSON(data []byte) error {
	type plain ResumeCandidate
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// ResumeCandidateTitleChars is longer than any row draws a title.
const ResumeCandidateTitleChars = 200

// ResumeCandidateOf is the row for record. The daemon and the dashboard both
// build rows here, so a row reads the same whichever of them held the
// record.
func ResumeCandidateOf(record *core.SessionRecord, config *core.Config) ResumeCandidate {
	timestampMs := func(timestamp string) *int64 {
		parsed, ok := core.ParseChronoRFC3339(timestamp)
		if !ok {
			return nil
		}
		millis := parsed.UnixMilli()
		return &millis
	}
	title := []rune(record.ListedTitle())
	if len(title) > ResumeCandidateTitleChars {
		title = title[:ResumeCandidateTitleChars]
	}
	lastActivityMs := record.LatestRecoveryCopyAtMs()
	if lastActivityMs == nil {
		lastActivityMs = timestampMs(record.UpdatedAt)
	}
	var publication *core.PublicationState
	if state, ok := record.PublicationState(); ok {
		publication = &state
	}
	var checkpointArchive *string
	if record.Checkpoint != nil && record.State == core.SessionStateStopped {
		archive := record.Checkpoint.ArchivePath
		checkpointArchive = &archive
	}
	// An omitted managed checkout kind is a worktree, as serde's default
	// reads it.
	owned := record.RecordCheckout().ManagedWorktree()
	worktreeCheckout := owned != nil &&
		(owned.Kind == core.ManagedCheckoutKindWorktree || owned.Kind == "")
	return ResumeCandidate{
		SessionID:         record.ID,
		State:             record.State,
		LastProfile:       record.LastProfile,
		Title:             string(title),
		Origin:            record.ProjectTarget(config, record.TargetTemplateID),
		Project:           record.ProjectName(config),
		HasCheckpoint:     record.HasRecoveryCopy(),
		LastActivityMs:    lastActivityMs,
		Publication:       publication,
		CheckpointArchive: checkpointArchive,
		WorktreeCheckout:  worktreeCheckout,
	}
}

type DaemonStatus struct {
	Pid             uint32          `json:"pid"`
	StartedAt       string          `json:"started_at"`
	BuildVersion    string          `json:"build_version"`
	AttachedClients int             `json:"attached_clients"`
	PhoneStatus     WebViewerStatus `json:"phone_status"`
}

func (v DaemonStatus) MarshalJSON() ([]byte, error) {
	type plain DaemonStatus
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *DaemonStatus) UnmarshalJSON(data []byte) error {
	type plain DaemonStatus
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// WebViewerStatus is the phone viewer's state. Internally tagged by "state"
// in snake_case. String is Rust's Display; GoString is its Debug, which
// redacts the QR login URL.
//
//sumtype:decl
type WebViewerStatus interface {
	isWebViewerStatus()
	String() string
}

type WebViewerStatusDisabled struct{}

type WebViewerStatusStarting struct{}

type WebViewerStatusReady struct {
	ViewerURL      string  `json:"viewer_url"`
	ViewerCode     string  `json:"viewer_code"`
	QrLoginURL     *string `json:"qr_login_url"`
	FallbackReason *string `json:"fallback_reason"`
}

type WebViewerStatusStopped struct{}

type WebViewerStatusError struct {
	Message string `json:"message"`
}

func (WebViewerStatusDisabled) isWebViewerStatus() {}
func (WebViewerStatusStarting) isWebViewerStatus() {}
func (WebViewerStatusReady) isWebViewerStatus()    {}
func (WebViewerStatusStopped) isWebViewerStatus()  {}
func (WebViewerStatusError) isWebViewerStatus()    {}

func (WebViewerStatusDisabled) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonInternalJSON("state", "disabled", nil)
}

func (WebViewerStatusStarting) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonInternalJSON("state", "starting", nil)
}

func (v WebViewerStatusReady) MarshalJSON() ([]byte, error) {
	type plain WebViewerStatusReady
	return wiretypes.DaemonInternalJSON("state", "ready", plain(v))
}

func (WebViewerStatusStopped) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonInternalJSON("state", "stopped", nil)
}

func (v WebViewerStatusError) MarshalJSON() ([]byte, error) {
	type plain WebViewerStatusError
	return wiretypes.DaemonInternalJSON("state", "error", plain(v))
}

// UnmarshalWebViewerStatusJSON decodes a WebViewerStatus by its "state" tag.
func UnmarshalWebViewerStatusJSON(data []byte) (WebViewerStatus, error) {
	name, err := wiretypes.DaemonSplitInternal(data, "state")
	if err != nil {
		return nil, err
	}
	switch name {
	case "disabled":
		return WebViewerStatusDisabled{}, nil
	case "starting":
		return WebViewerStatusStarting{}, nil
	case "ready":
		var v WebViewerStatusReady
		if err := wiretypes.DaemonDecodeStruct(data, &v, false); err != nil {
			return nil, err
		}
		return v, nil
	case "stopped":
		return WebViewerStatusStopped{}, nil
	case "error":
		var v WebViewerStatusError
		if err := wiretypes.DaemonDecodeStruct(data, &v, false); err != nil {
			return nil, err
		}
		return v, nil
	}
	return nil, wiretypes.DaemonUnknownVariant(name, []string{"disabled", "starting", "ready", "stopped", "error"})
}

// String says the web viewer's state in this process's language: a status
// line for a person (the daemon's logs run in English).
func (WebViewerStatusDisabled) String() string { return l10n.T("disabled") }
func (WebViewerStatusStarting) String() string { return l10n.T("starting") }
func (WebViewerStatusStopped) String() string  { return l10n.T("stopped unexpectedly") }
func (v WebViewerStatusError) String() string  { return l10n.F("error: %s", v.Message) }

func (v WebViewerStatusReady) String() string {
	if v.FallbackReason != nil {
		return l10n.F("%s; viewer code %s; local only because Tailscale HTTPS is unavailable: %s", v.ViewerURL, v.ViewerCode, *v.FallbackReason)
	}
	return l10n.F("%s; viewer code %s", v.ViewerURL, v.ViewerCode)
}

func (WebViewerStatusDisabled) GoString() string { return "Disabled" }
func (WebViewerStatusStarting) GoString() string { return "Starting" }
func (WebViewerStatusStopped) GoString() string  { return "Stopped" }
func (v WebViewerStatusError) GoString() string  { return fmt.Sprintf("Error(%q)", v.Message) }

func (v WebViewerStatusReady) GoString() string {
	reason := "None"
	if v.FallbackReason != nil {
		reason = fmt.Sprintf("Some(%q)", *v.FallbackReason)
	}
	return fmt.Sprintf("Ready { viewer_url: %q, viewer_code: %q, qr_login_url: \"[redacted]\", fallback_reason: %s }",
		v.ViewerURL, v.ViewerCode, reason)
}

// ReadMetadata reads the published endpoint of a daemon that speaks this
// build's protocol.
func ReadMetadata() (DaemonMetadata, error) {
	metadata, err := ReadMetadataAny()
	if err != nil {
		return DaemonMetadata{}, err
	}
	if !SameDaemonProtocol(metadata.ProtocolVersion) {
		return DaemonMetadata{}, fmt.Errorf("daemon protocol %d is incompatible with client protocol %d",
			metadata.ProtocolVersion, ProtocolVersion)
	}
	return metadata, nil
}

// DaemonNotRunning: no daemon has published its endpoint: `daemon.json` does
// not exist.
//
// This is the ordinary stopped state, not a failure. A daemon removes the
// file when it stops, so callers show "not running" rather than the raw file
// error.
type DaemonNotRunning struct {
	// MetadataPath is where the endpoint would be, which also names the
	// instance.
	MetadataPath string
}

// DaemonNotRunningMessage is what a caller shows for DaemonNotRunning.
const DaemonNotRunningMessage = "the Mjolnir daemon is not running"

func (DaemonNotRunning) Error() string { return DaemonNotRunningMessage }

// DaemonNotRunningOf is the stopped state, if err reports it anywhere in its
// chain. (Rust's daemon_not_running; renamed because the type holds the
// name.)
func DaemonNotRunningOf(err error) (*DaemonNotRunning, bool) {
	var stopped DaemonNotRunning
	if errors.As(err, &stopped) {
		return &stopped, true
	}
	var stoppedPointer *DaemonNotRunning
	if errors.As(err, &stoppedPointer) && stoppedPointer != nil {
		return stoppedPointer, true
	}
	return nil, false
}

// ReadMetadataAny reads the published endpoint whatever its protocol.
func ReadMetadataAny() (DaemonMetadata, error) {
	return readMetadataAt(MetadataPath())
}

func readMetadataAt(path string) (DaemonMetadata, error) {
	body, err := core.ReadSharedFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return DaemonMetadata{}, DaemonNotRunning{MetadataPath: path}
	}
	if err != nil {
		return DaemonMetadata{}, fmt.Errorf("read %s: %w", path, err)
	}
	var metadata DaemonMetadata
	if err := json.Unmarshal(body, &metadata); err != nil {
		return DaemonMetadata{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return metadata, nil
}

// WriteFrame writes value as one length-prefixed JSON frame.
func WriteFrame(w io.Writer, value any) error {
	body, err := wiretypes.DaemonMarshalJSON(value)
	if err != nil {
		return err
	}
	return WriteEncodedFrame(w, body)
}

// WriteEncodedFrame writes an encoded body behind its big-endian u32 length.
func WriteEncodedFrame(w io.Writer, body []byte) error {
	if len(body) > MaxFrameBytes {
		return fmt.Errorf("daemon frame is too large: %d bytes exceeds %d", len(body), MaxFrameBytes)
	}
	frame := binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(body)), uint32(len(body)))
	_, err := w.Write(append(frame, body...))
	return err
}

// ReadFrame reads one length-prefixed JSON frame of up to MaxFrameBytes.
func ReadFrame[T any](r io.Reader) (T, error) {
	return ReadFrameLimited[T](r, MaxFrameBytes)
}

// MaxRequestFrameBytes is the largest request a daemon whose token is token
// reads. A request is buffered before its token is checked, so the limit stays
// near what a request needs. Apart from the token that is at most one nonce of
// 64 characters and the envelope's names and numbers, well under 4 KiB. JSON
// writes a byte of the token as at most six (\u0001). Only responses need
// MaxFrameBytes.
func MaxRequestFrameBytes(token string) uint32 {
	return uint32(min(MaxFrameBytes, 4*1024+6*uint64(len(token))))
}

// ReadFrameLimited reads one length-prefixed JSON frame. It refuses a frame
// that declares more than maxBytes before it allocates or reads the body.
func ReadFrameLimited[T any](r io.Reader, maxBytes uint32) (T, error) {
	var value T
	var length [4]byte
	if _, err := io.ReadFull(r, length[:]); err != nil {
		return value, err
	}
	size := binary.BigEndian.Uint32(length[:])
	if size > maxBytes {
		return value, fmt.Errorf("daemon frame exceeds %d bytes", maxBytes)
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(r, body); err != nil {
		return value, err
	}
	if err := json.Unmarshal(body, &value); err != nil {
		return value, fmt.Errorf("decode daemon frame: %w", err)
	}
	return value, nil
}

// daemonWatch closes stream when ctx ends, as dropping the Rust future that
// owns an exchange drops its connection. The returned release stops watching
// and reports whether the stream is still intact; after false the stream is
// closed and must never be reused.
func daemonWatch(ctx context.Context, stream net.Conn) (release func() bool) {
	return context.AfterFunc(ctx, func() { _ = stream.Close() })
}

// daemonAbandon drops a stream whose exchange failed, so it can never carry
// another request, and reports why: the caller's cancellation when ctx
// ended, otherwise err.
func daemonAbandon(ctx context.Context, stream net.Conn, release func() bool, err error) error {
	release()
	_ = stream.Close()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// DaemonClient is the client for daemon management and HTTP endpoint
// discovery: one authenticated control connection to a daemon.
type DaemonClient struct {
	sshLease      *SshLease
	connector     *DaemonConnector
	metadata      DaemonMetadata
	stream        net.Conn
	nextRequestID uint64
}

// NewDaemonClient returns a DaemonClient speaking over an existing stream.
func NewDaemonClient(metadata DaemonMetadata, stream net.Conn) *DaemonClient {
	return &DaemonClient{metadata: metadata, stream: stream, nextRequestID: 1}
}

// DaemonClientConnect dials the daemon metadata advertises, within one
// second.
func DaemonClientConnect(ctx context.Context, metadata DaemonMetadata) (*DaemonClient, error) {
	dialer := net.Dialer{Timeout: time.Second}
	stream, err := dialer.DialContext(ctx, "tcp", metadata.Address.String())
	if err != nil {
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			return nil, fmt.Errorf("time out connecting to Mjolnir daemon: %w", err)
		}
		return nil, err
	}
	return &DaemonClient{metadata: metadata, stream: stream, nextRequestID: 1}, nil
}

// daemonClientConnectProven connects through an SSH tunnel's local port and
// requires the daemon to prove it holds the token on this very connection
// before any request carries the token. The tunnel may have exited since an
// earlier proof, and another process may now hold its port.
func daemonClientConnectProven(ctx context.Context, metadata DaemonMetadata) (*DaemonClient, error) {
	client, err := DaemonClientConnect(ctx, metadata)
	if err != nil {
		return nil, err
	}
	stream, err := client.takeStream()
	if err != nil {
		return nil, err
	}
	proven, err := proveStream(ctx, stream, client.metadata.Token)
	if err != nil {
		_ = stream.Close()
		return nil, err
	}
	if !proven {
		_ = stream.Close()
		return nil, fmt.Errorf("the SSH tunnel's local port %s did not prove it reaches the daemon", client.metadata.Address)
	}
	client.stream = stream
	return client, nil
}

// Close drops the control connection, as dropping the Rust client does.
func (c *DaemonClient) Close() {
	if c.stream != nil {
		_ = c.stream.Close()
		c.stream = nil
	}
}

// replace makes this client the reconnected one, dropping its own
// connection (Rust's `*self = reconnect().await?`).
func (c *DaemonClient) replace(next *DaemonClient) {
	c.Close()
	*c = *next
}

func (c *DaemonClient) Pid() uint32 { return c.metadata.Pid }

// BuildVersion is the `build_version` the connected daemon published.
func (c *DaemonClient) BuildVersion() string { return c.metadata.BuildVersion }

// Connector is the connector-owned SSH origin; never inferred from
// daemon-host placement.
func (c *DaemonClient) Connector() *DaemonConnector { return c.connector }

// Endpoint describes the authenticated endpoint, retaining the address
// actually dialed (including a container's published loopback port).
func (c *DaemonClient) Endpoint(ctx context.Context) (DaemonEndpoint, error) {
	identity, err := c.Identity(ctx)
	if err != nil {
		return DaemonEndpoint{}, err
	}
	var api *APIEndpointMetadata
	if connector := c.Connector(); connector == nil || !connector.IsSSH() {
		if api, err = c.matchingLocalAPIEndpoint(&identity); err != nil {
			return DaemonEndpoint{}, err
		}
	}
	endpoint := DaemonEndpoint{
		ProtocolVersion: c.metadata.ProtocolVersion,
		BuildVersion:    identity.BuildVersion,
		ControlAddress:  c.metadata.Address,
		Token:           c.metadata.Token,
		InstanceID:      identity.InstanceID,
	}
	if api != nil {
		address, token := api.Address, api.Token
		endpoint.APIAddress, endpoint.APIToken = &address, &token
	}
	return endpoint, nil
}

func (c *DaemonClient) matchingLocalAPIEndpoint(identity *DaemonIdentity) (*APIEndpointMetadata, error) {
	return matchingLocalAPIEndpoint(c.metadata.Pid, identity)
}

func matchingLocalAPIEndpoint(pid uint32, identity *DaemonIdentity) (*APIEndpointMetadata, error) {
	if identity.InstanceID == "" {
		return nil, nil
	}
	endpoint, err := ReadAPIEndpoint()
	if err != nil {
		return nil, err
	}
	if endpoint == nil || endpoint.Pid != pid || endpoint.InstanceID != identity.InstanceID ||
		endpoint.Token == "" {
		return nil, nil
	}
	return endpoint, nil
}

// DirectAPIEndpoint is the daemon's direct HTTP API base URL and bearer
// token, or ok false when it has published none this client can reach.
func (c *DaemonClient) DirectAPIEndpoint(identity *DaemonIdentity) (baseURL, token string, ok bool, err error) {
	return directAPIEndpoint(c.isSSH(), c.sshLease, c.metadata.Pid, identity)
}

func (c *DaemonClient) isSSH() bool {
	connector := c.Connector()
	return connector != nil && connector.IsSSH()
}

// directAPIEndpoint is DirectAPIEndpoint for a connection described by its
// parts, so a background task can resolve it after the client has gone.
func directAPIEndpoint(ssh bool, lease *SshLease, pid uint32, identity *DaemonIdentity) (baseURL, token string, ok bool, err error) {
	if ssh {
		if lease == nil {
			return "", "", false, nil
		}
		baseURL, token, ok = lease.APIEndpoint()
		return baseURL, token, ok, nil
	}
	endpoint, err := matchingLocalAPIEndpoint(pid, identity)
	if err != nil || endpoint == nil {
		return "", "", false, err
	}
	return "http://" + endpoint.Address.String(), endpoint.Token, true, nil
}

// SSHLease keeps the process-private forward alive for an HTTP client that
// outlives this control connection.
func (c *DaemonClient) SSHLease() *SshLease { return c.sshLease }

// Request speaks the daemon's advertised dialect, not this build's:
// management requests must reach daemons of any protocol version, and the
// frozen subset encodes identically across all of them.
func (c *DaemonClient) Request(ctx context.Context, action DaemonAction) (DaemonReply, error) {
	connector := c.connector
	previous := c.metadata
	return c.requestWithReconnect(ctx, action, func(ctx context.Context) (*DaemonClient, error) {
		if connector != nil {
			return connector.refresh(ctx, previous)
		}
		for {
			if client, err := ConnectExisting(ctx); err == nil {
				return client, nil
			}
			if err := daemonSleep(ctx, 250*time.Millisecond); err != nil {
				return nil, err
			}
		}
	})
}

func (c *DaemonClient) requestWithReconnect(
	ctx context.Context,
	action DaemonAction,
	reconnect func(context.Context) (*DaemonClient, error),
) (DaemonReply, error) {
	for {
		response, err := c.requestOnce(ctx, action)
		if err != nil {
			return nil, err
		}
		_, pending := response.(DaemonReplyUpgradePending)
		if _, prepare := action.(DaemonActionPrepareUpgrade); !pending || prepare {
			return response, nil
		}
		// Only an explicit refusal guarantees non-admission. Never replay
		// arbitrary mutations after a lost acknowledgement.
		if err := daemonSleep(ctx, 100*time.Millisecond); err != nil {
			return nil, err
		}
		client, err := reconnect(ctx)
		if err != nil {
			return nil, err
		}
		c.replace(client)
	}
}

// daemonSleep waits for duration, or for ctx to end.
func daemonSleep(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// RequestSingle exchanges one request on this connection, exposing an
// upgrade refusal to the caller.
func (c *DaemonClient) RequestSingle(ctx context.Context, action DaemonAction) (DaemonReply, error) {
	return c.requestOnce(ctx, action)
}

func (c *DaemonClient) requestOnce(ctx context.Context, action DaemonAction) (DaemonReply, error) {
	stream, err := c.takeStream()
	if err != nil {
		return nil, err
	}
	release := daemonWatch(ctx, stream)
	requestID := c.nextRequestID
	c.nextRequestID++
	err = WriteFrame(stream, RequestEnvelope{
		ProtocolVersion: c.metadata.ProtocolVersion,
		RequestID:       requestID,
		Token:           c.metadata.Token,
		Action:          action,
	})
	if err != nil {
		return nil, daemonAbandon(ctx, stream, release, transportLost(err))
	}
	if !release() {
		_ = stream.Close()
		return nil, ctx.Err()
	}
	response, err := c.finishExchange(ctx, stream, requestID)
	if err != nil {
		return nil, err
	}
	if response.Result.Err != nil {
		refusal := DaemonRefusal{Message: *response.Result.Err}
		if response.FailureCode != nil {
			refusal.Code = *response.FailureCode
		}
		return nil, refusal
	}
	return response.Result.Ok, nil
}

// takeStream hands the connection to one exchange. The exchange owns framing
// until a complete, checked response arrives; cancellation or an I/O error
// drops the stream instead of leaving it reusable.
func (c *DaemonClient) takeStream() (net.Conn, error) {
	stream := c.stream
	if stream == nil {
		return nil, fmt.Errorf("%w: %w", DaemonTransportLost{},
			errors.New("connection lost to an interrupted request"))
	}
	c.stream = nil
	return stream, nil
}

func (c *DaemonClient) finishExchange(ctx context.Context, stream net.Conn, requestID uint64) (ResponseEnvelope, error) {
	release := daemonWatch(ctx, stream)
	response, err := ReadFrame[ResponseEnvelope](stream)
	if err != nil {
		return ResponseEnvelope{}, daemonAbandon(ctx, stream, release, transportLost(err))
	}
	if response.ProtocolVersion != c.metadata.ProtocolVersion {
		return ResponseEnvelope{}, daemonAbandon(ctx, stream, release, errors.New("daemon changed protocol"))
	}
	if response.RequestID != requestID {
		return ResponseEnvelope{}, daemonAbandon(ctx, stream, release,
			fmt.Errorf("daemon crossed request IDs: expected %d, received %d", requestID, response.RequestID))
	}
	if !release() {
		_ = stream.Close()
		return ResponseEnvelope{}, ctx.Err()
	}
	c.stream = stream
	return response, nil
}

// HTTP is an authenticated client of the HTTP API of the daemon this client
// is connected to.
func (c *DaemonClient) HTTP(ctx context.Context) (*HttpDaemonClient, error) {
	return HttpDaemonClientFromDaemonClient(ctx, c)
}

func (c *DaemonClient) PriorityAction(ctx context.Context, request core.PriorityActionRequest) (core.PriorityActionResult, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return core.PriorityActionResult{}, err
	}
	return api.PriorityAction(ctx, request)
}

// LaunchIdentity is the launch ID of the daemon, if it has an exit waiter. An
// older daemon may close the connection on this unknown request; callers
// must reconnect.
func (c *DaemonClient) LaunchIdentity(ctx context.Context) (*string, error) {
	reply, err := c.Request(ctx, DaemonActionLaunchIdentity{})
	matched, err := daemonExpect[DaemonReplyLaunchIdentity](reply, err, "unexpected daemon launch identity reply")
	return matched.ID, err
}

func (c *DaemonClient) Identity(ctx context.Context) (DaemonIdentity, error) {
	reply, err := c.Request(ctx, DaemonActionIdentity{})
	matched, err := daemonExpect[DaemonReplyIdentity](reply, err, "unexpected daemon identity reply")
	if err == nil {
		// The connection reached a daemon this process may hand its crashes
		// to; Request has already followed any upgrade refusal.
		observeDaemon(crashEndpoint{identity: matched.Identity, ssh: c.isSSH(), lease: c.sshLease, pid: c.metadata.Pid})
	}
	return matched.Identity, err
}

// GuardianStats is the daemon's recorded Guardian reviews and the host's GPUs.
func (c *DaemonClient) GuardianStats(ctx context.Context) (core.GuardianStatsResponse, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return core.GuardianStatsResponse{}, err
	}
	return api.GuardianStats(ctx)
}

// Config is the configuration the daemon serves. Clients use this instead of
// opening the daemon's `config.toml`.
func (c *DaemonClient) Config(ctx context.Context) (core.Config, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return core.Config{}, err
	}
	return api.Config(ctx)
}

// SharesClientFilesystem reports whether the connected daemon can resolve
// paths from this client.
func (c *DaemonClient) SharesClientFilesystem(identity DaemonIdentity) bool {
	if c.connector != nil && c.connector.IsSSH() {
		return false
	}
	daemonContainer, inContainer := identity.Placement.Container()
	clientContainer, clientInContainer := core.DaemonContainer()
	return inContainer == clientInContainer && daemonContainer == clientContainer
}

func (c *DaemonClient) FirstRunSetupDue(ctx context.Context) (bool, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return false, err
	}
	return api.FirstRunSetupDue(ctx)
}

func (c *DaemonClient) RunFirstRunSetup(ctx context.Context, projectDirectory *string) (*FirstRunSetupReport, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return nil, err
	}
	return api.RunFirstRunSetup(ctx, projectDirectory)
}

func (c *DaemonClient) RunDoctor(ctx context.Context) ([]string, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return nil, err
	}
	return api.RunDoctor(ctx)
}

func (c *DaemonClient) NewSessionRemoteRepairs(ctx context.Context, bundleID, targetID string, directory *string) ([]core.LocalRemoteRepair, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return nil, err
	}
	return api.NewSessionRemoteRepairs(ctx, bundleID, targetID, directory)
}

func (c *DaemonClient) RepairRepositoryRemotes(ctx context.Context, bundleID string, repairs []core.LocalRemoteRepair, directory *string) error {
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.RepairRepositoryRemotes(ctx, bundleID, repairs, directory)
}

func (c *DaemonClient) SessionProjectSource(ctx context.Context, sessionID string) (core.ProjectSourceIdentity, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return core.ProjectSourceIdentity{}, err
	}
	return api.SessionProjectSource(ctx, sessionID)
}

func (c *DaemonClient) Status(ctx context.Context) (DaemonStatus, error) {
	reply, err := c.Request(ctx, DaemonActionStatus{})
	matched, err := daemonExpect[DaemonReplyStatus](reply, err, "unexpected daemon status reply")
	return matched.Status, err
}

// APICredential obtains the HTTP bearer credential from its daemon owner.
func (c *DaemonClient) APICredential(ctx context.Context) (string, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return "", err
	}
	return api.APICredential(ctx)
}

func (c *DaemonClient) WebAccess(ctx context.Context) (WebViewerAccess, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return nil, err
	}
	return api.WebAccess(ctx)
}

func (c *DaemonClient) SubagentOptions(ctx context.Context, profile string, model *string, harness *core.HarnessKind, config *core.Config) (core.SubagentOptions, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return core.SubagentOptions{}, err
	}
	return api.SubagentOptions(ctx, profile, model, harness, config)
}

func (c *DaemonClient) WarmProfileCapabilities(ctx context.Context, config core.Config) error {
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.WarmProfileCapabilities(ctx, config)
}

func (c *DaemonClient) RecoverWebViewer(ctx context.Context, action WebViewerRecovery) error {
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.RecoverWebViewer(ctx, action)
}

func (c *DaemonClient) InspectWebListener(ctx context.Context) ([]WebListenerProcess, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return nil, err
	}
	return api.InspectWebListener(ctx)
}

// HostCapacity is the capacity service's latest reading of every host and
// fleet. This reads what the daemon holds and never probes.
func (c *DaemonClient) HostCapacity(ctx context.Context) ([]core.HostCapacityRow, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return nil, err
	}
	return api.HostCapacity(ctx)
}

// RefreshCapacity asks the daemon to refresh host capacity. Readings arrive
// on the feed.
func (c *DaemonClient) RefreshCapacity(ctx context.Context) error {
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.RefreshCapacity(ctx)
}

// RefreshQuota asks the daemon to probe every profile that is not on hold.
// It returns when the daemon has accepted the request, not when the probes
// finish. A daemon takes in a requestID once and ignores a repeat; "" is
// never a repeat. See HttpDaemonClient.RefreshQuota for the receipt.
func (c *DaemonClient) RefreshQuota(ctx context.Context, requestID string) (*QuotaRefreshReceipt, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return nil, err
	}
	return api.RefreshQuota(ctx, requestID)
}

// ProbeQuotaProfiles asks the daemon to probe exactly these profiles once,
// even disabled ones. forced probes now, off each profile's schedule, even
// with a fresh report. It returns when the daemon has queued the probes, not
// when they finish; the reports arrive in the runtime feed. requestID is as
// for RefreshQuota, and holds for each profile.
func (c *DaemonClient) ProbeQuotaProfiles(ctx context.Context, profileIDs []string, forced bool, requestID string) error {
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.ProbeQuotaProfiles(ctx, profileIDs, forced, requestID)
}

func (c *DaemonClient) RenameProfile(ctx context.Context, oldID, newID string) error {
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.RenameProfile(ctx, oldID, newID)
}

func (c *DaemonClient) RenameTarget(ctx context.Context, oldID, newID string) error {
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.RenameTarget(ctx, oldID, newID)
}

// RecordAbandonedPrompt persists a prompt the user abandoned in the chat
// composer.
func (c *DaemonClient) RecordAbandonedPrompt(ctx context.Context, sessionID, bundleID, text string) error {
	request := AbandonedPromptRequest{BundleID: bundleID, Text: text}
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.RecordAbandonedPrompt(ctx, sessionID, request)
}

// SetQuotaPreferred pins or unpins a profile as preferred for load
// balancing until its weekly quota hits the floor.
func (c *DaemonClient) SetQuotaPreferred(ctx context.Context, profileID string, preferred bool) error {
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.SetQuotaPreferred(ctx, profileID, preferred)
}

// SetQuotaPreferences is a compatibility no-op for older servers and
// clients.
func (c *DaemonClient) SetQuotaPreferences(ctx context.Context, prefer []string) error {
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.SetQuotaPreferences(ctx, prefer)
}

func (c *DaemonClient) ScanRecovery(ctx context.Context, allInstances bool) (core.RecoveryScan, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return core.RecoveryScan{}, err
	}
	return api.ScanRecovery(ctx, allInstances)
}

// AdoptRecovery runs one adoption, reporting each wait and the installed
// session to progress as the daemon streams them.
func (c *DaemonClient) AdoptRecovery(
	ctx context.Context,
	adoption RecoveryAdoptionRequest,
	progress func(RecoveryAdoptionProgress),
) error {
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.AdoptRecovery(ctx, adoption, progress)
}

func (c *DaemonClient) DestroyRecovery(ctx context.Context, sessionID, targetID string, resource *string, confirmation string, allInstances bool) (core.RecoveryDestroyOutcome, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return core.RecoveryDestroyOutcome{}, err
	}
	return api.DestroyRecovery(ctx, sessionID, targetID, resource, confirmation, allInstances)
}

func (c *DaemonClient) ResumeRepositoryPreflight(ctx context.Context, request ResumeRepositoryPreflightRequest) (core.ResumeRepositorySourcePreflight, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return nil, err
	}
	return api.ResumeRepositoryPreflight(ctx, request)
}

func (c *DaemonClient) ReplaceResumeRepositoryOrigin(
	ctx context.Context,
	sessionID, repositoryID, replacement string,
) (core.ResumeRepositorySourcePreflight, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return nil, err
	}
	return api.ReplaceResumeRepositoryOrigin(ctx, sessionID, repositoryID, replacement)
}

func (c *DaemonClient) ArchiveSpacePreview(ctx context.Context, olderThanDays *uint32) (core.ArchiveSpacePreview, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return core.ArchiveSpacePreview{}, err
	}
	return api.ArchiveSpacePreview(ctx, olderThanDays)
}

func (c *DaemonClient) SaveSetup(ctx context.Context, original, updated string, secrets map[string]string) (SetupSaveResult, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return SetupSaveResult{}, err
	}
	return api.SaveSetup(ctx, original, updated, secrets)
}

func (c *DaemonClient) RuntimeChanges(ctx context.Context, cursor *wiretypes.RuntimeCursor, wait bool) (wiretypes.RuntimeFrame, error) {
	return c.RuntimeChangesForSubagentParents(ctx, cursor, wait, []string{})
}

// RuntimeChangesForSubagentParents asks for the runtime changes since
// cursor, scoped to the sub-agents of subagentParents (a sorted set).
func (c *DaemonClient) RuntimeChangesForSubagentParents(
	ctx context.Context,
	cursor *wiretypes.RuntimeCursor,
	wait bool,
	subagentParents []string,
) (wiretypes.RuntimeFrame, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return wiretypes.RuntimeFrame{}, err
	}
	return api.RuntimeChangesForSubagentParents(ctx, cursor, wait, subagentParents)
}

func (c *DaemonClient) SubmitSessionCommand(
	ctx context.Context,
	sessionID, commandID string,
	command core.RelayCommand,
	inheritedDraft *string,
) (uint64, error) {
	request := SessionCommandRequest{CommandID: commandID, Command: command, InheritedDraft: inheritedDraft}
	api, err := c.HTTP(ctx)
	if err != nil {
		return 0, err
	}
	ordinal, err := api.SubmitSessionCommand(ctx, sessionID, request)
	return ordinal, terminalActionRefusal(err)
}

// QueueStartupPrompt hands the daemon a prompt for a session that is still
// starting. The daemon replies as soon as the prompt is queued, not when it
// is delivered; delivery failures come back as a session notice.
func (c *DaemonClient) QueueStartupPrompt(
	ctx context.Context,
	sessionID, commandID, text string,
	prompt []acpschema.ContentBlock,
	inheritedDraft *string,
	encodedDraft string,
	moveOperationID *string,
	dismissPriorityItem *string,
) error {
	request := StartupPromptRequest{
		CommandID: commandID, Text: text, Prompt: prompt, EncodedDraft: encodedDraft,
		MoveOperationID: moveOperationID, InheritedDraft: inheritedDraft, DismissPriorityItem: dismissPriorityItem,
	}
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return terminalActionRefusal(api.QueueStartupPrompt(ctx, sessionID, request))
}

// WithdrawStartupPrompt takes a prompt back from the daemon's startup queue
// before delivery. True means it is withdrawn and will not be sent; false
// means delivery had already started, so it was sent. An error means the
// daemon could not be asked, and the prompt may still be queued.
func (c *DaemonClient) WithdrawStartupPrompt(ctx context.Context, sessionID, commandID string) (bool, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return false, err
	}
	return api.WithdrawStartupPrompt(ctx, sessionID, commandID)
}

// StartupPromptOutcomes reads only the requested durable terminal receipts
// (at most 128 IDs).
func (c *DaemonClient) StartupPromptOutcomes(ctx context.Context, sessionID string, commandIDs []string) (map[string]wiretypes.StartupPromptOutcome, error) {
	request := StartupPromptOutcomesRequest{CommandIDs: commandIDs}
	api, err := c.HTTP(ctx)
	if err != nil {
		return nil, err
	}
	return api.StartupPromptOutcomes(ctx, sessionID, request)
}

func (c *DaemonClient) SyncSession(ctx context.Context, sessionID string) error {
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.SyncSession(ctx, sessionID)
}

func (c *DaemonClient) RespondElicitation(ctx context.Context, sessionID, elicitationID string, response core.ElicitationResponse) error {
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.RespondElicitation(ctx, sessionID, elicitationID, response)
}

// StartSessionLifecycle submits once and retains the receipt; a lost reply
// does not permit replay.
//
// The daemon's HTTP refusal is a DaemonRefusal carrying its message. Any
// other failure is a LifecycleAdmissionUnconfirmed carrying the failure's
// text, but not its type, as Rust's anyhow context does.
func (c *DaemonClient) StartSessionLifecycle(ctx context.Context, request SessionLifecycleRequest) (LifecycleReceipt, error) {
	sessionID := SessionLifecycleRequestSessionID(request)
	receipt, err := func() (LifecycleReceipt, error) {
		api, err := c.HTTP(ctx)
		if err != nil {
			return LifecycleReceipt{}, err
		}
		return api.StartSessionLifecycle(ctx, request)
	}()
	if err == nil {
		return receipt, nil
	}
	var failure *HttpApiError
	if errors.As(err, &failure) {
		return LifecycleReceipt{}, refusalOf(failure)
	}
	var refusal DaemonRefusal
	if errors.As(err, &refusal) {
		return LifecycleReceipt{}, err
	}
	return LifecycleReceipt{}, fmt.Errorf("%s: %w", err, LifecycleAdmissionUnconfirmed{SessionID: sessionID})
}

// WaitSessionLifecycle observes exactly this operation. Abandoning the
// observer never cancels it.
//
// A failure to observe is a LifecycleObservationUnavailable carrying the
// failure's text, but not its type: a refused observation is not the
// operation's refusal. Only a captured operation failure is a DaemonRefusal.
func (c *DaemonClient) WaitSessionLifecycle(ctx context.Context, receipt LifecycleReceipt) (LifecycleCompletion, error) {
	reply, err := func() (LifecycleCompletion, error) {
		api, err := c.HTTP(ctx)
		if err != nil {
			return nil, err
		}
		return api.WaitSessionLifecycle(ctx, receipt)
	}()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", err, LifecycleObservationUnavailable{Receipt: receipt})
	}
	switch reply := reply.(type) {
	case LifecycleCompletionLifecycleFailed:
		return nil, DaemonRefusal{Message: reply.Detail, Code: reply.Code}
	case LifecycleCompletionLifecycleObservationUnavailable:
		return nil, LifecycleObservationUnavailable{Receipt: reply.Receipt}
	case nil, LifecycleCompletionDone, LifecycleCompletionMoveOutcome:
		return reply, nil
	}
	panic(fmt.Sprintf("unclassified LifecycleCompletion %T", reply))
}

// ListSessionFiles requests one page in name order (empty sort) or newest first.
func (c *DaemonClient) ListSessionFiles(ctx context.Context, sessionID, path, sort string, keep bool, offset, limit uint64) (wiretypes.SessionListing, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return wiretypes.SessionListing{}, err
	}
	return api.ListSessionFiles(ctx, sessionID, path, sort, keep, offset, limit)
}

func (c *DaemonClient) SuspendPreflight(ctx context.Context, sessionID string, dryRun, withoutCheckpoint, historyOnly bool) (core.SuspendPreflight, error) {
	request := SuspendPreflightRequest{DryRun: dryRun, WithoutCheckpoint: withoutCheckpoint, HistoryOnly: historyOnly}
	api, err := c.HTTP(ctx)
	if err != nil {
		return core.SuspendPreflight{}, err
	}
	return api.SuspendPreflight(ctx, sessionID, request)
}

func (c *DaemonClient) ResolveSuspendBlockers(ctx context.Context, sessionID string) (core.ResolveSuspendBlockersResponse, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return core.ResolveSuspendBlockersResponse{}, err
	}
	return api.ResolveSuspendBlockers(ctx, sessionID)
}

func (c *DaemonClient) SuspendSession(ctx context.Context, sessionID string) error {
	return c.SuspendSessionWithConsent(ctx, sessionID, core.SuspendConsent{})
}

func (c *DaemonClient) SuspendSessionWithConsent(ctx context.Context, sessionID string, consent core.SuspendConsent) error {
	request := consent
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.SuspendSessionWithConsent(ctx, sessionID, request)
}

func (c *DaemonClient) RestartSession(ctx context.Context, sessionID string) error {
	return c.RestartSessionWithAck(ctx, sessionID, false)
}

func (c *DaemonClient) RestartSessionWithAck(ctx context.Context, sessionID string, acknowledgeContainerRecreation bool) error {
	if !SameDaemonProtocol(c.metadata.ProtocolVersion) {
		return fmt.Errorf("cannot Restart a session: daemon protocol %d does not match client protocol %d; restart the daemon, then try again",
			c.metadata.ProtocolVersion, ProtocolVersion)
	}
	request := RestartSessionRequest{AcknowledgeContainerRecreation: acknowledgeContainerRecreation}
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.RestartSessionWithAck(ctx, sessionID, request)
}

func (c *DaemonClient) StartCreateSession(ctx context.Context, request CreateSessionRequest) (RegisteredSession, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return RegisteredSession{}, err
	}
	return api.StartCreateSession(ctx, request)
}

// WaitCreateSession waits for a session's creation to end. Answered from
// durable state, so any daemon gives the same answer; the wait is read-only
// and repeatable. One attempt with no internal reconnect: a daemon that stops
// drops the connection, which carries DaemonTransportLost, and the caller
// starts the next daemon and asks again.
func (c *DaemonClient) WaitCreateSession(ctx context.Context, sessionID string) error {
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.WaitCreateSession(ctx, sessionID)
}

func (c *DaemonClient) ResumeSession(ctx context.Context, request ResumeSessionRequest) error {
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.ResumeSession(ctx, request)
}

func (c *DaemonClient) DestroyStoppedSession(ctx context.Context, sessionID string) error {
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.DestroyStoppedSession(ctx, sessionID)
}

func (c *DaemonClient) ForceDestroySession(ctx context.Context, sessionID string) error {
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.ForceDestroySession(ctx, sessionID)
}

func (c *DaemonClient) CancelLifecycle(ctx context.Context, sessionID string) error {
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.CancelLifecycle(ctx, sessionID)
}

func (c *DaemonClient) CancelMove(ctx context.Context, sessionID string, operationID *string) error {
	api, err := c.HTTP(ctx)
	if err != nil {
		return err
	}
	return api.CancelMove(ctx, sessionID, operationID)
}

func (c *DaemonClient) Stop(ctx context.Context) error {
	reply, err := c.Request(ctx, DaemonActionStop{})
	return daemonExpectDone(reply, err, "unexpected stop reply")
}

func (c *DaemonClient) MoveSources(ctx context.Context, sessionID string, cleanupOperationID *string) ([]core.RetainedMoveSource, error) {
	request := MoveSourcesRequest{CleanupOperationID: cleanupOperationID}
	api, err := c.HTTP(ctx)
	if err != nil {
		return nil, err
	}
	return api.MoveSources(ctx, sessionID, request)
}

func (c *DaemonClient) MoveSession(ctx context.Context, request core.MoveSessionRequest) (core.MoveOutcome, error) {
	api, err := c.HTTP(ctx)
	if err != nil {
		return core.MoveOutcome{}, err
	}
	return api.MoveSession(ctx, request)
}

// terminalActionRefusal reports the daemon's HTTP refusal as a DaemonRefusal
// carrying its message.
func terminalActionRefusal(err error) error {
	var failure *HttpApiError
	if errors.As(err, &failure) {
		return refusalOf(failure)
	}
	return err
}

// ConnectExisting connects to the daemon this process's placement names,
// without starting one.
func ConnectExisting(ctx context.Context) (*DaemonClient, error) {
	connector, err := DaemonConnectorShared(ctx)
	if err != nil {
		return nil, err
	}
	return connector.ConnectExisting(ctx)
}

// ManagementClient is a handle to whatever daemon the metadata file
// advertises, regardless of its protocol version. It only exposes the frozen
// management subset (Ping, Status, Stop), which encodes identically in every
// protocol version.
type ManagementClient struct {
	inner *DaemonClient
}

func NewManagementClient(inner *DaemonClient) *ManagementClient {
	return &ManagementClient{inner: inner}
}

func (m *ManagementClient) ProtocolVersion() uint32 {
	return m.inner.metadata.ProtocolVersion
}

// Metadata is the endpoint this management client dialed.
func (m *ManagementClient) Metadata() DaemonMetadata {
	return m.inner.metadata
}

// Close drops the management connection, as dropping the Rust client does.
func (m *ManagementClient) Close() { m.inner.Close() }

func (m *ManagementClient) LaunchIdentity(ctx context.Context) (*string, error) {
	return m.inner.LaunchIdentity(ctx)
}

func (m *ManagementClient) Identity(ctx context.Context) (DaemonIdentity, error) {
	return m.inner.Identity(ctx)
}

func (m *ManagementClient) Status(ctx context.Context) (DaemonStatus, error) {
	return m.inner.Status(ctx)
}

// Stop asks the daemon to stop, waiting up to StopTimeout for it to
// acknowledge.
func (m *ManagementClient) Stop(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, stopTimeout())
	defer cancel()
	err := m.inner.Stop(ctx)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("Mjolnir daemon did not acknowledge the stop before the deadline: %w", err)
	}
	return err
}

// StopTimeoutDuration is the deadline for stopping a daemon.
func StopTimeoutDuration() time.Duration { return stopTimeout() }

// ConnectManagement dials whatever daemon the metadata file advertises.
func ConnectManagement(ctx context.Context) (*ManagementClient, error) {
	metadata, err := ReadMetadataAny()
	if err != nil {
		return nil, err
	}
	inner, err := DaemonClientConnect(ctx, metadata)
	if err != nil {
		return nil, err
	}
	return &ManagementClient{inner: inner}, nil
}

// SameDaemonProtocol reports whether the daemon and client use the same wire
// contract.
func SameDaemonProtocol(protocol uint32) bool {
	return protocol == ProtocolVersion
}

// EnsureSupportedDaemonProtocol refuses to speak to a daemon whose protocol
// this build does not know.
//
// The two protocol numbers alone do not say which `mj` ran. The usual cause
// is a second installation: a `cargo install`ed client sits earlier on PATH
// than the build whose daemon is running, so every command fails here while
// the other binary works, and nothing in the message says where either
// lives. It therefore names both executables and both versions.
func EnsureSupportedDaemonProtocol(metadata DaemonMetadata) error {
	if metadata.ProtocolVersion <= ProtocolVersion {
		return nil
	}
	return errors.New(unsupportedDaemonProtocolMessage(
		metadata.ProtocolVersion,
		DescribeRunningDaemonAndClientBuilds(metadata.Pid, metadata.BuildVersion),
	))
}

// unsupportedDaemonProtocolMessage is the message
// EnsureSupportedDaemonProtocol fails with, given the sentence that names
// both builds, so it can be read without a daemon.
func unsupportedDaemonProtocolMessage(daemonProtocol uint32, builds string) string {
	return fmt.Sprintf("the daemon uses a newer protocol (%d) than this client (%d). %s. "+
		"Put the daemon's directory first on PATH, or reinstall this client from that build.",
		daemonProtocol, ProtocolVersion, builds)
}

// Protocol history, newest last:
// Plan-only review persistence actions were removed.
// Settings can warm draft profile capabilities through the daemon-owned catalog.
// Runtime deltas carry transcript item changes, and a client fetches a
// session's tail from the daemon at its cursor instead of reading SQLite.
// Lifecycle stages can name the harness preparation step a worker reports.
// A pending form can say it is a tool permission and whether it offers Skip.
// A usage report cost is a Result whose Err means the cost is unknown.
// Creation and runtime metadata carry interactive launch-choice provenance.
// New-session creation independently controls whether its container size
// becomes the host's saved default.
// Operator-away action and runtime metadata.
// Structured startup prompts, caller-owned command IDs, and ID withdrawal.
// Terminals no longer save harness titles; the daemon alone projects them.
// Human interface activity can reset the daemon's automatic AFK clock.
// Project removal runs through the daemon-owned database writer.
// Per-profile remembered subagent preferences change runtime metadata shape.
// Explicit Ignore and Suspend preserves checkpoint verification while omitting nested repositories.
// Web viewer access includes the bound local connection address.
// Review role rows carry their child session IDs; older strict clients reject them.
// Dashboards read stored state through the daemon instead of opening the store,
// and client attachments are renewable leases rather than client process IDs.
// Nodes connect with NodeConnect and then speak the node protocol.
// Dashboard startup uses chunked replies, which older clients reject for this reply type.
// Shared state publishes child metadata; launch intent remains in the daemon store.
// Startup seeds runtime cursors with family scope; reply chunks use base64 bytes.
// Clients read and set the daemon host's Git commit author.
// The daemon reports its per-start identity, build and placement instead of
// clients reading its PID and `/proc`, and it serves the configuration that
// owns the store instead of clients opening `config.toml`.
// SessionReview::Inherit adds a value older API clients cannot deserialize.
// Client views no longer decode forwarding phases or turn-review resolutions;
// reviewer capture actions no longer carry turn scope or baselines.
// RuntimeSessionView carries policy-owned config keys; older strict readers reject them.
// Terminal draft persistence carries per-client revisions and clear tombstones.
// The host node is gone: NodeConnect is no longer an action.
// Lifecycle submission acknowledges ownership separately from completion.
// Clients obtain the HTTP API credential over control with ApiCredential.
// The dashboard's path, project and preflight work are daemon actions, and
// closing a cancellable action's connection cancels it.
// Version 91: unauthenticated nonce proof before SSH tunnel credentials.
// Authenticated chunked client uploads and daemon-owned attachment installation.
// Daemon-owned voice credential discovery and uploaded-audio transcription.
// Version 92: streamed uploads, client imports and daemon voice actions.
// Version 93: Antigravity harness identities in session and profile snapshots.
// Version 94: served unread attention, notification dismissal targets and
// unread frontiers.
// Version 95: authenticated daemon-owned login terminal streams.
// Version 95: milestone-4 setup discovery, availability, login status and machine actions.
// Version 97: the daemon decides which sessions are notifications.
// Version 98: container settings use the single resource allocation.
// Version 99: one-shot quota probes for profiles outside the enabled set.
// Version 100: a one-shot quota probe can be forced off the profile's
// schedule; the daemon answers one all-workspaces draft listing.
// Version 101: the daemon answers the capacity service's per-host readings.
// Version 102: review views carry the writing_brief phase and brief-writer role.
// Version 103: configuration carries the top-level `[images]` section (project
// images built by `mj image build`), which older clients' strict config reader
// rejects.
// Version 104: clients read configuration keys they have no field for, so a
// configuration key added later needs no protocol version of its own; only
// the configuration file refuses a key no field reads. `SubagentChoice` is
// the exception and still refuses unknown keys everywhere.
// Version 105: indexed single-item stored transcript reads for notification
// text use chunked replies; legacy count-mode stored projection tails remain
// unchunked.
// Version 107: explicit SessionWiki sync generations and progress watches.
// Version 109: the daemon answers whether first-run setup is due, so a
// dashboard shows the first-run welcome only for an installation that needs it.

const (
	// AlertEventsProtocol is the first protocol with daemon-owned notify-once
	// alert events.
	AlertEventsProtocol uint32 = 109
	// SuspendOnlyCheckpointProtocol: explicit checkpoint actions were
	// removed; legacy requests get a clear refusal.
	SuspendOnlyCheckpointProtocol uint32 = 110
	// QuiescentAdoptionProtocol: adoption streams cancellable quiescence
	// waits before its atomic install.
	QuiescentAdoptionProtocol = SuspendOnlyCheckpointProtocol + 1
	// ToolPermissionCallProtocol: tool permission forms name their
	// transcript call, which older clients reject.
	ToolPermissionCallProtocol = QuiescentAdoptionProtocol + 1
	// RuntimeHostCapacityProtocol: the runtime feed carries host capacity,
	// and clients can refresh it.
	RuntimeHostCapacityProtocol = ToolPermissionCallProtocol + 1
	// RuntimeAvailabilityProtocol: availability checks are requested
	// independently of their runtime feed results.
	RuntimeAvailabilityProtocol        = RuntimeHostCapacityProtocol + 1
	RuntimeSessionMaterializedProtocol = RuntimeAvailabilityProtocol + 1
	RuntimeSessionVerdictsProtocol     = RuntimeSessionMaterializedProtocol + 1
	RuntimeShellInterruptProtocol      = RuntimeSessionVerdictsProtocol + 1
	// RuntimeReviewIdentityProtocol: a review view names its review and the
	// repositories it covers, and a session can have several open. Older
	// readers reject the new fields.
	RuntimeReviewIdentityProtocol = RuntimeShellInterruptProtocol + 1
	// SuspendConsentProtocol: typed suspend consent, suspend preflight, and
	// removal of publication consent and delete_branch.
	SuspendConsentProtocol  = RuntimeReviewIdentityProtocol + 1
	MoveOriginDeltaProtocol = SuspendConsentProtocol + 1
	// SupervisorsProtocol: supervisor delegation adds `supervisors` on
	// session creation/move and runtime feed.
	SupervisorsProtocol = MoveOriginDeltaProtocol + 1
	// OrchestratorsProtocol: orchestrator opt-in is part of the delegation
	// policy.
	OrchestratorsProtocol         = SupervisorsProtocol + 1
	preHTTPSessionActionsProtocol = OrchestratorsProtocol + 1
	// sshHostBareProtocol: SshHostBare adds a locator variant that older
	// clients cannot decode.
	sshHostBareProtocol = preHTTPSessionActionsProtocol + 7
	// unverifiedFeedErrorProtocol adds the unverified_events view error.
	unverifiedFeedErrorProtocol = sshHostBareProtocol + 1
	// Older daemons silently ignore provider_of_profile with an empty profile_id,
	// launching Auto (Primary) instead of placing the copied session.
	providerOfProfileProtocol = unverifiedFeedErrorProtocol + 1
	// FailureCodeProtocol: a failed reply names its reason with
	// `failure_code`, which an older client's strict reader rejects.
	FailureCodeProtocol = providerOfProfileProtocol + 1
	// Version 134, HarnessScopedChoicesProtocol: SubagentChoice and
	// BriefWriterConfig add an optional harness qualifier, which older strict
	// decoders reject.
	HarnessScopedChoicesProtocol = FailureCodeProtocol + 1
	PriorityViewProtocol         = HarnessScopedChoicesProtocol + 1
	PriorityOnlyProtocol         = PriorityViewProtocol + 1
	// StoreFailedViewProtocol adds the store_failed view error, which older
	// clients reject.
	StoreFailedViewProtocol = PriorityOnlyProtocol + 1
	// Older daemons silently ignore the resource of a recovery request, and
	// adopt or destroy whichever of the session's containers they find first.
	recoveryResourceProtocol = StoreFailedViewProtocol + 1
	// relayStateConnectingProtocol renames the relay state "disconnected" to
	// "connecting", which older clients cannot name.
	relayStateConnectingProtocol = recoveryResourceProtocol + 1
	// Recovery destroy now returns an outcome that older unit readers reject.
	recoveryDestroyProtocol = relayStateConnectingProtocol + 1
	// Older clients expect unit results for target tests and reject the new
	// dropped_settings field in Move preparations.
	targetTestResultProtocol = recoveryDestroyProtocol + 1
	// moveRefusalProtocol: a failed Move may carry its refusal, which older
	// strict MoveOperation readers reject.
	moveRefusalProtocol = targetTestResultProtocol + 1
	// moveDrawSettingsProtocol: a Move's account draw carries the Move's
	// attached directories and size, which an older daemon's strict reader
	// rejects.
	moveDrawSettingsProtocol = moveRefusalProtocol + 1
	// A settings save names only forgotten directories instead of the whole
	// list. Older daemons reject this field in their strict request reader.
	forgottenMountSourcesProtocol = moveDrawSettingsProtocol + 1
	// Older clients reject container_resize in a Move preparation.
	moveResizeProtocol = forgottenMountSourcesProtocol + 1
	// decisionImageProtocol: a Decision Card's evidence may hold image
	// blocks, which an older terminal's strict decoder rejects, losing the
	// whole decision stream.
	decisionImageProtocol = moveResizeProtocol + 1
	// resumeMissingDirectoryProtocol: a resume preflight may answer
	// missing_directory, and a bare directory preflight may carry
	// plain_directory. An older strict reader rejects both.
	resumeMissingDirectoryProtocol = decisionImageProtocol + 1
	ProtocolVersion                = resumeMissingDirectoryProtocol
	MaxFrameBytes                  = 8 * 1024 * 1024
	// StopTimeout is how long a daemon is given to exit after it accepts a
	// stop.
	//
	// Stopping cancels a token and returns immediately; the daemon then
	// unwinds its session manager, its phone server and its pollers. That is
	// normally fast, but a daemon whose database has been migrated out from
	// under it fails every read while it winds down and has been observed
	// taking over five seconds — which the previous five-second bound missed
	// by a fraction, reporting a stop that had in fact worked as `did not
	// stop` and aborting the restart that depended on it.
	StopTimeout = 30 * time.Second
	// StopDrainTimeout is how long a requested stop may take: the daemon
	// waits up to 60 seconds for session destroys in flight (#1191) before it
	// winds down.
	StopDrainTimeout = 90 * time.Second
	RetryDelay       = 40 * time.Millisecond
)

// PreflightRepository is one configured repository's network clone and
// publication destinations. URLs have already been passed through the shared
// display sanitizer before they reach a phone.
type PreflightRepository struct {
	ID            string   `json:"id"`
	FetchURL      string   `json:"fetch_url"`
	DefaultBranch string   `json:"default_branch"`
	PushURLs      []string `json:"push_urls"`
}

func (v PreflightRepository) MarshalJSON() ([]byte, error) {
	type plain PreflightRepository
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *PreflightRepository) UnmarshalJSON(data []byte) error {
	type plain PreflightRepository
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// PreflightNew is what a preflight found. Isolated sessions expose their
// complete network source plan so the person can review it before creation.
// Raw-local targets leave the plan empty because they use the selected
// checkout directly; isolated targets set LocalChangesExcluded to make the
// copy boundary explicit.
type PreflightNew struct {
	BundleSize       *core.HostContainerSize `json:"bundle_size,omitempty" serde:"default"`
	ProjectDirectory *string                 `json:"project_directory,omitempty" serde:"default"`
	// PlainDirectory is why a bare directory is a plain folder rather than a
	// committed Git checkout. Empty means a committed checkout, or no bare
	// directory. A plain folder cannot receive saved edits.
	PlainDirectory       core.PlainDirectoryReason   `json:"plain_directory,omitempty" serde:"default"`
	ManagedWorktree      core.ManagedWorktreeOptions `json:"managed_worktree" serde:"default"`
	RemoteRepairs        []core.LocalRemoteRepair    `json:"remote_repairs" serde:"default"`
	DirtyRepositories    []string                    `json:"dirty_repositories" serde:"default"`
	RemoteRepositories   []PreflightRepository       `json:"remote_repositories" serde:"default"`
	LocalChangesExcluded bool                        `json:"local_changes_excluded"`
	// ReviewNotice is why creating this session turns its review off, when
	// it will, in the language of the request that asked.
	ReviewNotice *string `json:"review_notice,omitempty" serde:"default"`
	// ReviewNoticeWords is ReviewNotice in pieces. The daemon fills both,
	// with ReviewNotice in English, and the route that answers words it
	// for its reader (In).
	ReviewNoticeWords *l10n.Message `json:"-"`
}

// In is the preflight as a reader of l's language reads it.
func (v PreflightNew) In(l l10n.Localizer) PreflightNew {
	if v.ReviewNoticeWords != nil {
		worded := v.ReviewNoticeWords.In(l)
		v.ReviewNotice = &worded
	}
	return v
}

func (v PreflightNew) MarshalJSON() ([]byte, error) {
	type plain PreflightNew
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *PreflightNew) UnmarshalJSON(data []byte) error {
	type plain PreflightNew
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

type NewSessionPreflightRequest struct {
	AdditionalMounts []core.AdditionalMount   `json:"additional_mounts" serde:"default"`
	RemoteRepairs    []core.LocalRemoteRepair `json:"remote_repairs" serde:"default"`
	WorkspaceID      string                   `json:"workspace_id" serde:"default"`
	ProfileID        string                   `json:"profile_id"`
	BundleID         string                   `json:"bundle_id"`
	TargetID         string                   `json:"target_id"`
	ProjectDirectory *string                  `json:"project_directory" serde:"default"`
}

func (v NewSessionPreflightRequest) MarshalJSON() ([]byte, error) {
	type plain NewSessionPreflightRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *NewSessionPreflightRequest) UnmarshalJSON(data []byte) error {
	type plain NewSessionPreflightRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// IdentityProof is the domain-separated proof shared by the daemon and SSH
// transport: HMAC-SHA256 keyed by the token over a fixed label and the
// nonce. Compare its Sum with hmac.Equal.
func IdentityProof(token, nonce string) hash.Hash {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte("mj-daemon-identity-v1"))
	mac.Write([]byte(nonce))
	return mac
}

// DaemonReplyDebug is DaemonReply's Debug, for callers outside this package
// that report an unexpected reply with `{reply:?}`.
func DaemonReplyDebug(reply DaemonReply) string { return daemonReplyDebug(reply) }

// daemonReplyDebug names a reply for "unexpected reply" errors, as Rust's
// `{reply:?}` does.
func daemonReplyDebug(reply DaemonReply) string {
	name := strings.TrimPrefix(fmt.Sprintf("%T", reply), "client.DaemonReply")
	// A unit variant prints as its bare name.
	if value := reflect.ValueOf(reply); value.Kind() == reflect.Struct && value.NumField() == 0 {
		return name
	}
	return fmt.Sprintf("%s%+v", name, reply)
}

// daemonExpect is a reply of the type a request expects, or the request's
// error, or an error naming the unexpected reply after the given prefix.
func daemonExpect[R DaemonReply](reply DaemonReply, err error, unexpected string) (R, error) {
	var zero R
	if err != nil {
		return zero, err
	}
	if matched, ok := reply.(R); ok {
		return matched, nil
	}
	return zero, fmt.Errorf("%s %s", unexpected, daemonReplyDebug(reply))
}

// daemonExpectDone is daemonExpect for requests answered with Done.
func daemonExpectDone(reply DaemonReply, err error, unexpected string) error {
	_, err = daemonExpect[DaemonReplyDone](reply, err, unexpected)
	return err
}

// --- serde encoding shared by this package's wire types ---

// DaemonResult is Rust's Result<T, String> as serde writes it: {"Ok": value}
// or {"Err": "message"}.
type DaemonResult[T any] struct {
	Ok T
	// Err is the error text; nil for Ok.
	Err *string
}

// DaemonOk is a successful DaemonResult.
func DaemonOk[T any](value T) DaemonResult[T] {
	return DaemonResult[T]{Ok: value}
}

// DaemonErr is a failed DaemonResult.
func DaemonErr[T any](message string) DaemonResult[T] {
	return DaemonResult[T]{Err: &message}
}

func (r DaemonResult[T]) MarshalJSON() ([]byte, error) {
	if r.Err != nil {
		body, err := wiretypes.DaemonMarshalJSON(*r.Err)
		if err != nil {
			return nil, err
		}
		return wiretypes.DaemonExternalJSON("Err", body)
	}
	body, err := wiretypes.DaemonMarshalValue(r.Ok)
	if err != nil {
		return nil, err
	}
	return wiretypes.DaemonExternalJSON("Ok", body)
}

func (r *DaemonResult[T]) UnmarshalJSON(data []byte) error {
	name, body, err := wiretypes.DaemonSplitExternal(data)
	if err != nil {
		return err
	}
	switch name {
	case "Ok":
		*r = DaemonResult[T]{}
		return wiretypes.DaemonDecodeValue(body, &r.Ok)
	case "Err":
		var message string
		if err := wiretypes.DaemonDecodeValue(body, &message); err != nil {
			return err
		}
		*r = DaemonResult[T]{Err: &message}
		return nil
	}
	return wiretypes.DaemonUnknownVariant(name, []string{"Ok", "Err"})
}

func init() {
	wiretypes.DaemonRegister(UnmarshalDaemonActionJSON)
	wiretypes.DaemonRegister(UnmarshalDaemonReplyJSON)
	wiretypes.DaemonRegister(UnmarshalSessionLifecycleRequestJSON)
	wiretypes.DaemonRegister(UnmarshalWebViewerStatusJSON)
	wiretypes.DaemonRegister(UnmarshalWikiSyncOutcomeJSON)
	wiretypes.DaemonRegister(UnmarshalWebViewerAccessJSON)
	wiretypes.DaemonRegister(UnmarshalWebViewerRecoveryJSON)
	wiretypes.DaemonRegister(UnmarshalReviewerActionJSON)
	wiretypes.DaemonRegister(UnmarshalReviewerOutcomeJSON)
	wiretypes.DaemonRegister(UnmarshalTerminalInputJSON)
	wiretypes.DaemonRegister(UnmarshalTerminalOutputJSON)
}
