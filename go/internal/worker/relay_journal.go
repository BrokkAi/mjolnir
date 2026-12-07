// Port of mj-worker/src/relay/journal.rs.
//
// Durable storage for the relay: the on-disk journal of sealed and active
// segments, snapshot persistence, restart recovery, and the parts of
// DurableRelay that make an event or a snapshot durable before it is
// acknowledged to a caller.

package worker

import (
	"bufio"
	"cmp"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// retainedTerminalCommands is the number of terminal command ids kept past
// journal acknowledgement so a retried submit with a known id is answered
// from the ledger instead of re-run.
const retainedTerminalCommands = core.RelayRetryIDRetention

// relayPathExists is Rust's Path::exists: false on any metadata error.
func relayPathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// relayJournalIsGz is Rust's `path.extension() == Some("gz")`. Like Rust, a
// name that is only a leading dot and an extension (".gz") has none.
func relayJournalIsGz(path string) bool {
	name := filepath.Base(path)
	dot := strings.LastIndexByte(name, '.')
	return dot > 0 && name[dot+1:] == "gz"
}

// RelayJournalSpan is the range of ordinals one journal file holds.
type RelayJournalSpan struct {
	// path is Rust's #[cfg(test)] field: only tests read it, and only they
	// fill it in, but a Go struct cannot leave a field out of a build.
	path string
	// fileFirstOrdinal is the physical first ordinal in path.
	fileFirstOrdinal uint64
	fileLastOrdinal  uint64
}

func sealedRelayJournalMetadata(path string) (RelayJournalSpan, error) {
	name := filepath.Base(path)
	if !utf8.ValidString(name) {
		return RelayJournalSpan{}, fmt.Errorf("relay segment has a non-UTF-8 name: %s", path)
	}
	rangeText, named := strings.CutPrefix(name, "segment-")
	if named {
		rangeText, named = strings.CutSuffix(rangeText, ".jsonl.gz")
	}
	if !named {
		return RelayJournalSpan{}, fmt.Errorf("invalid sealed relay segment name %s", path)
	}
	firstText, lastText, found := strings.Cut(rangeText, "-")
	if !found {
		return RelayJournalSpan{}, fmt.Errorf("invalid sealed relay segment range %s", path)
	}
	first, err := parseRustU64(firstText)
	if err != nil {
		return RelayJournalSpan{}, fmt.Errorf("parse first ordinal from %s: %w", path, err)
	}
	last, err := parseRustU64(lastText)
	if err != nil {
		return RelayJournalSpan{}, fmt.Errorf("parse last ordinal from %s: %w", path, err)
	}
	if first == 0 || first > last {
		return RelayJournalSpan{}, fmt.Errorf("invalid sealed relay segment range %d-%d", first, last)
	}
	return RelayJournalSpan{
		path:             path,
		fileFirstOrdinal: first,
		fileLastOrdinal:  last,
	}, nil
}

// parseRustU64 is Rust's `str::parse::<u64>`: ASCII digits with an optional
// leading '+', with Rust's error texts.
func parseRustU64(text string) (uint64, error) {
	if text == "" {
		return 0, errors.New("cannot parse integer from empty string")
	}
	digits := strings.TrimPrefix(text, "+")
	if digits == "" {
		return 0, errors.New("invalid digit found in string")
	}
	for _, character := range digits {
		if character < '0' || character > '9' {
			return 0, errors.New("invalid digit found in string")
		}
	}
	value, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return 0, errors.New("number too large to fit in target type")
	}
	return value, nil
}

// relayJournalVisitor receives each record of a journal file and its encoded
// length. Returning stop=true ends the scan (Rust's ControlFlow::Break);
// false continues it.
type relayJournalVisitor func(event core.RelayEvent, encodedLen int) (stop bool, err error)

func visitRelayJournalFile(path string, mode JournalReadMode, visitor relayJournalVisitor) ([]RelayJournalGap, error) {
	if !relayPathExists(path) {
		return nil, nil
	}
	if relayJournalIsGz(path) {
		file, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("open %s: %w", path, err)
		}
		defer file.Close()
		// flate2's GzDecoder reports a bad header on the first read; Go's
		// reader reports it here, under the same context.
		decoder, err := gzip.NewReader(bufio.NewReader(file))
		if err != nil {
			return nil, fmt.Errorf("read relay journal %s: %w", path, err)
		}
		// flate2's GzDecoder reads a single gzip member.
		decoder.Multistream(false)
		defer decoder.Close()
		scan, err := visitRelayJournalReader(path, bufio.NewReader(decoder), mode.withoutTailRepair(), visitor)
		if err != nil {
			return nil, err
		}
		return scan.gaps, nil
	}

	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	scan, err := visitRelayJournalReader(path, bufio.NewReader(file), mode, visitor)
	file.Close()
	if err != nil {
		return nil, err
	}
	if scan.truncateTo != nil {
		torn, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			return nil, fmt.Errorf("open torn relay journal %s: %w", path, err)
		}
		if err := torn.Truncate(int64(*scan.truncateTo)); err != nil {
			torn.Close()
			return nil, err
		}
		if err := torn.Sync(); err != nil {
			torn.Close()
			return nil, err
		}
		if err := torn.Close(); err != nil {
			return nil, err
		}
		if err := core.SyncDirectory(filepath.Dir(path)); err != nil {
			return nil, err
		}
	}
	return scan.gaps, nil
}

// JournalReadMode is how a journal file is read when a record does not parse.
type JournalReadMode int

const (
	// JournalReadModeStrict is read-only and strict: an unparseable
	// terminated record aborts the scan. A torn tail (no trailing newline)
	// stops cleanly without touching the file.
	JournalReadModeStrict JournalReadMode = iota
	// JournalReadModeRepairTail is startup repair of the live active segment:
	// like Strict, but a torn tail is truncated to the last complete record.
	JournalReadModeRepairTail
	// JournalReadModeRecover is recovery: an unparseable terminated record is
	// skipped and recorded as a byte gap; the scan recovers every intact
	// record either side of it. A torn tail stops cleanly (never truncates —
	// recovery is read-only).
	JournalReadModeRecover
)

// withoutTailRepair: tail repair is meaningless for a compressed sealed
// segment (its bytes are gzip-framed and immutable), so drop it there while
// keeping recovery.
func (m JournalReadMode) withoutTailRepair() JournalReadMode {
	if m == JournalReadModeRepairTail {
		return JournalReadModeStrict
	}
	return m
}

// RelayJournalGap is a run of unrecoverable bytes skipped during Recover —
// one or more corrupt records. The surrounding good records are recovered;
// the caller correlates the byte range with ordinals from the events it did
// receive.
type RelayJournalGap struct {
	byteOffset uint64
	byteLen    int
}

type RelayJournalScan struct {
	truncateTo *uint64
	gaps       []RelayJournalGap
}

func visitRelayJournalReader(
	path string,
	reader *bufio.Reader,
	mode JournalReadMode,
	visitor relayJournalVisitor,
) (RelayJournalScan, error) {
	var line []byte
	var completeBytes uint64
	var gaps []RelayJournalGap
	for {
		consumed, terminated, err := core.ReadBoundedLine(reader, &line, core.RelayEventByteBudget)
		if err != nil {
			return RelayJournalScan{}, fmt.Errorf("read relay journal %s: %w", path, err)
		}
		if consumed == 0 {
			return RelayJournalScan{gaps: gaps}, nil
		}
		if !terminated {
			// A line with no trailing newline is a partial or in-flight
			// append, never a committed event: appendRelayEvent writes each
			// record and its newline in a single call. Stop at the last
			// complete record instead of parsing the torn bytes (which fails
			// with an "EOF while parsing" error). Repair mode truncates the
			// torn tail; every other mode leaves the file untouched for the
			// writer to finish.
			scan := RelayJournalScan{gaps: gaps}
			if mode == JournalReadModeRepairTail {
				validLen := completeBytes
				scan.truncateTo = &validLen
			}
			return scan, nil
		}
		recordOffset := completeBytes
		if completeBytes > math.MaxUint64-uint64(consumed) {
			return RelayJournalScan{}, errors.New("relay journal length overflow")
		}
		completeBytes += uint64(consumed)
		if len(line) == 0 {
			continue
		}
		var event core.RelayEvent
		if err := json.Unmarshal(line, &event); err != nil {
			// A terminated record that will not parse is unrecoverable. In
			// recovery, skip it so its corruption cannot poison the intact
			// records around it; otherwise fail as before.
			if mode == JournalReadModeRecover {
				slog.Warn("skipping unparseable relay journal record during recovery",
					"journal", path, "byte_offset", recordOffset, "bytes", len(line), "error", err)
				gaps = append(gaps, RelayJournalGap{byteOffset: recordOffset, byteLen: len(line)})
				continue
			}
			return RelayJournalScan{}, fmt.Errorf("parse relay journal %s at byte offset %d: %w", path, recordOffset, err)
		}
		// A record that parses but whose bytes were altered fails to recompute
		// its own digest. In recovery that is corruption too — skip it so a
		// flipped byte cannot be served as a valid but wrong record, and so it
		// cannot poison its neighbours. Strict/RepairTail leave this to the
		// caller's own validation, as before.
		if mode == JournalReadModeRecover {
			if err := core.ValidateRelayEventSelf(&event); err != nil {
				slog.Warn("skipping relay journal record that failed self-validation during recovery",
					"journal", path, "byte_offset", recordOffset, "bytes", len(line), "error", err)
				gaps = append(gaps, RelayJournalGap{byteOffset: recordOffset, byteLen: len(line)})
				continue
			}
		}
		stop, err := visitor(event, len(line))
		if err != nil {
			return RelayJournalScan{}, err
		}
		if stop {
			return RelayJournalScan{gaps: gaps}, nil
		}
	}
}

func readRestoredRelaySeed(root string) (*core.RestoredRelaySeed, error) {
	path := core.RestoredRelaySeedPath(root)
	if _, err := os.Stat(path); err != nil {
		return nil, nil
	}
	bytes, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var seed core.RestoredRelaySeed
	if err := json.Unmarshal(bytes, &seed); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := seed.Validate(); err != nil {
		return nil, fmt.Errorf("validate %s: %w", path, err)
	}
	return &seed, nil
}

func (r *DurableRelay) appendRelayEvent(commandID *string, observation core.RelayObservation) (uint64, error) {
	if err := r.prepareJournalAppend(commandID, observation); err != nil {
		return 0, err
	}
	return r.appendRelayEventAfterCheckpointHold(commandID, observation)
}

func (r *DurableRelay) prepareJournalAppend(commandID *string, observation core.RelayObservation) error {
	if err := r.flushPendingTextChunk(); err != nil {
		return err
	}
	if r.fatalSyncError != nil {
		return fmt.Errorf("relay writes disabled after sync failure: %s", *r.fatalSyncError)
	}
	// If this event ends the hold, deferred writes must be recorded first.
	if err := r.endCheckpointHoldFor(commandID, observation); err != nil {
		return err
	}
	// Releasing a hold can replay a final buffered text chunk.
	return r.flushPendingTextChunk()
}

// appendRelayEventAfterCheckpointHold journals one event. Budget failures
// here precede journal commit. A submit ends any hold separately so deferred
// writes cannot be mistaken for its own rejection.
func (r *DurableRelay) appendRelayEventAfterCheckpointHold(commandID *string, observation core.RelayObservation) (uint64, error) {
	return r.appendRelayEventInner(commandID, observation, false)
}

// appendHookAck journals the acknowledgement of the active hook lease, the
// one append the lease does not refuse.
func (r *DurableRelay) appendHookAck(commandID *string, observation core.RelayObservation) (uint64, error) {
	if err := r.prepareJournalAppend(commandID, observation); err != nil {
		return 0, err
	}
	return r.appendRelayEventInner(commandID, observation, true)
}

func (r *DurableRelay) appendRelayEventInner(commandID *string, observation core.RelayObservation, hookAck bool) (uint64, error) {
	if lease := r.activeHookLease; !hookAck && lease != nil {
		keys := map[string]struct{}{}
		switch observed := observation.(type) {
		case core.RelayObservationMailboxEventsDelivered:
			for _, key := range observed.EventKeys {
				keys[key] = struct{}{}
			}
		case core.RelayObservationCommandQueued:
			if wake, isWake := observed.Command.(core.RelayCommandMailboxWake); isWake {
				for _, event := range wake.Events {
					keys[event.Key] = struct{}{}
				}
			}
		}
		if slices.ContainsFunc(lease.Events, func(event core.MailboxEvent) bool {
			_, conflicts := keys[event.Key]
			return conflicts
		}) {
			return 0, errors.New("mailbox events are leased to a tool hook")
		}
		if delivered, isDelivery := observation.(core.RelayObservationMailboxEventsDelivered); lease.Steering != nil && isDelivery && delivered.Steering != nil {
			return 0, errors.New("steering is leased to a tool hook")
		}
	}
	if r.snapshot.LatestOrdinal == math.MaxUint64 {
		return 0, errors.New("relay event ordinal exhausted")
	}
	ordinal := r.snapshot.LatestOrdinal + 1
	// Clamp before digesting so the recorded digest covers what was actually
	// written, and so recording an observation cannot fail on size alone.
	observation, err := core.ClampObservation(observation, core.RelayEventByteBudget-core.RelayEventEnvelopeReserve)
	if err != nil {
		return 0, err
	}
	// v2: self-describing records carry no chain link, so a corrupt record
	// can never invalidate the events after it. The frontier is still tracked
	// by latest_digest for cursor validation; it just is not folded into the
	// next record's digest.
	event := core.RelayEvent{
		Format:       core.RelayEventFormatV2,
		Ordinal:      ordinal,
		RecordedAtMs: core.EpochMillis(),
		Observation:  observation,
	}
	if commandID != nil {
		id := *commandID
		event.CommandID = &id
	}
	digest, err := core.RelayEventDigest(&event)
	if err != nil {
		return 0, err
	}
	event.Digest = digest
	encoded, err := workerRuntimeMarshalJSON(event)
	if err != nil {
		return 0, fmt.Errorf("serialize relay event: %w", err)
	}
	if err := core.EnsureByteBudget(len(encoded), core.RelayEventByteBudget, "relay event"); err != nil {
		return 0, err
	}
	stageSnapshot := r.stagesSnapshot(event.Observation)
	started := time.Now()
	nextSnapshot := r.snapshot.Clone()
	if err := core.ApplyRelayEvent(&nextSnapshot, &event); err != nil {
		return 0, err
	}
	r.timing.stageCloneUs += uint64(time.Since(started).Microseconds())
	if stageSnapshot {
		started = time.Now()
		if err := core.EnsureSerializedBudget(nextSnapshot.OperationalState(), core.RelayStateByteBudget, "relay operational state"); err != nil {
			return 0, err
		}
		r.timing.budgetSerializeUs += uint64(time.Since(started).Microseconds())
	}
	started = time.Now()
	err = r.commitImage(&nextSnapshot, []core.RelayEvent{event})
	r.timing.journalSyncUs += uint64(time.Since(started).Microseconds())
	if err != nil {
		return 0, err
	}
	r.timing.journalAppends++
	if update, ok := event.Observation.(core.RelayObservationSessionUpdate); ok && update.Update.Kind == acpschema.SessionUpdateKindAgentMessageChunk {
		r.timing.agentMessageChunkAppends++
	}
	if err := core.ReachTestHook("journal_append_before_snapshot_publication"); err != nil {
		return 0, err
	}

	// A delivered steer terminalizes its queued prompt. Capture the summary
	// before publishing the snapshot that drops terminal execution bodies.
	var summaryPrompt *string
	if deliveredID, delivered := transcript.DeliveredPromptCommandID(event.Observation); delivered {
		if dispatch, found := r.snapshot.Dispatches[deliveredID]; found {
			if blocks, isPrompt := core.RelayCommandPromptBlocks(dispatch.Command); isPrompt {
				texts := []string{}
				for _, block := range blocks {
					if block.Kind == acpschema.ContentBlockKindText && block.Text != nil {
						texts = append(texts, block.Text.Text)
					}
				}
				promptText := strings.Join(texts, "\n")
				summaryPrompt = &promptText
			}
		}
	}
	previousNativeSessionID := r.snapshot.NativeSessionID
	previousAssessment := r.snapshot.Assessment
	r.retireToolsAtBoundary(&nextSnapshot, event.Observation)
	r.snapshot = nextSnapshot
	if hookAck {
		r.activeHookLease = nil
	}
	// The running turn's report span and last message follow the applied
	// event, so a completion transition can decide reportability in this
	// same lock.
	r.observeLocalTurn(&event)
	// A journaled event moves the frontier, which ends every cut.
	r.checkpointMailboxText = nil
	if update, ok := event.Observation.(core.RelayObservationSessionUpdate); ok {
		r.observeCommittedTools(&update.Update, event.RecordedAtMs)
	}
	if !relayOptionalStringEqual(r.snapshot.NativeSessionID, previousNativeSessionID) {
		r.forgetAntigravityState()
	}
	if started, ok := event.Observation.(core.RelayObservationCommandStarted); ok &&
		r.snapshot.ActivePrompt != nil && r.snapshot.ActivePrompt.CommandID == started.CommandID {
		r.antigravityPromptStarted()
	}
	// The snapshot was replaced with a deep copy, so the old pointer still
	// holds the previous value.
	if r.classifiesTurns() && !reflect.DeepEqual(r.snapshot.Assessment, previousAssessment) {
		r.publishAssessmentDiagnostic()
	}
	if _, started := event.Observation.(core.RelayObservationHarnessTurnStarted); started &&
		r.snapshot.AutonomousHarnessTurn() != nil {
		r.turnContext.ObserveAutonomousTurnStart()
	}
	r.turnContext.ObserveRelay(event.Observation, summaryPrompt)
	authorizationChanged := false
	switch observed := event.Observation.(type) {
	case core.RelayObservationCommandStarted:
		authorizationChanged = true
	case core.RelayObservationElicitationResolved:
		authorizationChanged = observed.Reply != nil || observed.Answers != nil
	case core.RelayObservationCommandQueued:
		_, authorizationChanged = observed.Command.(core.RelayCommandSeedAssessmentContext)
	case core.RelayObservationCommandCompleted:
		switch observed.Outcome.(type) {
		case core.RelayCommandOutcomeSteered, core.RelayCommandOutcomePrompt, core.RelayCommandOutcomeContextCleared:
			authorizationChanged = true
		}
	case core.RelayObservationSessionUpdate:
		authorizationChanged = observed.Update.Kind == acpschema.SessionUpdateKindAgentMessageChunk
	case core.RelayObservationHarnessTurnSettled:
		authorizationChanged = !observed.PromptInFlight
	}
	delegatedChanged := false
	switch observed := event.Observation.(type) {
	case core.RelayObservationCommandStarted, core.RelayObservationMailboxEventsDelivered:
		delegatedChanged = true
	case core.RelayObservationCommandCompleted:
		switch observed.Outcome.(type) {
		case core.RelayCommandOutcomeSteered, core.RelayCommandOutcomeContextCleared:
			delegatedChanged = true
		}
	}
	if delegatedChanged {
		r.turnContext.SetDelegatedParentInstructions(&r.snapshot)
	}
	if authorizationChanged {
		r.turnContext.SetAuthorizationContext(r.snapshot.AuthorizationContext())
	}
	switch observed := event.Observation.(type) {
	case core.RelayObservationElicitationResolved:
		r.turnContext.SyncTrustedUserInputs(r.snapshot.TrustedUserInputsClone())
	case core.RelayObservationGuardianReviewed:
		r.turnContext.SyncPriorGuardianReviews(r.snapshot.PriorGuardianReviewsClone())
	case core.RelayObservationCommandCompleted:
		if _, cleared := observed.Outcome.(core.RelayCommandOutcomeContextCleared); cleared {
			r.activeHookLease = nil
			r.turnContext.ClearPriorGuardianReviews()
			r.turnContext.SetTrustedUserInputs(nil)
		}
	}
	invalidates := r.snapshot.Execution == core.RelayExecutionStateClosing ||
		r.snapshot.Execution == core.RelayExecutionStateClosed
	switch event.Observation.(type) {
	case core.RelayObservationHarnessTurnStarted, core.RelayObservationSessionRestarted, core.RelayObservationAgentInitialized:
		invalidates = true
	}
	if invalidates {
		r.turnContext.Invalidate()
	}
	idleChanged := r.refreshIdleClock(event.RecordedAtMs)
	r.pushHotEvent(event)
	if idleChanged {
		if err := r.persistSnapshot(); err != nil {
			return 0, err
		}
	}
	if err := r.settleLocalQuota(); err != nil {
		return 0, err
	}
	if err := r.suppressChildAssessment(); err != nil {
		return 0, err
	}
	r.serviceLiveBaselines()
	return ordinal, nil
}

func (r *DurableRelay) retireToolsAtBoundary(next *core.RelaySnapshot, observation core.RelayObservation) {
	switch observed := observation.(type) {
	case core.RelayObservationSessionRestarted, core.RelayObservationClosing, core.RelayObservationClosed:
		r.forgetHarnessProcesses()
		return
	case core.RelayObservationCommandCompleted:
		if _, closed := observed.Outcome.(core.RelayCommandOutcomeClosed); closed {
			r.forgetHarnessProcesses()
			return
		}
	}
	if prompt := r.snapshot.ActivePrompt; prompt != nil &&
		(next.ActivePrompt == nil || next.ActivePrompt.CommandID != prompt.CommandID) {
		owner := core.ForegroundOwnerPrompt{Value: prompt.CommandID}
		if next.Goal.Running() && next.Execution == core.RelayExecutionStateRunning {
			var continuingOwner core.ForegroundOwner = core.ForegroundOwnerUnowned{}
			if next.HarnessTurn != nil {
				continuingOwner = core.ForegroundOwnerHarnessTurn{Value: next.HarnessTurn.FirstOrdinal}
			}
			r.foregroundTools.TransferOwner(owner, continuingOwner)
		} else {
			r.foregroundTools.RetireOwner(owner)
		}
	}
	previousTurn := r.snapshot.HarnessTurn
	nextTurn := next.HarnessTurn
	if (previousTurn == nil) != (nextTurn == nil) || (previousTurn != nil && *previousTurn != *nextTurn) {
		if previousTurn != nil {
			r.foregroundTools.RetireOwner(core.ForegroundOwnerHarnessTurn{Value: previousTurn.FirstOrdinal})
		}
		if nextTurn != nil && next.ActivePrompt == nil {
			r.foregroundTools.TransferOwner(core.ForegroundOwnerUnowned{}, core.ForegroundOwnerHarnessTurn{Value: nextTurn.FirstOrdinal})
		}
	}
	markerlessGoalEnded := r.snapshot.Goal.Running() &&
		!next.Goal.Running() &&
		next.ActivePrompt == nil &&
		nextTurn == nil
	contextCleared := false
	if completed, ok := observation.(core.RelayObservationCommandCompleted); ok {
		_, contextCleared = completed.Outcome.(core.RelayCommandOutcomeContextCleared)
	}
	if markerlessGoalEnded || contextCleared {
		// No remaining turn can retire markerless calls after this boundary.
		r.foregroundTools.RetireOwner(core.ForegroundOwnerUnowned{})
	}
}

func (r *DurableRelay) observeCommittedTools(update *acpschema.SessionUpdate, recordedAtMs int64) {
	if (update.Kind == acpschema.SessionUpdateKindToolCall || update.Kind == acpschema.SessionUpdateKindToolCallUpdate) &&
		r.snapshot.Execution != core.RelayExecutionStateClosing &&
		r.snapshot.Execution != core.RelayExecutionStateClosed {
		var owner core.ForegroundOwner = core.ForegroundOwnerUnowned{}
		terminal, hosted := "", false
		if update.Kind == acpschema.SessionUpdateKindToolCall && core.IsFallbackTerminalToolCall(update.ToolCall) {
			for _, content := range update.ToolCall.Content {
				if content.Terminal != nil {
					terminal, hosted = string(content.Terminal.TerminalID), true
					break
				}
			}
		}
		if hosted {
			owner = core.ForegroundOwnerHostedTerminal{Value: terminal}
		} else if prompt := r.snapshot.ActivePrompt; prompt != nil {
			owner = core.ForegroundOwnerPrompt{Value: prompt.CommandID}
		} else if turn := r.snapshot.HarnessTurn; turn != nil {
			owner = core.ForegroundOwnerHarnessTurn{Value: turn.FirstOrdinal}
		}
		started := recordedAtMs
		if step := r.stepClock.StartedAtMs(); step != nil {
			started = *step
		}
		r.foregroundTools.ObserveForOwner(update, started, owner)
	}
	if r.backgroundWork == BackgroundWorkPolicyKimiTasks {
		r.trackAgentTerminalToolCall(update)
		r.trackKimiBackgroundAgent(update)
	}
}

// relayOptionalStringEqual is Option<String> equality.
func relayOptionalStringEqual(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// stagesSnapshot is whether appending this observation has to stage and
// persist a snapshot.
func (r *DurableRelay) stagesSnapshot(observation core.RelayObservation) bool {
	if r.stageSnapshotEveryAppend {
		return true
	}
	return core.ObservationChangesState(observation)
}

// commitImage makes the working snapshot and the events it follows durable
// in one transaction. An acknowledgement that moved the retained frontier
// prunes the outbox and the ledger entries below it in the same commit. A
// failed write restores the committed snapshot, keeping the acknowledgement
// the relay already accepted; a failed sync fences every later write.
func (r *DurableRelay) commitImage(working *core.RelaySnapshot, events []core.RelayEvent) error {
	if r.fatalSyncError != nil {
		return fmt.Errorf("relay writes disabled after sync failure: %s", *r.fatalSyncError)
	}
	var through *uint64
	if r.acknowledgementGCPending || working.AcknowledgedThrough > r.durableAcknowledgedThrough {
		retained := working.RetainedThrough()
		through = &retained
	}
	if through != nil {
		for _, commandID := range prunableCommandIDs(working, *through) {
			delete(working.HandledCommands, commandID)
			delete(working.Dispatches, commandID)
		}
	}
	_, commitErr := r.db.commitBatch(working, events, through)
	if commitErr == nil {
		r.durableAcknowledgedThrough = working.AcknowledgedThrough
		r.acknowledgementGCPending = false
		if through != nil {
			// A fresh slice: a reader may still hold the old one.
			retained := make([]core.RelayEvent, 0, len(r.hotEvents))
			for _, event := range r.hotEvents {
				if event.Ordinal > *through {
					retained = append(retained, event)
				}
			}
			r.hotEvents = retained
		}
		return nil
	}
	switch commitErr.kind {
	case relayCommitWriteRolledBack:
		acknowledgedThrough := r.snapshot.AcknowledgedThrough
		acknowledgedDigest := r.snapshot.AcknowledgedDigest
		r.snapshot = r.db.committedSnapshot().Clone()
		if acknowledgedThrough > r.snapshot.AcknowledgedThrough {
			r.snapshot.AcknowledgedThrough = acknowledgedThrough
			r.snapshot.AcknowledgedDigest = acknowledgedDigest
		}
	case relayCommitFsyncFatal:
		failure := fmt.Sprintf("%v", commitErr.err)
		r.fatalSyncError = &failure
	}
	return commitErr.err
}

func (r *DurableRelay) persistSnapshot() error {
	return r.commitSnapshot(r.snapshot.Clone())
}

// commitSnapshot adopts a staged snapshot only once it is durable.
func (r *DurableRelay) commitSnapshot(nextSnapshot core.RelaySnapshot) error {
	// These checkpoint fields can change without a journal event. A
	// partially read cut must not combine their old and new values.
	contextText := func(context *core.PendingPromptContext) *string {
		if context == nil {
			return nil
		}
		return &context.Text
	}
	cutChanged := r.snapshot.CheckpointReadyThrough != nil &&
		(!reflect.DeepEqual(contextText(r.snapshot.PendingPromptContext), contextText(nextSnapshot.PendingPromptContext)) ||
			!reflect.DeepEqual(r.snapshot.NativeUseEvidence, nextSnapshot.NativeUseEvidence))
	started := time.Now()
	err := r.commitImage(&nextSnapshot, nil)
	r.timing.snapshotPersistUs += uint64(time.Since(started).Microseconds())
	if err != nil {
		return err
	}
	r.timing.snapshotPersists++
	r.snapshot = nextSnapshot
	r.checkpointMailboxText = nil
	if cutChanged {
		if err := r.spoilCheckpointCut(); err != nil {
			return err
		}
	}
	return nil
}
func (r *DurableRelay) pushHotEvent(event core.RelayEvent) {
	if len(r.hotEvents) == core.RelayHotEventCapacity {
		r.hotEvents = r.hotEvents[1:]
	}
	r.hotEvents = append(r.hotEvents, event)
}

// finishAcknowledgementGC collects the journal below an acknowledgement that
// became durable. A failure keeps the collection pending for the next write.
func (r *DurableRelay) finishAcknowledgementGC() error {
	if r.acknowledgementGCPending {
		r.acknowledgementGCPending = false
		if err := r.garbageCollectRelayHistory(); err != nil {
			r.acknowledgementGCPending = true
			return err
		}
	}
	return nil
}

func (r *DurableRelay) garbageCollectRelayHistory() error {
	if len(prunableCommandIDs(&r.snapshot, r.snapshot.RetainedThrough())) != 0 {
		r.acknowledgementGCPending = true
	}
	if r.acknowledgementGCPending || !core.ValueEqual(*r.db.committedSnapshot(), r.snapshot) {
		return r.persistSnapshot()
	}
	return nil
}

// prunableCommandIDs lists ledger entries whose command is terminal at or
// below through, except for the newest retainedTerminalCommands and
// owner-pinned receipts.
//
// Their events are no longer retained, but a controller that lost the reply
// to a submit may still retry it with the same command id after
// acknowledging past its completion. Keeping a bounded tail of terminal ids
// lets that retry be answered with the original acceptance instead of
// running the command twice. Rust: DurableRelay::prunable_command_ids.
func prunableCommandIDs(snapshot *core.RelaySnapshot, through uint64) []string {
	// Protect legacy receipts in place until the daemon attributes them;
	// copying their IDs could overflow an already full persisted snapshot.
	if snapshot.LegacyCommandRetention {
		return nil
	}
	pinned := map[string]struct{}{}
	for _, commandIDs := range snapshot.CommandRetention {
		for _, commandID := range commandIDs {
			pinned[commandID] = struct{}{}
		}
	}
	type terminalCommand struct {
		ordinal   uint64
		commandID string
	}
	var terminal []terminalCommand
	for commandID, handled := range snapshot.HandledCommands {
		if _, held := pinned[commandID]; held {
			continue
		}
		if handled.TerminalOrdinal != nil && *handled.TerminalOrdinal <= through {
			terminal = append(terminal, terminalCommand{ordinal: *handled.TerminalOrdinal, commandID: commandID})
		}
	}
	slices.SortFunc(terminal, func(a, b terminalCommand) int {
		return cmp.Or(cmp.Compare(b.ordinal, a.ordinal), cmp.Compare(b.commandID, a.commandID))
	})
	if len(terminal) <= retainedTerminalCommands {
		return nil
	}
	var prunable []string
	for _, entry := range terminal[retainedTerminalCommands:] {
		// Work tracking and login recovery still own the latest turn's
		// receipt even when controls have pushed it beyond the retry tail.
		if snapshot.TurnCompletion != nil && snapshot.TurnCompletion.CommandID == entry.commandID {
			continue
		}
		// Startup still consumes these receipts after /clear resets
		// native-use evidence; selector failures are consumed too.
		if slices.Contains(snapshot.InitialCommandIDs, entry.commandID) {
			continue
		}
		prunable = append(prunable, entry.commandID)
	}
	return prunable
}

// acceptedCommandIDs lists the dispatches that match keep, by the ordinal at
// which each was accepted (then command id), skipping any without a ledger
// entry.
func (r *DurableRelay) acceptedCommandIDs(keep func(commandID string, dispatch core.RelayDispatchRecord) bool) []string {
	type accepted struct {
		ordinal   uint64
		commandID string
	}
	var commands []accepted
	for commandID, dispatch := range r.snapshot.Dispatches {
		if !keep(commandID, dispatch) {
			continue
		}
		if handled, found := r.snapshot.HandledCommands[commandID]; found {
			commands = append(commands, accepted{ordinal: handled.AcceptedOrdinal, commandID: commandID})
		}
	}
	slices.SortFunc(commands, func(a, b accepted) int {
		return cmp.Or(cmp.Compare(a.ordinal, b.ordinal), cmp.Compare(a.commandID, b.commandID))
	})
	ids := make([]string, len(commands))
	for index, command := range commands {
		ids[index] = command.commandID
	}
	return ids
}

func relayDispatchSettled(state core.RelayDispatchState) bool {
	return state == core.RelayDispatchStateCompleted ||
		state == core.RelayDispatchStateRejected ||
		state == core.RelayDispatchStateInterrupted
}

func (r *DurableRelay) recoverNonterminalCommands() error {
	relayLocal := r.acceptedCommandIDs(func(commandID string, dispatch core.RelayDispatchRecord) bool {
		return (core.RelayCommandIsRelayLocal(dispatch.Command) || r.isRelayLocalInterrupt(commandID)) &&
			!relayDispatchSettled(dispatch.State)
	})
	for _, commandID := range relayLocal {
		if err := r.finishRelayLocalCommand(commandID); err != nil {
			return err
		}
	}

	// Checkpoint barriers are controller-owned coordination commands. A
	// restarted relay has no owner that can complete them, regardless of
	// whether they were merely accepted, started, or already ready.
	ownerlessBarriers := r.acceptedCommandIDs(func(_ string, dispatch core.RelayDispatchRecord) bool {
		_, barrier := dispatch.Command.(core.RelayCommandBeginCheckpoint)
		return barrier && !relayDispatchSettled(dispatch.State)
	})
	for _, commandID := range ownerlessBarriers {
		// The transcript does not show this; the log and the journal do.
		slog.Info("relay restarted without the controller that owned the checkpoint barrier", "command_id", commandID)
		if _, err := r.RecordCommandInterrupted(
			commandID,
			core.OutcomeReasonOwnerLostOnRestart,
			"relay restarted without the controller that owned the checkpoint barrier",
		); err != nil {
			return err
		}
	}

	inFlight := r.acceptedCommandIDs(func(_ string, dispatch core.RelayDispatchRecord) bool {
		return dispatch.State == core.RelayDispatchStateInFlight
	})
	restoredClose := false
	for _, commandID := range inFlight {
		dispatch := r.snapshot.Dispatches[commandID]
		if _, closing := dispatch.Command.(core.RelayCommandClose); closing {
			// Closing an already-closed session is idempotent. Preserve the
			// durable close intent across a relay process restart.
			dispatch.State = core.RelayDispatchStatePending
			r.snapshot.Dispatches[commandID] = dispatch
			restoredClose = true
			continue
		}
		if shell, running := dispatch.Command.(core.RelayCommandRunUserShell); running {
			message := "worker restarted while the shell command was running; it was not replayed"
			if _, err := r.RecordCommandCompleted(commandID, core.RelayCommandOutcomeUserShell{
				Result: core.UserShellResult{
					Command: shell.Command,
					Status:  core.UserShellStatusInterrupted,
					Error:   &message,
				},
			}); err != nil {
				return err
			}
			continue
		}
		// Applying this interruption records that an in-flight prompt may
		// have reached ACP before the runtime's use notification was persisted
		// (see the CommandInterrupted arm of ApplyRelayEvent).
		if _, err := r.RecordCommandInterrupted(
			commandID,
			core.OutcomeReasonWorkerRestarted,
			"worker restarted while the ACP command was in flight; it was not replayed",
		); err != nil {
			return err
		}
	}
	if restoredClose {
		return r.persistSnapshot()
	}
	return nil
}
