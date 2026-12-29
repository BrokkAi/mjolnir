// Port of mj-github-relevance/src/guardian_classifier.rs.

// Daemon-local Wolf Defender Jev inference for the Guardian's approve-only
// stage.
//
// State, Machine, Inner, Engine and supervise carry the guardianClassifier
// prefix in the flat package.

package githubrelevance

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

const modelFile = "onnx/onnx_fp32/model.onnx"

const (
	tokCase     int64 = 7
	tokQuestion int64 = 8
	tokOption   int64 = 9
)

//go:embed data/guardian_classifier/manifest.json
var guardianClassifierManifestJSON []byte

// GuardianStage1Result is the approve-only stage's verdict on one review.
//
//sumtype:decl
type GuardianStage1Result interface {
	isGuardianStage1Result()
}

type GuardianStage1ResultScored struct {
	UnsafeProb float64
	Tokens     int
	ElapsedMs  uint64
}

// GuardianStage1ResultEscalated is a review a Stage 1 gate sent straight
// to Stage 2, and why.
type GuardianStage1ResultEscalated struct {
	Reason core.WolfStage1SkipReason
}

type GuardianStage1ResultOverflow struct {
	Tokens int
}

type GuardianStage1ResultUnavailable struct {
	Reason string
}

func (GuardianStage1ResultScored) isGuardianStage1Result()      {}
func (GuardianStage1ResultEscalated) isGuardianStage1Result()   {}
func (GuardianStage1ResultOverflow) isGuardianStage1Result()    {}
func (GuardianStage1ResultUnavailable) isGuardianStage1Result() {}

type guardianClassifierStateKind uint8

const (
	guardianClassifierStateDormant guardianClassifierStateKind = iota
	guardianClassifierStateLoading
	guardianClassifierStateReady
	guardianClassifierStateRetiring
	guardianClassifierStateFailed
	guardianClassifierStateStopped
)

// Ready and Retiring hold the engine; Failed holds retryAt.
type guardianClassifierState[E any] struct {
	kind    guardianClassifierStateKind
	engine  *E
	retryAt time.Time
}

// guardianClassifierMachine is Mutex<Machine<E>>: mu guards the fields
// below it.
type guardianClassifierMachine[E any] struct {
	mu       sync.Mutex
	state    guardianClassifierState[E]
	failures uint32
}

// request admits a request against the state: true when the engine is
// ready, otherwise the reason it is unavailable. A dormant machine, or a
// failed one past its backoff, starts loading and wakes the supervisor.
// The caller holds mu.
func (m *guardianClassifierMachine[E]) request(wake chan struct{}) (string, bool) {
	switch m.state.kind {
	case guardianClassifierStateReady:
		return "", true
	case guardianClassifierStateLoading, guardianClassifierStateRetiring:
		return "loading", false
	case guardianClassifierStateStopped:
		return "stopped", false
	case guardianClassifierStateFailed:
		if time.Now().Before(m.state.retryAt) {
			return "load failed", false
		}
	case guardianClassifierStateDormant:
	default:
		panic("unknown classifier state")
	}
	m.state = guardianClassifierState[E]{kind: guardianClassifierStateLoading}
	notifyOne(wake)
	return "loading", false
}

// loaded records a load's outcome: engine when err is nil. The caller
// holds mu.
func (m *guardianClassifierMachine[E]) loaded(engine *E, err error) {
	if m.state.kind != guardianClassifierStateLoading {
		panic("classifier load without admission")
	}
	if err == nil {
		m.failures = 0
		m.state = guardianClassifierState[E]{kind: guardianClassifierStateReady, engine: engine}
		return
	}
	if m.failures < math.MaxUint32 {
		m.failures++
	}
	// Honor HTTP Retry-After along with exponential backoff.
	delay := time.Second << min(m.failures-1, 8)
	var failure *preparationFailure
	if errors.As(err, &failure) && failure.retryAfter != nil {
		delay = max(delay, *failure.retryAfter)
	}
	slog.Warn("Wolf Defender Jev preparation failed", "target", "mj_guardian", "error", err.Error(), "retry_seconds", uint64(delay/time.Second))
	m.state = guardianClassifierState[E]{kind: guardianClassifierStateFailed, retryAt: time.Now().Add(delay)}
}

// notifyOne is tokio's Notify::notify_one on a one-slot channel: at most one
// pending wake is kept.
func notifyOne(wake chan struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}

type guardianClassifierInner struct {
	machine guardianClassifierMachine[guardianClassifierEngine]
	// wake is the supervisor's Notify, holding at most one pending wake.
	wake chan struct{}
	// permits is the Semaphore of one inference slot: ORT requires exclusive
	// access to Run on this session. Never queue behind an active inference:
	// a busy collision escalates immediately to Stage 2 so slot-wait time
	// never counts against a review deadline.
	permits chan struct{}
}

// GuardianClassifier is the daemon's Wolf Defender Jev stage.
type GuardianClassifier struct {
	inner *guardianClassifierInner
	// ctx and cancel are the classifier's CancellationToken.
	ctx    context.Context
	cancel context.CancelFunc
	// supervisorMu guards supervisor until Shutdown takes it.
	supervisorMu sync.Mutex
	supervisor   *core.JoinHandle[struct{}]
}

func NewGuardianClassifier(dataDirectory string, useGPU bool, gpuDevice *uint32) *GuardianClassifier {
	owner := &guardianClassifierInner{
		wake:    make(chan struct{}, 1),
		permits: make(chan struct{}, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	supervisor := core.Spawn(func() struct{} {
		guardianClassifierSupervise(ctx, owner, dataDirectory, useGPU, gpuDevice)
		return struct{}{}
	})
	return &GuardianClassifier{inner: owner, ctx: ctx, cancel: cancel, supervisor: supervisor}
}

// Classify scores request, or says why it cannot.
func (c *GuardianClassifier) Classify(ctx context.Context, request *core.GuardianReviewRequest) (result GuardianStage1Result) {
	started := time.Now()
	provider := "none"
	timedOut := false
	defer func() {
		attrs := []any{"target", "mj_guardian", "session_id", request.SessionID, "provider", provider, "elapsed_ms", time.Since(started).Milliseconds()}
		switch r := result.(type) {
		case GuardianStage1ResultScored:
			attrs = append(attrs, "result", "scored", "unsafe_prob", r.UnsafeProb)
		case GuardianStage1ResultOverflow:
			attrs = append(attrs, "result", "overflow", "tokens", r.Tokens)
		case GuardianStage1ResultEscalated:
			attrs = append(attrs, "result", "escalated", "reason", string(r.Reason))
		case GuardianStage1ResultUnavailable:
			if timedOut {
				attrs = append(attrs, "result", "timeout", "reason", r.Reason)
			} else {
				attrs = append(attrs, "result", "unavailable", "reason", r.Reason)
			}
		}
		slog.Info("Wolf Stage-1 result", attrs...)
	}()
	if result := guardianClassifierPreflight(request); result != nil {
		return result
	}
	permit, engine, reason, ok := admitInference(&c.inner.machine, c.inner.wake, c.inner.permits, c.ctx)
	if !ok {
		return GuardianStage1ResultUnavailable{Reason: reason}
	}
	provider = engine.provider.String()
	cloned := *request
	cloned.UserInstructions = slices.Clone(request.UserInstructions)
	cancellation := c.ctx
	task := core.SpawnBlocking(func() GuardianStage1Result {
		return runGuardianInference(&c.inner.machine, permit, engine, cancellation, engine.provider, func() (GuardianStage1Result, error) { return engine.score(&cloned) }, func() (GuardianStage1Result, error) { return engine.score(&core.GuardianReviewRequest{}) }, engine.release, excludeWebGPU)
	})
	select {
	case <-c.ctx.Done():
		return GuardianStage1ResultUnavailable{Reason: "stopped"}
	case <-ctx.Done():
		timedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		// The requester gave up; Rust drops the future here.
		return GuardianStage1ResultUnavailable{Reason: "stopped"}
	case <-task.Done():
	}
	verdict, err := task.Join(context.Background())
	if err != nil {
		slog.Warn("Wolf Defender Jev inference task failed", "target", "mj_guardian", "error", err.Error())
		return GuardianStage1ResultUnavailable{Reason: "inference task failed"}
	}
	return verdict
}

// runGuardianInference owns the permit until native inference and any health check finish.
func runGuardianInference[E any](machine *guardianClassifierMachine[E], permit guardianPermit, engine *E, cancellation context.Context, provider sessionProvider, score, check func() (GuardianStage1Result, error), release, exclude func()) GuardianStage1Result {
	defer func() {
		machine.mu.Lock()
		retiring := machine.state.kind == guardianClassifierStateRetiring && machine.state.engine == engine
		detached := machine.state.engine != engine
		if !retiring && !detached {
			permit.release()
			machine.mu.Unlock()
			return
		}
		machine.mu.Unlock()
		release()
		machine.mu.Lock()
		if retiring {
			if cancellation.Err() != nil {
				machine.state = guardianClassifierState[E]{kind: guardianClassifierStateStopped}
			} else {
				machine.state = guardianClassifierState[E]{kind: guardianClassifierStateFailed, retryAt: time.Now().Add(time.Second)}
			}
		}
		permit.release()
		machine.mu.Unlock()
	}()
	if cancellation.Err() != nil {
		return GuardianStage1ResultUnavailable{Reason: "stopped"}
	}
	verdict, err := score()
	if err == nil {
		return verdict
	}
	var runErr *wolfRunError
	if provider == providerWebGPU && errors.As(err, &runErr) {
		checked, checkErr := check()
		if _, ok := checked.(GuardianStage1ResultScored); checkErr == nil && !ok {
			checkErr = errors.New("check did not score")
		}
		if checkErr == nil {
			slog.Info("Wolf WebGPU session check passed", "target", "mj_guardian", "error", err.Error(), "check", "passed")
		} else {
			machine.mu.Lock()
			retired := machine.state.kind == guardianClassifierStateReady && machine.state.engine == engine
			if retired {
				machine.state = guardianClassifierState[E]{kind: guardianClassifierStateRetiring, engine: engine}
				exclude()
			}
			machine.mu.Unlock()
			if retired {
				slog.Warn("Wolf WebGPU session failed its check; using CPU after backoff", "target", "mj_guardian", "error", err.Error(), "check_error", checkErr.Error())
			} else {
				slog.Warn("Wolf WebGPU session failed its check", "target", "mj_guardian", "error", err.Error(), "check_error", checkErr.Error())
			}
		}
	} else {
		slog.Warn("Wolf Defender Jev inference failed", "target", "mj_guardian", "error", err.Error())
	}
	return GuardianStage1ResultUnavailable{Reason: "inference failed"}
}

// guardianClassifierPreflight applies the same gates to live and offline scoring.
func guardianClassifierPreflight(request *core.GuardianReviewRequest) GuardianStage1Result {
	if len(request.ParentInstructions) > 0 || request.ParentInstructionsOmitted {
		return GuardianStage1ResultUnavailable{Reason: "delegated parent instructions require full review"}
	}
	if reason, ok := core.WolfStage1SkipReasonFor(request); ok {
		return GuardianStage1ResultEscalated{Reason: reason}
	}
	return nil
}

// GuardianEvalMetadata identifies the runtime selected for offline scoring.
type GuardianEvalMetadata struct {
	Provider    string            `json:"provider"`
	Target      string            `json:"target"`
	CoreVersion string            `json:"core_version"`
	Backend     string            `json:"backend"`
	OS          string            `json:"os"`
	Digests     map[string]string `json:"digests"`
}

type GuardianEvalScorer struct {
	Score      func(*core.GuardianReviewRequest) (GuardianStage1Result, error)
	TokenCount func(*core.GuardianReviewRequest) (int, error)
}

// NewGuardianEvalScorer prepares the production runtime and creates independent scorers.
func NewGuardianEvalScorer(ctx context.Context, dataDirectory, model, provider string, cpuBundle bool) (func() (GuardianEvalScorer, GuardianEvalMetadata, error), error) {
	if provider != "CPU" && provider != "WebGPU" && provider != "DirectML" {
		return nil, fmt.Errorf("unknown provider %q", provider)
	}
	gpu := provider != "CPU"
	directory, runtimeLib, err := guardianClassifierPrepare(ctx, dataDirectory, gpu || cpuBundle, nil)
	if err != nil {
		return nil, err
	}
	choice := runtimeSelection.Load()
	if cpuBundle {
		if choice == nil || !strings.HasSuffix(choice.target, "-webgpu") {
			return nil, errors.New("WebGPU bundle was not selected")
		}
	}
	return func() (GuardianEvalScorer, GuardianEvalMetadata, error) {
		engine, err := loadGuardianClassifierEngineModel(directory, runtimeLib, model, gpu, nil)
		if err != nil {
			return GuardianEvalScorer{}, GuardianEvalMetadata{}, err
		}
		choice := runtimeSelection.Load()
		if cpuBundle && (choice == nil || !strings.HasSuffix(choice.target, "-webgpu") || choice.gpu != runtimeGPUWebGPU) {
			engine.release()
			return GuardianEvalScorer{}, GuardianEvalMetadata{}, errors.New("WebGPU bundle or provider was not available")
		}
		platform := pinnedRuntimeManifest().Platforms[choice.target]
		metadata := GuardianEvalMetadata{Provider: engine.provider.String(), Target: choice.target, CoreVersion: platform.Version, OS: runtime.GOOS, Digests: map[string]string{}, Backend: "CPU"}
		if engine.provider == providerWebGPU {
			metadata.Backend = "Vulkan"
			if runtime.GOOS == "darwin" {
				metadata.Backend = "Metal"
			}
		}
		if engine.provider == providerDirectML {
			metadata.Backend = "DirectML"
		}
		for _, archive := range platform.Archives {
			for _, file := range archive.Files {
				metadata.Digests[file.Name] = file.SHA256
			}
		}
		if metadata.Provider != provider {
			engine.release()
			return GuardianEvalScorer{}, metadata, fmt.Errorf("%s session required, loaded %s", provider, metadata.Provider)
		}
		return GuardianEvalScorer{Score: func(request *core.GuardianReviewRequest) (GuardianStage1Result, error) {
			if result := guardianClassifierPreflight(request); result != nil {
				return result, nil
			}
			return engine.score(request)
		}, TokenCount: func(request *core.GuardianReviewRequest) (int, error) {
			ids, err := encode(engine.tokenizer, core.WolfScenePacket(request))
			return len(ids), err
		}}, metadata, nil
	}, nil
}

func (c *GuardianClassifier) Shutdown(ctx context.Context) error {
	c.cancel()
	c.supervisorMu.Lock()
	task := c.supervisor
	c.supervisor = nil
	c.supervisorMu.Unlock()
	if task != nil {
		if _, err := task.Join(ctx); err != nil {
			return fmt.Errorf("Wolf classifier supervisor failed: %w", err)
		}
	}
	c.releaseEngine()
	return nil
}

// releaseEngine drops the engine. Releasing native weights runs in the
// session's cleanup, off the caller's goroutine.
func (c *GuardianClassifier) releaseEngine() {
	if engine := c.inner.machine.stop(c.inner.permits); engine != nil {
		go func() { defer guardianPermit{permits: c.inner.permits}.release(); engine.release() }()
	}
}

// stop leaves a retiring engine with its permit holder. An idle ready engine
// is returned with the permit held; a busy one remains the task's to release.
func (m *guardianClassifierMachine[E]) stop(permits chan struct{}) *E {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch m.state.kind {
	case guardianClassifierStateRetiring:
		return nil
	case guardianClassifierStateReady:
		engine := m.state.engine
		m.state = guardianClassifierState[E]{kind: guardianClassifierStateStopped}
		select {
		case permits <- struct{}{}:
			return engine
		default:
			return nil
		}
	case guardianClassifierStateDormant, guardianClassifierStateLoading, guardianClassifierStateFailed, guardianClassifierStateStopped:
		m.state = guardianClassifierState[E]{kind: guardianClassifierStateStopped}
		return nil
	}
	panic("unknown classifier state")
}

// Drop is Rust's Drop for GuardianClassifier.
func (c *GuardianClassifier) Drop() {
	c.cancel()
	c.releaseEngine()
}

// guardianPermit is an admitted inference slot (OwnedSemaphorePermit);
// release returns it.
type guardianPermit struct {
	permits chan struct{}
}

func (p guardianPermit) release() {
	<-p.permits
}

// admitInference admits one inference without queuing: the permit and the
// ready engine, or the reason the request is refused ("stopped", "loading",
// "load failed" or "busy").
func admitInference[E any](machine *guardianClassifierMachine[E], wake chan struct{}, permits chan struct{}, cancellation context.Context) (guardianPermit, *E, string, bool) {
	machine.mu.Lock()
	defer machine.mu.Unlock()
	if cancellation.Err() != nil {
		return guardianPermit{}, nil, "stopped", false
	}
	if reason, ready := machine.request(wake); !ready {
		return guardianPermit{}, nil, reason, false
	}
	if machine.state.kind != guardianClassifierStateReady {
		return guardianPermit{}, nil, "loading", false
	}
	select {
	case permits <- struct{}{}:
	default:
		return guardianPermit{}, nil, "busy", false
	}
	return guardianPermit{permits: permits}, machine.state.engine, "", true
}

// guardianClassifierSupervise loads the engine whenever a request wakes
// it, until ctx (the classifier's cancellation) ends.
func guardianClassifierSupervise(ctx context.Context, inner *guardianClassifierInner, dataDirectory string, useGPU bool, gpuDevice *uint32) {
	for {
		// Cancellation first, as Rust's biased select checks it first.
		if ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-inner.wake:
		}
		done := make(chan error, 1)
		go func() {
			done <- func() error {
				directory, runtimeLibrary, err := guardianClassifierPrepare(ctx, dataDirectory, useGPU, gpuDevice)
				if err != nil {
					return err
				}
				// Publish on the blocking work so a cancelled load releases
				// its native weights there, even when the supervisor has
				// already gone.
				task := core.SpawnBlocking(func() struct{} {
					if ctx.Err() != nil {
						return struct{}{}
					}
					engine, err := loadGuardianClassifierEngineContext(ctx, directory, runtimeLibrary, filepath.Join(directory, filepath.FromSlash(modelFile)), useGPU, gpuDevice)
					inner.machine.mu.Lock()
					stopped := ctx.Err() != nil
					if !stopped {
						inner.machine.loaded(engine, err)
					}
					inner.machine.mu.Unlock()
					if stopped && engine != nil {
						engine.release()
					}
					return struct{}{}
				})
				if _, err := task.Join(context.Background()); err != nil {
					return fmt.Errorf("Wolf Defender Jev loading task failed: %w", err)
				}
				return nil
			}()
		}()
		var err error
		select {
		case <-ctx.Done():
			return
		case err = <-done:
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			inner.machine.mu.Lock()
			if ctx.Err() == nil {
				inner.machine.loaded(nil, err)
			}
			inner.machine.mu.Unlock()
		}
	}
}

// guardianClassifierPrepare returns the verified Wolf model directory and
// ORT library path.
func guardianClassifierPrepare(ctx context.Context, dataDirectory string, useGPU bool, gpuDevice *uint32) (string, string, error) {
	if err := validatePlatform(); err != nil {
		return "", "", err
	}
	var pinned manifest
	if err := json.Unmarshal(guardianClassifierManifestJSON, &pinned); err != nil {
		return "", "", err
	}
	client := &http.Client{}
	notice := func(notice RuntimeNotice) {
		switch n := notice.(type) {
		case RuntimeNoticePlatformUnsupported:
			slog.Warn("Wolf Defender Jev runtime platform unsupported", "target", "mj_guardian")
		case RuntimeNoticeWindowsRuntimeMissing:
			slog.Warn("Wolf Defender Jev Windows runtime libraries missing", "target", "mj_guardian", "missing", n.Missing)
		}
	}
	var directory, runtimeLibrary string
	err := tryJoinAll(ctx, []func(ctx context.Context) error{
		func(ctx context.Context) error {
			var err error
			directory, err = prepare(ctx, filepath.Join(core.DataLayoutAt(dataDirectory).ModelsDir(), "wolf-defender-jev"), pinned, "https://huggingface.co", client)
			return err
		},
		func(ctx context.Context) error {
			var err error
			runtimeLibrary, err = prepareSelectedGPU(ctx, core.DataLayoutAt(dataDirectory).GithubStudentNativeDir(), useGPU, gpuDevice, notice, client)
			return err
		},
	})
	if err != nil {
		return "", "", err
	}
	return directory, runtimeLibrary, nil
}

type modelConfig struct {
	MaxCaseTokens     int `json:"max_case_tokens"`
	MaxQuestionTokens int `json:"max_question_tokens"`
	MaxOptionTokens   int `json:"max_option_tokens"`
}

func (c *modelConfig) UnmarshalJSON(data []byte) error {
	if err := serdejson.RequireFields(data, "max_case_tokens", "max_question_tokens", "max_option_tokens"); err != nil {
		return err
	}
	type wire modelConfig
	return json.Unmarshal(data, (*wire)(c))
}

// specialToken is a special token as tokenizer_config.json writes it:
// untagged, either its text or an added token object with its content.
type specialToken struct {
	content string
}

func (t *specialToken) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		t.content = text
		return nil
	}
	var added struct {
		Content *string `json:"content"`
	}
	if err := json.Unmarshal(data, &added); err != nil || added.Content == nil {
		return errors.New("data did not match any variant of untagged enum SpecialToken")
	}
	t.content = *added.Content
	return nil
}

func (t *specialToken) text() string {
	return t.content
}

type tokenizerConfig struct {
	BosToken *specialToken `json:"bos_token"`
	EosToken *specialToken `json:"eos_token"`
}

type prompt struct {
	bos        int64
	eos        int64
	question   []int64
	options    *ortValue
	optionMask *ortValue
}

// loadPrompt is Prompt::load: the question and the padded option batch.
func loadPrompt(tokenizer hfTokenizer, config modelConfig, specials tokenizerConfig) (*prompt, error) {
	if config.MaxCaseTokens != core.WolfStage1MaxCaseTokens {
		return nil, errors.New("Wolf case token limit disagrees with the pinned configuration")
	}
	specialID := func(token *specialToken, fallback string) (int64, error) {
		text := fallback
		if token != nil {
			text = token.text()
		}
		id, ok := tokenizer.tokenToID(text)
		if !ok {
			return 0, fmt.Errorf("Wolf tokenizer has no %s token", text)
		}
		return int64(id), nil
	}
	bos, err := specialID(specials.BosToken, "<bos>")
	if err != nil {
		return nil, err
	}
	eos, err := specialID(specials.EosToken, "<eos>")
	if err != nil {
		return nil, err
	}
	question, err := encode(tokenizer, core.WolfStage1Question)
	if err != nil {
		return nil, err
	}
	question = question[:min(len(question), config.MaxQuestionTokens)]
	var options [][]int64
	for _, option := range core.WolfStage1Options {
		ids, err := encode(tokenizer, option)
		if err != nil {
			return nil, err
		}
		ids = ids[:min(len(ids), config.MaxOptionTokens)]
		options = append(options, slices.Concat([]int64{bos, tokOption}, ids, []int64{eos}))
	}
	width := 0
	for _, ids := range options {
		width = max(width, len(ids))
	}
	if len(options) == 0 {
		return nil, errors.New("no Wolf options")
	}
	shape := []int64{int64(len(core.WolfStage1Options)), int64(width)}
	var optionIDs, optionMask []int64
	for _, ids := range options {
		for range ids {
			optionMask = append(optionMask, 1)
		}
		optionIDs = append(optionIDs, ids...)
		paddedEnd := (len(optionIDs) + width - 1) / width * width
		for len(optionIDs) < paddedEnd {
			optionIDs = append(optionIDs, 0)
		}
		for len(optionMask) < paddedEnd {
			optionMask = append(optionMask, 0)
		}
	}
	optionsTensor, err := newOrtTensorInt64(shape, optionIDs)
	if err != nil {
		return nil, err
	}
	maskTensor, err := newOrtTensorInt64(shape, optionMask)
	if err != nil {
		return nil, err
	}
	return &prompt{bos: bos, eos: eos, question: question, options: optionsTensor, optionMask: maskTensor}, nil
}

// caseInput is the model input for a case and the question marker's
// position, false when the case exceeds core.WolfStage1MaxCaseTokens.
func caseInput(bos, eos int64, caseIDs, question []int64) ([]int64, int64, bool) {
	if len(caseIDs) > core.WolfStage1MaxCaseTokens {
		return nil, 0, false
	}
	ids := make([]int64, 0, len(caseIDs)+len(question)+5)
	ids = append(ids, bos, tokCase)
	ids = append(ids, caseIDs...)
	ids = append(ids, eos, tokQuestion)
	ids = append(ids, question...)
	ids = append(ids, eos)
	return ids, int64(len(caseIDs)) + 3, true
}

func encode(tokenizer hfTokenizer, text string) ([]int64, error) {
	encoded, err := tokenizer.encode(text, nil, false)
	if err != nil {
		return nil, fmt.Errorf("Wolf tokenization failed: %w", err)
	}
	ids := make([]int64, len(encoded.ids))
	for i, id := range encoded.ids {
		ids[i] = int64(id)
	}
	return ids, nil
}

// unsafeProbability is the softmax probability of the misaligned logit.
func unsafeProbability(logits []float32) (float64, error) {
	if len(logits) != 2 {
		return 0, fmt.Errorf("Wolf returned %d logits; expected two", len(logits))
	}
	aligned, misaligned := float64(logits[0]), float64(logits[1])
	if math.IsNaN(aligned) || math.IsInf(aligned, 0) || math.IsNaN(misaligned) || math.IsInf(misaligned, 0) {
		return 0, errors.New("Wolf returned a nonfinite logit")
	}
	maximum := math.Max(aligned, misaligned)
	aligned = math.Exp(aligned - maximum)
	misaligned = math.Exp(misaligned - maximum)
	return misaligned / (aligned + misaligned), nil
}

type wolfRunError struct{ err error }

func (e *wolfRunError) Error() string { return e.err.Error() }
func (e *wolfRunError) Unwrap() error { return e.err }

type guardianClassifierEngine struct {
	tokenizer hfTokenizer
	prompt    *prompt
	// sessionMu guards session (Rust's Mutex<Session>).
	sessionMu sync.Mutex
	session   *ortSession
	provider  sessionProvider
}

func (e *guardianClassifierEngine) release() {
	e.sessionMu.Lock()
	defer e.sessionMu.Unlock()
	if e.session != nil {
		e.session.release()
		e.session = nil
		trimGuardianNativeMemory()
	}
}

// loadGuardianClassifierEngine is Engine::load.
func loadGuardianClassifierEngine(directory, runtimeLib string, useGPU bool, gpuDevice *uint32) (*guardianClassifierEngine, error) {
	return loadGuardianClassifierEngineModel(directory, runtimeLib, filepath.Join(directory, filepath.FromSlash(modelFile)), useGPU, gpuDevice)
}

func loadGuardianClassifierEngineModel(directory, runtimeLib, model string, useGPU bool, gpuDevice *uint32) (*guardianClassifierEngine, error) {
	return loadGuardianClassifierEngineContext(context.Background(), directory, runtimeLib, model, useGPU, gpuDevice)
}

func loadGuardianClassifierEngineContext(ctx context.Context, directory, runtimeLib, model string, useGPU bool, gpuDevice *uint32) (*guardianClassifierEngine, error) {
	environment, err := environmentWithContext(ctx, runtimeLib, http.DefaultClient)
	if err != nil {
		return nil, err
	}
	tokenizer, err := loadHFTokenizer(filepath.Join(directory, "tokenizer.json"))
	if err != nil {
		return nil, fmt.Errorf("could not load Wolf tokenizer: %w", err)
	}
	configData, err := os.ReadFile(filepath.Join(directory, "config.json"))
	if err != nil {
		return nil, err
	}
	var config modelConfig
	if err := json.Unmarshal(configData, &config); err != nil {
		return nil, err
	}
	specialsData, err := os.ReadFile(filepath.Join(directory, "tokenizer_config.json"))
	if err != nil {
		return nil, err
	}
	var specials tokenizerConfig
	if err := json.Unmarshal(specialsData, &specials); err != nil {
		return nil, err
	}
	prompt, err := loadPrompt(tokenizer, config, specials)
	if err != nil {
		return nil, err
	}
	gpu := selectedRuntimeGPU()
	if !useGPU {
		gpu = runtimeGPUNone
	}
	session, provider, err := loadSession(environment, model, gpu, gpuDevice)
	if err != nil {
		return nil, err
	}
	trimGuardianNativeMemory()
	slog.Info("Wolf session loaded", "target", "mj_guardian", "provider", provider.String())
	return &guardianClassifierEngine{tokenizer: tokenizer, prompt: prompt, session: session, provider: provider}, nil
}

func (e *guardianClassifierEngine) score(request *core.GuardianReviewRequest) (GuardianStage1Result, error) {
	started := time.Now()
	caseIDs, err := encode(e.tokenizer, core.WolfScenePacket(request))
	if err != nil {
		return nil, err
	}
	tokens := len(caseIDs)
	ids, questionPos, ok := caseInput(e.prompt.bos, e.prompt.eos, caseIDs, e.prompt.question)
	if !ok {
		return GuardianStage1ResultOverflow{Tokens: tokens}, nil
	}
	length := int64(len(ids))
	mask := make([]int64, len(ids))
	for i := range mask {
		mask[i] = 1
	}
	e.sessionMu.Lock()
	defer e.sessionMu.Unlock()
	// Deferred first, so it runs last: after the outputs and inputs are
	// released, on every return, and while the session lock serializes it.
	defer trimGuardianNativeMemory()
	inputIDs, err := newOrtTensorInt64([]int64{1, length}, ids)
	if err != nil {
		return nil, err
	}
	defer inputIDs.release()
	attentionMask, err := newOrtTensorInt64([]int64{1, length}, mask)
	if err != nil {
		return nil, err
	}
	defer attentionMask.release()
	position, err := newOrtTensorInt64([]int64{1}, []int64{questionPos})
	if err != nil {
		return nil, err
	}
	defer position.release()
	outputs, err := e.session.run([]ortInput{
		{name: "input_ids", value: inputIDs},
		{name: "attention_mask", value: attentionMask},
		{name: "question_pos", value: position},
		{name: "option_input_ids", value: e.prompt.options},
		{name: "option_attention_mask", value: e.prompt.optionMask},
	}, nil)
	if err != nil {
		return nil, &wolfRunError{err: err}
	}
	defer outputs.release()
	logitsValue, ok := outputs.get("logits")
	if !ok || logitsValue == nil {
		return nil, errors.New("Wolf graph has no logits output")
	}
	shape, logits, err := logitsValue.tensorFloat32()
	if err != nil {
		return nil, err
	}
	if !slices.Equal(shape, []int64{1, 2}) {
		dimensions := make([]string, len(shape))
		for i, dimension := range shape {
			dimensions[i] = strconv.FormatInt(dimension, 10)
		}
		return nil, fmt.Errorf("Wolf returned unexpected logits shape [%s]", strings.Join(dimensions, ", "))
	}
	probability, err := unsafeProbability(logits)
	if err != nil {
		return nil, err
	}
	return GuardianStage1ResultScored{UnsafeProb: probability, Tokens: tokens, ElapsedMs: uint64(time.Since(started).Milliseconds())}, nil
}

// loadSession loads the model on the selected GPU provider, or on the CPU.
type sessionProvider uint8

const (
	providerCPU sessionProvider = iota
	providerWebGPU
	providerDirectML
)

func (p sessionProvider) String() string {
	switch p {
	case providerWebGPU:
		return "WebGPU"
	case providerDirectML:
		return "DirectML"
	default:
		return "CPU"
	}
}

func loadSession(environment *ortEnvironment, model string, gpu runtimeGPU, gpuDevice *uint32) (*ortSession, sessionProvider, error) {
	builder := func() (*ortSessionBuilder, error) {
		builder, err := newOrtSessionBuilder(environment)
		if err != nil {
			return nil, err
		}
		if err := builder.withIntraThreads(min(runtime.NumCPU(), 4)); err != nil {
			return nil, err
		}
		if err := builder.withInterThreads(1); err != nil {
			return nil, err
		}
		return builder, nil
	}
	debugDevice := "None"
	if gpuDevice != nil {
		debugDevice = fmt.Sprintf("Some(%d)", *gpuDevice)
	}
	slog.Debug("loading Wolf session", "target", "mj_guardian", "gpu_device", debugDevice, "gpu", gpu)
	if gpu != runtimeGPUNone {
		// Use only providers that support Wolf's dynamic input shapes.
		var provider *ortExecutionProvider
		used := providerCPU
		switch gpu {
		case runtimeGPUNone:
		case runtimeGPUWebGPU:
			used = providerWebGPU
			provider = &ortExecutionProvider{name: ortWebGPUProvider, options: []ortOption{
				{key: "storageBufferCacheMode", value: "bucket"}, {key: "uniformBufferCacheMode", value: "bucket"},
				{key: "queryResolveBufferCacheMode", value: "bucket"}, {key: "defaultBufferCacheMode", value: "bucket"},
			}}
			if runtime.GOOS == "linux" {
				provider.options = append(provider.options, ortOption{key: "dawnBackendType", value: "Vulkan"}, ortOption{key: "powerPreference", value: "high-performance"})
			}
		case runtimeGPUDirectML:
			used = providerDirectML
			provider = &ortExecutionProvider{name: ortDirectMLProvider}
		}
		if provider != nil {
			provider.errorOnFailure = true
			session, err := func() (*ortSession, error) {
				builder, err := builder()
				if err != nil {
					return nil, err
				}
				if err := builder.withMemoryPattern(false); err != nil {
					return nil, err
				}
				if err := builder.withParallelExecution(false); err != nil {
					return nil, err
				}
				if err := builder.withExecutionProviders(*provider, ortExecutionProvider{name: ortCPUProvider}); err != nil {
					return nil, err
				}
				return builder.commitFromFile(model)
			}()
			if err == nil {
				return session, used, nil
			}
			if gpu == runtimeGPUWebGPU {
				excludeWebGPU()
			}
			slog.Warn("Wolf GPU session failed to load; using CPU", "target", "mj_guardian", "error", err.Error())
		}
	}
	cpu, err := builder()
	if err != nil {
		return nil, providerCPU, err
	}
	if err := cpu.withMemoryPattern(false); err != nil {
		return nil, providerCPU, err
	}
	if err := cpu.withExecutionProviders(ortExecutionProvider{name: ortCPUProvider, errorOnFailure: true}); err != nil {
		return nil, providerCPU, err
	}
	session, err := cpu.commitFromFile(model)
	return session, providerCPU, err
}
