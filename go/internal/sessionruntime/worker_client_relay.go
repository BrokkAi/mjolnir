// Port of mj-session-runtime/src/worker_client/relay.rs.

package sessionruntime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"math/bits"
	"slices"
	"strings"
	"time"

	acpunstable "github.com/BrokkAi/acp-go/schema/unstable"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ProjectMemoryTurnSnapshotResult is the worker's turn Snapshot outcome,
// including an in-flight tool call: a sealed interface over
// ProjectMemoryTurnSnapshotBusy, ProjectMemoryTurnSnapshotInSync and
// ProjectMemoryTurnSnapshotTaken.
//
//sumtype:decl
type ProjectMemoryTurnSnapshotResult interface{ isProjectMemoryTurnSnapshotResult() }

// ProjectMemoryTurnSnapshotBusy: the worker is busy; try later.
type ProjectMemoryTurnSnapshotBusy struct{}

// ProjectMemoryTurnSnapshotInSync: the replica is in sync with the baseline.
type ProjectMemoryTurnSnapshotInSync struct{}

// ProjectMemoryTurnSnapshotTaken: a snapshot of the replica.
type ProjectMemoryTurnSnapshotTaken struct {
	Base core.ProjectMemorySnapshot
	ID   string
	Tree core.ProjectMemorySnapshot
}

func (ProjectMemoryTurnSnapshotBusy) isProjectMemoryTurnSnapshotResult()   {}
func (ProjectMemoryTurnSnapshotInSync) isProjectMemoryTurnSnapshotResult() {}
func (ProjectMemoryTurnSnapshotTaken) isProjectMemoryTurnSnapshotResult()  {}

// ProjectMemoryTurnManifestResult is the worker's protocol-111 turn Snapshot
// outcome: manifests, not trees. A sealed interface over
// ProjectMemoryTurnManifestBusy, ProjectMemoryTurnManifestInSync and
// ProjectMemoryTurnManifestTaken.
//
//sumtype:decl
type ProjectMemoryTurnManifestResult interface{ isProjectMemoryTurnManifestResult() }

// ProjectMemoryTurnManifestBusy: the worker is busy; try later.
type ProjectMemoryTurnManifestBusy struct{}

// ProjectMemoryTurnManifestInSync: the replica is in sync with the baseline.
type ProjectMemoryTurnManifestInSync struct{}

// ProjectMemoryTurnManifestTaken (Rust's `Manifest`): the frozen snapshot's
// manifests.
type ProjectMemoryTurnManifestTaken struct {
	Manifest core.ProjectMemoryTurnManifest
}

func (ProjectMemoryTurnManifestBusy) isProjectMemoryTurnManifestResult()   {}
func (ProjectMemoryTurnManifestInSync) isProjectMemoryTurnManifestResult() {}
func (ProjectMemoryTurnManifestTaken) isProjectMemoryTurnManifestResult()  {}

// errMemoryCancelled is what a cancelled project-memory transfer reports.
var errMemoryCancelled = core.OperationCancelled("project-memory synchronization cancelled")

// relayBlocking runs work as Rust runs `spawn_blocking`: off the caller's
// goroutine, the caller waiting for it or for ctx. A panic in work is the
// failure taskFailed names.
func relayBlocking[T any](ctx context.Context, taskFailed string, work func() (T, error)) (T, error) {
	type outcome struct {
		value T
		err   error
	}
	joined, err := core.SpawnBlockingIn(ctx, func() outcome {
		value, err := work()
		return outcome{value: value, err: err}
	}).Join(ctx)
	if err != nil {
		var zero T
		return zero, fmt.Errorf("%s: %w", taskFailed, err)
	}
	return joined.value, joined.err
}

// relayBase64Decode is the base64 crate's STANDARD engine: padded, canonical,
// and with no line breaks, which Go's decoder would otherwise skip.
func relayBase64Decode(text string) ([]byte, error) {
	if index := strings.IndexAny(text, "\r\n"); index >= 0 {
		return nil, fmt.Errorf("Invalid symbol %d, offset %d.", text[index], index)
	}
	return base64.StdEncoding.Strict().DecodeString(text)
}

// projectMemoryTransfer owns a staged transfer until completion or an
// acknowledged abort. Closing it without completing invalidates the existing
// connection owner.
type projectMemoryTransfer struct {
	client *RelayClient
	id     uint64
}

func (t *projectMemoryTransfer) call(ctx context.Context, action core.ProjectMemoryTransferAction) (core.ProjectMemoryTransferResult, error) {
	payload, err := t.client.Call(ctx, core.RelayRequestProjectMemoryTransfer{Action: action})
	if err != nil {
		return nil, err
	}
	if transfer, ok := payload.(core.RelayResponsePayloadProjectMemoryTransfer); ok {
		return transfer.Result, nil
	}
	return nil, errors.New("relay returned an unexpected project-memory transfer response")
}

func (t *projectMemoryTransfer) abort(ctx context.Context, err error) error {
	if t.client.abandoned != nil || RelayTransportDeadMarks(err) {
		// Close closes the connection and lets its worker clean up staging.
		// An abort cannot succeed here and would obscure the primary cause.
		return err
	}
	result, callErr := t.call(ctx, core.ProjectMemoryTransferActionAbort{TransferID: t.id})
	if callErr == nil {
		if aborted, ok := result.(core.ProjectMemoryTransferResultAborted); ok && aborted.TransferID == t.id {
			t.client = nil
			return err
		}
	}
	outcome := fmt.Sprintf("Ok(%+v)", result)
	if callErr != nil {
		outcome = fmt.Sprintf("Err(%s)", callErr.Error())
	}
	return fmt.Errorf("abort project-memory transfer failed: %s: %w", outcome, err)
}

func (t *projectMemoryTransfer) complete() {
	t.client = nil
}

// close is Rust's Drop.
func (t *projectMemoryTransfer) close() {
	if client := t.client; client != nil {
		t.client = nil
		client.abandoned = relayAbandoned("project-memory transfer was abandoned; reconnect the relay")
		if client.input != nil {
			_ = client.input.Close()
			client.input = nil
		}
	}
}

// bulkConnectionError: a disposable proxy cannot prove that the worker or its
// Control transport died. Preserve typed protocol/application errors, but
// keep restart markers local.
func bulkConnectionError(err error) error {
	if err == nil {
		return nil
	}
	if RelayTransportDeadMarks(err) {
		return fmt.Errorf("bulk relay connection failed: %s", err.Error())
	}
	return err
}

// withBulk runs operation on the bulk connection. Bulk failures belong to the
// disposable connection, never the Control owner.
func withBulk[T any](ctx context.Context, c *RelayClient, operation func(ctx context.Context, bulk *RelayClient) (T, error)) (T, error) {
	var zero T
	if c.abandoned != nil {
		return zero, errors.New(*c.abandoned)
	}
	if c.bulkSpec == nil {
		return operation(ctx, c)
	}
	bulk, err := ConnectRelayClientWithTimeouts(ctx, c.bulkSpec, c.sessionID, c.requestTimeout, relayHandshakeTimeout)
	if err != nil {
		return zero, bulkConnectionError(err)
	}
	bulk.SetAdoptionWaitProgress(c.adoptionWaitProgress)
	result, err := operation(ctx, bulk)
	err = bulkConnectionError(err)
	if detachErr := bulk.Detach(ctx); detachErr != nil {
		slog.Warn("detach bulk relay", "session_id", c.sessionID, "error", detachErr.Error())
	}
	return result, err
}

func (c *RelayClient) callBulk(ctx context.Context, request core.RelayRequest) (core.RelayResponsePayload, error) {
	if !core.RelayRequestSupportedAt(request, c.protocolVersion) {
		return c.Call(ctx, request)
	}
	return withBulk(ctx, c, func(ctx context.Context, bulk *RelayClient) (core.RelayResponsePayload, error) {
		return bulk.Call(ctx, request)
	})
}

func (c *RelayClient) WorkerLogReports(ctx context.Context, acknowledge []string, after string, probe bool) (core.RelayResponsePayloadWorkerLogReports, error) {
	payload, err := c.Call(ctx, core.RelayRequestWorkerLogReports{Acknowledge: acknowledge, After: after, Probe: probe})
	if err != nil {
		return core.RelayResponsePayloadWorkerLogReports{}, err
	}
	if reports, ok := payload.(core.RelayResponsePayloadWorkerLogReports); ok {
		return reports, nil
	}
	return core.RelayResponsePayloadWorkerLogReports{}, errors.New("relay returned an unexpected worker log reports response")
}

func (c *RelayClient) CrashReports(ctx context.Context, acknowledge []string, after string) (core.RelayResponsePayloadCrashReports, error) {
	payload, err := c.Call(ctx, core.RelayRequestCrashReports{Acknowledge: acknowledge, After: after})
	if err != nil {
		return core.RelayResponsePayloadCrashReports{}, err
	}
	if reports, ok := payload.(core.RelayResponsePayloadCrashReports); ok {
		return reports, nil
	}
	return core.RelayResponsePayloadCrashReports{}, errors.New("relay returned an unexpected crash reports response")
}

func (c *RelayClient) CPUUsage(ctx context.Context) (*core.SessionCpuUsage, error) {
	if !core.RelayRequestSupportedAt(core.RelayRequestCpuUsage{}, c.protocolVersion) {
		return nil, nil
	}
	payload, err := c.Call(ctx, core.RelayRequestCpuUsage{})
	if err != nil {
		return nil, err
	}
	if usage, ok := payload.(core.RelayResponsePayloadCpuUsage); ok {
		return usage.Usage, nil
	}
	return nil, errors.New("relay returned an unexpected CPU usage response")
}

func (c *RelayClient) HistoryRequests(ctx context.Context) ([]core.HistoryRequest, error) {
	if !core.RelayRequestSupportedAt(core.RelayRequestHistoryRequests{}, c.protocolVersion) {
		return []core.HistoryRequest{}, nil
	}
	payload, err := c.Call(ctx, core.RelayRequestHistoryRequests{})
	if err != nil {
		return nil, err
	}
	if requests, ok := payload.(core.RelayResponsePayloadHistoryRequests); ok {
		return requests.Requests, nil
	}
	return nil, errors.New("relay returned an unexpected history queue response")
}

func (c *RelayClient) CompleteHistoryRequest(ctx context.Context, result core.HistoryResult) error {
	payload, err := c.Call(ctx, core.RelayRequestCompleteHistoryRequest{Result: result})
	if err != nil {
		return err
	}
	if _, ok := payload.(core.RelayResponsePayloadHistoryRequestCompleted); ok {
		return nil
	}
	return errors.New("relay returned an unexpected history completion response")
}

func (c *RelayClient) GuardianRequests(ctx context.Context) ([]core.GuardianReviewRequest, error) {
	if !core.RelayRequestSupportedAt(core.RelayRequestGuardianRequests{}, c.protocolVersion) {
		return []core.GuardianReviewRequest{}, nil
	}
	payload, err := c.Call(ctx, core.RelayRequestGuardianRequests{})
	if err != nil {
		return nil, err
	}
	if requests, ok := payload.(core.RelayResponsePayloadGuardianRequests); ok {
		return requests.Requests, nil
	}
	return nil, errors.New("relay returned an unexpected guardian queue response")
}

func (c *RelayClient) CompleteGuardianRequest(ctx context.Context, result core.GuardianReviewResult) error {
	if !core.RelayRequestSupportedAt(core.RelayRequestGuardianRequests{}, c.protocolVersion) {
		return errors.New("worker does not support guardian review completion")
	}
	payload, err := c.Call(ctx, core.RelayRequestCompleteGuardianRequest{Result: result})
	if err != nil {
		return err
	}
	if _, ok := payload.(core.RelayResponsePayloadGuardianRequestCompleted); ok {
		return nil
	}
	return errors.New("relay returned an unexpected guardian completion response")
}

func (c *RelayClient) SessionID() string { return c.sessionID }

func (c *RelayClient) SupportsProjectMemorySync() bool {
	return core.RelayRequestSupportedAt(core.RelayRequestProjectMemorySnapshot{}, c.protocolVersion)
}

func (c *RelayClient) SupportsSlopcopLoginSync() bool {
	return core.RelayRequestSupportedAt(core.RelayRequestSlopcopLoginState{}, c.protocolVersion)
}

// SkillsArchiveFormat is the skills archive format this session's worker
// reads. A worker from before `RELAY_GZIP_SKILLS_PROTOCOL` reads only the
// uncompressed format.
func (c *RelayClient) SkillsArchiveFormat() core.SkillsArchiveFormat {
	if c.protocolVersion >= core.RelayGzipSkillsProtocol {
		return core.SkillsArchiveFormatGzip
	}
	return core.SkillsArchiveFormatPlain
}

func (c *RelayClient) RelayVersion() string { return c.relayVersion }

// WorkerBuild is the content address of the executable serving this
// connection, or nil from a worker too old to report one. A controller reads
// nil as outdated: it predates the field, so it predates this controller.
func (c *RelayClient) WorkerBuild() *string { return c.workerBuild }

func (c *RelayClient) ProtocolVersion() uint32 { return c.protocolVersion }

// KnownStateDigest is the digest of the operational state this connection
// last received.
func (c *RelayClient) KnownStateDigest() *string {
	if c.knownState == nil {
		return nil
	}
	digest := c.knownState.Digest
	return &digest
}

func (c *RelayClient) LatestOrdinal() uint64 { return c.latestOrdinal }

func (c *RelayClient) LatestDigest() string { return c.latestDigest }

func (c *RelayClient) Attach(ctx context.Context, afterOrdinal uint64, afterDigest string) (client.RelayAttachment, error) {
	request := c.attachRequest(afterOrdinal, afterDigest)
	replies, err := c.CallMany(ctx, []core.RelayRequest{request})
	if err != nil {
		return client.RelayAttachment{}, err
	}
	if err := replies[0].Err; err != nil {
		return client.RelayAttachment{}, fmt.Errorf("relay %s could not perform attach: %w", c.relayVersion, err)
	}
	return c.decodeAttachment(request, replies[0])
}

// receivedState is a state the worker sent, with what this connection adds
// to it.
func (c *RelayClient) receivedState(state core.RelayOperationalState) core.RelayOperationalState {
	protocol := c.protocolVersion
	state.RelayProtocolVersion = &protocol
	state.TurnImminent = turnImminentOf(&state, core.EpochMillis())
	return state
}

// sameButForAcknowledgement reports whether two states a worker sent differ at
// most in how far this host has acknowledged its journal.
func sameButForAcknowledgement(a, b core.RelayOperationalState) bool {
	a.AcknowledgedThrough, a.AcknowledgedDigest = b.AcknowledgedThrough, b.AcknowledgedDigest
	return core.ValueEqual(a, b)
}

// turnImminentOf is the worker's own TurnImminent, or the answer for an older
// worker that publishes only when the task settled. That time is from the
// worker's clock and is compared with this host's, so clock skew can end the
// window early; the comparison goes away with the older worker, which is
// replaced once it is idle.
func turnImminentOf(state *core.RelayOperationalState, nowMs int64) bool {
	if state.TaskSettledAtMs == nil {
		return state.TurnImminent
	}
	age := core.SaturatingSubInt64(nowMs, *state.TaskSettledAtMs)
	return age >= 0 && age <= core.ImminentTurnWindowMs
}

func (c *RelayClient) attachRequest(afterOrdinal uint64, afterDigest string) core.RelayRequest {
	var knownStateDigest *string
	if c.protocolVersion >= core.RelayStateDigestProtocol && c.knownState != nil {
		digest := c.knownState.Digest
		knownStateDigest = &digest
	}
	return core.RelayRequestAttach{
		AfterOrdinal:     afterOrdinal,
		AfterDigest:      afterDigest,
		KnownStateDigest: knownStateDigest,
	}
}

func (c *RelayClient) decodeAttachment(request core.RelayRequest, reply RelayReply) (client.RelayAttachment, error) {
	attach, ok := request.(core.RelayRequestAttach)
	if !ok {
		return client.RelayAttachment{}, errors.New("expected attach request")
	}
	var (
		state          core.SharedSnapshot[core.RelayOperationalState]
		events         []core.RelayEvent
		throughOrdinal uint64
		throughDigest  string
		clock          core.WorkerClock
		arrivedAtMs    *int64
	)
	switch response := reply.Value.(type) {
	case core.RelayResponsePayloadAttached:
		clock = reply.workerClock(response.WorkerTimeMs)
		received, stateClock := c.receivedState(response.State), clock
		if held := c.knownState; held != nil && sameButForAcknowledgement(held.Received, received) {
			// The worker sends its state again after an acknowledgement. Measured
			// again, its times would move by the difference between the two
			// answers' delays, and the same state would look like a new one.
			stateClock, arrivedAtMs = held.Clock, held.ArrivedAtMs
		} else if response.WorkerTimeMs != nil {
			receivedMs := reply.receivedMs
			arrivedAtMs = &receivedMs
		}
		state = core.NewSharedSnapshot(received.OnThisClock(stateClock))
		if response.StateDigest != nil {
			c.knownState = &knownRelayState{Digest: *response.StateDigest, State: state, Received: received, Clock: stateClock, ArrivedAtMs: arrivedAtMs}
		} else {
			c.knownState = nil
		}
		events, throughOrdinal, throughDigest = response.Events, response.ThroughOrdinal, response.ThroughDigest
	case core.RelayResponsePayloadAttachedWithKnownState:
		if c.knownState == nil || attach.KnownStateDigest == nil || c.knownState.Digest != *attach.KnownStateDigest {
			return client.RelayAttachment{}, errors.New("relay answered with a state this connection does not hold")
		}
		clock = reply.workerClock(response.WorkerTimeMs)
		state, arrivedAtMs = c.knownState.State, c.knownState.ArrivedAtMs
		// An older worker resends nothing when the window it opened ends.
		if imminent := turnImminentOf(state.Get(), core.EpochMillis()); imminent != state.Get().TurnImminent {
			operational := *state.Get()
			operational.TurnImminent = imminent
			state = core.NewSharedSnapshot(operational)
			c.knownState.State = state
		}
		events, throughOrdinal, throughDigest = response.Events, response.ThroughOrdinal, response.ThroughDigest
	default:
		return client.RelayAttachment{}, errors.New("relay returned an unexpected attach response")
	}
	cursor := core.RelayCursor{Ordinal: attach.AfterOrdinal, Digest: attach.AfterDigest}
	for index := range events {
		event := &events[index]
		if err := core.ValidateRelayEvent(cursor.Ordinal, cursor.Digest, event); err != nil {
			return client.RelayAttachment{}, &RelayEventVerificationError{
				Ordinal: event.Ordinal,
				Err:     fmt.Errorf("verify relay attachment event chain: %w", err),
			}
		}
		cursor.Ordinal = event.Ordinal
		cursor.Digest = event.Digest
	}
	if cursor.Ordinal != throughOrdinal || cursor.Digest != throughDigest {
		return client.RelayAttachment{}, &RelayEventVerificationError{
			Ordinal: throughOrdinal,
			Err:     errors.New("relay attachment frontier does not match its event chain"),
		}
	}
	c.latestOrdinal = state.Get().LatestOrdinal
	c.latestDigest = state.Get().LatestDigest
	return client.RelayAttachment{
		State:            state,
		StateArrivedAtMs: arrivedAtMs,
		Events:           events,
		ThroughOrdinal:   throughOrdinal,
		ThroughDigest:    throughDigest,
		Clock:            clock,
	}, nil
}

// BeginCatchUp starts a bounded catch-up by capturing the relay frontier
// before the caller applies anything. Callers persist FirstPage, request
// further pages with NextCatchUpPage, and may acknowledge the fixed frontier
// after all of those pages are durable.
func (c *RelayClient) BeginCatchUp(ctx context.Context, afterOrdinal uint64, afterDigest string) (RelayCatchUp, error) {
	first, err := c.Attach(ctx, afterOrdinal, afterDigest)
	if err != nil {
		return RelayCatchUp{}, err
	}
	return catchUpFromAttachment(afterOrdinal, afterDigest, first)
}

func catchUpFromAttachment(afterOrdinal uint64, afterDigest string, first client.RelayAttachment) (RelayCatchUp, error) {
	frontier := core.RelayCursor{
		Ordinal: first.State.Get().LatestOrdinal,
		Digest:  first.State.Get().LatestDigest,
	}
	previous := core.RelayCursor{Ordinal: afterOrdinal, Digest: afterDigest}
	firstPage, err := ClipCatchUpPage(RelayEventPage{
		Events:         first.Events,
		ThroughOrdinal: first.ThroughOrdinal,
		ThroughDigest:  first.ThroughDigest,
		Clock:          first.Clock,
	}, &previous, &frontier)
	if err != nil {
		return RelayCatchUp{}, &RelayEventVerificationError{Ordinal: frontier.Ordinal, Err: err}
	}
	return RelayCatchUp{State: first.State, StateArrivedAtMs: first.StateArrivedAtMs, Frontier: frontier, FirstPage: firstPage}, nil
}

// NextCatchUpPage fetches the next bounded page without chasing events that
// arrived after frontier was captured. A response may contain such newer
// events; the returned page is clipped at the exact ordinal-and-digest
// frontier.
func (c *RelayClient) NextCatchUpPage(ctx context.Context, previous *core.RelayCursor, frontier *core.RelayCursor) (RelayEventPage, error) {
	if previous.Ordinal >= frontier.Ordinal {
		return RelayEventPage{}, errors.New("relay catch-up is already at its fixed frontier")
	}
	attachment, err := c.Attach(ctx, previous.Ordinal, previous.Digest)
	if err != nil {
		return RelayEventPage{}, err
	}
	page, err := ClipCatchUpPage(RelayEventPage{
		Events:         attachment.Events,
		ThroughOrdinal: attachment.ThroughOrdinal,
		ThroughDigest:  attachment.ThroughDigest,
		Clock:          attachment.Clock,
	}, previous, frontier)
	if err != nil {
		return RelayEventPage{}, &RelayEventVerificationError{Ordinal: frontier.Ordinal, Err: err}
	}
	return page, nil
}

func (c *RelayClient) Acknowledge(ctx context.Context, throughOrdinal uint64, throughDigest string) (core.RelayCursor, error) {
	payload, err := c.CallWithTimeout(ctx, core.RelayRequestAcknowledge{ThroughOrdinal: throughOrdinal, ThroughDigest: throughDigest}, relayAcknowledgeTimeout)
	if err != nil {
		return core.RelayCursor{}, err
	}
	if acknowledged, ok := payload.(core.RelayResponsePayloadAcknowledged); ok {
		return core.RelayCursor{Ordinal: acknowledged.ThroughOrdinal, Digest: acknowledged.ThroughDigest}, nil
	}
	return core.RelayCursor{}, errors.New("relay returned an unexpected acknowledgement response")
}

func (c *RelayClient) Status(ctx context.Context) (core.RelayOperationalState, error) {
	payload, err := c.Call(ctx, core.RelayRequestStatus{})
	if err != nil {
		return core.RelayOperationalState{}, err
	}
	if status, ok := payload.(core.RelayResponsePayloadStatus); ok {
		state := c.receivedState(status.State)
		c.latestOrdinal = state.LatestOrdinal
		c.latestDigest = state.LatestDigest
		return state, nil
	}
	return core.RelayOperationalState{}, errors.New("relay returned an unexpected status response")
}

// CredentialState returns the fingerprint and freshness of this session's
// harness credentials without exposing the credential bytes.
func (c *RelayClient) CredentialState(ctx context.Context) (core.CredentialSnapshot, error) {
	payload, err := c.Call(ctx, core.RelayRequestCredentialState{})
	if err != nil {
		return core.CredentialSnapshot{}, err
	}
	return credentialSnapshot(payload)
}

func (c *RelayClient) AwsCredentialsState(ctx context.Context) (core.CredentialSnapshot, error) {
	payload, err := c.Call(ctx, core.RelayRequestAwsCredentialsState{})
	if err != nil {
		return core.CredentialSnapshot{}, err
	}
	return credentialSnapshot(payload)
}

func (c *RelayClient) InstallAwsCredentials(ctx context.Context, credentials *core.AwsCredentials) (core.CredentialSnapshot, error) {
	encoded, err := credentials.Encode()
	if err != nil {
		return core.CredentialSnapshot{}, err
	}
	// A worker before protocol 55 rejects the unknown field.
	var scope *core.AwsCredentialScope
	if c.protocolVersion >= core.RelayAwsCredentialsRemovalProtocol {
		scope = credentials.Scope()
	}
	payload, err := c.Call(ctx, core.RelayRequestInstallAwsCredentials{
		Data:  base64.StdEncoding.EncodeToString(encoded),
		Scope: scope,
	})
	if err != nil {
		return core.CredentialSnapshot{}, err
	}
	return credentialSnapshot(payload)
}

// AwsCredentialsScope is the scope the worker recorded beside the session's
// AWS credentials; nil when none. Needs a worker at relay protocol 55 or
// later.
func (c *RelayClient) AwsCredentialsScope(ctx context.Context) (*core.AwsCredentialScope, error) {
	payload, err := c.Call(ctx, core.RelayRequestAwsCredentialsScope{})
	if err != nil {
		return nil, err
	}
	if scope, ok := payload.(core.RelayResponsePayloadAwsCredentialsScope); ok {
		return scope.Scope, nil
	}
	return nil, errors.New("relay returned an unexpected AWS credential scope response")
}

// RemoveAwsCredentials deletes the session's AWS credentials. Needs a worker
// at relay protocol 55 or later.
func (c *RelayClient) RemoveAwsCredentials(ctx context.Context) (core.CredentialSnapshot, error) {
	payload, err := c.Call(ctx, core.RelayRequestRemoveAwsCredentials{})
	if err != nil {
		return core.CredentialSnapshot{}, err
	}
	return credentialSnapshot(payload)
}

// ReadRetiredLoginsAfter reads this session's retired logins after the
// given id. Callers must keep these bytes out of durable relay observations,
// logs, and archives. The booleans are Rust's tuple: the relay's `has_more`
// and `deferred`.
func (c *RelayClient) ReadRetiredLoginsAfter(ctx context.Context, after *string) (logins []core.RetiredLoginSnapshot, complete bool, deferred bool, err error) {
	request := core.RelayRequestReadRetiredLogins{After: after}
	if !core.RelayRequestSupportedAt(request, c.protocolVersion) {
		return []core.RetiredLoginSnapshot{}, false, false, nil
	}
	payload, err := c.Call(ctx, request)
	if err != nil {
		return nil, false, false, err
	}
	if retired, ok := payload.(core.RelayResponsePayloadRetiredLogins); ok {
		return retired.Logins, retired.HasMore, retired.Deferred, nil
	}
	return nil, false, false, errors.New("relay returned an unexpected retired login response")
}

func (c *RelayClient) AckRetiredLogin(ctx context.Context, id string, fingerprint string) error {
	payload, err := c.Call(ctx, core.RelayRequestAckRetiredLogin{ID: id, Fingerprint: fingerprint})
	if err != nil {
		return err
	}
	if _, ok := payload.(core.RelayResponsePayloadRetiredLoginAcknowledged); ok {
		return nil
	}
	return errors.New("relay returned an unexpected retired login acknowledgement")
}

func (c *RelayClient) ReadCredentials(ctx context.Context) ([]byte, error) {
	payload, err := c.Call(ctx, core.RelayRequestReadCredentials{})
	if err != nil {
		return nil, err
	}
	credentials, ok := payload.(core.RelayResponsePayloadCredentials)
	if !ok {
		return nil, errors.New("relay returned an unexpected credential response")
	}
	decoded, err := relayBase64Decode(credentials.Data)
	if err != nil {
		return nil, fmt.Errorf("decode relay credential payload: %w", err)
	}
	return decoded, nil
}

// InstallCredentials installs credentials into the harness home fixed by this
// session's launch config.
func (c *RelayClient) InstallCredentials(ctx context.Context, data []byte) (core.CredentialSnapshot, error) {
	payload, err := c.Call(ctx, core.RelayRequestInstallCredentials{Data: base64.StdEncoding.EncodeToString(data)})
	if err != nil {
		return core.CredentialSnapshot{}, err
	}
	return credentialSnapshot(payload)
}

func (c *RelayClient) SlopcopLoginState(ctx context.Context) (core.CredentialSnapshot, error) {
	payload, err := c.Call(ctx, core.RelayRequestSlopcopLoginState{})
	if err != nil {
		return core.CredentialSnapshot{}, err
	}
	return credentialSnapshot(payload)
}

func (c *RelayClient) InstallSlopcopLogin(ctx context.Context, login *core.SlopcopLogin) (core.CredentialSnapshot, error) {
	payload, err := c.Call(ctx, core.RelayRequestInstallSlopcopLogin{Data: base64.StdEncoding.EncodeToString(login.Encode())})
	if err != nil {
		return core.CredentialSnapshot{}, err
	}
	return credentialSnapshot(payload)
}

func (c *RelayClient) RemoveSlopcopLogin(ctx context.Context) (core.CredentialSnapshot, error) {
	payload, err := c.Call(ctx, core.RelayRequestRemoveSlopcopLogin{})
	if err != nil {
		return core.CredentialSnapshot{}, err
	}
	return credentialSnapshot(payload)
}

func (c *RelayClient) GithubTokenState(ctx context.Context) (core.GithubTokenSnapshot, error) {
	payload, err := c.Call(ctx, core.RelayRequestGithubTokenState{})
	if err != nil {
		return core.GithubTokenSnapshot{}, err
	}
	return githubTokenSnapshot(payload)
}

func (c *RelayClient) InstallGithubToken(ctx context.Context, token string) (core.GithubTokenSnapshot, error) {
	payload, err := c.Call(ctx, core.RelayRequestInstallGithubToken{Data: base64.StdEncoding.EncodeToString([]byte(token))})
	if err != nil {
		return core.GithubTokenSnapshot{}, err
	}
	return githubTokenSnapshot(payload)
}

func (c *RelayClient) RemoveGithubToken(ctx context.Context) (core.GithubTokenSnapshot, error) {
	payload, err := c.Call(ctx, core.RelayRequestRemoveGithubToken{})
	if err != nil {
		return core.GithubTokenSnapshot{}, err
	}
	return githubTokenSnapshot(payload)
}

// SkillsState returns the fingerprint of this session's synced skills trees
// without transferring the tree itself.
func (c *RelayClient) SkillsState(ctx context.Context) (core.SkillsSyncState, error) {
	payload, err := c.Call(ctx, core.RelayRequestSkillsState{})
	if err != nil {
		return core.SkillsSyncState{}, err
	}
	return skillsSyncState(payload)
}

// InstallPromptContext installs background text that only the target harness
// sees, prepended to the next real prompt without creating a synthetic
// transcript turn.
func (c *RelayClient) InstallPromptContext(ctx context.Context, text string) error {
	commandID, err := client.NewCommandID("prompt-context")
	if err != nil {
		return err
	}
	_, err = c.Submit(ctx, commandID, core.RelayCommandInstallPromptContext{Text: text})
	return err
}

func (c *RelayClient) callLegacyProjectMemory(ctx context.Context, request core.RelayRequest) (core.RelayResponsePayload, error) {
	// Legacy workers send one whole tree. Keep their connection protected
	// from a late response when checkpoint cancellation ends this call.
	transfer := &projectMemoryTransfer{client: c, id: 0}
	defer transfer.close()
	payload, err := transfer.client.Call(ctx, request)
	// A call ended by its context is Rust's dropped future: the reply may
	// still come, so the transfer is closed with the connection (never
	// completed). Any other end completed the call.
	if err == nil || ctx.Err() == nil {
		transfer.complete()
	}
	return payload, err
}

// ProjectMemorySnapshot downloads the worker's baseline and its replica, in
// that order.
func (c *RelayClient) ProjectMemorySnapshot(ctx context.Context) (baseline core.ProjectMemorySnapshot, replica core.ProjectMemorySnapshot, err error) {
	if c.protocolVersion >= core.RelayProjectMemoryTransferProtocol {
		return c.downloadProjectMemory(ctx)
	}
	payload, err := c.callLegacyProjectMemory(ctx, core.RelayRequestProjectMemorySnapshot{})
	if err != nil {
		return core.ProjectMemorySnapshot{}, core.ProjectMemorySnapshot{}, err
	}
	snapshot, ok := payload.(core.RelayResponsePayloadProjectMemorySnapshot)
	if !ok {
		return core.ProjectMemorySnapshot{}, core.ProjectMemorySnapshot{}, errors.New("relay returned an unexpected project-memory response")
	}
	type pair struct{ baseline, replica core.ProjectMemorySnapshot }
	decoded, err := relayBlocking(ctx, "decode project memory task failed", func() (pair, error) {
		baseline, err := core.ProjectMemoryWireTreeDecode(snapshot.Baseline)
		if err != nil {
			return pair{}, err
		}
		replica, err := core.ProjectMemoryWireTreeDecode(snapshot.Replica)
		if err != nil {
			return pair{}, err
		}
		return pair{baseline, replica}, nil
	})
	if err != nil {
		return core.ProjectMemorySnapshot{}, core.ProjectMemorySnapshot{}, err
	}
	return decoded.baseline, decoded.replica, nil
}

func (c *RelayClient) beginMemoryTransfer(ctx context.Context, action core.ProjectMemoryTransferAction) (core.ProjectMemoryTransferResult, error) {
	transfer := &projectMemoryTransfer{client: c, id: 0}
	defer transfer.close()
	result, err := transfer.call(ctx, action)
	var rejected *RelayRejected
	if err == nil || errors.As(err, &rejected) {
		transfer.complete()
	}
	return result, err
}

func (c *RelayClient) downloadProjectMemory(ctx context.Context) (core.ProjectMemorySnapshot, core.ProjectMemorySnapshot, error) {
	started, err := c.beginMemoryTransfer(ctx, core.ProjectMemoryTransferActionBeginSnapshot{})
	if err != nil {
		return core.ProjectMemorySnapshot{}, core.ProjectMemorySnapshot{}, err
	}
	bytes, err := c.downloadMemoryPages(ctx, started)
	if err != nil {
		return core.ProjectMemorySnapshot{}, core.ProjectMemorySnapshot{}, err
	}
	type pair struct{ baseline, replica core.ProjectMemorySnapshot }
	decoded, err := relayBlocking(ctx, "decode project-memory snapshot task failed", func() (pair, error) {
		baseline, replica, err := core.ProjectMemoryWireSnapshotDecode(bytes)
		return pair{baseline, replica}, err
	})
	if err != nil {
		return core.ProjectMemorySnapshot{}, core.ProjectMemorySnapshot{}, err
	}
	return decoded.baseline, decoded.replica, nil
}

func (c *RelayClient) ProjectMemoryTurnSnapshot(ctx context.Context, absorbed *string, headVersion core.TreeVersion) (ProjectMemoryTurnSnapshotResult, error) {
	if ctx.Err() != nil {
		return nil, errMemoryCancelled
	}
	started, err := c.beginMemoryTransfer(ctx, core.ProjectMemoryTransferActionBeginTurnSnapshot{Absorbed: absorbed, HeadVersion: headVersion})
	if err != nil {
		if ctx.Err() != nil {
			return nil, errMemoryCancelled
		}
		return nil, err
	}
	switch started.(type) {
	case core.ProjectMemoryTransferResultBusy:
		return ProjectMemoryTurnSnapshotBusy{}, nil
	case core.ProjectMemoryTransferResultInSync:
		return ProjectMemoryTurnSnapshotInSync{}, nil
	default:
	}
	bytes, err := c.downloadMemoryPages(ctx, started)
	if err != nil {
		return nil, err
	}
	taken, err := relayBlocking(ctx, "decode project-memory turn snapshot task failed", func() (ProjectMemoryTurnSnapshotTaken, error) {
		var snapshot core.ProjectMemoryTurnSnapshot
		if err := json.Unmarshal(bytes, &snapshot); err != nil {
			return ProjectMemoryTurnSnapshotTaken{}, err
		}
		base, err := core.ProjectMemoryWireTreeDecode(snapshot.Base)
		if err != nil {
			return ProjectMemoryTurnSnapshotTaken{}, err
		}
		tree, err := core.ProjectMemoryWireTreeDecode(snapshot.Tree)
		if err != nil {
			return ProjectMemoryTurnSnapshotTaken{}, err
		}
		return ProjectMemoryTurnSnapshotTaken{Base: base, ID: snapshot.ID, Tree: tree}, nil
	})
	if ctx.Err() != nil {
		return nil, errMemoryCancelled
	}
	if err != nil {
		return nil, err
	}
	return taken, nil
}

// SupportsProjectMemoryDelta is whether the worker syncs turns by manifest
// and file contents.
func (c *RelayClient) SupportsProjectMemoryDelta() bool {
	return c.protocolVersion >= core.RelayProjectMemoryDeltaProtocol
}

// ProjectMemoryTurnManifest freezes the worker's turn snapshot and reads its
// manifests.
func (c *RelayClient) ProjectMemoryTurnManifest(ctx context.Context, absorbed *string, headVersion core.TreeVersion) (ProjectMemoryTurnManifestResult, error) {
	if ctx.Err() != nil {
		return nil, errMemoryCancelled
	}
	started, err := c.beginMemoryTransfer(ctx, core.ProjectMemoryTransferActionBeginTurnManifest{Absorbed: absorbed, HeadVersion: headVersion})
	if err != nil {
		if ctx.Err() != nil {
			return nil, errMemoryCancelled
		}
		return nil, err
	}
	switch started.(type) {
	case core.ProjectMemoryTransferResultBusy:
		return ProjectMemoryTurnManifestBusy{}, nil
	case core.ProjectMemoryTransferResultInSync:
		return ProjectMemoryTurnManifestInSync{}, nil
	default:
	}
	bytes, err := c.downloadMemoryPages(ctx, started)
	if err != nil {
		return nil, err
	}
	taken, err := relayBlocking(ctx, "decode project-memory turn manifest task failed", func() (ProjectMemoryTurnManifestTaken, error) {
		var manifest core.ProjectMemoryTurnManifest
		if err := core.DecodeGzipJSON(bytes, &manifest); err != nil {
			return ProjectMemoryTurnManifestTaken{}, err
		}
		if err := core.ValidateManifest(manifest.Base); err != nil {
			return ProjectMemoryTurnManifestTaken{}, err
		}
		if manifest.Tree != nil {
			if err := core.ValidateManifest(*manifest.Tree); err != nil {
				return ProjectMemoryTurnManifestTaken{}, err
			}
		}
		return ProjectMemoryTurnManifestTaken{Manifest: manifest}, nil
	})
	if ctx.Err() != nil {
		return nil, errMemoryCancelled
	}
	if err != nil {
		return nil, err
	}
	return taken, nil
}

// ReadProjectMemoryTurnBlobs reads the contents behind digests from the
// worker's frozen snapshot. Every requested digest must come back, each
// matching its content.
func (c *RelayClient) ReadProjectMemoryTurnBlobs(ctx context.Context, id string, digests []string) (map[string]string, error) {
	blobs := map[string]string{}
	if len(digests) == 0 {
		return blobs, nil
	}
	perRequest, err := core.ProjectMemoryReadBlobsMaxDigests(c.protocolVersion, c.requestIDFor(math.MaxUint64), id)
	if err != nil {
		return nil, err
	}
	for start := 0; start < len(digests); start += perRequest {
		chunk := digests[start:min(start+perRequest, len(digests))]
		if ctx.Err() != nil {
			return nil, errMemoryCancelled
		}
		started, err := c.beginMemoryTransfer(ctx, core.ProjectMemoryTransferActionReadTurnBlobs{ID: id, Digests: slices.Clone(chunk)})
		if ctx.Err() != nil {
			return nil, errMemoryCancelled
		}
		if err != nil {
			return nil, err
		}
		bytes, err := c.downloadMemoryPages(ctx, started)
		if err != nil {
			return nil, err
		}
		requested := slices.Clone(chunk)
		batch, err := relayBlocking(ctx, "decode project-memory blob batch task failed", func() (map[string]string, error) {
			var batch core.ProjectMemoryBlobBatch
			if err := core.DecodeGzipJSON(bytes, &batch); err != nil {
				return nil, err
			}
			if err := core.VerifyBlobBatch(batch.Blobs); err != nil {
				return nil, err
			}
			for _, digest := range requested {
				if _, ok := batch.Blobs[digest]; !ok {
					return nil, fmt.Errorf("worker omitted requested project-memory content %s", digest)
				}
			}
			return batch.Blobs, nil
		})
		if ctx.Err() != nil {
			return nil, errMemoryCancelled
		}
		if err != nil {
			return nil, err
		}
		maps.Copy(blobs, batch)
	}
	return blobs, nil
}

// DeliverProjectMemoryDelta delivers the merged tree as a manifest plus the
// contents the worker lacks. Returns the worker's delivery outcome.
func (c *RelayClient) DeliverProjectMemoryDelta(ctx context.Context, id string, delta core.ProjectMemoryDeliverDelta, version core.TreeVersion) (core.ProjectMemoryDeliveryOutcome, error) {
	if ctx.Err() != nil {
		return "", errMemoryCancelled
	}
	bytes, err := relayBlocking(ctx, "encode project-memory delta task failed", func() ([]byte, error) {
		return core.EncodeGzipJSON(delta)
	})
	if ctx.Err() != nil {
		return "", errMemoryCancelled
	}
	if err != nil {
		return "", err
	}
	result, err := c.uploadProjectMemoryBytes(ctx, core.ProjectMemoryUploadKindDeliverDelta{ID: id, Version: version}, bytes)
	if err != nil {
		return "", err
	}
	if delivered, ok := result.(core.ProjectMemoryTransferResultDelivered); ok {
		return delivered.Outcome, nil
	}
	return "", errors.New("relay returned an unexpected project-memory delivery response")
}

// FenceProjectMemorySnapshot: a successful Snapshot fences an earlier
// uncertain delivery under the worker's memory I/O semaphore. The new handout
// needs no page download.
func (c *RelayClient) FenceProjectMemorySnapshot(ctx context.Context, absorbed *string, headVersion core.TreeVersion) error {
	if ctx.Err() != nil {
		return errMemoryCancelled
	}
	var action core.ProjectMemoryTransferAction = core.ProjectMemoryTransferActionBeginTurnSnapshot{Absorbed: absorbed, HeadVersion: headVersion}
	if c.SupportsProjectMemoryDelta() {
		// Same fence, without compressing two whole trees to discard them.
		action = core.ProjectMemoryTransferActionBeginTurnManifest{Absorbed: absorbed, HeadVersion: headVersion}
	}
	started, err := c.beginMemoryTransfer(ctx, action)
	if err != nil {
		if ctx.Err() != nil {
			return errMemoryCancelled
		}
		return err
	}
	switch started.(type) {
	case core.ProjectMemoryTransferResultSnapshotStarted, core.ProjectMemoryTransferResultInSync:
		return nil
	case core.ProjectMemoryTransferResultBusy:
		return errors.New("worker was busy during project-memory fence")
	default:
		return errors.New("relay returned an unexpected project-memory fence response")
	}
}

func (c *RelayClient) downloadMemoryPages(ctx context.Context, started core.ProjectMemoryTransferResult) ([]byte, error) {
	snapshotStarted, ok := started.(core.ProjectMemoryTransferResultSnapshotStarted)
	if !ok {
		c.abandoned = relayAbandoned("invalid project-memory snapshot start; reconnect the relay")
		if c.input != nil {
			_ = c.input.Close()
			c.input = nil
		}
		return nil, errors.New("relay returned an unexpected project-memory snapshot start response")
	}
	transferID, totalBytes := snapshotStarted.TransferID, snapshotStarted.TotalBytes
	begun := time.Now()
	sessionID := c.sessionID
	transfer := &projectMemoryTransfer{client: c, id: transferID}
	defer transfer.close()
	bytes, pages, err := func() ([]byte, uint64, error) {
		var bytes []byte
		var offset, pages uint64
		for {
			if ctx.Err() != nil {
				return nil, 0, errMemoryCancelled
			}
			result, err := transfer.call(ctx, core.ProjectMemoryTransferActionReadSnapshotPage{TransferID: transferID, Offset: offset})
			if ctx.Err() != nil {
				return nil, 0, errMemoryCancelled
			}
			if err != nil {
				return nil, 0, err
			}
			page, ok := result.(core.ProjectMemoryTransferResultSnapshotPage)
			if !ok {
				return nil, 0, errors.New("relay returned an unexpected project-memory page response")
			}
			chunk, err := relayBlocking(ctx, "decode project-memory page task failed", func() ([]byte, error) {
				return relayBase64Decode(page.Chunk)
			})
			if ctx.Err() != nil {
				return nil, 0, errMemoryCancelled
			}
			if err != nil {
				return nil, 0, err
			}
			if page.TransferID != transferID || page.Offset != offset {
				return nil, 0, errors.New("project-memory page identity or offset changed")
			}
			sum, carry := bits.Add64(offset, uint64(len(chunk)), 0)
			if carry != 0 || sum != page.NextOffset || page.NextOffset > totalBytes {
				return nil, 0, errors.New("project-memory page length is inconsistent")
			}
			if page.Complete != (page.NextOffset == totalBytes) || (!page.Complete && page.NextOffset <= offset) {
				return nil, 0, errors.New("project-memory page did not advance to its declared end")
			}
			bytes = append(bytes, chunk...)
			offset = page.NextOffset
			pages++
			if page.Complete {
				return bytes, pages, nil
			}
		}
	}()
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		err = transfer.abort(ctx, err)
		if ctx.Err() != nil {
			return nil, errMemoryCancelled
		}
		return nil, err
	}
	transfer.complete()
	slog.Debug("project-memory transfer finished",
		"session_id", sessionID,
		"direction", "download",
		"bytes", len(bytes),
		"pages", pages,
		"elapsed_ms", time.Since(begun).Milliseconds())
	return bytes, nil
}

func (c *RelayClient) uploadProjectMemory(ctx context.Context, kind core.ProjectMemoryUploadKind, tree core.ProjectMemorySnapshot) (core.ProjectMemoryTransferResult, error) {
	protocol := c.protocolVersion
	if ctx.Err() != nil {
		return nil, errMemoryCancelled
	}
	bytes, err := relayBlocking(ctx, "encode project-memory upload task failed", func() ([]byte, error) {
		wire, err := core.ProjectMemoryWireTreeEncode(tree, protocol)
		if err != nil {
			return nil, err
		}
		return core.SerdeJSON(wire)
	})
	if ctx.Err() != nil {
		return nil, errMemoryCancelled
	}
	if err != nil {
		return nil, err
	}
	return c.uploadProjectMemoryBytes(ctx, kind, bytes)
}

// uploadProjectMemoryBytes pages already serialized upload bytes and commits
// them.
func (c *RelayClient) uploadProjectMemoryBytes(ctx context.Context, kind core.ProjectMemoryUploadKind, bytes []byte) (core.ProjectMemoryTransferResult, error) {
	protocol := c.protocolVersion
	// The counter's type bounds the actual ID width for every page.
	chunkBytes, err := core.ProjectMemoryTransferRequestChunkBytes(protocol, c.requestIDFor(math.MaxUint64))
	if err != nil {
		return nil, err
	}
	begun, err := c.beginMemoryTransfer(ctx, core.ProjectMemoryTransferActionBeginUpload{Kind: kind, TotalBytes: uint64(len(bytes))})
	if ctx.Err() != nil {
		return nil, errMemoryCancelled
	}
	if err != nil {
		return nil, err
	}
	uploadStarted, ok := begun.(core.ProjectMemoryTransferResultUploadStarted)
	if !ok {
		c.abandoned = relayAbandoned("invalid project-memory upload start; reconnect the relay")
		if c.input != nil {
			_ = c.input.Close()
			c.input = nil
		}
		return nil, errors.New("relay returned an unexpected project-memory upload start response")
	}
	transferID := uploadStarted.TransferID
	started := time.Now()
	sessionID := c.sessionID
	totalBytes := len(bytes)
	var pages uint64
	transfer := &projectMemoryTransfer{client: c, id: transferID}
	defer transfer.close()
	outcome, err := func() (core.ProjectMemoryTransferResult, error) {
		var offset uint64
		for start := 0; start < len(bytes); start += chunkBytes {
			chunk := bytes[start:min(start+chunkBytes, len(bytes))]
			next := offset + uint64(len(chunk))
			if ctx.Err() != nil {
				return nil, errMemoryCancelled
			}
			result, err := transfer.call(ctx, core.ProjectMemoryTransferActionAppendUpload{
				TransferID: transferID,
				Offset:     offset,
				Chunk:      base64.StdEncoding.EncodeToString(chunk),
			})
			if ctx.Err() != nil {
				return nil, errMemoryCancelled
			}
			if err != nil {
				return nil, err
			}
			progress, ok := result.(core.ProjectMemoryTransferResultUploadProgress)
			if !ok {
				return nil, errors.New("relay returned an unexpected project-memory upload progress response")
			}
			if progress.TransferID != transferID || progress.NextOffset != next {
				return nil, errors.New("project-memory upload offset changed")
			}
			offset = progress.NextOffset
			pages++
		}
		if ctx.Err() != nil {
			return nil, errMemoryCancelled
		}
		outcome, err := transfer.call(ctx, core.ProjectMemoryTransferActionCommitUpload{TransferID: transferID})
		if err != nil {
			return nil, err
		}
		switch outcome.(type) {
		case core.ProjectMemoryTransferResultInstalled, core.ProjectMemoryTransferResultReplaced, core.ProjectMemoryTransferResultDelivered:
			return outcome, nil
		default:
			return nil, errors.New("relay returned an unexpected project-memory upload commit response")
		}
	}()
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		return nil, transfer.abort(ctx, err)
	}
	transfer.complete()
	slog.Debug("project-memory transfer finished",
		"session_id", sessionID,
		"direction", "upload",
		"bytes", totalBytes,
		"pages", pages,
		"elapsed_ms", time.Since(started).Milliseconds())
	return outcome, nil
}

func (c *RelayClient) DeliverProjectMemory(ctx context.Context, id string, tree core.ProjectMemorySnapshot, version core.TreeVersion) (core.ProjectMemoryDeliveryOutcome, error) {
	result, err := c.uploadProjectMemory(ctx, core.ProjectMemoryUploadKindDeliver{ID: id, Version: version}, tree)
	if err != nil {
		return "", err
	}
	if delivered, ok := result.(core.ProjectMemoryTransferResultDelivered); ok {
		return delivered.Outcome, nil
	}
	return "", errors.New("relay returned an unexpected project-memory delivery response")
}

func (c *RelayClient) InstallProjectMemorySnapshot(ctx context.Context, snapshot core.ProjectMemorySnapshot) error {
	if c.protocolVersion >= core.RelayProjectMemoryTransferProtocol {
		result, err := c.uploadProjectMemory(ctx, core.ProjectMemoryUploadKindInstallSnapshot{}, snapshot)
		if err != nil {
			return err
		}
		if _, ok := result.(core.ProjectMemoryTransferResultInstalled); ok {
			return nil
		}
		return errors.New("relay returned an unexpected project-memory install terminal response")
	}
	protocol := c.protocolVersion
	wire, err := relayBlocking(ctx, "encode project memory task failed", func() (core.ProjectMemoryWireTree, error) {
		return core.ProjectMemoryWireTreeEncode(snapshot, protocol)
	})
	if err != nil {
		return err
	}
	payload, err := c.callLegacyProjectMemory(ctx, core.RelayRequestInstallProjectMemorySnapshot{Snapshot: wire})
	if err != nil {
		return err
	}
	if _, ok := payload.(core.RelayResponsePayloadProjectMemorySnapshotInstalled); ok {
		return nil
	}
	return errors.New("relay returned an unexpected project-memory install response")
}

// SupportsProjectMemoryReplace is whether the worker can replace its whole
// memory tree, deletions included.
func (c *RelayClient) SupportsProjectMemoryReplace() bool {
	return core.RelayVersionRangeCurrent.Contains(c.protocolVersion) &&
		c.protocolVersion >= core.RelayProjectMemoryReplaceProtocol
}

// ReplaceProjectMemoryTree replaces the worker's replica and baseline with
// tree, only if the replica still has expectedReplica.
func (c *RelayClient) ReplaceProjectMemoryTree(ctx context.Context, expectedReplica core.TreeVersion, tree core.ProjectMemorySnapshot) (core.ReplicaReplaceOutcome, error) {
	if c.protocolVersion >= core.RelayProjectMemoryTransferProtocol {
		result, err := c.uploadProjectMemory(ctx, core.ProjectMemoryUploadKindReplaceTree{ExpectedReplica: expectedReplica}, tree)
		if err != nil {
			return "", err
		}
		if replaced, ok := result.(core.ProjectMemoryTransferResultReplaced); ok {
			return replaced.Outcome, nil
		}
		return "", errors.New("relay returned an unexpected project-memory replace terminal response")
	}
	protocol := c.protocolVersion
	wire, err := relayBlocking(ctx, "encode project memory task failed", func() (core.ProjectMemoryWireTree, error) {
		return core.ProjectMemoryWireTreeEncode(tree, protocol)
	})
	if err != nil {
		return "", err
	}
	payload, err := c.callLegacyProjectMemory(ctx, core.RelayRequestReplaceProjectMemoryTree{ExpectedReplica: expectedReplica, Tree: wire})
	if err != nil {
		return "", err
	}
	if replaced, ok := payload.(core.RelayResponsePayloadProjectMemoryTreeReplaced); ok {
		return replaced.Outcome, nil
	}
	return "", errors.New("relay returned an unexpected project-memory replace response")
}

// InstallSkills replaces this session's synced skills trees with an encoded
// `core.SkillsArchive`. The destination directories are fixed by the
// session's launch config and the harness skills whitelist.
func (c *RelayClient) InstallSkills(ctx context.Context, archiveBytes []byte) (core.SkillsSyncState, error) {
	payload, err := c.callBulk(ctx, core.RelayRequestInstallSkills{Data: base64.StdEncoding.EncodeToString(archiveBytes)})
	if err != nil {
		return core.SkillsSyncState{}, err
	}
	return skillsSyncState(payload)
}

func (c *RelayClient) AttachmentPresent(ctx context.Context, reference *core.AttachmentRef) (bool, error) {
	payload, err := c.Call(ctx, core.RelayRequestAttachmentPresent{Reference: *reference})
	if err != nil {
		return false, err
	}
	if present, ok := payload.(core.RelayResponsePayloadAttachmentPresent); ok {
		return present.Present, nil
	}
	return false, errors.New("unexpected image presence response")
}

// EnsureAttachment copies a verified controller blob to this session before
// admitting its reference.
func (c *RelayClient) EnsureAttachment(ctx context.Context, reference *core.AttachmentRef) error {
	present, err := c.AttachmentPresent(ctx, reference)
	if err != nil {
		return err
	}
	if present {
		return nil
	}
	copied := *reference
	_, err = withBulk(ctx, c, func(ctx context.Context, bulk *RelayClient) (struct{}, error) {
		return struct{}{}, bulk.uploadAttachment(ctx, &copied)
	})
	return err
}

func (c *RelayClient) uploadAttachment(ctx context.Context, reference *core.AttachmentRef) error {
	store, err := core.AttachmentStoreController(c.sessionID)
	if err != nil {
		return err
	}
	referenceCopy := *reference
	bytes, err := relayBlocking(ctx, "image loading task failed", func() ([]byte, error) {
		return store.Read(&referenceCopy)
	})
	if err != nil {
		return err
	}
	payload, err := c.Call(ctx, core.RelayRequestInstallAttachment{Reference: *reference, Data: base64.StdEncoding.EncodeToString(bytes)})
	if err != nil {
		return err
	}
	if _, ok := payload.(core.RelayResponsePayloadAttachmentInstalled); ok {
		return nil
	}
	return errors.New("unexpected image upload response")
}

// CacheAttachment recovers the local copy needed for queue editing and
// resubmission.
func (c *RelayClient) CacheAttachment(ctx context.Context, reference *core.AttachmentRef) error {
	store, err := core.AttachmentStoreController(c.sessionID)
	if err != nil {
		return err
	}
	referenceCopy := *reference
	contained, err := relayBlocking(ctx, "image lookup task failed", func() (bool, error) {
		return store.Contains(&referenceCopy)
	})
	if err != nil {
		return err
	}
	if contained {
		return nil
	}
	copied := *reference
	_, err = withBulk(ctx, c, func(ctx context.Context, bulk *RelayClient) (struct{}, error) {
		return struct{}{}, bulk.downloadAttachment(ctx, &copied)
	})
	return err
}

func (c *RelayClient) downloadAttachment(ctx context.Context, reference *core.AttachmentRef) error {
	store, err := core.AttachmentStoreController(c.sessionID)
	if err != nil {
		return err
	}
	payload, err := c.Call(ctx, core.RelayRequestReadAttachment{Reference: *reference})
	if err != nil {
		return err
	}
	attachment, ok := payload.(core.RelayResponsePayloadAttachmentData)
	if !ok {
		return errors.New("unexpected image download response")
	}
	referenceCopy := *reference
	_, err = relayBlocking(ctx, "image caching task failed", func() (struct{}, error) {
		if len(attachment.Data) > (core.MaxImageBytes+2)/3*4 {
			return struct{}{}, errors.New("image download is too large")
		}
		decoded, err := relayBase64Decode(attachment.Data)
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, store.Install(&referenceCopy, decoded)
	})
	return err
}

func (c *RelayClient) FileAttachmentPresent(ctx context.Context, reference *core.FileAttachmentRef) (bool, error) {
	if err := c.requireFileAttachmentProtocol(); err != nil {
		return false, err
	}
	payload, err := c.Call(ctx, core.RelayRequestFileAttachmentPresent{Reference: *reference})
	if err != nil {
		return false, err
	}
	if present, ok := payload.(core.RelayResponsePayloadAttachmentPresent); ok {
		return present.Present, nil
	}
	return false, errors.New("unexpected file presence response")
}

// EnsureFileAttachment copies a verified controller blob to this session
// before admitting its reference.
func (c *RelayClient) EnsureFileAttachment(ctx context.Context, reference *core.FileAttachmentRef) error {
	present, err := c.FileAttachmentPresent(ctx, reference)
	if err != nil {
		return err
	}
	if present {
		return nil
	}
	copied := *reference
	_, err = withBulk(ctx, c, func(ctx context.Context, bulk *RelayClient) (struct{}, error) {
		return struct{}{}, bulk.uploadFileAttachment(ctx, &copied)
	})
	return err
}

func (c *RelayClient) uploadFileAttachment(ctx context.Context, reference *core.FileAttachmentRef) error {
	store, err := core.AttachmentStoreController(c.sessionID)
	if err != nil {
		return err
	}
	referenceCopy := *reference
	bytes, err := relayBlocking(ctx, "file loading task failed", func() ([]byte, error) {
		return store.ReadFile(&referenceCopy)
	})
	if err != nil {
		return err
	}
	payload, err := c.Call(ctx, core.RelayRequestInstallFileAttachment{Reference: *reference, Data: base64.StdEncoding.EncodeToString(bytes)})
	if err != nil {
		return err
	}
	if _, ok := payload.(core.RelayResponsePayloadAttachmentInstalled); ok {
		return nil
	}
	return errors.New("unexpected file upload response")
}

// CacheFileAttachment recovers the local copy needed for queue editing and
// resubmission.
func (c *RelayClient) CacheFileAttachment(ctx context.Context, reference *core.FileAttachmentRef) error {
	if err := c.requireFileAttachmentProtocol(); err != nil {
		return err
	}
	store, err := core.AttachmentStoreController(c.sessionID)
	if err != nil {
		return err
	}
	referenceCopy := *reference
	contained, err := relayBlocking(ctx, "file lookup task failed", func() (bool, error) {
		return store.ContainsFile(&referenceCopy)
	})
	if err != nil {
		return err
	}
	if contained {
		return nil
	}
	copied := *reference
	_, err = withBulk(ctx, c, func(ctx context.Context, bulk *RelayClient) (struct{}, error) {
		return struct{}{}, bulk.downloadFileAttachment(ctx, &copied)
	})
	return err
}

func (c *RelayClient) downloadFileAttachment(ctx context.Context, reference *core.FileAttachmentRef) error {
	store, err := core.AttachmentStoreController(c.sessionID)
	if err != nil {
		return err
	}
	payload, err := c.Call(ctx, core.RelayRequestReadFileAttachment{Reference: *reference})
	if err != nil {
		return err
	}
	attachment, ok := payload.(core.RelayResponsePayloadAttachmentData)
	if !ok {
		return errors.New("unexpected file download response")
	}
	referenceCopy := *reference
	_, err = relayBlocking(ctx, "file caching task failed", func() (struct{}, error) {
		if len(attachment.Data) > (core.MaxFileBytes+2)/3*4 {
			return struct{}{}, errors.New("file download is too large")
		}
		decoded, err := relayBase64Decode(attachment.Data)
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, store.InstallFile(&referenceCopy, decoded)
	})
	return err
}

// CacheAttachments is best-effort recovery caching for editing and
// resubmitting externally queued prompts. A Bulk failure must never block
// session adoption or event projection while Control is healthy. Stop the
// batch on a dead proxy; report permanent per-blob failures and continue with
// the remaining blobs.
func (c *RelayClient) CacheAttachments(ctx context.Context, images []core.AttachmentRef, files []core.FileAttachmentRef) error {
	if len(images) == 0 && len(files) == 0 {
		return nil
	}
	store, err := core.AttachmentStoreController(c.sessionID)
	if err != nil {
		return err
	}
	sessionID := c.sessionID
	type missing struct {
		images []core.AttachmentRef
		files  []core.FileAttachmentRef
	}
	wanted, err := relayBlocking(ctx, "attachment lookup task failed", func() (missing, error) {
		var result missing
		seen := map[string]struct{}{}
		for _, reference := range images {
			if _, duplicate := seen[reference.Sha256]; duplicate {
				continue
			}
			seen[reference.Sha256] = struct{}{}
			present, err := store.Contains(&reference)
			if err != nil {
				slog.Warn("could not cache image attachment during recovery", "session_id", sessionID, "attachment", reference.Sha256, "error", err.Error())
				continue
			}
			if !present {
				result.images = append(result.images, reference)
			}
		}
		clear(seen)
		for _, reference := range files {
			if _, duplicate := seen[reference.Sha256]; duplicate {
				continue
			}
			seen[reference.Sha256] = struct{}{}
			present, err := store.ContainsFile(&reference)
			if err != nil {
				slog.Warn("could not cache file attachment during recovery", "session_id", sessionID, "attachment", reference.Sha256, "error", err.Error())
				continue
			}
			if !present {
				result.files = append(result.files, reference)
			}
		}
		return result, nil
	})
	if err != nil {
		return err
	}
	if len(wanted.files) > 0 {
		if err := c.requireFileAttachmentProtocol(); err != nil {
			for _, reference := range wanted.files {
				slog.Warn("could not cache file attachment during recovery", "session_id", c.sessionID, "attachment", reference.Sha256, "error", err.Error())
			}
			wanted.files = nil
		}
	}
	if (len(wanted.images) == 0 && len(wanted.files) == 0) || pollingStopped(ctx) {
		return nil
	}
	_, err = withBulk(ctx, c, func(ctx context.Context, bulk *RelayClient) (struct{}, error) {
		for index := range wanted.images {
			if pollingStopped(ctx) {
				return struct{}{}, nil
			}
			reference := &wanted.images[index]
			if err := bulk.downloadAttachment(ctx, reference); err != nil {
				if bulk.abandoned != nil || RelayTransportDeadMarks(err) {
					return struct{}{}, err
				}
				slog.Warn("could not cache image attachment during recovery", "session_id", bulk.sessionID, "attachment", reference.Sha256, "error", err.Error())
			}
		}
		for index := range wanted.files {
			if pollingStopped(ctx) {
				return struct{}{}, nil
			}
			reference := &wanted.files[index]
			if err := bulk.downloadFileAttachment(ctx, reference); err != nil {
				if bulk.abandoned != nil || RelayTransportDeadMarks(err) {
					return struct{}{}, err
				}
				slog.Warn("could not cache file attachment during recovery", "session_id", bulk.sessionID, "attachment", reference.Sha256, "error", err.Error())
			}
		}
		return struct{}{}, nil
	})
	if err != nil {
		slog.Warn("could not cache attachments during recovery", "session_id", c.sessionID, "error", err.Error())
	}
	return nil
}

func (c *RelayClient) requireFileAttachmentProtocol() error {
	if c.protocolVersion < core.RelayFileAttachmentProtocol {
		return core.RefusalPreconditionf("this session's worker predates file attachments; restart the session to attach files")
	}
	return nil
}

// AttachmentPresence queries presence in reference order before any upload
// mutates the worker.
func (c *RelayClient) AttachmentPresence(ctx context.Context, images []core.AttachmentRef, files []core.FileAttachmentRef) (imagesPresent []bool, filesPresent []bool, err error) {
	if len(files) > 0 {
		if err := c.requireFileAttachmentProtocol(); err != nil {
			return nil, nil, err
		}
	}
	requests := make([]core.RelayRequest, 0, len(images)+len(files))
	for _, reference := range images {
		requests = append(requests, core.RelayRequestAttachmentPresent{Reference: reference})
	}
	for _, reference := range files {
		requests = append(requests, core.RelayRequestFileAttachmentPresent{Reference: reference})
	}
	replies, err := c.CallMany(ctx, requests)
	if err != nil {
		return nil, nil, err
	}
	present := make([]bool, 0, len(replies))
	for _, reply := range replies {
		if reply.Err != nil {
			return nil, nil, reply.Err
		}
		attachment, ok := reply.Value.(core.RelayResponsePayloadAttachmentPresent)
		if !ok {
			return nil, nil, errors.New("unexpected attachment presence response")
		}
		present = append(present, attachment.Present)
	}
	return present[:len(images):len(images)], present[len(images):], nil
}

func (c *RelayClient) Submit(ctx context.Context, commandID string, command core.RelayCommand) (uint64, error) {
	// A worker older than RelayNoticeWordsProtocol refuses a recorded notice
	// with a field it does not know: it is sent the English text alone.
	if notice, ok := command.(core.RelayCommandRecordNotice); ok && notice.Words != nil && c.protocolVersion < core.RelayNoticeWordsProtocol {
		notice.Words = nil
		command = notice
	}
	if prompt, ok := command.(core.RelayCommandPrompt); ok {
		// The attachment module reads the unstable ACP schema; the two share
		// the wire form, so the prompt crosses by its JSON.
		encodedPrompt, err := json.Marshal(prompt.Prompt)
		if err != nil {
			return 0, err
		}
		var blocks []acpunstable.ContentBlock
		if err := json.Unmarshal(encodedPrompt, &blocks); err != nil {
			return 0, err
		}
		fileReferences, err := core.FileReferences(blocks)
		if err != nil {
			return 0, err
		}
		if len(fileReferences) > 0 {
			if err := c.requireFileAttachmentProtocol(); err != nil {
				return 0, err
			}
		}
		seenImages := map[string]struct{}{}
		seenFiles := map[string]struct{}{}
		var missingImages []core.AttachmentRef
		var missingFiles []core.FileAttachmentRef
		imageReferences, err := core.References(blocks)
		if err != nil {
			return 0, err
		}
		images := imageReferences[:0:0]
		for _, reference := range imageReferences {
			if _, duplicate := seenImages[reference.Sha256]; !duplicate {
				seenImages[reference.Sha256] = struct{}{}
				images = append(images, reference)
			}
		}
		files := fileReferences[:0:0]
		for _, reference := range fileReferences {
			if _, duplicate := seenFiles[reference.Sha256]; !duplicate {
				seenFiles[reference.Sha256] = struct{}{}
				files = append(files, reference)
			}
		}
		imagePresence, filePresence, err := c.AttachmentPresence(ctx, images, files)
		if err != nil {
			return 0, err
		}
		for index, reference := range images {
			if !imagePresence[index] {
				missingImages = append(missingImages, reference)
			}
		}
		for index, reference := range files {
			if !filePresence[index] {
				missingFiles = append(missingFiles, reference)
			}
		}
		if len(missingImages) > 0 || len(missingFiles) > 0 {
			_, err := withBulk(ctx, c, func(ctx context.Context, bulk *RelayClient) (struct{}, error) {
				for index := range missingImages {
					if err := bulk.uploadAttachment(ctx, &missingImages[index]); err != nil {
						return struct{}{}, err
					}
				}
				for index := range missingFiles {
					if err := bulk.uploadFileAttachment(ctx, &missingFiles[index]); err != nil {
						return struct{}{}, err
					}
				}
				return struct{}{}, nil
			})
			if err != nil {
				return 0, err
			}
		}
	}
	payload, err := c.Call(ctx, core.RelayRequestSubmit{CommandID: commandID, Command: command})
	if err != nil {
		return 0, err
	}
	accepted, ok := payload.(core.RelayResponsePayloadAccepted)
	if !ok {
		return 0, errors.New("relay returned an unexpected command response")
	}
	if accepted.CommandID != commandID {
		return 0, fmt.Errorf("relay accepted command under ID %s, expected %s", accepted.CommandID, commandID)
	}
	return accepted.Ordinal, nil
}

// ReadQueuedCommand is the command the relay holds for a queued entry (nil
// when none) and the ordinal it was accepted at.
func (c *RelayClient) ReadQueuedCommand(ctx context.Context, commandID string) (core.RelayCommand, *uint64, error) {
	payload, err := c.Call(ctx, core.RelayRequestReadQueuedCommand{CommandID: commandID})
	if err != nil {
		return nil, nil, err
	}
	if queued, ok := payload.(core.RelayResponsePayloadQueuedCommand); ok {
		return queued.Command, queued.AcceptedOrdinal, nil
	}
	return nil, nil, errors.New("relay returned an unexpected queued command response")
}

func (c *RelayClient) ReadCheckpointMailbox(ctx context.Context, barrierCommandID string, cut core.RelayCursor) (core.CanonicalMailbox, error) {
	payload, err := c.Call(ctx, core.RelayRequestReadCheckpointMailbox{BarrierCommandID: barrierCommandID, Cut: cut})
	if err != nil {
		return core.CanonicalMailbox{}, err
	}
	if mailbox, ok := payload.(core.RelayResponsePayloadCheckpointMailbox); ok {
		return mailbox.Mailbox, nil
	}
	return core.CanonicalMailbox{}, errors.New("relay returned an unexpected checkpoint mailbox response")
}

// relayPagedJSON is the whole JSON text of a cut-bound read the worker serves
// in pages: each request names the offset reached so far, each reply carries
// the next page and the next offset, nil on the last. invalidOffset is the
// error of a next offset that does not advance or does not end where the text
// received so far ends.
func relayPagedJSON(ctx context.Context, request func(offset uint64) (core.RelayRequest, error), page func(core.RelayResponsePayload) (text string, next *uint64, ok bool), unexpected string, invalidOffset string, c *RelayClient) (string, error) {
	var offset uint64
	var json strings.Builder
	for {
		built, err := request(offset)
		if err != nil {
			return "", err
		}
		payload, err := c.Call(ctx, built)
		if err != nil {
			return "", err
		}
		text, next, ok := page(payload)
		if !ok {
			return "", errors.New(unexpected)
		}
		json.WriteString(text)
		if next == nil {
			return json.String(), nil
		}
		if *next <= offset || *next != uint64(json.Len()) {
			return "", errors.New(invalidOffset)
		}
		offset = *next
	}
}

// ReadCheckpointMailboxPages is the whole mailbox at the cut and the prompts
// of its queued mailbox wakes, in one cut-bound read. The worker serializes
// the cut once and serves its pages; the read fails if the relay moves past
// the cut.
func (c *RelayClient) ReadCheckpointMailboxPages(ctx context.Context, barrierCommandID string, cut core.RelayCursor) (core.CheckpointMailboxRead, error) {
	text, err := relayPagedJSON(ctx,
		func(offset uint64) (core.RelayRequest, error) {
			return core.RelayRequestReadCheckpointMailboxPage{BarrierCommandID: barrierCommandID, Cut: cut, Offset: offset}, nil
		},
		func(payload core.RelayResponsePayload) (string, *uint64, bool) {
			page, ok := payload.(core.RelayResponsePayloadCheckpointMailboxPage)
			return page.Page, page.NextOffset, ok
		},
		"relay returned an unexpected checkpoint mailbox page response",
		"checkpoint mailbox page returned an invalid next offset", c)
	if err != nil {
		return core.CheckpointMailboxRead{}, err
	}
	var read core.CheckpointMailboxRead
	if err := json.Unmarshal([]byte(text), &read); err != nil {
		return core.CheckpointMailboxRead{}, err
	}
	return read, nil
}

func (c *RelayClient) ReadCheckpointQuotaInput(ctx context.Context, barrierCommandID string, cut core.RelayCursor) (core.CanonicalQuotaInput, error) {
	text, err := relayPagedJSON(ctx,
		func(offset uint64) (core.RelayRequest, error) {
			return core.RelayRequestReadCheckpointQuotaInput{BarrierCommandID: barrierCommandID, Cut: cut, Offset: offset}, nil
		},
		func(payload core.RelayResponsePayload) (string, *uint64, bool) {
			page, ok := payload.(core.RelayResponsePayloadCheckpointQuotaInput)
			return page.Page, page.NextOffset, ok
		},
		"relay returned an unexpected checkpoint quota input response",
		"checkpoint quota input page returned an invalid next offset", c)
	if err != nil {
		return core.CanonicalQuotaInput{}, err
	}
	var input core.CanonicalQuotaInput
	if err := json.Unmarshal([]byte(text), &input); err != nil {
		return core.CanonicalQuotaInput{}, err
	}
	return input, nil
}

func (c *RelayClient) ReadCheckpointNativeUse(ctx context.Context, barrierCommandID string, cut core.RelayCursor) (*core.NativeSessionUseEvidence, *string, error) {
	if c.protocolVersion < core.RelayCheckpointPromptContextProtocol {
		return nil, nil, errors.New("worker cannot report pending prompt context at a checkpoint cut")
	}
	var offset *uint64
	var evidence *core.NativeSessionUseEvidence
	evidenceSeen := false
	var promptContext *string
	for {
		var pending *uint64
		if offset != nil {
			value := *offset
			pending = &value
		}
		payload, err := c.Call(ctx, core.RelayRequestReadCheckpointNativeUse{BarrierCommandID: barrierCommandID, Cut: cut, PendingContextOffset: pending})
		if err != nil {
			return nil, nil, err
		}
		page, ok := payload.(core.RelayResponsePayloadCheckpointNativeUse)
		if !ok {
			return nil, nil, errors.New("relay returned an unexpected checkpoint native-use response")
		}
		if evidenceSeen {
			if !core.ValueEqual(evidence, page.NativeUseEvidence) {
				return nil, nil, errors.New("checkpoint native-use evidence changed between context pages")
			}
		} else {
			evidence, evidenceSeen = page.NativeUseEvidence, true
		}
		if page.PendingPromptContext != nil {
			if promptContext == nil {
				promptContext = new(string)
			}
			*promptContext += *page.PendingPromptContext
		} else if offset != nil || page.NextContextOffset != nil {
			return nil, nil, errors.New("checkpoint context disappeared between pages")
		}
		if page.NextContextOffset == nil {
			return evidence, promptContext, nil
		}
		next := *page.NextContextOffset
		length := 0
		if promptContext != nil {
			length = len(*promptContext)
		}
		var previous uint64
		if offset != nil {
			previous = *offset
		}
		if next <= previous || next != uint64(length) {
			return nil, nil, errors.New("checkpoint context page returned an invalid next offset")
		}
		offset = &next
	}
}

func (c *RelayClient) ReadPendingElicitation(ctx context.Context, elicitationID string) (*core.ElicitationRequest, error) {
	payload, err := c.Call(ctx, core.RelayRequestReadPendingElicitation{ElicitationID: elicitationID})
	if err != nil {
		return nil, err
	}
	if pending, ok := payload.(core.RelayResponsePayloadPendingElicitation); ok {
		return pending.Request, nil
	}
	return nil, errors.New("relay returned an unexpected pending question response")
}

func (c *RelayClient) SetAdoptionWaitProgress(progress *async.WatchSender[AdoptionWait]) {
	c.adoptionWaitProgress = progress
}

func (c *RelayClient) LiveSessionBaseline(ctx context.Context) (core.LiveSessionBaseline, error) {
	if c.ProtocolVersion() < core.RelayLiveBaselineProtocol {
		return core.LiveSessionBaseline{}, LiveBaselineUnsupported{}
	}
	return withBulk(ctx, c, func(ctx context.Context, bulk *RelayClient) (core.LiveSessionBaseline, error) {
		return bulk.readLiveSessionBaseline(ctx)
	})
}

func (c *RelayClient) readLiveSessionBaseline(ctx context.Context) (core.LiveSessionBaseline, error) {
	payload, err := c.Call(ctx, core.RelayRequestBeginLiveBaseline{})
	if err != nil {
		return core.LiveSessionBaseline{}, err
	}
	begun, ok := payload.(core.RelayResponsePayloadLiveBaselineStarted)
	if !ok {
		return core.LiveSessionBaseline{}, errors.New("relay returned an unexpected live baseline response")
	}
	totalBytes := begun.TotalBytes
	var bytes []byte
	var offset uint64
	for {
		payload, err := c.Call(ctx, core.RelayRequestReadLiveBaselinePage{Offset: offset})
		if err != nil {
			return core.LiveSessionBaseline{}, err
		}
		pageResponse, ok := payload.(core.RelayResponsePayloadLiveBaselinePage)
		if !ok {
			return core.LiveSessionBaseline{}, errors.New("relay returned an unexpected live baseline page")
		}
		page := pageResponse.Page
		if page.Offset != offset || page.NextOffset > totalBytes {
			return core.LiveSessionBaseline{}, errors.New("live baseline page cursor mismatch")
		}
		chunk, err := relayBlocking(ctx, "decode live baseline page task failed", func() ([]byte, error) {
			return relayBase64Decode(page.Chunk)
		})
		if err != nil {
			return core.LiveSessionBaseline{}, err
		}
		if page.NextOffset != offset+uint64(len(chunk)) {
			return core.LiveSessionBaseline{}, errors.New("live baseline page length mismatch")
		}
		if !page.Complete && len(chunk) == 0 {
			return core.LiveSessionBaseline{}, errors.New("live baseline download made no progress")
		}
		bytes = append(bytes, chunk...)
		offset = page.NextOffset
		if page.Complete {
			if offset != totalBytes {
				return core.LiveSessionBaseline{}, errors.New("live baseline download ended early")
			}
			break
		}
		if offset >= totalBytes {
			return core.LiveSessionBaseline{}, errors.New("live baseline download made no progress")
		}
	}
	return relayBlocking(ctx, "live recovery baseline decode task failed", func() (core.LiveSessionBaseline, error) {
		var baseline core.LiveSessionBaseline
		if err := json.Unmarshal(bytes, &baseline); err != nil {
			return core.LiveSessionBaseline{}, fmt.Errorf("decode live recovery baseline: %w", err)
		}
		return baseline, nil
	})
}

// CommandRetentionStatus is a worker's command-retention state: whether it
// holds the retention intent and the command ids it retains (Rust's
// `(bool, BTreeSet<String>)`).
type CommandRetentionStatus struct {
	Active     bool
	CommandIDs map[string]struct{}
}

// CommandRetentionStatus is nil when the worker predates retention.
func (c *RelayClient) CommandRetentionStatus(ctx context.Context) (*CommandRetentionStatus, error) {
	if c.ProtocolVersion() < core.RelayCommandRetentionProtocol {
		return nil, nil
	}
	payload, err := c.Call(ctx, core.RelayRequestCommandRetentionStatus{})
	if err != nil {
		return nil, err
	}
	state, ok := payload.(core.RelayResponsePayloadCommandRetentionState)
	if !ok {
		return nil, errors.New("relay returned an unexpected command-retention status")
	}
	ids := make(map[string]struct{}, len(state.OperationIds))
	for _, id := range state.OperationIds {
		ids[id] = struct{}{}
	}
	return &CommandRetentionStatus{Active: state.LegacyPending, CommandIDs: ids}, nil
}

func (c *RelayClient) UpdateCommandRetention(ctx context.Context, operationID *string, commandIDs map[string]struct{}, reconcileLegacy bool) error {
	if c.ProtocolVersion() < core.RelayCommandRetentionProtocol {
		// Older workers retain receipts behind their recovery floor.
		return nil
	}
	sorted := make([]string, 0, len(commandIDs))
	for id := range commandIDs {
		sorted = append(sorted, id)
	}
	slices.Sort(sorted)
	payload, err := c.Call(ctx, core.RelayRequestUpdateCommandRetention{
		OperationID:     operationID,
		CommandIds:      sorted,
		ReconcileLegacy: reconcileLegacy,
	})
	if err != nil {
		return err
	}
	if _, ok := payload.(core.RelayResponsePayloadCommandRetentionUpdated); ok {
		return nil
	}
	return errors.New("relay returned an unexpected command-retention response")
}

// ReserveSuspendIdle reserves the idle worker for suspend: the accepted
// ordinal, or the busy reason (non-nil) that refused it.
func (c *RelayClient) ReserveSuspendIdle(ctx context.Context, commandID string) (ordinal uint64, busy core.SuspendBusyReason, err error) {
	payload, err := c.Call(ctx, core.RelayRequestReserveSuspendIdle{CommandID: commandID})
	if err != nil {
		return 0, nil, err
	}
	if reservation, ok := payload.(core.RelayResponsePayloadSuspendReservation); ok {
		switch {
		case reservation.Ordinal != nil && reservation.Refused == nil:
			return *reservation.Ordinal, nil, nil
		case reservation.Ordinal == nil && reservation.Refused != nil:
			return 0, reservation.Refused, nil
		}
	}
	return 0, nil, errors.New("relay returned an unexpected suspend reservation response")
}

// CheckpointBarrierReadyOn is whether an operational state publishes a
// ready checkpoint barrier for commandID: the barrier is held and its
// ready cursor is published, so work admitted behind it cannot start. An
// accepted ReserveIdle alone does not prove this; the worker publishes
// readiness once the barrier actually holds.
func CheckpointBarrierReadyOn(operational *core.RelayOperationalState, commandID string) bool {
	return operational.CheckpointBarrier != nil && *operational.CheckpointBarrier == commandID &&
		operational.CheckpointReady != nil
}

func (c *RelayClient) ReserveIdle(ctx context.Context, commandID string, unrequested bool) (bool, error) {
	payload, err := c.Call(ctx, core.RelayRequestReserveIdle{
		CommandID: commandID,
		// An older worker refuses a field it does not know, and hosts no
		// session terminal for the field to protect.
		Unrequested: unrequested && c.protocolVersion >= core.RelaySessionTerminalProtocol,
	})
	if err != nil {
		return false, err
	}
	if reservation, ok := payload.(core.RelayResponsePayloadIdleReservation); ok {
		return reservation.Ordinal != nil, nil
	}
	return false, errors.New("relay returned an unexpected idle reservation response")
}

// ReserveIdleForPark asks the worker to hold itself for parking under terms.
// refused is empty when the worker granted the reservation, and otherwise
// says why it did not. A worker that cannot decide this is not asked:
// ErrIdleParkUnsupported.
func (c *RelayClient) ReserveIdleForPark(ctx context.Context, commandID string, terms core.IdleParkTerms) (refused string, err error) {
	request := core.RelayRequestReserveIdle{CommandID: commandID, Unrequested: true, Park: &terms}
	if !core.RelayRequestSupportedAt(request, c.protocolVersion) {
		return "", ErrIdleParkUnsupported
	}
	payload, err := c.Call(ctx, request)
	if err != nil {
		return "", err
	}
	if reservation, ok := payload.(core.RelayResponsePayloadIdleReservation); ok {
		switch {
		case reservation.Ordinal != nil && reservation.Refused == nil:
			return "", nil
		case reservation.Ordinal == nil && reservation.Refused != nil && *reservation.Refused != "":
			return *reservation.Refused, nil
		}
	}
	return "", errors.New("relay returned an unexpected park reservation response")
}

// ErrParkCommitUnsupported: the session's worker cannot decide the last step of
// a park. It is stopped without being asked.
var ErrParkCommitUnsupported = errors.New("the session's worker predates the park agreement")

// CommitPark asks the worker, which holds barrier for a park and was last seen
// at cut, to take no more work. refused is empty when it agreed: the caller then
// stops it before it closes this connection, or the worker ends by itself. After
// any error the worker must not be stopped, because it may have taken new work.
func (c *RelayClient) CommitPark(ctx context.Context, barrier string, cut core.RelayCursor) (refused string, err error) {
	request := core.RelayRequestRequestQuiesce{Park: true, Operation: barrier, BarrierCommandID: barrier, Expected: cut}
	if !core.RelayRequestSupportedAt(request, c.protocolVersion) {
		return "", ErrParkCommitUnsupported
	}
	payload, err := c.Call(ctx, request)
	if err != nil {
		return "", err
	}
	switch answer := payload.(type) {
	case core.RelayResponsePayloadQuiesceAccepted:
		return "", nil
	case core.RelayResponsePayloadIdleReservation:
		if answer.Refused != nil {
			return *answer.Refused, nil
		}
	default:
	}
	return "", errors.New("relay returned an unexpected answer to a park")
}

// UnfinishedToolRequests reads how many tool requests with an effect the worker
// holds for the daemon.
func (c *RelayClient) UnfinishedToolRequests(ctx context.Context) (int, error) {
	queue, err := c.SubagentRequests(ctx)
	var rejected *RelayRejected
	if errors.As(err, &rejected) && rejected.Err.Code == core.RelayErrorCodeInvalidState {
		// Its agent was never started, so it asked for nothing.
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	unfinished := 0
	for _, request := range *queue.Requests.Get() {
		if !request.Action.SideEffectFree() {
			unfinished++
		}
	}
	return unfinished, nil
}

// AskParkQuestion has the worker tell its agent that the session is about to be
// parked, and ask what it waits for. since names the wait the question ends
// (core.ParkInquiry.Since). refused is empty when the question was accepted,
// now or by an earlier call for the same wait, and otherwise says why the worker
// does not ask.
func (c *RelayClient) AskParkQuestion(ctx context.Context, since uint64, terms core.IdleParkTerms) (refused string, err error) {
	if c.protocolVersion < core.RelayIdleParkProtocol {
		return "", ErrIdleParkUnsupported
	}
	_, err = c.Submit(ctx, core.ParkQuestionCommandID(since), core.RelayCommandParkQuestion{MinIdleMs: terms.MinIdleMs})
	var rejected *RelayRejected
	if errors.As(err, &rejected) && rejected.Err.Code == core.RelayErrorCodeInvalidState {
		return rejected.Err.Message, nil
	}
	return "", err
}

// ErrIdleParkUnsupported: the session's worker was started by a build that
// does not look for the processes a park would end, so it must not be parked.
var ErrIdleParkUnsupported = errors.New("the session's worker predates idle parking")

// SessionTerminal runs one operation on the session terminal the worker
// hosts. A read waits for output up to core.RelayChangeWaitBound, so it is
// given that long on top of an ordinary request's time.
func (c *RelayClient) SessionTerminal(ctx context.Context, request core.RelayRequestSessionTerminal) (core.RelayResponsePayloadSessionTerminal, error) {
	if !core.RelayRequestSupportedAt(request, c.protocolVersion) {
		return core.RelayResponsePayloadSessionTerminal{}, ErrSessionTerminalUnsupported
	}
	timeout := c.requestTimeout
	if request.Operation == core.RelaySessionTerminalRead {
		timeout += core.RelayChangeWaitBound
	}
	payload, err := c.CallWithTimeout(ctx, request, timeout)
	if err != nil {
		return core.RelayResponsePayloadSessionTerminal{}, err
	}
	if terminal, ok := payload.(core.RelayResponsePayloadSessionTerminal); ok {
		return terminal, nil
	}
	return core.RelayResponsePayloadSessionTerminal{}, errors.New("relay returned an unexpected session terminal response")
}

// ErrSessionTerminalUnsupported: the session's worker was started by a build
// that does not host a terminal.
var ErrSessionTerminalUnsupported = errors.New("the session's worker predates the session terminal")

func (c *RelayClient) ListPinnedFinishedKeys(ctx context.Context, after string) (core.RelayResponsePayloadPinnedFinishedKeys, error) {
	payload, err := c.Call(ctx, core.RelayRequestListPinnedFinishedKeys{AfterKey: after})
	if err != nil {
		return core.RelayResponsePayloadPinnedFinishedKeys{}, err
	}
	page, ok := payload.(core.RelayResponsePayloadPinnedFinishedKeys)
	if !ok {
		return page, errors.New("relay returned an unexpected finished pin page")
	}
	return page, nil
}

// RetireFinishedKeys releases finish-key pins after durable settlement.
func (c *RelayClient) RetireFinishedKeys(ctx context.Context, pins []core.FinishedKeyPin) error {
	request := core.RelayRequestRetireFinishedKeys{Pins: pins}
	if !core.RelayRequestSupportedAt(request, c.protocolVersion) {
		return nil
	}
	payload, err := c.Call(ctx, request)
	if err != nil {
		return err
	}
	if _, ok := payload.(core.RelayResponsePayloadFinishedKeysRetired); !ok {
		return errors.New("relay returned an unexpected finished keys retirement response")
	}
	return nil
}
