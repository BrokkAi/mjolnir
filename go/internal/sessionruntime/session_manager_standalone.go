// Port of mj-session-runtime/src/session_manager/standalone.rs.

package sessionruntime

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	acpunstable "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// GuardianStage1VerdictKind says which verdict the stage 1 classifier gave.
type GuardianStage1VerdictKind int

const (
	GuardianStage1VerdictKindScored GuardianStage1VerdictKind = iota
	GuardianStage1VerdictKindEscalated
	GuardianStage1VerdictKindOverflow
	GuardianStage1VerdictKindUnavailable
)

// GuardianStage1Verdict is the stage 1 classifier's verdict: a kind with the
// data that kind carries.
type GuardianStage1Verdict struct {
	Kind GuardianStage1VerdictKind
	// UnsafeProb, Tokens and ElapsedMs are the Scored data; Tokens is also
	// the Overflow data.
	UnsafeProb float64
	Tokens     int
	ElapsedMs  uint64
	// Escalated is the Escalated data.
	Escalated core.WolfStage1SkipReason
	// Reason is the Unavailable data.
	Reason string
}

// GuardianStatsRecorder records one guardian review in the daemon's stats.
type GuardianStatsRecorder func(record core.GuardianReviewRecord)

// HistoryExecutor runs one worker-originated history request. The daemon
// supplies it (sessionwiki.HistoryExecute), so this package does not import the
// session index and edits there do not rebuild it.
type HistoryExecutor func(ctx context.Context, request core.HistoryRequest, callerSessionID *string, peerProtocol uint32) core.HistoryResult

// GuardianReadActor is what an actor's read syncs worker-originated work
// through: the stage 1 classifier and stats recorder for guardian reviews
// (either may be absent) and the history executor (nil serves no history).
//
// Classifier and Recorder are the session manager's install-once slots, not
// copies of what they held when the read began. A read asks them once the
// worker's guardian requests are in hand, so a request the worker queued
// after a classifier or recorder was installed is always reviewed with it.
// A copy taken before the read was sent could predate both the installation
// and the request.
type GuardianReadActor struct {
	Classifier *async.OnceLock[GuardianStage1]
	Recorder   *async.OnceLock[GuardianStatsRecorder]
	History    HistoryExecutor
}

// guardianReview is the classifier and recorder installed now; either is nil
// when none is.
func (a *GuardianReadActor) guardianReview() (GuardianStage1, GuardianStatsRecorder) {
	var classifier GuardianStage1
	var recorder GuardianStatsRecorder
	if a == nil {
		return classifier, recorder
	}
	if a.Classifier != nil {
		classifier, _ = a.Classifier.Get()
	}
	if a.Recorder != nil {
		recorder, _ = a.Recorder.Get()
	}
	return classifier, recorder
}

// GuardianStage1 classifies a guardian review request before the utility
// model runs.
type GuardianStage1 interface {
	Classify(ctx context.Context, request *core.GuardianReviewRequest) GuardianStage1Verdict
}

// ackGCRetryInterval is how often an acknowledge retries worker journal GC
// after transient failures, even when the projection watermark has not
// changed (mj-worker relay/requests.rs).
const ackGCRetryInterval = 60 * time.Second

// nextConnectionGenerationCounter identifies one fresh relay connection in
// this process. A session actor publishes it with its view so the daemon can
// tell a genuine reconnect from a returned or re-synced connection.
var nextConnectionGenerationCounter uint64

func turnSettledInPage(events []core.RelayEvent, appliedOrdinal uint64) bool {
	return slices.ContainsFunc(events, func(event core.RelayEvent) bool {
		if event.Ordinal <= appliedOrdinal {
			return false
		}
		switch observation := event.Observation.(type) {
		case core.RelayObservationHarnessTurnSettled:
			return true
		case core.RelayObservationCommandCompleted:
			_, prompt := observation.Outcome.(core.RelayCommandOutcomePrompt)
			return prompt
		default:
			return false
		}
	})
}

func nextConnectionGeneration() uint64 {
	// fetch_add(1).wrapping_add(1).max(1): the counter wraps like a u64.
	return max(atomic.AddUint64(&nextConnectionGenerationCounter, 1), 1)
}

// StandaloneSession is a session actor's relay connection with the
// projection it applies. Exactly one goroutine owns it at a time: the actor,
// or the lease holder it was handed to. None of its fields is shared.
//
// Rust drops it when the connection is retired, which aborts its history and
// guardian jobs, stops its queue observer and closes its relay client; Go
// callers call Close.
type StandaloneSession struct {
	lastAckSent *time.Time
	// connectionGeneration is strictly increasing per fresh connection; see
	// nextConnectionGeneration.
	connectionGeneration       uint64
	projectionGeneration       uint64
	Client                     *RelayClient
	Materialized               core.MaterializedSession
	Window                     core.ProjectionWindow
	Operational                core.SharedSnapshot[core.RelayOperationalState]
	LatestCredentialSyncSignal *core.CredentialSyncSignal
	ProjectMemory              *sessiontypes.ProjectMemorySyncTarget
	memorySyncTrigger          bool
	memoryMetaCache            *core.CanonicalMemoryMetaCache
	liveSyncTrigger            *string
	SubagentRequests           core.SharedSnapshot[[]core.SubagentToolRequest]
	SubagentCompletions        core.SharedSnapshot[[]core.SubagentCompletion]
	// SubagentPeerAccepted: requests a colocated target worker already
	// accepted, from the queue page.
	SubagentPeerAccepted     core.SharedSnapshot[map[string]struct{}]
	subagentQueue            *SubagentQueueObserver
	subagentQueueError       *string
	historyJobs              *async.JoinSet[core.HistoryResult]
	historyExecute           HistoryExecutor
	operatorPresenceRevision *uint64
	historyActive            map[string]async.AbortHandle
	// historyFailed holds request IDs whose history task panicked. They are
	// not retried while the worker still lists them; once it drops a request,
	// the marker is cleared so a later request with the same ID can run.
	historyFailed  map[string]struct{}
	guardianJobs   *async.JoinSet[core.GuardianReviewResult]
	guardianActive map[string]struct{}
	// unpublished: a sync left state here that the actor's tick has not
	// published. Any caller can sync, and most do not publish, so a sync that
	// finds nothing new does not mean watchers have seen the last one.
	unpublished bool
	// clock is the worker's clock as the last catch-up measured it.
	clock core.WorkerClock
	// operationalArrivedAtMs belongs to Operational and is replaced with it. See
	// core.ManagedSessionSnapshot.OperationalArrivedAtMs.
	operationalArrivedAtMs *int64
	// lifetime is the context of what this connection starts (history and
	// guardian jobs, the queue observer); Close cancels it.
	lifetime       context.Context
	cancelLifetime context.CancelFunc
}

// ConnectionActivity is what wait_for_activity woke for: a sealed interface
// over ConnectionActivityRelayChanged and ConnectionActivityGuardianCompleted.
//
//sumtype:decl
type ConnectionActivity interface{ isConnectionActivity() }

// ConnectionActivityRelayChanged: the worker reported a change.
type ConnectionActivityRelayChanged struct {
	Guardian bool
	Refs     bool
}

// ConnectionActivityGuardianCompleted: a guardian review finished (or its task
// failed, in which case Result.Err is set).
type ConnectionActivityGuardianCompleted struct {
	Result async.JoinResult[core.GuardianReviewResult]
}

func (ConnectionActivityRelayChanged) isConnectionActivity()      {}
func (ConnectionActivityGuardianCompleted) isConnectionActivity() {}

func (s *StandaloneSession) checkProjectionGeneration(durableGeneration uint64) error {
	if durableGeneration != s.projectionGeneration {
		return &store.ProjectionSupersededError{
			SessionID:          s.Materialized.SessionID,
			ExpectedGeneration: s.projectionGeneration,
			DurableGeneration:  durableGeneration,
		}
	}
	return nil
}

// ConnectionGeneration is the identity of this fresh connection. Every view
// published for it carries the same value until a new connection replaces it.
func (s *StandaloneSession) ConnectionGeneration() uint64 { return s.connectionGeneration }

// Close retires the connection as dropping it does in Rust: it aborts the
// history and guardian jobs, stops the queue observer's task and closes the
// relay client. The owner calls it once, when it lets the connection go.
func (s *StandaloneSession) Close() {
	if s.cancelLifetime != nil {
		s.cancelLifetime()
	}
	s.historyJobs.AbortAll()
	s.guardianJobs.AbortAll()
	if s.subagentQueue != nil {
		s.subagentQueue.Close()
		s.subagentQueue = nil
	}
	s.Client.Close()
}

func (s *StandaloneSession) CPUUsage(ctx context.Context) (*core.SessionCpuUsage, error) {
	return s.Client.CPUUsage(ctx)
}

// SetHistoryExecutor makes this connection serve the worker's history
// requests. Without one it leaves them unclaimed for a connection that has one.
func (s *StandaloneSession) SetHistoryExecutor(execute HistoryExecutor) {
	s.historyExecute = execute
}

func (s *StandaloneSession) SetProjectMemoryTarget(target *sessiontypes.ProjectMemorySyncTarget) {
	s.ProjectMemory = target
}

func ConnectStandaloneSession(ctx context.Context, target *sessiontypes.RelaySessionTarget) (*StandaloneSession, error) {
	return connectStandaloneInner(ctx, target, nil, nil)
}

// reportWorkerCrashPages processes an already-read page and subsequent pages.
func reportWorkerCrashPages(ctx context.Context, client *RelayClient, sessionID string, found core.RelayResponsePayloadCrashReports) error {
	for len(found.Reports) != 0 {
		attempts := make([]string, 0, len(found.Reports))
		samples := make(map[string]string, len(found.Reports))
		for _, report := range found.Reports {
			if err := ctx.Err(); err != nil {
				return err
			}
			decision := telemetry.StartDecision()
			if decision.Unavailable {
				continue
			}
			if event, destination, ok := telemetry.WorkerCrashEvent(ctx, report, decision, workerstaging.OpenPinnedWorker); ok {
				if err := telemetry.WriteActive(ctx, event, destination); err != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					continue
				}
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			attempts = append(attempts, report.Attempt)
			samples[report.Attempt] = report.Sample
		}
		cursor := found.Reports[len(found.Reports)-1].Attempt
		if len(attempts) != 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			// Sending the acknowledgement commits retirement; finish its bounded reply
			// even if this task is superseded, so every acknowledged crash is logged.
			acknowledged, err := client.CrashReports(context.WithoutCancel(ctx), attempts, "")
			if err != nil {
				return err
			}
			for _, id := range acknowledged.Acknowledged {
				if sample, ok := samples[id]; ok {
					category, _ := telemetry.CrashCategory([]byte(sample))
					slog.Error("session worker crashed", slog.String("session_id", sessionID), slog.String("category", category), telemetry.DoNotReport())
				}
			}
		}
		var err error
		found, err = client.CrashReports(ctx, []string{}, cursor)
		if err != nil {
			return err
		}
	}
	return nil
}

func connectStandaloneInner(ctx context.Context, target *sessiontypes.RelaySessionTarget, prepared *RelayClient, baseline *core.LiveSessionBaseline) (*StandaloneSession, error) {
	sessionID := target.SessionID
	expectedGeneration, err := relayBlocking(ctx, "projection generation read task failed", func() (uint64, error) {
		generation, present, err := store.ReadProjectionGenerationIfPresent(sessionID)
		if err != nil || !present {
			return 0, err
		}
		return generation, nil
	})
	if err != nil {
		return nil, err
	}
	// Reach the worker before reading the projection. A stored session can
	// be tens of megabytes, and the reconnect loop would otherwise pay that
	// whole synchronous read on every attempt against a worker that is down.
	client := prepared
	if client == nil {
		client, err = ConnectRelayClient(ctx, &target.Spec, target.SessionID)
		if err != nil {
			return nil, err
		}
	}
	// A failed connect closes the client it opened or was handed, as
	// dropping it does.
	connected := false
	defer func() {
		if !connected {
			client.Close()
		}
	}()
	operational, err := client.Status(ctx)
	if err != nil {
		return nil, err
	}
	materialized, window, projectionGeneration, err := LoadProjection(ctx, target.SessionID)
	if err != nil {
		return nil, err
	}
	if projectionGeneration != expectedGeneration {
		return nil, &store.ProjectionSupersededError{
			SessionID:          target.SessionID,
			ExpectedGeneration: expectedGeneration,
			DurableGeneration:  projectionGeneration,
		}
	}
	protocol := client.ProtocolVersion()
	// Rust's `.await.context(..)??` names only a failed task; the store's own
	// error passes through as it is. relayBlocking does the same.
	if _, err := relayBlocking(ctx, "record negotiated worker protocol", func() (struct{}, error) {
		return struct{}{}, store.RecordOperatorAwayWorkerProtocol(sessionID, projectionGeneration, protocol)
	}); err != nil {
		return nil, err
	}
	attach := "attach"
	lifetime, cancelLifetime := context.WithCancel(context.Background())
	connection := &StandaloneSession{
		connectionGeneration: nextConnectionGeneration(),
		projectionGeneration: projectionGeneration,
		Client:               client,
		Materialized:         materialized,
		Window:               window,
		Operational:          core.NewSharedSnapshot(operational),
		ProjectMemory:        target.ProjectMemory,
		memorySyncTrigger:    true,
		liveSyncTrigger:      &attach,
		historyJobs:          async.NewJoinSet[core.HistoryResult](),
		historyActive:        map[string]async.AbortHandle{},
		historyFailed:        map[string]struct{}{},
		guardianJobs:         async.NewJoinSet[core.GuardianReviewResult](),
		guardianActive:       map[string]struct{}{},
		lifetime:             lifetime,
		cancelLifetime:       cancelLifetime,
	}
	defer func() {
		if !connected {
			cancelLifetime()
			connection.historyJobs.AbortAll()
		}
	}()
	if baseline != nil {
		if baseline.State.SessionID != target.SessionID {
			return nil, errors.New("live recovery cut belongs to another session")
		}
		if err := CacheBaselineAttachments(ctx, connection.Client, baseline); err != nil {
			return nil, err
		}
		projection, err := transcript.MaterializedSessionFromLiveBaseline(baseline)
		if err != nil {
			return nil, err
		}
		if _, err := store.InstallLiveSessionBaseline(&projection, *baseline, connection.projectionGeneration); err != nil {
			return nil, err
		}
		materialized, window, generation, err := LoadProjection(ctx, target.SessionID)
		if err != nil {
			return nil, err
		}
		if err := connection.checkProjectionGeneration(generation); err != nil {
			return nil, err
		}
		connection.Materialized, connection.Window = materialized, window
	}
	loadedOrdinal := connection.Materialized.AppliedEventOrdinal
	if _, err := connection.SyncInPlace(ctx); err != nil {
		// A verification failure must not throw away what this connect
		// already obtained: the actor publishes the connection's
		// snapshot (the durable projection it loaded, plus any pages
		// committed before the failure; Snapshot already carries the
		// hello build and the Status state) with its failure view, so
		// dashboards keep the real transcript and the daemon can
		// replace an idle worker it cannot verify.
		snapshot := connection.Snapshot()
		return nil, withVerificationObservation(err, &snapshot)
	}
	if connection.Materialized.AppliedEventOrdinal == loadedOrdinal {
		// An already-current projection can predate title publication.
		// Backfill against the exact materialized frontier on attachment.
		session := connection.Materialized.SessionID
		digest := connection.Materialized.AppliedEventDigest
		var title *string
		if resolved, ok := connection.Window.ResolvedTitle(&connection.Materialized); ok {
			title = &resolved
		}
		generation := connection.projectionGeneration
		if _, err := relayBlocking(ctx, "backfill relay title task failed", func() (struct{}, error) {
			return struct{}{}, store.SetSessionACPTitleAtProjection(session, generation, loadedOrdinal, digest, title)
		}); err != nil {
			return nil, err
		}
	}
	status, err := connection.Client.CommandRetentionStatus(ctx)
	if err != nil {
		return nil, err
	}
	if status != nil && (status.Active || len(status.CommandIDs) != 0) {
		reconciled, err := reconcileCommandRetentionOwners(ctx, target.SessionID, status)
		if err != nil {
			return nil, err
		}
		// Catch-up has validated this store against the worker before any
		// receipt protection changes. Existing pins and the legacy hold
		// protect receipts during that ACK; stale backups never release them.
		if reconciled.legacy != nil {
			if err := connection.Client.UpdateCommandRetention(ctx, reconciled.legacy.operation, reconciled.legacy.commandIDs, true); err != nil {
				return nil, err
			}
		}
		for _, operation := range reconciled.completed {
			operation := operation
			if err := connection.Client.UpdateCommandRetention(ctx, &operation, map[string]struct{}{}, false); err != nil {
				return nil, err
			}
		}
	}
	connected = true
	return connection, nil
}

// retentionReconciliation is what the worker's retention owners come to: the
// legacy hold to settle (nil to leave it intact) and the pinned operations
// that have completed.
type retentionReconciliation struct {
	legacy    *legacyRetention
	completed []string
}

type legacyRetention struct {
	operation  *string
	commandIDs map[string]struct{}
}

// reconcileCommandRetentionOwners inspects only the owners this worker
// reported. A concurrent new Move has a different identity and cannot be
// cleared by this read.
func reconcileCommandRetentionOwners(ctx context.Context, sessionID string, status *CommandRetentionStatus) (retentionReconciliation, error) {
	legacyPending := status.Active
	return relayBlocking(ctx, "reconcile command retention owners", func() (retentionReconciliation, error) {
		operation, err := store.LoadMoveOperation(sessionID)
		if err != nil {
			return retentionReconciliation{}, err
		}
		var pending *core.MoveOperation
		if operation != nil && operation.QueueAdmissionIncomplete() {
			pending = operation
		}
		var completed []string
		for id := range status.CommandIDs {
			if pending == nil || pending.OperationID != id {
				completed = append(completed, id)
			}
		}
		sort.Strings(completed)
		if !legacyPending {
			return retentionReconciliation{completed: completed}, nil
		}
		legacy, err := func() (*legacyRetention, error) {
			if pending == nil || pending.Queue != core.ResumeQueueDispositionStart {
				return &legacyRetention{commandIDs: map[string]struct{}{}}, nil
			}
			artifact := pending.RestoreArtifact()
			if artifact == nil {
				return nil, errors.New("pending Move queue archive is missing")
			}
			verified, err := checkpoint.VerifyArchiveStreaming(artifact.ArchivePath)
			if err != nil {
				return nil, err
			}
			if verified.ArchiveSha256 != artifact.Sha256 || verified.Manifest.Session.ID != sessionID {
				return nil, errors.New("pending Move queue checkpoint verification failed")
			}
			operationID := pending.OperationID
			return &legacyRetention{operation: &operationID, commandIDs: pending.QueueCommandIDs(&verified.CanonicalSession)}, nil
		}()
		if err != nil {
			// Keep the worker's legacy receipt hold intact. Queue replay
			// reports this error; ordinary attachment must still expose the
			// live destination and its status.
			slog.Warn("could not reconcile pending Move receipts; retaining legacy protection", "error", err, "session_id", sessionID)
			legacy = nil
		}
		return retentionReconciliation{legacy: legacy, completed: completed}, nil
	})
}

func CacheBaselineAttachments(ctx context.Context, relay *RelayClient, baseline *core.LiveSessionBaseline) error {
	var images []core.AttachmentRef
	var files []core.FileAttachmentRef
	for _, queued := range slices.Concat(baseline.Queue, baseline.DeliveredInitialPrompts) {
		references, fileReferences, err := commandAttachmentReferences(queued.Command)
		if err != nil {
			return err
		}
		images = append(images, references...)
		files = append(files, fileReferences...)
	}
	return relay.CacheAttachments(ctx, images, files)
}

// commandAttachmentReferences are the image and file attachments the prompt
// of a command refers to; none for a command without a prompt.
func commandAttachmentReferences(command core.RelayCommand) ([]core.AttachmentRef, []core.FileAttachmentRef, error) {
	prompt, ok := core.RelayCommandPromptBlocks(command)
	if !ok {
		return nil, nil, nil
	}
	// The attachment module reads the unstable ACP schema; the two share the
	// wire form, so the prompt crosses by its JSON.
	encoded, err := json.Marshal(prompt)
	if err != nil {
		return nil, nil, err
	}
	var blocks []acpunstable.ContentBlock
	if err := json.Unmarshal(encoded, &blocks); err != nil {
		return nil, nil, err
	}
	images, err := core.References(blocks)
	if err != nil {
		return nil, nil, err
	}
	files, err := core.FileReferences(blocks)
	if err != nil {
		return nil, nil, err
	}
	return images, files, nil
}

func (s *StandaloneSession) cacheEventAttachments(ctx context.Context, events []core.RelayEvent) error {
	var images []core.AttachmentRef
	var files []core.FileAttachmentRef
	for _, event := range events {
		queued, isQueued := event.Observation.(core.RelayObservationCommandQueued)
		if !isQueued {
			continue
		}
		references, fileReferences, err := commandAttachmentReferences(queued.Command)
		if err != nil {
			return err
		}
		images = append(images, references...)
		files = append(files, fileReferences...)
	}
	return s.Client.CacheAttachments(ctx, images, files)
}

func PrepareAdoption(ctx context.Context, spec *core.CommandSpec, sessionID string) (*RelayClient, error) {
	return ConnectRelayClient(ctx, spec, sessionID)
}

// AdoptionNeedsCut probes only durable cursors; no history is acknowledged
// during preparation.
func AdoptionNeedsCut(ctx context.Context, relay *RelayClient, sessionID string) (bool, error) {
	type cursor struct {
		ordinal uint64
		digest  string
	}
	frontier := func(task string) (*cursor, error) {
		return relayBlocking(ctx, task, func() (*cursor, error) {
			ordinal, digest, present, err := store.MaterializedEventFrontier(sessionID)
			if err != nil || !present {
				return nil, err
			}
			return &cursor{ordinal, digest}, nil
		})
	}
	// Rust's `.await.context(..)??` names only a failed task, which
	// relayBlocking has already done; the store's own error passes through.
	read, err := frontier("read adoption cursor")
	if err != nil {
		return false, err
	}
	current := cursor{0, core.RelayEventGenesisDigest}
	if read != nil {
		current = *read
	}
	if _, err := relay.Attach(ctx, current.ordinal, current.digest); err == nil {
		return false, nil
	} else if RelayDesynchronized(err) {
		// A competing adopter may have committed and ACKed since our read.
		reloaded, reloadErr := frontier("reload adoption cursor")
		if reloadErr != nil {
			return false, reloadErr
		}
		if reloaded != nil && reloaded.ordinal > 0 {
			if _, err := relay.Attach(ctx, reloaded.ordinal, reloaded.digest); err != nil {
				return false, err
			}
			return false, nil
		}
		status, statusErr := relay.Status(ctx)
		if statusErr != nil {
			return false, statusErr
		}
		if status.RetainedEventOrdinal() == 0 {
			return false, err
		}
	} else {
		return false, err
	}
	if relay.ProtocolVersion() < core.RelayLiveBaselineProtocol {
		return false, LiveBaselineUnsupported{}
	}
	return true, nil
}

func ConnectCommand(ctx context.Context, spec *core.CommandSpec, sessionID string) (*StandaloneSession, error) {
	return ConnectStandaloneSession(ctx, &sessiontypes.RelaySessionTarget{
		SessionID: sessionID,
		Spec:      *spec,
	})
}

// ProtocolVersion is the protocol negotiated with the worker behind this
// connection. Lifecycle operations use it to avoid sending a newly introduced
// command to an older worker that cannot decode it.
func (s *StandaloneSession) ProtocolVersion() uint32 {
	return s.Client.ProtocolVersion()
}

func (s *StandaloneSession) AttachmentPresent(ctx context.Context, reference *core.AttachmentRef) (bool, error) {
	return s.Client.AttachmentPresent(ctx, reference)
}

func (s *StandaloneSession) EnsureFileAttachment(ctx context.Context, reference *core.FileAttachmentRef) error {
	return s.Client.EnsureFileAttachment(ctx, reference)
}

// ReserveSuspendIdle reserves the idle worker for suspend: the accepted
// ordinal, or the busy reason (non-nil) that refused it.
func (s *StandaloneSession) ReserveSuspendIdle(ctx context.Context, commandID string) (ordinal uint64, busy core.SuspendBusyReason, err error) {
	return s.Client.ReserveSuspendIdle(ctx, commandID)
}

func (s *StandaloneSession) ReserveIdle(ctx context.Context, commandID string, unrequested bool) (bool, error) {
	return s.Client.ReserveIdle(ctx, commandID, unrequested)
}

// ReserveIdleForPark is RelayClient.ReserveIdleForPark.
func (s *StandaloneSession) ReserveIdleForPark(ctx context.Context, commandID string, terms core.IdleParkTerms) (refused string, err error) {
	return s.Client.ReserveIdleForPark(ctx, commandID, terms)
}

// AskParkQuestion is RelayClient.AskParkQuestion.
func (s *StandaloneSession) AskParkQuestion(ctx context.Context, since uint64, terms core.IdleParkTerms) (refused string, err error) {
	return s.Client.AskParkQuestion(ctx, since, terms)
}

// Detach consumes the connection: it detaches the client and retires the
// session.
func (s *StandaloneSession) Detach(ctx context.Context) error {
	err := s.Client.Detach(ctx)
	if s.cancelLifetime != nil {
		s.cancelLifetime()
	}
	s.historyJobs.AbortAll()
	s.guardianJobs.AbortAll()
	if s.subagentQueue != nil {
		s.subagentQueue.Close()
		s.subagentQueue = nil
	}
	return err
}

func (s *StandaloneSession) Sync(ctx context.Context) (core.ManagedSessionSnapshot, error) {
	if _, err := s.SyncInPlace(ctx); err != nil {
		return core.ManagedSessionSnapshot{}, err
	}
	return s.Snapshot(), nil
}

func (s *StandaloneSession) ReleaseInPlaceMoveDispatchChecked(ctx context.Context, operationID string, expectedStoreID string, expectedHarnessRestarted *bool) error {
	return s.Client.ReleaseInPlaceMoveDispatchChecked(ctx, operationID, expectedStoreID, expectedHarnessRestarted)
}

// WaitsForChanges is whether this session's worker reports changes as they
// happen, so a quiet session need not be polled.
func (s *StandaloneSession) WaitsForChanges() bool {
	return s.subagentQueue != nil && s.subagentQueue.WaitsForChanges()
}

// waitForActivity waits for relay observations or a completed review without
// borrowing the control client. It returns nil when ctx ends first.
func (s *StandaloneSession) waitForActivity(ctx context.Context) ConnectionActivity {
	waits := newBlockingWaits(ctx)
	var relayChanged <-chan ConnectionActivityRelayChanged
	if queue := s.subagentQueue; queue != nil {
		relayChanged = startBlockingWait(waits, func(ctx context.Context) (ConnectionActivityRelayChanged, bool) {
			guardian, refs := queue.RelayChanged(ctx)
			return ConnectionActivityRelayChanged{Guardian: guardian, Refs: refs}, ctx.Err() == nil
		})
	}
	var guardianReady <-chan struct{}
	if !s.guardianJobs.IsEmpty() {
		guardianReady = s.guardianJobs.Ready()
	}
	var activity ConnectionActivity
	select {
	case <-guardianReady:
		if result, ok := s.guardianJobs.TryJoinNext(); ok {
			activity = ConnectionActivityGuardianCompleted{Result: result}
		}
	case changed := <-relayChanged:
		activity = changed
	case <-ctx.Done():
	}
	waits.finish()
	if activity == nil && relayChanged != nil {
		// The wait delivered while the pass was ending: it was consumed from
		// its source, so it must still be reported.
		if changed, ok := takeLate(relayChanged); ok {
			activity = changed
		}
	}
	return activity
}

// StartObserving: only the actor starts replication, after control sync
// succeeds. Lifecycle connections never acquire their own background dialer.
func (s *StandaloneSession) StartObserving(ctx context.Context, target *sessiontypes.RelaySessionTarget) {
	// The worker serves control while preparing, but cannot serve its
	// delegation queue yet. Its published preparation state owns readiness.
	operational := s.Operational.Get()
	preparation := operational.HarnessPreparation
	var blocked bool
	switch preparation.(type) {
	case core.HarnessPreparationPreparing, core.HarnessPreparationFailed:
		blocked = true
	default:
	}
	if operational.Execution == core.RelayExecutionStateClosed || blocked {
		s.StopObserving(ctx)
		return
	}
	if s.subagentQueue == nil {
		s.subagentQueue = SpawnSubagentQueueObserver(s.lifetime, target)
	}
}

// StopObserving joins cancellation before granting the lifecycle lease: its
// owner may stop or replace the worker as soon as it receives the connection.
func (s *StandaloneSession) StopObserving(ctx context.Context) {
	s.cancelGuardianJobs()
	if queue := s.subagentQueue; queue != nil {
		s.subagentQueue = nil
		queue.Stop(ctx)
	}
}

// FollowsClosely is whether the actor should follow this worker at the fast
// cadence.
//
// True while the worker owns work whose events stream in, or while a history
// search or guardian review this connection runs still has a result to deliver
// on its next sync. A worker's verdict on the turn that just ended changes its
// state, so it arrives with the change wait like any other quiet change.
func (s *StandaloneSession) FollowsClosely() bool {
	return len(s.historyActive) != 0 || len(s.guardianActive) != 0 || s.Operational.Get().HasWorkInFlight()
}

func (s *StandaloneSession) SyncInPlace(ctx context.Context) (bool, error) {
	result, err := s.syncReads(ctx, nil, false)
	return result.Changed, err
}

// syncReadsResult is what syncReads read: whether the state changed, and the
// CPU usage reply when it was asked for.
type syncReadsResult struct {
	Changed  bool
	CPUReply *async.Result[*core.SessionCpuUsage]
}

func (s *StandaloneSession) syncReads(ctx context.Context, actor *GuardianReadActor, cpu bool) (syncReadsResult, error) {
	var cpuReply *async.Result[*core.SessionCpuUsage]
	if s.ProtocolVersion() >= core.RelayOperatorAwayProtocol {
		presence, err := relayBlocking(ctx, "read operator away setting", func() (core.OperatorPresence, error) {
			return store.LoadOperatorPresence()
		})
		if err != nil {
			return syncReadsResult{}, err
		}
		if s.operatorPresenceRevision == nil || *s.operatorPresenceRevision != presence.Revision {
			if err := s.Client.SetOperatorAway(ctx, presence); err != nil {
				return syncReadsResult{}, err
			}
			revision := presence.Revision
			s.operatorPresenceRevision = &revision
		}
	}
	if err := s.flushHistory(ctx); err != nil {
		return syncReadsResult{}, err
	}
	originalOrdinal := s.Materialized.AppliedEventOrdinal
	originalDigest := s.Materialized.AppliedEventDigest
	originalOperational := s.Operational
	// A sync that fails can already have applied a page.
	unpublished := s.unpublished
	s.unpublished = true
	repaired := false
	repairedFrontiers := map[uint64]struct{}{}
	firstPass := true
	for {
		afterOrdinal := s.Materialized.AppliedEventOrdinal
		afterDigest := s.Materialized.AppliedEventDigest
		attach := s.Client.attachRequest(afterOrdinal, afterDigest)
		var requests []core.RelayRequest
		if firstPass && core.RelayRequestSupportedAt(core.RelayRequestHistoryRequests{}, s.ProtocolVersion()) {
			requests = append(requests, core.RelayRequestHistoryRequests{})
		}
		requests = append(requests, attach)
		if firstPass && actor != nil && core.RelayRequestSupportedAt(core.RelayRequestGuardianRequests{}, s.ProtocolVersion()) {
			requests = append(requests, core.RelayRequestGuardianRequests{})
		}
		if firstPass && cpu && core.RelayRequestSupportedAt(core.RelayRequestCpuUsage{}, s.ProtocolVersion()) {
			requests = append(requests, core.RelayRequestCpuUsage{})
		}
		firstPass = false
		methods := make([]string, 0, len(requests))
		for _, request := range requests {
			methods = append(methods, core.RelayRequestMethodName(request))
		}
		answers, err := s.Client.CallMany(ctx, requests)
		if err != nil {
			return syncReadsResult{}, err
		}
		replies := map[string]RelayReply{}
		for index, method := range methods {
			replies[method] = answers[index]
		}
		if reply, ok := replies["history_requests"]; ok {
			delete(replies, "history_requests")
			if reply.Err != nil {
				return syncReadsResult{}, reply.Err
			}
			history, isHistory := reply.Value.(core.RelayResponsePayloadHistoryRequests)
			if !isHistory {
				return syncReadsResult{}, errors.New("unexpected history queue response")
			}
			s.applyHistory(ctx, history.Requests)
		}
		if reply, ok := replies["guardian_requests"]; ok {
			delete(replies, "guardian_requests")
			if reply.Err != nil {
				return syncReadsResult{}, reply.Err
			}
			guardian, isGuardian := reply.Value.(core.RelayResponsePayloadGuardianRequests)
			if !isGuardian {
				return syncReadsResult{}, errors.New("unexpected guardian queue response")
			}
			classifier, recorder := actor.guardianReview()
			s.applyGuardian(ctx, guardian.Requests, classifier, recorder)
		}
		if reply, ok := replies["cpu_usage"]; ok {
			delete(replies, "cpu_usage")
			cpuResult := async.Result[*core.SessionCpuUsage]{Err: reply.Err}
			if reply.Err == nil {
				if usage, isUsage := reply.Value.(core.RelayResponsePayloadCpuUsage); isUsage {
					cpuResult.Value = usage.Usage
				} else {
					cpuResult.Err = errors.New("unexpected CPU response")
				}
			}
			cpuReply = &cpuResult
		}
		attachReply := replies["attach"]
		var result error
		catchUp, err := func() (RelayCatchUp, error) {
			if attachReply.Err != nil {
				return RelayCatchUp{}, attachReply.Err
			}
			first, err := s.Client.decodeAttachment(attach, attachReply)
			if err != nil {
				return RelayCatchUp{}, err
			}
			return catchUpFromAttachment(afterOrdinal, afterDigest, first)
		}()
		if err == nil {
			result = s.applyCatchUp(ctx, catchUp)
		} else {
			result = err
		}
		if result == nil {
			break
		}
		var advancement *ProjectionAdvancedError
		isAdvancement := errors.As(result, &advancement)
		if !isAdvancement && !RelayDesynchronized(result) {
			return syncReadsResult{}, result
		}
		// Unreadable history is not ordinary desynchronization: repairing
		// from below the damage would hit it again. When the refusal names
		// the very next event, tombstone just that event through the normal
		// projection path and continue; never fall through to repair for
		// this refusal, and never guess at a cursor further away.
		if detail, unreadable := unreadableHistoryRefusal(result); unreadable {
			if applied := s.Materialized.AppliedEventOrdinal; detail.EarliestAvailable != applied+1 {
				return syncReadsResult{}, fmt.Errorf("worker reports unreadable history at event %d for %s, but the projection is at %d: refusing to guess past it", detail.EarliestAvailable, s.Materialized.SessionID, applied)
			}
			// A racing connection that tombstoned it first surfaces as an
			// advancement, adopted below like any other.
			result = s.skipUnreadableHistoryEvent(ctx, detail)
			if result == nil {
				continue
			}
			if isAdvancement = errors.As(result, &advancement); !isAdvancement {
				return syncReadsResult{}, result
			}
		}
		// Another connection can commit and ACK beyond our cursor. Try its
		// durable projection first, then attach from that exact cursor.
		durable, window, generation, err := LoadProjection(ctx, s.Materialized.SessionID)
		if err != nil {
			return syncReadsResult{}, err
		}
		if err := s.checkProjectionGeneration(generation); err != nil {
			return syncReadsResult{}, err
		}
		if isAdvancement {
			required := advancement.Required
			if durable.AppliedEventOrdinal <= afterOrdinal ||
				durable.AppliedEventOrdinal < required.Ordinal ||
				(durable.AppliedEventOrdinal == required.Ordinal && durable.AppliedEventDigest != required.Digest) {
				return syncReadsResult{}, core.ProjectionIntegrityError(fmt.Sprintf(
					"durable projection for %s is at %d:%s and does not support advancement to %d:%s",
					s.Materialized.SessionID,
					durable.AppliedEventOrdinal,
					durable.AppliedEventDigest,
					required.Ordinal,
					required.Digest,
				))
			}
		}
		if durable.AppliedEventOrdinal > afterOrdinal {
			s.Materialized = durable
			s.Window = window
			continue
		}
		behindRetention := afterOrdinal < s.Operational.Get().RetainedEventOrdinal()
		if err := s.RepairProjection(ctx); err != nil {
			if behindRetention {
				// Replacing the worker cannot bring back pruned history.
				return syncReadsResult{}, fmt.Errorf("controller store is behind the worker's retained journal for %s at ordinal %d: %v: %w", s.Materialized.SessionID, afterOrdinal, result, err)
			}
			return syncReadsResult{}, s.olderWorkerRefusal(result, afterOrdinal+1, fmt.Errorf("controller projection for %s cannot catch up from ordinal %d: %v: %w", s.Materialized.SessionID, afterOrdinal, result, err))
		}
		repaired = true
		// Repair rebuilds from the same durable checkpoint every time. If
		// catch-up still desyncs there, another repair cannot help.
		frontier := s.Materialized.AppliedEventOrdinal
		if _, seen := repairedFrontiers[frontier]; seen {
			return syncReadsResult{}, s.olderWorkerRefusal(result, afterOrdinal+1, fmt.Errorf("controller projection for %s cannot catch up: relay history is unreadable and rebuilding from checkpoint frontier %d does not get past it", s.Materialized.SessionID, frontier))
		}
		repairedFrontiers[frontier] = struct{}{}
	}
	if queue := s.subagentQueue; queue != nil {
		if digest := s.Client.KnownStateDigest(); digest != nil {
			queue.NoteSynced(s.Operational.Get().LatestOrdinal, *digest)
		}
	}
	previousRequests := s.SubagentRequests
	previousResults := s.SubagentCompletions
	previousPeerAccepted := s.SubagentPeerAccepted
	previousError := s.subagentQueueError
	if queue := s.subagentQueue; queue != nil {
		observed := queue.Observe(s.FollowsClosely())
		s.SubagentRequests, s.SubagentCompletions, s.SubagentPeerAccepted, s.subagentQueueError = observed.Requests, observed.Completions, observed.PeerAccepted, observed.Error
	}
	changed := repaired ||
		s.Materialized.AppliedEventOrdinal != originalOrdinal ||
		s.Materialized.AppliedEventDigest != originalDigest ||
		!sharedSnapshotEqual(s.Operational, originalOperational) ||
		!sharedSnapshotEqual(s.SubagentRequests, previousRequests) ||
		!sharedSnapshotEqual(s.SubagentCompletions, previousResults) ||
		!sharedSnapshotEqual(s.SubagentPeerAccepted, previousPeerAccepted)
	changed = changed || !core.ValueEqual(s.subagentQueueError, previousError)
	s.unpublished = unpublished || changed
	return syncReadsResult{Changed: changed, CPUReply: cpuReply}, nil
}

// unreadableHistoryRefusal reports whether err carries the worker's
// unreadable-history refusal: a Desynchronized rejection whose detail the
// worker itself flagged. The flag travels on the detail, so the daemon
// never infers unreadability from cursor arithmetic.
func unreadableHistoryRefusal(err error) (core.RelayErrorDetailDesynchronized, bool) {
	detail, ok := desynchronizedRefusal(err)
	return detail, ok && detail.UnreadableHistory
}

// desynchronizedRefusal is the detail of the worker's Desynchronized
// rejection in err's chain.
func desynchronizedRefusal(err error) (core.RelayErrorDetailDesynchronized, bool) {
	var rejected *RelayRejected
	if !errors.As(err, &rejected) || !rejected.IsDesynchronized() {
		return core.RelayErrorDetailDesynchronized{}, false
	}
	detail, ok := rejected.Err.Detail.(core.RelayErrorDetailDesynchronized)
	return detail, ok
}

// olderWorkerRefusal classifies err, a failure to catch up, as unverified
// history when refusal, the worker's refusal of a cursor this daemon holds,
// has the shape of unreadable history and the worker is on an older build.
// Such a worker predates the unreadable_history flag and checks each
// event's digest itself, so its refusal of an event this daemon cannot
// verify arrives as ordinary desynchronization, and repair from below the
// damage meets it again. Its shape still tells it apart: the refused cursor
// is within the worker's retained history, yet the worker offers to resume
// past it (EarliestAvailable > RequestedAfter), which it does only when it
// cannot read what lies between. An ordinary cursor refusal reports the
// retained boundary instead, at or below the cursor, and a pruned cursor is
// below the boundary; neither is classified, because a new worker inherits
// the same journal and refuses them the same way. Replacing the worker is
// the way past damage: the current build names the event with the flag, or,
// being current, gets the ordinary error, so the classification cannot
// repeat. What a repair attempt said does not matter. ordinal is the first
// event the daemon could not get. No message text is matched.
func (s *StandaloneSession) olderWorkerRefusal(refusal error, ordinal uint64, err error) error {
	detail, desynchronized := desynchronizedRefusal(refusal)
	if !desynchronized || workerBuildIsCurrent(s.Client.WorkerBuild()) ||
		detail.RequestedAfter < s.Operational.Get().RetainedEventOrdinal() ||
		detail.EarliestAvailable <= detail.RequestedAfter {
		return err
	}
	return &RelayEventVerificationError{Ordinal: ordinal, Err: err}
}

// skipUnreadableHistoryEvent tombstones the one event the worker refused
// as unreadable, through the same durable page commit normal catch-up uses:
// a notice-only mutation committed under this connection's generation, then
// published in memory. The in-memory apply checks ordinal contiguity but
// never the event itself, which the daemon never received. The caller has
// checked the named ordinal is the next one. When another connection
// tombstoned it first, the result is a ProjectionAdvancedError, as for any
// event. Acknowledgement follows the normal catch-up path once the loop
// reaches the frontier.
func (s *StandaloneSession) skipUnreadableHistoryEvent(ctx context.Context, detail core.RelayErrorDetailDesynchronized) error {
	ordinal := detail.EarliestAvailable
	digest := detail.EarliestDigest
	nowMs := core.EpochMillis()
	skipped := l10n.Msg("1 event (%d) could not be verified and was skipped", ordinal)
	mutation := core.MaterializedSessionMutation{
		LastActivityAtMs: &nowMs,
		Transcript: []core.TranscriptMutation{
			core.TranscriptMutationUpsert{Item: core.TranscriptItem{
				StableID:        fmt.Sprintf("system:unreadable-history-skipped:%d", ordinal),
				Position:        ordinal,
				CreatedAtMs:     nowMs,
				LastChangedAtMs: nowMs,
				Body:            core.TranscriptBodySystem{Text: skipped.English(), Words: &skipped},
			}},
		},
	}
	projection := cloneMaterializedSession(&s.Materialized)
	window := s.Window
	if err := transcript.ApplyCommittedSkippedProjectionEvent(&projection, ordinal, digest, mutation); err != nil {
		return err
	}
	sessionID := s.Materialized.SessionID
	generation := s.projectionGeneration
	previousDigest := s.Materialized.AppliedEventDigest
	result, err := relayBlocking(ctx, "unreadable-history skip projection task failed", func() (projectedChunk, error) {
		return store.ApplyProjectionPage(sessionID, generation, func(committed *store.ProjectionPage) (projectedChunk, error) {
			outcome, err := committed.ApplyUnreadable(ordinal, previousDigest, digest, &mutation)
			if err != nil {
				return projectedChunk{}, err
			}
			if outcome == core.ProjectionApplyOutcomeAlreadyApplied {
				return projectedChunk{}, &ProjectionAdvancedError{Required: core.RelayCursor{Ordinal: ordinal, Digest: digest}}
			}
			window.Trim(&projection, store.ProjectionTailItems)
			var title *string
			if resolved, ok := window.ResolvedTitle(&projection); ok {
				title = &resolved
			}
			if err := committed.SetResolvedTitle(title); err != nil {
				return projectedChunk{}, err
			}
			return projectedChunk{projection: projection, window: window}, nil
		})
	})
	if err != nil {
		return err
	}
	s.Materialized = result.projection
	s.Window = result.window
	return nil
}

// sharedSnapshotEqual is Rust's `==` on two Arc-shared values: the same
// published value, or equal ones.
func sharedSnapshotEqual[T any](a, b core.SharedSnapshot[T]) bool {
	return a.PtrEq(b) || core.ValueEqual(*a.Get(), *b.Get())
}

// flushHistory polls only bounded messages here. Disk searches run
// independently of this actor, and the owned JoinSet cancels them when the
// connection is retired.
func (s *StandaloneSession) flushHistory(ctx context.Context) error {
	for {
		completed, ok := s.historyJobs.TryJoinNext()
		if !ok {
			return nil
		}
		switch {
		case completed.Err == nil:
			delete(s.historyActive, completed.Value.RequestID)
			if err := s.Client.CompleteHistoryRequest(ctx, completed.Value); err != nil {
				return err
			}
		case errors.Is(completed.Err, async.ErrAborted):
			// Aborted because the worker no longer lists the request.
			continue
		default:
			requestID := ""
			for id, task := range s.historyActive {
				if task.ID() == completed.ID {
					requestID = id
					delete(s.historyActive, id)
					if s.historyFailed == nil {
						s.historyFailed = map[string]struct{}{}
					}
					s.historyFailed[id] = struct{}{}
					break
				}
			}
			if requestID == "" {
				slog.Warn("history task failed after its request was removed", "error", completed.Err.Error())
				continue
			}
			slog.Error("history task failed",
				"session_id", s.Materialized.SessionID, "request_id", requestID, "error", completed.Err.Error())
		}
	}
}

func (s *StandaloneSession) applyHistory(ctx context.Context, pending []core.HistoryRequest) {
	// The worker drops a request when its caller gives up or it expires.
	// Stop that work now, before it waits for a permit or runs a query.
	listed := make(map[string]struct{}, len(pending))
	for _, request := range pending {
		listed[request.RequestID] = struct{}{}
	}
	for requestID, task := range s.historyActive {
		if _, keep := listed[requestID]; !keep {
			task.Abort()
			delete(s.historyActive, requestID)
		}
	}
	for requestID := range s.historyFailed {
		if _, keep := listed[requestID]; !keep {
			delete(s.historyFailed, requestID)
		}
	}
	for _, request := range pending {
		if s.historyExecute == nil || len(s.historyActive) >= core.MaxPending {
			break
		}
		if _, failed := s.historyFailed[request.RequestID]; failed {
			continue
		}
		if _, active := s.historyActive[request.RequestID]; !active {
			request := request
			sessionID := s.Materialized.SessionID
			execute := s.historyExecute
			peerProtocol := s.ProtocolVersion()
			s.historyActive[request.RequestID] = s.historyJobs.Spawn(s.lifetime, func(ctx context.Context) core.HistoryResult {
				return execute(ctx, request, &sessionID, peerProtocol)
			})
		}
	}
}

func (s *StandaloneSession) cancelGuardianJobs() {
	// Dropping the JoinSet aborts the tasks without waiting for a model.
	s.guardianJobs.AbortAll()
	s.guardianJobs = async.NewJoinSet[core.GuardianReviewResult]()
	s.guardianActive = map[string]struct{}{}
}

func (s *StandaloneSession) applyGuardian(ctx context.Context, requests []core.GuardianReviewRequest, classifier GuardianStage1, recorder GuardianStatsRecorder) {
	for _, request := range requests {
		if len(s.guardianActive) >= core.MaxPendingGuardianReviews {
			break
		}
		if _, active := s.guardianActive[request.RequestID]; !active {
			s.guardianActive[request.RequestID] = struct{}{}
			request := request
			s.guardianJobs.Spawn(s.lifetime, func(ctx context.Context) core.GuardianReviewResult {
				return executeGuardianReview(ctx, request, classifier, recorder)
			})
		}
	}
}

func (s *StandaloneSession) deliverGuardianReview(ctx context.Context, result async.JoinResult[core.GuardianReviewResult]) error {
	if result.Err == nil {
		delete(s.guardianActive, result.Value.RequestID)
		return s.Client.CompleteGuardianRequest(ctx, result.Value)
	}
	slog.Warn("guardian review task failed; pending requests will retry", "error", result.Err.Error())
	s.cancelGuardianJobs()
	return nil
}

// CatchUpFixedFrontier applies relay pages through the exact frontier
// captured by the first response, then acknowledges that frontier once. Every
// projection page is independently durable; delaying the relay's GC watermark
// avoids one snapshot fsync per transport-sized page without risking
// redelivery.
func (s *StandaloneSession) CatchUpFixedFrontier(ctx context.Context) error {
	after := core.RelayCursor{
		Ordinal: s.Materialized.AppliedEventOrdinal,
		Digest:  s.Materialized.AppliedEventDigest,
	}
	catchUp, err := s.Client.BeginCatchUp(ctx, after.Ordinal, after.Digest)
	if err != nil {
		return err
	}
	return s.applyCatchUp(ctx, catchUp)
}

// ACK permits the worker to prune the journal needed to prove a parked
// Move destination unused. Keep projecting while the boot owns its source.
func holdParkedMoveAck(ctx context.Context, sessionID string) (bool, error) {
	committed, err := store.WriterCommittedState()
	if err != nil {
		return false, err
	}
	if committed != nil {
		move := committed.Moves.GetShared(sessionID)
		if move == nil || !move.IsParkedMoveStart() {
			return false, nil
		}
	}
	return relayBlocking(ctx, "check parked Move boot ownership", func() (bool, error) {
		return store.ParkedMoveOwnsBoot(sessionID)
	})
}

func (s *StandaloneSession) applyCatchUp(ctx context.Context, catchUp RelayCatchUp) error {
	cursor, err := s.ApplyEventPage(ctx, catchUp.FirstPage)
	if err != nil {
		return err
	}
	var pagesRemaining uint64
	if catchUp.Frontier.Ordinal > cursor.Ordinal {
		pagesRemaining = catchUp.Frontier.Ordinal - cursor.Ordinal
	}
	for cursor.Ordinal < catchUp.Frontier.Ordinal {
		if pollingStopped(ctx) {
			return errPollingStopped
		}
		if pagesRemaining == 0 {
			return errors.New("relay catch-up exceeded its fixed page bound")
		}
		pagesRemaining--
		page, err := s.Client.NextCatchUpPage(ctx, &cursor, &catchUp.Frontier)
		if err != nil {
			return err
		}
		cursor, err = s.ApplyEventPage(ctx, page)
		if err != nil {
			return err
		}
	}
	if cursor != catchUp.Frontier {
		return errors.New("controller projection did not reach the captured relay frontier")
	}
	s.clock = catchUp.FirstPage.Clock
	state := catchUp.State.Get()
	sendAck := cursor.Ordinal > 0 &&
		(state.AcknowledgedThrough != cursor.Ordinal ||
			state.AcknowledgedDigest != cursor.Digest ||
			s.lastAckSent == nil ||
			time.Since(*s.lastAckSent) >= ackGCRetryInterval)
	hold := false
	if sendAck {
		hold, err = holdParkedMoveAck(ctx, s.Materialized.SessionID)
		if err != nil {
			return err
		}
	}
	if sendAck && !hold {
		acknowledged, err := s.Client.Acknowledge(ctx, cursor.Ordinal, cursor.Digest)
		if err != nil {
			return err
		}
		now := time.Now()
		s.lastAckSent = &now
		// The reply carries the worker's global watermark. A newer ACK
		// requires reloading the projection before publishing any state.
		if acknowledged.Ordinal > cursor.Ordinal {
			return &ProjectionAdvancedError{Required: acknowledged}
		}
		if acknowledged != cursor {
			return fmt.Errorf("relay acknowledged cursor %d:%s instead of %d:%s", acknowledged.Ordinal, acknowledged.Digest, cursor.Ordinal, cursor.Digest)
		}
	}
	operational := *state
	if !hold {
		operational.AcknowledgedThrough = cursor.Ordinal
		operational.AcknowledgedDigest = cursor.Digest
	}
	operational.WorkLiveness = workLivenessOf(operational.WorkLiveness, s.Materialized.LastTurnOutcome, core.EpochMillis())
	if !core.ValueEqual(*s.Operational.Get(), operational) {
		operational.ShareUnchangedFields(s.Operational.Get())
		s.Operational = core.NewSharedSnapshot(operational)
		s.operationalArrivedAtMs = catchUp.StateArrivedAtMs
	}
	return nil
}

// workLivenessOf is the worker's own WorkLiveness, or the answer for an older
// worker that does not say whether the wait has lasted long enough. The end of
// that worker's turn is from its clock and is compared with this host's, so
// clock skew moves the end of the wait; the comparison goes away with the
// older worker. It runs on every sync, because such a worker sends nothing when
// the wait ends.
func workLivenessOf(liveness *core.WorkLiveness, turn *core.MaterializedTurnOutcome, nowMs int64) *core.WorkLiveness {
	if liveness == nil || liveness.WaitedOut != nil || turn == nil || turn.CompletedOrdinal != liveness.CompletedOrdinal ||
		core.SaturatingSubInt64(nowMs, turn.CompletedAtMs) < core.HoldGiveUpMs {
		return liveness
	}
	waitedOut, waited := *liveness, true
	waitedOut.WaitedOut = &waited
	return &waitedOut
}

func (s *StandaloneSession) RepairProjection(ctx context.Context) error {
	sessionID := s.Materialized.SessionID
	record, err := relayBlocking(ctx, "projection repair record reader failed", func() (*core.SessionRecord, error) {
		return store.LoadSessionRecord(sessionID)
	})
	if err != nil {
		return err
	}
	if record == nil {
		return errors.New("controller session disappeared while repairing its projection")
	}
	if record.Checkpoint == nil {
		replacement := core.MaterializedSessionEmpty(s.Materialized.SessionID)
		if _, err := s.Client.Attach(ctx, replacement.AppliedEventOrdinal, replacement.AppliedEventDigest); err != nil {
			return fmt.Errorf("relay cannot rebuild the projection from its genesis: %w", err)
		}
		return s.installRepairedProjection(ctx, replacement)
	}
	checkpointMetadata := record.Checkpoint
	archive, err := relayBlocking(ctx, "projection repair archive verification task failed", func() (checkpoint.VerifiedArchiveMetadata, error) {
		verified, err := checkpoint.VerifyArchiveStreaming(checkpointMetadata.ArchivePath)
		if err != nil {
			return verified, fmt.Errorf("verify projection repair checkpoint %s: %w", checkpointMetadata.ArchivePath, err)
		}
		return verified, nil
	})
	if err != nil {
		return err
	}
	if archive.ArchiveSha256 != checkpointMetadata.Sha256 {
		return errors.New("projection repair checkpoint checksum does not match controller metadata")
	}
	if archive.Manifest.Session.ID != s.Materialized.SessionID {
		return fmt.Errorf("projection repair checkpoint belongs to session %s, not %s", archive.Manifest.Session.ID, s.Materialized.SessionID)
	}
	canonical := archive.CanonicalSession
	if canonical.EventFrontier != checkpointMetadata.EventFrontier {
		return fmt.Errorf("projection repair checkpoint metadata frontier %d does not match archive frontier %d", checkpointMetadata.EventFrontier, canonical.EventFrontier)
	}
	// Prove that the relay recognizes this exact event-chain cursor before
	// replacing any controller state. A matching ordinal alone is not a
	// repair proof.
	if _, err := s.Client.Attach(ctx, canonical.EventFrontier, canonical.EventFrontierDigest); err != nil {
		return fmt.Errorf("relay rejected the verified checkpoint repair cursor: %w", err)
	}
	replacement, err := transcript.MaterializedSessionFromCanonical(s.Materialized.SessionID, &canonical)
	if err != nil {
		return err
	}
	return s.installRepairedProjection(ctx, replacement)
}

func (s *StandaloneSession) installRepairedProjection(ctx context.Context, replacement core.MaterializedSession) error {
	ordinal := s.Materialized.AppliedEventOrdinal
	digest := s.Materialized.AppliedEventDigest
	generation := s.projectionGeneration
	installed, err := relayBlocking(ctx, "projection repair writer failed", func() (bool, error) {
		return store.RepairMaterializedSessionIfCurrent(&replacement, generation, ordinal, digest)
	})
	if err != nil {
		return err
	}
	// Reload either the repair or the concurrent winner; never replay from a
	// replacement that lost its atomic writer decision.
	materialized, window, loadedGeneration, err := LoadProjection(ctx, s.Materialized.SessionID)
	if err != nil {
		return err
	}
	if err := s.checkProjectionGeneration(loadedGeneration); err != nil {
		return err
	}
	s.Materialized, s.Window = materialized, window
	if !installed {
		slog.Debug("projection advanced during repair; using the durable winner", "session_id", s.Materialized.SessionID)
	}
	s.Window.Trim(&s.Materialized, store.ProjectionTailItems)
	return nil
}

// OperationalState is the relay state as of the last sync, without copying
// the projection.
func (s *StandaloneSession) OperationalState() *core.RelayOperationalState {
	return s.Operational.Get()
}

func (s *StandaloneSession) Snapshot() core.ManagedSessionSnapshot {
	return core.ManagedSessionSnapshot{
		Window:                       s.Window,
		Materialized:                 cloneMaterializedSession(&s.Materialized),
		Operational:                  s.Operational,
		OperationalArrivedAtMs:       s.operationalArrivedAtMs,
		Clock:                        s.clock,
		LatestCredentialSyncSignal:   s.LatestCredentialSyncSignal,
		WorkerBuild:                  s.Client.WorkerBuild(),
		SubagentRequests:             s.SubagentRequests,
		SubagentCompletions:          s.SubagentCompletions,
		SubagentPeerAcceptedRequests: s.SubagentPeerAccepted,
		SubagentQueueError:           s.subagentQueueError,
	}
}

// cloneMaterializedSession is Rust's `MaterializedSession::clone`: the
// transcript keeps sharing its items (pointers), every other collection is
// copied, so later edits of the source never reach the clone.
func cloneMaterializedSession(source *core.MaterializedSession) core.MaterializedSession {
	clone := *source
	clone.Transcript = slices.Clone(source.Transcript)
	clone.QueuedPrompts = slices.Clone(source.QueuedPrompts)
	clone.PendingElicitations = slices.Clone(source.PendingElicitations)
	clone.Configuration.Values = maps.Clone(source.Configuration.Values)
	if source.Configuration.ModelIdentity != nil {
		identity := *source.Configuration.ModelIdentity
		clone.Configuration.ModelIdentity = &identity
	}
	if source.Configuration.Goal != nil {
		goal := *source.Configuration.Goal
		clone.Configuration.Goal = &goal
	}
	if source.ActiveTurn != nil {
		turn := *source.ActiveTurn
		clone.ActiveTurn = &turn
	}
	if source.LastTurnOutcome != nil {
		outcome := *source.LastTurnOutcome
		clone.LastTurnOutcome = &outcome
	}
	if source.LastCommandResult != nil {
		result := *source.LastCommandResult
		clone.LastCommandResult = &result
	}
	return clone
}

func (s *StandaloneSession) CompleteSubagentRequest(ctx context.Context, result core.SubagentToolResult) (bool, error) {
	return s.Client.CompleteSubagentRequest(ctx, result)
}

func (s *StandaloneSession) SetSubagentAdmission(ctx context.Context, open bool) error {
	return s.Client.SetSubagentAdmission(ctx, open)
}

// SubmitAccepted hands one command to the relay and returns the ordinal it
// accepted it at, without catching the local projection up to it.
//
// Callers that need the projection current call Sync after. Keeping the two
// apart matters on the prompt path: the catch-up is the expensive half, and a
// caller waiting to hear that the relay took the command should not wait for
// it. It also stops a failed catch-up from looking like a failed submission
// to a caller that would retry.
func (s *StandaloneSession) SubmitAccepted(ctx context.Context, commandID string, command core.RelayCommand) (uint64, error) {
	return s.Client.Submit(ctx, commandID, command)
}

func (s *StandaloneSession) UpdateCommandRetention(ctx context.Context, operationID *string, commandIDs map[string]struct{}, reconcileLegacy bool) error {
	return s.Client.UpdateCommandRetention(ctx, operationID, commandIDs, reconcileLegacy)
}

// ReadCheckpointMailbox is the mail the worker holds at a ready checkpoint
// barrier's cut.
func (s *StandaloneSession) ReadCheckpointMailbox(ctx context.Context, barrierCommandID string, cut core.RelayCursor) (core.CanonicalMailbox, error) {
	return s.Client.ReadCheckpointMailbox(ctx, barrierCommandID, cut)
}

// ReadCheckpointMailboxPages is the whole mailbox and the queued mailbox
// wakes' prompts at a ready checkpoint barrier's cut (protocol 97).
func (s *StandaloneSession) ReadCheckpointMailboxPages(ctx context.Context, barrierCommandID string, cut core.RelayCursor) (core.CheckpointMailboxRead, error) {
	return s.Client.ReadCheckpointMailboxPages(ctx, barrierCommandID, cut)
}

func (s *StandaloneSession) ReadCheckpointQuotaInput(ctx context.Context, barrierCommandID string, cut core.RelayCursor) (core.CanonicalQuotaInput, error) {
	return s.Client.ReadCheckpointQuotaInput(ctx, barrierCommandID, cut)
}

// ReadQueuedCommand is the command the worker's relay holds for a queued
// entry; nil when none. Not tied to a checkpoint cut; a caller that needs one
// proves it with a cut-bound read.
func (s *StandaloneSession) ReadQueuedCommand(ctx context.Context, commandID string) (core.RelayCommand, error) {
	command, _, err := s.Client.ReadQueuedCommand(ctx, commandID)
	return command, err
}

// ParkedMoveReceipt is what this connection's worker journal proves about the
// pending parked Move, or nil when the worker has no ready native session or
// no such Move is pending. The Move and boot are read before the relay, so the
// store can refuse a receipt that names another boot. The caller holds the
// session's worker permit.
func (s *StandaloneSession) ParkedMoveReceipt(ctx context.Context, sessionID string) (*store.ParkedMoveReceipt, error) {
	if !core.WorkerRestartNativeReady(s.OperationalState()) {
		return nil, nil
	}
	type identity struct {
		moveID, bootID string
		sourceHeld     bool
	}
	reading := core.SpawnBlocking(func() async.Result[identity] {
		moveID, err := store.StartingParkedMoveID(sessionID)
		if err != nil || moveID == "" {
			return async.Result[identity]{Err: err}
		}
		intent, err := store.LoadWorkerRestart(sessionID)
		if err != nil {
			return async.Result[identity]{Err: err}
		}
		found := identity{moveID: moveID}
		if intent != nil {
			found.bootID, found.sourceHeld = intent.OperationID, intent.HasParkedSource
		}
		return async.Result[identity]{Value: found}
	})
	joined, err := reading.Join(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the pending parked Move: %w", err)
	}
	if joined.Err != nil {
		return nil, joined.Err
	}
	found := joined.Value
	if found.moveID == "" {
		return nil, nil
	}
	return s.Client.parkedMoveReceipt(ctx, found.moveID, found.bootID, found.sourceHeld)
}

// parkedMoveReceipt reads the Move's markers from the worker's journal. The
// started marker is read only when sourceHeld and the applied marker is absent.
// An accepted ordinal, even 0, means present.
func (c *RelayClient) parkedMoveReceipt(ctx context.Context, moveID, bootID string, sourceHeld bool) (*store.ParkedMoveReceipt, error) {
	_, applied, err := c.ReadQueuedCommand(ctx, core.ParkedMoveAppliedMarker(moveID))
	if err != nil {
		return nil, fmt.Errorf("read the parked Move applied marker: %w", err)
	}
	state := store.ParkedMoveMissing
	switch {
	case applied != nil:
		state = store.ParkedMoveApplied
	case sourceHeld:
		_, started, err := c.ReadQueuedCommand(ctx, core.ParkedMoveStartedMarker(moveID))
		if err != nil {
			return nil, fmt.Errorf("read the parked Move started marker: %w", err)
		}
		if started != nil {
			state = store.ParkedMoveStarted
		}
	}
	return &store.ParkedMoveReceipt{MoveID: moveID, BootID: bootID, State: state}, nil
}

// ParkedMoveDestinationUnused reads the journal under the caller's idle
// reservation. The session must have synced while holding the worker permit.
func (s *StandaloneSession) ParkedMoveDestinationUnused(ctx context.Context, parkedAt *core.ParkedMoveCut, commandID string, ready core.RelayCursor) (bool, error) {
	if !parkedAt.MayBeUnused(s.Operational.Get()) || s.Client.protocolVersion < core.RelayCheckpointPromptContextProtocol {
		return false, nil
	}
	cursor := parkedAt.Cursor
	evidence, _, err := s.ReadCheckpointNativeUse(ctx, commandID, ready)
	if err != nil {
		return false, err
	}
	catchUp, err := s.Client.BeginCatchUp(ctx, cursor.Ordinal, cursor.Digest)
	if err != nil {
		return false, err
	}
	history := core.NewParkedMoveHistory(parkedAt)
	page := catchUp.FirstPage
	for {
		history.Observe(page.Events)
		cursor = core.RelayCursor{Ordinal: page.ThroughOrdinal, Digest: page.ThroughDigest}
		if cursor == catchUp.Frontier {
			return history.Unused(catchUp.State.Get(), evidence), nil
		}
		page, err = s.Client.NextCatchUpPage(ctx, &cursor, &catchUp.Frontier)
		if err != nil {
			return false, err
		}
	}
}

// ReadCheckpointNativeUse is the worker-owned native-session-use evidence at
// a ready checkpoint barrier's cut, with its source note.
func (s *StandaloneSession) ReadCheckpointNativeUse(ctx context.Context, barrierCommandID string, cut core.RelayCursor) (*core.NativeSessionUseEvidence, *string, error) {
	return s.Client.ReadCheckpointNativeUse(ctx, barrierCommandID, cut)
}

func (s *StandaloneSession) Submit(ctx context.Context, commandID string, command core.RelayCommand) (uint64, error) {
	ordinal, err := s.SubmitAccepted(ctx, commandID, command)
	if err != nil {
		return 0, err
	}
	if _, err := s.SyncInPlace(ctx); err != nil {
		return 0, err
	}
	return ordinal, nil
}

func (s *StandaloneSession) RespondElicitation(ctx context.Context, elicitationID string, response core.ElicitationResponse) error {
	if err := s.Client.RespondElicitation(ctx, elicitationID, response); err != nil {
		return err
	}
	_, err := s.SyncInPlace(ctx)
	return err
}

func (s *StandaloneSession) StopBackgroundTask(ctx context.Context, backgroundTaskID string, ifIdle *core.StopBackgroundTaskIfIdle) error {
	if err := s.Client.StopBackgroundTask(ctx, backgroundTaskID, ifIdle); err != nil {
		return err
	}
	_, err := s.SyncInPlace(ctx)
	return err
}

// InstallPromptContext persists relay-private context for the next real
// prompt through the journaled command stream, then catches the projection up
// to its receipt.
func (s *StandaloneSession) InstallPromptContext(ctx context.Context, text string) error {
	if err := s.Client.InstallPromptContext(ctx, text); err != nil {
		return err
	}
	_, err := s.SyncInPlace(ctx)
	return err
}

// Only resumable background catch-up carries this gate.
// Explicit requests and final syncs still need their requested frontier.
type pollingGateKey struct{}

var errPollingStopped = errors.New("relay polling stopped for shutdown")

func pollingStopped(ctx context.Context) bool {
	gate, _ := ctx.Value(pollingGateKey{}).(*core.RecoveryGate)
	return gate != nil && gate.IsClosed()
}

// ApplyEventPage applies one relay transport page in bounded durable chunks.
// A transport page can contain thousands of events, but SQLite has one global
// writer; regularly releasing it lets other session actors keep their views
// current. The relay GC watermark advances only after the complete page.
func (s *StandaloneSession) ApplyEventPage(ctx context.Context, page RelayEventPage) (core.RelayCursor, error) {
	// The gate may have closed while waiting for this page. Don't fetch
	// attachments or schedule follow-up work for a page we won't project.
	if pollingStopped(ctx) {
		return core.RelayCursor{}, errPollingStopped
	}
	now := time.Now()
	nowMs := now.UnixMilli()
	// Reconnect pages can replay events not yet projected before restart.
	// Only failures completed in the last backoff window create marks.
	historyFloorMs := nowMs - 15*60*1000
	if err := s.cacheEventAttachments(ctx, page.Events); err != nil {
		return core.RelayCursor{}, err
	}

	events, throughOrdinal, throughDigest := page.Events, page.ThroughOrdinal, page.ThroughDigest
	turnSettled := turnSettledInPage(events, s.Materialized.AppliedEventOrdinal)
	s.memorySyncTrigger = s.memorySyncTrigger || turnSettled
	if turnSettled {
		trigger := "turn_settled"
		s.liveSyncTrigger = &trigger
	}
	eventCount := len(events)
	transactionCount := 0
	started := time.Now()
	if len(events) == 0 {
		sessionID := s.Materialized.SessionID
		durableGeneration, err := relayBlocking(ctx, "projection generation read task failed", func() (uint64, error) {
			generation, present, err := store.ReadProjectionGenerationIfPresent(sessionID)
			if err != nil || !present {
				return 0, err
			}
			return generation, nil
		})
		if err != nil {
			return core.RelayCursor{}, err
		}
		if err := s.checkProjectionGeneration(durableGeneration); err != nil {
			return core.RelayCursor{}, err
		}
	}
	// A page can outlast shutdown. Let the current transaction finish, then
	// leave the rest unacknowledged for the next daemon to replay.
	for start := 0; start < len(events); transactionCount++ {
		if pollingStopped(ctx) {
			return core.RelayCursor{}, errPollingStopped
		}
		// A transaction never separates an event from the mode restatements
		// the worker committed with it; the nearest safe cut is at most
		// len(core.SessionModeKeys) events on.
		end := min(start+projectionTransactionEventBudget, len(events))
		for end < len(events) && !core.RelayRestatementBoundary(events, end) {
			end++
		}
		if err := s.applyEventChunk(ctx, events[start:end], page.Clock, now, historyFloorMs); err != nil {
			return core.RelayCursor{}, err
		}
		start = end
	}
	slog.Debug("projection page committed", "target", "mj_controller::latency", "session_id", s.Materialized.SessionID,
		"through_ordinal", throughOrdinal, "event_count", eventCount, "transaction_count", transactionCount,
		"elapsed_ms", float64(time.Since(started).Microseconds())/1000)
	if transactionCount > 1 {
		slog.Debug("applied a large relay page in bounded projection transactions",
			"session_id", s.Materialized.SessionID, "event_count", eventCount, "transaction_count", transactionCount,
			"elapsed_ms", time.Since(started).Milliseconds())
	}
	deliveredThrough := s.Materialized.AppliedEventOrdinal
	if deliveredThrough != throughOrdinal {
		return core.RelayCursor{}, fmt.Errorf("relay page claimed frontier %d but delivered through %d", throughOrdinal, deliveredThrough)
	}
	if s.Materialized.AppliedEventDigest != throughDigest {
		return core.RelayCursor{}, errors.New("relay page digest does not match its claimed frontier")
	}
	if _, idle := s.Materialized.Execution.(core.MaterializedExecutionStateIdle); eventCount != 0 && idle && !pollingStopped(ctx) {
		sessionID := s.Materialized.SessionID
		projectionGeneration := s.projectionGeneration
		spilled, err := relayBlocking(ctx, "tool detail spill task failed", func() ([]core.TranscriptItem, error) {
			return store.SpillAndTrimSettledToolsVersioned(sessionID, projectionGeneration, deliveredThrough)
		})
		var superseded *store.ProjectionSupersededError
		switch {
		case err == nil && len(spilled) != 0:
			compacts := make(map[string]core.TranscriptItem, len(spilled))
			for _, item := range spilled {
				compacts[item.StableID] = item
			}
			for index, item := range s.Materialized.Transcript {
				compact, found := compacts[item.StableID]
				if !found {
					continue
				}
				delete(compacts, item.StableID)
				if core.ValueEqual(item.LastChangedAtMs, compact.LastChangedAtMs) && core.ValueEqual(item.LatestContentEventOrdinal, compact.LatestContentEventOrdinal) {
					replacement := compact
					s.Materialized.Transcript[index] = &replacement
				}
			}
		case err == nil:
		case errors.As(err, &superseded):
			return core.RelayCursor{}, err
		case errors.Is(err, context.Canceled):
			slog.Debug("tool detail spill cancelled", "session_id", s.Materialized.SessionID, "error", err)
		default:
			slog.Warn("could not spill settled tool details at committed relay frontier",
				"session_id", s.Materialized.SessionID, "error", err.Error())
		}
	}
	return core.RelayCursor{Ordinal: deliveredThrough, Digest: s.Materialized.AppliedEventDigest}, nil
}

// profileHealthObservation is one finished turn's evidence for the provider
// health marks.
type profileHealthObservation struct {
	commandID  string
	observedAt time.Time
	health     accounts.TurnHealth
}

// applyEventChunk applies one bounded chunk of a relay page: the profile
// health observations first, then one durable projection page.
//
// The marks are shared with sessions on other hosts, and a success clears only
// a mark set before it. So a failure counts as late as it can have happened and
// a success as early: an answer that was slow can leave a mark until the next
// success, but cannot clear the mark of a later failure.
func (s *StandaloneSession) applyEventChunk(ctx context.Context, events []core.RelayEvent, clock core.WorkerClock, now time.Time, historyFloorMs int64) error {
	priorOrdinal := s.Materialized.AppliedEventOrdinal
	var healthObservations []profileHealthObservation
	for index := range events {
		event := &events[index]
		if event.Ordinal <= priorOrdinal {
			continue
		}
		if clock.Latest(event.RecordedAtMs) < historyFloorMs {
			continue
		}
		completed, isCompleted := event.Observation.(core.RelayObservationCommandCompleted)
		if !isCompleted {
			continue
		}
		prompt, isPrompt := completed.Outcome.(core.RelayCommandOutcomePrompt)
		if !isPrompt {
			continue
		}
		result := core.TurnOutcomeKindCompleted{StopReason: prompt.StopReason}.Result()
		switch result.Kind {
		case core.TurnResultKindFailed:
			if prompt.Diagnostic == nil {
				continue
			}
			fault, ok := accounts.ProfileFaultOf(prompt.Diagnostic)
			if !ok {
				continue
			}
			recordedAt := now
			if latestMs := clock.Latest(event.RecordedAtMs); latestMs >= 0 {
				if recorded := time.UnixMilli(latestMs); recorded.Before(now) {
					recordedAt = recorded
				}
			}
			healthObservations = append(healthObservations, profileHealthObservation{
				commandID:  completed.CommandID,
				observedAt: recordedAt,
				health:     accounts.TurnHealthFailed{Fault: fault, Diagnostic: *prompt.Diagnostic},
			})
		case core.TurnResultKindCompleted:
			if earliestMs := clock.Earliest(event.RecordedAtMs); earliestMs >= 0 {
				healthObservations = append(healthObservations, profileHealthObservation{
					commandID:  completed.CommandID,
					observedAt: now,
					health:     accounts.TurnHealthSucceeded{CompletedAt: time.UnixMilli(earliestMs)},
				})
			}
		case core.TurnResultKindInputRequired, core.TurnResultKindCancelled,
			core.TurnResultKindRejected, core.TurnResultKindInterrupted:
		}
	}
	projectionGeneration := s.projectionGeneration
	sessionID := s.Materialized.SessionID
	profileHealth := accounts.ProfileHealthShared()
	for _, observation := range healthObservations {
		// Skip the lookup for a success when no mark could change.
		if _, succeeded := observation.health.(accounts.TurnHealthSucceeded); succeeded {
			profileHealth.Lock()
			marks := profileHealth.Health.HasMarks(now)
			profileHealth.Unlock()
			if !marks {
				continue
			}
		}
		commandID := observation.commandID
		type turnIdentity struct {
			profileID string
			model     *string
			found     bool
		}
		identity, err := relayBlocking(ctx, "profile health turn identity lookup task failed", func() (turnIdentity, error) {
			profileID, model, found, err := store.LoadSessionTurnProfileModel(sessionID, commandID)
			return turnIdentity{profileID, model, found}, err
		})
		if err != nil {
			slog.Warn("could not load profile health turn identity before projection commit",
				"session_id", sessionID, "command_id", commandID, "error", err.Error())
			continue
		}
		if !identity.found {
			slog.Debug("profile health has no stored turn selection", "session_id", sessionID, "command_id", commandID)
			continue
		}
		var model string
		if identity.model != nil {
			model = *identity.model
		} else if current, ok := func() (string, bool) {
			surface := core.AcpSessionSurfaceFromConfiguration(s.Materialized.Configuration.Values)
			return surface.CurrentModel()
		}(); ok {
			model = current
		} else {
			slog.Debug("profile health has no model for the completed turn", "session_id", sessionID, "command_id", commandID)
			continue
		}
		// The provider failure happened even if the following projection
		// commit fails.
		accounts.ObserveSharedProfileHealth(identity.profileID, model, observation.health, observation.observedAt)
	}
	projection := cloneMaterializedSession(&s.Materialized)
	window := s.Window
	// Projection is CPU work and its durable page uses synchronous SQLite.
	// Keep both off the caller's goroutine so independent sessions stay
	// responsive during each bounded catch-up chunk.
	result, err := relayBlocking(ctx, "relay projection page task failed", func() (projectedChunk, error) {
		return projectEventChunk(sessionID, projectionGeneration, projection, window, events)
	})
	if err != nil {
		return err
	}
	s.Materialized = result.projection
	s.Window = result.window
	if result.credentialSignal != nil {
		s.LatestCredentialSyncSignal = result.credentialSignal
	}
	return nil
}

// projectedChunk is a projection page that is durable: the projection and
// window it left, and the credential sync signal its events raised.
type projectedChunk struct {
	projection       core.MaterializedSession
	window           core.ProjectionWindow
	credentialSignal *core.CredentialSyncSignal
}

// projectEventChunk projects a chunk of events onto a working copy of the
// projection and commits them as one durable page.
func projectEventChunk(sessionID string, projectionGeneration uint64, projection core.MaterializedSession, window core.ProjectionWindow, events []core.RelayEvent) (projectedChunk, error) {
	type applied = projectedChunk
	// The in-memory projection advances on a working copy and is published
	// only once its page is durable.
	if window.OmittedItems > 0 {
		historical, err := store.LoadProjectionReferences(&projection, events)
		if err != nil {
			return applied{}, err
		}
		if uint64(len(historical)) > uint64(window.OmittedItems) {
			return applied{}, errors.New("projection reference count exceeds omitted history")
		}
		window.OmittedItems -= len(historical)
		historical = append(historical, projection.Transcript...)
		sort.SliceStable(historical, func(a, b int) bool {
			if historical[a].Position != historical[b].Position {
				return historical[a].Position < historical[b].Position
			}
			return historical[a].StableID < historical[b].StableID
		})
		projection.Transcript = historical
	}
	hydrated, err := hydrateReferencedToolDetails(&projection, events)
	if err != nil {
		return applied{}, err
	}
	projectionIndex := transcript.NewProjectionIndex(&projection)
	var credentialSignal *core.CredentialSyncSignal
	type preparedEvent struct {
		ordinal        uint64
		previousDigest string
		digest         string
		mutation       core.MaterializedSessionMutation
	}
	prepared := make([]preparedEvent, 0, len(events))
	for index := range events {
		event := &events[index]
		projected, err := transcript.ProjectRelayEventIndexed(&projection, projectionIndex, event)
		if err != nil {
			return applied{}, err
		}
		mutation := projected.Mutation
		prepared = append(prepared, preparedEvent{event.Ordinal, event.PreviousDigest, event.Digest, mutation})
		if err := transcript.ApplyCommittedProjectionEventIndexed(&projection, projectionIndex, event, mutation); err != nil {
			return applied{}, err
		}
		if reason, ok := core.RelayEventCredentialSyncReason(event); ok {
			signal := core.CredentialSyncSignal{Ordinal: event.Ordinal, Reason: reason}
			if fingerprint, ok := core.RelayEventLoginFingerprint(event); ok {
				signal.LoginFingerprint = &fingerprint
			}
			credentialSignal = &signal
		}
	}
	if len(hydrated) != 0 {
		for index, item := range projection.Transcript {
			if pair, found := hydrated[item.StableID]; found && item == pair[1] {
				projection.Transcript[index] = pair[0]
			}
		}
	}
	return store.ApplyProjectionPage(sessionID, projectionGeneration, func(committed *store.ProjectionPage) (applied, error) {
		for _, event := range prepared {
			mutation := event.mutation
			outcome, err := committed.Apply(event.ordinal, event.previousDigest, event.digest, &mutation)
			if err != nil {
				return applied{}, err
			}
			if outcome == core.ProjectionApplyOutcomeAlreadyApplied {
				return applied{}, &ProjectionAdvancedError{Required: core.RelayCursor{Ordinal: event.ordinal, Digest: event.digest}}
			}
		}
		window.Trim(&projection, store.ProjectionTailItems)
		var title *string
		if resolved, ok := window.ResolvedTitle(&projection); ok {
			title = &resolved
		}
		if err := committed.SetResolvedTitle(title); err != nil {
			return applied{}, err
		}
		return applied{projection, window, credentialSignal}, nil
	})
}

// SyncProjectMemory reconciles this worker's project-memory replica at an
// explicit durable boundary. Normal relay attachment and polling must never
// perform this filesystem work: a degraded target could otherwise turn
// reconnects into an unbounded queue of timed-out snapshot writes.
//
// The whole transaction runs on its own relay connection, opened from
// memoryRelay (the bulk lane, see `targets.ProjectMemoryRelayCommand`), and
// closed when the transaction ends. Paged snapshots are owned by their
// connection, so one connection carries all of it, and its frames of up to 8
// MiB never queue ahead of other sessions' relay RPCs on the shared control
// connection. The checkpoint barrier stays on this session's own connection.
// A failure to open the connection is reported, not retried over the control
// connection. ctx carries the cancellation.
func (s *StandaloneSession) SyncProjectMemory(ctx context.Context, memoryRelay *core.CommandSpec, config *core.Config) error {
	target := s.ProjectMemory
	if target == nil {
		return nil
	}
	if ctx.Err() != nil {
		return core.OperationCancelled("project-memory synchronization for checkpoint was cancelled")
	}
	relay, err := ConnectRelayClient(ctx, memoryRelay, s.Materialized.SessionID)
	if err != nil {
		if ctx.Err() != nil {
			return core.OperationCancelled("project-memory synchronization for checkpoint was cancelled")
		}
		return fmt.Errorf("open the project-memory relay connection: %w", err)
	}
	result := s.syncProjectMemoryOn(ctx, relay, target, config)
	if err := relay.Detach(context.WithoutCancel(ctx)); err != nil {
		slog.Warn("could not close the project-memory relay connection",
			"session_id", s.Materialized.SessionID, "error", err.Error())
	}
	return result
}

// FenceProjectMemory waits behind any admitted delivery and retires its
// absorbed handout.
func (s *StandaloneSession) FenceProjectMemory(ctx context.Context, memoryRelay *core.CommandSpec) error {
	target := s.ProjectMemory
	if target == nil {
		return errors.New("session has no project-memory endpoint")
	}
	root := target.CanonicalRoot
	canonical, err := core.ReadCanonicalState(root)
	if ctx.Err() != nil {
		return core.OperationCancelled("project-memory fence was cancelled")
	}
	// Rust's "canonical read task failed" names only a failed task; the
	// read's own error passes through as it is.
	if err != nil {
		return err
	}
	relay, err := ConnectRelayClient(ctx, memoryRelay, s.Materialized.SessionID)
	if ctx.Err() != nil {
		return core.OperationCancelled("project-memory fence was cancelled")
	}
	if err != nil {
		return fmt.Errorf("open project-memory fence relay: %w", err)
	}
	var absorbed *string
	if value, found := canonical.Absorbed[s.Materialized.SessionID]; found {
		absorbed = &value
	}
	result := relay.FenceProjectMemorySnapshot(ctx, absorbed, canonical.Version)
	if err := relay.Detach(context.WithoutCancel(ctx)); err != nil {
		slog.Warn("could not close project-memory fence relay", "session_id", s.Materialized.SessionID, "error", err.Error())
	}
	return result
}

func (s *StandaloneSession) syncProjectMemoryOn(ctx context.Context, relay *RelayClient, target *sessiontypes.ProjectMemorySyncTarget, config *core.Config) error {
	if !relay.SupportsProjectMemorySync() {
		slog.Warn("worker protocol predates project-memory synchronization; preserving memory through checkpoints only",
			"session_id", s.Materialized.SessionID)
		s.ProjectMemory = nil
		return nil
	}
	if relay.ProtocolVersion() >= core.RelayProjectMemoryTurnSyncProtocol {
		if s.memoryMetaCache == nil {
			s.memoryMetaCache = &core.CanonicalMemoryMetaCache{}
		}
		completed, err := syncTurnProjectMemory(ctx, relay, target, s.Materialized.SessionID, config, s.memoryMetaCache)
		if err != nil {
			return err
		}
		if !completed {
			return errors.New("worker was busy during project-memory snapshot")
		}
		return nil
	}
	if ctx.Err() != nil {
		return core.OperationCancelled("project-memory synchronization for checkpoint was cancelled")
	}
	baseline, replica, err := relay.ProjectMemorySnapshot(ctx)
	if ctx.Err() != nil {
		return core.OperationCancelled("project-memory synchronization for checkpoint was cancelled")
	}
	if err != nil {
		// Upgraded workers receive the current matching memory launch config.
		// Transfer-state errors on their new transport must remain visible.
		var rejected *RelayRejected
		if relay.ProtocolVersion() < core.RelayProjectMemoryTransferProtocol && errors.As(err, &rejected) && rejected.Err.Code == core.RelayErrorCodeInvalidState {
			slog.Warn("worker has no project-memory endpoint; preserving memory through checkpoints only",
				"session_id", s.Materialized.SessionID)
			s.ProjectMemory = nil
			return nil
		}
		return err
	}
	resolver := NewUtilityModelConflictResolver(config, s.Materialized.SessionID)
	outcome, err := MergeAndSwapCanonical(ctx, target.CanonicalRoot, &baseline, &replica, resolver)
	if err != nil {
		return err
	}
	if outcome.Swapped == nil {
		slog.Warn("project memory changed during every canonical compare-and-swap attempt; checkpoint will continue",
			"session_id", s.Materialized.SessionID, "attempts", outcome.AttemptsExhausted)
		return nil
	}
	sync := *outcome.Swapped
	for _, resolution := range sync.Resolutions {
		slog.Warn("project memory conflict resolved", "session_id", s.Materialized.SessionID,
			"path", resolution.Conflict.Path, "resolution", resolution.Method.String())
		slog.Debug("project memory conflict source text", "session_id", s.Materialized.SessionID,
			"path", resolution.Conflict.Path, "base", resolution.Conflict.Base,
			"canonical", resolution.Conflict.Canonical, "replica", resolution.Conflict.Replica,
			"replica_wins", resolution.Conflict.ReplicaWins)
	}
	return installProjectMemoryAndNotify(ctx, relay, s.Materialized.SessionID, &baseline, &replica, sync)
}

// SyncTurnProjectMemory synchronizes on the bulk connection. Once a commit or
// delivery starts, wait for it to finish even if a checkpoint preempts the
// surrounding sync. Returns false when cancelled or when a tool prevented the
// Snapshot.
func SyncTurnProjectMemory(ctx context.Context, relay *RelayClient, target *sessiontypes.ProjectMemorySyncTarget, sessionID string, config *core.Config) (bool, error) {
	return syncTurnProjectMemory(ctx, relay, target, sessionID, config, nil)
}

func syncTurnProjectMemory(ctx context.Context, relay *RelayClient, target *sessiontypes.ProjectMemorySyncTarget, sessionID string, config *core.Config, cache *core.CanonicalMemoryMetaCache) (bool, error) {
	if cache == nil {
		cache = &core.CanonicalMemoryMetaCache{}
	}
	if relay.SupportsProjectMemoryDelta() {
		return syncTurnProjectMemoryDelta(ctx, relay, target, sessionID, config, cache)
	}
	resolver := NewUtilityModelConflictResolver(config, sessionID)
	resolutions := NewConflictResolutionSession(ctx)
	defer resolutions.Close()
	// A commit or delivery that has started runs to its end, whatever the
	// checkpoint does to ctx.
	started := context.WithoutCancel(ctx)
	readCanonical := func() (core.CanonicalMemory, bool, error) {
		return readCanonicalCancellable(ctx, target.CanonicalRoot)
	}
	dirtyRound := false
snapshot:
	for {
		version, absorbed, loaded, ok, err := readCanonicalMetaCancellable(ctx, target.CanonicalRoot, sessionID, cache)
		if err != nil {
			return false, err
		}
		if !ok || ctx.Err() != nil {
			return false, nil
		}
		taken, err := relay.ProjectMemoryTurnSnapshot(ctx, absorbed, version)
		if err != nil {
			return false, err
		}
		var base core.ProjectMemorySnapshot
		var id string
		var replica core.ProjectMemorySnapshot
		switch result := taken.(type) {
		case ProjectMemoryTurnSnapshotBusy:
			return false, nil
		case ProjectMemoryTurnSnapshotInSync:
			return true, nil
		case ProjectMemoryTurnSnapshotTaken:
			base, id, replica = result.Base, result.ID, result.Tree
		default:
			return false, fmt.Errorf("unexpected project-memory turn snapshot %T", taken)
		}
		var canonical core.CanonicalMemory
		if loaded != nil {
			canonical = *loaded
		} else {
			canonical, ok, err = readCanonical()
			if err != nil {
				return false, err
			}
			if !ok || ctx.Err() != nil {
				return false, nil
			}
			if !canonicalAbsorbedMatches(canonical, sessionID, absorbed) {
				continue snapshot
			}
		}
		for {
			if ctx.Err() != nil {
				return false, nil
			}
			merged, conflictResolutions, err := resolutions.MergeTurnTree(ctx, &base, &canonical.Tree, &replica, resolver)
			if err != nil {
				return false, err
			}
			if ctx.Err() != nil {
				return false, nil
			}
			expected := canonical
			tree := merged
			handout := id
			outcome, err := relayBlocking(started, "canonical commit task failed", func() (core.SwapOutcome, error) {
				return core.CommitCanonical(target.CanonicalRoot, &expected, sessionID, &tree, &handout)
			})
			if err != nil {
				return false, err
			}
			var version core.TreeVersion
			if outcome == core.SwapOutcomeSwapped {
				version = merged.Version()
			} else {
				previousAbsorbed, hadAbsorbed := canonical.Absorbed[sessionID]
				reread, ok, err := readCanonical()
				if err != nil {
					return false, err
				}
				if !ok {
					return false, nil
				}
				canonical = reread
				if current, has := canonical.Absorbed[sessionID]; has != hadAbsorbed || current != previousAbsorbed {
					continue snapshot
				}
				continue
			}
			if ctx.Err() != nil {
				return false, nil
			}
			// Every delivery, including a pull-only round, follows a commit
			// recording this handout as absorbed. A later Snapshot can fence
			// it.
			delivery, err := relay.DeliverProjectMemory(ctx, id, merged, version)
			if err != nil {
				return false, err
			}
			switch {
			case delivery == core.ProjectMemoryDeliveryOutcomeDirty && !dirtyRound:
				dirtyRound = true
				continue snapshot
			case delivery == core.ProjectMemoryDeliveryOutcomeDelivered:
				if notice, ok := replicaChangeNotice(merged, conflictResolutions, &replica, WorkerInstallOutcomeReplaced); ok {
					if err := enqueueProjectMemoryNotice(started, sessionID, notice); err != nil {
						return false, err
					}
				}
				return true, nil
			default:
				return true, nil
			}
		}
	}
}

func canonicalAbsorbedMatches(state core.CanonicalMemory, session string, absorbed *string) bool {
	value, found := state.Absorbed[session]
	return found == (absorbed != nil) && (!found || value == *absorbed)
}

func readCanonicalMetaCancellable(ctx context.Context, root, session string, cache *core.CanonicalMemoryMetaCache) (core.TreeVersion, *string, *core.CanonicalMemory, bool, error) {
	type result struct {
		version  core.TreeVersion
		absorbed *string
		loaded   *core.CanonicalMemory
		err      error
	}
	results := make(chan result, 1)
	go func() {
		version, absorbed, loaded, err := core.ReadCanonicalMemoryMeta(root, session, cache)
		results <- result{version, absorbed, loaded, err}
	}()
	select {
	case <-ctx.Done():
		return "", nil, nil, false, nil
	case r := <-results:
		return r.version, r.absorbed, r.loaded, true, r.err
	}
}

// readCanonicalCancellable reads the canonical state off the caller's
// goroutine; false when ctx ended first.
func readCanonicalCancellable(ctx context.Context, root string) (core.CanonicalMemory, bool, error) {
	type read struct {
		state core.CanonicalMemory
		err   error
	}
	reads := make(chan read, 1)
	go func() {
		state, err := core.ReadCanonicalState(root)
		reads <- read{state, err}
	}()
	select {
	case <-ctx.Done():
		return core.CanonicalMemory{}, false, nil
	case result := <-reads:
		// Rust's "canonical read task failed" names only a failed task; the
		// read's own error passes through as it is.
		if result.err != nil {
			return core.CanonicalMemory{}, false, result.err
		}
		return result.state, true, nil
	}
}

// syncTurnProjectMemoryDelta is SyncTurnProjectMemory for a protocol-111
// worker. The worker sends manifests; the daemon asks only for the contents
// the merge reads and sends back only the merged contents the worker does not
// already hold. The merge, the compare-and-swap commit and the
// handout/absorption rules are the same.
func syncTurnProjectMemoryDelta(ctx context.Context, relay *RelayClient, target *sessiontypes.ProjectMemorySyncTarget, sessionID string, config *core.Config, cache *core.CanonicalMemoryMetaCache) (bool, error) {
	resolver := NewUtilityModelConflictResolver(config, sessionID)
	resolutions := NewConflictResolutionSession(ctx)
	defer resolutions.Close()
	// A commit or delivery that has started runs to its end, whatever the
	// checkpoint does to ctx.
	started := context.WithoutCancel(ctx)
	dirtyRound := false
snapshot:
	for {
		version, absorbed, loaded, ok, err := readCanonicalMetaCancellable(ctx, target.CanonicalRoot, sessionID, cache)
		if err != nil {
			return false, err
		}
		if !ok || ctx.Err() != nil {
			return false, nil
		}
		taken, err := relay.ProjectMemoryTurnManifest(ctx, absorbed, version)
		if err != nil {
			return false, err
		}
		var manifest core.ProjectMemoryTurnManifest
		switch result := taken.(type) {
		case ProjectMemoryTurnManifestBusy:
			return false, nil
		case ProjectMemoryTurnManifestInSync:
			return true, nil
		case ProjectMemoryTurnManifestTaken:
			manifest = result.Manifest
		default:
			return false, fmt.Errorf("unexpected project-memory turn manifest %T", taken)
		}
		var canonical core.CanonicalMemory
		if loaded != nil {
			canonical = *loaded
		} else {
			canonical, ok, err = readCanonicalCancellable(ctx, target.CanonicalRoot)
			if err != nil {
				return false, err
			}
			if !ok || ctx.Err() != nil {
				return false, nil
			}
			if !canonicalAbsorbedMatches(canonical, sessionID, absorbed) {
				continue snapshot
			}
		}
		id := manifest.ID
		baseManifest := manifest.Base
		replicaManifest := baseManifest
		if manifest.Tree != nil {
			replicaManifest = *manifest.Tree
		}
		workerKnown := map[string]struct{}{}
		for _, known := range []core.ProjectMemoryManifest{baseManifest, replicaManifest} {
			for _, digest := range known {
				workerKnown[digest] = struct{}{}
			}
		}
		// Contents read from the worker stay valid across compare-and-swap
		// retries of this snapshot; only newly needed ones are requested.
		fetchedBlobs := map[string]string{}
		for {
			if ctx.Err() != nil {
				return false, nil
			}
			// Hashing the canonical tree is blocking work.
			type hashed struct {
				manifest core.ProjectMemoryManifest
				missing  []string
			}
			current, fetched := canonical, fetchedBlobs
			hashing, err := relayBlocking(started, "project-memory manifest task failed", func() (hashed, error) {
				canonicalManifest := current.Tree.Manifest()
				available := map[string]struct{}{}
				for _, digest := range canonicalManifest {
					available[digest] = struct{}{}
				}
				for digest := range fetched {
					available[digest] = struct{}{}
				}
				return hashed{
					manifest: canonicalManifest,
					missing:  core.MissingTurnMergeDigests(baseManifest, canonicalManifest, replicaManifest, available),
				}, nil
			})
			if err != nil {
				return false, err
			}
			canonicalManifest := hashing.manifest
			if len(hashing.missing) != 0 {
				blobs, err := relay.ReadProjectMemoryTurnBlobs(ctx, id, hashing.missing)
				if err != nil {
					return false, err
				}
				maps.Copy(fetchedBlobs, blobs)
			}
			if ctx.Err() != nil {
				return false, nil
			}
			merged, conflictResolutions, err := resolutions.MergeTurnManifest(ctx, baseManifest, &canonical.Tree, canonicalManifest, replicaManifest, fetchedBlobs, resolver)
			if err != nil {
				return false, err
			}
			if ctx.Err() != nil {
				return false, nil
			}
			expected := canonical
			tree := merged
			handout := id
			outcome, err := relayBlocking(started, "canonical commit task failed", func() (core.SwapOutcome, error) {
				return core.CommitCanonical(target.CanonicalRoot, &expected, sessionID, &tree, &handout)
			})
			if err != nil {
				return false, err
			}
			if outcome != core.SwapOutcomeSwapped {
				previousAbsorbed, hadAbsorbed := canonical.Absorbed[sessionID]
				reread, ok, err := readCanonicalCancellable(ctx, target.CanonicalRoot)
				if err != nil {
					return false, err
				}
				if !ok {
					return false, nil
				}
				canonical = reread
				if current, has := canonical.Absorbed[sessionID]; has != hadAbsorbed || current != previousAbsorbed {
					continue snapshot
				}
				continue
			}
			if ctx.Err() != nil {
				return false, nil
			}
			type built struct {
				manifest core.ProjectMemoryManifest
				version  core.TreeVersion
				delta    core.ProjectMemoryDeliverDelta
			}
			delivery, err := relayBlocking(started, "project-memory delta task failed", func() (built, error) {
				mergedManifest := merged.Manifest()
				blobs := map[string]string{}
				for path, content := range merged.Files {
					digest := mergedManifest[path]
					if _, known := workerKnown[digest]; !known {
						blobs[digest] = content
					}
				}
				return built{
					manifest: mergedManifest,
					version:  merged.Version(),
					delta:    core.ProjectMemoryDeliverDelta{Manifest: mergedManifest, Blobs: blobs},
				}, nil
			})
			if err != nil {
				return false, err
			}
			// Every delivery, including a pull-only round, follows a commit
			// recording this handout as absorbed. A later Snapshot can fence
			// it.
			outcomeOfDelivery, err := relay.DeliverProjectMemoryDelta(ctx, id, delivery.delta, delivery.version)
			if err != nil {
				return false, err
			}
			switch {
			case outcomeOfDelivery == core.ProjectMemoryDeliveryOutcomeDirty && !dirtyRound:
				dirtyRound = true
				continue snapshot
			case outcomeOfDelivery == core.ProjectMemoryDeliveryOutcomeDelivered:
				if notice, ok := replicaChangeNoticeFromManifests(merged, delivery.manifest, conflictResolutions, replicaManifest); ok {
					if err := enqueueProjectMemoryNotice(started, sessionID, notice); err != nil {
						return false, err
					}
				}
				return true, nil
			default:
				return true, nil
			}
		}
	}
}

func installProjectMemoryAndNotify(ctx context.Context, worker ProjectMemoryWorker, sessionID string, baseline *core.ProjectMemorySnapshot, replica *core.ProjectMemorySnapshot, sync CanonicalSync) error {
	if ctx.Err() != nil {
		return core.OperationCancelled("project-memory synchronization for checkpoint was cancelled")
	}
	install, installed, err := InstallMergedTree(ctx, worker, baseline, replica, sync.Tree)
	if err != nil {
		if ctx.Err() != nil {
			return core.OperationCancelled("project-memory synchronization for checkpoint was cancelled")
		}
		return err
	}
	if installed && install == WorkerInstallOutcomeReplicaChanged {
		slog.Debug("worker project-memory replica changed after the snapshot; skipped installing the merged tree",
			"session_id", sessionID)
	}
	if !installed {
		return nil
	}
	notice, ok := sync.replicaChangeNotice(replica, install)
	if !ok {
		return nil
	}
	return enqueueProjectMemoryNotice(ctx, sessionID, notice)
}

func enqueueProjectMemoryNotice(ctx context.Context, sessionID string, notice ReplicaChangeNotice) error {
	// Give each successful installation its own occurrence key so recurring
	// A -> B -> A -> B transitions are never suppressed by prior accepted
	// rows; mailbox delivery reuses this persisted key across all worker
	// retries.
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return fmt.Errorf("generate project-memory notice nonce: %w", err)
	}
	key := fmt.Sprintf("project-memory:%s:%s:%s:%s", sessionID, string(notice.Before), string(notice.After), core.LowerHex(nonce[:]))
	createdAt := time.Now().UnixMilli()
	if createdAt < 0 {
		createdAt = 0
	}
	event := core.MailboxEvent{
		Key:         key,
		Source:      "project-memory",
		Wake:        false,
		CreatedAtMs: uint64(createdAt),
		Body:        core.MailboxEventBodyPlainText{Text: notice.Text},
	}
	_, queuedErr := relayBlocking(ctx, "project-memory notice enqueue task failed", func() (struct{}, error) {
		encoded, err := core.SerdeJSON(event)
		if err != nil {
			return struct{}{}, err
		}
		outcome, err := store.EnqueueMailboxEvent(event.Key, sessionID, string(encoded), false, false)
		if err != nil {
			return struct{}{}, err
		}
		if _, gone := outcome.(store.EnqueuedTargetGone); gone {
			return struct{}{}, errors.New("target session no longer exists")
		}
		return struct{}{}, nil
	})
	if queuedErr != nil {
		slog.Warn("could not enqueue project-memory change notice after installing the replica",
			"session_id", sessionID, "event_key", key, "error", queuedErr.Error())
	}
	return nil
}

func RelayDesynchronized(err error) bool {
	return errorChainAny(err, func(cause error) bool {
		rejected, ok := cause.(*RelayRejected)
		return ok && rejected.IsDesynchronized()
	})
}

func ProjectionIntegrityFailure(err error) bool {
	return errorChainAny(err, func(cause error) bool {
		_, ok := cause.(core.ProjectionIntegrityError)
		return ok
	})
}

// errorChainAny is anyhow's `error.chain().any(..)`: visit reports whether a
// cause matches, and every error reachable through Unwrap is a cause.
func errorChainAny(err error, visit func(error) bool) bool {
	for err != nil {
		if visit(err) {
			return true
		}
		switch wrapped := err.(type) {
		case interface{ Unwrap() error }:
			err = wrapped.Unwrap()
		case interface{ Unwrap() []error }:
			for _, inner := range wrapped.Unwrap() {
				if errorChainAny(inner, visit) {
					return true
				}
			}
			return false
		default:
			return false
		}
	}
	return false
}

// workerReportOwner belongs to one session actor, across its reconnects.
// Its mutex decides which attachment's task is current. Overlapping writes
// are safe: the spool writer deduplicates event IDs across all destinations,
// and the worker's acknowledgement decides which caller logs.
// A cancelled task stops waiting for the spool writer and never acknowledges.
type workerReportOwner struct {
	mu         sync.Mutex
	sessionID  string
	ctx        context.Context
	cancel     context.CancelFunc
	taskCancel context.CancelFunc
	task       *core.JoinHandle[struct{}]
}
type workerReportOwnerKey struct{}

func newWorkerReportOwner(parent context.Context, sessionID string) *workerReportOwner {
	ctx, cancel := context.WithCancel(parent)
	return &workerReportOwner{ctx: ctx, cancel: cancel, sessionID: sessionID}
}
func (o *workerReportOwner) start(target sessiontypes.RelaySessionTarget, page core.RelayResponsePayloadCrashReports, logs bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.ctx.Err() != nil {
		return
	}
	if o.taskCancel != nil {
		o.taskCancel()
	}
	taskCtx, cancel := context.WithCancel(o.ctx)
	o.taskCancel = cancel
	spec := target.Spec.Clone()
	// Report reads can take long, so they use the bulk SSH lane as live sync
	// does, never a control session.
	if bulk, ok := spec.SSHBulkVariant(); ok {
		spec = bulk
	}
	o.task = core.Spawn(func() struct{} {
		defer cancel()
		defer func() {
			if p := async.CapturePanic(recover()); p != nil {
				slog.Error("session worker reporting task panicked", "session_id", target.SessionID, "panic", p.Error(), "stack", p.Stack)
			}
		}()
		client, err := ConnectRelayClient(taskCtx, &spec, target.SessionID)
		if err == nil {
			defer client.Close()
			if client.ProtocolVersion() >= core.RelayCrashReportsProtocol {
				err = reportWorkerCrashPages(taskCtx, client, target.SessionID, page)
			}
			if logs && client.ProtocolVersion() >= core.RelayWorkerLogReportsProtocol && taskCtx.Err() == nil && client.abandoned == nil && (err == nil || !RelayTransportDeadMarks(err)) {
				err = errors.Join(err, reportWorkerLogPages(taskCtx, client, target.SessionID))
			}
		}
		if err != nil && taskCtx.Err() == nil {
			slog.Warn("session worker reporting failed; reports remain for the next attachment", "session_id", target.SessionID, "error", err)
		}
		return struct{}{}
	})
}
func (o *workerReportOwner) stop() { o.cancel() }

func validWorkerLogPage(cursor string, reports []core.RelayWorkerLogReport) bool {
	for _, r := range reports {
		if !telemetry.ValidWorkerLogNonce(r.Nonce) || r.Nonce <= cursor {
			return false
		}
		cursor = r.Nonce
	}
	return true
}

func reportWorkerLogPages(ctx context.Context, client *RelayClient, sessionID string) error {
	cursor := ""
	for {
		page, err := client.WorkerLogReports(ctx, []string{}, cursor)
		if err != nil || len(page.Reports) == 0 {
			return err
		}
		if !validWorkerLogPage(cursor, page.Reports) {
			return errors.New("invalid worker log report cursor")
		}
		ack := make([]string, 0, len(page.Reports))
		for _, r := range page.Reports {
			if err := ctx.Err(); err != nil {
				return err
			}
			cursor = r.Nonce
			decision := telemetry.StartDecision()
			if decision.Unavailable {
				continue
			}
			e, destination, ok, field := telemetry.WorkerLogEvent(r, decision)
			if ok {
				if err := telemetry.WriteActive(ctx, e, destination); err != nil {
					continue
				}
			} else if field != "" {
				slog.Warn("invalid worker log report", "session_id", sessionID, "field", field)
			}
			ack = append(ack, r.Nonce)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(ack) > 0 {
			if _, err := client.WorkerLogReports(context.WithoutCancel(ctx), ack, ""); err != nil {
				return err
			}
		}
	}
}
