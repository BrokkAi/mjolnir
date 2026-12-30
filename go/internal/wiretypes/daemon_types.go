// Port of the runtime-feed wire types in mj-client/src/daemon.rs.

package wiretypes

import (
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// StartupPromptOutcome is the durable terminal result for a caller-owned
// startup prompt identity. Internally tagged by "state" in snake_case.
//
//sumtype:decl
type StartupPromptOutcome interface {
	isStartupPromptOutcome()
}

type StartupPromptOutcomeAccepted struct{}

type StartupPromptOutcomeWithdrawn struct{}

type StartupPromptOutcomeRefused struct {
	EncodedDraft string `json:"encoded_draft"`
	// Reason is the refusal in English, as startup_steps.error stores it for
	// API clients, parent agents and older terminals.
	Reason string `json:"reason"`
	// Words is the refusal as a person is told it, when the daemon recorded
	// it: each reader words it in their own language (ReasonIn). It can say
	// less than Reason, which keeps every cause.
	Words *l10n.Message `json:"words,omitempty"`
}

// ReasonIn is the refusal in l's language, and Reason when no words were
// recorded.
func (v StartupPromptOutcomeRefused) ReasonIn(l l10n.Localizer) string {
	if v.Words != nil {
		return v.Words.In(l)
	}
	return v.Reason
}

func (StartupPromptOutcomeAccepted) isStartupPromptOutcome()  {}
func (StartupPromptOutcomeWithdrawn) isStartupPromptOutcome() {}
func (StartupPromptOutcomeRefused) isStartupPromptOutcome()   {}

func (StartupPromptOutcomeAccepted) MarshalJSON() ([]byte, error) {
	return DaemonInternalJSON("state", "accepted", nil)
}

func (StartupPromptOutcomeWithdrawn) MarshalJSON() ([]byte, error) {
	return DaemonInternalJSON("state", "withdrawn", nil)
}

func (v StartupPromptOutcomeRefused) MarshalJSON() ([]byte, error) {
	type plain StartupPromptOutcomeRefused
	return DaemonInternalJSON("state", "refused", plain(v))
}

// UnmarshalStartupPromptOutcomeJSON decodes a StartupPromptOutcome by its
// "state" tag.
func UnmarshalStartupPromptOutcomeJSON(data []byte) (StartupPromptOutcome, error) {
	name, err := DaemonSplitInternal(data, "state")
	if err != nil {
		return nil, err
	}
	switch name {
	case "accepted":
		return StartupPromptOutcomeAccepted{}, nil
	case "withdrawn":
		return StartupPromptOutcomeWithdrawn{}, nil
	case "refused":
		var v StartupPromptOutcomeRefused
		if err := DaemonDecodeStruct(data, &v, false); err != nil {
			return nil, err
		}
		return v, nil
	}
	return nil, DaemonUnknownVariant(name, []string{"accepted", "withdrawn", "refused"})
}

type RuntimeSessionView struct {
	// Materialized is the full queue and form bodies, for in-process
	// viewers. Terminal clients receive them through their transcript tails;
	// never serialized.
	Materialized *core.SharedSnapshot[RuntimeMaterializedSession] `json:"-"`
	// MaterializedOnly marks a retained projection for a session with no
	// relay view. Never serialized.
	MaterializedOnly bool                  `json:"-"`
	Attention        core.SessionAttention `json:"attention"`
	// PolicyConfigKeys are config selectors owned by the target permission
	// policy.
	PolicyConfigKeys  []string                                         `json:"policy_config_keys" serde:"default"`
	SessionID         string                                           `json:"session_id"`
	ProjectionOrdinal uint64                                           `json:"projection_ordinal"`
	ProjectionDigest  string                                           `json:"projection_digest"`
	Operational       *core.SharedSnapshot[core.RelayOperationalState] `json:"operational"`
	// OperationalArrivedAtMs is core.ManagedSessionSnapshot's, for in-process
	// viewers; never serialized.
	OperationalArrivedAtMs     *int64                     `json:"-"`
	LatestCredentialSyncSignal *core.CredentialSyncSignal `json:"latest_credential_sync_signal"`
	Connected                  bool                       `json:"connected"`
	Error                      *ViewError                 `json:"error"`
}

func (v RuntimeSessionView) MarshalJSON() ([]byte, error) {
	type plain RuntimeSessionView
	return DaemonMarshalStruct(plain(v))
}

func (v *RuntimeSessionView) UnmarshalJSON(data []byte) error {
	type plain RuntimeSessionView
	return DaemonDecodeStruct(data, (*plain)(v), true)
}

// RuntimeMaterializedSession is the part of a session's projection an
// in-process viewer reads from the runtime feed.
type RuntimeMaterializedSession struct {
	Execution           core.MaterializedExecutionState
	LastActivityAtMs    *int64
	LastMessageAtMs     *int64
	QueuedPrompts       []core.QueuedPrompt
	PendingElicitations []core.ElicitationRequest
}

// RuntimeNotice is something the daemon did on its own that a surface should
// report once.
//
// Background work has no lifecycle entry to hang a message on, so notices
// travel with the snapshot and carry an id: a surface reports the ones newer
// than the last it saw and nothing else, however often it polls. Every
// daemon numbers its notices from one, so an id compares only within the
// daemon incarnation that published it (RuntimeNoticeCursor).
type RuntimeNotice struct {
	ID        uint64 `json:"id"`
	SessionID string `json:"session_id"`
	// Text is the notice in English, which an older client and the log read.
	Text string `json:"text"`
	// Words is Text in pieces, when the daemon made it in pieces: each
	// delivery words it in the language of the client it goes to (In). It is
	// not on the wire; a pointer, so notices stay comparable.
	Words *l10n.Message `json:"-"`
}

// In is the notice with its text in l's language.
func (n RuntimeNotice) In(l l10n.Localizer) RuntimeNotice {
	if n.Words != nil {
		n.Text = n.Words.In(l)
	}
	return n
}

// NoticesIn is notices worded in l's language; notices itself when none was
// made in pieces.
func NoticesIn(notices []RuntimeNotice, l l10n.Localizer) []RuntimeNotice {
	if !slices.ContainsFunc(notices, func(n RuntimeNotice) bool { return n.Words != nil }) {
		return notices
	}
	worded := make([]RuntimeNotice, len(notices))
	for i, notice := range notices {
		worded[i] = notice.In(l)
	}
	return worded
}

// StartupDiagnostic is a warning the daemon found while it started, before
// any client could attach. Every snapshot of that daemon carries it, so a
// surface that attaches later still reports it (#2870).
type StartupDiagnostic struct {
	// Text is the warning in English, which an older client and the log read.
	Text string `json:"text"`
	// Words is Text in pieces, worded for each client as RuntimeNotice.Words
	// is. Not on the wire.
	Words *l10n.Message `json:"-"`
}

// In is the diagnostic with its text in l's language.
func (d StartupDiagnostic) In(l l10n.Localizer) StartupDiagnostic {
	if d.Words != nil {
		d.Text = d.Words.In(l)
	}
	return d
}

// RuntimeNoticeCursor is the newest notice a surface has reported, or the
// newest present when it attached, which it must not replay, and how many of
// that daemon's startup diagnostics it has reported.
type RuntimeNoticeCursor struct {
	incarnation string
	id          uint64
	diagnosed   int
}

// RuntimeNoticeCursorAfter starts after every notice incarnation has already
// published.
func RuntimeNoticeCursorAfter(incarnation string, notices []RuntimeNotice) RuntimeNoticeCursor {
	cursor := RuntimeNoticeCursor{incarnation: incarnation}
	cursor.TakeNew(incarnation, notices)
	return cursor
}

// TakeNew is the notices incarnation published that are not yet reported,
// in order, advancing past them.
//
// A notice from another incarnation is new whatever its id: the daemon that
// published it started counting from one again.
func (c *RuntimeNoticeCursor) TakeNew(incarnation string, notices []RuntimeNotice) []RuntimeNotice {
	if incarnation != c.incarnation {
		*c = RuntimeNoticeCursor{incarnation: incarnation}
	}
	var fresh []RuntimeNotice
	for _, notice := range notices {
		if notice.ID > c.id {
			fresh = append(fresh, notice)
		}
	}
	for _, notice := range fresh {
		c.id = max(c.id, notice.ID)
	}
	return fresh
}

// TakeStartupDiagnostics is the startup diagnostics incarnation published
// that are not yet reported, advancing past them. A daemon only adds to its
// list, so each is reported once. Unlike notices, attaching does not pass
// them: they hold for as long as that daemon runs.
func (c *RuntimeNoticeCursor) TakeStartupDiagnostics(incarnation string, diagnostics []StartupDiagnostic) []StartupDiagnostic {
	if incarnation != c.incarnation {
		*c = RuntimeNoticeCursor{incarnation: incarnation}
	}
	if len(diagnostics) <= c.diagnosed {
		return nil
	}
	fresh := diagnostics[c.diagnosed:]
	c.diagnosed = len(diagnostics)
	return fresh
}

// Reported says whether notice, published by incarnation, is one the cursor
// has passed.
func (c RuntimeNoticeCursor) Reported(incarnation string, notice RuntimeNotice) bool {
	return incarnation == c.incarnation && notice.ID <= c.id
}

func (v RuntimeNotice) MarshalJSON() ([]byte, error) {
	type plain RuntimeNotice
	return DaemonMarshalStruct(plain(v))
}

func (v *RuntimeNotice) UnmarshalJSON(data []byte) error {
	type plain RuntimeNotice
	return DaemonDecodeStruct(data, (*plain)(v), true)
}

type RuntimeLifecycleKind string

const (
	RuntimeLifecycleKindCreate         RuntimeLifecycleKind = "create"
	RuntimeLifecycleKindSuspend        RuntimeLifecycleKind = "suspend"
	RuntimeLifecycleKindResume         RuntimeLifecycleKind = "resume"
	RuntimeLifecycleKindMove           RuntimeLifecycleKind = "move"
	RuntimeLifecycleKindDestroyStopped RuntimeLifecycleKind = "destroy_stopped"
	RuntimeLifecycleKindForceDestroy   RuntimeLifecycleKind = "force_destroy"
	// RuntimeLifecycleKindStopSubagent is a sub-agent stopped and removed
	// because its parent is being suspended. The same teardown as
	// ForceDestroy, which surfaces call a stop, as the suspend does.
	RuntimeLifecycleKindStopSubagent RuntimeLifecycleKind = "stop_subagent"
	RuntimeLifecycleKindCleanup      RuntimeLifecycleKind = "cleanup"
)

func (k *RuntimeLifecycleKind) UnmarshalText(text []byte) error {
	switch value := RuntimeLifecycleKind(text); value {
	case RuntimeLifecycleKindCreate, RuntimeLifecycleKindSuspend, RuntimeLifecycleKindResume,
		RuntimeLifecycleKindMove, RuntimeLifecycleKindDestroyStopped,
		RuntimeLifecycleKindForceDestroy, RuntimeLifecycleKindStopSubagent, RuntimeLifecycleKindCleanup:
		*k = value
		return nil
	}
	return DaemonUnknownVariant(string(text), []string{"create", "suspend", "resume", "move",
		"destroy_stopped", "force_destroy", "stop_subagent", "cleanup"})
}

type RuntimeLifecycleView struct {
	OperationID           string                                    `json:"operation_id"`
	MoveOperationID       *string                                   `json:"move_operation_id" serde:"default"`
	Cancellable           bool                                      `json:"cancellable"`
	SessionID             string                                    `json:"session_id"`
	Kind                  RuntimeLifecycleKind                      `json:"kind"`
	StartedAtEpochSeconds uint64                                    `json:"started_at_epoch_seconds"`
	ActiveStages          []DaemonPair[core.ProvisionStage, uint64] `json:"active_stages"`
	ResumeDestination     *[2]string                                `json:"resume_destination"`
	Notice                *string                                   `json:"notice"`
	Words                 *l10n.Message                             `json:"-"`
}

func (v RuntimeLifecycleView) MarshalJSON() ([]byte, error) {
	type plain RuntimeLifecycleView
	return DaemonMarshalStruct(plain(v))
}

func (v *RuntimeLifecycleView) UnmarshalJSON(data []byte) error {
	type plain RuntimeLifecycleView
	return DaemonDecodeStruct(data, (*plain)(v), true)
}

// StartupPromptIdentityConflict: an existing startup ID belongs to another
// immutable request. Its original work may already be accepted, so this never
// proves that work was refused.
type StartupPromptIdentityConflict struct{}

func (StartupPromptIdentityConflict) Error() string {
	return "startup command ID was reused with a different payload"
}

// ViewErrorKind is the kind of a ViewError.
type ViewErrorKind string

const (
	ViewErrorKindUnreachable         ViewErrorKind = "unreachable"
	ViewErrorKindTargetMissing       ViewErrorKind = "target_missing"
	ViewErrorKindProjectionIntegrity ViewErrorKind = "projection_integrity"
	// ViewErrorKindUnverifiedEvents: the worker answered, but events it
	// sent failed the daemon's digest-chain verification. The worker is
	// alive; its history is not verifiable here.
	ViewErrorKindUnverifiedEvents ViewErrorKind = "unverified_events"
	// ViewErrorKindStoreFailed: the daemon could not use its own store, so the
	// view is not current and, like every view with an error, not connected.
	// That says nothing about the worker, which the daemon may still be
	// attached to.
	ViewErrorKindStoreFailed ViewErrorKind = "store_failed"
)

// ViewError is why a session view is not live. Rust's enum (Unreachable,
// TargetMissing, ProjectionIntegrity, each carrying a detail string) is a
// single struct here, adjacently tagged by "kind" with the detail under
// "detail", in snake_case.
type ViewError struct {
	Kind    ViewErrorKind
	Message string
	Words   *l10n.Message `json:"-"`
}

// In words the detail for one reader, preserving the shared view.
func (e ViewError) In(l l10n.Localizer) ViewError {
	if e.Words != nil {
		e.Message = e.Words.In(l)
	}
	return e
}

// Detail is the error's detail text.
func (e ViewError) Detail() string { return e.Message }

func (e ViewError) MarshalJSON() ([]byte, error) {
	body, err := DaemonMarshalJSON(e.Message)
	if err != nil {
		return nil, err
	}
	return DaemonAdjacentJSON("kind", "detail", string(e.Kind), body)
}

func (e *ViewError) UnmarshalJSON(data []byte) error {
	name, body, err := DaemonSplitAdjacent(data, "kind", "detail")
	if err != nil {
		return err
	}
	switch kind := ViewErrorKind(name); kind {
	case ViewErrorKindUnreachable, ViewErrorKindTargetMissing, ViewErrorKindProjectionIntegrity, ViewErrorKindUnverifiedEvents, ViewErrorKindStoreFailed:
		var message string
		if err := DaemonDecodeRequired(body, "detail", &message); err != nil {
			return err
		}
		*e = ViewError{Kind: kind, Message: message}
		return nil
	}
	return DaemonUnknownVariant(name, []string{"unreachable", "target_missing", "projection_integrity", "unverified_events", "store_failed"})
}
