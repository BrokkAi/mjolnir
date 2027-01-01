// Port of mj-checkpoint/src/snapshot.rs.
//
// Origin-relative Git snapshots, packing pinned objects without temporary
// refs. Filesystem paths belong to the machine running the supplied Git
// runner.

package checkpoint

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"log/slog"
	"maps"

	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

const rawNotice = "raw checkout is kept; teardown audits are skipped; untracked files and unsupported Git state do not travel with the snapshot"

// Re-exports of mj-core's consent and snapshot metadata types (Rust `pub
// use`).
type (
	CaptureConsent            = core.CaptureConsent
	CheckoutKey               = core.CheckoutKey
	GitOperation              = core.GitOperation
	GitOperationKind          = core.GitOperationKind
	UntrackedItem             = core.UntrackedItem
	UntrackedPath             = core.UntrackedPath
	BranchTracking            = core.BranchTracking
	SnapshotGitlink           = core.SnapshotGitlink
	SnapshotHead              = core.SnapshotHead
	SnapshotStashEntry        = core.SnapshotStashEntry
	SnapshotSubmodule         = core.SnapshotSubmodule
	SnapshotWorktree          = core.SnapshotWorktree
	WorkspaceSnapshotMetadata = core.WorkspaceSnapshotMetadata
)

// Scoped is a value inside one checkout of a session repository.
type Scoped[T any] struct {
	Checkout CheckoutKey `json:"checkout"`
	Value    T           `json:"value"`
}

func (s *Scoped[T]) UnmarshalJSON(data []byte) error {
	members, err := checkpointObject(data)
	if err != nil {
		return err
	}
	for _, name := range []string{"checkout", "value"} {
		if _, ok := members[name]; !ok {
			return fmt.Errorf("missing field `%s`", name)
		}
	}
	var scopedValue Scoped[T]
	if err := json.Unmarshal(members["checkout"], &scopedValue.Checkout); err != nil {
		return err
	}
	if err := json.Unmarshal(members["value"], &scopedValue.Value); err != nil {
		return err
	}
	*s = scopedValue
	return nil
}

func scoped[T any](checkout CheckoutKey, value T) Scoped[T] {
	return Scoped[T]{Checkout: checkout, Value: value}
}

func scopePaths(key CheckoutKey, paths []string) []Scoped[string] {
	result := make([]Scoped[string], len(paths))
	for i, path := range paths {
		result[i] = scoped(key, path)
	}
	return result
}

// nestedCheckoutKey names the checkout at path inside parent. A checkout path
// is a wire value with forward slashes on every host: a controller on another
// system reads it, and CheckoutKey.DisplayPath joins it with a slash.
func nestedCheckoutKey(parent CheckoutKey, path string) CheckoutKey {
	return CheckoutKey{
		RepositoryID: parent.RepositoryID,
		CheckoutPath: filepath.ToSlash(gitJoin(parent.CheckoutPath, path)),
	}
}

// WorkspaceSnapshot is the metadata of one captured checkout and its pack.
type WorkspaceSnapshot struct {
	Metadata WorkspaceSnapshotMetadata `json:"metadata"`
	// Pack is a non-thin Git pack, if origin does not supply every object.
	Pack *string `json:"pack"`
}

// CheckoutOwnership is who owns a checkout: Mjolnir (managed), or the user
// (raw), with the session's launch record when one was written.
type CheckoutOwnership struct {
	Raw    bool
	Launch *LaunchRecord
}

// CheckoutOwnershipManaged is Rust's `CheckoutOwnership::Managed`.
func CheckoutOwnershipManaged() CheckoutOwnership { return CheckoutOwnership{} }

// CheckoutOwnershipRaw is Rust's `CheckoutOwnership::Raw { launch }`.
func CheckoutOwnershipRaw(launch *LaunchRecord) CheckoutOwnership {
	return CheckoutOwnership{Raw: true, Launch: launch}
}

func (o CheckoutOwnership) MarshalJSON() ([]byte, error) {
	if !o.Raw {
		return []byte(`"Managed"`), nil
	}
	body, err := json.Marshal(struct {
		Launch *LaunchRecord `json:"launch"`
	}{o.Launch})
	if err != nil {
		return nil, err
	}
	return []byte(`{"Raw":` + string(body) + `}`), nil
}

func (o *CheckoutOwnership) UnmarshalJSON(data []byte) error {
	tag, body, err := snapshotExternalTag(data)
	if err != nil {
		return err
	}
	switch tag {
	case "Managed":
		*o = CheckoutOwnershipManaged()
	case "Raw":
		members, err := checkpointObject(body)
		if err != nil {
			return err
		}
		var launch *LaunchRecord
		if raw, ok := members["launch"]; ok {
			if err := json.Unmarshal(raw, &launch); err != nil {
				return err
			}
		}
		*o = CheckoutOwnershipRaw(launch)
	default:
		return fmt.Errorf("unknown variant `%s`, expected `Managed` or `Raw`", tag)
	}
	return nil
}

// LaunchRecord is the raw checkout's state when its session launched.
// Version 1 is a UTF-8 JSON object followed by a newline. Paths use serde's
// platform PathBuf representation. Stashes are newest first; refs are full
// names.
type LaunchRecord struct {
	Version uint32 `json:"version"`
	// Base is what the session's changes are compared with: the commit HEAD
	// named, or the empty tree when its branch had no commit. It is empty in a
	// record from before the base was kept.
	Base      string               `json:"base,omitempty"`
	Refs      map[string]string    `json:"refs"`
	Stash     []SnapshotStashEntry `json:"stash"`
	Worktrees []string             `json:"worktrees"`
}

func (r LaunchRecord) MarshalJSON() ([]byte, error) {
	type plain LaunchRecord
	p := plain(r)
	p.Refs = snapshotNonNilMap(p.Refs)
	p.Stash = snapshotNonNil(p.Stash)
	p.Worktrees = snapshotNonNil(p.Worktrees)
	return snapshotMarshal(p)
}

func (r *LaunchRecord) UnmarshalJSON(data []byte) error {
	type plain LaunchRecord
	return checkpointStrictDecode(data, (*plain)(r), false)
}

// CheckKeepDirConsent checks once per checkout, even when several sessions
// have scratch under this root.
func CheckKeepDirConsent(checkout CheckoutKey, keepDir string, consent core.DiscardConsent, moveKeep *core.MoveKeep) error {
	if consent {
		return nil
	}
	inventory := NewKeepInventory(moveKeep)
	inventory.Scan(checkout, keepDir, false)
	if len(inventory.Dirs) > 0 {
		return SnapshotRefusedUntracked{{Kind: core.UntrackedItemKeepDir, Checkout: checkout}}
	}
	return nil
}

type UnrepresentedWorktree struct {
	Locked        bool   `json:"locked"`
	CanMoveInside bool   `json:"can_move_inside"`
	GitDir        string `json:"git_dir"`
	Path          string `json:"path"`
}

func (w *UnrepresentedWorktree) UnmarshalJSON(data []byte) error {
	type plain UnrepresentedWorktree
	return checkpointStrictDecode(data, (*plain)(w), false)
}

type OriginDependency struct {
	ModuleURLKey    *string `json:"module_url_key,omitempty"`
	ObjectProvider  *string `json:"object_provider,omitempty"`
	Route           string  `json:"route"`
	CanonicalPath   string  `json:"canonical_path"`
	TargetIsRemoved bool    `json:"target_is_removed"`
}

func (d *OriginDependency) UnmarshalJSON(data []byte) error {
	type plain OriginDependency
	return checkpointStrictDecode(data, (*plain)(d), false)
}

// InventoryBlocker is a refusal with the paths it names and its remedy; the
// refusal's `kind` and `detail` are flattened into the object.
type InventoryBlocker struct {
	Kind   SnapshotRefused
	Paths  []Scoped[string]
	Remedy string
}

func (b InventoryBlocker) MarshalJSON() ([]byte, error) {
	kind, err := json.Marshal(b.Kind)
	if err != nil {
		return nil, err
	}
	rest, err := snapshotMarshal(struct {
		Paths  []Scoped[string] `json:"paths"`
		Remedy string           `json:"remedy"`
	}{snapshotNonNil(b.Paths), b.Remedy})
	if err != nil {
		return nil, err
	}
	return snapshotJoinObjects(kind, rest), nil
}

func (b *InventoryBlocker) UnmarshalJSON(data []byte) error {
	members, err := checkpointObject(data)
	if err != nil {
		return err
	}
	kind, err := DecodeSnapshotRefused(data)
	if err != nil {
		return err
	}
	for _, name := range []string{"paths", "remedy"} {
		if _, ok := members[name]; !ok {
			return fmt.Errorf("missing field `%s`", name)
		}
	}
	var blocker InventoryBlocker
	blocker.Kind = kind
	if err := json.Unmarshal(members["paths"], &blocker.Paths); err != nil {
		return err
	}
	if err := json.Unmarshal(members["remedy"], &blocker.Remedy); err != nil {
		return err
	}
	blocker.Paths = snapshotNonNil(blocker.Paths)
	*b = blocker
	return nil
}

// SnapshotRefused is a capture refusal, adjacently tagged by `kind` (snake
// case) with its `detail`. Every variant is an error whose text is the
// Rust Display.
//
//sumtype:decl
type SnapshotRefused interface {
	error
	refusedKind() string
	refusedDetail() any
}

type (
	SnapshotRefusedUntracked                      []UntrackedItem
	SnapshotRefusedOperationInProgress            GitOperation
	SnapshotRefusedDirtySubmodule                 Scoped[string]
	SnapshotRefusedMissingManagedOrigin           CheckoutKey
	SnapshotRefusedOriginRemovedByTeardown        []Scoped[OriginDependency]
	SnapshotRefusedHiddenTrackedEdits             []Scoped[string]
	SnapshotRefusedIntentToAdd                    []Scoped[string]
	SnapshotRefusedUntrackedSubmoduleRegistration []Scoped[string]
)

type SnapshotRefusedUnreadableCheckout struct {
	Checkout CheckoutKey `json:"checkout"`
	Folders  []string    `json:"folders"`
	Problems string      `json:"problems"`
}

type SnapshotRefusedUnrepresentedGitState struct {
	Directories []Scoped[string]                `json:"directories"`
	Worktrees   []Scoped[UnrepresentedWorktree] `json:"worktrees"`
}

type SnapshotRefusedTrackedKeepFiles struct {
	KeepDir string           `json:"keep_dir"`
	Paths   []Scoped[string] `json:"paths"`
}

func (SnapshotRefusedUntracked) refusedKind() string           { return "untracked" }
func (SnapshotRefusedOperationInProgress) refusedKind() string { return "operation_in_progress" }
func (SnapshotRefusedDirtySubmodule) refusedKind() string      { return "dirty_submodule" }
func (SnapshotRefusedUnreadableCheckout) refusedKind() string  { return "unreadable_checkout" }
func (SnapshotRefusedMissingManagedOrigin) refusedKind() string {
	return "missing_managed_origin"
}
func (SnapshotRefusedOriginRemovedByTeardown) refusedKind() string {
	return "origin_removed_by_teardown"
}
func (SnapshotRefusedUnrepresentedGitState) refusedKind() string { return "unrepresented_git_state" }
func (SnapshotRefusedHiddenTrackedEdits) refusedKind() string    { return "hidden_tracked_edits" }
func (SnapshotRefusedIntentToAdd) refusedKind() string           { return "intent_to_add" }
func (SnapshotRefusedUntrackedSubmoduleRegistration) refusedKind() string {
	return "untracked_submodule_registration"
}
func (SnapshotRefusedTrackedKeepFiles) refusedKind() string { return "tracked_keep_files" }

// SnapshotRefusedKindCode is a refusal's snake_case kind code, which titles
// a suspend blocker.
func SnapshotRefusedKindCode(refused SnapshotRefused) string { return refused.refusedKind() }

// SnapshotRefusedDebug is Rust's derived Debug of a refusal (`{:?}`), the
// form suspend preflight reports a blocker's kind in.
func SnapshotRefusedDebug(refused SnapshotRefused) string {
	quote := core.RustDebugString
	checkout := func(key CheckoutKey) string {
		return "CheckoutKey { repository_id: " + quote(key.RepositoryID) + ", checkout_path: " + quote(key.CheckoutPath) + " }"
	}
	scoped := func(key CheckoutKey, value string) string {
		return "Scoped { checkout: " + checkout(key) + ", value: " + value + " }"
	}
	scopedPaths := func(paths []Scoped[string]) string {
		return rustDebugList(paths, func(path Scoped[string]) string { return scoped(path.Checkout, quote(path.Value)) })
	}
	option := func(value *string) string {
		if value == nil {
			return "None"
		}
		return "Some(" + quote(*value) + ")"
	}
	switch r := refused.(type) {
	case SnapshotRefusedUntracked:
		return "Untracked(" + rustDebugList([]UntrackedItem(r), func(item UntrackedItem) string {
			if item.Kind == core.UntrackedItemStash {
				return "Stash { checkout: " + checkout(item.Checkout) + ", commit: " + quote(item.Commit) +
					", message: " + quote(item.Message) + " }"
			}
			if item.Kind == core.UntrackedItemKeepDir {
				return "KeepDir { checkout: " + checkout(item.Checkout) + " }"
			}
			return string(item.Kind) + " { checkout: " + checkout(item.Checkout) + ", path: " + quote(item.Path) + " }"
		}) + ")"
	case SnapshotRefusedOperationInProgress:
		return "OperationInProgress(GitOperation { checkout: " + checkout(r.Checkout) + ", kind: " + string(r.Kind) + " })"
	case SnapshotRefusedUnreadableCheckout:
		return "UnreadableCheckout { checkout: " + checkout(r.Checkout) + ", folders: " + rustDebugList(r.Folders, quote) + ", problems: " + quote(r.Problems) + " }"
	case SnapshotRefusedDirtySubmodule:
		return "DirtySubmodule(" + scoped(r.Checkout, quote(r.Value)) + ")"
	case SnapshotRefusedMissingManagedOrigin:
		return "MissingManagedOrigin(" + checkout(CheckoutKey(r)) + ")"
	case SnapshotRefusedOriginRemovedByTeardown:
		return "OriginRemovedByTeardown(" + rustDebugList([]Scoped[OriginDependency](r), func(origin Scoped[OriginDependency]) string {
			value := origin.Value
			return scoped(origin.Checkout, "OriginDependency { module_url_key: "+option(value.ModuleURLKey)+
				", object_provider: "+option(value.ObjectProvider)+", route: "+quote(value.Route)+
				", canonical_path: "+quote(value.CanonicalPath)+", target_is_removed: "+strconv.FormatBool(value.TargetIsRemoved)+" }")
		}) + ")"
	case SnapshotRefusedUnrepresentedGitState:
		return "UnrepresentedGitState { directories: " + scopedPaths(r.Directories) + ", worktrees: " +
			rustDebugList(r.Worktrees, func(worktree Scoped[UnrepresentedWorktree]) string {
				value := worktree.Value
				return scoped(worktree.Checkout, "UnrepresentedWorktree { locked: "+strconv.FormatBool(value.Locked)+
					", can_move_inside: "+strconv.FormatBool(value.CanMoveInside)+", git_dir: "+quote(value.GitDir)+
					", path: "+quote(value.Path)+" }")
			}) + " }"
	case SnapshotRefusedHiddenTrackedEdits:
		return "HiddenTrackedEdits(" + scopedPaths(r) + ")"
	case SnapshotRefusedIntentToAdd:
		return "IntentToAdd(" + scopedPaths(r) + ")"
	case SnapshotRefusedUntrackedSubmoduleRegistration:
		return "UntrackedSubmoduleRegistration(" + scopedPaths(r) + ")"
	case SnapshotRefusedTrackedKeepFiles:
		return "TrackedKeepFiles { keep_dir: " + quote(r.KeepDir) + ", paths: " + scopedPaths(r.Paths) + " }"
	}
	return fmt.Sprintf("%#v", refused)
}

// rustDebugList is Rust's Debug of a Vec: `[a, b]`.
func rustDebugList[T any](items []T, debug func(T) string) string {
	parts := make([]string, len(items))
	for index, item := range items {
		parts[index] = debug(item)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func (r SnapshotRefusedUntracked) refusedDetail() any {
	return snapshotNonNil([]UntrackedItem(r))
}
func (r SnapshotRefusedOperationInProgress) refusedDetail() any { return GitOperation(r) }
func (r SnapshotRefusedDirtySubmodule) refusedDetail() any      { return Scoped[string](r) }
func (r SnapshotRefusedUnreadableCheckout) refusedDetail() any {
	type detail SnapshotRefusedUnreadableCheckout
	r.Folders = snapshotNonNil(r.Folders)
	return detail(r)
}
func (r SnapshotRefusedMissingManagedOrigin) refusedDetail() any {
	return CheckoutKey(r)
}
func (r SnapshotRefusedOriginRemovedByTeardown) refusedDetail() any {
	return snapshotNonNil([]Scoped[OriginDependency](r))
}
func (r SnapshotRefusedUnrepresentedGitState) refusedDetail() any {
	return SnapshotRefusedUnrepresentedGitState{snapshotNonNil(r.Directories), snapshotNonNil(r.Worktrees)}
}
func (r SnapshotRefusedHiddenTrackedEdits) refusedDetail() any {
	return snapshotNonNil([]Scoped[string](r))
}
func (r SnapshotRefusedIntentToAdd) refusedDetail() any { return snapshotNonNil([]Scoped[string](r)) }
func (r SnapshotRefusedUntrackedSubmoduleRegistration) refusedDetail() any {
	return snapshotNonNil([]Scoped[string](r))
}
func (r SnapshotRefusedTrackedKeepFiles) refusedDetail() any {
	return SnapshotRefusedTrackedKeepFiles{r.KeepDir, snapshotNonNil(r.Paths)}
}

func snapshotRefusedJSON(r SnapshotRefused) ([]byte, error) {
	return snapshotMarshal(struct {
		Kind   string `json:"kind"`
		Detail any    `json:"detail"`
	}{r.refusedKind(), r.refusedDetail()})
}

func (r SnapshotRefusedUntracked) MarshalJSON() ([]byte, error) { return snapshotRefusedJSON(r) }
func (r SnapshotRefusedOperationInProgress) MarshalJSON() ([]byte, error) {
	return snapshotRefusedJSON(r)
}
func (r SnapshotRefusedDirtySubmodule) MarshalJSON() ([]byte, error) { return snapshotRefusedJSON(r) }
func (r SnapshotRefusedUnreadableCheckout) MarshalJSON() ([]byte, error) {
	return snapshotRefusedJSON(r)
}
func (r SnapshotRefusedMissingManagedOrigin) MarshalJSON() ([]byte, error) {
	return snapshotRefusedJSON(r)
}
func (r SnapshotRefusedOriginRemovedByTeardown) MarshalJSON() ([]byte, error) {
	return snapshotRefusedJSON(r)
}
func (r SnapshotRefusedUnrepresentedGitState) MarshalJSON() ([]byte, error) {
	return snapshotRefusedJSON(r)
}
func (r SnapshotRefusedHiddenTrackedEdits) MarshalJSON() ([]byte, error) {
	return snapshotRefusedJSON(r)
}
func (r SnapshotRefusedIntentToAdd) MarshalJSON() ([]byte, error) { return snapshotRefusedJSON(r) }
func (r SnapshotRefusedUntrackedSubmoduleRegistration) MarshalJSON() ([]byte, error) {
	return snapshotRefusedJSON(r)
}
func (r SnapshotRefusedTrackedKeepFiles) MarshalJSON() ([]byte, error) {
	return snapshotRefusedJSON(r)
}

// DecodeSnapshotRefused decodes the `kind` and `detail` members of a JSON
// object as a SnapshotRefused.
func DecodeSnapshotRefused(data []byte) (SnapshotRefused, error) {
	members, err := checkpointObject(data)
	if err != nil {
		return nil, err
	}
	rawKind, ok := members["kind"]
	if !ok {
		return nil, errors.New("missing field `kind`")
	}
	var kind string
	if err := json.Unmarshal(rawKind, &kind); err != nil {
		return nil, err
	}
	detail, ok := members["detail"]
	if !ok {
		return nil, errors.New("missing field `detail`")
	}
	decodeScopedPaths := func() ([]Scoped[string], error) {
		var paths []Scoped[string]
		err := json.Unmarshal(detail, &paths)
		return snapshotNonNil(paths), err
	}
	switch kind {
	case "untracked":
		var items []UntrackedItem
		err := json.Unmarshal(detail, &items)
		return SnapshotRefusedUntracked(items), err
	case "operation_in_progress":
		var operation GitOperation
		err := json.Unmarshal(detail, &operation)
		return SnapshotRefusedOperationInProgress(operation), err
	case "dirty_submodule":
		var path Scoped[string]
		err := json.Unmarshal(detail, &path)
		return SnapshotRefusedDirtySubmodule(path), err
	case "unreadable_checkout":
		var problem SnapshotRefusedUnreadableCheckout
		err := checkpointStrictDecode(detail, &problem, false)
		return problem, err
	case "missing_managed_origin":
		var checkout CheckoutKey
		err := json.Unmarshal(detail, &checkout)
		return SnapshotRefusedMissingManagedOrigin(checkout), err
	case "origin_removed_by_teardown":
		var origins []Scoped[OriginDependency]
		err := json.Unmarshal(detail, &origins)
		return SnapshotRefusedOriginRemovedByTeardown(snapshotNonNil(origins)), err
	case "unrepresented_git_state":
		var state SnapshotRefusedUnrepresentedGitState
		if err := checkpointStrictDecode(detail, &state, false); err != nil {
			return nil, err
		}
		state.Directories, state.Worktrees = snapshotNonNil(state.Directories), snapshotNonNil(state.Worktrees)
		return state, nil
	case "hidden_tracked_edits":
		paths, err := decodeScopedPaths()
		return SnapshotRefusedHiddenTrackedEdits(paths), err
	case "intent_to_add":
		paths, err := decodeScopedPaths()
		return SnapshotRefusedIntentToAdd(paths), err
	case "untracked_submodule_registration":
		paths, err := decodeScopedPaths()
		return SnapshotRefusedUntrackedSubmoduleRegistration(paths), err
	case "tracked_keep_files":
		var keep SnapshotRefusedTrackedKeepFiles
		if err := checkpointStrictDecode(detail, &keep, false); err != nil {
			return nil, err
		}
		keep.Paths = snapshotNonNil(keep.Paths)
		return keep, nil
	}
	return nil, fmt.Errorf("unknown variant `%s`, expected one of `untracked`, `operation_in_progress`, `dirty_submodule`, `unreadable_checkout`, `missing_managed_origin`, `origin_removed_by_teardown`, `unrepresented_git_state`, `hidden_tracked_edits`, `intent_to_add`, `untracked_submodule_registration`, `tracked_keep_files`", kind)
}

// A remedy can have several commands but needs only one shell notice.
type remedyQuoter struct{ ansiC bool }

func (q *remedyQuoter) arg(value string) string {
	word, ansiC := core.ShellQuoteVisible(value)
	q.ansiC = q.ansiC || ansiC
	return word
}

func (q *remedyQuoter) finish(text string) string {
	if !q.ansiC {
		return text
	}
	return strings.TrimSuffix(text, ".") + ". Run these commands in bash, zsh, or ksh."
}

// snapshotCheckoutDirectory is ` -C <checkout>` for a nested checkout, or
// nothing for a repository root.
func (q *remedyQuoter) snapshotCheckoutDirectory(checkout CheckoutKey) string {
	if checkout.CheckoutPath == "" {
		return ""
	}
	return " -C " + q.arg(checkout.CheckoutPath)
}

// checkoutError is an error from one checkout of a session: a repository's
// root, or a checkout nested in it (a linked worktree or a submodule, at a
// slash path relative to the root). Its text names the checkout in the same
// layer as the cause, because a remedy such as `git update-ref -d refs/stash`
// acts on whichever repository it runs in, and readers that keep one layer of
// a chain (core.ErrorChain(err)[0], targets.CommandErrorDetail) still show
// both. An empty RepositoryID is a checkout whose repository its caller names.
type checkoutError struct {
	checkout CheckoutKey
	err      error
}

func (e *checkoutError) Error() string {
	repository, checkout := core.VisiblePath(e.checkout.RepositoryID), core.VisiblePath(e.checkout.CheckoutPath)
	switch {
	case e.checkout.RepositoryID == "":
		return fmt.Sprintf("in checkout %s, %s", checkout, e.err)
	case e.checkout.CheckoutPath == "":
		return fmt.Sprintf("in repository %s, %s", repository, e.err)
	default:
		return fmt.Sprintf("in checkout %s of repository %s, %s", checkout, repository, e.err)
	}
}

func (e *checkoutError) Unwrap() error { return e.err }

// inNestedCheckout names the nested checkout at path, relative to the
// checkout being captured, in an error that came from inside it. The
// repository root (path "") is named by sessionError, and a typed refusal
// already names its checkout; both are returned as they are. An error from a
// checkout nested inside this one is named by the joined path.
func inNestedCheckout(path string, err error) error {
	if err == nil || path == "" || isSnapshotRefused(err) {
		return err
	}
	outer := CheckoutKey{CheckoutPath: filepath.ToSlash(path)}
	if inner, ok := err.(*checkoutError); ok {
		return &checkoutError{checkout: nestedCheckoutKey(outer, inner.checkout.CheckoutPath), err: inner.err}
	}
	return &checkoutError{checkout: outer, err: err}
}

// sessionError names the session's repository id in an error that came from
// it, together with the checkout in it that inNestedCheckout named. A typed
// refusal already names its checkout, and an error that names its repository
// keeps that name; both are returned as they are.
func sessionError(id string, err error) error {
	if err == nil || isSnapshotRefused(err) {
		return err
	}
	if inner, ok := err.(*checkoutError); ok {
		if inner.checkout.RepositoryID != "" {
			return err
		}
		return &checkoutError{checkout: CheckoutKey{RepositoryID: id, CheckoutPath: inner.checkout.CheckoutPath}, err: inner.err}
	}
	return &checkoutError{checkout: repositoryKey(id), err: err}
}

// eachRepository visits a session's repositories in order, stopping at the
// first error, which names the repository it came from.
func eachRepository(repositories []RepositoryInput, visit func(repository RepositoryInput) error) error {
	for _, repository := range repositories {
		if err := visit(repository); err != nil {
			return sessionError(repository.ID, err)
		}
	}
	return nil
}

func isSnapshotRefused(err error) bool {
	var refused SnapshotRefused
	return errors.As(err, &refused)
}

func formatCheckoutKey(key CheckoutKey) string {
	return formatScopedPath(key, "")
}

// Quote the complete repository:checkout:path label once.
func formatScopedPath(key CheckoutKey, path string) string {
	return key.ScopedPath(path)
}

// worktreeGitInvocation is the git command that addresses a worktree's
// repository: `git -C <clone>` for a clone's `.git`, `git --git-dir` for any
// other Git directory, never `--work-tree`.
func (q *remedyQuoter) worktreeGitInvocation(gitDir string) string {
	trimmed := strings.TrimRight(gitDir, "/")
	if index := strings.LastIndex(trimmed, "/"); index >= 0 && trimmed[index+1:] == ".git" {
		parent := trimmed[:index]
		if parent == "" && strings.HasPrefix(trimmed, "/") {
			parent = "/"
		}
		if parent != "" {
			return "git -C " + q.arg(parent)
		}
	}
	return "git --git-dir " + q.arg(gitDir)
}

func (r SnapshotRefusedMissingManagedOrigin) Error() string {
	return fmt.Sprintf("managed checkout %s has no origin remote or source override; restore its origin with `git remote add origin <url>`",
		formatCheckoutKey(CheckoutKey(r)))
}

func (r SnapshotRefusedOriginRemovedByTeardown) Error() string {
	var q remedyQuoter
	var text strings.Builder
	for index, origin := range r {
		if index != 0 {
			text.WriteString("; ")
		}
		if origin.Value.ObjectProvider != nil {
			path := q.arg(origin.Value.CanonicalPath)
			fmt.Fprintf(&text, "local origin %s relies on provider %s inside the managed teardown; make the origin an independent repository outside that set; to dissociate borrowed objects run `git -C %s repack -a -d`, then remove its objects/info/alternates",
				core.VisiblePath(origin.Value.Route), core.VisiblePath(*origin.Value.ObjectProvider), path)
			continue
		}
		directory := q.snapshotCheckoutDirectory(origin.Checkout)
		fmt.Fprintf(&text, "origin route %s for %s depends on the managed teardown; ", core.VisiblePath(origin.Value.Route), formatCheckoutKey(origin.Checkout))
		setting := "remote set-url origin"
		if origin.Value.ModuleURLKey != nil {
			setting = "config -f .gitmodules " + q.arg(*origin.Value.ModuleURLKey)
		}
		if origin.Value.TargetIsRemoved {
			fmt.Fprintf(&text, "move the mirror %s outside the clone and run `git%s %s <new path>`", core.VisiblePath(origin.Value.CanonicalPath), directory, setting)
		} else {
			fmt.Fprintf(&text, "run `git%s %s %s`", directory, setting, q.arg(origin.Value.CanonicalPath))
		}
	}
	return q.finish(text.String())
}

func (r SnapshotRefusedTrackedKeepFiles) Error() string {
	var q remedyQuoter
	return q.finish(fmt.Sprintf("%d tracked keep files would enter the snapshot; run git rm -r --cached %s and commit any removal from HEAD",
		len(r.Paths), q.arg(r.KeepDir)))
}

// snapshotGroupedPathsError writes one remedy per checkout for paths, in
// the order the checkouts first appear.
func snapshotGroupedPathsError(paths []Scoped[string], remedy func(names, directory, args string) string) string {
	var q remedyQuoter
	type group struct {
		checkout CheckoutKey
		paths    []string
	}
	var groups []group
	for _, entry := range paths {
		found := false
		for index := range groups {
			if groups[index].checkout == entry.Checkout {
				groups[index].paths = append(groups[index].paths, entry.Value)
				found = true
				break
			}
		}
		if !found {
			groups = append(groups, group{checkout: entry.Checkout, paths: []string{entry.Value}})
		}
	}
	items := make([]string, 0, len(groups))
	for _, group := range groups {
		quoted := make([]string, len(group.paths))
		names := make([]string, len(group.paths))
		for index, path := range group.paths {
			quoted[index] = q.arg(path)
			names[index] = formatScopedPath(group.checkout, path)
		}
		items = append(items, remedy(strings.Join(names, ", "), q.snapshotCheckoutDirectory(group.checkout), strings.Join(quoted, " ")))
	}
	return q.finish(strings.Join(items, "; "))
}

func (r SnapshotRefusedUntrackedSubmoduleRegistration) Error() string {
	return snapshotGroupedPathsError(r, func(names, directory, args string) string {
		return fmt.Sprintf("submodule registration %s is untracked and would not survive discard; run `git%s add -- %s` to preserve it", names, directory, args)
	})
}

func (r SnapshotRefusedIntentToAdd) Error() string {
	return snapshotGroupedPathsError(r, func(names, directory, args string) string {
		return fmt.Sprintf("intent-to-add %s cannot be captured; run `git%s add -- %s` to stage contents, or `git%s reset -- %s` to leave them untracked", names, directory, args, directory, args)
	})
}

func (r SnapshotRefusedHiddenTrackedEdits) Error() string {
	return snapshotGroupedPathsError(r, func(names, directory, args string) string {
		return fmt.Sprintf("Git flags (skip-worktree or assume-unchanged) can hide changes to %[1]s. "+
			"If using sparse checkout, first run `git%[2]s sparse-checkout disable` to populate omitted files. "+
			"For each listed file still missing that you want to keep, run `git%[2]s checkout-index --ignore-skip-worktree-bits -- FILE` to restore it from the index. "+
			"Stop if a wanted file is still missing. Remaining missing files will count as deletions. "+
			"Run `git%[2]s update-index --no-skip-worktree -- %[3]s` then `git%[2]s update-index --no-assume-unchanged -- %[3]s`. "+
			"Check `git%[2]s status --short` before retrying.", names, directory, args)
	})
}

func (r SnapshotRefusedUnrepresentedGitState) Error() string {
	var q remedyQuoter
	items := make([]string, 0, len(r.Directories)+len(r.Worktrees))
	for _, item := range r.Directories {
		items = append(items, fmt.Sprintf("unsupported Git state at %s; finish or remove it through Git", core.VisiblePath(item.Value)))
	}
	type groupKey struct {
		gitDir  string
		movable bool
	}
	groups := map[groupKey][]UnrepresentedWorktree{}
	var keys []groupKey
	for _, item := range r.Worktrees {
		tree := item.Value
		if tree.Locked {
			git := q.worktreeGitInvocation(tree.GitDir)
			path := q.arg(tree.Path)
			items = append(items, fmt.Sprintf("locked unrepresented worktree %s; once it is available, push or copy out anything wanted, then run `%s worktree unlock %s` followed by `%s worktree remove --force %s`",
				core.VisiblePath(tree.Path), git, path, git, path))
			continue
		}
		key := groupKey{tree.GitDir, tree.CanMoveInside}
		if _, ok := groups[key]; !ok {
			keys = append(keys, key)
		}
		groups[key] = append(groups[key], tree)
	}
	// Rust's BTreeMap order: Git directory by path components, then
	// immovable before movable.
	slices.SortFunc(keys, func(a, b groupKey) int {
		if order := snapshotPathCompare(a.gitDir, b.gitDir); order != 0 {
			return order
		}
		switch {
		case a.movable == b.movable:
			return 0
		case !a.movable:
			return -1
		}
		return 1
	})
	for _, key := range keys {
		trees := groups[key]
		git := q.worktreeGitInvocation(key.gitDir)
		if len(trees) == 1 {
			alternative := ""
			if key.movable {
				alternative = " or move it inside the clone"
			}
			path := q.arg(trees[0].Path)
			items = append(items, fmt.Sprintf("unrepresented worktree %s; push or copy out anything wanted, then run `%s worktree remove --force %s`%s",
				core.VisiblePath(trees[0].Path), git, path, alternative))
		} else {
			alternative := ""
			if key.movable {
				alternative = " or move each inside the clone"
			}
			items = append(items, fmt.Sprintf("%d unrepresented worktrees outside the clone; push or copy out anything wanted, then remove each with `%s worktree remove --force <path>`%s",
				len(trees), git, alternative))
		}
	}
	return q.finish(strings.Join(items, "; "))
}

// snapshotPathCompare is Rust's Path ordering: component by component.
func snapshotPathCompare(a, b string) int {
	split := func(path string) []string {
		var parts []string
		if strings.HasPrefix(path, "/") {
			parts = append(parts, "/")
		}
		for index, part := range strings.Split(path, "/") {
			if part == "" || (part == "." && index > 0) {
				continue
			}
			parts = append(parts, part)
		}
		return parts
	}
	left, right := split(a), split(b)
	for index := range min(len(left), len(right)) {
		if order := strings.Compare(left[index], right[index]); order != 0 {
			return order
		}
	}
	return len(left) - len(right)
}

func (r SnapshotRefusedUnreadableCheckout) Error() string {
	where := "part of checkout " + formatCheckoutKey(r.Checkout)
	if len(r.Folders) > 0 {
		quoted := make([]string, len(r.Folders))
		for i, dir := range r.Folders {
			quoted[i] = core.VisiblePath(dir)
		}
		where = strings.Join(quoted, ", ") + " in checkout " + formatCheckoutKey(r.Checkout)
	}
	return fmt.Sprintf("Git could not read %s. A checkpoint would leave out its contents. Git reported %q. Let the session's user list and search the folder with `chmod u+rwx <folder>`, move it outside the checkout, or add it to .git/info/exclude if it is untracked and nothing in it needs keeping.", where, r.Problems)
}

func (r SnapshotRefusedDirtySubmodule) Error() string {
	return fmt.Sprintf("submodule %s has tracked changes or an origin-relative delta; commit and push the work (including wanted refs and stashes)",
		formatScopedPath(r.Checkout, r.Value))
}

func (r SnapshotRefusedOperationInProgress) Error() string {
	if r.Kind == core.GitOperationKindMerge {
		return fmt.Sprintf("merge in progress at %s; finish it or run `git merge --abort` there (for `git merge --squash`, use `git reset --merge`)", formatCheckoutKey(r.Checkout))
	}
	arguments := abortOperationArguments(r.Kind)
	return fmt.Sprintf("%s in progress at %s; finish it or run `git %s %s` there",
		string(r.Kind), formatCheckoutKey(r.Checkout), arguments[0], arguments[1])
}

func (r SnapshotRefusedUntracked) Error() string {
	var text strings.Builder
	fmt.Fprintf(&text, "%d untracked items require discard consent:", len(r))
	for _, item := range r {
		switch item.Kind {
		case core.UntrackedItemPath:
			fmt.Fprintf(&text, " %s", formatScopedPath(item.Checkout, item.Path))
		case core.UntrackedItemNestedRepository:
			fmt.Fprintf(&text, " %s nested repository %s", formatCheckoutKey(item.Checkout), core.VisiblePath(item.Path))
		case core.UntrackedItemStash:
			fmt.Fprintf(&text, " %s stash %s (%s)", formatCheckoutKey(item.Checkout), item.Commit, core.VisibleText(item.Message))
		case core.UntrackedItemKeepDir:
			fmt.Fprintf(&text, " %s .mj/keep/", formatCheckoutKey(item.Checkout))
		}
	}
	text.WriteString(". Commit wanted files, move them outside the clone, or remove them. Preserve wanted stash contents outside the clone before dropping those stashes.")
	return text.String()
}

// NestedInventory is a nested linked worktree's inventory, serialized as a
// `[path, inventory]` pair.
type NestedInventory struct {
	Path      string
	Inventory WorkspaceInventory
}

func (n NestedInventory) MarshalJSON() ([]byte, error) {
	return snapshotMarshal([]any{n.Path, n.Inventory})
}

func (n *NestedInventory) UnmarshalJSON(data []byte) error {
	var pair []json.RawMessage
	if err := json.Unmarshal(data, &pair); err != nil {
		return err
	}
	if len(pair) != 2 {
		return fmt.Errorf("invalid length %d, expected a tuple of size 2", len(pair))
	}
	var nested NestedInventory
	if err := json.Unmarshal(pair[0], &nested.Path); err != nil {
		return err
	}
	if err := json.Unmarshal(pair[1], &nested.Inventory); err != nil {
		return err
	}
	*n = nested
	return nil
}

// WorkspaceInventory is everything about one checkout that consent, refusal
// or capture decides on.
type WorkspaceInventory struct {
	Notices []string `json:"notices"`
	// sourceDirectory is the checkout's own directory, not serialized (serde
	// skip): a nested external worktree's differs from its place inside the
	// clone.
	sourceDirectory                string
	Checkout                       CheckoutKey                     `json:"checkout"`
	Untracked                      []UntrackedPath                 `json:"untracked"`
	UntrackedStashes               []Scoped[SnapshotStashEntry]    `json:"untracked_stashes"`
	NestedRepositories             []UntrackedPath                 `json:"nested_repositories"`
	TrackedKeepFiles               []Scoped[string]                `json:"tracked_keep_files"`
	KeepDir                        *string                         `json:"keep_dir"`
	DirtySubmodules                []Scoped[string]                `json:"dirty_submodules"`
	UntrackedSubmoduleRegistration []Scoped[string]                `json:"untracked_submodule_registration"`
	UnrepresentedWorktrees         []Scoped[UnrepresentedWorktree] `json:"unrepresented_worktrees"`
	Presence                       []Scoped[string]                `json:"presence"`
	OriginsRemovedByTeardown       []Scoped[OriginDependency]      `json:"origins_removed_by_teardown"`
	// uninitializedOrigins is not serialized (serde skip).
	uninitializedOrigins []originCandidate
	// submoduleUninspected, not serialized, is whether a registered
	// submodule could not be read.
	submoduleUninspected bool
	Blockers             []InventoryBlocker `json:"blockers"`
	InPlaceOnly          bool               `json:"in_place_only"`
	OriginMissing        bool               `json:"origin_missing"`
	// ObservedOrigin is the origin resolved by the same inventory used for
	// acceptance, not serialized (serde skip).
	ObservedOrigin        *string         `json:"-"`
	originRemote          exclusionRemote // Selected with ObservedOrigin, never serialized.
	unreadable            *unreadableCheckoutError
	HiddenTrackedEdits    []Scoped[string]            `json:"hidden_tracked_edits"`
	IntentToAdd           []Scoped[string]            `json:"intent_to_add"`
	InitializedSubmodules []Scoped[SnapshotSubmodule] `json:"initialized_submodules"`
	IndexGitlinks         []Scoped[SnapshotGitlink]   `json:"index_gitlinks"`
	Operation             *GitOperation               `json:"operation"`
	Raw                   bool                        `json:"raw"`
	RemoteRefsStale       bool                        `json:"remote_refs_stale"`
	Worktrees             []NestedInventory           `json:"worktrees"`
}

func (w WorkspaceInventory) MarshalJSON() ([]byte, error) {
	type plain WorkspaceInventory
	p := plain(w)
	p.Notices = snapshotNonNil(p.Notices)
	p.Untracked = snapshotNonNil(p.Untracked)
	p.UntrackedStashes = snapshotNonNil(p.UntrackedStashes)
	p.NestedRepositories = snapshotNonNil(p.NestedRepositories)
	p.TrackedKeepFiles = snapshotNonNil(p.TrackedKeepFiles)
	p.DirtySubmodules = snapshotNonNil(p.DirtySubmodules)
	p.UntrackedSubmoduleRegistration = snapshotNonNil(p.UntrackedSubmoduleRegistration)
	p.UnrepresentedWorktrees = snapshotNonNil(p.UnrepresentedWorktrees)
	p.Presence = snapshotNonNil(p.Presence)
	p.OriginsRemovedByTeardown = snapshotNonNil(p.OriginsRemovedByTeardown)
	p.Blockers = snapshotNonNil(p.Blockers)
	p.HiddenTrackedEdits = snapshotNonNil(p.HiddenTrackedEdits)
	p.IntentToAdd = snapshotNonNil(p.IntentToAdd)
	p.InitializedSubmodules = snapshotNonNil(p.InitializedSubmodules)
	p.IndexGitlinks = snapshotNonNil(p.IndexGitlinks)
	p.Worktrees = snapshotNonNil(p.Worktrees)
	return snapshotMarshal(p)
}

func (w *WorkspaceInventory) UnmarshalJSON(data []byte) error {
	type plain WorkspaceInventory
	return checkpointStrictDecode(data, (*plain)(w), false)
}

// captureGit disables source maintenance, including lazy promisor fetch
// children.
type captureGit struct {
	inner GitCommandRunner
	// sshCommands is each repository's configured SSH command, read once
	// per capture rather than by a Git process before every command.
	sshCommands *repositorySSHCommands
}

func (g captureGit) runsHere() (context.Context, bool) {
	return localGitContext(g.inner)
}

func newCaptureGit(inner GitCommandRunner) captureGit {
	return captureGit{inner: inner, sshCommands: &repositorySSHCommands{byRepository: map[string]*repositorySSHCommand{}}}
}

// repositorySSHCommands owns the answer for each repository a capture runs
// Git in. The capture's commands run concurrently; the first to ask for a
// repository reads its configuration and the others wait for that answer.
type repositorySSHCommands struct {
	mutex        sync.Mutex
	byRepository map[string]*repositorySSHCommand
}

type repositorySSHCommand struct {
	once  sync.Once
	value *string
	err   error
}

func (c *repositorySSHCommands) lookup(runner GitCommandRunner, repository string, env [][2]string) (*string, error) {
	c.mutex.Lock()
	entry := c.byRepository[repository]
	if entry == nil {
		entry = &repositorySSHCommand{}
		c.byRepository[repository] = entry
	}
	c.mutex.Unlock()
	entry.once.Do(func() { entry.value, entry.err = configuredSSHCommand(runner, repository, env) })
	return entry.value, entry.err
}

func (g captureGit) Run(repository string, command *GitCommand) (GitOutput, error) {
	prepared, err := g.prepareCommand(repository, command)
	if err != nil {
		return GitOutput{}, err
	}
	return g.inner.Run(repository, &prepared)
}

func (g captureGit) RunToFile(repository string, command *GitCommand, output *os.File) (GitOutput, error) {
	prepared, err := g.prepareCommand(repository, command)
	if err != nil {
		return GitOutput{}, err
	}
	return runToFile(g.inner, repository, &prepared, output)
}

func (g captureGit) prepareCommand(repository string, command *GitCommand) (GitCommand, error) {
	prepared := GitCommand{
		Arguments: append([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false"}, command.Arguments...),
		Stdin:     command.Stdin,
		Env:       slices.Clone(command.Env),
	}
	if err := honorSSHCommand(g.inner, repository, &prepared, g.sshCommands.lookup); err != nil {
		return GitCommand{}, err
	}
	// Snapshot packs must hydrate promised objects they carry. The -c
	// maintenance settings above also reach Git's lazy-fetch children.
	prepared.Env = append(prepared.Env, [2]string{"GIT_NO_LAZY_FETCH", "0"})
	// Inspection must not refresh or lock a user's real index.
	prepared.Env = append(prepared.Env, [2]string{"GIT_OPTIONAL_LOCKS", "0"})
	return prepared, nil
}

// runNetworkGit forwards the repository's SSH command to child Git
// processes, including submodule clones that cannot read the parent config.
func runNetworkGit(runner GitCommandRunner, repository string, command *GitCommand) (GitOutput, error) {
	if err := honorSSHCommand(runner, repository, command, configuredSSHCommand); err != nil {
		return GitOutput{}, err
	}
	return runner.Run(repository, command)
}

// Capture shares one lookup across all commands that can hydrate objects.
func honorSSHCommand(
	runner GitCommandRunner,
	repository string,
	command *GitCommand,
	lookup func(GitCommandRunner, string, [][2]string) (*string, error),
) error {
	sys, _ := runner.(SystemGit)
	env, err := core.ForwardGitSSHCommandIn(sys.Env, command.Env, func() (*string, error) {
		return lookup(runner, repository, command.Env)
	})
	command.Env = env
	return err
}

// configuredSSHCommand is the core.sshCommand Git reads in repository, nil
// when none is set.
func configuredSSHCommand(runner GitCommandRunner, repository string, env [][2]string) (*string, error) {
	configured, err := runner.Run(repository, &GitCommand{
		Arguments: []string{"config", "--get", "core.sshCommand"},
		Env:       slices.DeleteFunc(slices.Clone(env), func(pair [2]string) bool { return pair[0] == "GIT_CONFIG" }),
	})
	if err != nil {
		return nil, err
	}
	if configured.Status != 0 && configured.Status != 1 {
		return nil, gitFailure("read source SSH command", &configured)
	}
	if configured.Status == 1 {
		return nil, nil
	}
	value, err := core.FromGitBytes(bytes.TrimSuffix(configured.Stdout, []byte("\n")))
	if err != nil {
		return nil, err
	}
	return &value, nil
}

func gitPath(runner GitCommandRunner, checkout string, name string) (string, error) {
	return gitRevParsePath(runner, checkout, "resolve Git path", "--git-path", name)
}

func launchPath(runner GitCommandRunner, checkout string, sessionID string) (string, error) {
	valid := sessionID != ""
	for _, character := range sessionID {
		if !(character == '-' || character < 0x80 && (character >= '0' && character <= '9' || character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z')) {
			valid = false
		}
	}
	if !valid {
		return "", errors.New("invalid session id")
	}
	common, err := gitCommonDirectory(runner, checkout)
	if err != nil {
		return "", err
	}
	return gitJoin(gitJoin(gitJoin(common, "mj/sessions"), sessionID), "launch"), nil
}

// ReadLaunchRecord is Rust's `LaunchRecord::read`: the session's launch
// record, or nil when none was written.
func ReadLaunchRecord(runner GitCommandRunner, checkout string, sessionID string) (*LaunchRecord, error) {
	path, err := launchPath(runner, checkout, sessionID)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var record LaunchRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("decode launch record: %w", err)
	}
	if record.Version != 1 {
		return nil, fmt.Errorf("unsupported launch record version %d", record.Version)
	}
	return &record, nil
}

func buildLaunchRecord(runner GitCommandRunner, topLevel string) (LaunchRecord, error) {
	base, err := headOID(runner, topLevel)
	if err == nil && base == "" {
		base, err = EmptyTreeID(runner, topLevel)
	}
	if err != nil {
		return LaunchRecord{}, err
	}
	refs, err := readRefs(runner, topLevel)
	if err != nil {
		return LaunchRecord{}, err
	}
	// The record is JSON text, which would store another name for a ref whose
	// name is not UTF-8. Left out, the ref counts as changed since launch, and
	// capture refuses it by name.
	maps.DeleteFunc(refs, func(name, _ string) bool { return !utf8.ValidString(name) })
	named, err := namedStash(runner, topLevel)
	if err != nil {
		return LaunchRecord{}, err
	}
	// Likewise a stash entry whose message is not UTF-8 is left out.
	stash := []SnapshotStashEntry{}
	for _, entry := range named {
		if utf8.ValidString(entry.entry.Message) {
			stash = append(stash, entry.entry)
		}
	}
	// No reader acts on the worktrees listed, and the baseline must not be
	// lost to a folder that cannot be searched; one hidden there is left out.
	trees, err := discoverLinkedWorktrees(runner, topLevel)
	if _, hidden := errors.AsType[*unreadableCheckoutError](err); err != nil && !hidden {
		return LaunchRecord{}, err
	}
	worktrees := make([]string, 0, len(trees))
	for _, tree := range trees {
		worktrees = append(worktrees, tree.relative)
	}
	return LaunchRecord{Version: 1, Base: base, Refs: refs, Stash: stash, Worktrees: worktrees}, nil
}

// writeLaunchRecordTemp writes record to a synced temporary file in parent
// and returns its path.
func writeLaunchRecordTemp(parent string, record LaunchRecord) (string, error) {
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return "", err
	}
	data, err := snapshotMarshal(record)
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	file, err := os.CreateTemp(parent, ".tmp")
	if err != nil {
		return "", err
	}
	if _, err := file.Write(data); err != nil {
		file.Close() //nolint:errcheck // already failing; the earlier error is reported
		core.RemoveLeftover(file.Name(), core.LeftoverScratch)
		return "", err
	}
	if err := file.Sync(); err != nil {
		file.Close() //nolint:errcheck // already failing; the earlier error is reported
		core.RemoveLeftover(file.Name(), core.LeftoverScratch)
		return "", err
	}
	if err := file.Close(); err != nil {
		core.RemoveLeftover(file.Name(), core.LeftoverScratch)
		return "", err
	}
	return file.Name(), nil
}

// RecordLaunch writes the checkout's launch record for sessionID, replacing
// any earlier one.
func RecordLaunch(runner GitCommandRunner, checkout string, sessionID string) error {
	location, err := locateCheckout(runner, checkout)
	if err != nil {
		return err
	}
	topLevel := location.topLevel
	record, err := buildLaunchRecord(runner, topLevel)
	if err != nil {
		return err
	}
	path, err := launchPath(runner, topLevel, sessionID)
	if err != nil {
		return err
	}
	parent, ok := checkpointParent(path)
	if !ok {
		return errors.New("launch path has no parent")
	}
	temporary, err := writeLaunchRecordTemp(parent, record)
	if err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		core.RemoveLeftover(temporary, core.LeftoverScratch)
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// PreparedLaunchRecord is a launch record read from a checkout and not yet
// written. WriteIfAbsent stores what was read, whatever the checkout has
// become since.
type PreparedLaunchRecord struct {
	path   string
	record LaunchRecord
}

// PrepareLaunchRecord reads the checkout's state for sessionID's launch record
// without writing anything. It returns nil when the session already has one.
func PrepareLaunchRecord(runner GitCommandRunner, checkout string, sessionID string) (*PreparedLaunchRecord, error) {
	location, err := locateCheckout(runner, checkout)
	if err != nil {
		return nil, err
	}
	topLevel := location.topLevel
	path, err := launchPath(runner, topLevel, sessionID)
	if err != nil {
		return nil, err
	}
	if checkpointExists(path) {
		return nil, nil
	}
	record, err := buildLaunchRecord(runner, topLevel)
	if err != nil {
		return nil, err
	}
	return &PreparedLaunchRecord{path: path, record: record}, nil
}

// WriteIfAbsent persists the record without replacing one that a concurrent
// launch wrote first. It does not read Git. It checks for cancellation before
// creating the temporary file and before linking it. Cancellation cannot
// interrupt a link already in progress.
func (prepared *PreparedLaunchRecord) WriteIfAbsent(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	parent, ok := checkpointParent(prepared.path)
	if !ok {
		return errors.New("launch path has no parent")
	}
	temporary, err := writeLaunchRecordTemp(parent, prepared.record)
	if err != nil {
		return err
	}
	defer core.RemoveLeftover(temporary, core.LeftoverScratch)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Link(temporary, prepared.path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		return fmt.Errorf("write %s: %w", prepared.path, err)
	}
	return nil
}

// RecordLaunchIfAbsent writes the checkout's launch record for sessionID
// unless one already exists.
func RecordLaunchIfAbsent(runner GitCommandRunner, checkout string, sessionID string) error {
	prepared, err := PrepareLaunchRecord(runner, checkout, sessionID)
	if err != nil || prepared == nil {
		return err
	}
	return prepared.WriteIfAbsent(context.Background())
}

// RemoveLaunchRecord deletes the session's launch record and, when empty,
// its directory.
func RemoveLaunchRecord(runner GitCommandRunner, checkout string, sessionID string) error {
	path, err := launchPath(runner, checkout, sessionID)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	if parent, ok := checkpointParent(path); ok {
		// A missing or nonempty directory, or any other failure, is left.
		_ = os.Remove(parent)
	}
	return nil
}

func localSnapshotRef(name string) bool {
	return strings.HasPrefix(name, "refs/heads/") ||
		strings.HasPrefix(name, "refs/tags/") ||
		strings.HasPrefix(name, "refs/notes/") ||
		(strings.HasPrefix(name, "refs/mj/") &&
			!strings.HasPrefix(name, "refs/mj/snapshot/") &&
			!strings.HasPrefix(name, "refs/mj/restore/") &&
			!strings.HasPrefix(name, "refs/mj/cutoff/") &&
			!core.IsReviewBaselinePin(name))
}

// readAllRefs keeps each ref name as the bytes Git prints, which need not be
// UTF-8. Comparing names and handing them back to Git needs nothing more;
// selectedRefs refuses a name the snapshot would have to record as text.
func readAllRefs(runner GitCommandRunner, checkout string) (map[string]string, error) {
	output, err := gitBytes(runner, checkout, []string{
		"for-each-ref",
		"--format=%(refname)%00%(objectname)%00%(symref)",
		"refs/heads",
		"refs/tags",
		"refs/notes",
		"refs/mj/",
		"refs/remotes/",
	}, nil, "list Git refs")
	if err != nil {
		return nil, err
	}
	ctx, _ := localGitContext(runner)
	refs := map[string]string{}
	for _, line := range gitLines(string(output)) {
		fields := strings.Split(line, "\x00")
		if len(fields) < 1 {
			return nil, errors.New("missing Git ref name")
		}
		if len(fields) < 2 {
			return nil, errors.New("missing Git ref object")
		}
		if len(fields) < 3 {
			return nil, errors.New("missing Git symbolic ref field")
		}
		name, oid, symbolic := fields[0], fields[1], fields[2]
		// Keep local symbolic aliases as ordinary refs at their resolved OID.
		if localSnapshotRef(name) || (symbolic == "" && strings.HasPrefix(name, "refs/remotes/")) {
			refs[name] = oid
		}
		if err := core.LiveSyncProgress(ctx); err != nil {
			return nil, err
		}
	}
	return refs, nil
}

func readRefs(runner GitCommandRunner, checkout string) (map[string]string, error) {
	refs, err := readAllRefs(runner, checkout)
	if err != nil {
		return nil, err
	}
	maps.DeleteFunc(refs, func(name, _ string) bool { return !localSnapshotRef(name) })
	return refs, nil
}

func selectedStash(runner GitCommandRunner, checkout string, ownership CheckoutOwnership) ([]SnapshotStashEntry, error) {
	if !ownership.Raw {
		owns, err := ownsGitDirectory(runner, checkout, ownership)
		if err != nil {
			return nil, err
		}
		if !owns {
			return []SnapshotStashEntry{}, nil
		}
	}
	stash, err := readStash(runner, checkout)
	if err != nil {
		return nil, err
	}
	if !ownership.Raw || ownership.Launch == nil {
		return stash, nil
	}
	old := map[SnapshotStashEntry]int{}
	for _, entry := range ownership.Launch.Stash {
		old[entry]++
	}
	// Oldest-first matching leaves newer repeated entries in the snapshot.
	added := []SnapshotStashEntry{}
	for index := len(stash) - 1; index >= 0; index-- {
		entry := stash[index]
		if old[entry] > 0 {
			old[entry]--
		} else {
			added = append(added, entry)
		}
	}
	slices.Reverse(added)
	return added, nil
}

func stashHasUntracked(runner GitCommandRunner, checkout string, oid string) (bool, error) {
	parents, err := gitText(runner, checkout, []string{"rev-list", "--parents", "-n", "1", oid})
	if err != nil {
		return false, err
	}
	return len(strings.Fields(parents)) > 3, nil
}

func trackedStashes(runner GitCommandRunner, checkout string, originalStash []SnapshotStashEntry) ([]SnapshotStashEntry, error) {
	stash := make([]SnapshotStashEntry, 0, len(originalStash))
	for _, entry := range originalStash {
		tracked, err := trackedStash(runner, checkout, entry)
		if err != nil {
			return nil, err
		}
		stash = append(stash, tracked)
	}
	return stash, nil
}

// trackedStash rebuilds a stash whose third parent contains untracked files
// from only its tracked tree and index parents, using the shared internal
// identity and original message.
func trackedStash(runner GitCommandRunner, checkout string, entry SnapshotStashEntry) (SnapshotStashEntry, error) {
	untracked, err := stashHasUntracked(runner, checkout, entry.Commit)
	if err != nil {
		return SnapshotStashEntry{}, err
	}
	if !untracked {
		return entry, nil
	}
	raw, err := gitBytes(runner, checkout, []string{"cat-file", "commit", entry.Commit}, nil, "read stash message")
	if err != nil {
		return SnapshotStashEntry{}, err
	}
	separator := bytes.Index(raw, []byte("\n\n"))
	if separator < 0 {
		return SnapshotStashEntry{}, errors.New("stash commit has no message separator")
	}
	message := slices.Clone(raw[separator+2:])
	if !bytes.HasSuffix(message, []byte("\n")) {
		message = append(message, '\n')
	}
	// Distinct -u stashes can have identical tracked parents and messages.
	// Keep their identities distinct without retaining the discarded parent.
	message = append(message, fmt.Sprintf("\nMjolnir-Source-Stash: %s\n", entry.Commit)...)
	output, err := runner.Run(checkout, &GitCommand{
		Arguments: []string{
			"commit-tree",
			entry.Commit + "^{tree}",
			"-p",
			entry.Commit + "^1",
			"-p",
			entry.Commit + "^2",
		},
		Stdin: message,
		Env:   syntheticGitCommitIdentity(),
	})
	if err != nil {
		return SnapshotStashEntry{}, err
	}
	if output.Status != 0 {
		return SnapshotStashEntry{}, gitFailure("strip stash untracked parent", &output)
	}
	commit, err := gitDecodeUTF8(output.Stdout)
	if err != nil {
		return SnapshotStashEntry{}, err
	}
	return SnapshotStashEntry{Commit: strings.TrimSpace(commit), Message: entry.Message}, nil
}

// readStash is the stash a snapshot records, newest first. A snapshot
// records each message as JSON text, which cannot hold one that is not
// UTF-8, so readStash refuses such entries and names each by the selector
// Git lists it under and its commit. The repair it gives works for any
// layout: a branch keeps the commit, and `git reflog delete` without
// --updateref removes the reflog slot %gd names and leaves refs/stash where
// it is, so a tip Git does not list stays and the other selectors printed,
// being lower, stay valid.
func readStash(runner GitCommandRunner, checkout string) ([]SnapshotStashEntry, error) {
	named, err := namedStash(runner, checkout)
	if err != nil {
		return nil, err
	}
	entries := make([]SnapshotStashEntry, 0, len(named))
	var invalid []string
	for _, entry := range named {
		if !utf8.ValidString(entry.entry.Message) {
			invalid = append(invalid, entry.name+" "+entry.entry.Commit+" "+core.RustOsStrDebug(entry.entry.Message))
		}
		entries = append(entries, entry.entry)
	}
	if len(invalid) > 0 {
		return nil, fmt.Errorf("a snapshot cannot record stash messages that are not UTF-8: %s; "+
			"to go on, keep any of these commits you need with `git branch <name> <commit>`, "+
			"then remove each entry, highest selector first, with `git reflog delete --rewrite 'refs/stash@{N}'`",
			strings.Join(invalid, ", "))
	}
	return entries, nil
}

type namedStashEntry struct {
	name  string
	entry SnapshotStashEntry
}

// namedStash keeps each message as the bytes Git prints, which need not be
// UTF-8; Git writes a reflog message on one line. --encoding=UTF-8 keeps
// i18n.logOutputEncoding from re-encoding messages that are UTF-8.
func namedStash(runner GitCommandRunner, checkout string) ([]namedStashEntry, error) {
	raw, err := gitBytes(runner, checkout, []string{"stash", "list", "--encoding=UTF-8", "--format=%gd%x00%H%x00%gs"}, nil, "read stash list")
	if err != nil {
		return nil, err
	}
	entries := []namedStashEntry{}
	for _, line := range gitLines(string(raw)) {
		name, entry, ok := strings.Cut(line, "\x00")
		if !ok {
			return nil, errors.New("missing stash selector")
		}
		commit, message, ok := strings.Cut(entry, "\x00")
		if !ok {
			return nil, errors.New("malformed stash entry")
		}
		entries = append(entries, namedStashEntry{name, SnapshotStashEntry{Commit: commit, Message: message}})
	}
	current, err := runGit(runner, checkout, []string{"rev-parse", "--verify", "--quiet", "refs/stash"}, nil)
	if err != nil {
		return nil, err
	}
	if current.Status != 0 && current.Status != 1 {
		return nil, gitFailure("read current stash ref", &current)
	}
	if current.Status == 0 {
		currentText, err := gitDecodeUTF8(current.Stdout)
		if err != nil {
			return nil, err
		}
		commit := strings.TrimSpace(currentText)
		if len(entries) == 0 || entries[0].entry.Commit != commit {
			// Git lists no entry while refs/stash names something other than
			// a commit, as a manual update-ref can leave it, so the entries
			// under it cannot be read and capture stops.
			named, err := namesCommit(runner, checkout, commit)
			if err != nil {
				return nil, err
			}
			if !named {
				return nil, nonCommitStashTip(runner, checkout, commit)
			}
			// With no reflog entry to name it, the entry's message is made
			// from the commit's subject, which need not be UTF-8.
			subject, err := gitBytes(runner, checkout, []string{"show", "-s", "--encoding=UTF-8", "--format=%s", commit}, nil, "read stash subject")
			if err != nil {
				return nil, err
			}
			message := strings.TrimSpace(gitFromUTF8Lossy(subject))
			entries = slices.Insert(entries, 0, namedStashEntry{"refs/stash", SnapshotStashEntry{Commit: commit, Message: message}})
		}
	}
	return entries, nil
}

// nonCommitStashTip is the capture error for a refs/stash that names tip,
// which is not a commit, with the command that repairs it: dropping the tip's
// reflog entry when an older one exists for Git to show again, or deleting
// the ref when nothing is hidden under it.
func nonCommitStashTip(runner GitCommandRunner, checkout, tip string) error {
	// Git exits 1 without a reflog and 128 when the reflog has one entry.
	prior, err := runGit(runner, checkout, []string{"rev-parse", "--verify", "--quiet", "refs/stash@{1}"}, nil)
	if err != nil {
		return err
	}
	if prior.Status == 0 {
		return fmt.Errorf("refs/stash names %s, which is not a commit, so Git hides the stashes under it; "+
			"run `git reflog delete --updateref --rewrite refs/stash@{0}` to restore them", tip)
	}
	return fmt.Errorf("refs/stash names %s, which is not a commit, and holds no stash; "+
		"run `git update-ref -d refs/stash` to remove it", tip)
}

func readHead(runner GitCommandRunner, checkout string) (SnapshotHead, error) {
	head, err := readHeadBytes(runner, checkout)
	if err == nil {
		err = validateHeadName(head.Name)
	}
	return head, err
}

// Validate the name as stored in JSON. Archives store just the branch,
// while a workspace snapshot records the full ref.
func validateHeadName(name string) error {
	if !utf8.ValidString(name) {
		return fmt.Errorf("HEAD names branch %s, which is not UTF-8; rename it", core.RustOsStrDebug(name))
	}
	return nil
}

// SymbolicHead returns the full ref as Git wrote it, or "" for detached HEAD.
// Callers storing it as text must check for invalid UTF-8.
func SymbolicHead(runner GitCommandRunner, checkout string) (string, error) {
	symbolic, err := runGit(runner, checkout, core.SymbolicHeadArgs(), nil)
	if err != nil {
		return "", err
	}
	switch symbolic.Status {
	case 0:
		return core.GitOutputLine(string(symbolic.Stdout)), nil
	case 1:
		return "", nil // detached
	default:
		return "", gitFailure("read symbolic HEAD", &symbolic)
	}
}

func readHeadBytes(runner GitCommandRunner, checkout string) (SnapshotHead, error) {
	name, err := SymbolicHead(runner, checkout)
	if err != nil {
		return SnapshotHead{}, err
	}
	if name == "" {
		// A switch may attach HEAD before rev-parse reads it. Recheck
		// before calling the commit detached. An attach followed by
		// another detach between the two observations is undetectable.
		resolved, err := runGit(runner, checkout, []string{"rev-parse", "--verify", "--quiet", "HEAD"}, nil)
		if err != nil {
			return SnapshotHead{}, err
		}
		name, err = SymbolicHead(runner, checkout)
		if err != nil {
			return SnapshotHead{}, err
		}
		if name == "" {
			if resolved.Status != 0 {
				return SnapshotHead{}, gitFailure("resolve detached HEAD", &resolved)
			}
			return SnapshotHead{Kind: core.SnapshotHeadDetached, Commit: core.GitOutputLine(string(resolved.Stdout))}, nil
		}
	}

	// Resolve the observed name through Git's ref backend. Revision
	// lookup guesses other namespaces, and listing refs compares spelling
	// even when a loose ref lives on a case-insensitive filesystem.
	head := SnapshotHead{Kind: core.SnapshotHeadBranch, Name: name}
	exists, err := runGit(runner, checkout, []string{"show-ref", "--verify", "--quiet", name}, nil)
	if err != nil {
		return SnapshotHead{}, err
	}
	switch exists.Status {
	case 0:
		head.Commit, err = gitText(runner, checkout, []string{"show-ref", "--verify", "--hash", name})
		return head, err
	case 1:
		if head.BranchName() == nil {
			return SnapshotHead{}, fmt.Errorf("HEAD names %s, which does not exist and is not a branch", core.RustOsStrDebug(name))
		}
		return head, nil
	default:
		return SnapshotHead{}, gitFailure("resolve symbolic HEAD", &exists)
	}
}

// headOID is the commit HEAD names, or "" when HEAD is unborn. Only a
// caller recording the branch name needs to validate it as UTF-8.
func headOID(runner GitCommandRunner, checkout string) (string, error) {
	head, err := readHeadBytes(runner, checkout)
	return head.Commit, err
}

// HeadCommit is the commit HEAD names, or emptyCommit when HEAD is unborn, for
// a command that needs one. An inspection asks headOID instead, because
// emptyCommit writes to the repository.
func HeadCommit(runner GitCommandRunner, checkout string) (string, error) {
	if head, err := headOID(runner, checkout); err != nil || head != "" {
		return head, err
	}
	return emptyCommit(runner, checkout)
}

// emptyCommit writes a commit with no files and no parent, the same one every
// time. A working state needs a parent and a checkout needs a commit; this one
// serves both when HEAD is unborn. A snapshot never records it as the HEAD.
func emptyCommit(runner GitCommandRunner, checkout string) (string, error) {
	tree, err := gitText(runner, checkout, []string{"mktree"})
	if err != nil {
		return "", err
	}
	output, err := gitSuccess(runner, checkout, &GitCommand{
		Arguments: []string{"commit-tree", tree, "-m", "empty"}, Env: syntheticGitCommitIdentity(),
	}, "write an empty commit")
	if err != nil {
		return "", err
	}
	return trimOutput(output, "decode the empty commit id")
}

// operation reports the Git operation in progress in checkout.
func operation(runner GitCommandRunner, checkout string, key CheckoutKey) (*GitOperation, error) {
	candidates := []struct {
		name string
		kind GitOperationKind
	}{
		{"rebase-merge", core.GitOperationKindRebase},
		{"rebase-apply", core.GitOperationKindRebase},
		{"MERGE_HEAD", core.GitOperationKindMerge},
		{"CHERRY_PICK_HEAD", core.GitOperationKindCherryPick},
		{"REVERT_HEAD", core.GitOperationKindRevert},
		{"sequencer", core.GitOperationKindCherryPick},
		{"BISECT_LOG", core.GitOperationKindBisect},
		{"BISECT_START", core.GitOperationKindBisect},
		// A squash can hold edits without MERGE_HEAD. Only use this
		// marker when no operation that Git can abort takes precedence.
		{"MERGE_AUTOSTASH", core.GitOperationKindMerge},
	}
	names := make([]string, len(candidates))
	for index, candidate := range candidates {
		names[index] = candidate.name
	}
	// One Git process locates every candidate.
	located, err := gitPaths(runner, checkout, append(names, "reftable"))
	if err != nil {
		return nil, err
	}
	reftable := located[len(candidates)][1]
	for index, candidate := range candidates {
		path := located[index][1]
		exists, err := checkpointTryExists(path)
		if err != nil {
			return nil, err
		}
		if !exists && (candidate.name == "CHERRY_PICK_HEAD" || candidate.name == "REVERT_HEAD" || candidate.name == "MERGE_AUTOSTASH") {
			if exists, err = reftableHolds(runner, checkout, reftable, candidate.name); err != nil {
				return nil, err
			}
		}
		if !exists {
			continue
		}
		if candidate.name == "rebase-apply" {
			applying, err := checkpointTryExists(gitJoin(path, "applying"))
			if err != nil {
				return nil, err
			}
			if applying {
				candidate.kind = core.GitOperationKindAm
			}
		}
		if candidate.name == "sequencer" {
			todo, err := os.ReadFile(gitJoin(path, "todo"))
			if err != nil {
				return nil, err
			}
			todoText, err := gitDecodeUTF8(todo)
			if err != nil {
				return nil, err
			}
			for _, line := range gitLines(todoText) {
				if strings.HasPrefix(line, "revert ") {
					candidate.kind = core.GitOperationKindRevert
					break
				}
			}
		}
		return &GitOperation{Checkout: key, Kind: candidate.kind}, nil
	}
	return nil, nil
}

// reftableHolds is whether checkout keeps name, such as REVERT_HEAD, as a ref in
// a reftable. Other repositories, where reftable does not exist, keep it as a
// file. MERGE_HEAD is a file in both. A branch or tag called name is not it.
func reftableHolds(runner GitCommandRunner, checkout, reftable, name string) (bool, error) {
	if exists, err := checkpointTryExists(reftable); err != nil || !exists {
		return false, err
	}
	output, err := runGit(runner, checkout, []string{"show-ref", "--exists", name}, nil)
	if err != nil {
		return false, err
	}
	switch output.Status {
	case 0:
		return true, nil
	case 2:
		return false, nil
	}
	return false, fmt.Errorf("look up %s: %s", name, checkpointLossy(output.Stderr))
}

func abortOperationArguments(kind GitOperationKind) [2]string {
	switch kind {
	case core.GitOperationKindMerge:
		return [2]string{"merge", "--abort"}
	case core.GitOperationKindRebase:
		return [2]string{"rebase", "--abort"}
	case core.GitOperationKindCherryPick:
		return [2]string{"cherry-pick", "--abort"}
	case core.GitOperationKindRevert:
		return [2]string{"revert", "--abort"}
	case core.GitOperationKindAm:
		return [2]string{"am", "--abort"}
	case core.GitOperationKindBisect:
		return [2]string{"bisect", "reset"}
	}
	panic(fmt.Sprintf("unclassified Git operation kind %v", kind))
}

func submoduleUncommittedState(runner GitCommandRunner, checkout string, tree *SnapshotWorktree) (bool, error) {
	// Inventory visits initialized parents before their children. Keep their
	// gitlinks by full path so a nested module never reopens its parent's index.
	pins := make(map[string]string)
	for _, link := range tree.IndexGitlinks {
		pins[gitComponentKey(link.Path)] = link.Commit
	}
	for _, module := range tree.InitializedSubmodules {
		if pins[gitComponentKey(module.Path)] != module.Commit {
			return true, nil
		}
		directory := gitJoin(checkout, module.Path)
		staged, err := stagedGitlinkChanges(runner, directory, module.Commit)
		if err != nil || staged {
			return staged, err
		}
		links, err := snapshotIndexGitlinks(runner, directory)
		if err != nil {
			return false, err
		}
		for _, link := range links {
			pins[gitComponentKey(gitJoin(module.Path, link.Path))] = link.Commit
		}
	}
	return false, nil
}

func stagedGitlinkChanges(runner GitCommandRunner, checkout, head string) (bool, error) {
	raw, err := stagedGitlinkDiff(runner, checkout, &head)
	if err != nil {
		return false, err
	}
	fields := snapshotNonEmptyFields(raw, 0)
	if len(fields)%2 != 0 {
		return false, errors.New("malformed staged Git diff")
	}
	for index := 0; index < len(fields); index += 2 {
		header := fields[index]
		parts := bytes.Split(header, []byte(" "))
		if bytes.HasPrefix(header, []byte(":160000 ")) || (len(parts) > 1 && string(parts[1]) == "160000") {
			return true, nil
		}
	}
	return false, nil
}

func intentToAddPaths(runner GitCommandRunner, checkout string) ([]string, error) {
	changes := func(visibility string) (map[string]string, error) {
		raw, err := gitBytes(runner, checkout, []string{
			"diff", "--cached", "--raw", "--no-abbrev", "--no-renames", "--no-ext-diff",
			"--ignore-submodules=all", visibility, "-z",
		}, nil, "inspect intent-to-add index entries")
		if err != nil {
			return nil, err
		}
		fields := snapshotNonEmptyFields(raw, 0)
		if len(fields)%2 != 0 {
			return nil, errors.New("malformed intent-to-add index diff")
		}
		entries := map[string]string{}
		for index := 0; index < len(fields); index += 2 {
			entries[string(fields[index+1])] = string(fields[index])
		}
		return entries, nil
	}
	invisible, err := changes("--ita-invisible-in-index")
	if err != nil {
		return nil, err
	}
	visible, err := changes("--ita-visible-in-index")
	if err != nil {
		return nil, err
	}
	// Compare complete entry identities in both directions. For a HEAD path,
	// ITA can be a modification when visible and a deletion when invisible;
	// an empty HEAD blob may disappear from the visible diff altogether.
	differing := map[string]bool{}
	for _, entries := range []map[string]string{invisible, visible} {
		for path := range entries {
			left, inLeft := invisible[path]
			right, inRight := visible[path]
			if inLeft != inRight || left != right {
				differing[path] = true
			}
		}
	}
	paths := []string{}
	for _, raw := range slices.Sorted(maps.Keys(differing)) {
		path, err := core.FromGitBytes([]byte(raw))
		if err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, nil
}

// snapshotTempFile is a private index a guard removes.
type snapshotTempFile struct {
	path string
}

// remove removes the index and sidecars Git writes beside it. Git normally
// removes them itself, but a cancelled capture can be killed while writing
// one; the runner has reaped that process group before the guard runs, and no
// other process uses this private index.
func (t snapshotTempFile) remove() {
	removeTemporaryGitIndex(t.path)
}

// removeTemporaryGitIndex removes an index and its Git-created sidecars.
// Callers must first ensure that no Git process using the index is running.
func removeTemporaryGitIndex(path string) {
	_ = os.Remove(path)
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return
	}
	prefix := filepath.Base(path) + "."
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			_ = os.Remove(filepath.Join(filepath.Dir(path), entry.Name()))
		}
	}
}

// privateIndex is a private index beside the real one, which preserves
// split-index lookup while letting snapshot inspection remove gitlinks or
// record a working state safely. The caller removes it.
func privateIndex(runner GitCommandRunner, checkout string) (snapshotTempFile, error) {
	index, err := gitPath(runner, checkout, "index")
	if err != nil {
		return snapshotTempFile{}, err
	}
	return copyIndex(runner, index)
}

var errCheckoutMoved = errors.New("HEAD or index changed during capture; retry the checkpoint")

// A checkout without an index needs an absent private index too.
func openIndex(path string) (*os.File, error) {
	input, err := core.OpenForReading(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return input, err
}

// Observe HEAD while holding the index open. Git replaces its index by
// rename, so check that we still have the version that spanned the read.
// This cannot make Git's separate index and HEAD updates atomic.
func freezeCheckout(runner GitCommandRunner, checkout string) (*frozenCheckout, error) {
	path, err := gitPath(runner, checkout, "index")
	if err != nil {
		return nil, err
	}
	input, err := openIndex(path)
	if err != nil {
		return nil, err
	}
	if input != nil {
		defer input.Close() //nolint:errcheck // read-only handle
	}
	// Validate the name where it is recorded: archives store short names.
	head, err := readHeadBytes(runner, checkout)
	if err != nil {
		return nil, fmt.Errorf("repository has no valid Git HEAD: %w", err)
	}
	current, err := os.Stat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if (input == nil) != (current == nil) {
		return nil, errCheckoutMoved
	}
	if input != nil {
		opened, err := input.Stat()
		if err != nil {
			return nil, err
		}
		if !os.SameFile(opened, current) {
			return nil, errCheckoutMoved
		}
	}
	index, err := copyOpenIndex(runner, path, input)
	if err != nil {
		return nil, err
	}
	return &frozenCheckout{inner: runner, directory: checkout, head: head, index: index}, nil
}

func copyIndex(runner GitCommandRunner, index string) (snapshotTempFile, error) {
	input, err := openIndex(index)
	if err != nil {
		return snapshotTempFile{}, err
	}
	if input != nil {
		defer input.Close() //nolint:errcheck // read-only handle
	}
	return copyOpenIndex(runner, index, input)
}

func copyOpenIndex(runner GitCommandRunner, index string, input *os.File) (snapshotTempFile, error) {
	parent, ok := checkpointParent(index)
	if !ok {
		return snapshotTempFile{}, errors.New("index has no parent")
	}
	file, err := os.CreateTemp(parent, ".tmp")
	if err != nil {
		return snapshotTempFile{}, err
	}
	temporary := snapshotTempFile{path: file.Name()}
	file.Close() //nolint:errcheck // nothing is written through this handle
	if input == nil {
		temporary.remove()
		return temporary, nil
	}
	ctx, _ := localGitContext(runner)
	info, err := snapshotCopyOpenFile(ctx, input, temporary.path)
	if err != nil {
		temporary.remove()
		return snapshotTempFile{}, err
	}
	// Git compares content for entries as new as the index. Use the
	// open file's timestamp because Git can replace the live path during
	// the copy. A newer timestamp can hide a same-size edit.
	if err := os.Chtimes(temporary.path, time.Time{}, info.ModTime()); err != nil {
		temporary.remove()
		return snapshotTempFile{}, err
	}
	return temporary, nil
}

// workingState records the tracked changes as a stash commit. Keep the
// original stages available to Git while converting conflicts to edits.
func (runner *frozenCheckout) workingState() (*string, []string, error) {
	checkout := runner.directory
	temporary, err := copyIndex(runner, runner.index.path)
	if err != nil {
		return nil, nil, err
	}
	defer temporary.remove()
	unmerged, err := unmergedEntries(runner, checkout)
	if err != nil {
		return nil, nil, err
	}
	stages := gitmodulesStages(unmerged)
	conflicts, err := mergeConflictsAsEdits(runner, checkout, temporary.path, unmerged)
	if err != nil {
		return nil, nil, err
	}
	head := runner.head.Commit
	if head == "" {
		if head, err = emptyCommit(runner, checkout); err != nil {
			return nil, nil, err
		}
	}
	// Restore writes the working tree and then the index over it, which leaves
	// a file `git rm --cached` left on disk untracked again.
	removed, err := removedFiles(runner, checkout, head, nil)
	if err != nil {
		return nil, nil, err
	}
	trees, err := workingTrees(runner, checkout, temporary.path, head, removed, nil)
	if err != nil {
		return nil, nil, err
	}
	// A snapshot records the index's submodules on their own.
	if !trees.filesChanged && len(stages) == 0 {
		return nil, conflicts, nil
	}
	// The working state has the same two parents as a tracked Git stash.
	commit := func(tree string, message string, parents ...string) (string, error) {
		arguments := []string{"commit-tree", tree, "-m", message}
		for _, parent := range parents {
			arguments = append(arguments, "-p", parent)
		}
		output, err := gitSuccess(runner, checkout, &GitCommand{Arguments: arguments, Env: syntheticGitCommitIdentity()},
			"record the working state")
		if err != nil {
			return "", err
		}
		return trimOutput(output, "decode the working state commit id")
	}
	// A tree cannot hold more than one entry per path. Give the index
	// commit a second parent whose tree holds the .gitmodules entries under
	// their stage numbers. This keeps even blobs absent from the saved refs
	// in the pack, without using a stash's untracked-files parent.
	parents := []string{head}
	if len(stages) > 0 {
		var listing strings.Builder
		for _, entry := range stages {
			fmt.Fprintf(&listing, "%s %s %s\t%d\n", entry.Mode, conflictObjectType(entry.Mode), entry.Object, entry.Stage)
		}
		tree, err := gitBytes(runner, checkout, []string{"mktree"}, []byte(listing.String()), "save the .gitmodules conflict")
		if err != nil {
			return nil, nil, err
		}
		conflict, err := commit(strings.TrimSpace(string(tree)), ".gitmodules conflict")
		if err != nil {
			return nil, nil, err
		}
		parents = append(parents, conflict)
	}
	staged, err := commit(trees.index, "index", parents...)
	if err != nil {
		return nil, nil, err
	}
	state, err := commit(trees.work, "WIP", head, staged)
	if err != nil {
		return nil, nil, err
	}
	return &state, conflicts, nil
}

// A gitlink stage names a commit in another repository.
func conflictObjectType(mode string) string {
	if mode == "160000" {
		return "commit"
	}
	return "blob"
}

// gitmodulesStages returns the one conflict that cannot safely be restored
// as an ordinary edit. Git would parse the conflict markers as configuration.
func gitmodulesStages(entries []core.SavedUnmergedEntry) []core.SavedUnmergedEntry {
	var stages []core.SavedUnmergedEntry
	for _, entry := range entries {
		if entry.Path == ".gitmodules" {
			stages = append(stages, entry)
		}
	}
	return stages
}

// restoreGitmodulesConflict replaces stage zero and installs all saved
// stages in one index update, leaving the working file untouched.
func restoreGitmodulesConflict(runner GitCommandRunner, checkout string, stages []core.SavedUnmergedEntry) error {
	if len(stages) == 0 {
		return nil
	}
	var input strings.Builder
	fmt.Fprintf(&input, "0 %s\t.gitmodules\x00", stages[0].Object)
	for _, entry := range stages {
		fmt.Fprintf(&input, "%s %s %d\t.gitmodules\x00", entry.Mode, entry.Object, entry.Stage)
	}
	_, err := gitBytes(runner, checkout, []string{"update-index", "-z", "--index-info"}, []byte(input.String()), "restore the .gitmodules conflict")
	return err
}

// The index commit has only its HEAD parent in older snapshots and when
// .gitmodules is not conflicted. Restore the stages last so Git can use
// our side of .gitmodules to find URLs during submodule initialization.
func restoreWorkingConflict(runner GitCommandRunner, checkout string, state string) error {
	parents, err := gitText(runner, checkout, []string{"rev-list", "--parents", "-n", "1", state + "^2"})
	if err != nil {
		return err
	}
	if len(strings.Fields(parents)) < 3 {
		return nil
	}
	listing, err := gitText(runner, checkout, []string{"ls-tree", state + "^2^2"})
	if err != nil {
		return err
	}
	var stages []core.SavedUnmergedEntry
	for _, line := range gitLines(listing) {
		fields := strings.Fields(line)
		if len(fields) != 4 || fields[1] != conflictObjectType(fields[0]) || len(fields[3]) != 1 || fields[3][0] < '1' || fields[3][0] > '3' {
			return fmt.Errorf("invalid .gitmodules conflict entry %q", line)
		}
		stages = append(stages, core.SavedUnmergedEntry{Mode: fields[0], Object: fields[2], Stage: fields[3][0] - '0', Path: ".gitmodules"})
	}
	return restoreGitmodulesConflict(runner, checkout, stages)
}

// conflictEntries chooses one ordinary entry per unmerged path, in index order.
//
// The entry is the checkout's own side, so the file on disk becomes an unstaged
// edit of it. A path its own side does not hold keeps the entry of another
// side while there is something on disk, which would otherwise be untracked and
// left out. When there is nothing, the entry's mode is 0, which removes the
// path from an index. A directory is something only for a submodule: the files
// in one that has replaced a file have paths of their own (#2477).
func conflictEntries(checkout string, unmerged []core.SavedUnmergedEntry) ([]core.SavedUnmergedEntry, error) {
	var entries []core.SavedUnmergedEntry
	for _, path := range uniquePaths(unmerged) {
		var chosen core.SavedUnmergedEntry
		for len(unmerged) > 0 && unmerged[0].Path == path {
			if chosen.Stage != 2 {
				chosen = unmerged[0]
			}
			unmerged = unmerged[1:]
		}
		if chosen.Stage != 2 {
			entry, err := worktreeEntry(checkout, path)
			if err != nil {
				return nil, err
			}
			if entry == nil || entry.IsDir() && chosen.Mode != "160000" {
				chosen.Mode = "0"
			}
		}
		entries = append(entries, chosen)
	}
	return entries, nil
}

// mergeConflictsAsEdits gives each unmerged path of index, a private index of
// checkout, the ordinary entry conflictEntries chooses, because Git writes no
// tree from an unmerged index. It returns the paths restored as ordinary edits.
//
// Conflicts come from an operation in progress, or from a conflicted
// `git stash pop`, `git cherry-pick -n` or `git merge --squash` that set no edits
// aside, which leave no operation in progress.
func mergeConflictsAsEdits(runner GitCommandRunner, checkout, index string, unmerged []core.SavedUnmergedEntry) ([]string, error) {
	env := [][2]string{{"GIT_INDEX_FILE", index}}
	chosen, err := conflictEntries(checkout, unmerged)
	if err != nil || len(chosen) == 0 {
		return nil, err
	}
	var paths []string
	var entries []byte
	for _, entry := range chosen {
		if entry.Path != ".gitmodules" {
			paths = append(paths, entry.Path)
		}
		entries = append(entries, entry.Mode+" "+entry.Object+"\t"+entry.Path+"\x00"...)
	}
	// An entry with no stage replaces every unmerged entry of its path.
	if _, err := gitSuccess(runner, checkout, &GitCommand{
		Arguments: []string{"update-index", "-z", "--index-info"}, Stdin: entries, Env: env,
	}, "record conflicted files as edits"); err != nil {
		return nil, err
	}
	return paths, nil
}

// conflictNotice says that the conflicts at paths were saved as edits. It
// names one path, because a checkout can hold any number of them and the
// manifest that carries the notice has a size limit.
func conflictNotice(paths []string) string {
	more := ""
	if len(paths) > 1 {
		more = fmt.Sprintf(" (and %d more)", len(paths)-1)
	}
	return fmt.Sprintf("Unresolved conflicts were saved as ordinary edits; Git no longer marks these files as conflicted: %s%s",
		checkpointLossy([]byte(paths[0])), more)
}

// savedOperations are the Git operations in progress in the checkouts of a
// snapshot, which does not keep them, and the edits Git set aside for them.
type savedOperations struct {
	operations  []GitOperation
	autostashes []SnapshotStashEntry
}

// detectAndAdd is for readers without an operation from the inventory.
func (s *savedOperations) detectAndAdd(runner GitCommandRunner, checkout string, key CheckoutKey) (*GitOperation, error) {
	op, err := operation(runner, checkout, key)
	if err != nil {
		return nil, err
	}
	return op, s.add(runner, checkout, op)
}

// add records the operation in progress in checkout, if any, and the edits Git
// set aside for it. Git applies those when the operation ends, or makes them a
// stash entry with this message when they no longer apply. The snapshot keeps
// them as that entry.
func (s *savedOperations) add(runner GitCommandRunner, checkout string, operation *GitOperation) error {
	if operation == nil {
		return nil
	}
	s.operations = append(s.operations, *operation)
	located, err := gitPaths(runner, checkout, []string{"rebase-merge/autostash", "rebase-apply/autostash", "MERGE_AUTOSTASH", "reftable"})
	if err != nil {
		return err
	}
	var recorded []string
	for _, location := range located[:3] {
		content, err := os.ReadFile(location[1])
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		recorded = append(recorded, string(content))
	}
	held, err := reftableHolds(runner, checkout, located[3][1], "MERGE_AUTOSTASH")
	if err != nil {
		return err
	}
	if held {
		// Git looks for this name before a branch or tag of the same name.
		commit, err := gitSuccess(runner, checkout, &GitCommand{Arguments: []string{"rev-parse", "--verify", "--quiet", "MERGE_AUTOSTASH"}}, "read MERGE_AUTOSTASH")
		if err != nil {
			return err
		}
		recorded = append(recorded, string(commit))
	}
	for _, content := range recorded {
		// A file can be left empty or cut short, or name a commit that Git has
		// removed or that is no stash. Git cannot use it then either, and it
		// must not fail the capture or the restore of the other edits.
		commit := strings.TrimSpace(content)
		stash, err := isStashCommit(runner, checkout, commit)
		if err != nil {
			return err
		}
		if stash {
			s.autostashes = append(s.autostashes, SnapshotStashEntry{Commit: commit, Message: "autostash"})
		}
	}
	return nil
}

// addTo puts the edits Git set aside before the entries of stash. It forgets
// those that stash or another checkout has already.
func (s *savedOperations) addTo(stash []SnapshotStashEntry) []SnapshotStashEntry {
	var added []SnapshotStashEntry
	for _, entry := range s.autostashes {
		same := func(other SnapshotStashEntry) bool { return other.Commit == entry.Commit }
		if !slices.ContainsFunc(stash, same) && !slices.ContainsFunc(added, same) {
			added = append(added, entry)
		}
	}
	s.autostashes = added
	return slices.Concat(added, stash)
}

// notices say what the snapshot keeps of the checkouts with an operation.
// Edits that Git set aside do not depend on HEAD, so the snapshot has them even
// when it skipped the working state.
func (s *savedOperations) notices(skipped bool) []string {
	var notices []string
	if len(s.operations) > 0 {
		notice := fmt.Sprintf("The Git operation in progress (%s) was not saved.", core.GitOperationNames(s.operations))
		if !skipped {
			notice += " Uncommitted changes to tracked files were saved."
		}
		notices = append(notices, notice)
	}
	if len(s.autostashes) > 0 {
		notices = append(notices, "Edits that Git set aside when the operation started were saved in the stash, as \"autostash\".")
	}
	return notices
}

// applyWorkingState restores a working state onto the HEAD it was captured
// at, then writes the bytes on disk it carries for each changed file over
// the files Git converted (raw_worktree.go).
//
// The state's tree is the files and its second parent is the index, so both
// are read as they are. `git stash apply --index` would instead make a patch
// of the staged changes, which leaves out a submodule marked `ignore = all`,
// and merge the files (#2437).
//
// --reset also takes a file that Git reports as modified straight after
// checking it out, as it does a committed CRLF file under eol=crlf, where -m
// refuses. With -u it overwrites an untracked file in the way of a tracked
// one, as the `git reset --hard` of checkoutHead already did. That loses
// nothing: every caller restores into a checkout Mjolnir made for this
// restore, never into a person's own directory. The only other files there by
// then are those a Move brought for `.mj/keep`, from the captured checkout.
func applyWorkingState(runner GitCommandRunner, checkout string, state string) error {
	if _, err := gitText(runner, checkout, []string{"read-tree", "--reset", "-u", "--no-recurse-submodules", state}); err != nil {
		return err
	}
	if _, err := gitText(runner, checkout, []string{"read-tree", "--reset", state + "^2"}); err != nil {
		return err
	}
	return writeRawWorktreeFiles(runner, checkout, nil, state+"^1", state+"^2", state)
}

// transportURL splits Git's explicit helper syntax, which wraps an
// underlying URL (https::https://...), into the helper prefix and address.
func transportURL(value string) (string, string) {
	address := value
	for {
		helper, inner, ok := strings.Cut(address, "::")
		if !ok || helper == "" || !snapshotHelperName(helper) {
			break
		}
		address = inner
	}
	return value[:len(value)-len(address)], address
}

func snapshotHelperName(helper string) bool {
	for index := 0; index < len(helper); index++ {
		character := helper[index]
		if !(character >= '0' && character <= '9' || character >= 'a' && character <= 'z' ||
			character >= 'A' && character <= 'Z' || strings.IndexByte("+.-_", character) >= 0) {
			return false
		}
	}
	return true
}

// redactSnapshotURL strips credentials even from incomplete rewrite
// prefixes, which URL parsers reject (for example https://user:token@
// without a host).
func redactSnapshotURL(value string) (string, error) {
	transport, address := transportURL(value)
	if transport != "" {
		redacted, err := redactSnapshotURL(address)
		if err != nil {
			return "", err
		}
		return transport + redacted, nil
	}
	if redacted := core.RedactOriginCredentials(value); redacted != value {
		return redacted, nil
	}
	if url, ok := core.ParseURL(value); ok && (url.Scheme() == "http" || url.Scheme() == "https") {
		return value, nil
	}
	if scheme := strings.Index(value, "://"); scheme >= 0 {
		authority := scheme + 3
		end := len(value)
		if offset := strings.IndexAny(value[authority:], "/?#"); offset >= 0 {
			end = authority + offset
		}
		if at := strings.LastIndexByte(value[authority:end], '@'); at >= 0 {
			userinfo := value[authority : authority+at]
			if strings.EqualFold(value[:scheme], "http") || strings.EqualFold(value[:scheme], "https") {
				return value[:authority] + value[authority+at+1:], nil
			}
			if username, _, ok := strings.Cut(userinfo, ":"); ok {
				return value[:authority] + username + "@" + value[authority+at+1:], nil
			}
		}
	} else if !snapshotIsAbsolute(value) {
		if at := strings.IndexByte(value, '@'); at >= 0 && strings.Contains(value[at+1:], ":") {
			if username, _, ok := strings.Cut(value[:at], ":"); ok {
				return username + "@" + value[at+1:], nil
			}
		}
	}
	return value, nil
}

func resolveRemotePath(checkout string, remote string) (string, error) {
	if !snapshotIsAbsolute(remote) && !core.RelativeGitURL(core.ThisMachineOS(), remote) {
		return remote, nil
	}
	absolute, err := core.AbsolutePath(gitJoin(checkout, remote))
	if err != nil {
		return "", err
	}
	canonical, err := core.Canonicalize(absolute)
	switch {
	case err == nil:
		absolute = canonical
	case errors.Is(err, fs.ErrNotExist):
	default:
		return "", fmt.Errorf("resolve Git remote path: %w", err)
	}
	if !snapshotValidUTF8(absolute) {
		return "", errors.New("Git remote path is not UTF-8")
	}
	return absolute, nil
}

func absoluteConfigURL(checkout string, value string) (string, error) {
	if !core.RelativeGitURL(core.ThisMachineOS(), value) {
		return value, nil
	}
	// Preserve URL text for prefix rewrites; filesystem canonicalization can
	// move a symlinked destination outside its configured pushInsteadOf
	// prefix.
	anchor := checkout
	if !snapshotIsAbsolute(checkout) {
		absolute, err := core.AbsolutePath(checkout)
		if err != nil {
			return "", err
		}
		anchor = absolute
	}
	stored := gitJoin(anchor, value)
	if !snapshotValidUTF8(stored) {
		return "", errors.New("Git config path is not UTF-8")
	}
	if strings.HasSuffix(value, "/") && !strings.HasSuffix(stored, "/") {
		stored += "/"
	}
	return stored, nil
}

// recordedOrigin is the origin URL a snapshot records for value: the
// configured spelling, redacted, except that a local path with `..` resolves
// as Git resolves it.
func recordedOrigin(checkout string, value string) (string, error) {
	relocated, err := relocateOrigin(checkout, value)
	if err != nil {
		return "", err
	}
	return redactSnapshotURL(relocated)
}

// Compare spellings before redaction so removing credentials is never
// mistaken for moving a local path.
func relocateOrigin(checkout string, value string) (string, error) {
	resolved, err := absoluteConfigURL(checkout, value)
	if err != nil {
		return "", err
	}
	if (snapshotIsAbsolute(value) || core.RelativeGitURL(core.ThisMachineOS(), value)) &&
		slices.ContainsFunc(checkpointComponents(resolved), func(component checkpointComponent) bool {
			return component.kind == checkpointComponentParentDir
		}) {
		// `..` must resolve as Git resolves it, through symlinks, and must not
		// route through the checkout that teardown removes. A spelling outside
		// the checkout stays as configured so Git's transport and any
		// insteadOf/pushInsteadOf prefix resolve the same repository at restore.
		anchor := checkout
		if !snapshotIsAbsolute(checkout) {
			var err error
			if anchor, err = core.AbsolutePath(checkout); err != nil {
				return "", err
			}
		}
		if checkpointPathStartsWith(resolved, anchor) {
			// Resolve only through the last parent. Git appends suffixes
			// to the remaining text: mirror/. and mirror need not open
			// the same repository.
			prefix, tail := resolved, ""
			if i := strings.LastIndex(filepath.ToSlash(resolved)+"/", "/../"); i >= 0 {
				prefix, tail = resolved[:i+3], resolved[i+3:]
			}
			if canonical, err := core.Canonicalize(prefix); err == nil {
				if tail != "" && checkpointIsSeparator(canonical[len(canonical)-1]) {
					tail = tail[1:]
				}
				// Git writes the rest with slashes. Windows rewrite rules
				// match text, so give the path one spelling throughout.
				canonical += filepath.FromSlash(tail)
				if !snapshotValidUTF8(canonical) {
					return "", errors.New("Git origin is not UTF-8")
				}
				return canonical, nil
			}
		}
	}
	return resolved, nil
}

// RecordedOrigin is a recorded snapshot origin after resolving which kind of
// source it names.
//
//sumtype:decl
type RecordedOrigin interface {
	// URL is the string Git must receive for clone, fetch and transport
	// probes.
	URL() string
	recordedOrigin()
}

// RecordedOriginNetwork is a network Git URL, passed to Git as written.
type RecordedOriginNetwork struct{ Value string }

// RecordedOriginLocal is a repository on the target's filesystem.
type RecordedOriginLocal struct{ Origin LocalRecordedOrigin }

func (RecordedOriginNetwork) recordedOrigin() {}
func (RecordedOriginLocal) recordedOrigin()   {}

func (o RecordedOriginNetwork) URL() string { return o.Value }
func (o RecordedOriginLocal) URL() string   { return o.Origin.URL }

// LocalRecordedOrigin is a local origin with two views of the same spelling:
// the string Git receives (which keeps `..` and file-URL spelling so
// transport and rewrite rules see what capture recorded) and the filesystem
// path Git's transport receives. Git opens a repository near that path, not
// necessarily at it (LocalTransportRepository).
type LocalRecordedOrigin struct {
	URL  string
	Path string
}

// Expand only the filesystem view of a home-relative URL. Git's path
// lookup uses the same HOME and user database as its local transport,
// including on an SSH target. Keep the original spelling for rewrites.
func gitTransportPath(runner GitCommandRunner, directory, path string) (string, bool, error) {
	if !core.HomeRelativeGitURL(path) {
		return path, true, nil
	}
	output, err := runGit(runner, directory, []string{"-c", "mj.path=" + path, "config", "--type=path", "--get", "mj.path"}, nil)
	if err != nil {
		return "", false, err
	}
	if output.Status != 0 {
		// An unknown user makes this repository unavailable, as for a missing directory.
		return "", false, nil
	}
	expanded, err := gitDecodeUTF8(bytes.TrimSuffix(output.Stdout, []byte("\n")))
	return expanded, err == nil, err
}

// LocalTransportRepository is the Git directory, or the gitfile that names
// one, that Git's local transport opens for the repository at path, or ""
// when it opens none. The path is absolute or home-relative. The runner
// runs Git in directory and regularFile checks for a regular file, both
// on the machine that holds path.
//
// Upload-pack's enter_repo (path.c) drops trailing slashes and takes the
// first of path/.git, path, path.git/.git and path.git that is a regular file
// or a Git directory; a regular file must be a gitfile, or upload-pack fails.
// It never looks for a repository around path, as `git -C path` does. Here
// `rev-parse --resolve-git-dir` accepts a Git directory or a gitfile and
// dies (status 128) on anything else; then a regular file ends the search, as
// it does in enter_repo, and also stands for a bundle, which the transport
// reads in place of a repository. Upload-pack can still refuse the
// repository chosen (its owner, its format), so only a caller that saw the
// transport answer has the transport's repository.
func LocalTransportRepository(runner GitCommandRunner, regularFile func(string) (bool, error), directory string, path string) (string, error) {
	if path == "" {
		return "", nil
	}
	path, ok, err := gitTransportPath(runner, directory, path)
	if err != nil || !ok {
		return "", err
	}
	// Like enter_repo, only `/` is dropped: Git for Windows keeps a
	// trailing backslash too.
	for len(path) > 1 && strings.HasSuffix(path, "/") {
		path = path[:len(path)-1]
	}
	for _, suffix := range []string{"/.git", "", ".git/.git", ".git"} {
		if strings.HasSuffix(path, "/") {
			// The root: `/.git`, the file Git's `//.git` names.
			suffix = strings.TrimPrefix(suffix, "/")
		}
		candidate := path + suffix
		output, err := runner.Run(directory, &GitCommand{
			Arguments: []string{"rev-parse", "--resolve-git-dir", candidate},
			ReadOnly:  true,
		})
		if err != nil {
			return "", err
		}
		switch output.Status {
		case 0:
			return candidate, nil
		case 128:
		default:
			return "", gitFailure("resolve local origin repository", &output)
		}
		regular, err := regularFile(candidate)
		if err != nil {
			return "", err
		}
		if regular {
			return "", nil
		}
	}
	return "", nil
}

// LocalRegularFile is whether path on this machine is a regular file,
// following symbolic links: stat(2) and S_ISREG, which Git asks of a
// repository candidate. A path stat cannot reach is none, as for Git.
func LocalRegularFile(path string) (bool, error) {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular(), nil
}

// ResolveRecordedOrigin resolves a recorded origin into the source Git will
// actually reach.
//
// An absolute local path keeps its `.`/`..` spelling, so `git clone`,
// `git ls-remote` and a later `git fetch` resolve symlinks exactly as Git
// does. A relative legacy origin is anchored lexically at `checkout`: the
// checkout does not exist yet during a staging restore, and verification has
// always interpreted those spellings that way. File URLs keep their spelling
// as well; their filesystem path is decoded here without URL dot-segment
// normalization, which would disagree with Git (for example
// `file:///srv/session/../origin.git` resolves through a `session` symlink).
func ResolveRecordedOrigin(origin string, checkout string) (RecordedOrigin, error) {
	if core.ValidateNetworkURL(origin) == nil {
		return RecordedOriginNetwork{Value: origin}, nil
	}
	if len(origin) >= 5 && strings.EqualFold(origin[:5], "file:") {
		path, err := fileURLPath(origin)
		if err != nil {
			return nil, core.RefusalPreconditionf("The saved Git origin has an invalid `file://` URL. Keep the recovery copy and start a new session from the original repository or a backup.").Wrap(err)
		}
		return RecordedOriginLocal{Origin: LocalRecordedOrigin{URL: origin, Path: path}}, nil
	}
	if core.IsAbsoluteOnHostOrTarget(origin) || core.HomeRelativeGitURL(origin) {
		return RecordedOriginLocal{Origin: LocalRecordedOrigin{URL: origin, Path: origin}}, nil
	}
	if core.RelativeGitURL(core.ThisMachineOS(), origin) {
		// Generations published before absolute recording stored a path
		// relative to the checkout. The checkout does not exist yet while a
		// staging clone is restored, so anchor it lexically at the final
		// location; verification has always interpreted these spellings this
		// way. New generations record an absolute path and keep their `..`.
		url := core.Text(core.Normalize(core.Join(checkout, origin)))
		return RecordedOriginLocal{Origin: LocalRecordedOrigin{URL: url, Path: url}}, nil
	}
	if err := core.ValidateNetworkURL(origin); err != nil {
		return nil, err
	}
	panic("network URL validation either accepts or refuses an origin")
}

// fileURLPath is the filesystem path a `file://` URL names, keeping dot
// segments and the percent-decoding Git applies. A single-slash `file:`
// spelling is not a local URL to Git (it becomes an scp-like `file:` host),
// so only `file://` is read.
func fileURLPath(origin string) (string, error) {
	if len(origin) < 7 || !strings.EqualFold(origin[:7], "file://") {
		return "", errors.New("a local Git file URL must use file://")
	}
	rest := origin[7:]
	if runtime.GOOS == "windows" {
		// Git for Windows reads a drive path right after `file://`, the way
		// `"file://" + path` spells one (`file://C:\repo`, `file://C:/repo`),
		// as the whole path, not as a host (parse_connect_url in connect.c).
		if whole := snapshotPercentDecode(rest); core.IsWindowsAbsolute(string(whole)) {
			return recordedFilePath(whole)
		}
	}
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		return "", errors.New("a local Git file URL must contain an absolute path")
	}
	host, encoded := rest[:slash], rest[slash:]
	decoded, err := recordedFilePath(snapshotPercentDecode(encoded))
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		if strings.HasPrefix(decoded, "/") && len(decoded) > 2 &&
			(decoded[1] >= 'a' && decoded[1] <= 'z' || decoded[1] >= 'A' && decoded[1] <= 'Z') && decoded[2] == ':' {
			return decoded[1:], nil
		}
		if host != "" && !strings.EqualFold(host, "localhost") {
			return "//" + host + decoded, nil
		}
	}
	return decoded, nil
}

func recordedFilePath(decoded []byte) (string, error) {
	if bytes.IndexByte(decoded, 0) >= 0 {
		return "", errors.New("file origin contains an invalid NUL path byte")
	}
	if !utf8.Valid(decoded) {
		return "", errors.New("a local Git file URL path is not UTF-8")
	}
	return string(decoded), nil
}

// resolveSubmoduleURL resolves .gitmodules URLs against the only remote
// restore recreates: origin.
func resolveSubmoduleURL(runner GitCommandRunner, checkout string, url string, originOverride *string) (string, error) {
	if !strings.HasPrefix(url, "./") && !strings.HasPrefix(url, "../") {
		return absoluteConfigURL(checkout, url)
	}
	base, err := configValues(runner, checkout, "remote.origin.url")
	if err != nil {
		return "", err
	}
	switch {
	case originOverride != nil:
		return relativeSubmoduleURL(*originOverride, url, checkout)
	case len(base) > 0:
		return relativeSubmoduleURL(base[len(base)-1], url, checkout)
	}
	return resolveRemotePath(checkout, url)
}

// relativeSubmoduleURL resolves ../sub.git as Git does, treating the
// superproject URL as a directory.
func relativeSubmoduleURL(base string, relative string, checkout string) (string, error) {
	isURL := strings.Contains(base, "://")
	scpColon := -1
	if !isURL && !snapshotIsAbsolute(base) {
		scpColon = strings.IndexByte(base, ':')
	}
	if !isURL && scpColon < 0 {
		absolute, err := absoluteConfigURL(checkout, base)
		if err != nil {
			return "", err
		}
		base = absolute
		if runtime.GOOS == "windows" {
			base = strings.ReplaceAll(base, `\`, "/")
		}
	}
	minimum := 0
	if scheme, address, ok := strings.Cut(base, "://"); ok {
		slash := strings.IndexByte(address, '/')
		if slash < 0 {
			slash = len(address)
		}
		minimum = len(scheme) + 3 + slash
	} else if scpColon >= 0 {
		minimum = scpColon + 1
	}
	base = base[:len(strings.TrimRight(base, "/"))]
	suffix := relative
	// Git consumes only the leading ./ and ../ components. Preserve the
	// remaining suffix literally: an internal x/.. may cross a symlink.
	for {
		if rest, ok := strings.CutPrefix(suffix, "./"); ok {
			suffix = rest
		} else if rest, ok := strings.CutPrefix(suffix, "../"); ok {
			split := strings.LastIndexByte(base, '/')
			if split < minimum {
				split = -1
			}
			if split < 0 && scpColon >= 0 && len(base) > minimum {
				split = scpColon + 1
			}
			if split < 0 {
				return "", errors.New("relative submodule URL escapes its remote")
			}
			base = base[:split]
			suffix = rest
		} else {
			break
		}
	}
	separator := "/"
	if scpColon >= 0 && strings.HasSuffix(base, ":") {
		separator = ""
	}
	return base + separator + suffix, nil
}

func checkStashConsent(runner GitCommandRunner, checkout string, stash []SnapshotStashEntry, consent core.DiscardConsent, key CheckoutKey) error {
	if consent {
		return nil
	}
	var items []UntrackedItem
	for _, entry := range stash {
		untracked, err := stashHasUntracked(runner, checkout, entry.Commit)
		if err != nil {
			return err
		}
		if untracked {
			item := core.UntrackedItem{Kind: core.UntrackedItemStash, Checkout: key, Commit: entry.Commit, Message: entry.Message}
			items = append(items, item)
		}
	}
	if len(items) > 0 {
		return SnapshotRefusedUntracked(items)
	}
	return nil
}

type PinnedWorktree struct {
	RelativePath string `json:"relative_path"`
	// sourceDirectory and external are not serialized (serde skip): where the
	// worktree physically is, and whether that is outside the clone.
	sourceDirectory string
	external        bool
	Head            SnapshotHead `json:"head"`
}

type PinnedWorkspaceCut struct {
	Refs      map[string]string `json:"refs"`
	Head      SnapshotHead      `json:"head"`
	Worktrees []PinnedWorktree  `json:"worktrees"`
}

func (c PinnedWorkspaceCut) MarshalJSON() ([]byte, error) {
	type plain PinnedWorkspaceCut
	p := plain(c)
	p.Refs = snapshotNonNilMap(p.Refs)
	p.Worktrees = snapshotNonNil(p.Worktrees)
	return snapshotMarshal(p)
}

// PinWorkspaceCut reads refs and HEADs without fetching, aborting
// operations, creating stashes or changing anything. Branch commit IDs come
// from the one ref enumeration.
func PinWorkspaceCut(runner GitCommandRunner, checkout string, ownership CheckoutOwnership) (PinnedWorkspaceCut, error) {
	scope, err := worktreeScopeFor(runner, checkout, ownership)
	if err != nil {
		return PinnedWorkspaceCut{}, err
	}
	return pinWorkspaceCutScoped(runner, checkout, scope)
}

// The cut records a resolved symbolic HEAD as detached if its ref wasn't
// enumerated. Compare in that representation without substituting the
// enumerated OID for the one observed with the index.
func (cut PinnedWorkspaceCut) observedHead(head SnapshotHead) SnapshotHead {
	if _, listed := cut.Refs[head.Name]; !listed && head.Commit != "" {
		return SnapshotHead{Kind: core.SnapshotHeadDetached, Commit: head.Commit}
	}
	return head
}

func (cut PinnedWorkspaceCut) freezeCheckout(runner GitCommandRunner, directory string, expected SnapshotHead) (*frozenCheckout, error) {
	frozen, err := freezeCheckout(runner, directory)
	if err != nil {
		return nil, err
	}
	if cut.observedHead(frozen.head) != expected {
		frozen.index.remove()
		return nil, errCheckoutMoved
	}
	return frozen, nil
}

func pinWorkspaceCutScoped(runner GitCommandRunner, checkout string, scope worktreeScope) (PinnedWorkspaceCut, error) {
	refs, err := readAllRefs(runner, checkout)
	if err != nil {
		return PinnedWorkspaceCut{}, err
	}
	cut := PinnedWorkspaceCut{Refs: refs}
	read := func(path string) (SnapshotHead, error) {
		head, err := readHead(runner, path)
		if err != nil {
			return SnapshotHead{}, err
		}
		if value, ok := refs[head.Name]; ok {
			head.Commit = value
		}
		return cut.observedHead(head), nil
	}
	head, err := read(checkout)
	if err != nil {
		return PinnedWorkspaceCut{}, err
	}
	trees, err := discoverLinkedWorktreesScoped(runner, checkout, scope)
	if err != nil {
		return PinnedWorkspaceCut{}, err
	}
	worktrees := make([]PinnedWorktree, 0, len(trees))
	for _, tree := range trees {
		treeHead, err := read(tree.directory)
		if err != nil {
			return PinnedWorkspaceCut{}, inNestedCheckout(tree.relative, err)
		}
		worktrees = append(worktrees, PinnedWorktree{
			Head:            treeHead,
			sourceDirectory: tree.directory,
			external:        tree.external,
			RelativePath:    tree.relative,
		})
	}
	cut.Head, cut.Worktrees = head, worktrees
	return cut, nil
}

// inventoryTrees is the inventory followed by its nested worktrees'.
func inventoryTrees(inventory *WorkspaceInventory) []*WorkspaceInventory {
	trees := []*WorkspaceInventory{inventory}
	for index := range inventory.Worktrees {
		trees = append(trees, &inventory.Worktrees[index].Inventory)
	}
	return trees
}

// appendInventoryConsent projects the same paths and operations for the dialog
// and for the last check before capture, including linked worktrees.
func appendInventoryConsent(items *core.SuspendPreflight, inventory *WorkspaceInventory) {
	for _, tree := range inventoryTrees(inventory) {
		items.Untracked = append(items.Untracked, tree.Untracked...)
		items.NestedRepositories = append(items.NestedRepositories, tree.NestedRepositories...)
		for _, stash := range tree.UntrackedStashes {
			items.UntrackedStashes = append(items.UntrackedStashes, core.SuspendUntrackedStash{Checkout: stash.Checkout, Commit: stash.Value.Commit, Message: stash.Value.Message})
		}
		if tree.Operation != nil {
			items.Operations = append(items.Operations, *tree.Operation)
		}
	}
}

func checkUnconditionalBlockers(inventory *WorkspaceInventory) (core.SuspendPreflight, error) {
	if len(inventory.Blockers) > 0 {
		return core.SuspendPreflight{}, inventory.Blockers[0].Kind
	}
	var items core.SuspendPreflight
	appendInventoryConsent(&items, inventory)
	return items, nil
}

func inventoryBlockers(inventory *WorkspaceInventory) ([]InventoryBlocker, error) {
	if inventory.InPlaceOnly {
		return []InventoryBlocker{}, nil
	}
	var reasons []SnapshotRefused
	if !inventory.Raw && inventory.OriginMissing {
		reasons = append(reasons, SnapshotRefusedMissingManagedOrigin(inventory.Checkout))
	}
	if !inventory.Raw && len(inventory.OriginsRemovedByTeardown) > 0 {
		reasons = append(reasons, SnapshotRefusedOriginRemovedByTeardown(slices.Clone(inventory.OriginsRemovedByTeardown)))
	}
	var directories []Scoped[string]
	var worktrees []Scoped[UnrepresentedWorktree]
	for _, tree := range inventoryTrees(inventory) {
		if tree.unreadable != nil {
			issue := tree.unreadable
			key := tree.Checkout
			if issue.Checkout != tree.sourceDirectory {
				relative, ok := checkpointStripPrefix(issue.Checkout, tree.sourceDirectory)
				if !ok {
					return nil, issue
				}
				key.CheckoutPath = gitJoin(key.CheckoutPath, relative)
			}
			reasons = append(reasons, SnapshotRefusedUnreadableCheckout{Checkout: key, Folders: issue.Folders, Problems: issue.Problems})
		}
		if len(tree.TrackedKeepFiles) > 0 {
			if tree.KeepDir == nil {
				return nil, errors.New("tracked keep inventory has no keep directory")
			}
			reasons = append(reasons, SnapshotRefusedTrackedKeepFiles{KeepDir: *tree.KeepDir, Paths: slices.Clone(tree.TrackedKeepFiles)})
		}
		if len(tree.UntrackedSubmoduleRegistration) > 0 {
			reasons = append(reasons, SnapshotRefusedUntrackedSubmoduleRegistration(slices.Clone(tree.UntrackedSubmoduleRegistration)))
		}
		if len(tree.IntentToAdd) > 0 {
			reasons = append(reasons, SnapshotRefusedIntentToAdd(slices.Clone(tree.IntentToAdd)))
		}
		if len(tree.HiddenTrackedEdits) > 0 {
			reasons = append(reasons, SnapshotRefusedHiddenTrackedEdits(slices.Clone(tree.HiddenTrackedEdits)))
		}
		if !tree.Raw {
			directories = append(directories, tree.Presence...)
			worktrees = append(worktrees, tree.UnrepresentedWorktrees...)
		}
		if !tree.Raw {
			for _, path := range tree.DirtySubmodules {
				reasons = append(reasons, SnapshotRefusedDirtySubmodule(path))
			}
		}
	}
	if len(directories) > 0 || len(worktrees) > 0 {
		reasons = append(reasons, SnapshotRefusedUnrepresentedGitState{Directories: directories, Worktrees: worktrees})
	}
	blockers := make([]InventoryBlocker, 0, len(reasons))
	for _, kind := range reasons {
		var paths []Scoped[string]
		switch kind := kind.(type) {
		case SnapshotRefusedTrackedKeepFiles:
			paths = slices.Clone(kind.Paths)
		case SnapshotRefusedIntentToAdd:
			paths = slices.Clone(kind)
		case SnapshotRefusedHiddenTrackedEdits:
			paths = slices.Clone(kind)
		case SnapshotRefusedUntrackedSubmoduleRegistration:
			paths = slices.Clone(kind)
		case SnapshotRefusedOriginRemovedByTeardown:
			for _, origin := range kind {
				paths = append(paths, scoped(origin.Checkout, origin.Value.Route))
			}
		case SnapshotRefusedDirtySubmodule:
			paths = []Scoped[string]{Scoped[string](kind)}
		case SnapshotRefusedUnreadableCheckout:
			for _, folder := range kind.Folders {
				paths = append(paths, scoped(kind.Checkout, folder))
			}
			if len(paths) == 0 {
				paths = []Scoped[string]{scoped(kind.Checkout, "")}
			}
		case SnapshotRefusedMissingManagedOrigin:
			paths = []Scoped[string]{scoped(CheckoutKey(kind), "")}
		case SnapshotRefusedUnrepresentedGitState:
			paths = slices.Clone(kind.Directories)
			for _, item := range kind.Worktrees {
				paths = append(paths, scoped(item.Checkout, item.Value.Path))
			}
		case SnapshotRefusedUntracked, SnapshotRefusedOperationInProgress:
		}
		blockers = append(blockers, InventoryBlocker{Remedy: kind.Error(), Paths: snapshotNonNil(paths), Kind: kind})
	}
	return blockers, nil
}

func checkConsentInputs(raw bool, inputs core.SuspendPreflight, consent CaptureConsent) error {
	if raw {
		return nil
	}
	if !consent.Untracked && inputs.UntrackedDiscardCount() != 0 {
		return SnapshotRefusedUntracked(inputs.UntrackedItems())
	}
	if !consent.Operations && len(inputs.Operations) > 0 {
		return SnapshotRefusedOperationInProgress(inputs.Operations[0])
	}
	return nil
}

type originExclusions struct {
	objects []string
	stale   bool
	notice  *string
}

type originTracking struct {
	objects   []string
	ambiguous bool
}

// TrackingRefFilter tells, from a checkout's fetch refspecs, whether a
// remote-tracking ref shows what a selected set of remotes has.
type TrackingRefFilter struct {
	selected         [][]string
	selectedUnmapped []string
}

// ReadTrackingRefFilter reads the fetch refspecs of the selected remotes
// (ReadFetchRefspecs).
func ReadTrackingRefFilter(runner GitCommandRunner, checkout string, selected []string) (TrackingRefFilter, error) {
	specs, err := ReadFetchRefspecs(runner, checkout)
	if err != nil {
		return TrackingRefFilter{}, err
	}
	var filter TrackingRefFilter
	for _, remote := range selected {
		filter.selected = append(filter.selected, specs[remote])
		if len(specs[remote]) == 0 {
			filter.selectedUnmapped = append(filter.selectedUnmapped, remote)
		}
	}
	return filter, nil
}

// Classify tells whether a selected remote fetches destination, a ref under
// `refs/remotes/`, from one of its branches or tags. It is usable when no
// other mapping can fill it; contested when a selected remote's refspec also
// maps it from elsewhere, such as pull or review refs.
func (f TrackingRefFilter) Classify(destination string) (usable bool, contested bool) {
	if !strings.HasPrefix(destination, "refs/remotes/") {
		return false, false
	}
	eligible := func(source string) bool {
		return strings.HasPrefix(source, "refs/heads/") || strings.HasPrefix(source, "refs/tags/")
	}
	tracked := false
	for _, specs := range f.selected {
		sources := core.FetchRefspecSources(specs, destination)
		if slices.ContainsFunc(sources, eligible) {
			tracked = true
		}
		if slices.ContainsFunc(sources, func(source string) bool { return !eligible(source) }) {
			contested = true
		}
	}
	if !tracked {
		return false, false
	}
	return !contested, contested
}

// Owns tells whether destination, a ref under `refs/remotes/`, is a selected
// remote's: a fetch refspec of a selected remote maps it from a branch, a tag,
// the remote's HEAD or a shorthand name, none maps it from another ref such as
// a pull request's, which a clone does not fetch. A selected remote without a
// fetch refspec owns the refs under `refs/remotes/<name>/` by name.
func (f TrackingRefFilter) Owns(destination string) bool {
	if !strings.HasPrefix(destination, "refs/remotes/") {
		return false
	}
	eligible := func(source string) bool {
		return source == "HEAD" || !strings.HasPrefix(source, "refs/") ||
			strings.HasPrefix(source, "refs/heads/") || strings.HasPrefix(source, "refs/tags/")
	}
	mapped := false
	for _, specs := range f.selected {
		sources := core.FetchRefspecSources(specs, destination)
		if slices.ContainsFunc(sources, func(source string) bool { return !eligible(source) }) {
			return false
		}
		mapped = mapped || len(sources) > 0
	}
	if mapped {
		return true
	}
	named := func(remote string) bool { return strings.HasPrefix(destination, "refs/remotes/"+remote+"/") }
	return slices.ContainsFunc(f.selectedUnmapped, named)
}

func originTrackingObjects(runner GitCommandRunner, checkout string, refs map[string]string) (originTracking, error) {
	// Classify needs no remote without a fetch refspec.
	filter, err := ReadTrackingRefFilter(runner, checkout, []string{"origin"})
	if err != nil {
		return originTracking{}, err
	}
	var tracking originTracking
	for _, name := range slices.Sorted(maps.Keys(refs)) {
		usable, contested := filter.Classify(name)
		if contested {
			tracking.ambiguous = true
		} else if usable {
			tracking.objects = append(tracking.objects, refs[name])
		}
	}
	slices.Sort(tracking.objects)
	tracking.objects = slices.Compact(tracking.objects)
	return tracking, nil
}

// sharedSourceSkip is the ref names that must not be excluded when remote
// shares checkout's common Git directory.
type sharedSourceSkip struct {
	sharesCommonDir bool
	refs            map[string]bool
}

// sharedSourceSkipRefs lists the ref names that must not be excluded when
// remote shares checkout's common Git directory (for example an originless
// legacy linked worktree falling back to source_repository via
// origin_override). Otherwise ls-remote would advertise the session's own
// mutable branch back to capture and drop the session's commits from the
// pack.
func sharedSourceSkipRefs(runner GitCommandRunner, checkout string, remote exclusionRemote, selectedRefs map[string]string) (sharedSourceSkip, error) {
	none := sharedSourceSkip{}
	if remote.url == "" {
		return none, nil
	}
	text, err := remote.resolve(runner, checkout)
	if err != nil {
		return none, err
	}
	localRemote, ok, err := localOriginRoute(checkout, text)
	if err != nil {
		return none, err
	}
	if !ok {
		return none, nil
	}
	// Ask about the repository Git's transport opens for the remote, not
	// one around its path.
	remoteRepository, err := LocalTransportRepository(runner, LocalRegularFile, checkout, localRemote)
	if err != nil || remoteRepository == "" {
		return none, err
	}
	checkoutCommonOut, err := runGit(runner, checkout, []string{"rev-parse", "--git-common-dir"}, nil)
	if err != nil {
		return none, err
	}
	remoteCommonOut, err := runGit(runner, checkout, []string{"--git-dir", remoteRepository, "rev-parse", "--git-common-dir"}, nil)
	if err != nil {
		return none, err
	}
	if checkoutCommonOut.Status != 0 || remoteCommonOut.Status != 0 {
		return none, nil
	}
	checkoutCommon, err := absoluteGitPath(checkout, checkoutCommonOut.Stdout)
	if err != nil {
		return none, err
	}
	remoteCommon, err := absoluteGitPath(checkout, remoteCommonOut.Stdout)
	if err != nil {
		return none, err
	}
	if canonical, err := core.Canonicalize(checkoutCommon); err == nil {
		checkoutCommon = canonical
	}
	if canonical, err := core.Canonicalize(remoteCommon); err == nil {
		remoteCommon = canonical
	}
	if !checkpointPathEqual(checkoutCommon, remoteCommon) {
		return none, nil
	}
	skip := sharedSourceSkip{sharesCommonDir: true, refs: map[string]bool{}}
	for name := range selectedRefs {
		skip.refs[name] = true
	}
	return skip, nil
}

// originExclusionsFor shares origin queries and objects-only downloads
// between capture and dry-run (Rust's origin_exclusions). A live capture
// passes fetchMissing false: it only reads the advertisement and downloads
// nothing, so a result built from stale tracking refs stays stale.
func originExclusionsFor(runner GitCommandRunner, checkout string, remote exclusionRemote, refs map[string]string, skip sharedSourceSkip, fetchMissing bool) (originExclusions, error) {
	fallback, err := originTrackingObjects(runner, checkout, refs)
	if err != nil {
		return originExclusions{}, err
	}
	result, err := remoteObjects(runner, checkout, remote, fallback.objects, skip, fetchMissing)
	if err != nil {
		return originExclusions{}, err
	}
	if result.stale && len(result.objects) == 0 {
		notice := "snapshot carries full history because origin was unreachable and no offline refs were available"
		if fallback.ambiguous {
			notice = "snapshot carries full history because origin was unreachable and its offline refs were ambiguous"
		}
		result.notice = &notice
		if fetchMissing {
			result.stale = false
		}
	}
	return result, nil
}

func remoteObjects(runner GitCommandRunner, checkout string, remote exclusionRemote, fallback []string, skip sharedSourceSkip, fetchMissing bool) (originExclusions, error) {
	advertised, advertisedErr := runner.Run(checkout, remote.command("ls-remote"))
	objects := []string{}
	stale := false
	if advertisedErr == nil && advertised.Status == 0 {
		// Ref names need not be UTF-8, and are only compared here.
		var tips []string
		for _, line := range gitLines(string(advertised.Stdout)) {
			oid, name, ok := strings.Cut(line, "\t")
			if !ok {
				return originExclusions{}, errors.New("malformed origin advertisement")
			}
			if skip.sharesCommonDir && (skip.refs[name] || strings.HasPrefix(name, "refs/heads/mj/")) {
				continue
			}
			if strings.HasPrefix(name, "refs/heads/") || strings.HasPrefix(name, "refs/tags/") {
				tips = append(tips, oid)
			}
		}
		slices.Sort(tips)
		tips = slices.Compact(tips)
		missing, err := missingTips(runner, checkout, tips)
		if err != nil {
			return originExclusions{}, err
		}
		if fetchMissing && len(missing) > 0 {
			fetch := remote.command("fetch", "--no-write-fetch-head", "--no-tags", "--no-prune",
				"--no-prune-tags", "--refmap=", "--no-recurse-submodules", "--stdin")
			fetch.Stdin = []byte(strings.Join(missing, "\n") + "\n")
			output, err := runner.Run(checkout, fetch)
			switch {
			case err != nil:
				slog.Warn("could not download advertised origin tips; packing locally missing history", "error", err.Error())
			case output.Status != 0:
				slog.Warn("could not download advertised origin tips; packing locally missing history", "status", output.Status)
			}
		}
		stillMissing, err := missingTips(runner, checkout, tips)
		if err != nil {
			return originExclusions{}, err
		}
		unavailable := map[string]bool{}
		for _, tip := range stillMissing {
			unavailable[tip] = true
		}
		// A successful advertisement is authoritative even if downloading a
		// missing tip fails. Stale refs may cover force-pushed-away work.
		for _, tip := range tips {
			if !unavailable[tip] {
				objects = append(objects, tip)
			}
		}
	} else {
		// Deliberate policy even after an offline origin URL change: callers
		// warn on stale refs, and restore verifies all missing dependencies.
		objects = append(objects, fallback...)
		stale = true
	}
	slices.Sort(objects)
	objects = slices.Compact(objects)
	return originExclusions{objects: objects, stale: stale}, nil
}

func submoduleSelectionHasDelta(runner GitCommandRunner, checkout string, tips []string) (bool, bool, error) {
	refs, err := readAllRefs(runner, checkout)
	if err != nil {
		return false, false, err
	}
	for _, name := range slices.Sorted(maps.Keys(refs)) {
		if localSnapshotRef(name) {
			tips = append(tips, refs[name])
		}
	}
	stash, err := namedStash(runner, checkout)
	if err != nil {
		return false, false, err
	}
	for _, entry := range stash {
		tips = append(tips, entry.entry.Commit)
	}
	exclusions, err := originExclusionsFor(runner, checkout, exclusionRemote{namedOrigin: true}, refs, sharedSourceSkip{}, true)
	if err != nil {
		return false, false, err
	}
	slices.Sort(tips)
	tips = slices.Compact(tips)
	missing, err := missingTips(runner, checkout, tips)
	if err != nil {
		return false, false, err
	}
	if len(missing) > 0 {
		return true, exclusions.stale, nil
	}
	objects, err := gitBytes(runner, checkout, []string{"rev-list", "--objects", "--no-object-names", "--stdin"}, revisionInput(tips, exclusions.objects), "inspect submodule delta")
	if err != nil {
		return false, false, err
	}
	return len(objects) != 0, exclusions.stale, nil
}

func snapshotExclusions(runner GitCommandRunner, checkout string, remote exclusionRemote, refs map[string]string, selectedRefs map[string]string, source ExclusionSource) (originExclusions, error) {
	switch source.Kind {
	case ExclusionSourceRemote:
		skip, err := sharedSourceSkipRefs(runner, checkout, remote, selectedRefs)
		if err != nil {
			return originExclusions{}, err
		}
		result, err := remoteObjects(runner, checkout, remote, nil, skip, true)
		if err != nil {
			return originExclusions{}, err
		}
		if result.stale && len(result.objects) == 0 {
			notice := "snapshot carries full history because the selected remote was unreachable"
			result.notice = &notice
			result.stale = false
		}
		return result, nil
	case ExclusionSourceCommits:
		objects := []string{}
		for _, commit := range source.Commits {
			object, err := gitText(runner, checkout, []string{"rev-parse", "--verify", "--end-of-options", commit + "^{commit}"})
			if err != nil {
				return originExclusions{}, fmt.Errorf("cutoff exclusion commit %s is unavailable: %w", commit, err)
			}
			objects = append(objects, object)
		}
		slices.Sort(objects)
		return originExclusions{objects: slices.Compact(objects)}, nil
	case ExclusionSourceOrigin:
		skip, err := sharedSourceSkipRefs(runner, checkout, remote, selectedRefs)
		if err != nil {
			return originExclusions{}, err
		}
		return originExclusionsFor(runner, checkout, remote, refs, skip, true)
	}
	panic(fmt.Sprintf("unclassified exclusion source kind %d", source.Kind))
}

func configValues(runner GitCommandRunner, checkout string, key string) ([]string, error) {
	output, err := runGit(runner, checkout, []string{"config", "--null", "--get-all", key}, nil)
	if err != nil {
		return nil, err
	}
	if output.Status == 1 {
		return []string{}, nil
	}
	if output.Status != 0 {
		return nil, gitFailure("read branch tracking", &output)
	}
	values := []string{}
	for _, value := range bytes.Split(bytes.TrimSuffix(output.Stdout, []byte{0}), []byte{0}) {
		text, err := gitDecodeUTF8(value)
		if err != nil {
			return nil, err
		}
		values = append(values, text)
	}
	return values, nil
}

func configuredRemoteURLs(runner GitCommandRunner, checkout string, args []string) (core.RemoteURLs, error) {
	output, err := runGit(runner, checkout, args, nil)
	if err != nil {
		return nil, err
	}
	return core.ParseRemoteURLs((*core.CommandOutput)(&output))
}

func configuredOrigin(runner GitCommandRunner, checkout string) (*string, error) {
	urls, err := configuredRemoteURLs(runner, checkout, core.RemoteURLArgs("origin"))
	return urls.FetchURL(), err
}

// Only submodules use the live named origin. The primary checkout's
// URL and transport settings stay together from inventory through capture.
type exclusionRemote struct {
	namedOrigin     bool
	url             string
	transportConfig []remoteConfigEntry
}

type remoteConfigEntry struct {
	key, value string
	hasValue   bool
}

// Read the URL and settings in one Git invocation so a repoint cannot
// pair one remote's credentials or upload-pack with another remote's URL.
func readExclusionOrigin(runner GitCommandRunner, checkout string) (exclusionRemote, error) {
	output, err := runGit(runner, checkout, []string{"config", "--null", "--get-regexp", `^remote\.origin\.`}, nil)
	if err != nil || output.Status == 1 {
		return exclusionRemote{}, err
	}
	if output.Status != 0 {
		return exclusionRemote{}, gitFailure("read origin configuration", &output)
	}
	var values core.CommandOutput
	var settings []remoteConfigEntry
	for entry := range strings.SplitSeq(string(output.Stdout), "\x00") {
		key, value, hasValue := strings.Cut(entry, "\n")
		key, ok := strings.CutPrefix(key, "remote.origin.")
		if !ok || strings.Contains(key, ".") {
			continue
		}
		switch key {
		case "url":
			values.Stdout = append(values.Stdout, value...)
			values.Stdout = append(values.Stdout, 0)
		case "pushurl", "fetch", "push", "mirror":
			// The private remote only reads objects. It never updates refs.
		default:
			settings = append(settings, remoteConfigEntry{key, value, hasValue})
		}
	}
	urls, err := core.ParseRemoteURLs(&values)
	if err != nil || urls.FetchURL() == nil {
		return exclusionRemote{}, err
	}
	return exclusionRemote{url: *urls.FetchURL(), transportConfig: settings}, nil
}

// captureOrigin keeps the accepted spelling for restore. Only a matching
// configured origin may supply credentials and transport settings for capture.
func captureOrigin(runner GitCommandRunner, checkout string, override *string, preferOverride bool) (*string, exclusionRemote, error) {
	remote, err := readExclusionOrigin(runner, checkout)
	if err != nil {
		return nil, exclusionRemote{}, err
	}
	var accepted *string
	var standalone exclusionRemote
	if override != nil && (preferOverride || remote.url == "") {
		recorded, err := recordedOrigin(checkout, *override)
		if err != nil {
			return nil, exclusionRemote{}, err
		}
		accepted = &recorded
		standalone.url, err = absoluteConfigURL(checkout, *override)
		if err != nil {
			return nil, exclusionRemote{}, err
		}
	}
	if remote.url == "" {
		return accepted, standalone, nil
	}

	configured, destination, resolved, err := resolveConfiguredOrigin(runner, checkout, remote)
	if err != nil {
		// A rewrite collision in a discarded origin cannot block the accepted one.
		if _, refused := core.RefusalOf(err); refused && accepted != nil {
			return accepted, standalone, nil
		}
		return nil, exclusionRemote{}, err
	}
	if accepted == nil {
		return &configured, resolved, nil
	}
	if *accepted == configured || *accepted == destination {
		ok, err := sameResolvedDestination(runner, checkout, *accepted, destination)
		if err != nil {
			return nil, exclusionRemote{}, err
		}
		if ok {
			return accepted, resolved, nil
		}
	}
	return accepted, standalone, nil
}

// Restore gives Git the recorded URL as a fresh input. Removing credentials
// or replacing an alias can change which insteadOf rule applies.
func sameResolvedDestination(runner GitCommandRunner, checkout, rawURL, destination string) (bool, error) {
	got, err := (exclusionRemote{url: rawURL}).resolve(runner, checkout)
	if err != nil {
		return false, err
	}
	redactedGot, err := recordedOrigin(checkout, got)
	if err != nil {
		return false, err
	}
	return redactedGot == destination, nil
}

// A portable alias and its destination can both identify the accepted
// origin. Compare their redacted spellings, but keep the URL Git needs.
func resolveConfiguredOrigin(runner GitCommandRunner, checkout string, remote exclusionRemote) (recorded, redactedDestination string, resolved exclusionRemote, err error) {
	effective, err := remote.resolve(runner, checkout)
	if err != nil {
		return "", "", exclusionRemote{}, err
	}
	destination, err := relocateOrigin(checkout, effective)
	if err != nil {
		return "", "", exclusionRemote{}, err
	}
	redacted, err := redactSnapshotURL(destination)
	if err != nil {
		return "", "", exclusionRemote{}, err
	}
	// Keep portable aliases. Even an absolute path can change spelling
	// when it traverses the checkout through a parent directory.
	if destination == effective {
		config, err := relocateOrigin(checkout, remote.url)
		if err != nil {
			return "", "", exclusionRemote{}, err
		}
		if config == remote.url {
			recorded, err := redactSnapshotURL(remote.url)
			if err != nil {
				return "", "", exclusionRemote{}, err
			}
			if recorded == remote.url {
				return recorded, redacted, remote, nil
			}
			ok, err := sameResolvedDestination(runner, checkout, recorded, redacted)
			if err != nil {
				return "", "", exclusionRemote{}, err
			}
			if ok {
				return recorded, redacted, remote, nil
			}
		}
	}
	// Git applies rewrites again to each relocated input: the pack source
	// during capture and its redacted spelling during restore.
	for _, url := range slices.Compact([]string{destination, redacted}) {
		got, err := (exclusionRemote{url: url}).resolve(runner, checkout)
		if err != nil {
			return "", "", exclusionRemote{}, err
		}
		if got != url {
			return "", "", exclusionRemote{}, core.RefusalUnusablef("Git rewrites the checkpoint origin after relocation. Adjust the matching `url.*.insteadOf` rule or set the remote URL directly, then retry.")
		}
	}
	remote.url = destination
	return redacted, redacted, remote, nil
}

// Give Git the selected URL through a command-local remote. The checkout's
// origin can change after inventory, and a URL on argv can expose credentials.
func (remote exclusionRemote) command(args ...string) *GitCommand {
	if remote.namedOrigin {
		return &GitCommand{Arguments: append(args, "origin")}
	}
	name := "mj-checkpoint-" + rand.Text()
	prefix := "remote." + name + "."
	cmd := &GitCommand{}
	bind := func(key, variable, value string) {
		cmd.Arguments = append(cmd.Arguments, "--config-env="+prefix+key+"="+variable)
		cmd.Env = append(cmd.Env, [2]string{variable, value})
	}
	bind("url", "MJ_CHECKPOINT_ORIGIN", remote.url)
	for i, entry := range remote.transportConfig {
		if entry.hasValue {
			bind(entry.key, "MJ_CHECKPOINT_CFG_"+strconv.Itoa(i), entry.value)
		} else {
			cmd.Arguments = append(cmd.Arguments, "-c", prefix+entry.key)
		}
	}
	cmd.Arguments = append(cmd.Arguments, args...)
	cmd.Arguments = append(cmd.Arguments, name)
	return cmd
}

func (remote exclusionRemote) resolve(runner GitCommandRunner, checkout string) (string, error) {
	output, err := gitSuccess(runner, checkout, remote.command("ls-remote", "--get-url", "--"), "resolve checkpoint origin")
	if err != nil {
		return "", err
	}
	return gitDecodeUTF8(bytes.TrimSuffix(output, []byte("\n")))
}

// LiveCheckoutHasOrigin reports whether the checkout has a configured fetch URL.
func LiveCheckoutHasOrigin(runner GitCommandRunner, checkout string) (bool, error) {
	origin, err := configuredOrigin(runner, checkout)
	return origin != nil, err
}

func branchTracking(runner GitCommandRunner, checkout string, refs map[string]string, cut PinnedWorkspaceCut) (map[string]BranchTracking, error) {
	tracking := map[string]BranchTracking{}
	for _, reference := range slices.Sorted(maps.Keys(refs)) {
		name, ok := strings.CutPrefix(reference, "refs/heads/")
		if !ok {
			continue
		}
		isHead := func(head SnapshotHead) bool { return head.Kind != core.SnapshotHeadDetached && head.Name == reference }
		owner := checkout
		if !isHead(cut.Head) {
			for _, tree := range cut.Worktrees {
				if isHead(tree.Head) {
					owner = tree.sourceDirectory
					break
				}
			}
		}
		remotes, err := configValues(runner, owner, "branch."+name+".remote")
		if err != nil {
			return nil, err
		}
		merge, err := configValues(runner, owner, "branch."+name+".merge")
		if err != nil {
			return nil, err
		}
		if len(remotes) > 0 && remotes[len(remotes)-1] == "origin" {
			remote := remotes[len(remotes)-1]
			tracking[name] = BranchTracking{Remote: &remote, Merge: merge}
		}
	}
	return tracking, nil
}

// selectedRefs chooses once per cut: primary first, then nested checkout
// discovery order.
func selectedRefs(runner GitCommandRunner, checkout string, cut PinnedWorkspaceCut, ownership CheckoutOwnership) (map[string]string, error) {
	legacy := false
	if !ownership.Raw {
		owns, err := ownsGitDirectory(runner, checkout, ownership)
		if err != nil {
			return nil, err
		}
		legacy = !owns
	}
	branches := map[string]bool{}
	for _, head := range append([]SnapshotHead{cut.Head}, worktreeHeads(cut)...) {
		if head.Kind != core.SnapshotHeadDetached {
			branches[head.Name] = true
		}
	}
	selected := map[string]string{}
	for name, oid := range cut.Refs {
		if !localSnapshotRef(name) {
			continue
		}
		keep := branches[name]
		if !keep {
			switch {
			case !ownership.Raw:
				keep = !legacy
			case ownership.Launch != nil:
				launched, ok := ownership.Launch.Refs[name]
				keep = !ok || launched != oid
			default:
				keep = true
			}
		}
		if keep {
			selected[name] = oid
		}
	}
	// A snapshot records the names as JSON text.
	var invalid []string
	for _, name := range slices.Sorted(maps.Keys(selected)) {
		if !utf8.ValidString(name) {
			invalid = append(invalid, core.RustOsStrDebug(name))
		}
	}
	if len(invalid) > 0 {
		return nil, fmt.Errorf("a snapshot cannot record Git refs whose names are not UTF-8; rename or delete %s", strings.Join(invalid, ", "))
	}
	return selected, nil
}

// eachWorktree visits the cut's linked worktrees in order, stopping at the
// first error, which names the worktree it came from.
func (cut PinnedWorkspaceCut) eachWorktree(visit func(index int, tree PinnedWorktree) error) error {
	for index, tree := range cut.Worktrees {
		if err := visit(index, tree); err != nil {
			return inNestedCheckout(tree.RelativePath, err)
		}
	}
	return nil
}

func worktreeHeads(cut PinnedWorkspaceCut) []SnapshotHead {
	heads := make([]SnapshotHead, 0, len(cut.Worktrees))
	for _, tree := range cut.Worktrees {
		heads = append(heads, tree.Head)
	}
	return heads
}

// revisionInput is the standard input that makes `git rev-list --stdin`,
// `git bundle create --stdin` and `git pack-objects --revs` walk from tips
// and stop at exclusions. A tip is a full object name, a full ref name or
// `HEAD`, never a short name: Git reads a line that begins with `-` as an
// option. Each exclusion is written `^<revision>` because Git refuses a
// `--not` line before 2.42.
func revisionInput(tips []string, exclusions []string) []byte {
	var input bytes.Buffer
	for _, tip := range tips {
		input.WriteString(tip + "\n")
	}
	for _, exclusion := range exclusions {
		input.WriteString("^" + exclusion + "\n")
	}
	return input.Bytes()
}

// snapshotTips supplies the roots for both the snapshot pack and its previews.
func snapshotTips(head SnapshotHead, refs map[string]string, stash []SnapshotStashEntry, working *string, worktrees []SnapshotWorktree) []string {
	tips := append(slices.Collect(maps.Values(refs)), head.Commit)
	for _, entry := range stash {
		tips = append(tips, entry.Commit)
	}
	if working != nil {
		tips = append(tips, *working)
	}
	for _, tree := range worktrees {
		tips = append(tips, tree.Head.Commit)
		if tree.WorkingState != nil {
			tips = append(tips, *tree.WorkingState)
		}
	}
	return tips
}

// committedTips includes the saved stash stack but no synthetic working
// state. An operation can hold an autostash outside that stack.
func (cut PinnedWorkspaceCut) committedTips(runner GitCommandRunner, checkout string, ownership CheckoutOwnership, refs map[string]string) ([]string, bool, error) {
	original, err := selectedStash(runner, checkout, ownership)
	if err != nil {
		return nil, false, err
	}
	stash, err := trackedStashes(runner, checkout, original)
	if err != nil {
		return nil, false, err
	}
	var operations savedOperations
	if _, err := operations.detectAndAdd(runner, checkout, CheckoutKey{}); err != nil {
		return nil, false, err
	}
	worktrees := make([]SnapshotWorktree, len(cut.Worktrees))
	if err := cut.eachWorktree(func(i int, tree PinnedWorktree) error {
		worktrees[i].Head = tree.Head
		_, err := operations.detectAndAdd(runner, tree.sourceDirectory, CheckoutKey{CheckoutPath: tree.RelativePath})
		return err
	}); err != nil {
		return nil, false, err
	}
	stash = operations.addTo(stash)
	return savedTips(snapshotTips(cut.Head, refs, stash, nil, worktrees)), len(operations.operations) > 0, nil
}

// PreviewSnapshotHistory reads the displayed HEAD and the commits outside
// origin's branches from one cut. A nil origin means the comparison is
// unavailable. An empty list means no remote tip is present locally, so
// all selected commits count. Like EstimateDelta, it may write stash objects.
func PreviewSnapshotHistory(runner GitCommandRunner, checkout string, ownership CheckoutOwnership, origin []string) (SnapshotHead, uint64, error) {
	cut, err := PinWorkspaceCut(runner, checkout, ownership)
	if err != nil || origin == nil {
		return cut.Head, 0, err
	}
	refs, err := selectedRefs(runner, checkout, cut, ownership)
	if err != nil {
		return SnapshotHead{}, 0, err
	}
	tips, _, err := cut.committedTips(runner, checkout, ownership, refs)
	if err != nil || len(tips) == 0 {
		return cut.Head, 0, err
	}
	revisions := gitRevisions{tips: tips, exclusions: origin}
	count, err := revisions.count(runner, checkout, "count commits outside origin")
	return cut.Head, count, err
}

// savedTips are tips in order, each once, without the one an unborn HEAD lacks.
func savedTips(tips []string) []string {
	tips = slices.Compact(slices.Sorted(slices.Values(tips)))
	return slices.DeleteFunc(tips, func(tip string) bool { return tip == "" })
}

// watchPackGrowth samples a newly created, empty pack. Only the path read
// may outlive Git. Join the observer so it cannot report into the next step.
func watchPackGrowth(ctx context.Context, sample func() (os.FileInfo, error)) func() {
	// A stalled read must not retain the capture's progress callback.
	reads, cancel := context.WithCancel(context.Background())
	stop := context.AfterFunc(ctx, cancel)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer stop()
		ticker := time.NewTicker(core.LiveSyncProgressInterval)
		defer ticker.Stop()
		var size int64
		for {
			select {
			case <-reads.Done():
				return
			case <-ticker.C:
			}
			info, err := core.FileReadOffRuntime(reads, "Git pack growth", sample)
			if reads.Err() != nil {
				return
			}
			if err != nil {
				slog.Warn("Cannot measure Git pack progress", "error", err)
				return
			}
			if info.Size() > size {
				size = info.Size()
				if core.LiveSyncProgress(ctx) != nil {
					return
				}
			}
		}
	}()
	return func() { cancel(); <-done }
}

// writeSnapshotPack packs tips not reachable from exclusions into a new
// temporary file beside base. It returns the pack's path, or "" for an empty
// pack; the caller removes a returned pack it does not keep.
func writeSnapshotPack(runner GitCommandRunner, checkout string, tips []string, exclusions []string, base string) (string, error) {
	tips = savedTips(tips)
	exclusions = slices.Clone(exclusions)
	slices.Sort(exclusions)
	exclusions = slices.Compact(exclusions)
	base, err := core.AbsolutePath(base)
	if err != nil {
		return "", err
	}
	parent, ok := checkpointParent(base)
	if !ok {
		return "", errors.New("pack has no parent")
	}
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return "", err
	}
	name, ok := checkpointFileName(base)
	if !ok {
		return "", errors.New("pack base has no filename")
	}
	// Every in-flight capture owns a distinct temp file in the destination
	// directory, removed if packing fails or produces an empty pack.
	// Streaming via `--stdout` avoids Git creating a temp pack in the
	// repository's object store and renaming it across filesystems (#1635).
	published, err := os.CreateTemp(parent, name+"*.pack")
	if err != nil {
		return "", err
	}
	keep := false
	defer func() {
		published.Close() //nolint:errcheck // closed and checked on the success path
		if !keep {
			core.RemoveLeftover(published.Name(), core.LeftoverScratch)
		}
	}()
	output, err := func() (GitOutput, error) {
		progress := "--quiet"
		if ctx, ok := localGitContext(runner); ok && core.HasLiveSyncProgress(ctx) {
			// Git reports counting and compression on stderr before pack
			// bytes reach stdout. The sampler owns only the pack's path.
			progress = "--progress"
			path := published.Name()
			stop := watchPackGrowth(ctx, func() (os.FileInfo, error) { return os.Stat(path) })
			defer stop()
		}
		// A snapshot has one pack artifact. Ignore configured splitting.
		return runToFile(runner, checkout, &GitCommand{
			Arguments: []string{"-c", "pack.packSizeLimit=0", "pack-objects", "--revs", "--stdout", progress},
			Stdin:     revisionInput(tips, exclusions),
		}, published)
	}()
	if err != nil {
		return "", err
	}
	if output.Status != 0 {
		return "", gitFailure("pack snapshot objects", &output)
	}
	info, err := published.Stat()
	if err != nil {
		return "", err
	}
	if info.Size() < 32 {
		return "", errors.New("Git returned an invalid snapshot pack")
	}
	header := make([]byte, 12)
	if _, err := published.ReadAt(header, 0); err != nil {
		return "", err
	}
	if !bytes.HasPrefix(header, []byte("PACK")) {
		return "", errors.New("Git returned an invalid snapshot pack")
	}
	if bytes.Equal(header[8:12], []byte{0, 0, 0, 0}) {
		return "", nil
	}
	if err := published.Close(); err != nil {
		return "", fmt.Errorf("close snapshot pack: %w", err)
	}
	keep = true
	return published.Name(), nil
}

type DeltaEstimate struct {
	CommittedBytes uint64 `json:"committed_bytes"`
	// WorkingStateBytes is additional working-state pack bytes; unknown
	// during an operation.
	WorkingStateBytes *uint64 `json:"working_state_bytes"`
	// TotalBytes is combined pack bytes; unknown when tracked working state
	// cannot be read.
	TotalBytes      *uint64 `json:"total_bytes"`
	RemoteRefsStale bool    `json:"remote_refs_stale"`
}

// EstimateDelta is a dry run: it changes no ref, index, working file or
// stash list, and may add unreferenced objects that garbage collection
// removes. It never aborts operations.
func EstimateDelta(runner GitCommandRunner, checkout string, ownership CheckoutOwnership, originOverride *string) (DeltaEstimate, error) {
	return estimateDeltaWithSource(runner, checkout, ownership, originOverride, ExclusionSource{})
}

func EstimateRepositoryDelta(runner GitCommandRunner, repository RepositoryInput) (DeltaEstimate, error) {
	return estimateDeltaWithSource(runner, repository.Checkout, repository.Ownership, repository.OriginOverride, repository.Exclusions)
}

func estimateDeltaWithSource(inner GitCommandRunner, checkout string, ownership CheckoutOwnership, originOverride *string, source ExclusionSource) (DeltaEstimate, error) {
	var runner GitCommandRunner = newCaptureGit(inner)
	inventory, err := workspaceInventoryScoped(runner, checkout, ownership, core.DefaultCheckoutKey(), originOverride, source, false)
	if err != nil {
		return DeltaEstimate{}, err
	}
	if inventory.InPlaceOnly {
		return DeltaEstimate{}, nil
	}
	if source.Kind != ExclusionSourceCommits && inventory.ObservedOrigin == nil {
		return DeltaEstimate{}, errors.New("managed snapshot requires an origin remote or source override")
	}
	cut, err := PinWorkspaceCut(runner, checkout, ownership)
	if err != nil {
		return DeltaEstimate{}, err
	}
	if !pinnedWorktreesMatchInventory(&cut, &inventory) {
		return DeltaEstimate{}, errors.New("linked worktrees changed during snapshot; retry preflight")
	}
	refs, err := selectedRefs(runner, checkout, cut, ownership)
	if err != nil {
		return DeltaEstimate{}, err
	}
	exclusions, err := snapshotExclusions(runner, checkout, inventory.originRemote, cut.Refs, refs, source)
	if err != nil {
		return DeltaEstimate{}, err
	}
	committed, operationInProgress, err := cut.committedTips(runner, checkout, ownership, refs)
	if err != nil {
		return DeltaEstimate{}, err
	}
	temp, err := os.MkdirTemp("", ".tmp")
	if err != nil {
		return DeltaEstimate{}, fmt.Errorf("create Git delta estimate directory: %w", err)
	}
	defer core.RemoveAllLeftover(temp, core.LeftoverScratch)
	packBytes := func(tips []string, exclusions []string, name string) (uint64, error) {
		pack, err := writeSnapshotPack(runner, checkout, tips, exclusions, gitJoin(temp, name))
		if err != nil || pack == "" {
			return 0, err
		}
		defer core.RemoveLeftover(pack, core.LeftoverScratch)
		info, err := os.Stat(pack)
		if err != nil {
			return 0, err
		}
		return uint64(info.Size()), nil
	}
	committedBytes, err := packBytes(committed, exclusions.objects, "committed")
	if err != nil {
		return DeltaEstimate{}, err
	}
	stale := exclusions.stale || inventory.RemoteRefsStale
	for _, nested := range inventory.Worktrees {
		stale = stale || nested.Inventory.RemoteRefsStale
	}
	if operationInProgress {
		return DeltaEstimate{CommittedBytes: committedBytes, RemoteRefsStale: stale}, nil
	}
	var working []string
	estimate := func(directory string, head SnapshotHead) error {
		frozen, err := cut.freezeCheckout(runner, directory, head)
		if err != nil {
			return err
		}
		defer frozen.index.remove()
		state, _, err := frozen.workingState()
		if err == nil && state != nil {
			working = append(working, *state)
		}
		return err
	}
	if err := estimate(checkout, cut.Head); err != nil {
		return DeltaEstimate{}, err
	}
	if err := cut.eachWorktree(func(_ int, tree PinnedWorktree) error {
		return estimate(tree.sourceDirectory, tree.Head)
	}); err != nil {
		return DeltaEstimate{}, err
	}
	workingExclusions := append(slices.Clone(exclusions.objects), committed...)
	var workingStateBytes uint64
	if len(working) > 0 {
		workingStateBytes, err = packBytes(working, workingExclusions, "working")
		if err != nil {
			return DeltaEstimate{}, err
		}
	}
	combined := append(slices.Clone(committed), working...)
	totalBytes, err := packBytes(combined, exclusions.objects, "combined")
	if err != nil {
		return DeltaEstimate{}, err
	}
	return DeltaEstimate{
		CommittedBytes:    committedBytes,
		WorkingStateBytes: &workingStateBytes,
		TotalBytes:        &totalBytes,
		RemoteRefsStale:   stale,
	}, nil
}

// ExclusionSourceKind is the variant of ExclusionSource; the zero value is
// Origin, Rust's default.
type ExclusionSourceKind int

const (
	ExclusionSourceOrigin ExclusionSourceKind = iota
	// ExclusionSourceRemote excludes objects reachable from an explicit
	// remote URL even when `remote.origin.url` points elsewhere.
	ExclusionSourceRemote
	ExclusionSourceCommits
)

// ExclusionSource is what a capture's pack is relative to.
type ExclusionSource struct {
	Kind    ExclusionSourceKind
	Remote  string
	Commits []string
}

func (s ExclusionSource) MarshalJSON() ([]byte, error) {
	switch s.Kind {
	case ExclusionSourceRemote:
		return snapshotMarshal(map[string]string{"Remote": s.Remote})
	case ExclusionSourceCommits:
		return snapshotMarshal(map[string][]string{"Commits": snapshotNonNil(s.Commits)})
	case ExclusionSourceOrigin:
		return []byte(`"Origin"`), nil
	}
	panic(fmt.Sprintf("unclassified exclusion source kind %d", s.Kind))
}

func (s *ExclusionSource) UnmarshalJSON(data []byte) error {
	tag, body, err := snapshotExternalTag(data)
	if err != nil {
		return err
	}
	switch tag {
	case "Origin":
		*s = ExclusionSource{}
	case "Remote":
		var remote string
		if err := json.Unmarshal(body, &remote); err != nil {
			return err
		}
		*s = ExclusionSource{Kind: ExclusionSourceRemote, Remote: remote}
	case "Commits":
		var commits []string
		if err := json.Unmarshal(body, &commits); err != nil {
			return err
		}
		*s = ExclusionSource{Kind: ExclusionSourceCommits, Commits: snapshotNonNil(commits)}
	default:
		return fmt.Errorf("unknown variant `%s`, expected one of `Origin`, `Remote`, `Commits`", tag)
	}
	return nil
}

type RepositoryInput struct {
	ID             string            `json:"id"`
	Checkout       string            `json:"checkout"`
	Ownership      CheckoutOwnership `json:"ownership"`
	OriginOverride *string           `json:"origin_override"`
	PackPath       string            `json:"pack_path"`
	Exclusions     ExclusionSource   `json:"exclusions" serde:"default"`
	KeepDir        *string           `json:"keep_dir"`
}

func (r *RepositoryInput) UnmarshalJSON(data []byte) error {
	type plain RepositoryInput
	return checkpointStrictDecode(data, (*plain)(r), false)
}

type SessionCaptureConsent struct {
	// The worker protocol carries the session consent for each repository.
	Repositories map[string]CaptureConsent `json:"repositories"`
}

func (c SessionCaptureConsent) MarshalJSON() ([]byte, error) {
	type plain SessionCaptureConsent
	return snapshotMarshal(plain{snapshotNonNilMap(c.Repositories)})
}

func (c *SessionCaptureConsent) UnmarshalJSON(data []byte) error {
	type plain SessionCaptureConsent
	return checkpointStrictDecode(data, (*plain)(c), false)
}

type SessionSnapshot struct {
	Repositories map[string]WorkspaceSnapshot `json:"repositories"`
}

func (s SessionSnapshot) MarshalJSON() ([]byte, error) {
	type plain SessionSnapshot
	return snapshotMarshal(plain{snapshotNonNilMap(s.Repositories)})
}

func (s *SessionSnapshot) UnmarshalJSON(data []byte) error {
	type plain SessionSnapshot
	return checkpointStrictDecode(data, (*plain)(s), false)
}

func repositoryKey(id string) CheckoutKey {
	return CheckoutKey{RepositoryID: id, CheckoutPath: ""}
}

func inPlaceOnlyMode(runner GitCommandRunner, checkout string, ownership CheckoutOwnership, originOverride *string) (bool, error) {
	if !ownership.Raw || originOverride != nil {
		return false, nil
	}
	hasOrigin, err := LiveCheckoutHasOrigin(runner, checkout)
	return !hasOrigin, err
}

func inPlaceOnlyInventory(runner GitCommandRunner, checkout string, key CheckoutKey) (WorkspaceInventory, error) {
	operation, err := operation(runner, checkout, key)
	if err != nil {
		return WorkspaceInventory{}, err
	}
	hidden, err := HiddenTrackedPaths(runner, checkout)
	if err != nil {
		return WorkspaceInventory{}, err
	}
	return WorkspaceInventory{
		Notices:            []string{rawNotice},
		sourceDirectory:    checkout,
		Checkout:           key,
		InPlaceOnly:        true,
		OriginMissing:      true,
		ObservedOrigin:     nil,
		Operation:          operation,
		Raw:                true,
		HiddenTrackedEdits: scopePaths(key, hidden),
	}, nil
}

// captureMode is a repository's capture plan: in place only (nil
// inventory), or a transfer of its inventory.
type captureMode struct {
	moveKeep  *core.MoveKeep
	inventory *WorkspaceInventory
}

// CaptureSessionSnapshot checks all repositories before capturing any.
func CaptureSessionSnapshot(inner GitCommandRunner, repositories []RepositoryInput, consent SessionCaptureConsent) (SessionSnapshot, error) {
	var runner GitCommandRunner = newCaptureGit(inner)
	none := CaptureConsent{}
	consentFor := func(id string) CaptureConsent {
		if found, ok := consent.Repositories[id]; ok {
			return found
		}
		return none
	}
	if err := rejectDuplicateRepositoryIDs(repositories); err != nil {
		return SessionSnapshot{}, err
	}
	inventories := map[string]*captureMode{}
	if err := eachRepository(repositories, func(repository RepositoryInput) error {
		inPlace := false
		if repository.Exclusions.Kind == ExclusionSourceOrigin {
			mode, err := inPlaceOnlyMode(runner, repository.Checkout, repository.Ownership, repository.OriginOverride)
			if err != nil {
				return err
			}
			inPlace = mode
		}
		keep, err := consentFor(repository.ID).MoveKeep.OnSource()
		if err != nil {
			return err
		}
		mode := &captureMode{moveKeep: keep}
		if !inPlace {
			inventory, err := repositoryInventory(runner, repository, false)
			if err != nil {
				return err
			}
			mode.inventory = &inventory
		}
		inventories[repository.ID] = mode
		return nil
	}); err != nil {
		return SessionSnapshot{}, err
	}
	deletionRoots, err := sessionTeardownRoots(runner, repositories)
	if err != nil {
		return SessionSnapshot{}, err
	}
	if err := eachRepository(repositories, func(repository RepositoryInput) error {
		mode, ok := inventories[repository.ID]
		if !ok {
			return errors.New("missing capture inventory")
		}
		if mode.inventory == nil {
			return nil
		}
		return finishSessionInventory(runner, repository, mode.inventory, deletionRoots)
	}); err != nil {
		return SessionSnapshot{}, err
	}
	type pendingCheck struct {
		repository RepositoryInput
		raw        bool
		inputs     core.SuspendPreflight
	}
	var pending []pendingCheck
	if err := eachRepository(repositories, func(repository RepositoryInput) error {
		if inventory := inventories[repository.ID].inventory; inventory != nil {
			inputs, err := checkUnconditionalBlockers(inventory)
			if err != nil {
				return err
			}
			pending = append(pending, pendingCheck{repository, inventory.Raw, inputs})
		}
		return nil
	}); err != nil {
		return SessionSnapshot{}, err
	}
	for _, check := range pending {
		repoConsent := consentFor(check.repository.ID)
		if err := checkConsentInputs(check.raw, check.inputs, repoConsent); err != nil {
			return SessionSnapshot{}, sessionError(check.repository.ID, err)
		}
		if !check.raw && check.repository.KeepDir != nil {
			if err := CheckKeepDirConsent(repositoryKey(check.repository.ID), *check.repository.KeepDir, repoConsent.Untracked, inventories[check.repository.ID].moveKeep); err != nil {
				return SessionSnapshot{}, sessionError(check.repository.ID, err)
			}
		}
	}
	snapshots := map[string]WorkspaceSnapshot{}
	var pendingPacks []string
	succeeded := false
	defer func() {
		if !succeeded {
			for _, pack := range pendingPacks {
				core.RemoveLeftover(pack, core.LeftoverScratch)
			}
		}
	}()
	if err := eachRepository(repositories, func(repository RepositoryInput) error {
		mode, ok := inventories[repository.ID]
		if !ok {
			return errors.New("missing prepared inventory")
		}
		delete(inventories, repository.ID)
		var snapshot WorkspaceSnapshot
		var err error
		if mode.inventory == nil {
			snapshot, err = captureInPlaceMetadata(runner, repository)
		} else {
			snapshot, err = capturePreparedWorkspace(runner, repository, consentFor(repository.ID), mode.moveKeep, repositoryKey(repository.ID), &pendingPacks, *mode.inventory)
		}
		if err != nil {
			return err
		}
		snapshots[repository.ID] = snapshot
		return nil
	}); err != nil {
		return SessionSnapshot{}, err
	}
	succeeded = true
	return SessionSnapshot{Repositories: snapshots}, nil
}

// rejectDuplicateRepositoryIDs refuses a session that names one repository
// ID twice, since every per-repository fact is keyed by it.
func rejectDuplicateRepositoryIDs(repositories []RepositoryInput) error {
	seen := make(map[string]bool, len(repositories))
	for _, repository := range repositories {
		if seen[repository.ID] {
			return fmt.Errorf("duplicate snapshot repository ID %s", repository.ID)
		}
		seen[repository.ID] = true
	}
	return nil
}

// CaptureWorkspaceSnapshot captures a one-repository session, retaining
// direct typed workspace refusals. Writers in managed clones must be stopped
// by the caller. Raw capture uses one ref enumeration and never rewrites
// refs, index, working files or stashes. Raw callers load their session's
// launch record with ReadLaunchRecord.
func CaptureWorkspaceSnapshot(runner GitCommandRunner, checkout string, ownership CheckoutOwnership, packPath string, consent CaptureConsent, originOverride *string) (WorkspaceSnapshot, error) {
	id := "workspace"
	repository := RepositoryInput{
		ID:             id,
		Checkout:       checkout,
		Ownership:      ownership,
		OriginOverride: originOverride,
		PackPath:       packPath,
	}
	session, err := CaptureSessionSnapshot(runner, []RepositoryInput{repository}, SessionCaptureConsent{
		Repositories: map[string]CaptureConsent{id: consent},
	})
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	snapshot, ok := session.Repositories[id]
	if !ok {
		return WorkspaceSnapshot{}, errors.New("single-repository snapshot was not captured")
	}
	return snapshot, nil
}

// CaptureLiveWorkspaceSnapshot captures a live checkout without changing its
// refs, index, or working files. Untracked files are never included. The
// tracked files of a checkout with a Git operation in progress are saved as
// they are, without the operation. Only .gitmodules retains conflict stages.
//
// A session's launch record, when sessionID names one and it exists, keeps
// the refs the checkout started with out of the snapshot, as for any raw
// capture.
func CaptureLiveWorkspaceSnapshot(inner GitCommandRunner, checkout string, packPath string, originOverride *string, sessionID *string) (WorkspaceSnapshot, error) {
	return CaptureLiveWorkspaceSnapshotWithCutoff(inner, checkout, packPath, originOverride, sessionID, nil, false, false)
}

// CaptureLiveWorkspaceSnapshotWithCutoff captures a live checkout with the
// same history boundary suspend uses: with a cutoff (the commits whose
// history is excluded) the snapshot has no origin, whatever the agent
// configured, and no branch tracking. acceptedOrigin prefers originOverride,
// the origin the person accepted, over the configured one; managed captures
// the checkout as a Mjolnir-owned clone, with its external linked worktrees
// and submodules.
func CaptureLiveWorkspaceSnapshotWithCutoff(inner GitCommandRunner, checkout string, packPath string, originOverride *string, sessionID *string, cutoff *[]string, acceptedOrigin bool, managed bool) (snapshot WorkspaceSnapshot, err error) {
	var runner GitCommandRunner = newCaptureGit(inner)
	var launch *LaunchRecord
	if sessionID != nil {
		if launch, err = ReadLaunchRecord(runner, checkout, *sessionID); err != nil {
			return WorkspaceSnapshot{}, err
		}
	}
	ownership := CheckoutOwnershipRaw(launch)
	historyCutoff := cutoff != nil
	var originURL *string
	var remote exclusionRemote
	if !historyCutoff {
		originURL, remote, err = captureOrigin(runner, checkout, originOverride, acceptedOrigin)
		if err != nil {
			return WorkspaceSnapshot{}, err
		}
		if originURL == nil {
			return WorkspaceSnapshot{}, errors.New("live capture requires an origin")
		}
	}
	scopeOwnership := ownership
	if managed {
		scopeOwnership = CheckoutOwnershipManaged()
	}
	scope, err := worktreeScopeFor(runner, checkout, scopeOwnership)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	cut, err := pinWorkspaceCutScoped(runner, checkout, scope)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	refs, err := selectedRefs(runner, checkout, cut, ownership)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	originalStash, err := selectedStash(runner, checkout, ownership)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	stash, err := trackedStashes(runner, checkout, originalStash)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	acceptedOverride := acceptedOrigin && originOverride != nil
	var exclusions originExclusions
	if historyCutoff {
		exclusions, err = snapshotExclusions(runner, checkout, remote, cut.Refs, refs,
			ExclusionSource{Kind: ExclusionSourceCommits, Commits: *cutoff})
		if err != nil {
			return WorkspaceSnapshot{}, err
		}
	} else {
		skip, err := sharedSourceSkipRefs(runner, checkout, remote, refs)
		if err != nil {
			return WorkspaceSnapshot{}, err
		}
		if acceptedOverride {
			// Tracking refs can belong to a repointed origin. An unreachable
			// accepted URL needs a self-contained pack, not those stale refs.
			exclusions, err = remoteObjects(runner, checkout, remote, nil, skip, false)
		} else {
			exclusions, err = originExclusionsFor(runner, checkout, remote, cut.Refs, skip, false)
		}
		if err != nil {
			return WorkspaceSnapshot{}, err
		}
	}
	notices := []string{}
	if exclusions.notice != nil {
		notices = append(notices, *exclusions.notice)
	}
	if exclusions.stale {
		if acceptedOverride {
			notices = append(notices, "Accepted origin was unreachable; the snapshot carries full history.")
		} else {
			notices = append(notices, "Origin was unreachable; exclusions use stale origin tracking refs.")
		}
	}
	for _, tree := range cut.Worktrees {
		if tree.external {
			notices = append(notices, fmt.Sprintf("External linked worktree %s -> %s; restored inside the clone; external files on bare hosts are not deleted", tree.sourceDirectory, tree.RelativePath))
		}
	}
	root, err := core.Canonicalize(checkout)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	worktreePaths, err := registeredWorktreePathsForNotices(runner, checkout, scope)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	for _, path := range worktreePaths {
		resolved, err := core.Canonicalize(path)
		// Only a path that could not be resolved is placed by its spelling.
		spelled := err != nil
		if lookup, ok := refusedLookup(err); ok {
			resolved, spelled = lookup.Path, false
		} else if err != nil {
			resolved = path
		}
		if !(spelled && checkpointPathStartsWith(path, checkout)) && !checkpointPathStartsWith(resolved, root) &&
			!slices.ContainsFunc(cut.Worktrees, func(tree PinnedWorktree) bool {
				return checkpointPathEqual(tree.sourceDirectory, resolved)
			}) {
			notices = append(notices, fmt.Sprintf("Commits reachable only from external linked worktree %s were omitted.", path))
		}
	}
	unstable := false
	var operations savedOperations
	capture := func(directory, relative string, head SnapshotHead) (SnapshotWorktree, []string, error) {
		key := CheckoutKey{CheckoutPath: relative}
		op, err := operations.detectAndAdd(runner, directory, key)
		if err != nil {
			return SnapshotWorktree{}, nil, err
		}
		// Only managed restores without a history cutoff fetch submodules.
		inspectModules := managed && !historyCutoff
		tree, conflicts, err := cut.captureSnapshotTree(runner, directory, relative, head, op, inspectModules, key)
		if errors.Is(err, errCheckoutMoved) {
			unstable = true
			// Working state is skipped, but restore still needs the live gitlinks.
			tree = SnapshotWorktree{Head: head, RelativePath: relative}
			err = captureTreeSubmodules(runner, directory, &tree, inspectModules, key)
			return tree, nil, err
		}
		return tree, conflicts, err
	}
	primary, conflicts, err := capture(checkout, "", cut.Head)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	for _, module := range primary.IndexGitlinks {
		notices = append(notices, fmt.Sprintf("Submodule %s commits, including unpushed commits, were omitted.", module.Path))
	}
	working := primary.WorkingState
	worktrees := []SnapshotWorktree{}
	if err := cut.eachWorktree(func(_ int, tree PinnedWorktree) error {
		saved, treeConflicts, err := capture(tree.sourceDirectory, tree.RelativePath, tree.Head)
		if err != nil {
			return err
		}
		for _, path := range treeConflicts {
			conflicts = append(conflicts, gitJoin(tree.RelativePath, path))
		}
		worktrees = append(worktrees, saved)
		return nil
	}); err != nil {
		return WorkspaceSnapshot{}, err
	}
	skipped, err := liveCutMoved(runner, checkout, cut)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	skipped = skipped || unstable
	if skipped {
		working = nil
		conflicts = nil
		for index := range worktrees {
			worktrees[index].WorkingState = nil
			worktrees[index].WorkingStateSkipped = true
			worktrees[index].HasUncommittedState = true
		}
		notices = append(notices, "HEAD or refs changed during capture; tracked working state was omitted.")
	}
	if len(conflicts) > 0 {
		notices = append(notices, conflictNotice(conflicts))
	}
	stash = operations.addTo(stash)
	notices = append(notices, operations.notices(skipped)...)
	tips := snapshotTips(cut.Head, refs, stash, working, worktrees)
	prerequisites, err := packPrerequisites(runner, checkout, tips, exclusions.objects)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	owned, err := writeSnapshotPack(runner, checkout, tips, prerequisites, packPath)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	var pack *string
	if owned != "" {
		pack = &owned
		// Rust's OwnedPackFile removes the pack on drop unless the capture
		// completes.
		defer func() {
			if err != nil {
				core.RemoveLeftover(owned, core.LeftoverScratch)
			}
		}()
	}
	objectFormat, err := gitText(runner, checkout, []string{"rev-parse", "--show-object-format"})
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	tracking := map[string]BranchTracking{}
	if !historyCutoff {
		if tracking, err = branchTracking(runner, checkout, refs, cut); err != nil {
			return WorkspaceSnapshot{}, err
		}
	}
	return WorkspaceSnapshot{
		Metadata: WorkspaceSnapshotMetadata{
			ObjectFormat:          objectFormat,
			OriginURL:             originURL,
			Notices:               notices,
			Head:                  cut.Head,
			Refs:                  refs,
			BranchTracking:        tracking,
			Stash:                 stash,
			HasUncommittedState:   primary.HasUncommittedState || skipped,
			WorkingState:          working,
			WorkingStateSkipped:   skipped,
			Worktrees:             worktrees,
			InitializedSubmodules: primary.InitializedSubmodules,
			IndexGitlinks:         primary.IndexGitlinks,
			RemoteRefsStale:       exclusions.stale,
			Prerequisites:         prerequisites,
			HistoryCutoff:         historyCutoff,
		},
		Pack: pack,
	}, nil
}

// CheckoutLocation locates the Git checkout and the working directory within
// it: the checkout's top level, and the directory's path below it, nil at the
// top level.
func CheckoutLocation(runner GitCommandRunner, directory string) (string, *string, error) {
	location, err := locateCheckout(runner, directory)
	if err != nil {
		return "", nil, err
	}
	return location.topLevel, location.subdirectory, nil
}

// liveCutMoved reports whether refs or any HEAD changed since the cut was
// pinned. Like Rust's `||` chain it stops at the first difference.
func liveCutMoved(runner GitCommandRunner, checkout string, cut PinnedWorkspaceCut) (bool, error) {
	refs, err := readAllRefs(runner, checkout)
	if err != nil {
		return false, err
	}
	if !maps.Equal(refs, cut.Refs) {
		return true, nil
	}
	head, err := readHead(runner, checkout)
	if err != nil {
		return false, err
	}
	if cut.observedHead(head) != cut.Head {
		return true, nil
	}
	moved := false
	err = cut.eachWorktree(func(_ int, tree PinnedWorktree) error {
		head, err := readHead(runner, tree.sourceDirectory)
		moved = moved || cut.observedHead(head) != tree.Head
		return err
	})
	return moved, err
}

func ownsGitDirectory(runner GitCommandRunner, checkout string, ownership CheckoutOwnership) (bool, error) {
	if ownership.Raw {
		return false, nil
	}
	common, err := gitCommonDirectory(runner, checkout)
	if err != nil {
		return false, err
	}
	commonCanonical, err := core.Canonicalize(common)
	if err != nil {
		return false, err
	}
	checkoutCanonical, err := core.Canonicalize(checkout)
	if err != nil {
		return false, err
	}
	return checkpointPathStartsWith(commonCanonical, checkoutCanonical), nil
}

// pinnedWorktreesMatchInventory is whether the pinned cut and the inventory
// name the same linked worktrees, each at the same physical directory.
func pinnedWorktreesMatchInventory(cut *PinnedWorkspaceCut, inventory *WorkspaceInventory) bool {
	return len(cut.Worktrees) == len(inventory.Worktrees) &&
		!slices.ContainsFunc(cut.Worktrees, func(pinned PinnedWorktree) bool {
			return !slices.ContainsFunc(inventory.Worktrees, func(nested NestedInventory) bool {
				return checkpointPathEqual(nested.Path, pinned.RelativePath) &&
					checkpointPathEqual(nested.Inventory.sourceDirectory, pinned.sourceDirectory)
			})
		})
}

// worktreeScopeFor is `worktree_scope`: external worktrees belong to the
// capture only when the checkout owns its Git directory.
func worktreeScopeFor(runner GitCommandRunner, checkout string, ownership CheckoutOwnership) (worktreeScope, error) {
	owns, err := ownsGitDirectory(runner, checkout, ownership)
	if err != nil {
		return 0, err
	}
	if owns {
		return worktreeScopeIncludeExternalRoot, nil
	}
	return worktreeScopeInCloneOnly, nil
}

func captureInPlaceMetadata(runner GitCommandRunner, repository RepositoryInput) (WorkspaceSnapshot, error) {
	checkout := repository.Checkout
	inventory, err := inPlaceOnlyInventory(runner, checkout, repositoryKey(repository.ID))
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	skipped := inventory.Operation != nil
	notices := inventory.Notices
	dirty, statusErr := statusDirty(runner, checkout, []string{"status", "--porcelain", "--untracked-files=no", "--ignore-submodules=none"}, false, "inspect tracked state")
	dirty = dirty || statusErr != nil
	if statusErr != nil {
		slog.Warn("could not inspect raw in-place tracked state; checkout is kept", "checkout", checkout, "error", statusErr)
		notices = append(notices, "tracked state could not be inspected; the raw checkout is kept: "+statusErr.Error())
	}
	hidden := inventory.HiddenTrackedEdits
	objectFormat, err := gitText(runner, checkout, []string{"rev-parse", "--show-object-format"})
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	head, err := readHead(runner, checkout)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	return WorkspaceSnapshot{
		Metadata: WorkspaceSnapshotMetadata{
			ObjectFormat:          objectFormat,
			Notices:               notices,
			Head:                  head,
			Refs:                  map[string]string{},
			BranchTracking:        map[string]BranchTracking{},
			Stash:                 []SnapshotStashEntry{},
			WorkingStateSkipped:   skipped,
			HasUncommittedState:   skipped || dirty || len(hidden) > 0,
			Worktrees:             []SnapshotWorktree{},
			InitializedSubmodules: []SnapshotSubmodule{},
			IndexGitlinks:         []SnapshotGitlink{},
			Prerequisites:         []string{},
		},
	}, nil
}

// DroppedUntrackedNoticePrefix starts the notice recorded with the final
// inventory of an origin-delta capture.
const DroppedUntrackedNoticePrefix = "Dropped untracked items: "

func capturePreparedWorkspace(runner GitCommandRunner, repository RepositoryInput, consent CaptureConsent, moveKeep *core.MoveKeep, key CheckoutKey, pendingPacks *[]string, inventory WorkspaceInventory) (WorkspaceSnapshot, error) {
	checkout := repository.Checkout
	ownership := repository.Ownership
	historyCutoff := repository.Exclusions.Kind == ExclusionSourceCommits
	originURL := inventory.ObservedOrigin
	if !historyCutoff && originURL == nil {
		return captureInPlaceMetadata(runner, repository)
	}
	cut, err := PinWorkspaceCut(runner, checkout, ownership)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	if !pinnedWorktreesMatchInventory(&cut, &inventory) {
		return WorkspaceSnapshot{}, errors.New("linked worktrees changed during snapshot; retry preflight")
	}
	refs, err := selectedRefs(runner, checkout, cut, ownership)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	exclusions, err := snapshotExclusions(runner, checkout, inventory.originRemote, cut.Refs, refs, repository.Exclusions)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	notices := slices.Clone(inventory.Notices)
	if !inventory.Raw && bool(consent.Untracked) {
		inputs, err := checkUnconditionalBlockers(&inventory)
		if err != nil {
			return WorkspaceSnapshot{}, err
		}
		dropped := inputs.UntrackedItems()
		if repository.KeepDir != nil {
			keep := NewKeepInventory(moveKeep)
			keep.Scan(key, *repository.KeepDir, false)
			if len(keep.Dirs) > 0 {
				dropped = append(dropped, core.UntrackedItem{Kind: core.UntrackedItemKeepDir, Checkout: key})
			}
		}
		if len(dropped) > 0 {
			// Keep the durable summary bounded. Capture can see an
			// arbitrarily large working tree, and the manifest has its own
			// size limit.
			notices = append(notices, DroppedUntrackedNoticePrefix+core.FormatDroppedUntracked(dropped))
		}
	}
	if exclusions.notice != nil {
		notices = append(notices, *exclusions.notice)
	}
	originalStash, err := selectedStash(runner, checkout, ownership)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	if !inventory.Raw {
		if err := checkStashConsent(runner, checkout, originalStash, consent.Untracked, key); err != nil {
			return WorkspaceSnapshot{}, err
		}
	}
	stash, err := trackedStashes(runner, checkout, originalStash)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	var operations savedOperations
	capture := func(directory, relative string, head SnapshotHead, own *WorkspaceInventory) (SnapshotWorktree, []string, error) {
		if err := operations.add(runner, directory, own.Operation); err != nil {
			return SnapshotWorktree{}, nil, err
		}
		tree, conflicts, err := cut.captureSnapshotTree(runner, directory, relative, head, own.Operation, true, own.Checkout)
		if err != nil {
			return SnapshotWorktree{}, nil, err
		}
		// The staged gitlink and checked-out commit can differ intentionally.
		// Each must still match its own position at preflight.
		if !slices.Equal(tree.IndexGitlinks, scopedValues(own.IndexGitlinks)) ||
			!slices.Equal(tree.InitializedSubmodules, scopedValues(own.InitializedSubmodules)) {
			return SnapshotWorktree{}, nil, errCheckoutMoved
		}
		tree.HasUncommittedState = tree.HasUncommittedState || len(own.DirtySubmodules) > 0
		if !tree.HasUncommittedState {
			tree.HasUncommittedState, err = submoduleUncommittedState(runner, directory, &tree)
		}
		return tree, conflicts, err
	}
	primary, conflicts, err := capture(checkout, "", cut.Head, &inventory)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	worktrees := []SnapshotWorktree{}
	if err := cut.eachWorktree(func(_ int, tree PinnedWorktree) error {
		index := slices.IndexFunc(inventory.Worktrees, func(nested NestedInventory) bool {
			return checkpointPathEqual(nested.Path, tree.RelativePath)
		})
		if index < 0 {
			return errors.New("missing checkout inventory")
		}
		saved, treeConflicts, err := capture(tree.sourceDirectory, tree.RelativePath, tree.Head, &inventory.Worktrees[index].Inventory)
		if err != nil {
			return err
		}
		for _, path := range treeConflicts {
			conflicts = append(conflicts, gitJoin(tree.RelativePath, path))
		}
		worktrees = append(worktrees, saved)
		return nil
	}); err != nil {
		return WorkspaceSnapshot{}, err
	}
	if len(conflicts) > 0 {
		notices = append(notices, conflictNotice(conflicts))
	}
	stash = operations.addTo(stash)
	notices = append(notices, operations.notices(false)...)
	tips := snapshotTips(cut.Head, refs, stash, primary.WorkingState, worktrees)
	prerequisites, err := packPrerequisites(runner, checkout, tips, exclusions.objects)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	// Pack against the recorded prerequisites, not every exclusion. An
	// exclusion that is not an ancestor of the saved state can share blobs
	// with it; restore never checks for such a tip, so those objects must
	// travel in the pack.
	owned, err := writeSnapshotPack(runner, checkout, tips, prerequisites, repository.PackPath)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	var pack *string
	if owned != "" {
		*pendingPacks = append(*pendingPacks, owned)
		pack = &owned
	}
	objectFormat, err := gitText(runner, checkout, []string{"rev-parse", "--show-object-format"})
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	tracking := map[string]BranchTracking{}
	if !historyCutoff {
		if tracking, err = branchTracking(runner, checkout, refs, cut); err != nil {
			return WorkspaceSnapshot{}, err
		}
	}
	stale := exclusions.stale || inventory.RemoteRefsStale
	for _, nested := range inventory.Worktrees {
		stale = stale || nested.Inventory.RemoteRefsStale
	}
	return WorkspaceSnapshot{
		Metadata: WorkspaceSnapshotMetadata{
			ObjectFormat:          objectFormat,
			OriginURL:             originURL,
			Notices:               notices,
			Head:                  cut.Head,
			Refs:                  maps.Clone(refs),
			BranchTracking:        tracking,
			Stash:                 stash,
			HasUncommittedState:   primary.HasUncommittedState,
			WorkingState:          primary.WorkingState,
			Worktrees:             worktrees,
			InitializedSubmodules: primary.InitializedSubmodules,
			IndexGitlinks:         primary.IndexGitlinks,
			RemoteRefsStale:       stale,
			Prerequisites:         prerequisites,
			HistoryCutoff:         historyCutoff,
		},
		Pack: pack,
	}, nil
}

func scopedValues[T any](entries []Scoped[T]) []T {
	values := make([]T, 0, len(entries))
	for _, entry := range entries {
		values = append(values, entry.Value)
	}
	return values
}

func captureTreeSubmodules(runner GitCommandRunner, directory string, tree *SnapshotWorktree, inspectModules bool, key CheckoutKey) error {
	if !inspectModules {
		tree.InitializedSubmodules = []SnapshotSubmodule{}
		links, err := snapshotIndexGitlinks(runner, directory)
		tree.IndexGitlinks = links
		return err
	}
	modules, err := inspectSnapshotSubmodules(runner, directory, key, nil, false)
	if err != nil {
		return err
	}
	tree.InitializedSubmodules = snapshotNonNil(modules.initialized)
	tree.IndexGitlinks = snapshotNonNil(modules.indexGitlinks)
	return nil
}

// The primary checkout and linked worktrees each have their own index.
// Read gitlinks and tracked edits from the same copy, even during live sync.
func (cut PinnedWorkspaceCut) captureSnapshotTree(runner GitCommandRunner, directory, relative string, head SnapshotHead, operation *GitOperation, inspectModules bool, key CheckoutKey) (SnapshotWorktree, []string, error) {
	frozen, err := cut.freezeCheckout(runner, directory, head)
	if err != nil {
		return SnapshotWorktree{}, nil, err
	}
	defer frozen.index.remove()
	tree := SnapshotWorktree{Head: head, RelativePath: relative}
	if err := captureTreeSubmodules(frozen, directory, &tree, inspectModules, key); err != nil {
		return SnapshotWorktree{}, nil, err
	}
	state, conflicts, err := frozen.workingState()
	if err != nil {
		return SnapshotWorktree{}, nil, err
	}
	tree.WorkingState = state
	tree.HasUncommittedState = state != nil || operation != nil || len(conflicts) > 0
	if !tree.HasUncommittedState {
		tree.HasUncommittedState, err = stagedGitlinkChanges(frozen, directory, frozen.head.Commit)
	}
	return tree, conflicts, err
}

func packPrerequisites(runner GitCommandRunner, checkout string, tips []string, exclusions []string) ([]string, error) {
	tips = savedTips(tips)
	if len(tips) == 0 {
		return []string{}, nil
	}
	omitted := map[string]bool{}
	for _, tip := range tips {
		omitted[tip] = true
	}
	output, err := gitBytes(runner, checkout, []string{"rev-list", "--objects", "--no-object-names", "--boundary", "--stdin"}, revisionInput(tips, exclusions), "record pack prerequisites")
	if err != nil {
		return nil, err
	}
	text, err := gitDecodeUTF8(output)
	if err != nil {
		return nil, err
	}
	ctx, _ := localGitContext(runner)
	boundary := map[string]bool{}
	for _, line := range gitLines(text) {
		if oid, ok := strings.CutPrefix(line, "-"); ok {
			boundary[oid] = true
		} else {
			delete(omitted, line)
		}
		if err := core.LiveSyncProgress(ctx); err != nil {
			return nil, err
		}
	}
	for oid := range omitted {
		boundary[oid] = true
	}
	return slices.Sorted(maps.Keys(boundary)), nil
}

func keepRelative(repository RepositoryInput) (string, bool, error) {
	if repository.KeepDir == nil {
		return "", false, nil
	}
	root, err := core.AbsolutePath(repository.Checkout)
	if err != nil {
		return "", false, err
	}
	keep, err := core.AbsolutePath(gitJoin(root, *repository.KeepDir))
	if err != nil {
		return "", false, err
	}
	relative, ok := checkpointStripPrefix(keep, root)
	if !ok {
		return "", false, errors.New("keep directory is outside its repository")
	}
	normal := relative != ""
	for _, component := range checkpointComponents(relative) {
		if component.kind != checkpointComponentNormal {
			normal = false
		}
	}
	if !normal {
		return "", false, errors.New("keep directory must be a nonempty path inside its repository")
	}
	return relative, true, nil
}

func trackedKeepPaths(runner GitCommandRunner, checkout string, key CheckoutKey, keep string, committed bool) ([]Scoped[string], error) {
	var listed []byte
	var err error
	if committed {
		if head, err := headOID(runner, checkout); err != nil || head == "" {
			return nil, err
		}
		listed, err = gitBytes(runner, checkout, []string{"ls-tree", "-r", "-z", "--name-only", "HEAD^{tree}"}, nil, "inspect committed keep files")
	} else {
		listed, err = gitBytes(runner, checkout, []string{"ls-files", "-z"}, nil, "inspect tracked keep files")
	}
	if err != nil {
		return nil, err
	}
	paths := []Scoped[string]{}
	for _, raw := range snapshotNonEmptyFields(listed, 0) {
		path, err := core.FromGitBytes(raw)
		if err != nil {
			return nil, err
		}
		if checkpointPathStartsWith(gitJoin(key.CheckoutPath, path), keep) {
			paths = append(paths, scoped(key, path))
		}
	}
	slices.SortStableFunc(paths, func(left, right Scoped[string]) int { return checkpointPathCompare(left.Value, right.Value) })
	return slices.CompactFunc(paths, scopedPathEqual), nil
}

func scopedPathEqual(left, right Scoped[string]) bool {
	return left.Checkout == right.Checkout && checkpointPathEqual(left.Value, right.Value)
}

func stripKeepPathsFromUntracked(inventory *WorkspaceInventory, keep string) {
	localKeep, ok := checkpointStripPrefix(keep, inventory.Checkout.CheckoutPath)
	switch {
	case ok && localKeep != "":
	case checkpointPathStartsWith(inventory.Checkout.CheckoutPath, keep):
		localKeep = "."
	default:
		return
	}
	inventory.Untracked = slices.DeleteFunc(inventory.Untracked, func(entry UntrackedPath) bool {
		if localKeep == "." {
			return true
		}
		return checkpointPathStartsWith(entry.Path, localKeep)
	})
}

func sortScopedPaths(paths []Scoped[string]) []Scoped[string] {
	slices.SortStableFunc(paths, func(left, right Scoped[string]) int { return checkpointPathCompare(left.Value, right.Value) })
	return slices.CompactFunc(paths, scopedPathEqual)
}

func repositoryInventory(runner GitCommandRunner, repository RepositoryInput, preferOverride bool) (WorkspaceInventory, error) {
	inventory, err := workspaceInventoryScoped(runner, repository.Checkout, repository.Ownership, repositoryKey(repository.ID), repository.OriginOverride, repository.Exclusions, preferOverride)
	if err != nil {
		return WorkspaceInventory{}, err
	}
	if inventory.InPlaceOnly {
		return inventory, nil
	}
	if !inventory.Raw {
		keep, ok, err := keepRelative(repository)
		if err != nil {
			return WorkspaceInventory{}, err
		}
		if ok {
			inventory.KeepDir = repository.KeepDir
			// Keep contents require one separate consent per checkout.
			stripKeepPathsFromUntracked(&inventory, keep)
			tracked, err := trackedKeepPaths(runner, repository.Checkout, inventory.Checkout, keep, false)
			if err != nil {
				return WorkspaceInventory{}, err
			}
			committed, err := trackedKeepPaths(runner, repository.Checkout, inventory.Checkout, keep, true)
			if err != nil {
				return WorkspaceInventory{}, err
			}
			inventory.TrackedKeepFiles = sortScopedPaths(append(tracked, committed...))
			for index := range inventory.Worktrees {
				nested := &inventory.Worktrees[index]
				directory := nested.Inventory.sourceDirectory
				nested.Inventory.KeepDir = repository.KeepDir
				stripKeepPathsFromUntracked(&nested.Inventory, keep)
				tracked, err := trackedKeepPaths(runner, directory, nested.Inventory.Checkout, keep, false)
				if err != nil {
					return WorkspaceInventory{}, inNestedCheckout(nested.Path, err)
				}
				committed, err := trackedKeepPaths(runner, directory, nested.Inventory.Checkout, keep, true)
				if err != nil {
					return WorkspaceInventory{}, inNestedCheckout(nested.Path, err)
				}
				nested.Inventory.TrackedKeepFiles = sortScopedPaths(append(tracked, committed...))
			}
		}
	}
	blockers, err := inventoryBlockers(&inventory)
	if err != nil {
		return WorkspaceInventory{}, err
	}
	inventory.Blockers = blockers
	return inventory, nil
}

func WorkspaceInventoryOf(inner GitCommandRunner, checkout string, ownership CheckoutOwnership) (WorkspaceInventory, error) {
	return workspaceInventoryScoped(newCaptureGit(inner), checkout, ownership, core.DefaultCheckoutKey(), nil, ExclusionSource{}, false)
}

func SessionInventory(inner GitCommandRunner, repositories []RepositoryInput) (map[string]WorkspaceInventory, error) {
	return SessionInventoryWithAcceptedOrigin(inner, repositories, false)
}

// SessionInventoryWithAcceptedOrigin is SessionInventory; with preferOverride
// each repository's origin override, the origin the person accepted, wins
// over the configured origin.
func SessionInventoryWithAcceptedOrigin(inner GitCommandRunner, repositories []RepositoryInput, preferOverride bool) (map[string]WorkspaceInventory, error) {
	var runner GitCommandRunner = newCaptureGit(inner)
	if err := rejectDuplicateRepositoryIDs(repositories); err != nil {
		return nil, err
	}
	result := map[string]*WorkspaceInventory{}
	if err := eachRepository(repositories, func(repository RepositoryInput) error {
		inventory, err := repositoryInventory(runner, repository, preferOverride)
		if err != nil {
			return err
		}
		if inventory.InPlaceOnly {
			paths, err := untrackedPathsWithSubmodules(runner, repository.Checkout, &inventory.Notices)
			if err != nil {
				return err
			}
			inventory.Untracked = make([]UntrackedPath, 0, len(paths))
			for _, path := range paths {
				inventory.Untracked = append(inventory.Untracked, UntrackedPath{
					Checkout: inventory.Checkout,
					Path:     path,
				})
			}
		}
		if inventory.Raw {
			// These paths are display-only. Escape non-UTF-8 names before
			// sending the inventory over the JSON preflight interface.
			for _, entries := range [][]UntrackedPath{inventory.Untracked, inventory.NestedRepositories} {
				for i := range entries {
					if !utf8.ValidString(entries[i].Path) {
						entries[i].Path = core.RustOsStrDebug(entries[i].Path)
					}
				}
			}
		}
		result[repository.ID] = &inventory
		return nil
	}); err != nil {
		return nil, err
	}
	deletionRoots, err := sessionTeardownRoots(runner, repositories)
	if err != nil {
		return nil, err
	}
	if err := eachRepository(repositories, func(repository RepositoryInput) error {
		inventory, ok := result[repository.ID]
		if !ok {
			return errors.New("missing session inventory")
		}
		return finishSessionInventory(runner, repository, inventory, deletionRoots)
	}); err != nil {
		return nil, err
	}
	inventories := make(map[string]WorkspaceInventory, len(result))
	for id, inventory := range result {
		inventories[id] = *inventory
	}
	return inventories, nil
}

// finishSessionInventory adds to a repository's inventory what only the whole
// session decides: the origins that the session's teardown, under
// deletionRoots, removes, and the blockers.
func finishSessionInventory(runner GitCommandRunner, repository RepositoryInput, inventory *WorkspaceInventory, deletionRoots []string) error {
	if repository.Exclusions.Kind != ExclusionSourceCommits {
		if err := inventoryOriginDependencies(runner, repository.Checkout, inventory, deletionRoots, repository.Exclusions.Kind); err != nil {
			return err
		}
	}
	blockers, err := inventoryBlockers(inventory)
	if err != nil {
		return err
	}
	inventory.Blockers = blockers
	return nil
}

// RequireManagedSnapshotWithoutConsent is a read-only suspend preflight.
// Final capture independently evaluates the same policy against the
// quiesced checkout.
func RequireManagedSnapshotWithoutConsent(runner GitCommandRunner, repository RepositoryInput) error {
	inventories, err := SessionInventory(runner, []RepositoryInput{repository})
	if err != nil {
		return err
	}
	inventory, ok := inventories[repository.ID]
	if !ok {
		return errors.New("snapshot inventory is missing")
	}
	inputs, err := checkUnconditionalBlockers(&inventory)
	if err != nil {
		return err
	}
	return checkConsentInputs(false, inputs, CaptureConsent{})
}

func teardownRoots(runner GitCommandRunner, checkout string) ([]string, error) {
	checkoutRoot, err := core.Canonicalize(checkout)
	if err != nil {
		return nil, err
	}
	gitDir, err := gitDirectory(runner, checkout)
	if err != nil {
		return nil, err
	}
	gitRoot, err := core.Canonicalize(gitDir)
	if err != nil {
		return nil, err
	}
	return []string{checkoutRoot, gitRoot}, nil
}

func sessionTeardownRoots(runner GitCommandRunner, repositories []RepositoryInput) ([]string, error) {
	roots := []string{}
	err := eachRepository(repositories, func(repository RepositoryInput) error {
		if repository.Ownership.Raw {
			return nil
		}
		repositoryRoots, err := teardownRoots(runner, repository.Checkout)
		roots = append(roots, repositoryRoots...)
		return err
	})
	return roots, err
}

func localFileOriginRoute(address string) (string, error) {
	// Git decodes the entire file URL path literally, including dot
	// segments, question marks and backslashes on Unix. Url::parse
	// normalizes those.
	if runtime.GOOS == "windows" {
		address = strings.ReplaceAll(address, `\`, "/")
	}
	_, afterScheme, ok := strings.Cut(address, "://")
	if !ok {
		return "", errors.New("invalid local file origin")
	}
	authority, path, ok := strings.Cut(afterScheme, "/")
	if !ok {
		return "", errors.New("local file origin has no path")
	}
	decoded := snapshotPercentDecode("/" + path)
	if bytes.IndexByte(decoded, 0) >= 0 {
		return "", errors.New("file origin contains an invalid NUL path byte")
	}
	if runtime.GOOS != "windows" {
		return core.FromGitBytes(decoded)
	}
	text, err := gitDecodeUTF8(decoded)
	if err != nil {
		return "", fmt.Errorf("local file origin path is not UTF-8: %w", err)
	}
	drive := func(value string) bool {
		return len(value) >= 2 && (value[0] >= 'a' && value[0] <= 'z' || value[0] >= 'A' && value[0] <= 'Z') && value[1] == ':'
	}
	switch {
	case drive(authority):
		return authority + text, nil
	case strings.HasPrefix(text, "/") && drive(text[1:]):
		return text[1:], nil
	case authority != "" && !strings.EqualFold(authority, "localhost"):
		return "//" + authority + text, nil
	}
	return text, nil
}

func originRouteIsRemoved(route string, roots []string, inspected map[string]bool) (bool, error) {
	route, err := core.AbsolutePath(route)
	if err != nil {
		return false, err
	}
	key := gitComponentKey(route)
	if inspected[key] {
		return false, nil
	}
	inspected[key] = true
	prefix := ""
	for _, component := range checkpointComponents(route) {
		prefix = snapshotPushComponent(prefix, component)
		canonical, err := core.Canonicalize(prefix)
		switch {
		case err == nil:
			if slices.ContainsFunc(roots, func(root string) bool { return checkpointPathStartsWith(canonical, root) }) {
				return true, nil
			}
		case errors.Is(err, fs.ErrNotExist):
		default:
			return false, fmt.Errorf("resolve origin route component: %w", err)
		}
		metadata, err := os.Lstat(prefix)
		switch {
		case err == nil:
			if checkpointIsSymlink(metadata) {
				target, err := os.Readlink(prefix)
				if err != nil {
					return false, err
				}
				parent, ok := checkpointParent(prefix)
				if !ok {
					return false, errors.New("origin symlink has no parent")
				}
				removed, err := originRouteIsRemoved(gitJoin(parent, target), roots, inspected)
				if err != nil {
					return false, err
				}
				if removed {
					return true, nil
				}
			}
		case errors.Is(err, fs.ErrNotExist):
		default:
			return false, fmt.Errorf("inspect origin route component: %w", err)
		}
	}
	return false, nil
}

// localOriginRoute is the filesystem path a local origin URL names, if it
// names one.
func localOriginRoute(repository, text string) (string, bool, error) {
	return localOriginRouteFor(repository, text, nil)
}

// Only inventory can identify the checkout setting that supplied a URL.
// An explicit exclusion remote is independent of the checkout's origin.
func localOriginRouteFor(repository, text string, setting *originCandidate) (string, bool, error) {
	transport, address := transportURL(text)
	if transport != "" {
		for _, part := range strings.Split(transport, "::") {
			if part != "" && part != "file" {
				return "", false, nil
			}
		}
	}
	if scheme, _, ok := strings.Cut(address, "://"); ok && strings.EqualFold(scheme, "file") {
		route, err := localFileOriginRoute(address)
		if err != nil && setting != nil {
			err = core.RefusalPreconditionf("The local Git URL for %s is invalid. Use a `file://` URL with an absolute UTF-8 path and no NUL bytes, then try again.", setting.sourceLabel()).Wrap(err)
		}
		return route, err == nil, err
	}
	if core.HomeRelativeGitURL(address) {
		return address, true, nil
	}
	if snapshotIsAbsolute(address) || core.RelativeGitURL(core.ThisMachineOS(), address) {
		// The route keeps the URL's spelling: Git adds suffixes to the
		// text, so `source/.` must not become `source`.
		anchor := repository
		if !snapshotIsAbsolute(anchor) {
			absolute, err := core.AbsolutePath(anchor)
			if err != nil {
				return "", false, err
			}
			anchor = absolute
		}
		return gitJoin(anchor, address), true, nil
	}
	return "", false, nil
}

// teardownPathDependency is the canonical path absolute names, and whether
// that target is itself removed, when absolute depends on a teardown root.
func (c originCandidate) teardownPathDependency(absolute string, roots []string) (string, bool, bool, error) {
	cursor := absolute
	var missing []string
	var canonical string
	for {
		resolved, err := core.Canonicalize(cursor)
		if err == nil {
			canonical = resolved
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", false, false, fmt.Errorf("resolve local origin dependency: %w", err)
		}
		components := checkpointComponents(cursor)
		if len(components) == 0 {
			return "", false, false, errors.New("local origin has no component")
		}
		missing = append(missing, components[len(components)-1].text)
		parent, ok := checkpointParent(cursor)
		if !ok {
			return "", false, false, errors.New("local origin has no existing ancestor")
		}
		cursor = parent
	}
	for index := len(missing) - 1; index >= 0; index-- {
		switch component := missing[index]; component {
		case "..":
			if parent, ok := checkpointParent(canonical); ok {
				canonical = parent
			}
		case ".":
		default:
			canonical = gitJoin(canonical, component)
		}
	}
	targetIsRemoved := slices.ContainsFunc(roots, func(root string) bool { return checkpointPathStartsWith(canonical, root) })
	if !targetIsRemoved {
		removed, err := originRouteIsRemoved(absolute, roots, map[string]bool{})
		if err != nil {
			return "", false, false, err
		}
		if !removed {
			return "", false, false, nil
		}
	}
	if !snapshotValidUTF8(canonical) {
		cause := fmt.Errorf("origin dependency must be UTF-8: %q", canonical)
		return "", false, false, core.RefusalPreconditionf("A local Git source used by %s depends on a path that is not valid UTF-8. Use a UTF-8 path to an independent repository outside the session checkout and try again.", c.sourceLabel()).Wrap(cause)
	}
	return canonical, targetIsRemoved, true, nil
}

// localOriginProviders is a local origin's object providers, or why they
// are unavailable. Native Git expands recursive object providers. Retain
// literal alternates routes too: canonical provider names alone hide
// symlinks through teardown. repository is the directory to run Git in for
// the repository Git's transport opens, and locations are the paths that
// place that repository (the path Git opens, its Git directories and their
// link); providers are where it stores and borrows objects.
type localOriginProviders struct {
	unavailable *string
	repository  string
	locations   []string
	providers   []string
	shallow     *string
}

func localOriginObjectProviders(runner GitCommandRunner, context string, origin string) (localOriginProviders, error) {
	notInspected := func(err error) (localOriginProviders, error) {
		return localOriginProviders{}, fmt.Errorf("cannot inspect local origin object storage at %s: %w", origin, err)
	}
	marker, err := LocalTransportRepository(runner, LocalRegularFile, context, origin)
	if err != nil {
		return notInspected(err)
	}
	if marker == "" {
		reason := "Git's transport opens no repository there"
		return localOriginProviders{unavailable: &reason}, nil
	}
	output, err := runner.Run(context, &GitCommand{Arguments: []string{"rev-parse", "--resolve-git-dir", marker}})
	if err != nil {
		return notInspected(err)
	}
	if output.Status != 0 {
		reason := gitFailure("resolve local origin Git directory", &output).Error()
		return localOriginProviders{unavailable: &reason}, nil
	}
	private, err := absoluteGitPath(context, output.Stdout)
	if err != nil {
		return notInspected(err)
	}
	// The remedy runs `git -C` in the repository, which a gitfile is not.
	repository := strings.TrimSuffix(marker, "/.git")
	if !checkpointIsDir(repository) {
		repository = private
	}
	found, err := inspectLocalOriginProviders(runner, context, marker, private)
	if err != nil {
		return localOriginProviders{}, fmt.Errorf("cannot inspect local origin object storage at %s; repair its objects/info/alternates, or make it independent with `git -C %s repack -a -d` and remove its alternates file, then retry: %w",
			origin, core.PosixQuote(repository), err)
	}
	found.repository = repository
	return found, nil
}

var errInvalidAlternateRoute = errors.New("invalid alternate route")

// inspectLocalOriginProviders is localOriginObjectProviders for the
// repository Git's transport opens: marker, whose Git directory is private.
func inspectLocalOriginProviders(runner GitCommandRunner, context string, marker string, private string) (localOriginProviders, error) {
	query := func(arguments ...string) ([]byte, error) {
		output, err := runner.Run(context, &GitCommand{Arguments: append([]string{"--git-dir", private}, arguments...)})
		if err != nil {
			return nil, err
		}
		if output.Status != 0 {
			return nil, gitFailure("inspect local origin object providers", &output)
		}
		return output.Stdout, nil
	}
	// Each path is asked for alone: Git prints it as it is, followed by a
	// line break, and a name may hold line breaks too (#3297).
	path := func(arguments ...string) (string, error) {
		output, err := query(slices.Concat([]string{"rev-parse"}, arguments)...)
		if err != nil {
			return "", err
		}
		return absoluteGitPath(context, output)
	}
	shallowText, err := query("rev-parse", "--is-shallow-repository")
	if err != nil {
		return localOriginProviders{}, err
	}
	var shallow *string
	if string(bytes.TrimSpace(shallowText)) == "true" {
		shallowPath, err := path("--git-path", "shallow")
		if err != nil {
			return localOriginProviders{}, err
		}
		shallow = &shallowPath
	}
	common, err := path("--git-common-dir")
	if err != nil {
		return localOriginProviders{}, err
	}
	objects, err := path("--git-path", "objects")
	if err != nil {
		return localOriginProviders{}, err
	}
	listing, err := query("count-objects", "-v")
	if err != nil {
		return localOriginProviders{}, err
	}
	objectDirectories := []string{objects}
	for _, line := range bytes.Split(listing, []byte("\n")) {
		if path, ok := bytes.CutPrefix(line, []byte("alternate: ")); ok {
			unquoted, err := unquoteGitPath(path)
			if err != nil {
				return localOriginProviders{}, err
			}
			snapshotPathSetInsert(&objectDirectories, gitJoin(context, unquoted))
		}
	}
	slices.SortStableFunc(objectDirectories, checkpointPathCompare)
	objectDirectories = slices.CompactFunc(objectDirectories, checkpointPathEqual)
	var locations []string
	for _, path := range []string{marker, private, common} {
		snapshotPathSetInsert(&locations, path)
	}
	commondir := gitJoin(private, "commondir")
	exists, err := checkpointTryExists(commondir)
	if err != nil {
		return localOriginProviders{}, err
	}
	if exists {
		snapshotPathSetInsert(&locations, commondir)
	}
	var providers []string
	for _, directory := range objectDirectories {
		snapshotPathSetInsert(&providers, directory)
		alternates := gitJoin(directory, "info/alternates")
		entries, err := os.ReadFile(alternates)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return localOriginProviders{}, fmt.Errorf("read local origin alternates routes: %w", err)
		}
		snapshotPathSetInsert(&providers, alternates)
		for _, path := range snapshotNonEmptyFields(entries, '\n') {
			unquoted, err := unquoteGitPath(path)
			if err != nil {
				return localOriginProviders{}, fmt.Errorf("%w in %s: %w", errInvalidAlternateRoute, alternates, err)
			}
			snapshotPathSetInsert(&providers, gitJoin(directory, unquoted))
		}
	}
	return localOriginProviders{locations: locations, providers: providers, shallow: shallow}, nil
}

type originCandidate struct {
	key          CheckoutKey
	moduleURLKey *string
	route        string
}

// Name the checkout's setting, never the URL or the submodule name.
func (c originCandidate) sourceLabel() string {
	if c.moduleURLKey != nil {
		return formatScopedPath(c.key, ".gitmodules")
	}
	return formatScopedPath(c.key, "origin")
}

// snapshotTreeEntry is an inventory or a nested worktree's, with its path
// below the checkout ("" for the checkout itself).
type snapshotTreeEntry struct {
	path string
	tree *WorkspaceInventory
}

func snapshotTreesWithPaths(inventory *WorkspaceInventory) []snapshotTreeEntry {
	entries := []snapshotTreeEntry{{"", inventory}}
	for index := range inventory.Worktrees {
		entries = append(entries, snapshotTreeEntry{inventory.Worktrees[index].Path, &inventory.Worktrees[index].Inventory})
	}
	return entries
}

func inventoryOriginDependencies(runner GitCommandRunner, checkout string, inventory *WorkspaceInventory, roots []string, kind ExclusionSourceKind) error {
	inventory.OriginsRemovedByTeardown = nil
	if inventory.Raw {
		return nil
	}
	trees := snapshotTreesWithPaths(inventory)
	var candidates []originCandidate
	for _, entry := range trees {
		candidates = append(candidates, entry.tree.uninitializedOrigins...)
	}
	addOrigin := func(path string, key CheckoutKey, effective string, source ExclusionSourceKind) error {
		candidate := originCandidate{key: key}
		setting := &candidate
		if source == ExclusionSourceRemote {
			setting = nil
		}
		local, ok, err := localOriginRouteFor(path, effective, setting)
		if ok {
			candidate.route = local
			candidates = append(candidates, candidate)
		}
		return err
	}
	if inventory.ObservedOrigin != nil {
		// Redaction can change which insteadOf rule matches. Teardown must
		// preserve both the pack's object source and the restore destination.
		source, err := inventory.originRemote.resolve(runner, checkout)
		if err != nil {
			return err
		}
		source, err = relocateOrigin(checkout, source)
		if err != nil {
			return err
		}
		if err := addOrigin(checkout, inventory.Checkout, source, kind); err != nil {
			return err
		}
		restore, err := (exclusionRemote{url: *inventory.ObservedOrigin}).resolve(runner, checkout)
		if err != nil {
			return err
		}
		if restore != source {
			if err := addOrigin(checkout, inventory.Checkout, restore, kind); err != nil {
				return err
			}
		}
	}
	for _, entry := range trees {
		for _, module := range entry.tree.InitializedSubmodules {
			path := gitJoin(entry.tree.sourceDirectory, module.Value.Path)
			output, err := runGit(runner, path, []string{"remote", "get-url", "origin"}, nil)
			if err != nil {
				return err
			}
			if output.Status != 0 {
				continue
			}
			key := nestedCheckoutKey(entry.tree.Checkout, module.Value.Path)
			if err := addOrigin(path, key, core.GitOutputLine(string(output.Stdout)), ExclusionSourceOrigin); err != nil {
				return err
			}
		}
	}
	providerCache := map[string]localOriginProviders{}
	for _, candidate := range candidates {
		route, ok, err := gitTransportPath(runner, checkout, candidate.route)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		candidate.route = route
		absolute, err := core.AbsolutePath(candidate.route)
		if err != nil {
			return err
		}
		canonical, targetIsRemoved, depends, err := candidate.teardownPathDependency(absolute, roots)
		if err != nil {
			return err
		}
		if depends {
			inventory.OriginsRemovedByTeardown = append(inventory.OriginsRemovedByTeardown, scoped(candidate.key, OriginDependency{
				ModuleURLKey:    candidate.moduleURLKey,
				Route:           absolute,
				CanonicalPath:   canonical,
				TargetIsRemoved: targetIsRemoved,
			}))
			continue
		}
		// Keyed by the route as spelled, which decides the repository.
		found, cached := providerCache[candidate.route]
		if !cached {
			found, err = localOriginObjectProviders(runner, checkout, candidate.route)
			if errors.Is(err, errInvalidAlternateRoute) {
				return core.RefusalPreconditionf("A local Git source used by %s has an invalid entry in `objects/info/alternates`. Check the source and any repositories it borrows objects from, correct the entry and try again.", candidate.sourceLabel()).Wrap(err)
			}
			if err != nil {
				return err
			}
			if found.unavailable != nil {
				// Only an absent/unresolvable repository uses the existing
				// offline policy. Errors after resolution must never
				// masquerade as an empty provider set. An origin whose path
				// is gone is offline without a notice.
				exists, err := checkpointTryExists(absolute)
				if err != nil {
					return err
				}
				if exists {
					inventory.Notices = append(inventory.Notices, fmt.Sprintf("could not inspect local origin object storage at %s: %s", absolute, *found.unavailable))
				}
				found.providers = []string{}
			} else {
				// A local shallow server advertises tips without promising
				// their parents. Never exclude using our fuller source
				// graph. Hosted origins retain the agreed complete-origin
				// assumption.
				if found.shallow != nil {
					inventory.Presence = append(inventory.Presence, scoped(candidate.key, *found.shallow))
				}
			}
			providerCache[candidate.route] = found
		}
		// A repository placed in the teardown set has to move; one that
		// only borrows objects from it can repack instead.
		moved := false
		for _, location := range found.locations {
			canonical, targetIsRemoved, depends, err := candidate.teardownPathDependency(location, roots)
			if err != nil {
				return err
			}
			if depends {
				inventory.OriginsRemovedByTeardown = append(inventory.OriginsRemovedByTeardown, scoped(candidate.key, OriginDependency{
					ModuleURLKey:    candidate.moduleURLKey,
					Route:           absolute,
					CanonicalPath:   canonical,
					TargetIsRemoved: targetIsRemoved,
				}))
				moved = true
				break
			}
		}
		if moved {
			continue
		}
		for _, provider := range found.providers {
			_, _, depends, err := candidate.teardownPathDependency(provider, roots)
			if err != nil {
				return err
			}
			if !depends {
				continue
			}
			canonicalOrigin, err := core.Canonicalize(found.repository)
			if err != nil {
				return err
			}
			objectProvider := provider
			inventory.OriginsRemovedByTeardown = append(inventory.OriginsRemovedByTeardown, scoped(candidate.key, OriginDependency{
				ModuleURLKey:    candidate.moduleURLKey,
				ObjectProvider:  &objectProvider,
				Route:           absolute,
				CanonicalPath:   canonicalOrigin,
				TargetIsRemoved: false,
			}))
		}
	}
	return nil
}

// unreadableTogether is the folders Git cannot read that earlier and later
// name, each refusal from a checkout in root, so one cannot hide the other.
// Refusals from one checkout stay named from it; refusals from two are named
// from root. A refusal that names no new folder adds nothing, and a line of
// Git's report already given is not repeated.
func unreadableTogether(root string, earlier *unreadableCheckoutError, later *unreadableCheckoutError) (*unreadableCheckoutError, error) {
	if earlier == nil || later == nil {
		return cmp.Or(earlier, later), nil
	}
	if !checkpointPathEqual(earlier.Checkout, later.Checkout) {
		var err error
		if earlier, err = earlier.from(root); err != nil {
			return nil, err
		}
		if later, err = later.from(root); err != nil {
			return nil, err
		}
	}
	folders := slices.Clone(earlier.Folders)
	for _, folder := range later.Folders {
		if !slices.Contains(folders, folder) {
			folders = append(folders, folder)
		}
	}
	if len(folders) == len(earlier.Folders) {
		return earlier, nil
	}
	slices.Sort(folders)
	problems := problemLines(earlier.Problems)
	for _, line := range problemLines(later.Problems) {
		if !slices.Contains(problems, line) {
			problems = append(problems, line)
		}
	}
	return &unreadableCheckoutError{Checkout: earlier.Checkout, Folders: folders, Problems: strings.Join(problems, "\n")}, nil
}

// keepUnreadable is found together with err when err is a refusal from Git
// (unreadableTogether), and err when it is any other error, which callers
// return at once.
func keepUnreadable(root string, found *unreadableCheckoutError, err error) (*unreadableCheckoutError, error) {
	problem, ok := errors.AsType[*unreadableCheckoutError](err)
	if !ok {
		return found, err
	}
	return unreadableTogether(root, found, problem)
}

// from is the refusal named from root, which holds its checkout. Each folder
// and each line of Git's report, which names paths from the checkout Git
// scanned, is led by that checkout's path from root.
func (e *unreadableCheckoutError) from(root string) (*unreadableCheckoutError, error) {
	relative, ok := checkpointStripPrefix(e.Checkout, root)
	switch {
	case !ok:
		return nil, fmt.Errorf("unreadable folders %q in %s are not in %s", e.Folders, e.Checkout, root)
	case relative == "":
		return e, nil
	}
	folders := make([]string, 0, len(e.Folders))
	for _, folder := range e.Folders {
		folders = append(folders, untrackedIn(relative, folder))
	}
	lines := problemLines(e.Problems)
	for i, line := range lines {
		lines[i] = relative + ": " + line
	}
	return &unreadableCheckoutError{Checkout: root, Folders: folders, Problems: strings.Join(lines, "\n")}, nil
}

// problemLines are the nonblank lines of a refusal's report.
func problemLines(problems string) []string {
	return slices.DeleteFunc(strings.Split(problems, "\n"), func(line string) bool { return strings.TrimSpace(line) == "" })
}

// Only name a path the caller can repair inside this checkout. Other archive
// validation failures stay private.
func checkSnapshotPath(key CheckoutKey, path string, remedy l10n.Text) error {
	_, err := slashPath(path)
	if err != nil && !utf8.ValidString(path) && validateWorktreeRelativePath(path) == nil {
		return core.RefusalPreconditionf(remedy, formatScopedPath(key, path)).Wrap(err)
	}
	return err
}

// inventoryCollect inventories one checkout (the inner `collect` of
// Rust's workspace_inventory_scoped).
func inventoryCollect(runner GitCommandRunner, checkout string, raw bool, nested []string, key CheckoutKey, originOverride *string, historyCutoff bool) (WorkspaceInventory, error) {
	paths, err := untrackedPaths(runner, checkout, nil)
	unreadable, err := keepUnreadable(checkout, nil, err)
	if err != nil {
		return WorkspaceInventory{}, err
	}
	// Keep inventorying independent scans even when one blocks capture.
	submodules, err := inspectSnapshotSubmodules(runner, checkout, key, originOverride, !raw && !historyCutoff)
	if unreadable, err = keepUnreadable(checkout, unreadable, err); err != nil {
		return WorkspaceInventory{}, err
	}
	var modulePaths []string
	for _, link := range submodules.indexGitlinks {
		modulePaths = append(modulePaths, link.Path)
	}
	for _, module := range submodules.initialized {
		modulePaths = append(modulePaths, module.Path)
	}
	for _, path := range modulePaths {
		if err := checkSnapshotPath(key, path, "The submodule path %s is not valid UTF-8. Change it to a UTF-8 path in Git, stage the change and try again."); err != nil {
			return WorkspaceInventory{}, err
		}
	}
	paths = append(paths, submodules.untracked...)
	slices.SortStableFunc(paths, checkpointPathCompare)
	paths = slices.CompactFunc(paths, checkpointPathEqual)
	insideNested := func(path string) bool {
		return slices.ContainsFunc(nested, func(nested string) bool { return checkpointPathStartsWith(path, nested) })
	}
	untracked := []UntrackedPath{}
	nestedRepositories := []UntrackedPath{}
	for _, path := range submodules.unregistered {
		if insideNested(path) {
			continue
		}
		directory := gitJoin(checkout, path)
		exists, err := checkpointTryExists(directory)
		if err != nil {
			return WorkspaceInventory{}, err
		}
		if exists {
			nestedRepositories = append(nestedRepositories, UntrackedPath{Checkout: key, Path: path})
		}
	}
	intentPaths, err := intentToAddPaths(runner, checkout)
	if err != nil {
		return WorkspaceInventory{}, err
	}
	intent := []Scoped[string]{}
	for _, path := range intentPaths {
		intent = append(intent, scoped(key, path))
	}
	for _, entry := range submodules.intentToAdd {
		intent = append(intent, Scoped[string]{
			Checkout: nestedCheckoutKey(key, entry[0]),
			Value:    entry[1],
		})
	}
	hidden, err := HiddenTrackedPaths(runner, checkout)
	if err != nil {
		return WorkspaceInventory{}, err
	}
	hidden = append(hidden, submodules.hiddenTrackedEdits...)
	for _, path := range paths {
		if insideNested(path) || slices.ContainsFunc(nestedRepositories, func(repository UntrackedPath) bool {
			return checkpointPathStartsWith(path, repository.Path)
		}) {
			continue
		}
		untracked = append(untracked, UntrackedPath{Checkout: key, Path: path})
	}
	registration := []Scoped[string]{}
	for _, path := range submodules.untrackedRegistration {
		registration = append(registration, scoped(key, path))
	}
	dirty := []Scoped[string]{}
	for _, path := range submodules.dirty {
		dirty = append(dirty, scoped(key, path))
	}
	if historyCutoff && !raw {
		for _, module := range submodules.initialized {
			entry := scoped(key, module.Path)
			if !slices.ContainsFunc(dirty, func(existing Scoped[string]) bool { return scopedPathEqual(existing, entry) }) {
				dirty = append(dirty, entry)
			}
		}
	}
	initialized := []Scoped[SnapshotSubmodule]{}
	for _, module := range submodules.initialized {
		initialized = append(initialized, scoped(key, module))
	}
	gitlinkEntries := []Scoped[SnapshotGitlink]{}
	for _, link := range submodules.indexGitlinks {
		gitlinkEntries = append(gitlinkEntries, scoped(key, link))
	}
	originMissing := false
	if !historyCutoff && originOverride == nil {
		output, err := runGit(runner, checkout, []string{"remote", "get-url", "origin"}, nil)
		if err != nil {
			return WorkspaceInventory{}, err
		}
		originMissing = output.Status != 0
	}
	operation, err := operation(runner, checkout, key)
	if err != nil {
		return WorkspaceInventory{}, err
	}
	return WorkspaceInventory{
		Notices:                        []string{},
		sourceDirectory:                checkout,
		Checkout:                       key,
		unreadable:                     unreadable,
		Untracked:                      untracked,
		NestedRepositories:             nestedRepositories,
		UntrackedSubmoduleRegistration: registration,
		DirtySubmodules:                dirty,
		InitializedSubmodules:          initialized,
		IndexGitlinks:                  gitlinkEntries,
		uninitializedOrigins:           submodules.uninitializedOrigins,
		submoduleUninspected:           submodules.submoduleUninspected,
		OriginMissing:                  originMissing,
		ObservedOrigin:                 originOverride,
		IntentToAdd:                    intent,
		HiddenTrackedEdits:             scopePaths(key, hidden),
		Operation:                      operation,
		Raw:                            raw,
		RemoteRefsStale:                submodules.remoteRefsStale,
	}, nil
}

func workspaceInventoryScoped(runner GitCommandRunner, checkout string, ownership CheckoutOwnership, key CheckoutKey, originOverride *string, source ExclusionSource, preferOverride bool) (WorkspaceInventory, error) {
	// Select the pack source and the origin shared by all worktrees together.
	// An explicit source never depends on the checkout's configured origin.
	var remote exclusionRemote
	switch source.Kind {
	case ExclusionSourceCommits:
		originOverride = nil
	case ExclusionSourceRemote:
		absolute, err := absoluteConfigURL(checkout, source.Remote)
		if err != nil {
			return WorkspaceInventory{}, err
		}
		redacted, err := redactSnapshotURL(source.Remote)
		if err != nil {
			return WorkspaceInventory{}, err
		}
		originOverride, remote.url = &redacted, absolute
	case ExclusionSourceOrigin:
		inPlace, err := inPlaceOnlyMode(runner, checkout, ownership, originOverride)
		if err != nil {
			return WorkspaceInventory{}, err
		}
		if inPlace {
			return inPlaceOnlyInventory(runner, checkout, key)
		}
		originOverride, remote, err = captureOrigin(runner, checkout, originOverride, preferOverride)
		if err != nil {
			return WorkspaceInventory{}, err
		}
	}
	historyCutoff := source.Kind == ExclusionSourceCommits
	raw := ownership.Raw
	scope, err := worktreeScopeFor(runner, checkout, ownership)
	if err != nil {
		return WorkspaceInventory{}, err
	}
	// A worktree hidden by a folder that cannot be searched blocks capture;
	// the rest are still inventoried.
	nested, err := discoverLinkedWorktreesFor(runner, checkout, scope, &key)
	hidden, err := keepUnreadable(checkout, nil, err)
	if err != nil {
		return WorkspaceInventory{}, err
	}
	for _, tree := range nested {
		if err := checkSnapshotPath(key, tree.relative, "The linked worktree path %s is not valid UTF-8. Move or recreate the worktree at a UTF-8 path and try again."); err != nil {
			return WorkspaceInventory{}, err
		}
	}
	var rootChildren []string
	for _, tree := range nested {
		if !tree.external {
			rootChildren = append(rootChildren, tree.relative)
		}
	}
	result, err := inventoryCollect(runner, checkout, raw, rootChildren, key, originOverride, historyCutoff)
	if err != nil {
		return WorkspaceInventory{}, err
	}
	result.originRemote = remote
	if result.unreadable, err = unreadableTogether(checkout, result.unreadable, hidden); err != nil {
		return WorkspaceInventory{}, err
	}
	stash, err := selectedStash(runner, checkout, ownership)
	if err != nil {
		return WorkspaceInventory{}, err
	}
	for _, entry := range stash {
		untracked, err := stashHasUntracked(runner, checkout, entry.Commit)
		if err != nil {
			return WorkspaceInventory{}, err
		}
		if untracked {
			result.UntrackedStashes = append(result.UntrackedStashes, scoped(key, entry))
		}
	}
	for _, tree := range nested {
		if tree.external {
			result.Notices = append(result.Notices, fmt.Sprintf("External linked worktree %s -> %s; restored inside the clone; external files on bare hosts are not deleted", tree.directory, tree.relative))
		}
	}
	result.Worktrees, err = collectLinkedWorktrees(len(nested), func(i int) (NestedInventory, error) {
		tree := nested[i]
		var children []string
		for _, other := range nested {
			if child, ok := checkpointStripPrefix(other.directory, tree.directory); ok && child != "" {
				children = append(children, child)
			}
		}
		nestedKey := nestedCheckoutKey(key, tree.relative)
		inventory, err := inventoryCollect(runner, tree.directory, raw, children, nestedKey, originOverride, historyCutoff)
		return NestedInventory{Path: tree.relative, Inventory: inventory}, inNestedCheckout(tree.relative, err)
	})
	if err != nil {
		return WorkspaceInventory{}, err
	}
	roots := []string{checkout}
	var modules []string
	for _, module := range result.InitializedSubmodules {
		modules = append(modules, gitJoin(checkout, module.Value.Path))
	}
	uninspected := result.submoduleUninspected || hidden != nil
	for _, nested := range result.Worktrees {
		root := nested.Inventory.sourceDirectory
		roots = append(roots, root)
		for _, module := range nested.Inventory.InitializedSubmodules {
			modules = append(modules, gitJoin(root, module.Value.Path))
		}
		uninspected = uninspected || nested.Inventory.submoduleUninspected
	}
	if !raw && !historyCutoff {
		teardown, err := teardownRoots(runner, checkout)
		if err != nil {
			return WorkspaceInventory{}, err
		}
		if err := inventoryOriginDependencies(runner, checkout, &result, teardown, source.Kind); err != nil {
			return WorkspaceInventory{}, err
		}
	}
	if raw {
		result.Notices = append(result.Notices, rawNotice)
	} else {
		structure, err := inspectSnapshotGitStructure(runner, checkout, roots, modules, uninspected)
		if err != nil {
			return WorkspaceInventory{}, err
		}
		for _, path := range structure.directories {
			result.Presence = append(result.Presence, scoped(key, path))
		}
		result.UnrepresentedWorktrees = nil
		for _, worktree := range structure.worktrees {
			result.UnrepresentedWorktrees = append(result.UnrepresentedWorktrees, scoped(key, worktree))
		}
		if result.unreadable, err = unreadableTogether(checkout, result.unreadable, structure.unreadable); err != nil {
			return WorkspaceInventory{}, err
		}
	}
	blockers, err := inventoryBlockers(&result)
	if err != nil {
		return WorkspaceInventory{}, err
	}
	result.Blockers = blockers
	return result, nil
}

func requireObject(runner GitCommandRunner, destination string, name string, oid string) error {
	output, err := runGit(runner, destination, []string{"cat-file", "-e", oid + "^{object}"}, nil)
	if err != nil {
		return err
	}
	if output.Status != 0 {
		return fmt.Errorf("snapshot object %s for %s is missing; origin may have rewritten history", oid, name)
	}
	return nil
}

// checkoutHead checks out a saved HEAD, which has no commit when it was unborn.
func checkoutHead(runner GitCommandRunner, destination string, head SnapshotHead) error {
	if head.Kind != core.SnapshotHeadDetached && !strings.HasPrefix(head.Name, "refs/heads/") {
		return errors.New("saved HEAD is not a branch")
	}
	if head.Kind != core.SnapshotHeadDetached && head.Commit == "" {
		return checkoutUnbornHead(runner, destination, head.Name)
	}
	oid := head.Commit
	if err := requireObject(runner, destination, "HEAD", oid); err != nil {
		return err
	}
	place := []string{"update-ref", "--no-deref", "HEAD", oid}
	if head.Kind != core.SnapshotHeadDetached {
		place = []string{"symbolic-ref", "HEAD", head.Name}
	}
	if _, err := gitText(runner, destination, place); err != nil {
		return err
	}
	_, err := gitText(runner, destination, []string{"reset", "--hard", "--no-recurse-submodules", oid})
	return err
}

// checkoutUnbornHead empties the index and the working tree and leaves HEAD
// naming branch, which removeSeedRefsInTheWay left without a commit.
func checkoutUnbornHead(runner GitCommandRunner, destination string, branch string) error {
	empty, err := emptyCommit(runner, destination)
	if err != nil {
		return err
	}
	if err := checkoutHead(runner, destination, SnapshotHead{Kind: core.SnapshotHeadDetached, Commit: empty}); err != nil {
		return err
	}
	_, err = gitText(runner, destination, []string{"symbolic-ref", "HEAD", branch})
	return err
}

// gitPresencePaths is Git state outside the snapshot grammar, a
// presence-only teardown audit.
func gitPresencePaths(runner GitCommandRunner, checkout string) ([]string, error) {
	var paths []string
	replaced, err := gitText(runner, checkout, []string{"replace", "--list"})
	if err != nil {
		return nil, err
	}
	if replaced != "" {
		path, err := gitPath(runner, checkout, "refs/replace")
		if err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	for _, name := range []string{"info/grafts", "shallow"} {
		path, err := gitPath(runner, checkout, name)
		if err != nil {
			return nil, err
		}
		exists, err := checkpointTryExists(path)
		if err != nil {
			return nil, err
		}
		if exists {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

// savedGitlinks is every gitlink the saved index held, or nil to keep those of
// the restored HEAD.
//
// Through 3.15.0 a live capture of a raw checkout, or of one with a history
// cutoff, recorded no gitlinks whatever its index held (#2403). So an empty
// list is checked against the rest of the snapshot: a working state's second
// parent is the whole index, and an index that differs from HEAD only in its
// gitlinks has no working state but counts as uncommitted.
func savedGitlinks(runner GitCommandRunner, checkout string, recorded []SnapshotGitlink, working *string, skipped bool, uncommitted bool) (*[]SnapshotGitlink, error) {
	if skipped || len(recorded) == 0 && working == nil && !uncommitted {
		return nil, nil
	}
	if len(recorded) == 0 && working != nil {
		var err error
		if recorded, err = snapshotTreeGitlinks(runner, checkout, *working+"^2"); err != nil {
			return nil, err
		}
	}
	return &recorded, nil
}

func restoreSubmodules(runner GitCommandRunner, checkout string, modules []SnapshotSubmodule, links *[]SnapshotGitlink, notices *[]string) error {
	if links != nil {
		// This is the superproject's own index, never flattened child
		// indexes.
		desired := *links
		current, err := snapshotIndexGitlinks(runner, checkout)
		if err != nil {
			return err
		}
		var input []byte
		for _, link := range current {
			if !slices.ContainsFunc(desired, func(saved SnapshotGitlink) bool { return checkpointPathEqual(saved.Path, link.Path) }) {
				path, err := slashPath(link.Path)
				if err != nil {
					return err
				}
				input = append(input, fmt.Sprintf("0 %s\t%s\x00", link.Commit, path)...)
			}
		}
		for _, link := range desired {
			if !slices.ContainsFunc(current, func(present SnapshotGitlink) bool {
				return checkpointPathEqual(present.Path, link.Path) && present.Commit == link.Commit
			}) {
				path, err := slashPath(link.Path)
				if err != nil {
					return err
				}
				input = append(input, fmt.Sprintf("160000 %s\t%s\x00", link.Commit, path)...)
			}
		}
		if len(input) > 0 {
			if _, err := gitBytes(runner, checkout, []string{"update-index", "-z", "--index-info"}, input, "restore saved gitlinks"); err != nil {
				return err
			}
		}
	}
	if len(modules) == 0 {
		return nil
	}
	putBack, err := setUnreadableGitmodulesAside(runner, checkout)
	if err != nil {
		return err
	}
	updated := updateSubmodules(runner, checkout, modules, notices)
	if err := putBack(); err != nil {
		return errors.Join(updated, err)
	}
	return updated
}

// setUnreadableGitmodulesAside moves a .gitmodules that Git cannot read, such
// as one with conflict markers, into the Git directory. Git then reads the
// version in the index, which for a conflict is the checkout's own side. The
// returned function moves the file back as it was, and must be called.
func setUnreadableGitmodulesAside(runner GitCommandRunner, checkout string) (func() error, error) {
	path := gitJoin(checkout, ".gitmodules")
	keep := func() error { return nil }
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return keep, nil
	} else if err != nil {
		return nil, fmt.Errorf("inspect .gitmodules: %w", err)
	}
	read, err := runGit(runner, checkout, []string{"config", "--file", ".gitmodules", "--null", "--list"}, nil)
	if err != nil {
		return nil, err
	}
	if read.Status == 0 {
		return keep, nil
	}
	located, err := gitPaths(runner, checkout, []string{"mjolnir-restored-gitmodules"})
	if err != nil {
		return nil, err
	}
	aside := located[0][1]
	if err := os.Rename(path, aside); err != nil {
		return nil, fmt.Errorf("set the unreadable .gitmodules aside: %w", err)
	}
	return func() error {
		if err := os.Rename(aside, path); err != nil {
			return fmt.Errorf("put .gitmodules back: %w", err)
		}
		return nil
	}, nil
}

// updateSubmodules checks out the saved submodules, each at its saved commit.
// One that cannot be checked out becomes a notice.
func updateSubmodules(runner GitCommandRunner, checkout string, modules []SnapshotSubmodule, notices *[]string) error {
	ordered := slices.Clone(modules)
	slices.SortStableFunc(ordered, func(left, right SnapshotSubmodule) int {
		return len(checkpointComponents(left.Path)) - len(checkpointComponents(right.Path))
	})
	for _, module := range ordered {
		if err := validateWorktreeRelativePath(module.Path); err != nil {
			return err
		}
		parent := ""
		depth := -1
		for _, candidate := range ordered {
			if !checkpointPathEqual(module.Path, candidate.Path) && checkpointPathStartsWith(module.Path, candidate.Path) {
				if count := len(checkpointComponents(candidate.Path)); count >= depth {
					parent, depth = candidate.Path, count
				}
			}
		}
		relative, ok := checkpointStripPrefix(module.Path, parent)
		if !ok {
			return errCheckpointPrefixNotFound
		}
		parentDirectory := gitJoin(checkout, parent)
		// Git for Windows runs git submodule through MSYS sh and leaves `[`
		// unquoted (compat/mingw.c, quote_arg_msys2), so MSYS globs a bare
		// sub[0] into a sibling sub0. The magic prefix makes the word a
		// pattern no checkout file can match (`:` is not a Windows file name
		// character), and Git still reads the path literally.
		command := GitCommand{Arguments: []string{"submodule", "update", "--init", "--", ":(literal)" + filepath.ToSlash(relative)}}
		output, err := runNetworkGit(runner, parentDirectory, &command)
		switch {
		case err != nil:
			*notices = append(*notices, fmt.Sprintf("submodule %s was not initialized: %v", module.Path, err))
		case output.Status == 0:
			directory := gitJoin(checkout, module.Path)
			restored := fetchPrerequisites(runner, directory, []string{module.Commit})
			if restored == nil {
				_, restored = gitText(runner, directory, []string{"switch", "--detach", "--", module.Commit})
			}
			if restored != nil {
				*notices = append(*notices, fmt.Sprintf("submodule %s was not restored at %s: %v", module.Path, module.Commit, restored))
			}
		default:
			*notices = append(*notices, fmt.Sprintf("submodule %s was not initialized: %v", module.Path, gitFailure("git submodule update --init", &output)))
		}
	}
	return nil
}

func fetchPrerequisites(runner GitCommandRunner, checkout string, prerequisites []string) error {
	missing, err := missingTips(runner, checkout, prerequisites)
	if err != nil {
		return err
	}
	failure := ""
	if len(missing) > 0 {
		command := GitCommand{
			Arguments: []string{
				"fetch",
				"--no-write-fetch-head",
				"--no-tags",
				"--no-prune",
				"--no-prune-tags",
				"--refmap=",
				"--no-recurse-submodules",
				"--stdin",
				"origin",
			},
			Stdin: []byte(strings.Join(missing, "\n") + "\n"),
		}
		output, err := runNetworkGit(runner, checkout, &command)
		if err != nil {
			return err
		}
		if output.Status != 0 {
			failure = gitFailure("fetch snapshot prerequisites", &output).Error()
		}
	}
	missing, err = missingTips(runner, checkout, prerequisites)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("snapshot prerequisites are missing: %s; origin may have rewritten history; %s", strings.Join(missing, ", "), failure)
	}
	return nil
}

// SettleRecordedOrigin gives the clone at destination the origin a snapshot
// recorded, and reports whether it replaced the clone's own. Capture saves
// the origin with credentials redacted; the seed keeps its URL as
// configured. Keep an exact match or a seed whose redacted URL matches the
// recording, including its push settings. A seed that fetches origin
// settles it first, so it fetches the session's origin (#3335).
func SettleRecordedOrigin(runner GitCommandRunner, destination string, recorded RecordedOrigin) (bool, error) {
	origin := recorded.URL()
	seeded, err := configuredOrigin(runner, destination)
	if err != nil {
		return false, err
	}
	if seeded != nil {
		if *seeded == origin {
			return false, nil
		}
		redacted, err := redactSnapshotURL(*seeded)
		if err != nil {
			return false, err
		}
		if redacted == origin {
			return false, nil
		}
	}
	// The seed's push URL and tracking refs describe the seed's remote. Keep
	// neither under the session's origin: a push must not reach the old
	// destination, and upstreams must not resolve to its commits.
	unset, err := runGit(runner, destination, []string{"config", "--local", "--unset-all", "remote.origin.pushurl"}, nil)
	if err != nil {
		return false, err
	}
	// Exit 5: there was no push URL to remove.
	if unset.Status != 0 && unset.Status != 5 {
		return false, fmt.Errorf("remove the seed's origin push URL: %s", strings.TrimSpace(checkpointLossy(unset.Stderr)))
	}
	stale, err := seedOriginTrackingRefs(runner, destination)
	if err != nil {
		return false, err
	}
	if len(stale) > 0 {
		if _, err := gitBytes(runner, destination, []string{"update-ref", "--no-deref", "--stdin"}, stale, "remove the seed's origin tracking refs"); err != nil {
			return false, err
		}
	}
	if _, err := gitText(runner, destination, []string{"config", "--local", "--replace-all", "remote.origin.url", origin}); err != nil {
		return false, err
	}
	return true, nil
}

// RestoreWorkspaceSnapshot applies a snapshot once to the fresh clone
// create_managed_clone made for this resume. The provisioner owns
// initialization, baseline history and publication. On failure it discards
// this staging clone; restore never reconciles old state.
func RestoreWorkspaceSnapshot(runner GitCommandRunner, snapshot WorkspaceSnapshot, destination string) ([]string, error) {
	return RestoreWorkspaceSnapshotAt(runner, snapshot, destination, destination)
}

// RestoreWorkspaceSnapshotAt is RestoreWorkspaceSnapshot for a caller that
// restores into a staging directory and later publishes it at another path.
// originBase anchors a relative recorded origin at the checkout's final
// location, so the seed, restore fetch and later fetches resolve the same
// repository.
func RestoreWorkspaceSnapshotAt(runner GitCommandRunner, snapshot WorkspaceSnapshot, destination string, originBase string) ([]string, error) {
	return restoreWorkspaceSnapshotForSession(runner, snapshot, destination, originBase, nil)
}

// restoreWorkspaceSnapshotForSession is RestoreWorkspaceSnapshotAt for a
// session's restore, which keeps the HEAD of a nested worktree's replaced
// registration under the session's recovery refs.
func restoreWorkspaceSnapshotForSession(runner GitCommandRunner, snapshot WorkspaceSnapshot, destination string, originBase string, session *string) ([]string, error) {
	metadata := snapshot.Metadata
	var recorded RecordedOrigin
	if metadata.OriginURL != nil {
		var err error
		recorded, err = ResolveRecordedOrigin(*metadata.OriginURL, originBase)
		if err != nil {
			return nil, fmt.Errorf("resolve snapshot origin %s against %s: %w",
				core.RustDebugString(core.DisplayURL(*metadata.OriginURL)), originBase, err)
		}
	}
	if metadata.HistoryCutoff {
		if recorded != nil {
			return nil, errors.New("history-cutoff snapshot must not record an origin")
		}
	} else {
		if recorded == nil {
			return nil, errors.New("snapshot is in-place-only; resume its raw checkout without restoring Git state")
		}
		if _, err := SettleRecordedOrigin(runner, destination, recorded); err != nil {
			return nil, err
		}
	}
	// Tracking refs for the restored origin arrive with the next fetch;
	// until then, upstreams show as gone rather than as the seed's commits.
	notices := []string{}
	if snapshot.Pack != nil {
		if err := installSnapshotPack(runner, metadata.ObjectFormat, *snapshot.Pack, destination); err != nil {
			return nil, err
		}
	}
	if metadata.HistoryCutoff {
		missing, err := missingTips(runner, destination, metadata.Prerequisites)
		if err != nil {
			return nil, err
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("history-cutoff snapshot prerequisites are missing: %s; refusing to fetch later history", strings.Join(missing, ", "))
		}
	} else if err := fetchPrerequisites(runner, destination, metadata.Prerequisites); err != nil {
		origin := ""
		if recorded != nil {
			origin = recorded.URL()
		}
		return nil, fmt.Errorf("restore snapshot prerequisites from origin %s: %w", core.RustDebugString(core.DisplayURL(origin)), err)
	}
	// Before any ref or HEAD moves.
	relatives := make([]string, 0, len(metadata.Worktrees))
	for _, tree := range metadata.Worktrees {
		if err := validateWorktreeRelativePath(tree.RelativePath); err != nil {
			return nil, err
		}
		relatives = append(relatives, tree.RelativePath)
	}
	if err := forgetMissingNestedWorktrees(runner, destination, session, relatives); err != nil {
		return nil, err
	}
	if err := removeSeedRefsInTheWay(runner, destination, metadata); err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(metadata.Refs)) {
		if !localSnapshotRef(name) {
			return nil, fmt.Errorf("snapshot ref %s is outside its local namespaces", name)
		}
		if _, err := gitText(runner, destination, []string{"update-ref", "--no-deref", name, metadata.Refs[name]}); err != nil {
			return nil, err
		}
	}
	if !metadata.HistoryCutoff {
		for _, name := range slices.Sorted(maps.Keys(metadata.BranchTracking)) {
			tracking := metadata.BranchTracking[name]
			if _, err := gitText(runner, destination, []string{"config", "--local", "--replace-all", "branch." + name + ".remote", "origin"}); err != nil {
				return nil, err
			}
			mergeKey := "branch." + name + ".merge"
			// Replace the provisioner's default upstream; --add would
			// duplicate it. Exit 5 is Git config's normal result when the
			// key does not exist.
			cleared, err := runGit(runner, destination, []string{"config", "--local", "--unset-all", mergeKey}, nil)
			if err != nil {
				return nil, err
			}
			if cleared.Status != 0 && cleared.Status != 5 {
				return nil, gitFailure("set saved origin upstream", &cleared)
			}
			for _, merge := range tracking.Merge {
				if _, err := gitText(runner, destination, []string{"config", "--local", "--add", mergeKey, merge}); err != nil {
					return nil, err
				}
			}
		}
	}
	for index := len(metadata.Stash) - 1; index >= 0; index-- {
		entry := metadata.Stash[index]
		if err := storeStash(runner, destination, entry.Commit, entry.Message); err != nil {
			return nil, err
		}
	}
	if err := checkoutHead(runner, destination, metadata.Head); err != nil {
		return nil, err
	}
	restore := func(checkout string, working *string, skipped, uncommitted bool, links []SnapshotGitlink, modules []SnapshotSubmodule) error {
		if working != nil {
			if err := applyWorkingState(runner, checkout, *working); err != nil {
				return err
			}
		}
		if metadata.HistoryCutoff && len(modules) > 0 {
			return errors.New("history-cutoff snapshot cannot restore initialized submodules without fetching later history")
		}
		gitlinks, err := savedGitlinks(runner, checkout, links, working, skipped, uncommitted)
		if err != nil {
			return err
		}
		if err := restoreSubmodules(runner, checkout, modules, gitlinks, &notices); err != nil {
			return err
		}
		if working != nil {
			return restoreWorkingConflict(runner, checkout, *working)
		}
		return nil
	}
	if err := restore(destination, metadata.WorkingState, metadata.WorkingStateSkipped, metadata.HasUncommittedState, metadata.IndexGitlinks, metadata.InitializedSubmodules); err != nil {
		return nil, err
	}
	for _, tree := range metadata.Worktrees {
		if err := validateWorktreeRelativePath(tree.RelativePath); err != nil {
			return nil, err
		}
		path := gitJoin(destination, tree.RelativePath)
		start := tree.Head.Commit
		if start == "" {
			var err error
			if start, err = emptyCommit(runner, destination); err != nil {
				return nil, err
			}
		}
		if err := ensureNoSymlinkAncestors(destination, tree.RelativePath); err != nil {
			return nil, err
		}
		if err := refuseRegisteredWorktreePath(runner, destination, tree.RelativePath); err != nil {
			return nil, err
		}
		output, err := runner.Run(destination, &GitCommand{Arguments: []string{"worktree", "add", "--detach", "--", path, start}})
		if err != nil {
			return nil, err
		}
		if output.Status != 0 {
			return nil, gitFailure("create saved nested worktree", &output)
		}
		if err := checkoutHead(runner, path, tree.Head); err != nil {
			return nil, err
		}
		if err := restore(path, tree.WorkingState, tree.WorkingStateSkipped, tree.HasUncommittedState, tree.IndexGitlinks, tree.InitializedSubmodules); err != nil {
			return nil, err
		}
	}
	return notices, nil
}

// removeSeedRefsInTheWay removes the seed's refs whose place the snapshot
// needs: Git cannot hold both refs/heads/main and refs/heads/main/topic, and a
// branch saved with no commit must not exist. Every other ref of the seed
// stays. Git is asked about each saved name, because the disk decides which
// names are the same file.
func removeSeedRefsInTheWay(runner GitCommandRunner, destination string, metadata WorkspaceSnapshotMetadata) error {
	saved, remove := map[string]bool{}, map[string]bool{}
	for name := range metadata.Refs {
		saved[name] = true
	}
	heads := []SnapshotHead{metadata.Head}
	for _, tree := range metadata.Worktrees {
		heads = append(heads, tree.Head)
	}
	for _, head := range heads {
		if head.Kind == core.SnapshotHeadBranch && head.Commit == "" {
			saved[head.Name], remove[head.Name] = true, true
		}
	}
	for name := range saved {
		for directory := range refDirectories(name) {
			remove[directory] = true
		}
	}
	listed, err := gitBytes(runner, destination, []string{"for-each-ref", "--format=%(refname)"}, nil, "list the seed's refs")
	if err != nil {
		return err
	}
	for line := range bytes.Lines(listed) {
		name := string(bytes.TrimSuffix(line, []byte("\n")))
		for directory := range refDirectories(name) {
			if saved[directory] {
				remove[name] = true
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(remove)) {
		existing, err := runGit(runner, destination, []string{"show-ref", "--verify", "--quiet", name}, nil)
		if err != nil {
			return err
		}
		switch existing.Status {
		case 0:
		case 1:
			continue
		default:
			return gitFailure("look for a clone ref in the way of a saved one", &existing)
		}
		if _, err := gitText(runner, destination, []string{"update-ref", "--no-deref", "-d", name}); err != nil {
			return err
		}
	}
	return nil
}

// seedOriginTrackingRefs is an `update-ref --stdin` transaction that deletes
// the seed origin's tracking refs, the refs the restored checkout, whose
// configuration differs only in origin's URLs, would read as origin's
// (#3326):
//
//   - every ref under `refs/remotes/origin/`, symbolic or not, whether or not
//     origin's refspecs still map it;
//   - elsewhere under `refs/remotes/`, a ref that origin's refspecs map, unless
//     it is symbolic: a fetch writes no symbolic ref;
//   - origin's cached HEAD, `refs/remotes/origin/HEAD`, even when it dangles,
//     which for-each-ref does not list.
//
// Ref names stay the bytes Git printed, as none needs to be UTF-8.
func seedOriginTrackingRefs(runner GitCommandRunner, destination string) ([]byte, error) {
	const cachedHead = "refs/remotes/origin/HEAD"
	specs, err := ReadFetchRefspecs(runner, destination)
	if err != nil {
		return nil, err
	}
	head, err := runGit(runner, destination, []string{"symbolic-ref", "--quiet", cachedHead}, nil)
	if err != nil {
		return nil, err
	}
	var transaction []byte
	switch head.Status {
	case 0:
		transaction = fmt.Appendf(transaction, "delete %s\n", cachedHead)
	case 1:
	default:
		return nil, gitFailure("read the seed's cached origin HEAD", &head)
	}
	listed, err := gitBytes(runner, destination, []string{"for-each-ref", "--format=%(symref)%00%(refname)", "refs/remotes/"}, nil, "list the seed's origin tracking refs")
	if err != nil {
		return nil, err
	}
	for line := range bytes.Lines(listed) {
		symref, name, ok := bytes.Cut(bytes.TrimSuffix(line, []byte("\n")), []byte{0})
		// The cached HEAD is in the transaction already; a transaction
		// refuses two updates of one ref.
		if !ok || (string(name) == cachedHead && head.Status == 0) {
			continue
		}
		if strings.HasPrefix(string(name), "refs/remotes/origin/") ||
			(len(symref) == 0 && len(core.FetchRefspecSources(specs["origin"], string(name))) > 0) {
			transaction = fmt.Appendf(transaction, "delete %s\n", name)
		}
	}
	return transaction, nil
}

// refDirectories yields the directories a ref's name lies in that could be refs
// themselves, longest first: refs/heads/a for refs/heads/a/b.
func refDirectories(name string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for index := strings.LastIndexByte(name, '/'); strings.Count(name[:max(index, 0)], "/") > 1; index = strings.LastIndexByte(name[:index], '/') {
			if !yield(name[:index]) {
				return
			}
		}
	}
}

// installSnapshotPack copies the pack into the destination's object store
// under its trailer hash and indexes it.
func installSnapshotPack(runner GitCommandRunner, objectFormat string, pack string, destination string) error {
	directory, err := gitPath(runner, destination, "objects/pack")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return err
	}
	source, err := os.Open(pack)
	if err != nil {
		return err
	}
	defer source.Close() //nolint:errcheck // read-only handle
	hashBytes := int64(20)
	if objectFormat == "sha256" {
		hashBytes = 32
	}
	if _, err := source.Seek(-hashBytes, io.SeekEnd); err != nil {
		return err
	}
	trailer := make([]byte, hashBytes)
	if _, err := io.ReadFull(source, trailer); err != nil {
		return err
	}
	installed := gitJoin(directory, "pack-"+hex.EncodeToString(trailer)+".pack")
	if err := snapshotCopyFile(pack, installed); err != nil {
		return err
	}
	output, err := runner.Run(destination, &GitCommand{Arguments: []string{"index-pack", installed}})
	if err != nil {
		return err
	}
	if output.Status != 0 {
		return gitFailure("import snapshot pack", &output)
	}
	return nil
}

// RepairWorkspaceSnapshot relinks the recorded worktrees after publication.
// For an in-place restore, from and destination are the same.
func RepairWorkspaceSnapshot(runner GitCommandRunner, snapshot WorkspaceSnapshot, from, destination string) error {
	var paths []string
	for _, tree := range snapshot.Metadata.Worktrees {
		if err := validateWorktreeRelativePath(tree.RelativePath); err != nil {
			return err
		}
		paths = append(paths, tree.RelativePath)
	}
	return RelinkWorktrees(runner, destination, from, destination, paths)
}

// storeStash adds commit to the top of refs/stash with message, as
// `git stash store -m` does. It uses update-ref because from Git 2.43 on
// do_store_stash in builtin/stash.c writes the 65-byte hex name of a SHA-256
// commit into a 64-byte buffer (#3049).
func storeStash(runner GitCommandRunner, checkout, commit, message string) error {
	// update-ref stores any object, and a stash ref that names no commit
	// hides every entry from `git stash list`. A stash reflog can hold an
	// ordinary commit (from a manual update-ref); Git lists it, so it stays.
	if !core.IsObjectID(commit) {
		return fmt.Errorf("saved stash entry %q is not an object ID", commit)
	}
	named, err := namesCommit(runner, checkout, commit)
	if err != nil {
		return err
	}
	if !named {
		return fmt.Errorf("saved stash entry %s is missing or is not a commit", commit)
	}
	// update-ref writes no reflog entry when the ref already names commit, so
	// a repeated entry first moves the ref to a new commit whose parent is
	// commit, which therefore differs from it. Removing that move's reflog
	// entry afterwards keeps repeated entries and their messages. A store that
	// stops between the moves leaves one extra entry on top; the move is to a
	// commit because Git lists no entry while refs/stash names anything else.
	current, err := runGit(runner, checkout, []string{"rev-parse", "--verify", "--quiet", "refs/stash"}, nil)
	if err != nil {
		return err
	}
	repeated := false
	switch current.Status {
	case 0:
		text, err := gitDecodeUTF8(current.Stdout)
		if err != nil {
			return err
		}
		repeated = strings.TrimSpace(text) == commit
	case 1:
	default:
		return gitFailure("read current stash ref", &current)
	}
	if repeated {
		const unfinished = "Mjolnir: unfinished stash restore, not a stash"
		output, err := gitSuccess(runner, checkout, &GitCommand{
			Arguments: []string{"commit-tree", commit + "^{tree}", "-p", commit, "-m", unfinished},
			Env:       syntheticGitCommitIdentity(),
		}, "write the commit a repeated stash entry moves through")
		if err != nil {
			return err
		}
		hop, err := trimOutput(output, "decode the commit a repeated stash entry moves through")
		if err != nil {
			return err
		}
		if _, err := gitSuccess(runner, checkout, &GitCommand{
			Arguments: []string{"update-ref", "-m", unfinished, "refs/stash", hop},
			Env:       syntheticGitIdentity(),
		}, "move refs/stash off a repeated entry"); err != nil {
			return err
		}
	}
	// update-ref refuses -m "", and without -m it records the empty message
	// that `git stash store -m ""` does.
	arguments := []string{"update-ref", "--create-reflog"}
	if message != "" {
		arguments = append(arguments, "-m", message)
	}
	output, err := runner.Run(checkout, &GitCommand{
		Arguments: append(arguments, "refs/stash", commit),
		Env:       syntheticGitIdentity(),
	})
	if err != nil {
		return err
	}
	if output.Status != 0 {
		return gitFailure("restore saved stash", &output)
	}
	if repeated {
		if _, err := gitText(runner, checkout, []string{"reflog", "delete", "--rewrite", "refs/stash@{1}"}); err != nil {
			return err
		}
	}
	return nil
}

// namesCommit is whether oid is the ID of a commit in checkout: the stash
// entries restore can store and `git stash list` can show.
func namesCommit(runner GitCommandRunner, checkout, oid string) (bool, error) {
	named, err := runGit(runner, checkout, []string{"rev-parse", "--verify", "--quiet", oid + "^{commit}"}, nil)
	if err != nil {
		return false, err
	}
	return named.Status == 0 && strings.TrimSpace(string(named.Stdout)) == oid, nil
}

// isStashCommit is whether commit is the object ID of a stash: it holds the
// index as its second parent, and `git stash` refuses a commit without one.
func isStashCommit(runner GitCommandRunner, checkout, commit string) (bool, error) {
	if !core.IsObjectID(commit) {
		return false, nil
	}
	found, err := runGit(runner, checkout, []string{"rev-parse", "--verify", "--quiet", commit + "^2^{commit}"}, nil)
	if err != nil {
		return false, err
	}
	return found.Status == 0, nil
}

func missingTips(runner GitCommandRunner, checkout string, tips []string) ([]string, error) {
	return tipsOfType(runner, checkout, tips, "missing")
}

// tipsOfType selects the object IDs for which cat-file reports kind.
func tipsOfType(runner GitCommandRunner, checkout string, tips []string, kind string) ([]string, error) {
	if len(tips) == 0 {
		return []string{}, nil
	}
	output, err := runner.Run(checkout, &GitCommand{
		Arguments: []string{"cat-file", "--batch-check=%(objectname) %(objecttype)"},
		Stdin:     []byte(strings.Join(tips, "\n") + "\n"),
	})
	if err != nil {
		return nil, err
	}
	if output.Status != 0 {
		return nil, gitFailure("check saved snapshot tips", &output)
	}
	text, err := gitDecodeUTF8(output.Stdout)
	if err != nil {
		return nil, err
	}
	selected := []string{}
	for _, line := range gitLines(text) {
		if oid, ok := strings.CutSuffix(line, " "+kind); ok {
			selected = append(selected, oid)
		}
	}
	return selected, nil
}

// ---- helpers ----

func snapshotNonNil[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

func snapshotNonNilMap[K comparable, V any](entries map[K]V) map[K]V {
	if entries == nil {
		return map[K]V{}
	}
	return entries
}

// snapshotMarshal encodes as serde_json does: no HTML escaping.
func snapshotMarshal(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// snapshotJoinObjects joins two encoded JSON objects into one, members in
// order, as serde writes a struct with a flattened field.
func snapshotJoinObjects(first []byte, second []byte) []byte {
	first = bytes.TrimSuffix(bytes.TrimSpace(first), []byte("}"))
	second = bytes.TrimPrefix(bytes.TrimSpace(second), []byte("{"))
	if bytes.HasSuffix(first, []byte("{")) {
		return append(first, second...)
	}
	if bytes.HasPrefix(second, []byte("}")) {
		return append(first, second...)
	}
	return append(append(first, ','), second...)
}

// snapshotExternalTag splits an externally tagged enum value: a bare string
// is a unit variant, an object with one member is the variant and its body.
func snapshotExternalTag(data []byte) (string, json.RawMessage, error) {
	var unit string
	if err := json.Unmarshal(data, &unit); err == nil {
		return unit, nil, nil
	}
	members, err := checkpointObject(data)
	if err != nil {
		return "", nil, err
	}
	if len(members) != 1 {
		return "", nil, errors.New("invalid type: map, expected an externally tagged enum with one variant")
	}
	for tag, body := range members {
		return tag, body, nil
	}
	return "", nil, nil
}

// snapshotNonEmptyFields splits data at separator and drops empty fields.
func snapshotNonEmptyFields(data []byte, separator byte) [][]byte {
	var fields [][]byte
	for _, field := range bytes.Split(data, []byte{separator}) {
		if len(field) > 0 {
			fields = append(fields, field)
		}
	}
	return fields
}

func snapshotIsAbsolute(path string) bool { return filepath.IsAbs(path) }

func snapshotValidUTF8(text string) bool {
	_, err := gitDecodeUTF8([]byte(text))
	return err == nil
}

// snapshotPushComponent is PathBuf::push of one component's text.
func snapshotPushComponent(prefix string, component checkpointComponent) string {
	if component.kind == checkpointComponentRootDir {
		return prefix + component.text
	}
	return gitJoin(prefix, component.text)
}

// snapshotPercentDecode is percent_encoding::percent_decode_str: `%XX`
// becomes its byte, and anything else, including a malformed escape, is
// kept as is.
func snapshotPercentDecode(text string) []byte {
	decoded := make([]byte, 0, len(text))
	for index := 0; index < len(text); index++ {
		if text[index] == '%' && index+2 < len(text) {
			high, highOK := snapshotHexValue(text[index+1])
			low, lowOK := snapshotHexValue(text[index+2])
			if highOK && lowOK {
				decoded = append(decoded, high<<4|low)
				index += 2
				continue
			}
		}
		decoded = append(decoded, text[index])
	}
	return decoded
}

func snapshotHexValue(character byte) (byte, bool) {
	switch {
	case character >= '0' && character <= '9':
		return character - '0', true
	case character >= 'a' && character <= 'f':
		return character - 'a' + 10, true
	case character >= 'A' && character <= 'F':
		return character - 'A' + 10, true
	}
	return 0, false
}

// snapshotCopyFile is fs::copy: the contents and permissions of source,
// written over destination.
func snapshotCopyFile(source string, destination string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close() //nolint:errcheck // read-only handle
	_, err = snapshotCopyOpenFile(context.Background(), input, destination)
	return err
}

func snapshotCopyOpenFile(ctx context.Context, input *os.File, destination string) (fs.FileInfo, error) {
	info, err := input.Stat()
	if err != nil {
		return nil, err
	}
	output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(output, core.LiveSyncReader(ctx, input)); err != nil {
		output.Close() //nolint:errcheck // already failing; the earlier error is reported
		return nil, err
	}
	if err := output.Close(); err != nil {
		return nil, err
	}
	return info, os.Chmod(destination, info.Mode().Perm())
}

// MovedWorktree is one external worktree moved inside its clone.
type MovedWorktree struct {
	From string
	To   string
}

// SafeBlockerResolution is what ResolveSafeSuspendBlockers changed.
type SafeBlockerResolution struct {
	ClearedHiddenPaths []string
	MovedWorktrees     []MovedWorktree
	SkippedWorktrees   []string
}

// sparseCheckoutEnabled reports whether index's checkout is sparse.
func sparseCheckoutEnabled(runner GitCommandRunner, index string) (bool, error) {
	output, err := runner.Run(index, &GitCommand{Arguments: []string{"config", "--bool", "--get", "core.sparseCheckout"}})
	if err != nil {
		return false, err
	}
	switch output.Status {
	case 0:
		return strings.TrimSpace(core.LossyUTF8(output.Stdout)) == "true", nil
	case 1:
		return false, nil
	}
	return false, gitFailure("read sparse checkout configuration", &output)
}

// ResolveSafeSuspendBlockers repairs only what loses nothing: it clears
// skip-worktree and assume-unchanged bits in the main, linked-worktree and
// initialized-submodule indexes. A worktree capture cannot carry is reported
// as skipped, never moved.
func ResolveSafeSuspendBlockers(runner GitCommandRunner, repositories []RepositoryInput) (SafeBlockerResolution, error) {
	inventories, err := SessionInventory(runner, repositories)
	if err != nil {
		return SafeBlockerResolution{}, err
	}
	var result SafeBlockerResolution
	if err := eachRepository(repositories, func(input RepositoryInput) error {
		inventory := inventories[input.ID]
		root, err := core.Canonicalize(input.Checkout)
		if err != nil {
			return err
		}
		type checkoutInventory struct {
			path      string
			relative  string
			inventory WorkspaceInventory
		}
		checkouts := []checkoutInventory{{root, "", inventory}}
		for _, nested := range inventory.Worktrees {
			checkouts = append(checkouts, checkoutInventory{nested.Inventory.sourceDirectory, nested.Path, nested.Inventory})
		}
		for _, checkout := range checkouts {
			modules, err := inspectSnapshotSubmodules(runner, checkout.path, checkout.inventory.Checkout, nil, false)
			if err != nil {
				return inNestedCheckout(checkout.relative, err)
			}
			indexes := []checkoutInventory{checkout}
			for _, module := range modules.initialized {
				indexes = append(indexes, checkoutInventory{path: core.Join(checkout.path, module.Path), relative: nestedCheckoutKey(CheckoutKey{CheckoutPath: checkout.relative}, module.Path).CheckoutPath})
			}
			for _, index := range indexes {
				cleared, err := clearHiddenIndexFlags(runner, index.path)
				if err != nil {
					return inNestedCheckout(index.relative, err)
				}
				result.ClearedHiddenPaths = append(result.ClearedHiddenPaths, cleared...)
			}
		}
		if inventory.Raw {
			return nil
		}
		for _, entry := range inventory.UnrepresentedWorktrees {
			tree := entry.Value
			reason := "cannot move inside clone"
			if tree.Locked {
				reason = "locked"
			}
			result.SkippedWorktrees = append(result.SkippedWorktrees, fmt.Sprintf("%s (%s)", tree.Path, reason))
		}
		return nil
	}); err != nil {
		return SafeBlockerResolution{}, err
	}
	return result, nil
}

// clearHiddenIndexFlags clears the skip-worktree and assume-unchanged flags
// of the hidden tracked files present in the checkout at index, unless it is
// sparse, and returns their paths.
func clearHiddenIndexFlags(runner GitCommandRunner, index string) ([]string, error) {
	sparse, err := sparseCheckoutEnabled(runner, index)
	if err != nil {
		return nil, err
	}
	if sparse {
		return nil, nil
	}
	hidden, err := HiddenTrackedPaths(runner, index)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, path := range hidden {
		if _, err := os.Lstat(core.Join(index, path)); err == nil {
			paths = append(paths, path)
		}
	}
	// NUL stdin avoids command-line size limits and preserves
	// arbitrary Git paths.
	var stdin []byte
	for _, path := range paths {
		if runtime.GOOS != "windows" {
			// Unix paths go to Git as their raw bytes.
			stdin = append(stdin, path...)
		} else {
			slashed, err := slashPath(path)
			if err != nil {
				return nil, err
			}
			stdin = append(stdin, slashed...)
		}
		stdin = append(stdin, 0)
	}
	if len(paths) == 0 {
		return nil, nil
	}
	for _, flag := range []string{"--no-skip-worktree", "--no-assume-unchanged"} {
		output, err := runner.Run(index, &GitCommand{Arguments: []string{"update-index", flag, "-z", "--stdin"}, Stdin: slices.Clone(stdin)})
		if err != nil {
			return nil, err
		}
		if output.Status != 0 {
			return nil, gitFailure("clear hidden index flags", &output)
		}
	}
	cleared := make([]string, 0, len(paths))
	for _, path := range paths {
		cleared = append(cleared, core.Join(index, path))
	}
	return cleared, nil
}

// ResolveWorkerSuspendBlockers runs ResolveSafeSuspendBlockers for the
// repositories a worker spec names.
func ResolveWorkerSuspendBlockers(runner GitCommandRunner, spec *core.WorkerResolveBlockersSpec) (core.WorkerResolveBlockersResult, error) {
	inputs := make([]RepositoryInput, 0, len(spec.Repositories))
	for _, repo := range spec.Repositories {
		var input RepositoryInput
		var err error
		switch {
		case repo.Raw:
			input = RawSnapshotInput(repo.ID, repo.Path, nil, nil, "")
		case repo.ExcludeCommits != nil:
			input, err = CutoffSnapshotInput(repo.ID, repo.Path, nil, slices.Clone(*repo.ExcludeCommits), "")
		default:
			input, err = ManagedCloneSnapshotInput(repo.ID, repo.Path, nil, "", repo.OriginOverride)
		}
		if err != nil {
			return core.WorkerResolveBlockersResult{}, err
		}
		input.KeepDir = repo.KeepDir
		inputs = append(inputs, input)
	}
	resolved, err := ResolveSafeSuspendBlockers(runner, inputs)
	if err != nil {
		return core.WorkerResolveBlockersResult{}, err
	}
	result := core.WorkerResolveBlockersResult{
		ClearedHiddenPaths: resolved.ClearedHiddenPaths,
		SkippedWorktrees:   resolved.SkippedWorktrees,
		MovedWorktrees:     []core.MovedWorktreeSummary{},
	}
	for _, tree := range resolved.MovedWorktrees {
		result.MovedWorktrees = append(result.MovedWorktrees, core.MovedWorktreeSummary{From: tree.From, To: tree.To})
	}
	return result, nil
}
