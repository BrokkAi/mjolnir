// Port of mj-core/src/suspend_consent.rs.

// Typed suspend/move consent and preflight contracts shared across the
// checkpoint engine, daemon wire protocol, store, CLI, TUI, and web viewer.

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// UnreadableIdentityPrefix marks fallback metadata identities for unreadable
// untracked files.
const UnreadableIdentityPrefix = "unreadable:"

// InterruptRefusalHint is the shared hint token for suspend refusals that
// explicit interrupt consent bypasses: the flag the refusal names. The daemon
// words a refusal in the language of the client that asked, and a flag stays
// as it is in every language, which the words around it do not (see
// TestEveryInterruptSuspendRefusalNamesTheFlagInEveryLanguage).
const InterruptRefusalHint = "--interrupt"

// IsInterruptSuspendRefusal reports whether a suspend refusal is one that
// explicit interrupt consent bypasses.
func IsInterruptSuspendRefusal(err string) bool {
	return strings.Contains(err, InterruptRefusalHint)
}

type CheckoutKey struct {
	RepositoryID string `json:"repository_id"`
	CheckoutPath string `json:"checkout_path"`
}

// DefaultCheckoutKey is Rust's Default: the `workspace` repository with an
// empty checkout path.
func DefaultCheckoutKey() CheckoutKey { return CheckoutKey{RepositoryID: "workspace"} }

func (k *CheckoutKey) UnmarshalJSON(data []byte) error {
	type plain CheckoutKey
	if err := agentRequireFields(data, "repository_id", "checkout_path"); err != nil {
		return err
	}
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*k = CheckoutKey(decoded)
	return nil
}

func (k CheckoutKey) equal(other CheckoutKey) bool {
	return k.RepositoryID == other.RepositoryID && comparePaths(k.CheckoutPath, other.CheckoutPath) == 0
}

// FileIdentity is a file's content identity, as hex (serde transparent).
type FileIdentity string

func NewFileIdentity(hex string) FileIdentity { return FileIdentity(hex) }

func (i FileIdentity) AsStr() string { return string(i) }

// UntrackedItemKind names an UntrackedItem variant; the values are the wire
// tags.
type UntrackedItemKind string

const (
	UntrackedItemPath             UntrackedItemKind = "Path"
	UntrackedItemNestedRepository UntrackedItemKind = "NestedRepository"
	UntrackedItemStash            UntrackedItemKind = "Stash"
	UntrackedItemKeepDirFile      UntrackedItemKind = "KeepDirFile"
)

// UntrackedItem is one thing a checkpoint would not keep. Path and Identity
// belong to Path, NestedRepository and KeepDirFile; Commit and Message to
// Stash. Serialized externally tagged, as serde writes the Rust enum.
type UntrackedItem struct {
	Kind     UntrackedItemKind
	Checkout CheckoutKey
	Path     string
	Identity FileIdentity
	Commit   string
	Message  string
}

// HasUnreadableIdentity reports whether this item's identity is the fallback
// for a file that could not be read, which no shown consent can authorize.
func (i UntrackedItem) HasUnreadableIdentity() bool {
	switch i.Kind {
	case UntrackedItemPath, UntrackedItemNestedRepository, UntrackedItemKeepDirFile:
		return strings.HasPrefix(i.Identity.AsStr(), UnreadableIdentityPrefix)
	case UntrackedItemStash:
		return false
	}
	panic(fmt.Sprintf("unclassified untracked item kind %v", i.Kind))
}

type untrackedItemFile struct {
	Checkout *CheckoutKey  `json:"checkout"`
	Path     *string       `json:"path"`
	Identity *FileIdentity `json:"identity"`
}

type untrackedItemStash struct {
	Checkout *CheckoutKey `json:"checkout"`
	Commit   *string      `json:"commit"`
	Message  *string      `json:"message"`
}

func (i UntrackedItem) MarshalJSON() ([]byte, error) {
	var body any
	switch i.Kind {
	case UntrackedItemPath, UntrackedItemNestedRepository, UntrackedItemKeepDirFile:
		body = untrackedItemFile{Checkout: &i.Checkout, Path: &i.Path, Identity: &i.Identity}
	case UntrackedItemStash:
		body = untrackedItemStash{Checkout: &i.Checkout, Commit: &i.Commit, Message: &i.Message}
	default:
		return nil, fmt.Errorf("invalid untracked item kind %q", i.Kind)
	}
	return json.Marshal(map[string]any{string(i.Kind): body})
}

func (i *UntrackedItem) UnmarshalJSON(data []byte) error {
	var tagged map[string]json.RawMessage
	if err := json.Unmarshal(data, &tagged); err != nil {
		return err
	}
	if len(tagged) != 1 {
		return errors.New("invalid type: expected an UntrackedItem variant")
	}
	for tag, body := range tagged {
		switch kind := UntrackedItemKind(tag); kind {
		case UntrackedItemPath, UntrackedItemNestedRepository, UntrackedItemKeepDirFile:
			var file untrackedItemFile
			if err := json.Unmarshal(body, &file); err != nil {
				return err
			}
			switch {
			case file.Checkout == nil:
				return errors.New("missing field `checkout`")
			case file.Path == nil:
				return errors.New("missing field `path`")
			case file.Identity == nil:
				return errors.New("missing field `identity`")
			}
			*i = UntrackedItem{Kind: kind, Checkout: *file.Checkout, Path: *file.Path, Identity: *file.Identity}
		case UntrackedItemStash:
			var stash untrackedItemStash
			if err := json.Unmarshal(body, &stash); err != nil {
				return err
			}
			switch {
			case stash.Checkout == nil:
				return errors.New("missing field `checkout`")
			case stash.Commit == nil:
				return errors.New("missing field `commit`")
			case stash.Message == nil:
				return errors.New("missing field `message`")
			}
			*i = UntrackedItem{Kind: kind, Checkout: *stash.Checkout, Commit: *stash.Commit, Message: *stash.Message}
		default:
			return fmt.Errorf("unknown variant `%s`, expected one of `Path`, `NestedRepository`, `Stash`, `KeepDirFile`", tag)
		}
	}
	return nil
}

// Equal is Rust's PartialEq: paths compare by component.
func (i UntrackedItem) Equal(other UntrackedItem) bool {
	return i.Kind == other.Kind && i.Checkout.equal(other.Checkout) &&
		comparePaths(i.Path, other.Path) == 0 && i.Identity == other.Identity &&
		i.Commit == other.Commit && i.Message == other.Message
}

// ConsentKind names a consent variant: none, any, or exactly what was shown.
type ConsentKind int

const (
	ConsentNone ConsentKind = iota
	ConsentAny
	ConsentShown
)

func marshalConsent[T any](kind ConsentKind, shown []T) ([]byte, error) {
	switch kind {
	case ConsentNone:
		return []byte(`"None"`), nil
	case ConsentAny:
		return []byte(`"Any"`), nil
	case ConsentShown:
		if shown == nil {
			shown = []T{}
		}
		return json.Marshal(map[string][]T{"Shown": shown})
	}
	return nil, fmt.Errorf("invalid consent kind %d", kind)
}

func unmarshalConsent[T any](data []byte) (ConsentKind, []T, error) {
	var unit string
	if err := json.Unmarshal(data, &unit); err == nil {
		switch unit {
		case "None":
			return ConsentNone, nil, nil
		case "Any":
			return ConsentAny, nil, nil
		case "Shown":
			return 0, nil, errors.New("invalid type: unit variant, expected newtype variant")
		}
		return 0, nil, fmt.Errorf("unknown variant `%s`, expected one of `None`, `Any`, `Shown`", unit)
	}
	var tagged map[string]json.RawMessage
	if err := json.Unmarshal(data, &tagged); err != nil {
		return 0, nil, err
	}
	body, ok := tagged["Shown"]
	if len(tagged) != 1 || !ok {
		return 0, nil, errors.New("unknown variant, expected one of `None`, `Any`, `Shown`")
	}
	var shown []T
	if err := json.Unmarshal(body, &shown); err != nil {
		return 0, nil, err
	}
	if shown == nil {
		return 0, nil, errors.New("invalid type: null, expected a sequence")
	}
	return ConsentShown, shown, nil
}

// UntrackedConsent is what untracked state the person agreed to lose. The
// zero value is ConsentNone.
type UntrackedConsent struct {
	Kind  ConsentKind
	Shown []UntrackedItem
}

func (c UntrackedConsent) MarshalJSON() ([]byte, error) { return marshalConsent(c.Kind, c.Shown) }

func (c *UntrackedConsent) UnmarshalJSON(data []byte) error {
	kind, shown, err := unmarshalConsent[UntrackedItem](data)
	if err != nil {
		return err
	}
	*c = UntrackedConsent{Kind: kind, Shown: shown}
	return nil
}

func (c *UntrackedConsent) IsNone() bool { return c.Kind == ConsentNone }

func (c *UntrackedConsent) Covers(item *UntrackedItem) bool {
	switch c.Kind {
	case ConsentNone:
		return false
	case ConsentAny:
		return true
	case ConsentShown:
		if item.HasUnreadableIdentity() {
			return false
		}
		for _, shown := range c.Shown {
			if shown.Equal(*item) {
				return true
			}
		}
		return false
	}
	panic(fmt.Sprintf("unclassified consent kind %v", c.Kind))
}

type GitOperationKind string

const (
	GitOperationKindMerge      GitOperationKind = "Merge"
	GitOperationKindRebase     GitOperationKind = "Rebase"
	GitOperationKindCherryPick GitOperationKind = "CherryPick"
	GitOperationKindRevert     GitOperationKind = "Revert"
	GitOperationKindAm         GitOperationKind = "Am"
	GitOperationKindBisect     GitOperationKind = "Bisect"
)

func (k *GitOperationKind) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	switch kind := GitOperationKind(text); kind {
	case GitOperationKindMerge, GitOperationKindRebase, GitOperationKindCherryPick,
		GitOperationKindRevert, GitOperationKindAm, GitOperationKindBisect:
		*k = kind
		return nil
	}
	return fmt.Errorf("unknown variant `%s`, expected one of `Merge`, `Rebase`, `CherryPick`, `Revert`, `Am`, `Bisect`", text)
}

// String is Rust's Display: the Git command's name.
func (k GitOperationKind) String() string { //l10n:ignore Git's own name for the operation
	switch k {
	case GitOperationKindMerge:
		return "merge"
	case GitOperationKindRebase:
		return "rebase"
	case GitOperationKindCherryPick:
		return "cherry-pick"
	case GitOperationKindRevert:
		return "revert"
	case GitOperationKindAm:
		return "am"
	case GitOperationKindBisect:
		return "bisect"
	}
	return string(k)
}

type GitOperation struct {
	Checkout CheckoutKey      `json:"checkout"`
	Kind     GitOperationKind `json:"kind"`
}

func (o *GitOperation) UnmarshalJSON(data []byte) error {
	type plain GitOperation
	if err := agentRequireFields(data, "checkout", "kind"); err != nil {
		return err
	}
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*o = GitOperation(decoded)
	return nil
}

// ShownOperation is an in-progress Git operation the person was shown.
type ShownOperation = GitOperation

// OperationConsent is which in-progress Git operations the person agreed to
// abort. The zero value is ConsentNone.
type OperationConsent struct {
	Kind  ConsentKind
	Shown []ShownOperation
}

func (c OperationConsent) MarshalJSON() ([]byte, error) { return marshalConsent(c.Kind, c.Shown) }

func (c *OperationConsent) UnmarshalJSON(data []byte) error {
	kind, shown, err := unmarshalConsent[ShownOperation](data)
	if err != nil {
		return err
	}
	*c = OperationConsent{Kind: kind, Shown: shown}
	return nil
}

func (c *OperationConsent) IsNone() bool { return c.Kind == ConsentNone }

func (c *OperationConsent) Covers(operation *ShownOperation) bool {
	switch c.Kind {
	case ConsentNone:
		return false
	case ConsentAny:
		return true
	case ConsentShown:
		for _, shown := range c.Shown {
			if shown.Kind == operation.Kind && shown.Checkout.equal(operation.Checkout) {
				return true
			}
		}
		return false
	}
	panic(fmt.Sprintf("unclassified consent kind %v", c.Kind))
}

type CaptureConsent struct {
	Untracked  UntrackedConsent `json:"untracked"`
	Operations OperationConsent `json:"operations"`
	// MoveKeep: older workers ignore this field and keep requiring consent
	// for these files. They cannot silently discard them because of the new
	// exemption.
	MoveKeep *MoveKeep `json:"move_keep,omitempty"`
}

// SuspendConsent is the consent persisted on `sessions.closing_consent`
// when a suspend is accepted, and sent over the daemon wire and HTTP API.
// Serialized with deny_unknown_fields.
type SuspendConsent struct {
	Interrupt           bool             `json:"interrupt,omitempty"`
	DiscardUntracked    UntrackedConsent `json:"discard_untracked"`
	AbortOperations     OperationConsent `json:"abort_operations"`
	WithoutCheckpoint   bool             `json:"without_checkpoint"`
	ConfirmNoCheckpoint bool             `json:"confirm_no_checkpoint,omitempty"`
	// HistoryOnly saves a verified checkpoint of the conversation history
	// and native harness artifacts without the workspace's Git state.
	HistoryOnly bool `json:"history_only,omitempty"`
}

// Validate refuses a history-only suspend that also skips the checkpoint.
func (c *SuspendConsent) Validate() error {
	if c.WithoutCheckpoint && c.HistoryOnly {
		return RefusalPreconditionf("history-only and without-checkpoint suspend are mutually exclusive")
	}
	return nil
}

func (c *SuspendConsent) UnmarshalJSON(data []byte) error {
	type plain SuspendConsent
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded); err != nil {
		return err
	}
	*c = SuspendConsent(decoded)
	return nil
}

func (c *SuspendConsent) CaptureConsent() CaptureConsent {
	return CaptureConsent{
		Untracked:  UntrackedConsent{Kind: c.DiscardUntracked.Kind, Shown: append([]UntrackedItem(nil), c.DiscardUntracked.Shown...)},
		Operations: OperationConsent{Kind: c.AbortOperations.Kind, Shown: append([]ShownOperation(nil), c.AbortOperations.Shown...)},
	}
}

type UntrackedPath struct {
	Checkout CheckoutKey  `json:"checkout"`
	Path     string       `json:"path"`
	Bytes    uint64       `json:"bytes"`
	Identity FileIdentity `json:"identity"`
}

func (p *UntrackedPath) UnmarshalJSON(data []byte) error {
	type plain UntrackedPath
	if err := agentRequireFields(data, "checkout", "path", "bytes", "identity"); err != nil {
		return err
	}
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*p = UntrackedPath(decoded)
	return nil
}

// SuspendUntrackedStash is serialized with deny_unknown_fields.
type SuspendUntrackedStash struct {
	Checkout CheckoutKey `json:"checkout"`
	Commit   string      `json:"commit"`
	Message  string      `json:"message"`
}

func (s *SuspendUntrackedStash) UnmarshalJSON(data []byte) error {
	type plain SuspendUntrackedStash
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "checkout", "commit", "message"); err != nil {
		return err
	}
	*s = SuspendUntrackedStash(decoded)
	return nil
}

// KeepDirEntry is serialized with deny_unknown_fields.
type KeepDirEntry struct {
	Checkout CheckoutKey  `json:"checkout"`
	Path     string       `json:"path"`
	Bytes    uint64       `json:"bytes"`
	Identity FileIdentity `json:"identity"`
}

func (e *KeepDirEntry) UnmarshalJSON(data []byte) error {
	type plain KeepDirEntry
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "checkout", "path", "bytes", "identity"); err != nil {
		return err
	}
	*e = KeepDirEntry(decoded)
	return nil
}

// SuspendBlocker is serialized with deny_unknown_fields.
type SuspendBlocker struct {
	Kind   string   `json:"kind"`
	Paths  []string `json:"paths"`
	Remedy string   `json:"remedy"`
}

// SuspendBlockerUnsealedMoveSource is the kind of the blocker for a Move
// cancelled across targets before it sealed a checkpoint. It comes from the
// Move's record, not from Git, so it names no paths and the session's agent
// cannot clear it.
const SuspendBlockerUnsealedMoveSource = "unsealed_move_source"

// Title is the blocker's human title; an unknown (or legacy Debug) kind is
// shown as it is. It is English: it goes into the prompt that asks the agent
// to clear the blockers and into the daemon's refusal.
func (b *SuspendBlocker) Title() string { return b.title(l10n.For(l10n.English)) }

// DisplayTitle is Title in the interface's language, for the terminal.
func (b *SuspendBlocker) DisplayTitle() string { return b.title(l10n.Current()) }

func (b *SuspendBlocker) title(l l10n.Localizer) string {
	switch kind := b.NormalizedKind(); kind {
	case "untracked":
		return l.T("Untracked items")
	case "operation_in_progress":
		return l.T("Git operation in progress")
	case "dirty_submodule":
		return l.T("Dirty submodule")
	case "missing_managed_origin":
		return l.T("Missing Git origin")
	case "origin_removed_by_teardown":
		return l.T("Origin depends on clone")
	case "unrepresented_git_state":
		return l.T("External worktrees & Git state")
	case "hidden_tracked_edits":
		return l.T("Hidden tracked edits")
	case "intent_to_add":
		return l.T("Intent-to-add files")
	case "untracked_submodule_registration":
		return l.T("Untracked submodule registration")
	case "tracked_keep_files":
		return l.T("Tracked .mj/keep files")
	case SuspendBlockerUnsealedMoveSource:
		return l.T("Cancelled Move without a sealed checkpoint")
	default:
		return kind
	}
}

// IsAutoFixable says whether Mjolnir can repair the blocker itself.
func (b *SuspendBlocker) IsAutoFixable() bool {
	kind := b.NormalizedKind()
	return kind == "hidden_tracked_edits" || kind == "unrepresented_git_state"
}

// NormalizedKind is the snake_case kind code, also for a legacy Rust Debug
// `SnapshotRefused` string emitted by an older remote worker.
func (b *SuspendBlocker) NormalizedKind() string {
	raw := b.Kind
	prefix := raw
	if end := strings.IndexFunc(raw, func(c rune) bool {
		return !(c < 0x80 && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'))
	}); end >= 0 {
		prefix = raw[:end]
	}
	switch prefix {
	case "Untracked", "untracked":
		return "untracked"
	case "OperationInProgress", "operation_in_progress":
		return "operation_in_progress"
	case "DirtySubmodule", "dirty_submodule":
		return "dirty_submodule"
	case "MissingManagedOrigin", "missing_managed_origin":
		return "missing_managed_origin"
	case "OriginRemovedByTeardown", "origin_removed_by_teardown":
		return "origin_removed_by_teardown"
	case "UnrepresentedGitState", "unrepresented_git_state":
		return "unrepresented_git_state"
	case "HiddenTrackedEdits", "hidden_tracked_edits":
		return "hidden_tracked_edits"
	case "IntentToAdd", "intent_to_add":
		return "intent_to_add"
	case "UntrackedSubmoduleRegistration", "untracked_submodule_registration":
		return "untracked_submodule_registration"
	case "TrackedKeepFiles", "tracked_keep_files":
		return "tracked_keep_files"
	}
	return raw
}

// HasAutoFixableBlockers says whether any blocker can be repaired by
// Mjolnir.
func (p *SuspendPreflight) HasAutoFixableBlockers() bool {
	for index := range p.Blockers {
		if p.Blockers[index].IsAutoFixable() {
			return true
		}
	}
	return false
}

// FormatSuspendBlockers is the human-readable refusal for a direct
// `mj suspend` that still has blockers.
func FormatSuspendBlockers(blockers []SuspendBlocker) string {
	var text strings.Builder
	text.WriteString("Cannot suspend until these blockers are resolved:\n")
	for index := range blockers {
		blocker := &blockers[index]
		text.WriteByte('\n')
		number := index + 1
		title := blocker.Title()
		switch count := len(blocker.Paths); count {
		case 0:
			fmt.Fprintf(&text, "%d. %s\n", number, title)
		case 1:
			fmt.Fprintf(&text, "%d. %s (1 item)\n", number, title)
		default:
			fmt.Fprintf(&text, "%d. %s (%d items)\n", number, title, count)
		}
		for _, path := range blocker.Paths {
			fmt.Fprintf(&text, "  - %s\n", path)
		}
		fmt.Fprintf(&text, "  Fix: %s\n", blocker.Remedy)
	}
	return text.String()
}

// FormatBlockerCleanupPrompt is the prompt that asks a session to resolve
// its suspend blockers.
func FormatBlockerCleanupPrompt(blockers []SuspendBlocker) string {
	var text strings.Builder
	text.WriteString("Inspect and resolve these suspend blockers. Preserve or push wanted work, then report when ready to suspend.\n")
	for index := range blockers {
		blocker := &blockers[index]
		fmt.Fprintf(&text, "\n%s\n", blocker.Title())
		for _, path := range blocker.Paths {
			fmt.Fprintf(&text, "- %s\n", path)
		}
		fmt.Fprintf(&text, "Fix: %s\n", blocker.Remedy)
	}
	return text.String()
}

func (b SuspendBlocker) MarshalJSON() ([]byte, error) {
	type plain SuspendBlocker
	b.Paths = workerLaunchNonNilSlice(b.Paths)
	return json.Marshal(plain(b))
}

func (b *SuspendBlocker) UnmarshalJSON(data []byte) error {
	type plain SuspendBlocker
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "kind", "paths", "remedy"); err != nil {
		return err
	}
	*b = SuspendBlocker(decoded)
	return nil
}

// ExistingCheckpointSummary is serialized with deny_unknown_fields.
type ExistingCheckpointSummary struct {
	Verified   bool    `json:"verified"`
	CreatedAt  *string `json:"created_at,omitempty"`
	AgeSeconds *uint64 `json:"age_seconds,omitempty"`
}

func (s *ExistingCheckpointSummary) UnmarshalJSON(data []byte) error {
	type plain ExistingCheckpointSummary
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "verified"); err != nil {
		return err
	}
	*s = ExistingCheckpointSummary(decoded)
	return nil
}

// DryRunEstimate is serialized with deny_unknown_fields.
type DryRunEstimate struct {
	GitDeltaBytes             *uint64 `json:"git_delta_bytes,omitempty"`
	GitDeltaUnavailableReason *string `json:"git_delta_unavailable_reason,omitempty"`
	SessionStateBytes         *uint64 `json:"session_state_bytes,omitempty"`
	KeepDirBytes              uint64  `json:"keep_dir_bytes"`
	TransferRoute             *string `json:"transfer_route,omitempty"`
}

func (e *DryRunEstimate) UnmarshalJSON(data []byte) error {
	type plain DryRunEstimate
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "keep_dir_bytes"); err != nil {
		return err
	}
	*e = DryRunEstimate(decoded)
	return nil
}

// WorkerPreflightRepo is target-side input for `mj-worker suspend-preflight
// --spec -`. Serialized with deny_unknown_fields.
type WorkerPreflightRepo struct {
	ID             string    `json:"id"`
	Path           string    `json:"path"`
	Raw            bool      `json:"raw"`
	ExcludeCommits *[]string `json:"exclude_commits,omitempty"`
	KeepDir        *string   `json:"keep_dir,omitempty"`
	OriginOverride *string   `json:"origin_override,omitempty"`
	// AcceptedOriginOverride is serialized only when set.
	AcceptedOriginOverride bool `json:"accepted_origin_override,omitempty"`
}

func (r *WorkerPreflightRepo) UnmarshalJSON(data []byte) error {
	type plain WorkerPreflightRepo
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "id", "path"); err != nil {
		return err
	}
	*r = WorkerPreflightRepo(decoded)
	return nil
}

// WorkerSuspendPreflightSpec is serialized with deny_unknown_fields.
type WorkerSuspendPreflightSpec struct {
	SessionID    string                `json:"session_id"`
	Repositories []WorkerPreflightRepo `json:"repositories"`
	DryRun       bool                  `json:"dry_run"`
	// IncludeOrigins is serialized only when set.
	IncludeOrigins bool `json:"include_origins,omitempty"`
}

func (s WorkerSuspendPreflightSpec) MarshalJSON() ([]byte, error) {
	type plain WorkerSuspendPreflightSpec
	s.Repositories = workerLaunchNonNilSlice(s.Repositories)
	return json.Marshal(plain(s))
}

func (s *WorkerSuspendPreflightSpec) UnmarshalJSON(data []byte) error {
	type plain WorkerSuspendPreflightSpec
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "session_id", "repositories"); err != nil {
		return err
	}
	*s = WorkerSuspendPreflightSpec(decoded)
	return nil
}

// WorkerSuspendPreflightResult is serialized with deny_unknown_fields.
type WorkerSuspendPreflightResult struct {
	// AcceptedOrigins is serialized only when present; a value is null for a
	// repository with no origin.
	AcceptedOrigins    *map[string]*string     `json:"accepted_origins,omitempty"`
	Untracked          []UntrackedPath         `json:"untracked"`
	NestedRepositories []UntrackedPath         `json:"nested_repositories"`
	UntrackedStashes   []SuspendUntrackedStash `json:"untracked_stashes"`
	KeepDirEntries     []KeepDirEntry          `json:"keep_dir_entries"`
	KeepDirBytes       uint64                  `json:"keep_dir_bytes"`
	Operations         []ShownOperation        `json:"operations"`
	Raw                bool                    `json:"raw"`
	Blockers           []SuspendBlocker        `json:"blockers"`
	DryRun             *DryRunEstimate         `json:"dry_run,omitempty"`
}

func (r WorkerSuspendPreflightResult) MarshalJSON() ([]byte, error) {
	type plain WorkerSuspendPreflightResult
	r.Untracked = workerLaunchNonNilSlice(r.Untracked)
	r.NestedRepositories = workerLaunchNonNilSlice(r.NestedRepositories)
	r.UntrackedStashes = workerLaunchNonNilSlice(r.UntrackedStashes)
	r.KeepDirEntries = workerLaunchNonNilSlice(r.KeepDirEntries)
	r.Operations = workerLaunchNonNilSlice(r.Operations)
	r.Blockers = workerLaunchNonNilSlice(r.Blockers)
	return json.Marshal(plain(r))
}

func (r *WorkerSuspendPreflightResult) UnmarshalJSON(data []byte) error {
	type plain WorkerSuspendPreflightResult
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded); err != nil {
		return err
	}
	*r = WorkerSuspendPreflightResult(decoded)
	return nil
}

// SuspendPreflight is serialized with deny_unknown_fields.
type SuspendPreflight struct {
	// AcceptedOrigins is never serialized.
	AcceptedOrigins         map[string]AcceptedOrigin  `json:"-"`
	SessionID               string                     `json:"session_id"`
	Untracked               []UntrackedPath            `json:"untracked"`
	NestedRepositories      []UntrackedPath            `json:"nested_repositories"`
	UntrackedStashes        []SuspendUntrackedStash    `json:"untracked_stashes"`
	KeepDirEntries          []KeepDirEntry             `json:"keep_dir_entries"`
	KeepDirBytes            uint64                     `json:"keep_dir_bytes"`
	Operations              []ShownOperation           `json:"operations"`
	Raw                     bool                       `json:"raw"`
	Interrupting            bool                       `json:"interrupting"`
	ChildrenNotHandedBack   []string                   `json:"children_not_handed_back"`
	OwningChildrenToSuspend uint64                     `json:"owning_children_to_suspend,omitempty"`
	Blockers                []SuspendBlocker           `json:"blockers"`
	ExistingCheckpoint      *ExistingCheckpointSummary `json:"existing_checkpoint,omitempty"`
	DryRun                  *DryRunEstimate            `json:"dry_run,omitempty"`
}

func (p SuspendPreflight) MarshalJSON() ([]byte, error) {
	type plain SuspendPreflight
	p.Untracked = workerLaunchNonNilSlice(p.Untracked)
	p.NestedRepositories = workerLaunchNonNilSlice(p.NestedRepositories)
	p.UntrackedStashes = workerLaunchNonNilSlice(p.UntrackedStashes)
	p.KeepDirEntries = workerLaunchNonNilSlice(p.KeepDirEntries)
	p.Operations = workerLaunchNonNilSlice(p.Operations)
	p.ChildrenNotHandedBack = workerLaunchNonNilSlice(p.ChildrenNotHandedBack)
	p.Blockers = workerLaunchNonNilSlice(p.Blockers)
	return json.Marshal(plain(p))
}

func (p *SuspendPreflight) UnmarshalJSON(data []byte) error {
	type plain SuspendPreflight
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "session_id"); err != nil {
		return err
	}
	*p = SuspendPreflight(decoded)
	return nil
}

// OwningChildrenSuspendWarning is in English: the API carries it.
func OwningChildrenSuspendWarning(count uint64) (string, bool) {
	return owningChildrenSuspendWarning(count, l10n.For(l10n.English))
}

// DisplayOwningChildrenSuspendWarning is OwningChildrenSuspendWarning in the
// interface's language, for the terminal.
func DisplayOwningChildrenSuspendWarning(count uint64) (string, bool) {
	return owningChildrenSuspendWarning(count, l10n.Current())
}

func owningChildrenSuspendWarning(count uint64, l l10n.Localizer) (string, bool) {
	switch count {
	case 0:
		return "", false
	case 1:
		return l.T("Suspending also suspends one child with its own environment and drops that child's untracked files."), true
	}
	return l.F("Suspending also suspends %d children with their own environments and drops their untracked files.", count), true
}

func (p *SuspendPreflight) HasBlockers() bool { return len(p.Blockers) > 0 }

// HasUnreadableUntracked reports whether a non-raw preflight lists an
// untracked item whose identity is the unreadable-file fallback.
func (p *SuspendPreflight) HasUnreadableUntracked() bool {
	if p.Raw {
		return false
	}
	for _, entry := range p.Untracked {
		if strings.HasPrefix(entry.Identity.AsStr(), UnreadableIdentityPrefix) {
			return true
		}
	}
	for _, entry := range p.NestedRepositories {
		if strings.HasPrefix(entry.Identity.AsStr(), UnreadableIdentityPrefix) {
			return true
		}
	}
	for _, entry := range p.KeepDirEntries {
		if strings.HasPrefix(entry.Identity.AsStr(), UnreadableIdentityPrefix) {
			return true
		}
	}
	return false
}

func (p *SuspendPreflight) UntrackedCount() int {
	return len(p.Untracked) + len(p.NestedRepositories) + len(p.UntrackedStashes) + len(p.KeepDirEntries)
}

// UntrackedDiscardCount is how many untracked items the suspend would
// discard.
func (p *SuspendPreflight) UntrackedDiscardCount() int {
	// Raw preflight describes a single retained checkout.
	if p.Raw {
		return 0
	}
	return p.UntrackedCount()
}

func (p *SuspendPreflight) HasWarnings() bool {
	return p.UntrackedDiscardCount() > 0 ||
		len(p.Operations) > 0 ||
		p.Interrupting ||
		len(p.ChildrenNotHandedBack) > 0 ||
		p.OwningChildrenToSuspend > 0
}

func (p *SuspendPreflight) RequiresConfirmation() bool {
	return p.HasBlockers() || p.HasWarnings() || p.Raw
}

func (p *SuspendPreflight) ShownUntrackedConsent() UntrackedConsent {
	count := p.UntrackedDiscardCount()
	if count == 0 {
		return UntrackedConsent{}
	}
	items := make([]UntrackedItem, 0, count)
	for _, entry := range p.Untracked {
		items = append(items, UntrackedItem{Kind: UntrackedItemPath, Checkout: entry.Checkout, Path: entry.Path, Identity: entry.Identity})
	}
	for _, entry := range p.NestedRepositories {
		items = append(items, UntrackedItem{Kind: UntrackedItemNestedRepository, Checkout: entry.Checkout, Path: entry.Path, Identity: entry.Identity})
	}
	for _, entry := range p.UntrackedStashes {
		items = append(items, UntrackedItem{Kind: UntrackedItemStash, Checkout: entry.Checkout, Commit: entry.Commit, Message: entry.Message})
	}
	for _, entry := range p.KeepDirEntries {
		items = append(items, UntrackedItem{Kind: UntrackedItemKeepDirFile, Checkout: entry.Checkout, Path: entry.Path, Identity: entry.Identity})
	}
	return UntrackedConsent{Kind: ConsentShown, Shown: items}
}

func (p *SuspendPreflight) ShownOperationConsent() OperationConsent {
	if len(p.Operations) == 0 {
		return OperationConsent{}
	}
	return OperationConsent{Kind: ConsentShown, Shown: append([]ShownOperation(nil), p.Operations...)}
}

func (p *SuspendPreflight) ShownConsent() SuspendConsent {
	return SuspendConsent{
		Interrupt:        false,
		DiscardUntracked: p.ShownUntrackedConsent(),
		AbortOperations:  p.ShownOperationConsent(),
	}
}

// suspendShortCommit is the first eight bytes of commit, as Rust's
// `&commit[..commit.len().min(8)]`.
func suspendShortCommit(commit string) string {
	return commit[:min(len(commit), 8)]
}

// UntrackedDisplayPaths is the displayable list of untracked items for UIs
// and CLI output.
func (p *SuspendPreflight) UntrackedDisplayPaths() []string {
	paths := make([]string, 0, p.UntrackedCount())
	for _, entry := range p.Untracked {
		paths = append(paths, entry.Path)
	}
	for _, entry := range p.NestedRepositories {
		paths = append(paths, entry.Path+" (nested repository)")
	}
	for _, entry := range p.UntrackedStashes {
		paths = append(paths, fmt.Sprintf("stash %s (%s)", suspendShortCommit(entry.Commit), entry.Message))
	}
	for _, entry := range p.KeepDirEntries {
		paths = append(paths, ".mj/keep/"+entry.Path)
	}
	return paths
}

// FormatDroppedUntracked reports a sample of what the final checkpoint
// inventory discarded.
func FormatDroppedUntracked(items []UntrackedItem) string {
	// A summary samples paths; its count covers the entire inventory.
	var sample []string
	for _, item := range items[:min(len(items), 5)] {
		switch item.Kind {
		case UntrackedItemPath, UntrackedItemNestedRepository:
			sample = append(sample, debugString(item.Path))
		case UntrackedItemKeepDirFile:
			// Join, so the path reads with Git's separators on every host, as
			// the untracked paths beside it do.
			sample = append(sample, debugString(Join(".mj/keep", item.Path)))
		case UntrackedItemStash:
			sample = append(sample, "stash "+suspendShortCommit(item.Commit))
		}
	}
	return fmt.Sprintf("%d (%s)", len(items), strings.Join(sample, ", "))
}

// FormatUntrackedRefusal formats the canonical agent/CLI refusal message for
// untracked files.
func FormatUntrackedRefusal(count int, firstPaths []string) string {
	return FormatMoveUntrackedRefusal(count, firstPaths) + " Ignored files are never kept."
}

func FormatMoveUntrackedRefusal(count int, firstPaths []string) string {
	preview := firstPaths[:min(len(firstPaths), 5)]
	suffix := ""
	if count > len(preview) {
		suffix = "…"
	}
	return fmt.Sprintf("%d untracked files will not be kept: %s%s `git add` (or commit) anything you want to keep, or pass `--discard-untracked`.",
		count, strings.Join(preview, ", "), suffix)
}

// WorkerResolveBlockersSpec is the repositories `hel worker
// resolve-suspend-blockers` repairs.
type WorkerResolveBlockersSpec struct {
	Repositories []WorkerPreflightRepo `json:"repositories"`
}

func (s *WorkerResolveBlockersSpec) UnmarshalJSON(data []byte) error {
	type plain WorkerResolveBlockersSpec
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "repositories"); err != nil {
		return err
	}
	*s = WorkerResolveBlockersSpec(decoded)
	return nil
}

// MovedWorktreeSummary is one external worktree moved inside its clone.
type MovedWorktreeSummary struct {
	From string `json:"from"`
	To   string `json:"to"`
}

func (s *MovedWorktreeSummary) UnmarshalJSON(data []byte) error {
	type plain MovedWorktreeSummary
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "from", "to"); err != nil {
		return err
	}
	*s = MovedWorktreeSummary(decoded)
	return nil
}

// WorkerResolveBlockersResult is what the worker's safe remediation did.
type WorkerResolveBlockersResult struct {
	ClearedHiddenPaths []string               `json:"cleared_hidden_paths"`
	MovedWorktrees     []MovedWorktreeSummary `json:"moved_worktrees"`
	SkippedWorktrees   []string               `json:"skipped_worktrees"`
}

func (r WorkerResolveBlockersResult) MarshalJSON() ([]byte, error) {
	type plain WorkerResolveBlockersResult
	return json.Marshal(SerdeCollections(plain(r)))
}

func (r *WorkerResolveBlockersResult) UnmarshalJSON(data []byte) error {
	type plain WorkerResolveBlockersResult
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "cleared_hidden_paths", "moved_worktrees", "skipped_worktrees"); err != nil {
		return err
	}
	*r = WorkerResolveBlockersResult(decoded)
	return nil
}

// ResolveSuspendBlockersResponse is the daemon's answer to a safe blocker
// remediation: what changed, and the preflight after it.
type ResolveSuspendBlockersResponse struct {
	ClearedHiddenPaths []string               `json:"cleared_hidden_paths"`
	MovedWorktrees     []MovedWorktreeSummary `json:"moved_worktrees"`
	SkippedWorktrees   []string               `json:"skipped_worktrees"`
	Preflight          SuspendPreflight       `json:"preflight"`
}

func (r ResolveSuspendBlockersResponse) MarshalJSON() ([]byte, error) {
	type plain ResolveSuspendBlockersResponse
	return json.Marshal(SerdeCollections(plain(r)))
}

func (r *ResolveSuspendBlockersResponse) UnmarshalJSON(data []byte) error {
	type plain ResolveSuspendBlockersResponse
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "cleared_hidden_paths", "moved_worktrees", "skipped_worktrees", "preflight"); err != nil {
		return err
	}
	*r = ResolveSuspendBlockersResponse(decoded)
	return nil
}

// Summary is the one-line report of a remediation.
func (r *ResolveSuspendBlockersResponse) Summary() string {
	text := fmt.Sprintf("Cleared flags on %d paths; moved %d worktrees; skipped %d worktrees.",
		len(r.ClearedHiddenPaths), len(r.MovedWorktrees), len(r.SkippedWorktrees))
	if len(r.MovedWorktrees) > 0 {
		moves := make([]string, len(r.MovedWorktrees))
		for i, moved := range r.MovedWorktrees {
			moves[i] = moved.From + " -> " + moved.To
		}
		text += " Moved: " + strings.Join(moves, ", ") + "."
	}
	if len(r.SkippedWorktrees) > 0 {
		text += " Skipped: " + strings.Join(r.SkippedWorktrees, "; ") + "."
	}
	return text
}
