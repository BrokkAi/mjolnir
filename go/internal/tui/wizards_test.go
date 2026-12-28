// Port of mj-tui/src/wizards/tests.rs.
//
// ratatui's Terminal over a TestBackend is [wizardsTerminal] here: each draw
// renders a fresh frame into a buffer of the terminal's size and keeps it.
// Rust's test-only render::render is [wizardsRender]. Rust compares actions
// with their derived PartialEq; [wzEqual] does the same over Go values,
// where an empty slice or map and a nil one are the same value, as they are
// for a Rust Vec or BTreeMap.

package tui

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// goldenCapture is Rust's thread-local GOLDEN_CAPTURE. The tests of this
// package do not run in parallel, so one package variable serves.
type goldenCapture struct {
	label      *string
	lastAction *string
	output     strings.Builder
}

var wizardsGoldenCapture goldenCapture

func captureScenario(t *testing.T, label string, run func(*testing.T)) {
	t.Helper()
	wizardsGoldenCapture.label = &label
	wizardsGoldenCapture.lastAction = nil
	// A failing scenario leaves through t.Fatal; the label must not outlive
	// it into the next test.
	defer func() { wizardsGoldenCapture.label = nil }()
	run(t)
}

func captureAction(action DashboardAction) {
	if wizardsGoldenCapture.label == nil {
		return
	}
	text := wzDebug(action)
	if last := wizardsGoldenCapture.lastAction; last != nil && *last == text {
		return
	}
	fmt.Fprintf(&wizardsGoldenCapture.output, "action: %s\n", text)
	wizardsGoldenCapture.lastAction = &text
}

func captureDetail(label, value string) {
	if wizardsGoldenCapture.label != nil {
		fmt.Fprintf(&wizardsGoldenCapture.output, "%s: %s\n", label, value)
	}
}

func captureRender(width, height int, lines []string) {
	if label := wizardsGoldenCapture.label; label != nil {
		fmt.Fprintf(&wizardsGoldenCapture.output, "=== %s (%dx%d) ===\n%s\n", *label, width, height, strings.Join(lines, "\n"))
	}
}

func setLocalContainerCapacity(dashboard *DashboardState, total, committed, remaining core.HostContainerSize, complete bool) {
	setContainerCapacityForTargets(dashboard, []string{"podman"}, total, committed, remaining, complete)
}

func setContainerCapacityForTargets(dashboard *DashboardState, targetIDs []string, total, committed, remaining core.HostContainerSize, complete bool) {
	reserved := core.ReservedContainerCapacity(total)
	dashboard.SetContainerCapacities(map[string]wiretypes.RuntimeContainerCapacity{
		"local": {
			TargetIDs: targetIDs,
			Capacity: core.HostContainerCapacity{
				Total:     total,
				Reserved:  reserved,
				Committed: committed,
				Remaining: remaining,
				Complete:  complete,
			},
		},
	})
}

func capturedDrawn(dashboard *DashboardState, width, height int) []string {
	lines := drawn(dashboard, width, height)
	captureRender(width, height, lines)
	return lines
}

func takeGoldenOutput() string {
	output := wizardsGoldenCapture.output.String()
	wizardsGoldenCapture.output.Reset()
	return output
}

// wizardsRender draws the combined surface with no conversation on it, as
// Rust's test-only render::render does.
func wizardsRender(frame *chat.Frame, dashboard *DashboardState) {
	withNoColorOverrideForTest(true, func() struct{} {
		renderCombinedForTest(frame, dashboard, map[string]*chat.ActiveChat{}, map[PaneId]string{}, false)
		return struct{}{}
	})
}

// wizardsTerminal stands in for ratatui's Terminal over a TestBackend.
type wizardsTerminal struct {
	width, height int
	buffer        *uv.Buffer
}

func newWizardsTerminal(width, height int) *wizardsTerminal {
	return &wizardsTerminal{width: width, height: height, buffer: uv.NewBuffer(width, height)}
}

// draw renders one frame of the dashboard and keeps its buffer.
func (t *wizardsTerminal) draw(dashboard *DashboardState) {
	t.buffer = uv.NewBuffer(t.width, t.height)
	wizardsRender(chat.NewFrame(t.buffer), dashboard)
}

// lines is the last drawn buffer as one string per row.
func (t *wizardsTerminal) lines() []string {
	return bufferLines(t.buffer)
}

// wzEqual is Rust's derived PartialEq over Go values: structs field by
// field (unexported fields included), pointers and interfaces by what they
// hold, nil slices and maps equal to empty ones, and a SubagentPolicy by
// the Rust variant it stands for (wzPolicyValuesEqual).
func wzEqual(a, b any) bool {
	return wzEqualValues(reflect.ValueOf(a), reflect.ValueOf(b))
}

var wzSubagentPolicyType = reflect.TypeFor[core.SubagentPolicy]()

func wzEqualValues(a, b reflect.Value) bool {
	if !a.IsValid() || !b.IsValid() {
		return a.IsValid() == b.IsValid()
	}
	if a.Type() != b.Type() {
		return false
	}
	if a.Type() == wzSubagentPolicyType {
		return wzPolicyValuesEqual(a, b)
	}
	switch a.Kind() {
	case reflect.Pointer:
		if a.IsNil() || b.IsNil() {
			return a.IsNil() == b.IsNil()
		}
		if a.Pointer() == b.Pointer() {
			return true
		}
		return wzEqualValues(a.Elem(), b.Elem())
	case reflect.Interface:
		if a.IsNil() || b.IsNil() {
			return a.IsNil() == b.IsNil()
		}
		return wzEqualValues(a.Elem(), b.Elem())
	case reflect.Struct:
		for i := range a.NumField() {
			if !wzEqualValues(a.Field(i), b.Field(i)) {
				return false
			}
		}
		return true
	case reflect.Slice, reflect.Array:
		if a.Len() != b.Len() {
			return false
		}
		for i := range a.Len() {
			if !wzEqualValues(a.Index(i), b.Index(i)) {
				return false
			}
		}
		return true
	case reflect.Map:
		if a.Len() != b.Len() {
			return false
		}
		iter := a.MapRange()
		for iter.Next() {
			other := b.MapIndex(iter.Key())
			if !other.IsValid() || !wzEqualValues(iter.Value(), other) {
				return false
			}
		}
		return true
	case reflect.Bool:
		return a.Bool() == b.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return a.Int() == b.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return a.Uint() == b.Uint()
	case reflect.Float32, reflect.Float64:
		return a.Float() == b.Float()
	case reflect.Complex64, reflect.Complex128:
		return a.Complex() == b.Complex()
	case reflect.String:
		return a.String() == b.String()
	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return a.Pointer() == b.Pointer()
	case reflect.Invalid:
	}
	panic(fmt.Sprintf("wzEqual: unsupported kind %v", a.Kind()))
}

// wzPolicyValuesEqual is SubagentPolicy's derived PartialEq on values that
// reflection may have reached through unexported fields. Go spells Native
// as the zero mode as well as "native", and only Mjolnir carries choices,
// so the variant decides first (SubagentPolicy.Equal) and Mjolnir's fields
// compare after.
func wzPolicyValuesEqual(a, b reflect.Value) bool {
	left := core.SubagentPolicy{Mode: core.SubagentPolicyMode(a.FieldByName("Mode").String())}
	right := core.SubagentPolicy{Mode: core.SubagentPolicyMode(b.FieldByName("Mode").String())}
	if !left.Equal(right) {
		return false
	}
	if !left.UsesMjolnir() {
		return true
	}
	for _, field := range []string{"Straightforward", "Subtle", "Orchestrators", "NoWorkers", "NoOracle"} {
		if !wzEqualValues(a.FieldByName(field), b.FieldByName(field)) {
			return false
		}
	}
	return true
}

// wzAction fails t unless got is want.
func wzAction(t testing.TB, got, want DashboardAction, context ...any) {
	t.Helper()
	if !wzEqual(got, want) {
		t.Fatalf("action %s, want %s %s", wzDebug(got), wzDebug(want), fmt.Sprint(context...))
	}
}

// wzContains fails t unless text contains needle.
func wzContains(t testing.TB, text, needle string) {
	t.Helper()
	if !strings.Contains(text, needle) {
		t.Fatalf("missing %q in:\n%s", needle, text)
	}
}

// wzNotContains fails t if text contains needle.
func wzNotContains(t testing.TB, text, needle string) {
	t.Helper()
	if strings.Contains(text, needle) {
		t.Fatalf("unexpected %q in:\n%s", needle, text)
	}
}

// wzDebug renders an action as Rust's derived Debug does, for the actions
// the goldens record; any other action falls back to Go's own notation,
// which keeps distinct actions distinct.
func wzDebug(action DashboardAction) string {
	switch action := action.(type) {
	case nil:
		return "<no action>"
	case DashboardActionNone:
		return "None"
	case DashboardActionLoadMountHistory:
		return "LoadMountHistory"
	case DashboardActionCreateBundle:
		return fmt.Sprintf("CreateBundle { sources: %s }", wzDebugStrings(action.Sources))
	case DashboardActionValidateProjectDirectory:
		return fmt.Sprintf("ValidateProjectDirectory { target_template_id: %s, directory: %s }",
			wzDebugString(action.TargetTemplateID), wzDebugString(action.Directory))
	case DashboardActionPreflightResumeRepositories:
		return fmt.Sprintf("PreflightResumeRepositories { launch: %s }", wzDebug(action.Launch))
	case DashboardActionPreflightCreateSession:
		return fmt.Sprintf("PreflightCreateSession { launch: %s }", wzDebug(action.Launch))
	case DashboardActionResumeSession:
		return fmt.Sprintf("ResumeSession { workspace_id: %s, session_id: %s, profile_id: %s, target_template_id: %s, additional_mounts: %s, resource_allocation: %s, discard_queue: %t }",
			wzDebugString(action.WorkspaceID), wzDebugString(action.SessionID), wzDebugString(action.ProfileID),
			wzDebugString(action.TargetTemplateID), wzDebugOption(action.AdditionalMounts, wzDebugMounts),
			wzDebugAllocation(action.ResourceAllocation), action.DiscardQueue)
	case DashboardActionCreateSession:
		return fmt.Sprintf("CreateSession { remember_container_size: %t, create_managed_worktree: %s, subagents: %s, oracle_choice: %s, review: %s, workspace_id: %s, profile_id: %s, provider: %s, bundle_id: %s, project_directory: %s, target_template_id: %s, additional_mounts: %s, resource_allocation: %s, carried: CarriedLaunchSettings { no_project_memory: %t, no_github_events: %t, no_github_credentials: %t, note: %s } }",
			action.RememberContainerSize, wzDebugOptionBool(action.CreateManagedWorktree),
			wzDebugOption(action.Subagents, wzDebugPolicy),
			wzDebugOption(action.OracleChoice, wzDebugChoice),
			wzDebugOption(action.Review, func(review core.SessionReview) string { return fmt.Sprintf("%+v", review) }),
			wzDebugString(action.WorkspaceID), wzDebugString(action.ProfileID),
			wzDebugOption(action.Provider, wzDebugProvider),
			wzDebugString(action.BundleID), wzDebugOption(action.ProjectDirectory, wzDebugString),
			wzDebugString(action.TargetTemplateID), wzDebugMounts(action.AdditionalMounts),
			wzDebugAllocation(action.ResourceAllocation), action.Carried.NoProjectMemory,
			action.Carried.NoGithubEvents, action.Carried.NoGithubCredentials,
			wzDebugOption(action.Carried.Note, wzDebugString))
	case DashboardActionMoveSession:
		var mounts []core.AdditionalMount
		if action.AdditionalMounts != nil {
			mounts = *action.AdditionalMounts
		}
		return fmt.Sprintf("MoveSession { subagents: %s, oracle_choice: %s, consent: %s, skip_keep_paths: %s, session_id: %s, profile_id: %s, target_template_id: %s, additional_mounts: %s, resource_allocation: %s, clear_resource_allocation: %t, preparation_request_id: %s, queue: %s }",
			wzDebugOption(action.Subagents, wzDebugPolicy),
			wzDebugOption(action.OracleChoice, wzDebugChoice),
			wzDebugConsent(action.Consent), wzDebugStrings(action.SkipKeepPaths),
			wzDebugString(action.SessionID), wzDebugString(*action.ProfileID),
			wzDebugString(*action.TargetTemplateID), wzDebugMounts(mounts),
			wzDebugAllocation(action.ResourceAllocation), action.ClearResourceAllocation,
			wzDebugOption(action.PreparationRequestID, func(id uint64) string { return strconv.FormatUint(id, 10) }),
			wzDebugOption(action.Queue, func(queue core.ResumeQueueDisposition) string { return wzDebugQueue(queue) }))
	default:
	}
	return fmt.Sprintf("%T%+v", action, action)
}

// wzDebugProvider is Rust's derived `{:?}` for a QuotaProvider: the
// variant name, and `Other("...")` for a named provider.
func wzDebugProvider(provider core.QuotaProvider) string {
	if other, ok := provider.(core.QuotaProviderOther); ok {
		return "Other(" + wzDebugString(other.Value) + ")"
	}
	return strings.TrimPrefix(fmt.Sprintf("%T", provider), "core.QuotaProvider")
}

// wzDebugString is Rust's `{:?}` for a str.
func wzDebugString(text string) string {
	return strconv.Quote(text)
}

func wzDebugStrings(texts []string) string {
	quoted := make([]string, len(texts))
	for i, text := range texts {
		quoted[i] = wzDebugString(text)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func wzDebugOption[T any](value *T, debug func(T) string) string {
	if value == nil {
		return "None"
	}
	return "Some(" + debug(*value) + ")"
}

func wzDebugOptionBool(value *bool) string {
	return wzDebugOption(value, func(value bool) string { return strconv.FormatBool(value) })
}

func wzDebugPolicy(policy core.SubagentPolicy) string {
	switch policy.Mode {
	case core.SubagentPolicyNone:
		return "None"
	case core.SubagentPolicyMjolnir:
		return fmt.Sprintf("Mjolnir { straightforward: %s, subtle: %s, orchestrators: %t }",
			wzDebugOption(policy.Straightforward, wzDebugChoice),
			wzDebugOption(policy.Subtle, wzDebugChoice),
			policy.Orchestrators)
	case core.SubagentPolicyNative:
		return "Native"
	}
	return "Native"
}

// wzDebugMountAccess is the variant name Rust's Debug prints (Ro, Cow, Rw).
func wzDebugMountAccess(access core.MountAccess) string {
	text := string(access)
	if text == "" {
		return text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}

func wzDebugChoice(choice core.SubagentChoice) string {
	return fmt.Sprintf("SubagentChoice { model: %s, effort: %s }",
		wzDebugString(choice.Model), wzDebugOption(choice.Effort, wzDebugString))
}

func wzDebugMounts(mounts []core.AdditionalMount) string {
	rendered := make([]string, len(mounts))
	for i, mount := range mounts {
		rendered[i] = fmt.Sprintf("AdditionalMount { source: %s, destination: %s, access: %s }",
			wzDebugString(mount.Source), wzDebugString(mount.Destination), wzDebugMountAccess(mount.Access))
	}
	return "[" + strings.Join(rendered, ", ") + "]"
}

func wzDebugAllocation(allocation core.SessionResourceAllocation) string {
	switch allocation := allocation.(type) {
	case nil:
		return "None"
	case core.SessionResourceAllocationContainer:
		return fmt.Sprintf("Some(Container { cpus: %d, memory_bytes: %d })", allocation.Cpus, allocation.MemoryBytes)
	case core.SessionResourceAllocationAwsEc2:
		return fmt.Sprintf("Some(%+v)", allocation)
	}
	return fmt.Sprintf("Some(%+v)", allocation)
}

func wzDebugConsent(consent core.SuspendConsent) string {
	return fmt.Sprintf("SuspendConsent { interrupt: %t, discard_untracked: %s, abort_operations: %s, without_checkpoint: %t, confirm_no_checkpoint: %t, history_only: %t }",
		consent.Interrupt,
		wzDebugConsentKind(consent.DiscardUntracked),
		wzDebugConsentKind(consent.AbortOperations),
		consent.WithoutCheckpoint, consent.ConfirmNoCheckpoint, consent.HistoryOnly)
}

func wzDebugConsentKind(yes core.DiscardConsent) string {
	if yes {
		return "Any"
	}
	return "None"
}

func wzDebugQueue(queue core.ResumeQueueDisposition) string {
	text := fmt.Sprint(queue)
	if text == "" {
		return text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}

// wzDebugRequest is Rust's derived Debug for a project discovery request.
func wzDebugRequest(request core.ProjectDiscoveryRequest) string {
	switch request := request.(type) {
	case core.ProjectDiscoveryRequestGithub:
		return fmt.Sprintf("Github { query: %s }", wzDebugString(request.Query))
	case core.ProjectDiscoveryRequestDirectory:
		return fmt.Sprintf("Directory { path: %s, filter: %s }", wzDebugString(request.Path), wzDebugString(request.Filter))
	}
	return fmt.Sprintf("%+v", request)
}

func wzPtr[T any](value T) *T {
	return &value
}

// wzNewDashboard is Rust's `DashboardState::new(config, state,
// BTreeMap::new())`.
func wzNewDashboard(configuration core.Config, state core.StateState) *DashboardState {
	dashboard := NewDashboardState(configuration, state, map[string]wiretypes.ProfileQuota{})
	stopClickClock(dashboard)
	return dashboard
}

// wzFocusIs fails t unless control holds the form's focus.
func wzFocusIs(t testing.TB, form *chat.Dialog[WizardControl], control WizardControl) {
	t.Helper()
	focused, ok := form.Focused()
	if !ok || focused != control {
		t.Fatalf("focus %v (any focus: %t), want %v", focused, ok, control)
	}
}

// wzRemoteHel is the single remote repository the creation preflight
// reports for the shared `hel` project.
func wzRemoteHel() []RemoteRepositoryPreview {
	return []RemoteRepositoryPreview{{
		RepositoryID:  "hel",
		FetchURL:      "https://github.com/example/hel.git",
		DefaultBranch: "main",
		PushURLs:      []string{"https://github.com/example/hel.git"},
	}}
}

// wzConfigWithoutBundle is a copy of configuration that no longer holds
// bundleID; the copy owns its bundle map, as Rust's clone does.
func wzConfigWithoutBundle(configuration *core.Config, bundleID string) core.Config {
	removed := *configuration
	removed.Bundles = maps.Clone(removed.Bundles)
	delete(removed.Bundles, bundleID)
	return removed
}

// Hard-won: 93d7fde8: New review could not finish because only disabled Create started preflight
func TestIsolatedCreationReviewChecksPrerequisitesBeforeEnablingCreate(t *testing.T) {
	dashboard := wzNewDashboard(config(), core.NewStateState())
	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	if check, _ := dashboard.TakePrerequisiteCheck(); !isPreflightCreateSession(check) {
		t.Fatalf("expected a creation preflight, got %s", wzDebug(check))
	}

	// Draw between inputs as the terminal does: Enter on a Create button that
	// was drawn disabled must not act until a frame shows it enabled.
	terminal := newWizardsTerminal(120, 30)
	terminal.draw(dashboard)
	wzContains(t, strings.Join(terminal.lines(), "\n"), "Checking prerequisites…")
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{})

	generation := dashboard.SessionPreflightGeneration()
	dashboard.BeginRemoteSessionPreflight(generation)
	dashboard.ApplyRemoteSessionPreflight(generation, wzRemoteHel(), nil, nil)
	terminal.draw(dashboard)
	action := readyKey(dashboard, key(tea.KeyEnter))
	if _, ok := action.(DashboardActionCreateSession); !ok {
		t.Fatalf("expected CreateSession, got %s", wzDebug(action))
	}
	if _, ok := dashboard.mode.(ModeDashboard); !ok {
		t.Fatalf("mode %T, want the dashboard", dashboard.mode)
	}
}

func isPreflightCreateSession(action DashboardAction) bool {
	_, ok := action.(DashboardActionPreflightCreateSession)
	return ok
}

func TestPendingCreationPreflightKeepsBackAndCancelLiveAndIgnoresLateResults(t *testing.T) {
	for _, control := range []WizardControl{WizardControlBack, WizardControlCancel} {
		dashboard := wzNewDashboard(config(), core.NewStateState())
		readyOpenNewWizard(dashboard)
		for range 3 {
			readyKey(dashboard, key(tea.KeyEnter))
		}
		if check, _ := dashboard.TakePrerequisiteCheck(); !isPreflightCreateSession(check) {
			t.Fatalf("expected a creation preflight, got %s", wzDebug(check))
		}
		generation := dashboard.SessionPreflightGeneration()
		dashboard.BeginRemoteSessionPreflight(generation)
		projectWizard(dashboard).form.Focus(control)
		readyKey(dashboard, key(tea.KeyEnter))
		dashboard.ApplyRemoteSessionPreflight(generation, nil, nil, wzPtr("late failure"))
		switch control {
		case WizardControlBack:
			wizard := projectWizard(dashboard)
			if wizard.step != WizardStepBundle {
				t.Fatalf("step %v, want Bundle", wizard.step)
			}
			if wizard.remotePreflightInFlight {
				t.Fatal("the late result must not restart the preflight")
			}
			if wizard.remotePreflightError != nil {
				t.Fatalf("late error recorded: %q", *wizard.remotePreflightError)
			}
		case WizardControlCancel:
			if _, ok := dashboard.mode.(ModeDashboard); !ok {
				t.Fatalf("mode %T, want the dashboard", dashboard.mode)
			}
		default:
			panic("unreachable")
		}
	}
}

func TestIsolatedCreationRunsOneCheckAtATimeAndRetriesAfterFailure(t *testing.T) {
	dashboard := wzNewDashboard(config(), core.NewStateState())
	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	originalCheck, ok := dashboard.TakePrerequisiteCheck()
	if !ok {
		t.Fatal("opening the review starts its prerequisite check")
	}
	if !isPreflightCreateSession(originalCheck) {
		t.Fatalf("expected a creation preflight, got %s", wzDebug(originalCheck))
	}
	if check, ok := dashboard.TakePrerequisiteCheck(); ok {
		t.Fatalf("a running check must not start a second resolver worker: %s", wzDebug(check))
	}
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{})

	generation := dashboard.SessionPreflightGeneration()
	dashboard.ApplyRemoteSessionPreflight(generation, nil, nil, wzPtr("remote unavailable"))
	if check, ok := dashboard.TakePrerequisiteCheck(); ok {
		t.Fatalf("a failed check waits for Retry: %s", wzDebug(check))
	}
	terminal := newWizardsTerminal(120, 30)
	terminal.draw(dashboard)
	wzContains(t, strings.Join(terminal.lines(), "\n"), "Retry")
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{})
	retried, ok := dashboard.TakePrerequisiteCheck()
	if !ok || !wzEqual(retried, originalCheck) {
		t.Fatalf("Retry starts the same check again: %s", wzDebug(retried))
	}
}

// The review and the launch screen show the daemon's refusal of the creation
// check as the daemon wrote it, without its HTTP status, and say
// "Prerequisite check failed:" once, only in front of a check that failed or
// was not answered.
func TestACreationCheckTheDaemonRefusedIsShownAsTheDaemonWroteIt(t *testing.T) {
	unconfirmed := client.DeliveryUnconfirmedCode
	encoded := func(err error) *server.Response { return server.ErrorResponse(t.Context(), err) }
	precondition := core.RefusalPreconditionf("Profile %s is disabled; enable it in Settings or choose another profile.", "codex")
	for _, test := range []struct {
		name    string
		answer  *server.Response
		refused string
	}{
		{name: "unusable request", answer: encoded(core.RefusalUnusable("no enabled profile is configured")), refused: "no enabled profile is configured"},
		{name: "refused", answer: encoded(precondition), refused: precondition.Error()},
		{name: "check failed", answer: server.NewApiFailure(http.StatusServiceUnavailable, "the controller could not check this project").IntoResponse()},
		{name: "delivery unconfirmed", answer: server.NewApiFailure(http.StatusConflict, "the daemon could not confirm delivery").WithCode(&unconfirmed).IntoResponse()},
	} {
		t.Run(test.name, func(t *testing.T) {
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { test.answer.Send(w) }))
			defer daemon.Close()
			api, err := client.NewHttpDaemonClient(daemon.URL, "refusal-test")
			if err != nil {
				t.Fatal(err)
			}
			_, answered := api.PreflightNewSession(t.Context(), &client.NewSessionPreflightRequest{})
			if answered == nil {
				t.Fatal("the daemon's failure reached the client as a success")
			}
			want := test.refused
			if want == "" {
				want = "Prerequisite check failed: " + answered.Error()
			}

			dashboard := wzNewDashboard(config(), core.NewStateState())
			readyOpenNewWizard(dashboard)
			for range 3 {
				readyKey(dashboard, key(tea.KeyEnter))
			}
			if check, ok := dashboard.TakePrerequisiteCheck(); !ok || !isPreflightCreateSession(check) {
				t.Fatalf("the review did not ask for its creation check: %s", wzDebug(check))
			}
			failure := PrerequisiteFailure(answered)
			dashboard.ApplyRemoteSessionPreflight(dashboard.SessionPreflightGeneration(), nil, nil, &failure)
			terminal := newWizardsTerminal(200, 30)
			terminal.draw(dashboard)
			review := wzModalText(terminal.lines(), "New session")
			wzContains(t, review, want)
			if strings.Count(review, "Prerequisite check failed") > 1 || (test.refused != "" && strings.Contains(review, "Prerequisite check failed")) {
				t.Errorf("daemon answer %q: review says\n%s", answered.Error(), review)
			}
			if launch, _ := newWizard(dashboard).LaunchError(); launch != want {
				t.Errorf("daemon answer %q: launch screen %q, want %q", answered.Error(), launch, want)
			}
		})
	}
}

func TestSwitchingWorkspacesPreservesRemotePreflightInItsOriginalWorkspace(t *testing.T) {
	workspaceA := core.DefaultWorkspaceID
	workspaceB := "workspace-b"
	dashboard := wzNewDashboard(config(), core.NewStateState())

	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	check, _ := dashboard.TakePrerequisiteCheck()
	preflightA, ok := check.(DashboardActionPreflightCreateSession)
	if !ok {
		t.Fatal("network creation should start a remote preflight")
	}
	if launch, ok := preflightA.Launch.(DashboardActionCreateSession); !ok || launch.WorkspaceID != workspaceA {
		t.Fatalf("launch %s, want a creation in %s", wzDebug(preflightA.Launch), workspaceA)
	}

	generationA := dashboard.SessionPreflightGeneration()
	dashboard.BeginRemoteSessionPreflight(generationA)
	dashboard.SetActiveWorkspace(&workspaceB)
	if !dashboard.ModalOpen() {
		t.Fatal("switching tabs preserves the wizard")
	}
	if generation := dashboard.SessionPreflightGeneration(); generation != generationA {
		t.Fatalf("generation %d, want %d", generation, generationA)
	}

	dashboard.ApplyRemoteSessionPreflight(generationA, wzRemoteHel(), nil, nil)
	completed := readyKey(dashboard, key(tea.KeyEnter))
	if create, ok := completed.(DashboardActionCreateSession); !ok || create.WorkspaceID != workspaceA {
		t.Fatalf("completed %s, want a creation in %s", wzDebug(completed), workspaceA)
	}
	if active, ok := dashboard.ActiveWorkspaceID(); !ok || active != workspaceB {
		t.Fatalf("active workspace %q (%t), want %q", active, ok, workspaceB)
	}

	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	check, _ = dashboard.TakePrerequisiteCheck()
	preflightB, ok := check.(DashboardActionPreflightCreateSession)
	if !ok {
		t.Fatal("workspace B should start its own remote preflight")
	}
	if launch, ok := preflightB.Launch.(DashboardActionCreateSession); !ok || launch.WorkspaceID != workspaceB {
		t.Fatalf("launch %s, want a creation in %s", wzDebug(preflightB.Launch), workspaceB)
	}
}

func dashboardAtProjectPicker(t testing.TB) *DashboardState {
	t.Helper()
	configuration := config()
	clear(configuration.Bundles)
	dashboard := wzNewDashboard(configuration, core.NewStateState())
	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	if step := projectWizard(dashboard).step; step != WizardStepNewBundle {
		t.Fatalf("step %v, want NewBundle", step)
	}
	return dashboard
}

// awaitedProject is the project request the new-session wizard waits for, on
// screen or under a dialog.
func awaitedProject(dashboard *DashboardState) (id uint64) {
	dashboard.underOverlays(func() { id = newWizard(dashboard).projectRequest.id })
	return id
}

func projectWizard(dashboard *DashboardState) *NewWizard {
	mode, ok := dashboard.mode.(ModeNew)
	if !ok {
		panic("expected the new-session wizard")
	}
	return mode.NewWizard
}

func focusProjectControl(dashboard *DashboardState, control WizardControl) {
	projectWizard(dashboard).form.Focus(control)
}

func activateProjectControl(dashboard *DashboardState, control WizardControl) DashboardAction {
	focusProjectControl(dashboard, control)
	return readyKey(dashboard, key(tea.KeyEnter))
}

func typeSource(dashboard *DashboardState, source string) {
	for _, character := range source {
		readyKey(dashboard, key(character))
	}
}

func takeProjectRequest(t testing.TB, dashboard *DashboardState) (string, core.ProjectDiscoveryRequest) {
	t.Helper()
	discover, ok := dashboard.TakeProjectDiscovery().(DashboardActionDiscoverProjects)
	if !ok {
		t.Fatal("expected a pending project discovery request")
	}
	if next := dashboard.TakeProjectDiscovery(); next != nil {
		t.Fatalf("a second project discovery request is pending: %s", wzDebug(next))
	}
	captureDetail("project request", wzDebugRequest(discover.Request))
	return discover.Context, discover.Request
}

func discoveredRepository(source string) core.ProjectEntry {
	return core.ProjectEntry{
		Name:        source[strings.LastIndex(source, "/")+1:],
		Source:      source,
		Description: source,
		Kind:        core.ProjectEntryKindRepository,
	}
}

func discoveredProjects(entries []core.ProjectEntry) core.ProjectDiscovery {
	return core.ProjectDiscovery{Entries: entries}
}

func drawProjectPicker(dashboard *DashboardState, terminal *wizardsTerminal) []string {
	dashboard.resetComponentGeometry()
	terminal.draw(dashboard)
	lines := terminal.lines()
	captureRender(terminal.width, terminal.height, lines)
	return lines
}

func clickProjectText(t testing.TB, dashboard *DashboardState, terminal *wizardsTerminal, label string) DashboardAction {
	t.Helper()
	lines := drawProjectPicker(dashboard, terminal)
	row, column := -1, 0
	for index, line := range lines {
		if offset := strings.Index(line, label); offset >= 0 {
			row, column = index, utf8.RuneCountInString(line[:offset])
			break
		}
	}
	if row < 0 {
		t.Fatalf("missing clickable %q:\n%s", label, strings.Join(lines, "\n"))
	}
	var action DashboardAction = DashboardActionNone{}
	for _, kind := range []tea.MouseMsg{
		tea.MouseClickMsg{Button: tea.MouseLeft},
		tea.MouseReleaseMsg{Button: tea.MouseLeft},
	} {
		next := dashboard.HandleMouse(mouseAt(kind, uv.Pos(column, row)))
		captureAction(next)
		if !wzEqual(next, DashboardActionNone{}) {
			wzAction(t, action, DashboardActionNone{}, "one click submits only once")
			action = next
		}
		drawProjectPicker(dashboard, terminal)
	}
	return action
}

func projectPickerSkipsEmptySavedProjectsAndOffersGithubFromRecent(t *testing.T) {
	dashboard := dashboardAtProjectPicker(t)
	wizard := projectWizard(dashboard)
	if wizard.projectPicker.tab != ProjectTabRecent {
		t.Fatalf("tab %v, want Recent", wizard.projectPicker.tab)
	}
	wzFocusIs(t, &wizard.form, WizardControlProjectGithub)
	if wizard.projectPicker.multiple {
		t.Fatal("the picker starts with one repository")
	}
	discovery := dashboard.TakeProjectDiscovery()
	if discovery != nil {
		captureAction(discovery)
	}
	wzAction(t, discovery, DashboardActionLoadMountHistory{})
	terminal := newWizardsTerminal(80, 24)
	text := strings.Join(drawProjectPicker(dashboard, terminal), "\n")
	wzContains(t, text, "Choose a project")
	wzContains(t, text, "No recent projects yet")
	wzNotContains(t, text, "No bundles yet")
	wzNotContains(t, text, "Add repository")
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{})
	if _, request := takeProjectRequest(t, dashboard); !wzEqual(request, core.ProjectDiscoveryRequest(core.ProjectDiscoveryRequestGithub{Query: ""})) {
		t.Fatalf("request %s, want an empty GitHub search", wzDebugRequest(request))
	}
	wzAction(t, activateProjectControl(dashboard, WizardControlBack), DashboardActionNone{})
	if step := projectWizard(dashboard).step; step != WizardStepTarget {
		t.Fatalf("step %v, want Target", step)
	}
}

// twoProjectConfig is a saved-projects fixture: `hel` from the shared config,
// plus a second project with two repositories, one of them a path too long
// for a row.
func twoProjectConfig() core.Config {
	configuration := config()
	longPath := "/tmp/claude-1000/-home-jonathan-Projects-hel/b295cc91-b89b-4bf0-9d1a-0123456789ab/bifrost"
	configuration.Bundles["bifrost2"] = core.ProjectBundle{
		PrimaryRepo: "bifrost-dev",
		Repositories: []core.ProjectRepository{
			{
				ID:          "bifrost-dev",
				Github:      wzPtr("BrokkAi/bifrost-dev"),
				Destination: "bifrost-dev",
			},
			{
				ID:          "bifrost",
				Local:       wzPtr(longPath),
				Destination: "bifrost",
			},
		},
	}
	return configuration
}

func dashboardAtSavedProjects(t testing.TB, state core.StateState) *DashboardState {
	t.Helper()
	dashboard := wzNewDashboard(twoProjectConfig(), state)
	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	if step := projectWizard(dashboard).step; step != WizardStepBundle {
		t.Fatalf("step %v, want Bundle", step)
	}
	return dashboard
}

func selectSavedProject(dashboard *DashboardState, bundleID string) {
	if _, ok := dashboard.config.Get().Bundles[bundleID]; !ok {
		panic(fmt.Sprintf("no saved project %q", bundleID))
	}
	wizard := projectWizard(dashboard)
	wizard.bundle = bundleID
	wizard.form.Focus(WizardControlBundleList)
}

// wzMissingProjectBundle is a saved project whose only repository is a local
// directory that does not exist.
func wzMissingProjectBundle(missing string) core.ProjectBundle {
	return core.ProjectBundle{
		PrimaryRepo: "missingpath",
		Repositories: []core.ProjectRepository{{
			ID:          "missingpath",
			Local:       wzPtr(missing),
			Destination: "missingpath",
		}},
	}
}

// A configured project whose local directory is gone stays listed, marked
// unavailable with the reason. Finding T-6.
// Hard-won: d07fc1f0: missing saved project directories appeared usable and leaked raw git errors
func TestASavedProjectWithAMissingDirectoryIsMarkedUnavailable(t *testing.T) {
	missing := "/definitely/not/here/missingpath"
	configuration := config()
	configuration.Bundles["missingpath"] = wzMissingProjectBundle(missing)
	dashboard := wzNewDashboard(configuration, core.NewStateState())
	// The dashboard loop asks for checks after every event; collect them
	// while moving to the project step.
	var checks []DashboardAction
	collect := func(dashboard *DashboardState) {
		for {
			action, ok := dashboard.TakePrerequisiteCheck()
			if !ok {
				return
			}
			checks = append(checks, action)
		}
	}
	openNewSessionWizard(dashboard)
	collect(dashboard)
	for range 2 {
		dashboard.HandleKey(key(tea.KeyEnter))
		collect(dashboard)
	}
	if step := projectWizard(dashboard).step; step != WizardStepBundle {
		t.Fatalf("step %v, want Bundle", step)
	}
	if want := []DashboardAction{DashboardActionCheckProjectDirectories{Paths: []string{missing}}}; !wzEqual(checks, want) {
		t.Fatalf("the directory is checked once, off the draw loop: %v", checks)
	}
	terminal := newWizardsTerminal(120, 30)
	before := strings.Join(drawProjectPicker(dashboard, terminal), "\n")
	wzContains(t, before, "missingpath")
	wzNotContains(t, before, "unavailable")

	// The answer marks the row.
	dashboard.ApplyProjectDirectoryCheck(missing, wzPtr(false))
	selectSavedProject(dashboard, "missingpath")
	lines := drawProjectPicker(dashboard, terminal)
	text := strings.Join(lines, "\n")
	if !slices.ContainsFunc(lines, func(line string) bool {
		return strings.Contains(line, "missingpath") && strings.Contains(line, "(unavailable")
	}) {
		t.Fatalf("no unavailable row:\n%s", text)
	}
	// Read the dialog column: surrounding pane borders can sit between
	// wrapped words in the full dashboard capture.
	var column []string
	for _, line := range lines {
		if parts := strings.Split(line, "│"); len(parts) > 2 {
			column = append(column, parts[2])
		}
	}
	joined := strings.Join(strings.Fields(strings.Join(column, " ")), " ")
	if !strings.Contains(joined, "Unavailable: the directory") || !strings.Contains(joined, "does not exist.") {
		t.Fatalf("no reason in the details:\n%s", text)
	}

	// An unavailable local path does not disable removing the saved project.
	wzAction(t, clickProjectText(t, dashboard, terminal, "Remove"), DashboardActionRemoveBundle{BundleID: "missingpath", RequestID: awaitedProject(dashboard)})
	dashboard.FailBundleRemoval(awaitedProject(dashboard), "simulated persistence error")
	failure := strings.Join(drawProjectPicker(dashboard, terminal), "\n")
	if !strings.Contains(failure, "Could not remove project: simulated persistence error") {
		t.Fatalf("the async failure must be shown inside the picker:\n%s", failure)
	}

	wzAction(t, clickProjectText(t, dashboard, terminal, "Remove"), DashboardActionRemoveBundle{BundleID: "missingpath", RequestID: awaitedProject(dashboard)})
	retry := strings.Join(drawProjectPicker(dashboard, terminal), "\n")
	wzContains(t, retry, "Removing project…")
	wzNotContains(t, retry, "simulated persistence error")

	dashboard.ApplyRemovedBundle(awaitedProject(dashboard), wzConfigWithoutBundle(dashboard.config.Get(), "missingpath"), "missingpath")
	success := strings.Join(drawProjectPicker(dashboard, terminal), "\n")
	wzNotContains(t, success, "missingpath ·")
	wzNotContains(t, success, "/definitely/not/here/missingpath")
	wzNotContains(t, success, "simulated persistence error")
}

// Hard-won: 848b4781f: unavailable-project removal refusal appeared only in the dashboard notice behind the modal.
func TestRefusalToRemoveUnavailableProjectIsVisibleInsidePicker(t *testing.T) {
	missing := "/definitely/not/here/missingpath"
	configuration := twoProjectConfig()
	configuration.Bundles["missingpath"] = wzMissingProjectBundle(missing)
	session := stoppedSession()
	session.BundleID = "missingpath"
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(session.ID, session.ID)
	state.Sessions.Insert(session.ID, session)
	dashboard := wzNewDashboard(configuration, state)
	dashboard.quotaProviders.settle()
	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	dashboard.ApplyProjectDirectoryCheck(missing, wzPtr(false))
	selectSavedProject(dashboard, "missingpath")

	terminal := newWizardsTerminal(120, 16)
	wzAction(t, clickProjectText(t, dashboard, terminal, "Remove"), DashboardActionNone{})
	text := strings.Join(drawProjectPicker(dashboard, terminal), "\n")
	if !strings.Contains(text, "is used by a session") {
		t.Fatalf("the modal must show the refusal at short height:\n%s", text)
	}
	wzContains(t, text, "(unavailable)")

	focusProjectControl(dashboard, WizardControlBundleList)
	wzAction(t, readyKey(dashboard, key(tea.KeyDown)), DashboardActionNone{})
	if selected := projectWizard(dashboard).bundle; selected == "missingpath" {
		t.Fatal("Down must leave the refused project")
	}
	changedSelection := strings.Join(drawProjectPicker(dashboard, terminal), "\n")
	wzNotContains(t, changedSelection, "is used by a session")
}

func savedProjectsShowEverySourceOfTheSelectionAndStackAddAndRemove(t *testing.T) {
	dashboard := dashboardAtSavedProjects(t, core.NewStateState())
	selectSavedProject(dashboard, "bifrost2")
	terminal := newWizardsTerminal(120, 30)
	lines := drawProjectPicker(dashboard, terminal)
	text := strings.Join(lines, "\n")
	wzContains(t, text, "choose a project")
	// Rows name the first source and count the rest.
	if !slices.ContainsFunc(lines, func(line string) bool {
		return strings.Contains(line, "bifrost2") && strings.Contains(line, "BrokkAi/bifrost-dev  +1 more")
	}) {
		t.Fatalf("no summarized row:\n%s", text)
	}
	// The details under the list spell out every source of the selection,
	// wrapped rather than cut, and name the primary repository.
	wzContains(t, text, "bifrost2 · 2 repositories")
	wzContains(t, text, "BrokkAi/bifrost-dev  (primary)")
	var joined strings.Builder
	for _, line := range lines {
		joined.WriteString(strings.TrimFunc(line, func(r rune) bool { return r == '│' || unicode.IsSpace(r) }))
	}
	wzContains(t, joined.String(), "0123456789ab/bifrost")
	// Add and Remove stack at the upper right, apart from the navigation row.
	rowOf := func(label string) int {
		row := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, label) })
		if row < 0 {
			t.Fatalf("missing %q:\n%s", label, text)
		}
		return row
	}
	add, remove, cancel := rowOf("Add…"), rowOf("Remove"), rowOf("Cancel")
	if remove != add+1 {
		t.Fatalf("Remove on row %d, Add on row %d:\n%s", remove, add, text)
	}
	if !(add < rowOf("bifrost2 ·") && cancel > remove) {
		t.Fatalf("Add/Remove are not above the details and the navigation row:\n%s", text)
	}
	wzNotContains(t, lines[cancel], "Add")
	wzAction(t, clickProjectText(t, dashboard, terminal, "Add…"), DashboardActionNone{})
	if step := projectWizard(dashboard).step; step != WizardStepNewBundle {
		t.Fatalf("step %v, want NewBundle", step)
	}
	activateProjectControl(dashboard, WizardControlBack)
	if step := projectWizard(dashboard).step; step != WizardStepBundle {
		t.Fatalf("step %v, want Bundle", step)
	}
	drawProjectPicker(dashboard, terminal)
}

func TestRemovingASavedProjectRefusesOneASessionUsesAndKeepsAValidSelection(t *testing.T) {
	state := core.NewStateState()
	session := stoppedSession()
	state.EnvironmentOwners.Insert(session.ID, session.ID)
	state.Sessions.Insert(session.ID, session)
	dashboard := dashboardAtSavedProjects(t, state)

	// A suspended session still resumes from `hel`, so Delete explains why
	// it stays instead of removing it.
	selectSavedProject(dashboard, "hel")
	wzAction(t, readyKey(dashboard, key(tea.KeyDelete)), DashboardActionNone{})
	notice, ok := dashboard.Notice()
	if !ok {
		t.Fatal("Delete explains the refusal")
	}
	wzContains(t, notice, "\"hel\" is used by a session")
	wzContains(t, notice, "ACP pretty name")
	if projectWizard(dashboard).removingProject() {
		t.Fatal("a refused removal is not in flight")
	}

	selectSavedProject(dashboard, "bifrost2")
	wzAction(t, activateProjectControl(dashboard, WizardControlRemoveBundle), DashboardActionRemoveBundle{BundleID: "bifrost2", RequestID: awaitedProject(dashboard)})
	if !projectWizard(dashboard).removingProject() {
		t.Fatal("the removal is in flight")
	}
	// The list is frozen until the config write is confirmed.
	for _, code := range []rune{tea.KeyDelete, tea.KeyEnter, tea.KeyUp} {
		wzAction(t, readyKey(dashboard, key(code)), DashboardActionNone{})
	}

	dashboard.ApplyRemovedBundle(awaitedProject(dashboard), wzConfigWithoutBundle(dashboard.config.Get(), "bifrost2"), "bifrost2")
	wizard := projectWizard(dashboard)
	if wizard.removingProject() {
		t.Fatal("the confirmed removal is no longer in flight")
	}
	if wizard.step != WizardStepBundle {
		t.Fatalf("step %v, want Bundle", wizard.step)
	}
	if selected := wizard.bundle; selected != "hel" {
		t.Fatalf("selection %q, want hel", selected)
	}
	if notice, ok := dashboard.Notice(); !ok || notice != "Removed project bifrost2." {
		t.Fatalf("notice %q (%t)", notice, ok)
	}
}

func projectPickerURLEnterCreatesOneRepositoryAndAdvancesToReview(t *testing.T) {
	dashboard := dashboardAtProjectPicker(t)
	activateProjectControl(dashboard, WizardControlProjectUrl)
	typeSource(dashboard, "owner/only")
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionCreateBundle{Sources: []string{"owner/only"}, RequestID: awaitedProject(dashboard)})
	if !projectWizard(dashboard).creatingProject() {
		t.Fatal("the creation is in flight")
	}
	for _, code := range []rune{tea.KeyEnter, tea.KeyEscape, tea.KeyBackspace} {
		wzAction(t, readyKey(dashboard, key(code)), DashboardActionNone{})
	}
	if source := projectWizard(dashboard).newBundleSource.String(); source != "owner/only" {
		t.Fatalf("source %q, want owner/only", source)
	}
	created := config()
	id := slices.Sorted(maps.Keys(created.Bundles))[0]
	requestID := awaitedProject(dashboard)
	notice := core.GitURLCredentialsRemoved().English()
	dashboard.ApplyCreatedBundle(requestID, created, id, &notice)
	if shown, ok := dashboard.Notice(); !ok || shown != notice {
		t.Fatalf("notice %q (%t), want the creation's notice", shown, ok)
	}
	// A repeated (stale) answer leaves the notice alone.
	stale := "stale"
	dashboard.ApplyCreatedBundle(requestID, created, id, &stale)
	if shown, _ := dashboard.Notice(); shown != notice {
		t.Fatalf("notice %q after a stale answer, want %q", shown, notice)
	}
	capturedDrawn(dashboard, 100, 30)
	wizard := projectWizard(dashboard)
	if wizard.step != WizardStepReview {
		t.Fatalf("step %v, want Review", wizard.step)
	}
	if wizard.creatingProject() {
		t.Fatal("the creation finished")
	}
	if selected := wizard.bundle; selected != id {
		t.Fatalf("selection %q, want %q", selected, id)
	}
}

func TestProjectPickerCreationFailurePreservesSourceForRetry(t *testing.T) {
	dashboard := dashboardAtProjectPicker(t)
	activateProjectControl(dashboard, WizardControlProjectUrl)
	typeSource(dashboard, "owner/only")
	expected := func() DashboardAction {
		return DashboardActionCreateBundle{Sources: []string{"owner/only"}, RequestID: awaitedProject(dashboard)}
	}
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), expected())
	dashboard.FailBundleCreation(awaitedProject(dashboard), "repository not found")
	wizard := projectWizard(dashboard)
	if wizard.step != WizardStepNewBundle {
		t.Fatalf("step %v, want NewBundle", wizard.step)
	}
	if wizard.projectPicker.tab != ProjectTabUrl {
		t.Fatalf("tab %v, want Url", wizard.projectPicker.tab)
	}
	if wizard.creatingProject() {
		t.Fatal("the failed creation is not in flight")
	}
	if source := wizard.newBundleSource.String(); source != "owner/only" {
		t.Fatalf("source %q, want owner/only", source)
	}
	notice, ok := dashboard.Notice()
	if !ok {
		t.Fatal("the failure is noticed")
	}
	wzContains(t, notice, "repository not found")
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), expected())
}

func TestProjectPickerCreationRetryResubmitsSelectedRepositoryWithoutRediscovery(t *testing.T) {
	dashboard := dashboardAtProjectPicker(t)
	activateProjectControl(dashboard, WizardControlProjectGithub)
	context, _ := takeProjectRequest(t, dashboard)
	dashboard.ApplyProjectDiscovery(context, discoveredProjects([]core.ProjectEntry{discoveredRepository("owner/app")}), nil)
	expected := func() DashboardAction {
		return DashboardActionCreateBundle{Sources: []string{"owner/app"}, RequestID: awaitedProject(dashboard)}
	}
	wzAction(t, activateProjectControl(dashboard, WizardControlProjectResults), expected())
	dashboard.FailBundleCreation(awaitedProject(dashboard), "Could not save the selected project")
	wizard := projectWizard(dashboard)
	if wizard.projectPicker.error != nil {
		t.Fatalf("picker error %q", *wizard.projectPicker.error)
	}
	if wizard.creatingProject() {
		t.Fatal("the failed creation is not in flight")
	}
	terminal := newWizardsTerminal(80, 24)
	text := strings.Join(drawProjectPicker(dashboard, terminal), "\n")
	wzContains(t, text, "Could not save the selected project")
	wzAction(t, clickProjectText(t, dashboard, terminal, "Retry"), expected())
	if !projectWizard(dashboard).creatingProject() {
		t.Fatal("Retry submits the creation again")
	}
	if next := dashboard.TakeProjectDiscovery(); next != nil {
		t.Fatalf("Retry must not rediscover: %s", wzDebug(next))
	}
}

func TestProjectPickerTurningMultipleOffKeepsChosenMemberAndRejectsPendingResults(t *testing.T) {
	dashboard := dashboardAtProjectPicker(t)
	activateProjectControl(dashboard, WizardControlProjectUrl)
	focusProjectControl(dashboard, WizardControlProjectMultiple)
	readyKey(dashboard, key(' '))
	focusProjectControl(dashboard, WizardControlNewBundleSource)
	for _, source := range []string{"owner/keep", "owner/other"} {
		typeSource(dashboard, source)
		readyKey(dashboard, key(tea.KeyEnter))
	}
	focusProjectControl(dashboard, WizardControlNewBundleRepositories)
	readyKey(dashboard, key(tea.KeyUp))
	activateProjectControl(dashboard, WizardControlProjectGithub)
	context, _ := takeProjectRequest(t, dashboard)
	focusProjectControl(dashboard, WizardControlProjectMultiple)
	readyKey(dashboard, key(' '))
	wizard := projectWizard(dashboard)
	if wizard.projectPicker.multiple {
		t.Fatal("multiple is off")
	}
	if wizard.projectPicker.tab != ProjectTabUrl {
		t.Fatalf("tab %v, want Url", wizard.projectPicker.tab)
	}
	if source := wizard.newBundleSource.String(); source != "owner/keep" {
		t.Fatalf("source %q, want owner/keep", source)
	}
	if len(wizard.newBundleRepositories) != 0 {
		t.Fatalf("repositories %v, want none", wizard.newBundleRepositories)
	}
	dashboard.ApplyProjectDiscovery(context, core.ProjectDiscovery{}, errors.New("obsolete GitHub failure"))
	if picker := projectWizard(dashboard).projectPicker; picker.error != nil {
		t.Fatalf("obsolete failure recorded: %q", *picker.error)
	}
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionCreateBundle{Sources: []string{"owner/keep"}, RequestID: awaitedProject(dashboard)})
}

func projectPickerMultipleSourcesWaitForSubmitAndRemoveSelected(t *testing.T) {
	dashboard := dashboardAtProjectPicker(t)
	activateProjectControl(dashboard, WizardControlProjectUrl)
	focusProjectControl(dashboard, WizardControlProjectMultiple)
	readyKey(dashboard, key(' '))
	if !projectWizard(dashboard).projectPicker.multiple {
		t.Fatal("multiple is on")
	}
	focusProjectControl(dashboard, WizardControlNewBundleSource)
	for _, source := range []string{"owner/main", "owner/remove", "owner/shared"} {
		typeSource(dashboard, source)
		wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{})
	}
	wzRepositories(t, dashboard, "owner/main", "owner/remove", "owner/shared")
	capturedDrawn(dashboard, 100, 30)
	if !projectWizard(dashboard).newBundleSource.IsEmpty() {
		t.Fatal("adding a source clears the field")
	}
	focusProjectControl(dashboard, WizardControlNewBundleRepositories)
	readyKey(dashboard, key(tea.KeyUp))
	readyKey(dashboard, key(tea.KeyDelete))
	wzRepositories(t, dashboard, "owner/main", "owner/shared")
	capturedDrawn(dashboard, 100, 30)
	wzAction(t, activateProjectControl(dashboard, WizardControlNext), DashboardActionCreateBundle{Sources: []string{"owner/main", "owner/shared"}, RequestID: awaitedProject(dashboard)})
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{})
	captureDetail("selection", "keyboard-selected owner/app is submitted")
}

// wzRepositories fails t unless the new project holds exactly sources.
func wzRepositories(t testing.TB, dashboard *DashboardState, sources ...string) {
	t.Helper()
	if repositories := projectWizard(dashboard).newBundleRepositories; !slices.Equal(repositories, sources) {
		t.Fatalf("repositories %q, want %q", repositories, sources)
	}
}

func TestProjectPickerRecentDeduplicatesLaunchDirectoryAndUsesOnlyLocalHistory(t *testing.T) {
	configuration := config()
	clear(configuration.Bundles)
	state := core.NewStateState()
	state.RememberProjectDirectory("local", "/work/older")
	state.RememberProjectDirectory("local", "/work/current")
	state.RememberProjectDirectory("builder", "/remote/other")
	dashboard := wzNewDashboard(configuration, state)
	dashboard.SetLaunchProjectDirectory(wzPtr("/work/current"))
	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	wizard := projectWizard(dashboard)
	var sources []string
	for _, entry := range wizard.projectPicker.entries {
		sources = append(sources, entry.Source)
	}
	if want := []string{"/work/current", "/work/older"}; !slices.Equal(sources, want) {
		t.Fatalf("recent %q, want %q", sources, want)
	}
	wzFocusIs(t, &wizard.form, WizardControlProjectResults)
	terminal := newWizardsTerminal(80, 24)
	text := strings.Join(drawProjectPicker(dashboard, terminal), "\n")
	wzContains(t, text, "Current project")
	wzContains(t, text, "/work/older")
	wzNotContains(t, text, "/remote/other")
	readyKey(dashboard, key(tea.KeyDown))
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionCreateBundle{Sources: []string{"/work/older"}, RequestID: awaitedProject(dashboard)})
}

func projectPickerGithubSearchChoosesTheKeyboardSelectedResult(t *testing.T) {
	dashboard := dashboardAtProjectPicker(t)
	activateProjectControl(dashboard, WizardControlProjectGithub)
	initial, request := takeProjectRequest(t, dashboard)
	wzGithubRequest(t, request, "")
	typeSource(dashboard, "owner/app")
	readyKey(dashboard, key(tea.KeyEnter))
	search, request := takeProjectRequest(t, dashboard)
	wzGithubRequest(t, request, "owner/app")
	dashboard.ApplyProjectDiscovery(initial, discoveredProjects([]core.ProjectEntry{discoveredRepository("owner/stale")}), nil)
	if picker := projectWizard(dashboard).projectPicker; len(picker.entries) != 0 || !picker.loading {
		t.Fatalf("a stale answer must not replace the search: %+v", picker.entries)
	}
	dashboard.ApplyProjectDiscovery(search, discoveredProjects([]core.ProjectEntry{
		discoveredRepository("owner/apple"),
		discoveredRepository("owner/app"),
	}), nil)
	terminal := newWizardsTerminal(80, 24)
	text := strings.Join(drawProjectPicker(dashboard, terminal), "\n")
	wzContains(t, text, "owner/apple")
	wzContains(t, text, "owner/app")
	wzNotContains(t, text, "owner/stale")
	focusProjectControl(dashboard, WizardControlProjectResults)
	readyKey(dashboard, key(tea.KeyDown))
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionCreateBundle{Sources: []string{"owner/app"}, RequestID: awaitedProject(dashboard)})
}

// wzGithubRequest fails t unless request is a GitHub search for query.
func wzGithubRequest(t testing.TB, request core.ProjectDiscoveryRequest, query string) {
	t.Helper()
	if !wzEqual(request, core.ProjectDiscoveryRequest(core.ProjectDiscoveryRequestGithub{Query: query})) {
		t.Fatalf("request %s, want a GitHub search for %q", wzDebugRequest(request), query)
	}
}

// Hard-won: 42149aaf0: Next could submit stale GitHub search results.
func TestProjectPickerGithubNextSearchesChangedQueryBeforeSelection(t *testing.T) {
	dashboard := dashboardAtProjectPicker(t)
	activateProjectControl(dashboard, WizardControlProjectGithub)
	initial, _ := takeProjectRequest(t, dashboard)
	dashboard.ApplyProjectDiscovery(initial, discoveredProjects([]core.ProjectEntry{discoveredRepository("www-site")}), nil)

	typeSource(dashboard, "BrokkAi/attest")
	if entries := projectWizard(dashboard).projectPicker.entries; len(entries) != 0 {
		t.Fatalf("editing the query clears the results: %+v", entries)
	}
	dashboard.ApplyProjectDiscovery(initial, discoveredProjects([]core.ProjectEntry{discoveredRepository("www-site")}), nil)
	if entries := projectWizard(dashboard).projectPicker.entries; len(entries) != 0 {
		t.Fatalf("a stale answer must not return: %+v", entries)
	}
	terminal := newWizardsTerminal(100, 30)
	wzAction(t, clickProjectText(t, dashboard, terminal, "Use project"), DashboardActionNone{})
	fresh, request := takeProjectRequest(t, dashboard)
	wzGithubRequest(t, request, "BrokkAi/attest")
	dashboard.ApplyProjectDiscovery(fresh, discoveredProjects([]core.ProjectEntry{discoveredRepository("BrokkAi/attest")}), nil)
	if projectWizard(dashboard).creatingProject() {
		t.Fatal("results alone must not create the project")
	}
	capturedDrawn(dashboard, 100, 30)
	wzAction(t, activateProjectControl(dashboard, WizardControlNext), DashboardActionCreateBundle{Sources: []string{"BrokkAi/attest"}, RequestID: awaitedProject(dashboard)})
}

func TestProjectPickerGithubResultDoesNotOverwriteQueryOrStealEditFocus(t *testing.T) {
	dashboard := dashboardAtProjectPicker(t)
	activateProjectControl(dashboard, WizardControlProjectGithub)
	context, _ := takeProjectRequest(t, dashboard)
	typeSource(dashboard, "still typing")
	dashboard.ApplyProjectDiscovery(context, discoveredProjects([]core.ProjectEntry{discoveredRepository("owner/app")}), nil)
	wizard := projectWizard(dashboard)
	if query := wizard.projectPicker.query.String(); query != "still typing" {
		t.Fatalf("query %q, want %q", query, "still typing")
	}
	wzFocusIs(t, &wizard.form, WizardControlProjectQuery)
	typeSource(dashboard, " now")
	if query := projectWizard(dashboard).projectPicker.query.String(); query != "still typing now" {
		t.Fatalf("query %q, want %q", query, "still typing now")
	}
}

func projectPickerMultipleDiscoverySelectionTogglesMembersAndCanChangePrimary(t *testing.T) {
	dashboard := dashboardAtProjectPicker(t)
	focusProjectControl(dashboard, WizardControlProjectMultiple)
	readyKey(dashboard, key(' '))
	activateProjectControl(dashboard, WizardControlProjectGithub)
	context, _ := takeProjectRequest(t, dashboard)
	dashboard.ApplyProjectDiscovery(context, discoveredProjects([]core.ProjectEntry{
		discoveredRepository("owner/app"),
		discoveredRepository("owner/shared"),
	}), nil)
	wzAction(t, activateProjectControl(dashboard, WizardControlProjectResults), DashboardActionNone{})
	readyKey(dashboard, key(tea.KeyDown))
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{})
	wzRepositories(t, dashboard, "owner/app", "owner/shared")
	// Choosing an already-selected result removes it, without launching.
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{})
	wzRepositories(t, dashboard, "owner/app")
	capturedDrawn(dashboard, 100, 30)
	readyKey(dashboard, key(tea.KeyEnter))
	activateProjectControl(dashboard, WizardControlProjectMakePrimary)
	capturedDrawn(dashboard, 100, 30)
	wzAction(t, activateProjectControl(dashboard, WizardControlNext), DashboardActionCreateBundle{Sources: []string{"owner/shared", "owner/app"}, RequestID: awaitedProject(dashboard)})
}

func TestProjectPickerRejectsLateSuccessAndFailureAfterSwitchingTabs(t *testing.T) {
	dashboard := dashboardAtProjectPicker(t)
	activateProjectControl(dashboard, WizardControlProjectGithub)
	github, _ := takeProjectRequest(t, dashboard)
	activateProjectControl(dashboard, WizardControlProjectGithub)
	folders, _ := takeProjectRequest(t, dashboard)
	dashboard.ApplyProjectDiscovery(github, discoveredProjects([]core.ProjectEntry{discoveredRepository("owner/stale")}), nil)
	dashboard.ApplyProjectDiscovery(github, core.ProjectDiscovery{}, errors.New("old GitHub error"))
	picker := projectWizard(dashboard).projectPicker
	if picker.tab != ProjectTabGithub {
		t.Fatalf("tab %v, want Github", picker.tab)
	}
	if !picker.loading || len(picker.entries) != 0 || picker.error != nil {
		t.Fatalf("late answers must be rejected: loading %t, entries %+v, error %v", picker.loading, picker.entries, picker.error)
	}
	activateProjectControl(dashboard, WizardControlProjectUrl)
	typeSource(dashboard, "owner/draft")
	dashboard.ApplyProjectDiscovery(folders, discoveredProjects([]core.ProjectEntry{discoveredRepository("/stale/repo")}), nil)
	wizard := projectWizard(dashboard)
	if wizard.projectPicker.tab != ProjectTabUrl {
		t.Fatalf("tab %v, want Url", wizard.projectPicker.tab)
	}
	if len(wizard.projectPicker.entries) != 0 {
		t.Fatalf("entries %+v, want none", wizard.projectPicker.entries)
	}
	if source := wizard.newBundleSource.String(); source != "owner/draft" {
		t.Fatalf("source %q, want owner/draft", source)
	}
	wzFocusIs(t, &wizard.form, WizardControlNewBundleSource)
}

func TestProjectPickerReopenedWizardRejectsPreviousDiscoveryContext(t *testing.T) {
	dashboard := dashboardAtProjectPicker(t)
	activateProjectControl(dashboard, WizardControlProjectGithub)
	oldContext, _ := takeProjectRequest(t, dashboard)
	activateProjectControl(dashboard, WizardControlCancel)
	if _, ok := dashboard.mode.(ModeNew); ok {
		t.Fatal("Cancel closes the wizard")
	}
	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	activateProjectControl(dashboard, WizardControlProjectGithub)
	context, _ := takeProjectRequest(t, dashboard)
	if context == oldContext {
		t.Fatalf("the reopened wizard reused context %q", context)
	}
	dashboard.ApplyProjectDiscovery(oldContext, discoveredProjects([]core.ProjectEntry{discoveredRepository("owner/stale")}), nil)
	dashboard.ApplyProjectDiscovery(oldContext, core.ProjectDiscovery{}, errors.New("stale failure"))
	picker := projectWizard(dashboard).projectPicker
	if !picker.loading || len(picker.entries) != 0 || picker.error != nil {
		t.Fatalf("stale answers must be rejected: loading %t, entries %+v, error %v", picker.loading, picker.entries, picker.error)
	}
	dashboard.ApplyProjectDiscovery(context, discoveredProjects([]core.ProjectEntry{discoveredRepository("owner/current")}), nil)
	if source := projectWizard(dashboard).projectPicker.entries[0].Source; source != "owner/current" {
		t.Fatalf("first entry %q, want owner/current", source)
	}
}

func TestProjectPickerRetryPreservesQueryAndMultipleRepositorySelection(t *testing.T) {
	dashboard := dashboardAtProjectPicker(t)
	activateProjectControl(dashboard, WizardControlProjectUrl)
	focusProjectControl(dashboard, WizardControlProjectMultiple)
	readyKey(dashboard, key(' '))
	focusProjectControl(dashboard, WizardControlNewBundleSource)
	typeSource(dashboard, "owner/main")
	readyKey(dashboard, key(tea.KeyEnter))
	activateProjectControl(dashboard, WizardControlProjectGithub)
	takeProjectRequest(t, dashboard)
	typeSource(dashboard, "owner/shared")
	readyKey(dashboard, key(tea.KeyEnter))
	failed, request := takeProjectRequest(t, dashboard)
	dashboard.ApplyProjectDiscovery(failed, core.ProjectDiscovery{}, errors.New("GitHub unavailable."))
	terminal := newWizardsTerminal(80, 24)
	text := strings.Join(drawProjectPicker(dashboard, terminal), "\n")
	wzContains(t, text, "GitHub unavailable")
	wzContains(t, text, "owner/main")
	wzAction(t, clickProjectText(t, dashboard, terminal, "Retry"), DashboardActionNone{})
	retry, retriedRequest := takeProjectRequest(t, dashboard)
	if !wzEqual(retriedRequest, request) {
		t.Fatalf("retried %s, want %s", wzDebugRequest(retriedRequest), wzDebugRequest(request))
	}
	if retry == failed {
		t.Fatalf("Retry reused context %q", retry)
	}
	if query := projectWizard(dashboard).projectPicker.query.String(); query != "owner/shared" {
		t.Fatalf("query %q, want owner/shared", query)
	}
	wzRepositories(t, dashboard, "owner/main")
	dashboard.ApplyProjectDiscovery(retry, discoveredProjects([]core.ProjectEntry{discoveredRepository("owner/shared")}), nil)
	// The results take the place of the error from the next frame on.
	wzContains(t, strings.Join(drawProjectPicker(dashboard, terminal), "\n"), "owner/shared")
	wzAction(t, activateProjectControl(dashboard, WizardControlProjectResults), DashboardActionNone{})
	wzRepositories(t, dashboard, "owner/main", "owner/shared")
	wzAction(t, activateProjectControl(dashboard, WizardControlNext), DashboardActionCreateBundle{Sources: []string{"owner/main", "owner/shared"}, RequestID: awaitedProject(dashboard)})
}

func projectPickerMouseTabsAndSingleRepositoryChoiceWorkOnSmallTerminals(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {60, 20}} {
		width, height := size[0], size[1]
		dashboard := dashboardAtProjectPicker(t)
		terminal := newWizardsTerminal(width, height)
		wzAction(t, clickProjectText(t, dashboard, terminal, "GitHub"), DashboardActionNone{})
		context, _ := takeProjectRequest(t, dashboard)
		dashboard.ApplyProjectDiscovery(context, discoveredProjects([]core.ProjectEntry{discoveredRepository("owner/visible")}), nil)
		lines := drawProjectPicker(dashboard, terminal)
		text := strings.Join(lines, "\n")
		for _, label := range []string{"Choose a project", "URL or Path", "Search", "owner/visible", "Use project"} {
			if !strings.Contains(text, label) {
				t.Fatalf("missing %q at %dx%d:\n%s", label, width, height, text)
			}
		}
		wzNotContains(t, text, "Add repository")
		wzAction(t, clickProjectText(t, dashboard, terminal, "owner/visible"), DashboardActionNone{})
		wzFocusIs(t, &projectWizard(dashboard).form, WizardControlProjectResults)
		wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionCreateBundle{Sources: []string{"owner/visible"}, RequestID: awaitedProject(dashboard)})
	}
}

func projectPickerURLOrPathSubmitsALocalRepositoryPath(t *testing.T) {
	dashboard := dashboardAtProjectPicker(t)
	activateProjectControl(dashboard, WizardControlProjectUrl)
	typeSource(dashboard, "/work/visible")
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionCreateBundle{Sources: []string{"/work/visible"}, RequestID: awaitedProject(dashboard)})
}

func projectPickerResultsRemainVisibleWithMultipleSelectedRepositories(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {60, 20}} {
		width, height := size[0], size[1]
		dashboard := dashboardAtProjectPicker(t)
		focusProjectControl(dashboard, WizardControlProjectMultiple)
		readyKey(dashboard, key(' '))
		activateProjectControl(dashboard, WizardControlProjectGithub)
		context, _ := takeProjectRequest(t, dashboard)
		dashboard.ApplyProjectDiscovery(context, discoveredProjects([]core.ProjectEntry{
			discoveredRepository("owner/app"),
			discoveredRepository("owner/shared"),
			discoveredRepository("owner/docs"),
			discoveredRepository("owner/next"),
		}), nil)
		focusProjectControl(dashboard, WizardControlProjectResults)
		for range 3 {
			readyKey(dashboard, key(tea.KeyEnter))
			readyKey(dashboard, key(tea.KeyDown))
		}
		terminal := newWizardsTerminal(width, height)
		text := strings.Join(drawProjectPicker(dashboard, terminal), "\n")
		if !strings.Contains(text, "owner/next") {
			t.Fatalf("selected search result disappears at %dx%d:\n%s", width, height, text)
		}
		wzContains(t, text, "Use 3 repositories")
		wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{})
		wzAction(t, activateProjectControl(dashboard, WizardControlNext), DashboardActionCreateBundle{
			Sources: []string{"owner/app", "owner/shared", "owner/docs", "owner/next"}, RequestID: awaitedProject(dashboard),
		})
	}
}

func projectPickerMouseMultipleToggleAndURLAddKeepInputAboveActions(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {60, 20}} {
		width, height := size[0], size[1]
		dashboard := dashboardAtProjectPicker(t)
		terminal := newWizardsTerminal(width, height)
		clickProjectText(t, dashboard, terminal, "URL or Path")
		clickProjectText(t, dashboard, terminal, "Use several repositories together")
		if !projectWizard(dashboard).projectPicker.multiple {
			t.Fatal("the checkbox turns multiple on")
		}
		focusProjectControl(dashboard, WizardControlNewBundleSource)
		typeSource(dashboard, "owner/visible")
		lines := drawProjectPicker(dashboard, terminal)
		text := strings.Join(lines, "\n")
		sourceRow := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "owner/visible") })
		if sourceRow < 0 {
			t.Fatalf("source missing at %dx%d:\n%s\n%q", width, height, text, projectWizard(dashboard).newBundleSource.String())
		}
		actionRow := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "Add repository") })
		if actionRow < 0 {
			t.Fatalf("Add repository missing:\n%s", text)
		}
		if sourceRow >= actionRow {
			t.Fatalf("%dx%d:\n%s", width, height, text)
		}
		wzAction(t, clickProjectText(t, dashboard, terminal, "Add repository"), DashboardActionNone{})
		wzRepositories(t, dashboard, "owner/visible")
		if !projectWizard(dashboard).newBundleSource.IsEmpty() {
			t.Fatal("adding a source clears the field")
		}
		// The spaced form can exceed a short terminal. Tab must reveal the
		// repository actions rather than leave their controls off screen.
		for range 20 {
			if focused, ok := projectWizard(dashboard).form.Focused(); ok && focused == WizardControlNewBundleRemove {
				break
			}
			readyKey(dashboard, key(tea.KeyTab))
			drawProjectPicker(dashboard, terminal)
		}
		wzFocusIs(t, &projectWizard(dashboard).form, WizardControlNewBundleRemove)
		text = strings.Join(drawProjectPicker(dashboard, terminal), "\n")
		wzContains(t, text, "Main  owner/visible")
		wzContains(t, text, "Remove")
		assertDialogSpacing(t, terminal.lines(), "Choose a project", "Use 1 repository")
	}
}

// readyOpenNewWizard opens the full new-session wizard through its live
// binding, for wizard tests concerned with other behavior. No availability
// answer is needed: until one arrives, everything configured is offered.
func readyOpenNewWizard(dashboard *DashboardState) DashboardAction {
	action := openNewSessionWizard(dashboard)
	// These scenarios exercise a concrete profile's later steps. Select it
	// explicitly now that opening the picker leaves provider groups collapsed.
	if mode, ok := dashboard.mode.(ModeNew); ok && mode.step == WizardStepProfile {
		readyKey(dashboard, key(tea.KeyRight))
		if newWizard(dashboard).focusedProvider != nil {
			readyKey(dashboard, key(tea.KeyRight))
		}
	}
	return action
}

func readyKey(dashboard *DashboardState, event tea.KeyPressMsg) DashboardAction {
	action := dashboard.HandleKey(event)
	captureAction(action)
	return action
}

// wzBufferSymbols is every cell's symbol in row order with nothing between
// the rows, as Rust's `buffer.content().iter().map(Cell::symbol)` collects
// them.
func wzBufferSymbols(buffer *uv.Buffer) string {
	var text strings.Builder
	for y := range buffer.Height() {
		for x := range buffer.Width() {
			if cell := buffer.CellAt(x, y); cell != nil {
				text.WriteString(cell.Content)
			}
		}
	}
	return text.String()
}

func TestBareSshNewSessionSelectsTargetThenRawProjectWithoutAttachments(t *testing.T) {
	configuration := config()
	configuration.Targets = map[string]core.TargetTemplate{"machine": bareSshTarget()}
	state := core.NewStateState()
	state.RememberProjectDirectory("builder.example.com", "/srv/recent")
	state.RememberProjectDirectory("builder.example.com", "/srv/older")
	dashboard := wzNewDashboard(configuration, state)

	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	if directory := newWizard(dashboard).projectDirectory.String(); directory != "/srv/older" {
		t.Fatalf("directory %q, want /srv/older", directory)
	}
	readyKey(dashboard, key(tea.KeyDown))
	if directory := newWizard(dashboard).projectDirectory.String(); directory != "/srv/recent" {
		t.Fatalf("directory %q, want /srv/recent", directory)
	}
	for {
		mode, ok := dashboard.mode.(ModeNew)
		if !ok || mode.projectDirectory.IsEmpty() {
			break
		}
		readyKey(dashboard, key(tea.KeyBackspace))
	}
	typeSource(dashboard, "/srv/project")
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionValidateProjectDirectory{
		TargetTemplateID: "machine",
		Directory:        "/srv/project",
	})
	dashboard.ApplyProjectDirectoryValidation("/srv/project",
		errors.New("remote project directory /srv/project does not exist or is not a directory"))

	terminal := newWizardsTerminal(100, 28)
	terminal.draw(dashboard)
	wzContains(t, wzBufferSymbols(terminal.buffer), "Error: remote project directory /srv/project does not exist")

	readyKey(dashboard, tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl})
	dashboard.HandlePaste("/srv/repaired")
	mode, ok := dashboard.mode.(ModeNew)
	if !ok {
		t.Fatal("invalid project validation should keep the wizard open")
	}
	if directory := mode.projectDirectory.String(); directory != "/srv/repaired" {
		t.Fatalf("directory %q, want /srv/repaired", directory)
	}
	if mode.projectDirectoryError != nil {
		t.Fatalf("error %q survived the edit", *mode.projectDirectoryError)
	}
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionValidateProjectDirectory{
		TargetTemplateID: "machine",
		Directory:        "/srv/repaired",
	})

	dashboard.ApplyResolvedProjectDirectory(dashboard.PathInputContext(), "/srv/repaired", "/srv/repaired",
		core.ManagedWorktreeOptions{Available: true, DefaultCreate: true}, nil, nil)

	terminal.draw(dashboard)
	rendered := wzBufferSymbols(terminal.buffer)
	wzContains(t, rendered, "Project directory: /srv/repaired")
	wzNotContains(t, rendered, "Attached directories")

	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionCreateSession{
		RememberContainerSize: false,
		CreateManagedWorktree: wzPtr(true),
		WorkspaceID:           core.DefaultWorkspaceID,
		ProfileID:             "claude-1",
		Subagents:             wzPtr(wzPolicyNone),
		BundleID:              core.RawProjectContextID("/srv/repaired"),
		ProjectDirectory:      wzPtr("/srv/repaired"),
		TargetTemplateID:      "machine",
		AdditionalMounts:      []core.AdditionalMount{},
	})
}

// wzKimiProfile is a Kimi Code profile homed at /profiles/kimi.
func wzKimiProfile() core.HarnessProfile {
	return core.NewHarnessProfile(core.HarnessKindKimi, "/profiles/kimi")
}

// aMissingProfileIsLeftOutOfTheProfileStepAndNamed: the profile step reads
// as a table: the profile, harness, and quota columns start at the same cell
// on the heading and on every row. A profile whose installation is gone is
// not offered: the profile step lists only what is there and names the
// missing one under the table, with why and what to do.
func aMissingProfileIsLeftOutOfTheProfileStepAndNamed(t *testing.T) {
	configuration := config()
	configuration.Profiles["kimi-1"] = wzKimiProfile()
	dashboard := wzNewDashboard(configuration, core.NewStateState())
	readyOpenNewWizard(dashboard)
	answerAvailability(dashboard, func(dashboard *DashboardState) wiretypes.RuntimeAvailability {
		answer := availabilityAnswer(dashboard, nil, nil)
		if _, ok := answer.Profiles["kimi-1"]; !ok {
			panic("the answer covers kimi-1")
		}
		answer.Profiles["kimi-1"] = wiretypes.AvailabilityVerdict{
			Kind: wiretypes.AvailabilityVerdictMissing,
			Reason: "Kimi Code is not installed here: /profiles/kimi does not exist and `kimi` is not " +
				"on PATH. Install Kimi Code, or turn the profile off in Settings › Profiles.",
		}
		return answer
	})
	text := strings.Join(capturedDrawn(dashboard, 120, 30), "\n")
	wzContains(t, text, "claude-1")
	wzContains(t, text, "kimi-1: Kimi Code is not installed here")
	for id := range dashboard.offeredProfiles() {
		if id == "kimi-1" {
			t.Fatal("a missing profile is not offered")
		}
	}
}

func newSessionProfileStepAlignsItsColumns(t *testing.T) {
	configuration := config()
	configuration.Profiles["kimi-1"] = wzKimiProfile()
	dashboard := wzNewDashboard(configuration, core.NewStateState())
	dashboard.quotaProviders.settle()
	readyOpenNewWizard(dashboard)
	// The fixture selects claude-1 explicitly; expand
	// MOONSHOT too so both providers' rows are visible for column alignment.
	readyKey(dashboard, key(tea.KeyDown))
	readyKey(dashboard, key(tea.KeyDown))
	readyKey(dashboard, key(tea.KeyRight))
	terminal := newWizardsTerminal(120, 30)
	terminal.draw(dashboard)
	lines := terminal.lines()
	captureRender(120, 30, lines)
	row := func(matches func(string) bool, what string) string {
		index := slices.IndexFunc(lines, matches)
		if index < 0 {
			t.Fatalf("missing row %s in %q", what, lines)
		}
		return lines[index]
	}
	containing := func(needle string) string {
		return row(func(line string) bool { return strings.Contains(line, needle) }, strconv.Quote(needle))
	}

	headings := containing("PROVIDER")
	anthropic := containing("▾ ANTHROPIC")
	moonshot := containing("▾ MOONSHOT")
	claude := row(func(line string) bool {
		return strings.Contains(line, "claude-1") && !strings.Contains(line, "ANTHROPIC")
	}, "expanded claude-1")
	kimi := row(func(line string) bool {
		return strings.Contains(line, "kimi-1") && !strings.Contains(line, "MOONSHOT")
	}, "expanded kimi-1")
	wzNotContains(t, headings, "HARNESS")
	providerColumn := cellColumn(headings, "PROVIDER")
	profileColumn := cellColumn(headings, "PROFILE")
	wzSameColumn(t, cellColumn(anthropic, "▾ ANTHROPIC"), providerColumn, anthropic)
	wzSameColumn(t, cellColumn(moonshot, "▾ MOONSHOT"), providerColumn, moonshot)
	wzSameColumn(t, cellColumn(anthropic, "claude-1"), profileColumn, anthropic)
	wzSameColumn(t, cellColumn(moonshot, "kimi-1"), profileColumn, moonshot)
	for _, pair := range [][2]string{{claude, "claude-1"}, {kimi, "kimi-1"}} {
		line, profile := pair[0], pair[1]
		wzSameColumn(t, cellColumn(line, profile), profileColumn, line)
		wzSameColumn(t, cellColumn(line, "refreshing"), cellColumn(headings, "WEEKLY"), line)
	}
}

// wzSameColumn fails t unless got is the want column.
func wzSameColumn(t testing.TB, got, want int, line string) {
	t.Helper()
	if got != want {
		t.Fatalf("column %d, want %d: %q", got, want, line)
	}
}

// Hard-won: #1681: provider groups read delegation preferences before resolving their profile.
func TestNewSessionProfileStepGroupsByProviderWithPredictedProfiles(t *testing.T) {
	configuration := config()
	configuration.Subagents.Primary = append(configuration.Subagents.Primary, core.SubagentChoice{Model: "claude-sonnet"})
	configuration.Profiles["kimi-1"] = wzKimiProfile()
	claudeKey := testProfileKey("claude-1", configuration.Profiles["claude-1"])
	configuration.Subagents.Straightforward = slices.Clone(configuration.Subagents.Primary)
	remembered := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: true, NoOracle: true}
	state := core.NewStateState()
	if state.LastSubagentPolicies == nil {
		state.LastSubagentPolicies = map[string]core.SubagentPolicy{}
	}
	openAIKey, _ := core.QuotaProviderOpenAI{}.LaunchPreferenceKey()
	state.LastSubagentPolicies[openAIKey] = remembered
	state.LastSubagentPolicies["claude-1"] = core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	state.LastSubagentPolicies[""] = core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	configuration.Subagents.Oracle = slices.Clone(configuration.Subagents.Primary)
	dashboard := wzNewDashboard(configuration, state)
	dashboard.SetRuntimeConfigWithKeys(configuration, core.SharedSnapshot[wiretypes.RuntimeAvailability]{}, core.DaemonCapabilityKeys(&configuration))
	dashboard.SetProfileCapabilities(core.ProfileCapabilitiesSnapshot{
		Profiles: map[string]core.ProfileCapabilities{
			claudeKey: {
				Choices: core.CapabilityState[core.ProfileConfig]{
					Kind: core.CapabilityStateReady,
					Value: core.ProfileConfig{
						Model: wzPtr("claude-sonnet"),
						Models: []core.SessionConfigChoice{{
							Value: "claude-sonnet",
							Name:  "Claude Sonnet",
						}},
						Efforts:    []core.SessionConfigChoice{},
						ObservedAt: 0,
					},
				},
				Efforts: map[string]core.CapabilityState[[]core.SessionConfigChoice]{},
			},
		},
	})
	dashboard.quotaProviders.settle()
	readyOpenNewWizard(dashboard)
	if create, ok := dashboard.createSessionActionWithoutClosing(newWizard(dashboard)).(DashboardActionCreateSession); !ok ||
		create.ProfileID != "" || create.Subagents == nil || !create.Subagents.Equal(wzPolicyNone) {
		t.Fatalf("Auto Primary shows all boxes clear: %#v", create)
	}

	terminal := newWizardsTerminal(120, 30)
	drawLines := func() []string {
		terminal.draw(dashboard)
		return terminal.lines()
	}

	// Auto sits directly in the list without blank bracketing, showing the
	// predicted profile in the 2nd column; providers start collapsed with
	// their predicted profiles in the 2nd column in Profiles-pane order.
	lines := drawLines()
	headingIndex := slices.IndexFunc(lines, func(line string) bool {
		return strings.Contains(line, "PROVIDER") && strings.Contains(line, "PROFILE")
	})
	if headingIndex < 0 {
		t.Fatalf("profile heading row missing:\n%s", strings.Join(lines, "\n"))
	}
	wzNotContains(t, lines[headingIndex], "HARNESS")
	for offset, needles := range [][]string{
		1: {"Auto", "claude-1"},
		2: {"▸ ANTHROPIC", "claude-1"},
		3: {"▸ OPENAI", "codex-1"},
		4: {"▸ MOONSHOT", "kimi-1"},
	} {
		for _, needle := range needles {
			wzContains(t, lines[headingIndex+offset], needle)
		}
	}
	hasExpandedClaude := func(lines []string) bool {
		return slices.ContainsFunc(lines, func(line string) bool {
			return strings.Contains(line, "claude-1") && !strings.Contains(line, "Auto") && !strings.Contains(line, "ANTHROPIC")
		})
	}
	hasExpandedCodex := func(lines []string) bool {
		return slices.ContainsFunc(lines, func(line string) bool {
			return strings.Contains(line, "codex-1") && !strings.Contains(line, "OPENAI")
		})
	}
	if hasExpandedClaude(lines) || hasExpandedCodex(lines) {
		t.Fatalf("providers start collapsed:\n%s", strings.Join(lines, "\n"))
	}

	// Down moves onto ANTHROPIC: Next is enabled because a provider is
	// selectable to load-balance across its profiles; Space and Right/Left
	// toggle expansion without advancing.
	readyKey(dashboard, key(tea.KeyDown))
	if !newWizard(dashboard).ProfileAdvanceEnabled(dashboard) {
		t.Fatal("a provider row can advance")
	}
	wzProvider(t, dashboard, core.QuotaProviderAnthropic{})
	if label := newWizard(dashboard).selectedProfileLabel(dashboard); label != "Auto (Anthropic)" {
		t.Fatalf("label %q, want %q", label, "Auto (Anthropic)")
	}
	readyKey(dashboard, key(' '))
	if step := newWizard(dashboard).step; step != WizardStepProfile {
		t.Fatalf("step %v, want Profile", step)
	}
	expanded := drawLines()
	if !slices.ContainsFunc(expanded, func(line string) bool { return strings.Contains(line, "▾ ANTHROPIC") }) || !hasExpandedClaude(expanded) {
		t.Fatalf("Space expands ANTHROPIC:\n%s", strings.Join(expanded, "\n"))
	}

	// Space collapses ANTHROPIC; Right expands it and a second Right enters
	// its first profile; Left collapses back to the provider row.
	readyKey(dashboard, key(' '))
	if hasExpandedClaude(drawLines()) {
		t.Fatal("Space collapses ANTHROPIC")
	}
	readyKey(dashboard, key(tea.KeyRight))
	if !hasExpandedClaude(drawLines()) {
		t.Fatal("Right expands ANTHROPIC")
	}
	readyKey(dashboard, key(tea.KeyRight))
	if !newWizard(dashboard).ProfileAdvanceEnabled(dashboard) {
		t.Fatal("a profile row can advance")
	}
	wzProvider(t, dashboard, nil)
	if got := newWizard(dashboard).profile; got != profileChoiceProfile("claude-1") {
		t.Fatalf("profile %+v, want claude-1", got)
	}
	readyKey(dashboard, key(tea.KeyLeft))
	wzProvider(t, dashboard, core.QuotaProviderAnthropic{})
	if hasExpandedClaude(drawLines()) {
		t.Fatal("Left collapses ANTHROPIC")
	}

	// Clicking the arrow on a collapsed provider expands it; clicking the
	// provider name selects it without collapsing, and Enter asks the daemon
	// to resolve it before the next page loads the chosen profile's settings.
	clickProjectText(t, dashboard, terminal, "▸ OPENAI")
	if !hasExpandedCodex(drawLines()) {
		t.Fatal("clicking the arrow expands OPENAI")
	}
	clickProjectText(t, dashboard, terminal, "OPENAI")
	if !hasExpandedCodex(drawLines()) {
		t.Fatal("clicking the name keeps OPENAI expanded")
	}
	wzProvider(t, dashboard, core.QuotaProviderOpenAI{})
	selection, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile)
	if !ok {
		t.Fatal("provider selection must resolve before advancing")
	}
	if !wzEqual(selection.Request.Provider, core.QuotaProvider(core.QuotaProviderOpenAI{})) {
		t.Fatalf("provider %v, want OpenAI", selection.Request.Provider)
	}
	if step := newWizard(dashboard).step; step != WizardStepProfile {
		t.Fatalf("step %v, want Profile", step)
	}
	if newWizard(dashboard).ProfileAdvanceEnabled(dashboard) {
		t.Fatal("the profile page cannot advance while its provider resolves")
	}
	dashboard.ApplyProviderProfileSelection(selection.Generation, "codex-1", nil)
	if step := newWizard(dashboard).step; step != WizardStepTarget {
		t.Fatalf("step %v, want Target", step)
	}
	wzProvider(t, dashboard, nil)
	if selected := newWizard(dashboard).subagents.selected(); !wzEqual(selected, remembered) {
		t.Fatalf("delegation %s, want %s", wzDebugPolicy(selected), wzDebugPolicy(remembered))
	}
	// Refreshing the profile list must not substitute an earlier profile at
	// the old index after the daemon resolved the launch identity.
	refreshed := *dashboard.config.Get()
	refreshed.Profiles = maps.Clone(refreshed.Profiles)
	refreshed.Profiles["codex-0"] = core.NewHarnessProfile(core.HarnessKindCodex, "/profiles/codex-0")
	dashboard.SetConfig(refreshed)
	dashboard.takeSubagentDiscovery()
	if selected := newWizard(dashboard).subagents.selected(); !wzEqual(selected, remembered) {
		t.Fatalf("delegation %s, want the remembered one", wzDebugPolicy(selected))
	}
	action := dashboard.createSessionActionWithoutClosing(newWizard(dashboard))
	create, ok := action.(DashboardActionCreateSession)
	if !ok || create.ProfileID != "codex-1" || create.Provider == nil ||
		!wzEqual(*create.Provider, core.QuotaProvider(core.QuotaProviderOpenAI{})) ||
		create.Subagents == nil || !create.Subagents.Equal(remembered) {
		t.Fatalf("action %s, want codex-1 with its displayed delegation choices", wzDebug(action))
	}
}

// resolveProviderToTargetPage opens the wizard, has the daemon "resolve"
// provider to profileID, and leaves the draft on the target page with that
// provider's pick.
func resolveProviderToTargetPage(t *testing.T, dashboard *DashboardState, provider core.QuotaProvider, profileID string) {
	t.Helper()
	readyOpenNewWizard(dashboard)
	mode, ok := dashboard.mode.(ModeNew)
	if !ok {
		t.Fatal("new")
	}
	dashboard.mode = ModeDashboard{}
	wizard := mode.NewWizard
	wizard.step = WizardStepProfile
	wizard.focusedProvider = provider
	wizard.profileSelectionRequest = nil
	if _, ok := dashboard.advanceNewWizard(wizard).(DashboardActionSelectProviderProfile); !ok {
		t.Fatal("select")
	}
	generation := wizard.profileSelectionRequest.Generation
	dashboard.ApplyProviderProfileSelection(generation, profileID, nil)
	if step := newWizard(dashboard).step; step != WizardStepTarget {
		t.Fatalf("step %v, want Target", step)
	}
}

// requestTargetPageCheck asks the daemon to check the target page's profile
// and target.
func requestTargetPageCheck(t *testing.T, dashboard *DashboardState) (uint64, string) {
	t.Helper()
	mode, ok := dashboard.mode.(ModeNew)
	if !ok {
		t.Fatal("new")
	}
	dashboard.mode = ModeDashboard{}
	selection, ok := dashboard.advanceNewWizard(mode.NewWizard).(DashboardActionSelectProviderProfile)
	if !ok {
		t.Fatal("target check")
	}
	if selection.Request.TargetTemplateID == nil {
		t.Fatal("the target check names its target")
	}
	return selection.Generation, *selection.Request.TargetTemplateID
}

func TestAConfigReloadKeepsTheResolvedProfileHighlightedWhenProfilesAreInsertedBeforeIt(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	resolveProviderToTargetPage(t, dashboard, core.QuotaProviderAnthropic{}, "claude-1")
	reloaded := *dashboard.config.Get()
	reloaded.Profiles = maps.Clone(reloaded.Profiles)
	for _, id := range []string{"aaa-claude", "aab-claude"} {
		reloaded.Profiles[id] = core.NewHarnessProfile(core.HarnessKindClaude, "/profiles/"+id)
	}
	dashboard.SetConfig(reloaded)
	if step := newWizard(dashboard).step; step != WizardStepTarget {
		t.Fatalf("step %v, want Target", step)
	}
	pressBack(t, dashboard)
	if step := newWizard(dashboard).step; step != WizardStepProfile {
		t.Fatalf("step %v, want Profile", step)
	}
	newWizard(dashboard).expandedProviders[core.QuotaProviderAnthropic{}] = struct{}{}
	wizard := newWizard(dashboard)
	items := newWizardProfileItems(dashboard, wizard.effectiveExpandedProviders(dashboard), "")
	selected := wizard.ProfileListSelected(dashboard)
	if selected < 0 || selected >= len(items) {
		t.Fatalf("a profile row is highlighted: row %d of %d", selected, len(items))
	}
	profile, ok := items[selected].(ProfilePickerItemProfile)
	if !ok {
		t.Fatalf("a profile row is highlighted: %#v", items[selected])
	}
	if profile.ID != "claude-1" {
		t.Fatalf("highlighted %q, want claude-1", profile.ID)
	}
}

func TestAProviderReplyAskedBeforeAConfigReloadNeverAdvancesThePage(t *testing.T) {
	// The reload removes the chosen target: the stale reply is dropped, the
	// question is not asked again for a target nobody chose, and the draft
	// stays on the target page showing the target that replaced it.
	dashboard := wzNewDashboard(standardLocalTargetsConfig(), core.NewStateState())
	readyOpenNewWizard(dashboard)
	answerTargetChecks(dashboard, nil)
	resolveProviderToTargetPage(t, dashboard, core.QuotaProviderAnthropic{}, "claude-1")
	chosen := newWizard(dashboard).target
	stale, askedTarget := requestTargetPageCheck(t, dashboard)
	if askedTarget != chosen {
		t.Fatalf("asked target %q, want %q", askedTarget, chosen)
	}
	reloaded := *dashboard.config.Get()
	reloaded.Targets = maps.Clone(reloaded.Targets)
	delete(reloaded.Targets, chosen)
	dashboard.SetConfig(reloaded)
	if newWizard(dashboard).target == chosen {
		t.Fatalf("target %q is still chosen after its removal", chosen)
	}
	if step := newWizard(dashboard).step; step != WizardStepTarget {
		t.Fatalf("step %v, want Target", step)
	}
	if action := dashboard.ApplyProviderProfileSelection(stale, "claude-1", nil); !wizardActionIsNone(action) {
		t.Fatalf("action %s, want None", wzDebug(action))
	}
	if step := newWizard(dashboard).step; step != WizardStepTarget {
		t.Fatalf("step %v, want Target", step)
	}
	if action, ok := dashboard.TakePrerequisiteCheck(); ok {
		t.Fatalf("check %s, want none", wzDebug(action))
	}
	if newWizard(dashboard).profileSelectionRequest != nil {
		t.Fatal("a request is still pending")
	}

	// An unrelated reload leaves the question as it was: the old reply is
	// dropped and the same question is asked under the new generation.
	stale, target := requestTargetPageCheck(t, dashboard)
	reloaded = *dashboard.config.Get()
	reloaded.Profiles = maps.Clone(reloaded.Profiles)
	reloaded.Profiles["aaa-claude"] = core.NewHarnessProfile(core.HarnessKindClaude, "/profiles/aaa-claude")
	dashboard.SetConfig(reloaded)
	if action := dashboard.ApplyProviderProfileSelection(stale, "claude-1", nil); !wizardActionIsNone(action) {
		t.Fatalf("action %s, want None", wzDebug(action))
	}
	if step := newWizard(dashboard).step; step != WizardStepTarget {
		t.Fatalf("step %v, want Target", step)
	}
	action, ok := dashboard.TakePrerequisiteCheck()
	selection, isSelection := action.(DashboardActionSelectProviderProfile)
	if !ok || !isSelection {
		t.Fatalf("the unchanged question is asked again, got %s", wzDebug(action))
	}
	if selection.Generation == stale {
		t.Fatalf("generation %d is the stale one", selection.Generation)
	}
	if selection.Request.TargetTemplateID == nil || *selection.Request.TargetTemplateID != target {
		t.Fatalf("target %s, want %q", wzDebugOption(selection.Request.TargetTemplateID, wzDebugString), target)
	}
	if selection.Request.ProfileID == nil || *selection.Request.ProfileID != "claude-1" {
		t.Fatalf("profile %s, want claude-1", wzDebugOption(selection.Request.ProfileID, wzDebugString))
	}
	// The fresh reply is the one that counts (the target's sizing keeps the
	// page open here, but the request is consumed).
	dashboard.ApplyProviderProfileSelection(selection.Generation, "claude-1", nil)
	if newWizard(dashboard).profileSelectionRequest != nil {
		t.Fatal("the fresh reply did not consume the request")
	}
	if notice, ok := dashboard.Notice(); ok && strings.Contains(notice, "Could not select") {
		t.Fatalf("notice %q", notice)
	}
}

func TestATargetRemovedWhileTheReviewIsSkippedReturnsTheDraftToItsStepOrClosesIt(t *testing.T) {
	launching := func(configuration core.Config) *DashboardState {
		dashboard := wzNewDashboard(configuration, core.NewStateState())
		readyOpenNewWizard(dashboard)
		answerTargetChecks(dashboard, nil)
		wizard := newWizard(dashboard)
		// The review was skipped: creation is submitted by closing the
		// wizard, so a draft in Launching has not been accepted yet.
		wizard.step = WizardStepLaunching
		wizard.remotePreflightInFlight = true
		dashboard.invalidateSessionPreflight()
		return dashboard
	}

	// One target of several goes: the draft returns to the target page
	// showing the replacement, and the check that described the old target
	// is cancelled.
	dashboard := launching(standardLocalTargetsConfig())
	chosen := newWizard(dashboard).target
	generation := dashboard.SessionPreflightGeneration()
	reloaded := *dashboard.config.Get()
	reloaded.Targets = maps.Clone(reloaded.Targets)
	delete(reloaded.Targets, chosen)
	dashboard.SetConfig(reloaded)
	wizard := newWizard(dashboard)
	if wizard.step != WizardStepTarget {
		t.Fatalf("step %v, want Target", wizard.step)
	}
	if wizard.target == chosen {
		t.Fatalf("target %q is still chosen after its removal", chosen)
	}
	if wizard.remotePreflightInFlight {
		t.Fatal("the check that described the old target is still running")
	}
	if dashboard.SessionPreflightGeneration() == generation {
		t.Fatal("the running check was not invalidated")
	}
	if notice, ok := dashboard.Notice(); !ok || !strings.Contains(notice, chosen+" is no longer available") {
		t.Fatalf("notice %q (%t)", notice, ok)
	}
	dashboard.TakePrerequisiteCheck()
	drawn(dashboard, 140, 40)

	// A disabled target cannot take new work, even while Settings covers
	// a draft that skipped its review.
	dashboard = launching(standardLocalTargetsConfig())
	chosen = newWizard(dashboard).target
	openSettingsFromLaunchFailure(t, dashboard)
	reloaded = *dashboard.config.Get()
	reloaded.DisabledTargets = map[string]struct{}{chosen: {}}
	dashboard.SetupSaved(setupDialogMut(dashboard.mode).generation, reloaded, false, nil)
	if wizard := newWizard(dashboard); wizard.step != WizardStepTarget || wizard.target == chosen || wizard.remotePreflightInFlight {
		t.Fatal("the skipped review kept a disabled target")
	}

	// The last target goes: the wizard closes with the reason.
	dashboard = launching(standardLocalTargetsConfig())
	reloaded = *dashboard.config.Get()
	reloaded.Targets = map[string]core.TargetTemplate{}
	dashboard.SetConfig(reloaded)
	if _, ok := dashboard.mode.(ModeDashboard); !ok {
		t.Fatalf("mode %#v, want the dashboard", dashboard.mode)
	}
	if _, ok := dashboard.Notice(); !ok {
		t.Fatal("the closed wizard gives no reason")
	}
	dashboard.TakePrerequisiteCheck()
	drawn(dashboard, 140, 40)
}

func TestADraftWhoseTargetVanishedWithoutAReconcileNeverPanicsInLaunching(t *testing.T) {
	// Nothing reconciled this draft, as when a submitted launch outlives its
	// configuration: the screens that read the target must tolerate its
	// absence.
	dashboard := wzNewDashboard(standardLocalTargetsConfig(), core.NewStateState())
	readyOpenNewWizard(dashboard)
	answerTargetChecks(dashboard, nil)
	newWizard(dashboard).target = "removed"
	for _, step := range []WizardStep{WizardStepLaunching, WizardStepReview, WizardStepProjectDirectory} {
		newWizard(dashboard).step = step
		drawn(dashboard, 140, 40)
		dashboard.TakePrerequisiteCheck()
		dashboard.createSessionActionWithoutClosing(newWizard(dashboard))
	}
}

func TestAReplySettlesItsRequestEvenWhenTheProviderGroupHasGone(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	readyOpenNewWizard(dashboard)
	mode, ok := dashboard.mode.(ModeNew)
	if !ok {
		t.Fatal("new")
	}
	dashboard.mode = ModeDashboard{}
	wizard := mode.NewWizard
	wizard.step = WizardStepProfile
	wizard.focusedProvider = core.QuotaProviderAnthropic{}
	wizard.profileSelectionRequest = nil
	selection, ok := dashboard.advanceNewWizard(wizard).(DashboardActionSelectProviderProfile)
	if !ok {
		t.Fatal("select")
	}
	// Discovery removes the focused group while the daemon is still working.
	newWizard(dashboard).focusedProvider = nil
	if newWizard(dashboard).ProfileAdvanceEnabled(dashboard) {
		t.Fatal("Next is enabled while the selection is in flight")
	}
	if action := dashboard.ApplyProviderProfileSelection(selection.Generation, "claude-1", nil); !wizardActionIsNone(action) {
		t.Fatalf("action %s, want None", wzDebug(action))
	}
	wizard = newWizard(dashboard)
	if wizard.step != WizardStepProfile {
		t.Fatalf("step %v, want Profile", wizard.step)
	}
	if wizard.profileSelectionRequest != nil {
		t.Fatal("the reply did not settle its request")
	}
	if !wizard.ProfileAdvanceEnabled(dashboard) {
		t.Fatal("Next stays disabled")
	}
}

func TestAProfileThatChangesProviderBetweenPagesIsRecheckedAgainstCurrentMembership(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	resolveProviderToTargetPage(t, dashboard, core.QuotaProviderAnthropic{}, "claude-1")
	stale, _ := requestTargetPageCheck(t, dashboard)
	reloaded := *dashboard.config.Get()
	reloaded.Profiles = maps.Clone(reloaded.Profiles)
	profile := reloaded.Profiles["claude-1"]
	profile.Kind = core.HarnessKindCodex
	reloaded.Profiles["claude-1"] = profile
	dashboard.SetConfig(reloaded)
	wizard := newWizard(dashboard)
	if wizard.step != WizardStepProfile {
		t.Fatalf("step %v, want Profile", wizard.step)
	}
	if wizard.resolvedProfile != nil {
		t.Fatalf("resolved profile %+v, want none", wizard.resolvedProfile)
	}
	if action := dashboard.ApplyProviderProfileSelection(stale, "claude-1", nil); !wizardActionIsNone(action) {
		t.Fatalf("action %s, want None", wzDebug(action))
	}
	if step := newWizard(dashboard).step; step != WizardStepProfile {
		t.Fatalf("step %v, want Profile", step)
	}
	if action, ok := dashboard.TakePrerequisiteCheck(); ok {
		t.Fatalf("check %s, want none", wzDebug(action))
	}
	if notice, ok := dashboard.Notice(); !ok || !strings.Contains(notice, "claude-1") {
		t.Fatalf("notice %q (%t), want one naming claude-1", notice, ok)
	}
}

func TestNewSessionProfileStepIgnoresReplacedProviderRequestsAndRetriesFailures(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	state := dashboard.state.Mut()
	if state.LastSubagentPolicies == nil {
		state.LastSubagentPolicies = map[string]core.SubagentPolicy{}
	}
	state.LastSubagentPolicies["claude-1"] = core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	readyOpenNewWizard(dashboard)
	request := func(provider core.QuotaProvider) uint64 {
		t.Helper()
		mode, ok := dashboard.mode.(ModeNew)
		if !ok {
			t.Fatal("new")
		}
		dashboard.mode = ModeDashboard{}
		wizard := mode.NewWizard
		wizard.step = WizardStepProfile
		wizard.focusedProvider = provider
		wizard.profileSelectionRequest = nil
		selection, ok := dashboard.advanceNewWizard(wizard).(DashboardActionSelectProviderProfile)
		if !ok {
			t.Fatal("select")
		}
		return selection.Generation
	}
	requestIs := func(want *uint64) {
		t.Helper()
		debug := func(id uint64) string { return strconv.FormatUint(id, 10) }
		var got *uint64
		if selection := newWizard(dashboard).profileSelectionRequest; selection != nil {
			got = &selection.Generation
		}
		if !wizardOptionalEqual(got, want) {
			t.Fatalf("profile selection request %s, want %s", wzDebugOption(got, debug), wzDebugOption(want, debug))
		}
	}
	stepIs := func(want WizardStep) {
		t.Helper()
		if step := newWizard(dashboard).step; step != want {
			t.Fatalf("step %v, want %v", step, want)
		}
	}
	old := request(core.QuotaProviderOpenAI{})
	current := request(core.QuotaProviderAnthropic{})
	dashboard.ApplyProviderProfileSelection(old, "codex-1", nil)
	requestIs(&current)
	dashboard.ApplyProviderProfileSelection(current, "", errors.New("quota unavailable"))
	stepIs(WizardStepProfile)
	if !newWizard(dashboard).ProfileAdvanceEnabled(dashboard) {
		t.Fatal("a failed selection can be retried")
	}
	notice, ok := dashboard.Notice()
	if !ok {
		t.Fatal("no notice")
	}
	wzContains(t, notice, "quota unavailable")

	current = request(core.QuotaProviderAnthropic{})
	dashboard.ApplyProviderProfileSelection(current, "claude-1", nil)
	stepIs(WizardStepTarget)
	if got := newWizard(dashboard).subagents.selected(); !wzEqual(got, core.SubagentPolicy{Mode: core.SubagentPolicyNone}) {
		t.Fatalf("delegation %s, want None", wzDebugPolicy(got))
	}
	// Target selection is another daemon decision. A replacement profile's
	// saved policy must reach the review before Create can use it.
	dashboard.state.Mut().LastSubagentPolicies["codex-1"] = core.SubagentPolicy{Mode: core.SubagentPolicyNative}
	mode, ok := dashboard.mode.(ModeNew)
	if !ok {
		t.Fatal("new")
	}
	dashboard.mode = ModeDashboard{}
	check, ok := dashboard.advanceNewWizard(mode.NewWizard).(DashboardActionSelectProviderProfile)
	if !ok {
		t.Fatal("target check")
	}
	if check.Request.ProfileID == nil || *check.Request.ProfileID != "claude-1" {
		t.Fatalf("profile id %s, want Some(\"claude-1\")", wzDebugOption(check.Request.ProfileID, wzDebugString))
	}
	if check.Request.TargetTemplateID == nil {
		t.Fatal("the target check names its target")
	}
	mode, ok = dashboard.mode.(ModeNew)
	if !ok {
		t.Fatal("new")
	}
	mode.SetStep(WizardStepProfile)
	dashboard.ApplyProviderProfileSelection(check.Generation, "codex-1", nil)
	stepIs(WizardStepProfile)
	mode, ok = dashboard.mode.(ModeNew)
	if !ok {
		t.Fatal("new")
	}
	dashboard.mode = ModeDashboard{}
	mode.SetStep(WizardStepTarget)
	check, ok = dashboard.advanceNewWizard(mode.NewWizard).(DashboardActionSelectProviderProfile)
	if !ok {
		t.Fatal("target check")
	}
	dashboard.ApplyProviderProfileSelection(check.Generation, "codex-1", nil)
	if got := newWizard(dashboard).subagents.selected(); !wzEqual(got, wzPolicyNone) {
		t.Fatalf("delegation %s, want no managed tools", wzDebugPolicy(got))
	}
	if step := newWizard(dashboard).step; step == WizardStepTarget {
		t.Fatal("the target page advanced after the check")
	}

	cancelled := request(core.QuotaProviderOpenAI{})
	dashboard.CancelModal()
	readyOpenNewWizard(dashboard)
	dashboard.ApplyProviderProfileSelection(cancelled, "codex-1", nil)
	stepIs(WizardStepProfile)
	requestIs(nil)

	old = request(core.QuotaProviderOpenAI{})
	mode, ok = dashboard.mode.(ModeNew)
	if !ok {
		t.Fatal("new")
	}
	first, ok := dashboard.newWizardChoiceAt(0)
	if !ok {
		t.Fatal("no first choice")
	}
	mode.setProfileChoice(first)
	dashboard.ApplyProviderProfileSelection(old, "codex-1", nil)
	stepIs(WizardStepProfile)
}

// A provider's profile is checked at the target once the target step is
// passed. When the step offers one bare target and passes by itself, a
// failed check waits for Next: the dashboard loop asks TakePrerequisiteCheck
// after every event, so checking again there would repeat the failure
// without end.
func TestAFailedProfileCheckAtALoneTargetWaitsForNext(t *testing.T) {
	dashboard := wzNewDashboard(standardLocalTargetsConfig(), wzStateWith(stoppedSession()))
	openNewSessionWizard(dashboard)
	answerTargetChecks(dashboard, []string{"podman", "docker"})
	if lone, ok := dashboard.loneTarget(newWizard(dashboard)); !ok || lone != "localhost" {
		t.Fatalf("fixture: lone target %q (%t), want localhost", lone, ok)
	}
	newWizard(dashboard).focusedProvider = core.QuotaProviderAnthropic{}
	draw, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile)
	if !ok {
		t.Fatal("Next on the provider asks the daemon for a profile")
	}
	// The reply passes the lone target step, which checks the drawn profile
	// there as part of the same Next.
	check, ok := dashboard.ApplyProviderProfileSelection(draw.Generation, "claude-1", nil).(DashboardActionSelectProviderProfile)
	if !ok || check.Request.ProfileID == nil || *check.Request.ProfileID != "claude-1" ||
		check.Request.TargetTemplateID == nil || *check.Request.TargetTemplateID != "localhost" {
		t.Fatalf("target check %s, want claude-1 at localhost", wzDebug(check))
	}
	dashboard.ApplyProviderProfileSelection(check.Generation, "", errors.New("quota unavailable"))
	if wizard := newWizard(dashboard); wizard.step != WizardStepTarget || wizard.SelectionPending() {
		t.Fatalf("step %v pending %t, want the target step with nothing pending", wizard.step, wizard.SelectionPending())
	}
	for range 3 {
		action, _ := dashboard.TakePrerequisiteCheck()
		captureAction(action)
		if retry, drew := action.(DashboardActionSelectProviderProfile); drew {
			t.Fatalf("the poll checked the profile again: %s", wzDebug(retry))
		}
	}
	notice, _ := dashboard.Notice()
	wzContains(t, notice, "quota unavailable")

	retry, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile)
	if !ok || retry.Request.TargetTemplateID == nil || *retry.Request.TargetTemplateID != "localhost" {
		t.Fatal("Next checks the profile again")
	}
	dashboard.ApplyProviderProfileSelection(retry.Generation, "claude-1", nil)
	if step := newWizard(dashboard).step; step != WizardStepProjectDirectory {
		t.Fatalf("step %v, want ProjectDirectory", step)
	}
}

// wzProvider fails t unless the new-session wizard's selected provider is
// want (nil for none).
func wzProvider(t testing.TB, dashboard *DashboardState, want core.QuotaProvider) {
	t.Helper()
	if got := newWizard(dashboard).selectedProvider(dashboard); !wzEqual(got, want) {
		t.Fatalf("provider %v, want %v", got, want)
	}
}

func TestNewSessionProfileStepReconcilesWhenProviderDiscoveryCompletes(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	readyOpenNewWizard(dashboard)
	// Simulate having opened while Codex provider discovery was still
	// resolving: only the temporary "(resolving)" group is in
	// expandedProviders, while discovery has now settled to OpenAI.
	resolving := core.QuotaProviderOther{Value: "Codex", Placeholder: core.QuotaProviderResolving}
	if mode, ok := dashboard.mode.(ModeNew); ok {
		mode.expandedProviders = map[core.QuotaProvider]struct{}{resolving: {}}
		mode.focusedProvider = nil
	}
	terminal := newWizardsTerminal(120, 30)
	terminal.draw(dashboard)
	rendered := strings.Join(terminal.lines(), "\n")
	wzContains(t, rendered, "▾ OPENAI")
	wzContains(t, rendered, "codex-1")
	if !newWizard(dashboard).ProfileAdvanceEnabled(dashboard) {
		t.Fatal("the reconciled picker can advance")
	}

	// An expanded resolving group also stays open when a different
	// provider's profile is selected; discovery must reconcile every
	// expanded group.
	originalProfile := newWizard(dashboard).profile
	if mode, ok := dashboard.mode.(ModeNew); ok {
		mode.setProfileChoice(profileChoiceProfile("claude-1"))
	}
	terminal.draw(dashboard)
	rendered = strings.Join(terminal.lines(), "\n")
	wzContains(t, rendered, "▾ OPENAI")
	if mode, ok := dashboard.mode.(ModeNew); ok {
		mode.setProfileChoice(originalProfile)
	}

	// A stale focused "(resolving)" header clears back to the selected
	// profile instead of leaving Next disabled or swallowing Enter.
	if mode, ok := dashboard.mode.(ModeNew); ok {
		mode.focusedProvider = resolving
		clear(mode.expandedProviders)
	}
	terminal.draw(dashboard)
	rendered = strings.Join(terminal.lines(), "\n")
	wzContains(t, rendered, "▸ OPENAI")
	if got := newWizard(dashboard).effectiveExpandedProviders(dashboard); len(got) != 0 {
		t.Fatalf("effective expanded providers %v, want none", got)
	}
	if id, ok := newWizard(dashboard).selectedProfileID(dashboard); !ok || id != "codex-1" {
		t.Fatalf("selected profile %q (%t), want codex-1", id, ok)
	}
	if !newWizard(dashboard).ProfileAdvanceEnabled(dashboard) {
		t.Fatal("a stale provider header must not disable Next")
	}
	readyKey(dashboard, key(tea.KeyEnter))
	if step := newWizard(dashboard).step; step != WizardStepTarget {
		t.Fatalf("step %v, want Target", step)
	}
}

// newSessionProfileStepShowsWeeklyAndFiveHourPercentages: the profile step
// reports quota as two percentages remaining, one per window, in their own
// columns and with no reset countdown.
func newSessionProfileStepShowsWeeklyAndFiveHourPercentages(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	dashboard.quotas = map[string]wiretypes.ProfileQuota{
		"claude-1": {
			ProfileID: "claude-1",
			Harness:   core.HarnessKindClaude,
			Windows: []wiretypes.QuotaWindow{
				{
					Label:                "Week",
					RemainingPercent:     wzPtr(uint8(63)),
					Resets:               wzPtr("09:00 Aug 20"),
					ResetsAtEpochSeconds: wzPtr(int64(604_800)),
				},
				{
					Label:                "5H",
					RemainingPercent:     wzPtr(uint8(40)),
					Resets:               wzPtr("14:00 Aug 13"),
					ResetsAtEpochSeconds: wzPtr(int64(14_400)),
				},
			},
			RefreshedAtEpochSeconds: 0,
		},
	}
	dashboard.beginNew()
	// runningSession opens on the collapsed OPENAI header; move up to
	// ANTHROPIC and expand it so claude-1's quota columns are shown.
	readyKey(dashboard, key(tea.KeyUp))
	readyKey(dashboard, key(tea.KeyRight))
	lines := capturedDrawn(dashboard, 120, 30)

	headingIndex := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "PROFILE") })
	if headingIndex < 0 {
		t.Fatalf("missing profile heading in %q", lines)
	}
	headings := lines[headingIndex]
	wzContains(t, lines[headingIndex+1], "▾ ANTHROPIC")
	claude := lines[headingIndex+2]
	wzContains(t, claude, "claude-1")
	wzSameColumn(t, cellColumn(claude, "63%"), cellColumn(headings, "WEEKLY"), claude)
	wzSameColumn(t, cellColumn(claude, "40%"), cellColumn(headings, "5H"), claude)
	wzNotContains(t, claude, "09:00 Aug 20")
	wzNotContains(t, claude, "resets")
}

func TestRawLocalhostUsesLocalProjectHistory(t *testing.T) {
	configuration := config()
	configuration.Profiles = map[string]core.HarnessProfile{"kimi": wzKimiProfile()}
	configuration.Targets = map[string]core.TargetTemplate{"localhost": core.TargetTemplateLocalBare{}}
	state := core.NewStateState()
	state.RememberProjectDirectory("local", "/home/me/project")
	dashboard := wzNewDashboard(configuration, state)

	readyOpenNewWizard(dashboard)
	terminal := newWizardsTerminal(140, 28)
	terminal.draw(dashboard)
	// Both single-choice selectors were skipped when the wizard opened.
	mode, ok := dashboard.mode.(ModeNew)
	if !ok {
		t.Fatal("expected local project directory step")
	}
	if directory := mode.projectDirectory.String(); directory != "/home/me/project" {
		t.Fatalf("directory %q, want /home/me/project", directory)
	}
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionValidateProjectDirectory{
		TargetTemplateID: "localhost",
		Directory:        "/home/me/project",
	})
	dashboard.ApplyResolvedProjectDirectory(dashboard.PathInputContext(), "/home/me/project", "/home/me/project",
		core.ManagedWorktreeOptions{Available: true, DefaultCreate: true}, nil, nil)
	check, ok := dashboard.TakePrerequisiteCheck()
	if !ok {
		t.Fatal("the resolved directory starts the creation check")
	}
	wzAction(t, check, DashboardActionCreateSession{
		RememberContainerSize: false,
		CreateManagedWorktree: wzPtr(true),
		WorkspaceID:           core.DefaultWorkspaceID,
		ProfileID:             "kimi",
		Subagents:             wzPtr(wzPolicyNone),
		BundleID:              core.RawProjectContextID("/home/me/project"),
		ProjectDirectory:      wzPtr("/home/me/project"),
		TargetTemplateID:      "localhost",
		AdditionalMounts:      []core.AdditionalMount{},
	})
}

// dashboardAtMountEditor walks the new-session wizard as far as an open
// mount editor with the source already typed and the destination filled in.
func dashboardAtMountEditor(source string) *DashboardState {
	dashboard := wzNewDashboard(config(), core.NewStateState())
	dashboard.quotaProviders.settle()
	readyOpenNewWizard(dashboard)
	// Move to the collapsed OPENAI provider, expand it, select codex-1, and
	// advance.
	readyKey(dashboard, key(tea.KeyDown))
	readyKey(dashboard, key(tea.KeyRight))
	readyKey(dashboard, key(tea.KeyDown))
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, wzBackTab())
	readyKey(dashboard, key(tea.KeyEnter))
	typeSource(dashboard, source)
	// Enter on the source fills the default destination and moves on.
	readyKey(dashboard, key(tea.KeyEnter))
	return dashboard
}

// askPath attaches the entry of an open directory editor and returns the
// context its path check was asked under.
func askPath(t testing.TB, dashboard *DashboardState) string {
	t.Helper()
	if action := dashboard.activateWizardControl(dashboard.openWizard(), WizardControlAdd); !isValidateMountSource(action) {
		t.Fatalf("path check %s", wzDebug(action))
	}
	return dashboard.PathInputContext()
}

// wzBackTab is crossterm's BackTab: Bubble Tea reports Shift-Tab as Tab
// with Shift held.
func wzBackTab() tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}
}

func newWizardFocus(dashboard *DashboardState) (WizardControl, bool) {
	return newWizard(dashboard).form.Focused()
}

func wizardMounts(dashboard *DashboardState) *MountWizard {
	return &newWizard(dashboard).mounts
}

// chooseMountAccess opens the focused access combobox, moves down steps
// choices, and accepts.
func chooseMountAccess(t testing.TB, dashboard *DashboardState, steps int) {
	t.Helper()
	readyKey(dashboard, key(tea.KeyEnter))
	if !wizardMounts(dashboard).accessCombo.IsOpen(WizardControlMountAccess) {
		t.Fatal("Enter opens the access combobox")
	}
	for range steps {
		readyKey(dashboard, key(tea.KeyDown))
	}
	readyKey(dashboard, key(tea.KeyEnter))
	if _, open := wizardMounts(dashboard).accessCombo.OpenID(); open {
		t.Fatal("Enter accepts and closes the access combobox")
	}
}

// standardLocalTargetsConfig is the fixture's targets plus the other
// standard local ones that Config.WithLocalTargets supplies on Linux:
// `localhost`, `podman` and `docker`.
func standardLocalTargetsConfig() core.Config {
	configuration := config()
	podman, ok := configuration.Targets["podman"].(core.TargetTemplateLocalPodman)
	if !ok {
		panic("the fixture's podman target is a Podman container")
	}
	configuration.Targets["localhost"] = core.TargetTemplateLocalBare{}
	configuration.Targets["docker"] = core.TargetTemplateLocalDocker{ContainerTemplate: podman.ContainerTemplate}
	// As Config.WithLocalTargets supplies them, not as the user wrote.
	configuration.DefaultTargets = map[string]struct{}{"localhost": {}, "podman": {}, "docker": {}}
	return configuration
}

// bareSshTarget is a bare SSH target, which has no size to set.
func bareSshTarget() core.TargetTemplate {
	return core.TargetTemplateSshBare{
		SSH:             core.SshConnection{Host: "builder.example.com"},
		Permissions:     core.PermissionModeGuardian,
		WorkspacePrefix: ".local/share/hel/workspaces",
	}
}

// answerTargetChecks answers the availability check a wizard asks for when
// it opens: the engines of the targets in uninstalled were never installed
// here, and everything else is there.
func answerTargetChecks(dashboard *DashboardState, uninstalled []string) {
	answerAvailability(dashboard, func(dashboard *DashboardState) wiretypes.RuntimeAvailability {
		return availabilityAnswer(dashboard, uninstalled, nil)
	})
}

// pressBack activates the open wizard's Back button from the keyboard: Tab
// from Cancel, which comes just before it, then Enter.
func pressBack(t testing.TB, dashboard *DashboardState) DashboardAction {
	t.Helper()
	switch mode := dashboard.mode.(type) {
	case ModeNew:
		mode.form.Focus(WizardControlCancel)
	case ModeResume:
		mode.form.Focus(WizardControlCancel)
	default:
		t.Fatalf("expected a wizard, got %T", mode)
	}
	dashboard.HandleKey(key(tea.KeyTab))
	var focused *WizardControl
	switch mode := dashboard.mode.(type) {
	case ModeNew:
		if control, ok := mode.form.Focused(); ok {
			focused = &control
		}
	case ModeResume:
		if control, ok := mode.form.Focused(); ok {
			focused = &control
		}
	default:
	}
	if focused == nil || *focused != WizardControlBack {
		t.Fatalf("Tab from Cancel focuses Back, got %v", focused)
	}
	return dashboard.HandleKey(key(tea.KeyEnter))
}

func newWizard(dashboard *DashboardState) *NewWizard {
	mode, ok := dashboard.mode.(ModeNew)
	if !ok {
		panic("expected the new-session wizard")
	}
	return mode.NewWizard
}

func TestASourceThatCannotHoldTheOverlaySkipsCopyOnWrite(t *testing.T) {
	dashboard := dashboardAtMountEditor("/nfs/share")

	// Choose copy-on-write before the host reports the filesystem.
	readyKey(dashboard, key(tea.KeyTab))
	chooseMountAccess(t, dashboard, 1)
	if access := wizardMounts(dashboard).access; access != core.MountAccessCow {
		t.Fatalf("access %v, want cow", access)
	}
	for range 3 {
		readyKey(dashboard, key(tea.KeyTab))
	}
	readyKey(dashboard, key(tea.KeyEnter))
	dashboard.ApplyMountSourceValidation("/nfs/share", wzPtr("nfs (network filesystem)"), nil)
	if mounts := wizardMounts(dashboard).mounts; !wzEqual(mounts, []core.AdditionalMount{{
		Source:      "/nfs/share",
		Destination: "/mnt/share",
		Access:      core.MountAccessRo,
	}}) {
		t.Fatalf("mounts %+v", mounts)
	}

	// Reopen the entry: read-only and read-write remain, copy-on-write does
	// not.
	readyKey(dashboard, key(tea.KeyEnter))
	if access := wizardMounts(dashboard).access; access != core.MountAccessRo {
		t.Fatalf("access %v, want ro", access)
	}
	if reason, ok := wizardMounts(dashboard).overlayUnavailable(); !ok || reason != "nfs (network filesystem)" {
		t.Fatalf("overlay unavailable %q (%t)", reason, ok)
	}
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyTab))
	if focused, ok := newWizardFocus(dashboard); !ok || focused != WizardControlMountAccess {
		t.Fatalf("focus %v (%t), want MountAccess", focused, ok)
	}
	if choices := wizardMounts(dashboard).accessChoices(); !slices.Equal(choices, []core.MountAccess{core.MountAccessRo, core.MountAccessRw}) {
		t.Fatalf("choices %v, want ro and rw", choices)
	}
	chooseMountAccess(t, dashboard, 1)
	if access := wizardMounts(dashboard).access; access != core.MountAccessRw {
		t.Fatalf("access %v, want rw", access)
	}

	// The open list offers only the two usable modes.
	readyKey(dashboard, key(tea.KeyEnter))
	terminal := newWizardsTerminal(120, 30)
	terminal.draw(dashboard)
	rendered := wzBufferSymbols(terminal.buffer)
	wzContains(t, rendered, "rw · writes reach the host directory")
	wzContains(t, rendered, "ro · read-only")
	wzContains(t, rendered, "nfs (network filesystem)")
	wzNotContains(t, rendered, "cow ·")

	// Escape closes only the list; the changed mode is an unsaved edit, so
	// leaving the editor then asks before discarding it.
	readyKey(dashboard, key(tea.KeyEscape))
	if _, open := wizardMounts(dashboard).accessCombo.OpenID(); open {
		t.Fatal("Escape closes the list")
	}
	if mode, ok := dashboard.mode.(ModeNew); !ok || mode.step != WizardStepMounts {
		t.Fatal("Escape keeps the mount editor")
	}
	readyKey(dashboard, key(tea.KeyEscape))
	if !dashboard.dialogConfirmationOpen() {
		t.Fatal("leaving with an unsaved edit asks first")
	}
}

// Hard-won: 6c5ea1b36: default destinations were joined with `\` on Windows (`/mnt\cache`).
func TestRecentMountEntryUsesAddValidationAndReturnsToReview(t *testing.T) {
	dashboard := dashboardAtMountEditor("")
	terminal := newWizardsTerminal(120, 30)
	terminal.draw(dashboard)
	wzNotContains(t, strings.Join(terminal.lines(), "\n"), "Recent on this host:")
	setWizardMountHistory(dashboard, "/opt/cache")
	terminal.draw(dashboard)
	newWizard(dashboard).form.Focus(WizardControlMountHistory)
	if action := readyKey(dashboard, key(tea.KeyEnter)); !isValidateMountSource(action) {
		t.Fatalf("action %s, want a mount source validation", wzDebug(action))
	}
	if source := wizardMounts(dashboard).source.String(); source != "/opt/cache" {
		t.Fatalf("source %q, want /opt/cache", source)
	}
	if destination := wizardMounts(dashboard).destination.String(); destination != "/mnt/cache" {
		t.Fatalf("destination %q, want /mnt/cache", destination)
	}
	dashboard.ApplyMountSourceValidation("/opt/cache", nil, nil)
	if mode, ok := dashboard.mode.(ModeNew); !ok || mode.step != WizardStepReview {
		t.Fatal("the validated entry returns to the review")
	}
}

// setWizardMountHistory is the dashboard's stored recent sources for the open
// wizard's target host, as a history read delivers them.
func setWizardMountHistory(dashboard *DashboardState, sources ...string) {
	wizard := dashboard.openWizard()
	host, ok := core.MountHistoryHost(dashboard.config.Get().Targets[wizard.TargetID(dashboard)])
	if !ok {
		panic("the open wizard's target keeps no mount history")
	}
	dashboard.ApplyMountHistory(map[string][]string{host: sources})
}

func isValidateMountSource(action DashboardAction) bool {
	_, ok := action.(DashboardActionValidateMountSource)
	return ok
}

func TestRecentMountListFiltersAttachedSourcesAndScrolls(t *testing.T) {
	var history []string
	for n := range 8 {
		history = append(history, fmt.Sprintf("/opt/recent-%d", n))
	}
	mounts := newMountWizard()
	mounts.mounts = append(mounts.mounts, core.AdditionalMount{
		Source:      "/opt/recent-0",
		Destination: "/mnt/recent-0",
		Access:      core.MountAccessRo,
	})
	if available := mounts.availableHistory(history); len(available) != 7 || available[0] != "/opt/recent-1" {
		t.Fatalf("available history %q", available)
	}
	editing := 0
	mounts.editingMount = &editing
	if available := mounts.availableHistory(history); len(available) != 8 {
		t.Fatalf("available history %q, want all 8 while editing", available)
	}

	dashboard := dashboardAtMountEditor("")
	setWizardMountHistory(dashboard, history...)
	terminal := newWizardsTerminal(120, 30)
	terminal.draw(dashboard)
	newWizard(dashboard).form.Focus(WizardControlMountHistory)
	for range 7 {
		readyKey(dashboard, key(tea.KeyDown))
	}
	if selected := wizardMounts(dashboard).historySelected; selected != "/opt/recent-7" {
		t.Fatalf("history selection %q, want /opt/recent-7", selected)
	}
	terminal.draw(dashboard)
	lines := terminal.lines()
	captureRender(120, 30, lines)
	wzContains(t, strings.Join(lines, "\n"), "/opt/recent-7")
	small := newWizardsTerminal(60, 22)
	small.draw(dashboard)
	wzContains(t, strings.Join(small.lines(), "\n"), "/opt/recent-7")
}

// The recent sources a mount editor offers are the dashboard's history for
// the target's host as it is now, not a copy taken when the target was
// chosen: the wizard opens before its read of the stored history answers, and
// a later reload can replace the history. Fresh history shows at once and
// changes nothing the person did: what they typed, the mounts they added and
// the source the cursor is on.
func TestRecentMountSuggestionsFollowTheCurrentHistory(t *testing.T) {
	text := func(d *DashboardState) string {
		terminal := newWizardsTerminal(120, 30)
		terminal.draw(d)
		return strings.Join(terminal.lines(), "\n")
	}
	history := func(d *DashboardState, host string, sources ...string) {
		d.ApplyMountHistory(map[string][]string{host: sources})
	}
	// follow runs the same story on whichever wizard reached an open mount
	// editor on a target of host "local" before any history was stored.
	follow := func(t *testing.T, d *DashboardState, mountWizard func() *MountWizard) {
		t.Helper()
		wzNotContains(t, text(d), "Recent on this host:")
		history(d, "local", "/opt/a", "/opt/b", "/opt/c")
		wzContains(t, text(d), "/opt/a")

		// The person adds /opt/b, types an entry and moves to /opt/c, the
		// second row of the sources that are left.
		mounts := mountWizard()
		mounts.mounts = append(mounts.mounts, core.AdditionalMount{Source: "/opt/b", Destination: "/mnt/b", Access: core.MountAccessRo})
		mounts.source = chat.PathInputFromValue("/typed/source")
		mounts.destination = chat.PathInputFromValue("/typed/destination")
		d.openWizard().FormMut().Focus(WizardControlMountHistory)
		readyKey(d, key(tea.KeyDown))
		unchanged := func(when string) {
			t.Helper()
			mounts := mountWizard()
			if mounts.source.String() != "/typed/source" || mounts.destination.String() != "/typed/destination" ||
				len(mounts.mounts) != 1 || mounts.historySelected != "/opt/c" {
				t.Fatalf("%s: source %q, destination %q, %d mounts, cursor %q", when,
					mounts.source.String(), mounts.destination.String(), len(mounts.mounts), mounts.historySelected)
			}
		}
		unchanged("before fresh history")

		// A read answers with new rows ahead of the cursor, and /opt/b still
		// attached stays out of the list.
		history(d, "local", "/opt/n1", "/opt/a", "/opt/b", "/opt/c")
		unchanged("after a history read")
		if got := mounts.availableHistory(d.mountHistoryFor(d.openWizard().TargetID(d))); !slices.Equal(got, []string{"/opt/n1", "/opt/a", "/opt/c"}) {
			t.Fatalf("suggestions %q", got)
		}

		// A reload of the dashboard's state, as after a lifecycle operation.
		state := *d.state.Get()
		state.MountHistory = core.NewSnapshotMap[string, []string]()
		state.MountHistory.Insert("local", []string{"/opt/n2", "/opt/n1", "/opt/a", "/opt/b", "/opt/c"})
		d.SetState(state)
		unchanged("after a state reload")
		if got := mounts.availableHistory(d.mountHistoryFor(d.openWizard().TargetID(d))); !slices.Equal(got, []string{"/opt/n2", "/opt/n1", "/opt/a", "/opt/c"}) {
			t.Fatalf("suggestions %q after a state reload", got)
		}

		d.openWizard().FormMut().Focus(WizardControlMountHistory)
		if action := readyKey(d, key(tea.KeyEnter)); !isValidateMountSource(action) {
			t.Fatalf("action %s, want a mount source validation", wzDebug(action))
		}
		if source := mountWizard().source.String(); source != "/opt/c" {
			t.Fatalf("the cursor chose %q, want /opt/c", source)
		}
	}
	addDirectory := func(d *DashboardState) {
		d.openWizard().FormMut().Focus(WizardControlAdd)
		readyKey(d, key(tea.KeyEnter))
	}

	t.Run("new session whose target step passed before the history answered", func(t *testing.T) {
		d := dashboardAtMountEditor("")
		follow(t, d, func() *MountWizard { return wizardMounts(d) })
	})
	t.Run("resume", func(t *testing.T) {
		d := dashboardWithSession(stoppedSession())
		d.BeginResumeFor("session-1")
		readyKey(d, key(tea.KeyEnter))
		readyKey(d, key(tea.KeyEnter))
		if step := resumeWizard(d).step; step != WizardStepReview {
			t.Fatalf("step %v, want Review", step)
		}
		addDirectory(d)
		follow(t, d, func() *MountWizard { return &resumeWizard(d).mounts })
	})
	t.Run("switching target", func(t *testing.T) {
		configuration := config()
		configuration.Targets["box"] = core.TargetTemplateSshPodman{
			SSH:               core.SshConnection{Host: "box"},
			ContainerTemplate: *configuration.Targets["podman"].Container(),
		}
		d := wzNewDashboard(configuration, core.NewStateState())
		readyOpenNewWizard(d)
		readyKey(d, key(tea.KeyEnter))
		if step := newWizard(d).step; step != WizardStepTarget {
			t.Fatalf("step %v, want Target", step)
		}
		// Each host's history is what the dashboard holds for it when the
		// target step is left and while the editor is open.
		d.ApplyMountHistory(map[string][]string{"local": {"/opt/local"}, "box": {"/opt/box"}})
		for newWizard(d).target != "box" {
			before := newWizard(d).target
			readyKey(d, key(tea.KeyDown))
			if newWizard(d).target == before {
				t.Fatalf("the target stays %q", before)
			}
		}
		for step := newWizard(d).step; step != WizardStepReview; step = newWizard(d).step {
			readyKey(d, key(tea.KeyEnter))
		}
		addDirectory(d)
		suggestions := func() []string {
			return wizardMounts(d).availableHistory(d.mountHistoryFor(newWizard(d).target))
		}
		if got := suggestions(); !slices.Equal(got, []string{"/opt/box"}) {
			t.Fatalf("suggestions %q, want the box's", got)
		}
		d.ApplyMountHistory(map[string][]string{"local": {"/opt/local"}, "box": {"/opt/box", "/opt/box-new"}})
		if got := suggestions(); !slices.Equal(got, []string{"/opt/box", "/opt/box-new"}) {
			t.Fatalf("suggestions %q, want the box's current", got)
		}
		wzNotContains(t, text(d), "/opt/local")
	})
	t.Run("move", func(t *testing.T) {
		session := runningSession()
		session.HarnessKind = core.HarnessKindClaude
		session.LastProfile = "claude-1"
		d := dashboardWithSession(session)
		d.FocusSessions()
		wzAction(t, d.beginMove(), DashboardActionNone{})
		w := resumeWizard(d)
		w.picker.profile = ProfileChoice{}
		w.picker.focusedProvider = core.QuotaProviderOpenAI{}
		chooseMoveProvider(t, d)
		draw := drawMoveProvider(t, d)
		if _, ok := d.ApplyProviderProfileSelection(draw.Generation, "codex-2", nil).(DashboardActionMoveSession); !ok {
			t.Fatal("expected preparation")
		}
		addDirectory(d)
		follow(t, d, func() *MountWizard { return &resumeWizard(d).mounts })
	})
}

func TestRecentMountSingleClickSelectsAndDoubleClickValidates(t *testing.T) {
	dashboard := dashboardAtMountEditor("")
	advance := stopClickClock(dashboard)
	setWizardMountHistory(dashboard, "/opt/cache")
	terminal := newWizardsTerminal(120, 30)
	wzAction(t, clickProjectText(t, dashboard, terminal, "/opt/cache"), DashboardActionNone{})
	if !wizardMounts(dashboard).source.IsEmpty() {
		t.Fatal("a single click only selects")
	}
	// A second click past the interval is another single click, and the one
	// after it, at the interval's end, completes a double click.
	advance(chat.DoubleClickInterval + time.Millisecond)
	wzAction(t, clickProjectText(t, dashboard, terminal, "/opt/cache"), DashboardActionNone{})
	advance(chat.DoubleClickInterval)
	if action := clickProjectText(t, dashboard, terminal, "/opt/cache"); !isValidateMountSource(action) {
		t.Fatalf("action %s, want a mount source validation", wzDebug(action))
	}
}

func TestRecentMountEntryWorksInMoveWizard(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.BeginResumeFor("session-1")
	wizard := resumeWizard(dashboard)
	wizard.step = WizardStepMounts
	setWizardMountHistory(dashboard, "/opt/cache")
	terminal := newWizardsTerminal(120, 30)
	terminal.draw(dashboard)
	resumeWizard(dashboard).form.Focus(WizardControlMountHistory)
	if action := readyKey(dashboard, key(tea.KeyEnter)); !isValidateMountSource(action) {
		t.Fatalf("action %s, want a mount source validation", wzDebug(action))
	}
	dashboard.ApplyMountSourceValidation("/opt/cache", nil, nil)
	if mode, ok := dashboard.mode.(ModeResume); !ok || mode.step != WizardStepReview {
		t.Fatal("the validated entry returns to the review")
	}
}

func TestFailedSubmitPreflightReopensTheInvalidMount(t *testing.T) {
	dashboard := dashboardAtMountEditor("/opt/cache")
	readyKey(dashboard, key(tea.KeyEnter))
	dashboard.ApplyMountSourceValidation("/opt/cache", nil, nil)
	if check, _ := dashboard.TakePrerequisiteCheck(); !isValidateSessionMounts(check) {
		t.Fatalf("check %s, want a session mount validation", wzDebug(check))
	}

	dashboard.ApplySessionMountPreflightFailure("/opt/cache",
		"source path /opt/cache does not exist or is not a directory")

	mode, ok := dashboard.mode.(ModeNew)
	if !ok {
		t.Fatal("preflight failure should keep the new-session dialog open")
	}
	if mode.step != WizardStepMounts {
		t.Fatalf("step %v, want Mounts", mode.step)
	}
	if source := mode.mounts.source.String(); source != "/opt/cache" {
		t.Fatalf("source %q, want /opt/cache", source)
	}
	if mode.mounts.error == nil || *mode.mounts.error != "source path /opt/cache does not exist or is not a directory" {
		t.Fatalf("error %v", mode.mounts.error)
	}

	// The failed check is over, so correcting the directory starts a new one
	// instead of leaving the review waiting.
	dashboard.ApplyMountSourceValidation("/opt/cache", nil, nil)
	if check, _ := dashboard.TakePrerequisiteCheck(); !isValidateSessionMounts(check) {
		t.Fatalf("check %s, want a session mount validation", wzDebug(check))
	}
}

func isValidateSessionMounts(action DashboardAction) bool {
	_, ok := action.(DashboardActionValidateSessionMounts)
	return ok
}

func directoryCompletionListsEveryCandidateAndSelectsWithKeys(t *testing.T) {
	dashboard := wzNewDashboard(config(), core.NewStateState())
	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, wzBackTab())
	readyKey(dashboard, key(tea.KeyEnter))
	typeSource(dashboard, "/opt/")
	var candidates []string
	for index := range 12 {
		candidates = append(candidates, fmt.Sprintf("/opt/directory-%d/", index))
	}
	if _, ok := readyKey(dashboard, wizardsCtrlSpace()).(DashboardActionCompletePath); !ok {
		t.Fatal("no completion")
	}
	dashboard.ApplyPathCompletions(dashboard.PathInputContext(), "/opt/", core.PathCompletion{
		Candidates: slices.Clone(candidates),
	}, nil)

	// The popup scrolls, so every candidate the host sent is kept.
	if completions := newWizard(dashboard).mounts.source.Completions(); len(completions) != len(candidates) {
		t.Fatalf("completions %q, want all %d", completions, len(candidates))
	}
	rendered := strings.Join(capturedDrawn(dashboard, 100, 30), "\n")
	wzContains(t, rendered, " matches ")
	wzContains(t, rendered, "/opt/directory-0/")

	readyKey(dashboard, key(tea.KeyDown))
	readyKey(dashboard, key(tea.KeyEnter))
	wizard := newWizard(dashboard)
	if source := wizard.mounts.source.String(); source != "/opt/directory-1/" {
		t.Fatalf("source %q, want /opt/directory-1/", source)
	}
	if wizard.mounts.source.IsCompleting() {
		t.Fatal("Enter accepts the completion")
	}

	rendered = strings.Join(capturedDrawn(dashboard, 100, 30), "\n")
	wzContains(t, rendered, "Add directory")
	wzContains(t, rendered, "Cancel")
}

func TestResumeKeepsTheWorkspaceWhereItsDialogWasOpened(t *testing.T) {
	workspaceA := core.DefaultWorkspaceID
	workspaceB := "workspace-b"
	dashboard := dashboardWithSession(stoppedSession())
	openResumeWizard(dashboard)
	dashboard.SetActiveWorkspace(&workspaceB)

	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	preflight, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionPreflightResumeRepositories)
	if !ok {
		t.Fatal("resume should retain its captured workspace")
	}
	if launch, ok := preflight.Launch.(DashboardActionResumeSession); !ok || launch.WorkspaceID != workspaceA {
		t.Fatalf("launch %s, want a resume in %s", wzDebug(preflight.Launch), workspaceA)
	}
}

func TestResumeRefusesATargetTheSessionCannotUseAndSaysWhy(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.config.Mut().Targets["bare"] = core.TargetTemplateLocalBare{}

	openResumeWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyUp))
	if target := resumeWizard(dashboard).target; target != "bare" {
		t.Fatalf("target %q, want bare", target)
	}

	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{})

	if step := resumeWizard(dashboard).step; step != WizardStepTarget {
		t.Fatalf("step %v, want Target", step)
	}
	notice, _ := dashboard.notices.Current()
	wzContains(t, notice, "came from GitHub")
}

func resumeWizard(dashboard *DashboardState) *ResumeWizard {
	mode, ok := dashboard.mode.(ModeResume)
	if !ok {
		panic("expected resume wizard")
	}
	return mode.ResumeWizard
}

func openMoveReview(t testing.TB, dashboard *DashboardState) uint64 {
	t.Helper()
	dashboard.FocusSessions()
	wzAction(t, dashboard.beginMove(), DashboardActionNone{})
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{},
		"profile selection advances to the move target")
	move, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionMoveSession)
	if !ok || move.PreparationRequestID == nil {
		t.Fatal("entering move review should request preparation")
	}
	if !resumeWizard(dashboard).preparing {
		t.Fatal("the review is preparing")
	}
	if step := resumeWizard(dashboard).step; step != WizardStepReview {
		t.Fatalf("step %v, want Review", step)
	}
	return *move.PreparationRequestID
}

func movePreparation() core.MovePreparation {
	// The standard test session has a legacy Native policy. A fresh Move
	// submits the three unchecked boxes as no delegation.
	return core.MovePreparation{
		SkipKeepSizes:     []core.SkipKeepSize{},
		InPlace:           false,
		StopsSubagents:    true,
		SourceUnavailable: false,
		Selection: core.MoveSelection{
			Subagents:        wzPtr(wzPolicyNone),
			SkipKeepPaths:    []string{},
			SessionID:        "session-1",
			ProfileID:        wzPtr("codex-1"),
			TargetTemplateID: wzPtr("podman"),
			AdditionalMounts: &[]core.AdditionalMount{},
		},
		SizedByDestinationDefault: false,
		SourceProfileID:           "codex-1",
		SourceTargetTemplateID:    "podman",
		CrossHarness:              false,
		Active:                    true,
		QueuedCommands:            []core.MaterializedQueuedPrompt{},
		Fingerprint:               "fingerprint",
		OperationID:               "move-1",
	}
}

func rawConversionPreview() core.RawConversionPreview {
	return core.RawConversionPreview{
		Checkout:             "/work/repo",
		Destination:          "/workspace/repo",
		Branch:               wzPtr("mj/session-1"),
		FetchURL:             "https://github.com/example/repo.git",
		PushURLs:             []string{"https://github.com/example/repo.git"},
		DefaultBranch:        "main",
		UnpushedCommits:      2,
		StagedFiles:          1,
		UnstagedFiles:        1,
		UntrackedFiles:       3,
		UntrackedBytes:       2_621_440,
		HostCheckoutRetained: true,
	}
}

// wzModalText is the body of the modal whose title contains title, its rows
// joined and their whitespace runs collapsed to single spaces, so a sentence
// the modal wraps reads as one.
func wzModalText(lines []string, title string) string {
	var body []string
	left, right := -1, -1
	for _, line := range lines {
		cells := []rune(line)
		if left < 0 {
			at := strings.Index(line, title)
			if at < 0 {
				continue
			}
			left = len([]rune(line[:strings.LastIndex(line[:at], "╭")]))
			right = left + slices.Index(cells[left:], '╮')
			continue
		}
		if right >= len(cells) || cells[left] == '╰' {
			break
		}
		body = append(body, string(cells[left+1:right]))
	}
	return wzSpacedText(body)
}

// wzSpacedText is the lines joined and their whitespace runs collapsed to
// single spaces.
func wzSpacedText(lines []string) string {
	return strings.Join(strings.Fields(strings.Join(lines, " ")), " ")
}

func TestMoveReviewLiveResize(t *testing.T) {
	dashboard, _ := dashboardWithOneSubagent()
	requestID := openMoveReview(t, dashboard)
	preparation := movePreparation()
	preparation.ContainerResize = true
	preparation.Active = false
	preparation.StopsSubagents = false
	preparation.Selection.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 6, MemoryBytes: 12 << 30}
	if !dashboard.ApplyMovePreparation(requestID, preparation) {
		t.Fatal("the preparation applies")
	}
	terminal := newWizardsTerminal(200, 44)
	terminal.draw(dashboard)
	review := wzSpacedText(terminal.lines())
	wzContains(t, review, "Resize the container without restarting the session.")
	wzNotContains(t, review, "will be interrupted")
	wzNotContains(t, review, "harness and profile are replaced")
}

// A Move stops the parent's sub-agents as a suspend does. The review counts
// only the ones still at their task; idle ones have handed back and are not
// mentioned. An in-place Move that keeps its children says nothing.
// Hard-won: 63ed79ef: Move review counted idle children as needing suspension
func TestMoveReviewCountsOnlyWorkingSubagents(t *testing.T) {
	reviewWith := func(working, stopsSubagents bool) string {
		dashboard, _ := dashboardWithOneSubagent()
		if working {
			setWorking(dashboard, "child-session")
		}
		requestID := openMoveReview(t, dashboard)
		preparation := movePreparation()
		preparation.InPlace = !stopsSubagents
		preparation.StopsSubagents = stopsSubagents
		if !dashboard.ApplyMovePreparation(requestID, preparation) {
			t.Fatal("the preparation applies")
		}
		terminal := newWizardsTerminal(200, 44)
		terminal.draw(dashboard)
		return wzSpacedText(terminal.lines())
	}
	idle := reviewWith(false, true)
	wzNotContains(t, idle, "will be stopped")
	working := reviewWith(true, true)
	wzContains(t, working, "1 working sub-agent will be stopped; the session is told which when it resumes.")
	kept := reviewWith(true, false)
	wzNotContains(t, kept, "will be stopped")
	wzContains(t, kept, "Only the harness and profile are replaced")
}

// wzSnapshotMode is what Rust's `dashboard.mode.clone()` keeps for a later
// comparison: the wizards are copied, so a later edit of the open one does
// not change the snapshot.
func wzSnapshotMode(mode Mode) Mode {
	switch mode := mode.(type) {
	case ModeResume:
		snapshot := *mode.ResumeWizard
		return ModeResume{&snapshot}
	case ModeNew:
		snapshot := *mode.NewWizard
		return ModeNew{&snapshot}
	default:
	}
	return mode
}

// wzModeEqual is Rust's PartialEq for Mode: the wizards compare every field
// but their forms.
func wzModeEqual(a, b Mode) bool {
	switch a := a.(type) {
	case ModeResume:
		other, ok := b.(ModeResume)
		return ok && a.equal(other.ResumeWizard)
	case ModeNew:
		other, ok := b.(ModeNew)
		return ok && a.equal(other.NewWizard)
	default:
	}
	return wzEqual(a, b)
}

func wzResumeLaunchFixture() DashboardActionResumeSession {
	return DashboardActionResumeSession{
		WorkspaceID:      core.DefaultWorkspaceID,
		SessionID:        "session-1",
		ProfileID:        "codex-1",
		TargetTemplateID: "podman",
		AdditionalMounts: &[]core.AdditionalMount{},
		DiscardQueue:     false,
	}
}

// The resume preflight answers "this moves your checkout" before anything
// is stopped. Nothing may launch until the person says yes, and cancelling
// has to leave the wizard exactly where it was.
func TestARawConversionResumeLaunchesOnlyAfterItIsConfirmed(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	openResumeWizard(dashboard)
	before := wzSnapshotMode(dashboard.mode)
	launch := wzResumeLaunchFixture()
	receipt := resumeReceipt()

	dashboard.ShowRawConversionConfirmation(launch, receipt, rawConversionPreview())
	terminal := newWizardsTerminal(200, 44)
	terminal.draw(dashboard)
	wzContains(t, wzSpacedText(terminal.lines()), "2 commits not on https://github.com/example/repo.git travel")

	// Cancel is focused first and returns to the wizard without launching.
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{})
	if !wzModeEqual(dashboard.mode, before) {
		t.Fatalf("Cancel must restore the wizard, mode %T", dashboard.mode)
	}

	dashboard.ShowRawConversionConfirmation(launch, receipt, rawConversionPreview())
	wzAction(t, readyKey(dashboard, key(tea.KeyTab)), DashboardActionNone{})
	confirmed := readyKey(dashboard, key(tea.KeyEnter))
	wzAction(t, confirmed, DashboardActionConfirmRawConversion{Launch: launch, Receipt: receipt})
}

// Both dialogs that turn a local checkout into a container workspace say which
// uncommitted work travels, and where untracked files end up.
// Hard-won: #2570: the dialogs said that untracked files are copied into the container
func TestGoldenRawConversion(t *testing.T) {
	move := func(kept bool) func(*testing.T) {
		return func(t *testing.T) {
			dashboard := dashboardWithSession(runningSession())
			requestID := openMoveReview(t, dashboard)
			preparation, conversion := movePreparation(), rawConversionPreview()
			conversion.HostCheckoutRetained = kept
			if !kept {
				conversion.StagedFiles, conversion.UnstagedFiles, conversion.UntrackedFiles = 0, 0, 1
			}
			preparation.Conversion = &conversion
			if !dashboard.ApplyMovePreparation(requestID, preparation) {
				t.Fatal("the preparation applies")
			}
			capturedDrawn(dashboard, 100, 44)
		}
	}
	wzCaptureGolden(t, "raw-conversion", []wzScenario{
		{"resume_a_raw_checkout_into_a_container", func(*testing.T) {
			dashboard := dashboardWithSession(stoppedSession())
			openResumeWizard(dashboard)
			dashboard.ShowRawConversionConfirmation(wzResumeLaunchFixture(), resumeReceipt(), rawConversionPreview())
			capturedDrawn(dashboard, 100, 44)
		}},
		{"move_a_raw_checkout_into_a_container", move(true)},
		{"move_a_managed_checkout_into_a_container", move(false)},
	})
}

// Hard-won: 16e952f7: same-harness resumes incorrectly displayed a Lossy warning
func TestResumeProfileStepMarksCrossHarnessProfilesAsLossy(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	openResumeWizard(dashboard)
	terminal := newWizardsTerminal(120, 24)
	terminal.draw(dashboard)
	rendered := wzBufferSymbols(terminal.buffer)

	wzContains(t, rendered, "(lossy: text-only transcript)")
	wzContains(t, rendered, "Resume · 1/3")
	// I1-6: the session's own profile is selected, and a same-harness
	// resume continues the native conversation, so it carries no loss
	// warning.
	wzContains(t, rendered, "Same agent: the conversation continues natively.")
	wzNotContains(t, rendered, "Lossy: text only")

	wizard := resumeWizard(dashboard)
	initial := wizard.Profile(dashboard)
	session, ok := dashboard.state.Get().Sessions.Get(wizard.sessionID)
	if !ok {
		t.Fatalf("no session %q", wizard.sessionID)
	}
	lossy := slices.IndexFunc(dashboard.resumeWizardProfiles(wizard), func(profile CompatibleProfile) bool {
		return profile.Kind != session.HarnessKind
	})
	if lossy < 0 {
		t.Fatal("the fixture offers a cross-harness profile")
	}
	resumeWizard(dashboard).SetProfile(dashboard, lossy)
	terminal.draw(dashboard)
	wzContains(t, wzBufferSymbols(terminal.buffer), "Lossy: text only; tool calls + reasoning dropped.")
	resumeWizard(dashboard).SetProfile(dashboard, initial)

	readyKey(dashboard, key(tea.KeyEnter))
	terminal.draw(dashboard)
	wzContains(t, wzBufferSymbols(terminal.buffer), "Resume · 2/3")

	readyKey(dashboard, key(tea.KeyEnter))
	terminal.draw(dashboard)
	wzContains(t, wzBufferSymbols(terminal.buffer), "Resume · 3/3")
}

// pressArchiveRestore opens the restore wizard for wikiID, walks it to the
// review, and presses its Restore button.
func pressArchiveRestore(t testing.TB, dashboard *DashboardState, wikiID string) DashboardAction {
	t.Helper()
	wzAction(t, dashboard.beginArchiveRestore(wikiID, "Pomegranate work", nil, nil), DashboardActionNone{})
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	mode, ok := dashboard.mode.(ModeResume)
	if !ok {
		t.Fatalf("expected the restore wizard, got %T", dashboard.mode)
	}
	if mode.step != WizardStepReview {
		t.Fatalf("step %v, want Review", mode.step)
	}
	return readyKey(dashboard, key(tea.KeyEnter))
}

func restores(action DashboardAction, expected string) bool {
	restore, ok := action.(DashboardActionRestoreArchivedSession)
	return ok && restore.WikiID == expected
}

// wzInDashboard fails t unless no dialog is open.
func wzInDashboard(t testing.TB, dashboard *DashboardState) {
	t.Helper()
	if _, ok := dashboard.mode.(ModeDashboard); !ok {
		t.Fatalf("mode %T, want the dashboard", dashboard.mode)
	}
}

// wzNotice fails t unless the current notice is want.
func wzNotice(t testing.TB, dashboard *DashboardState, want string) {
	t.Helper()
	if notice, ok := dashboard.Notice(); !ok || notice != want {
		t.Fatalf("notice %q (%t), want %q", notice, ok, want)
	}
}

// Restore on a restore's review closes the wizard, as a live resume does
// once its launch starts. The restore used to leave the review open, and a
// second press restored the archive a second time.
// Hard-won: 9332aae3: successful restore left its review open and allowed a second restore
func TestRestoringAnArchiveClosesTheWizardWhenRestoreIsPressed(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	action := pressArchiveRestore(t, dashboard, "wiki-1")
	if !restores(action, "wiki-1") {
		t.Fatalf("action %s", wzDebug(action))
	}
	wzInDashboard(t, dashboard)

	second := readyKey(dashboard, key(tea.KeyEnter))
	if _, ok := second.(DashboardActionRestoreArchivedSession); ok {
		t.Fatalf("a second restore: %s", wzDebug(second))
	}
}

// The daemon finds an archive's project when it restores it, so the review
// says that the default it shows is not final when some project sets a size.
func TestArchiveRestoreReviewSaysAProjectMaySetAnotherSize(t *testing.T) {
	for _, sized := range []bool{false, true} {
		configuration := config()
		if sized {
			for id, bundle := range configuration.Bundles {
				bundle.CPUs, bundle.Memory = wzPtr("16"), wzPtr("20g")
				configuration.Bundles[id] = bundle
			}
		}
		dashboard := wzNewDashboard(configuration, core.NewStateState())
		wzAction(t, dashboard.beginArchiveRestore("wiki-1", "Pomegranate work", nil, nil), DashboardActionNone{})
		readyKey(dashboard, key(tea.KeyEnter))
		readyKey(dashboard, key(tea.KeyEnter))
		screen := strings.Join(capturedDrawn(dashboard, 120, 30), "\n")
		words := strings.Join(strings.FieldsFunc(screen, func(r rune) bool { return r == ' ' || r == '│' || r == '\n' }), " ")
		wzContains(t, words, "4 CPU / 8.0G")
		if qualified := strings.Contains(words, "A project that sets its own size"); qualified != sized {
			t.Fatalf("says a project may set another size: %t, want %t:\n%s", qualified, sized, screen)
		}
	}
}

// Until a restore reports back, its archive cannot be restored again.
// Opening it is refused with a notice; other archives are not held up.
// Hard-won: 9332aae3: an archive could be restored again while its first restore was pending
func TestAnArchiveCannotBeRestoredAgainUntilItsRestoreReportsBack(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	first := pressArchiveRestore(t, dashboard, "wiki-1")
	if !restores(first, "wiki-1") {
		t.Fatalf("action %s", wzDebug(first))
	}

	wzAction(t, dashboard.beginArchiveRestore("wiki-1", "Pomegranate work", nil, nil), DashboardActionNone{})
	wzInDashboard(t, dashboard)
	wzNotice(t, dashboard, "Restore already started.")

	other := pressArchiveRestore(t, dashboard, "wiki-2")
	if !restores(other, "wiki-2") {
		t.Fatalf("action %s", wzDebug(other))
	}

	// The dashboard loop ends the restore when the daemon registers the new
	// session. After that the archive can be restored again.
	dashboard.FinishArchiveRestore(first)
	again := pressArchiveRestore(t, dashboard, "wiki-1")
	if !restores(again, "wiki-1") {
		t.Fatalf("action %s", wzDebug(again))
	}
}

// The review refuses Restore for an archive whose restore has already
// started, whatever started it, and keeps the draft on screen.
// Hard-won: 9332aae3: pressing Restore during an in-flight restore was accepted
func TestPressingRestoreAfterTheRestoreStartedReturnsNoAction(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.beginArchiveRestore("wiki-1", "Pomegranate work", nil, nil)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	if !dashboard.claimArchiveRestore("wiki-1") {
		t.Fatal("the restore can be claimed")
	}

	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{})
	if mode, ok := dashboard.mode.(ModeResume); !ok || mode.step != WizardStepReview {
		t.Fatalf("mode %T, want the restore review", dashboard.mode)
	}
	wzNotice(t, dashboard, "Restore already started.")
}

// A failed restore shows the launch-failure dialog over the dashboard, not
// over a restore review that could be pressed again. Its Retry sends the
// same restore once, and that retry holds the archive until it reports back.
// Hard-won: 9332aae3: restore failures were silent and could not be retried
func TestAFailedRestoreReportsTheFailureAndRetriesItOnce(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	restore := pressArchiveRestore(t, dashboard, "wiki-1")
	if !restores(restore, "wiki-1") {
		t.Fatalf("action %s", wzDebug(restore))
	}

	// What the dashboard loop does with the restore's failure report.
	dashboard.FinishArchiveRestore(restore)
	dashboard.ShowLaunchFailure("wiki restore failed", restore)
	terminal := newWizardsTerminal(90, 25)
	terminal.draw(dashboard)
	text := strings.Join(terminal.lines(), "\n")
	wzContains(t, text, "Launch failed")
	wzContains(t, text, "wiki restore failed")

	dashboard.HandleKey(key(tea.KeyRight))
	wzAction(t, dashboard.HandleKey(key(tea.KeyEnter)), restore)
	wzInDashboard(t, dashboard)
	wzAction(t, dashboard.beginArchiveRestore("wiki-1", "Pomegranate work", nil, nil), DashboardActionNone{})
	wzInDashboard(t, dashboard)

	dashboard.FinishArchiveRestore(restore)
	again := pressArchiveRestore(t, dashboard, "wiki-1")
	if !restores(again, "wiki-1") {
		t.Fatalf("action %s", wzDebug(again))
	}
}

// openSizedArchiveRestore opens the restore wizard for wiki-1 on its target
// step, with the CPU field focused.
func openSizedArchiveRestore(t testing.TB, configuration core.Config) *DashboardState {
	t.Helper()
	dashboard := wzNewDashboard(configuration, core.NewStateState())
	wzAction(t, dashboard.beginArchiveRestore("wiki-1", "Pomegranate work", nil, wzPtr("podman")), DashboardActionNone{})
	readyKey(dashboard, key(tea.KeyEnter))
	resumeWizard(dashboard).form.Focus(WizardControlResourceCpu)
	capturedDrawn(dashboard, 120, 30)
	return dashboard
}

// submitRestoreReview goes on from the target step and presses Restore.
func submitRestoreReview(t testing.TB, dashboard *DashboardState, mounts ...core.AdditionalMount) DashboardAction {
	t.Helper()
	readyKey(dashboard, key(tea.KeyEnter))
	wizard := resumeWizard(dashboard)
	if wizard.step != WizardStepReview {
		t.Fatalf("step %v, want Review", wizard.step)
	}
	wizard.mounts.mounts = append(wizard.mounts.mounts, mounts...)
	wizard.form.Focus(WizardControlSubmit)
	return readyKey(dashboard, key(tea.KeyEnter))
}

// A restore carries the size typed for it, and none when none was typed, so
// the daemon still picks the default. It starts a new session, so a size the
// daemon would refuse for one keeps the wizard on the target step.
func TestArchiveRestoreCarriesOnlyATypedSize(t *testing.T) {
	dashboard := openSizedArchiveRestore(t, config())
	restore, ok := submitRestoreReview(t, dashboard).(DashboardActionRestoreArchivedSession)
	if !ok || restore.ResourceAllocation != nil || len(restore.AdditionalMounts) != 0 {
		t.Fatalf("untouched restore %+v, want one without a size or directories", restore)
	}

	dashboard = openSizedArchiveRestore(t, config())
	readyKey(dashboard, key(tea.KeyBackspace))
	readyKey(dashboard, key('1'))
	wizard := resumeWizard(dashboard)
	if targetAdvanceEnabled(dashboard, wizard) || wizard.resourceAllocation != nil {
		t.Fatalf("a restore with 1 CPU can go on: %s", wzDebugAllocation(wizard.resourceAllocation))
	}
	readyKey(dashboard, key('2'))
	restore, ok = submitRestoreReview(t, dashboard).(DashboardActionRestoreArchivedSession)
	want := core.SessionResourceAllocation(core.SessionResourceAllocationContainer{Cpus: 12, MemoryBytes: 8 * gib})
	if !ok || !wzEqual(restore.ResourceAllocation, want) {
		t.Fatalf("restore %+v, want the typed size %s", restore, wzDebugAllocation(want))
	}
}

// Attached directories are checked on the chosen target before the restore
// starts. The archive is held only once it does, so a failed check, a changed
// draft or Esc leaves it free to restore, and a late answer starts nothing.
func TestArchiveRestoreChecksAttachedDirectoriesBeforeItStarts(t *testing.T) {
	configuration := config()
	configuration.Targets["spare"] = configuration.Targets["podman"]
	press := func() (*DashboardState, DashboardActionValidateSessionMounts, uint64) {
		dashboard := openSizedArchiveRestore(t, configuration)
		check, ok := submitRestoreReview(t, dashboard, cacheMount()).(DashboardActionValidateSessionMounts)
		if !ok || check.TargetTemplateID != "podman" || !wzEqual(check.Mounts, []core.AdditionalMount{cacheMount()}) {
			t.Fatalf("check %+v", check)
		}
		wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{})
		wzNotice(t, dashboard, "Restore already started.")
		if dashboard.archiveRestoreInFlight("wiki-1") {
			t.Fatal("the archive is held before its restore starts")
		}
		return dashboard, check, dashboard.SessionPreflightGeneration()
	}

	dashboard, check, _ := press()
	restore, ok := check.Launch.(DashboardActionRestoreArchivedSession)
	if !ok || !wzEqual(restore.AdditionalMounts, []core.AdditionalMount{cacheMount()}) {
		t.Fatalf("launch %s", wzDebug(check.Launch))
	}
	if !dashboard.StartArchiveRestore(restore) || !dashboard.archiveRestoreInFlight("wiki-1") {
		t.Fatal("the checked restore did not start")
	}
	wzInDashboard(t, dashboard)

	dashboard, _, _ = press()
	dashboard.ApplySessionMountPreflightFailure("/opt/cache", "source path /opt/cache does not exist or is not a directory")
	if wizard := resumeWizard(dashboard); wizard.step != WizardStepMounts || wizard.mounts.error == nil {
		t.Fatalf("step %v, want the directory editor with the failure", wizard.step)
	}
	readyKey(dashboard, key(tea.KeyEscape))
	if dashboard.archiveRestoreInFlight("wiki-1") {
		t.Fatal("a failed check holds the archive")
	}

	for name, leave := range map[string]func(*DashboardState){
		"cancel": func(dashboard *DashboardState) {
			dashboard.activateWizardControl(resumeWizard(dashboard), WizardControlCancel)
		},
		"back": func(dashboard *DashboardState) {
			dashboard.activateWizardControl(resumeWizard(dashboard), WizardControlBack)
		},
		"target removed": func(dashboard *DashboardState) { reloadWithout(dashboard, []string{"podman"}, nil) },
		"every target removed": func(dashboard *DashboardState) {
			reloadWithout(dashboard, []string{"podman", "spare"}, nil)
			wzInDashboard(t, dashboard)
		},
		"profile removed": func(dashboard *DashboardState) {
			reloadWithout(dashboard, nil, []string{resumeWizard(dashboard).destinationProfile()})
		},
	} {
		dashboard, _, generation := press()
		leave(dashboard)
		if deliverResumeCheckResult(dashboard, generation, func(*DashboardState) {}) || dashboard.archiveRestoreInFlight("wiki-1") {
			t.Fatalf("%s: the check still counts", name)
		}
	}

	dashboard, _, generation := press()
	reloadWithout(dashboard, []string{"spare"}, nil)
	if !deliverResumeCheckResult(dashboard, generation, func(*DashboardState) {}) {
		t.Fatal("removing a target the restore does not use ended its check")
	}
}

// reloadWithout installs the configuration without some targets and profiles,
// as a daemon's feed frame does.
func reloadWithout(dashboard *DashboardState, targets, profiles []string) {
	reloaded := *dashboard.config.Get()
	reloaded.Targets = maps.Clone(reloaded.Targets)
	for _, id := range targets {
		delete(reloaded.Targets, id)
	}
	reloaded.Profiles = maps.Clone(reloaded.Profiles)
	for _, id := range profiles {
		delete(reloaded.Profiles, id)
	}
	dashboard.SetRuntimeConfig(reloaded, core.SharedSnapshot[wiretypes.RuntimeAvailability]{})
}

// Directories attached before a target that cannot take them was chosen are
// left out of a new session and of a restore. The review names them, nothing
// checks them there, and the draft still has them for the first target. A
// Move onto Nitro keeps the saved ones on the record but starts without them,
// so its review names them too until they are removed.
func TestDirectoriesATargetCannotAttachAreLeftOutAndNamed(t *testing.T) {
	configuration := config()
	configuration.Targets["bare"] = core.TargetTemplateLocalBare{}
	configuration.Targets["nitro"] = core.TargetTemplateSshNitro{SSH: core.SshConnection{Host: "nitro-host"}}
	const warning = "The session starts without these: /opt/cache"
	reviewed := func(t *testing.T, dashboard *DashboardState, warned bool) {
		t.Helper()
		lines := capturedDrawn(dashboard, 160, 40)
		// The dialog wraps the sentence between its borders.
		text := strings.Join(strings.Fields(strings.ReplaceAll(strings.Join(lines, " "), "│", " ")), " ")
		if strings.Contains(text, warning) != warned {
			t.Fatalf("warning shown = %t, want %t:\n%s", !warned, warned, strings.Join(lines, "\n"))
		}
	}
	choose := func(dashboard *DashboardState, wizard WizardDraft, target string) {
		dashboard.selectWizardTarget(wizard, target)
	}
	for _, target := range []string{"bare", "nitro"} {
		t.Run("restore on "+target, func(t *testing.T) {
			dashboard := openSizedArchiveRestore(t, configuration)
			readyKey(dashboard, key('2'))
			wizard := resumeWizard(dashboard)
			wizard.mounts.mounts = []core.AdditionalMount{cacheMount()}
			choose(dashboard, wizard, target)
			wizard.form.Focus(WizardControlTargetList)
			readyKey(dashboard, key(tea.KeyEnter))
			reviewed(t, dashboard, true)

			dashboard.activateWizardControl(resumeWizard(dashboard), WizardControlBack)
			choose(dashboard, resumeWizard(dashboard), "podman")
			resumeWizard(dashboard).form.Focus(WizardControlTargetList)
			readyKey(dashboard, key(tea.KeyEnter))
			reviewed(t, dashboard, false)
			dashboard.activateWizardControl(resumeWizard(dashboard), WizardControlBack)
			choose(dashboard, resumeWizard(dashboard), target)
			resumeWizard(dashboard).form.Focus(WizardControlTargetList)

			restore, ok := submitRestoreReview(t, dashboard).(DashboardActionRestoreArchivedSession)
			if !ok || restore.TargetTemplateID != target || restore.ResourceAllocation != nil || len(restore.AdditionalMounts) != 0 {
				t.Fatalf("restore %+v, want one on %s without container settings", restore, target)
			}
		})
	}

	openReview := func(t *testing.T, target string) *DashboardState {
		dashboard := wzNewDashboard(configuration, core.NewStateState())
		readyOpenNewWizard(dashboard)
		wizard := newWizard(dashboard)
		choose(dashboard, wizard, "podman")
		wizard.mounts.mounts = []core.AdditionalMount{cacheMount()}
		wizard.step = WizardStepReview
		reviewed(t, dashboard, false)
		check, ok := dashboard.TakePrerequisiteCheck()
		if mounts, isCheck := check.(DashboardActionValidateSessionMounts); !ok || !isCheck || !wzEqual(mounts.Mounts, []core.AdditionalMount{cacheMount()}) {
			t.Fatalf("podman check %s", wzDebug(check))
		}
		wizard = newWizard(dashboard)
		choose(dashboard, wizard, target)
		wizard.projectDirectory = chat.PathInputFromValue("/work/fresh")
		wizard.step = WizardStepReview
		return dashboard
	}
	t.Run("new session on bare", func(t *testing.T) {
		dashboard := openReview(t, "bare")
		check, _ := dashboard.TakePrerequisiteCheck()
		wzAction(t, check, DashboardActionValidateProjectDirectory{TargetTemplateID: "bare", Directory: "/work/fresh"})
		dashboard.ApplyResolvedProjectDirectory(dashboard.PathInputContext(), "/work/fresh", "/work/fresh", core.ManagedWorktreeOptions{}, new(core.PlainDirectoryReviewOff(core.PlainDirectoryNoRepository).English()), nil)
		reviewed(t, dashboard, true)
		newWizard(dashboard).form.Focus(WizardControlSubmit)
		create, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionCreateSession)
		if !ok || create.TargetTemplateID != "bare" || len(create.AdditionalMounts) != 0 {
			t.Fatalf("create %+v, want a bare one without directories", create)
		}
	})
	t.Run("move onto nitro", func(t *testing.T) {
		session := runningSession()
		session.AdditionalMounts = []core.AdditionalMount{cacheMount()}
		dashboard := dashboardWithSession(session)
		dashboard.config.Mut().Targets["nitro"] = configuration.Targets["nitro"]
		dashboard.FocusSessions()
		wzAction(t, dashboard.beginMove(), DashboardActionNone{})
		wizard := resumeWizard(dashboard)
		choose(dashboard, wizard, "nitro")
		wizard.step = WizardStepReview
		reviewed(t, dashboard, true)
		wizard.form.Focus(WizardControlReviewAttachments)
		readyKey(dashboard, key(tea.KeyDelete))
		if len(wizard.mounts.mounts) != 0 {
			t.Fatalf("directories %+v, want none after Delete", wizard.mounts.mounts)
		}
		reviewed(t, dashboard, false)
	})
	t.Run("new session on nitro", func(t *testing.T) {
		dashboard := openReview(t, "nitro")
		reviewed(t, dashboard, true)
		action, _ := dashboard.TakePrerequisiteCheck()
		check, ok := action.(DashboardActionPreflightCreateSession)
		if !ok {
			t.Fatalf("check %s, want one that leaves the directories alone", wzDebug(action))
		}
		if create, ok := check.Launch.(DashboardActionCreateSession); !ok || len(create.AdditionalMounts) != 0 {
			t.Fatalf("launch %s, want no directories", wzDebug(check.Launch))
		}
	})
	// A recipe's directories are named too when the wizard would otherwise
	// create without a review.
	t.Run("skipped review", func(t *testing.T) {
		dashboard := wzNewDashboard(singleRawConfig(), core.NewStateState())
		readyOpenNewWizard(dashboard)
		wizard := newWizard(dashboard)
		if !wizard.SkipsReview() {
			t.Fatal("the fixture's review is not skipped")
		}
		wizard.mounts.mounts = []core.AdditionalMount{cacheMount()}
		typeSource(dashboard, "/work/fresh")
		activateProjectControl(dashboard, WizardControlNext)
		dashboard.ApplyResolvedProjectDirectory(dashboard.PathInputContext(), "/work/fresh", "/work/fresh", core.ManagedWorktreeOptions{}, new(core.PlainDirectoryReviewOff(core.PlainDirectoryNoRepository).English()), nil)
		if step := newWizard(dashboard).step; step != WizardStepReview {
			t.Fatalf("step %v, want Review", step)
		}
		reviewed(t, dashboard, true)
		wzContains(t, strings.Join(capturedDrawn(dashboard, 160, 40), "\n"), "New session · 2/2 review")
	})
}

// containerTarget is a Podman target on host, or on this machine for "".
func containerTarget(host, image string) core.TargetTemplate {
	container := core.ContainerTemplate{Image: image}
	if host == "" {
		return core.TargetTemplateLocalPodman{ContainerTemplate: container}
	}
	return core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: host}, ContainerTemplate: container}
}

// attachedWizards opens each session wizard on its review, on target "podman"
// of configuration with one directory attached.
func attachedWizards(t testing.TB, configuration core.Config) map[string]*DashboardState {
	t.Helper()
	opened := map[string]*DashboardState{}

	dashboard := wzNewDashboard(configuration, core.NewStateState())
	readyOpenNewWizard(dashboard)
	wizard := newWizard(dashboard)
	wizard.target = "podman"
	wizard.mounts.mounts = []core.AdditionalMount{cacheMount()}
	wizard.step = WizardStepReview
	opened["new session"] = dashboard

	dashboard = openSizedArchiveRestore(t, configuration)
	readyKey(dashboard, key(tea.KeyEnter))
	resumeWizard(dashboard).mounts.mounts = []core.AdditionalMount{cacheMount()}
	opened["restore"] = dashboard

	stopped, running := stoppedSession(), runningSession()
	for name, session := range map[string]*core.SessionRecord{"resume": &stopped, "move": &running} {
		session.TargetTemplateID = "podman"
		session.AdditionalMounts = []core.AdditionalMount{cacheMount()}
		dashboard = dashboardWithSession(*session)
		dashboard.SetConfig(configuration)
		if name == "resume" {
			openResumeWizard(dashboard)
		} else {
			dashboard.FocusSessions()
			wzAction(t, dashboard.beginMove(), DashboardActionNone{})
		}
		readyKey(dashboard, key(tea.KeyEnter))
		if resumeWizard(dashboard).step == WizardStepTarget {
			readyKey(dashboard, key(tea.KeyEnter))
		}
		opened[name] = dashboard
	}
	for name, dashboard := range opened {
		wizard := dashboard.openWizard()
		if wizard.Step() != WizardStepReview || wizard.TargetID(dashboard) != "podman" || len(wizard.Mounts().mounts) != 1 {
			t.Fatalf("%s: step %v on %s with %v", name, wizard.Step(), wizard.TargetID(dashboard), wizard.Mounts().mounts)
		}
	}
	return opened
}

// A reload can give the chosen target another kind or another machine under
// the same id. The directories and checks of an open wizard were for the old
// one, and a bare target has no directory editor to draw.
func TestARedefinedTargetReturnsTheWizardToItsTargetStep(t *testing.T) {
	configuration := func(podman core.TargetTemplate) core.Config {
		configuration := config()
		configuration.Targets["podman"] = podman
		configuration.Targets["spare"] = containerTarget("", "image")
		return configuration
	}
	reload := func(dashboard *DashboardState, podman core.TargetTemplate) {
		dashboard.SetRuntimeConfig(configuration(podman), core.SharedSnapshot[wiretypes.RuntimeAvailability]{})
	}
	// A failure elsewhere can cover the wizard while the reload arrives.
	reloadCovered := func(dashboard *DashboardState, podman core.TargetTemplate) {
		dashboard.ShowLaunchFailure("failed", DashboardActionNone{})
		dashboard.ShowImportFailure("failed")
		reload(dashboard, podman)
		capturedDrawn(dashboard, 120, 30)
		dashboard.HandleKey(key(tea.KeyEsc))
		dashboard.HandleKey(key(tea.KeyEsc))
	}
	stages := map[string]func(*testing.T, *DashboardState){
		"review": func(*testing.T, *DashboardState) {},
		"check running": func(t *testing.T, dashboard *DashboardState) {
			if mode, resume := dashboard.mode.(ModeResume); resume {
				if !mode.moving {
					mode.form.Focus(WizardControlSubmit)
					readyKey(dashboard, key(tea.KeyEnter))
				}
				return
			}
			if check, _ := dashboard.TakePrerequisiteCheck(); !isValidateSessionMounts(check) {
				t.Fatalf("check %s", wzDebug(check))
			}
		},
		"editor open": func(_ *testing.T, dashboard *DashboardState) {
			dashboard.activateWizardControl(dashboard.openWizard(), WizardControlReviewAttachments)
		},
		"editor waiting for its path": func(t *testing.T, dashboard *DashboardState) {
			dashboard.activateWizardControl(dashboard.openWizard(), WizardControlAdd)
			wizard := dashboard.openWizard()
			wizard.MountsMut().source = chat.PathInputFromValue("/opt/other")
			wizard.MountsMut().destination = chat.PathInputFromValue("/mnt/other")
			if action := dashboard.activateWizardControl(wizard, WizardControlAdd); !isValidateMountSource(action) {
				t.Fatalf("path check %s", wzDebug(action))
			}
		},
	}
	for change, templates := range map[string][2]core.TargetTemplate{
		"container to bare": {containerTarget("", "image"), core.TargetTemplateLocalBare{}},
		"another host":      {containerTarget("alpha", "image"), containerTarget("beta", "image")},
	} {
		for stage, enter := range stages {
			opened := attachedWizards(t, configuration(templates[0]))
			for name, dashboard := range attachedWizards(t, configuration(templates[0])) {
				opened["covered "+name] = dashboard
			}
			for name, dashboard := range opened {
				t.Run(change+"/"+stage+"/"+name, func(t *testing.T) {
					enter(t, dashboard)
					capturedDrawn(dashboard, 120, 30)
					generation, context := dashboard.SessionPreflightGeneration(), dashboard.PathInputContext()
					name, covered := strings.CutPrefix(name, "covered ")
					if covered {
						reloadCovered(dashboard, templates[1])
					} else {
						reload(dashboard, templates[1])
					}
					capturedDrawn(dashboard, 120, 30)

					wizard := dashboard.openWizard()
					if wizard.Step() != WizardStepTarget || wizard.TargetID(dashboard) != "podman" {
						t.Fatalf("step %v on %s, want the target step on podman", wizard.Step(), wizard.TargetID(dashboard))
					}
					if focused, _ := wizard.Form().Focused(); focused != WizardControlTargetList {
						t.Fatalf("focus %v, want the target list", focused)
					}
					if wizard.Form().SubmissionPending() || !wizard.Mounts().source.IsEmpty() || !wzEqual(wizard.Mounts().mounts, []core.AdditionalMount{cacheMount()}) {
						t.Fatalf("pending %t, editor %q, directories %v", wizard.Form().SubmissionPending(), wizard.Mounts().source.Value(), wizard.Mounts().mounts)
					}
					if notice, _ := dashboard.Notice(); !strings.Contains(notice, "The configuration of podman changed.") {
						t.Fatalf("notice %q", notice)
					}
					if stage == "check running" && name != "move" && generation == dashboard.SessionPreflightGeneration() {
						t.Fatal("the check of the old target still counts")
					}
					dashboard.ApplyResolvedMountSource(context, "/opt/other", "/opt/other", nil, nil)
					if step := dashboard.openWizard().Step(); step != WizardStepTarget {
						t.Fatalf("a late path answer moved the wizard to step %v", step)
					}
					if change == "another host" {
						readyKey(dashboard, key(tea.KeyEnter))
						if step := dashboard.openWizard().Step(); step == WizardStepTarget {
							t.Fatal("Enter does not continue from the target step")
						}
					}
				})
			}
		}
	}

	// A project being created was for the old target too. The wizard stays
	// locked until its answer, so no second creation can take it for its own,
	// and the answer unlocks the wizard without moving it on.
	for _, step := range []WizardStep{WizardStepNewBundle, WizardStepProjectDirectory} {
		dashboard := attachedWizards(t, configuration(containerTarget("alpha", "image")))["new session"]
		wizard := newWizard(dashboard)
		wizard.step = step
		dashboard.askProject(wizard, false)
		reloaded := configuration(containerTarget("beta", "image"))
		reload(dashboard, reloaded.Targets["podman"])
		readyKey(dashboard, key(tea.KeyEnter))
		if wizard := newWizard(dashboard); wizard.step != WizardStepTarget || !wizard.InputLocked() {
			t.Fatalf("before the project's answer: step %v, locked %t", wizard.step, wizard.InputLocked())
		}
		if step == WizardStepNewBundle {
			dashboard.ApplyCreatedBundle(awaitedProject(dashboard), reloaded, "hel", nil)
		} else {
			dashboard.ApplyCreatedProjectDirectory(awaitedProject(dashboard), "me/fresh", "/work/new")
		}
		if wizard := newWizard(dashboard); wizard.step != WizardStepTarget || wizard.InputLocked() {
			t.Fatalf("after a project from step %v: step %v, locked %t", step, wizard.step, wizard.InputLocked())
		}
	}

	d := dashboardWithSession(runningSession())
	reload(d, containerTarget("alpha", "image"))
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	readyKey(d, key(tea.KeyUp))
	chooseMoveProvider(t, d)
	w := resumeWizard(d)
	d.selectWizardTarget(w, "podman")
	draw := drawMoveProvider(t, d)
	if _, ok := d.ApplyProviderProfileSelection(draw.Generation, "codex-2", nil).(DashboardActionMoveSession); !ok {
		t.Fatal("expected preparation")
	}
	reload(d, containerTarget("alpha", "newer"))
	if w.step != WizardStepReview {
		t.Fatal("image edit interrupted review")
	}
	// Back on the destination steps draws again under the new configuration,
	// since the client cannot tell what the daemon's draw read from it.
	pressBack(t, d)
	draw = drawMoveProvider(t, d)
	if _, ok := d.ApplyProviderProfileSelection(draw.Generation, "codex-2", nil).(DashboardActionMoveSession); !ok {
		t.Fatal("the redraw after an image edit did not prepare the Move")
	}
	reload(d, containerTarget("beta", "newer"))
	if w.step != WizardStepTarget || w.TargetID(d) != "podman" {
		t.Fatal("machine change must return to Target")
	}
	drawMoveProvider(t, d)
	// Nothing the wizard holds depends on the image.
	for stage, enter := range stages {
		for name, dashboard := range attachedWizards(t, configuration(containerTarget("alpha", "image"))) {
			enter(t, dashboard)
			step, generation := dashboard.openWizard().Step(), dashboard.SessionPreflightGeneration()
			reload(dashboard, containerTarget("alpha", "newer"))
			if dashboard.openWizard().Step() != step || dashboard.SessionPreflightGeneration() != generation {
				t.Fatalf("%s/%s: a new image interrupted the wizard", stage, name)
			}
		}
	}
}

// coverWizard puts two dialogs over what is on screen, as failures elsewhere
// do. uncoverWizard draws and closes them.
func coverWizard(dashboard *DashboardState) {
	dashboard.ShowLaunchFailure("failed", DashboardActionNone{})
	dashboard.ShowImportFailure("failed")
}

func uncoverWizard(dashboard *DashboardState) {
	for range 2 {
		capturedDrawn(dashboard, 120, 30)
		dashboard.HandleKey(key(tea.KeyEsc))
	}
}

// interruptions are what must not cost a path check its answer: a reload that
// changes a setting but not the machine, and dialogs over the wizard.
func interruptions(reload func(*DashboardState)) map[string]func(dashboard *DashboardState, answer func()) {
	return map[string]func(*DashboardState, func()){
		"reload": func(dashboard *DashboardState, answer func()) {
			reload(dashboard)
			answer()
		},
		"dialogs": func(dashboard *DashboardState, answer func()) {
			coverWizard(dashboard)
			answer()
			uncoverWizard(dashboard)
		},
		"reload under dialogs": func(dashboard *DashboardState, answer func()) {
			coverWizard(dashboard)
			reload(dashboard)
			answer()
			uncoverWizard(dashboard)
		},
	}
}

// A new image or a dialog must not leave the directory editor waiting for good.
func TestAPathCheckOutlivesInterruptions(t *testing.T) {
	configuration := func(image string) core.Config {
		configuration := config()
		configuration.Targets["podman"] = containerTarget("alpha", image)
		return configuration
	}
	reload := func(dashboard *DashboardState) {
		dashboard.SetRuntimeConfig(configuration("newer"), core.SharedSnapshot[wiretypes.RuntimeAvailability]{})
	}
	for change, interrupt := range interruptions(reload) {
		for name, dashboard := range attachedWizards(t, configuration("image")) {
			t.Run("directory editor/"+change+"/"+name, func(t *testing.T) {
				dashboard.activateWizardControl(dashboard.openWizard(), WizardControlAdd)
				wizard := dashboard.openWizard()
				wizard.MountsMut().source = chat.PathInputFromValue("/opt/other")
				wizard.MountsMut().destination = chat.PathInputFromValue("/mnt/other")
				if action := dashboard.activateWizardControl(wizard, WizardControlAdd); !isValidateMountSource(action) {
					t.Fatalf("path check %s", wzDebug(action))
				}
				context := dashboard.PathInputContext()
				interrupt(dashboard, func() {
					// The dashboard cancels a check whose context has changed.
					if dashboard.PathInputContext() != context {
						t.Error("the check would be cancelled")
					}
					action := dashboard.ApplyResolvedMountSource(context, "/opt/other", "/opt/other", nil, nil)
					if _, prepares := action.(DashboardActionMoveSession); prepares != (name == "move") {
						t.Errorf("action %s", wzDebug(action))
					}
				})
				wizard = dashboard.openWizard()
				if wizard.Step() != WizardStepReview || wizard.Form().SubmissionPending() || len(wizard.Mounts().mounts) != 2 {
					t.Fatalf("step %v, pending %t, directories %v", wizard.Step(), wizard.Form().SubmissionPending(), wizard.Mounts().mounts)
				}
			})
		}
	}

	bare := func(paths ...string) core.Config {
		configuration := config()
		configuration.Targets = map[string]core.TargetTemplate{
			"box":   core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "alpha"}, WritablePaths: paths},
			"spare": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "gamma"}},
		}
		return configuration
	}
	reload = func(dashboard *DashboardState) {
		dashboard.SetRuntimeConfig(bare("/extra"), core.SharedSnapshot[wiretypes.RuntimeAvailability]{})
	}
	for change, interrupt := range interruptions(reload) {
		for _, step := range []WizardStep{WizardStepProjectDirectory, WizardStepReview} {
			t.Run(fmt.Sprintf("project directory/%s/step %v", change, step), func(t *testing.T) {
				dashboard := wzNewDashboard(bare(), core.NewStateState())
				readyOpenNewWizard(dashboard)
				wizard := newWizard(dashboard)
				wizard.target, wizard.step, wizard.projectDirectory = "box", step, chat.PathInputFromValue("/work/p")
				if step == WizardStepReview {
					dashboard.TakePrerequisiteCheck()
				} else {
					dashboard.validateNewProject(wizard)
				}
				if !wizard.remotePreflightInFlight && !wizard.form.SubmissionPending() {
					t.Fatal("no check started")
				}
				context := dashboard.PathInputContext()
				interrupt(dashboard, func() {
					dashboard.ApplyResolvedProjectDirectory(context, "/work/p", "/work/p", core.ManagedWorktreeOptions{}, nil, nil)
				})
				wizard = newWizard(dashboard)
				if _, checked := wizard.selectedWorktreeOptions(); !checked || wizard.step != WizardStepReview ||
					wizard.form.SubmissionPending() || wizard.remotePreflightInFlight {
					t.Fatalf("checked %t, step %v, pending %t, in flight %t", checked, wizard.step, wizard.form.SubmissionPending(), wizard.remotePreflightInFlight)
				}
			})
		}
	}
}

// Editing a path and typing it back asks for the same check again. The first
// one was cancelled by the edit, and its answer must not end the second.
func TestACancelledPathCheckDoesNotAnswerTheNext(t *testing.T) {
	cancelled := errors.New("machine request cancelled")
	configuration := config()
	configuration.Targets["podman"] = containerTarget("alpha", "image")
	for name, dashboard := range attachedWizards(t, configuration) {
		t.Run("directory editor/"+name, func(t *testing.T) {
			dashboard.activateWizardControl(dashboard.openWizard(), WizardControlAdd)
			wizard := dashboard.openWizard()
			wizard.MountsMut().source = chat.PathInputFromValue("/opt/other")
			wizard.MountsMut().destination = chat.PathInputFromValue("/mnt/other")
			ask := func() string {
				t.Helper()
				if action := dashboard.activateWizardControl(dashboard.openWizard(), WizardControlAdd); !isValidateMountSource(action) {
					t.Fatalf("path check %s", wzDebug(action))
				}
				return dashboard.PathInputContext()
			}
			first := ask()
			dashboard.openWizard().Form().Focus(WizardControlMountSource)
			readyKey(dashboard, key('x'))
			readyKey(dashboard, key(tea.KeyBackspace))
			second := ask()
			dashboard.ApplyResolvedMountSource(first, "/opt/other", "", nil, cancelled)
			if wizard := dashboard.openWizard(); !wizard.Form().SubmissionPending() || wizard.Mounts().error != nil {
				t.Fatalf("pending %t, error %v", wizard.Form().SubmissionPending(), wizard.Mounts().error)
			}
			dashboard.ApplyResolvedMountSource(second, "/opt/other", "/opt/other", nil, nil)
			if mounts := dashboard.openWizard().Mounts().mounts; len(mounts) != 2 {
				t.Fatalf("directories %v", mounts)
			}
		})
	}
	t.Run("project directory", func(t *testing.T) {
		dashboard := wzNewDashboard(singleRawConfig(), core.NewStateState())
		readyOpenNewWizard(dashboard)
		typeSource(dashboard, "/work/p")
		ask := func() string {
			t.Helper()
			action := activateProjectControl(dashboard, WizardControlNext)
			wzAction(t, action, DashboardActionValidateProjectDirectory{TargetTemplateID: "local", Directory: "/work/p"})
			return dashboard.PathInputContext()
		}
		first := ask()
		focusProjectControl(dashboard, WizardControlProjectDirectory)
		readyKey(dashboard, key('x'))
		readyKey(dashboard, key(tea.KeyBackspace))
		second := ask()
		dashboard.ApplyResolvedProjectDirectory(first, "/work/p", "", core.ManagedWorktreeOptions{}, nil, cancelled)
		if wizard := newWizard(dashboard); !wizard.form.SubmissionPending() || wizard.projectDirectoryError != nil {
			t.Fatalf("pending %t, error %v", wizard.form.SubmissionPending(), wizard.projectDirectoryError)
		}
		dashboard.ApplyResolvedProjectDirectory(second, "/work/p", "/work/p", core.ManagedWorktreeOptions{}, nil, nil)
		if step := newWizard(dashboard).step; step == WizardStepProjectDirectory {
			t.Fatal("the second answer did not move the wizard on")
		}
	})
}

// Starting a path check makes the answer to an earlier completion stale, so
// the field must be able to ask for that completion again.
func TestAPathCheckLetsItsFieldAskForCompletionAgain(t *testing.T) {
	again := func(t *testing.T, dashboard *DashboardState, submit func() DashboardAction, fail func(context string)) {
		t.Helper()
		if _, ok := readyKey(dashboard, wizardsCtrlSpace()).(DashboardActionCompletePath); !ok {
			t.Fatal("no completion")
		}
		if action := submit(); wizardActionIsNone(action) {
			t.Fatal("no path check")
		}
		fail(dashboard.PathInputContext())
		if action, ok := readyKey(dashboard, wizardsCtrlSpace()).(DashboardActionCompletePath); !ok {
			t.Fatalf("no completion after the check, got %#v", action)
		}
	}
	unreachable := errors.New("host unreachable")
	configuration := config()
	configuration.Targets["podman"] = containerTarget("alpha", "image")
	for name, dashboard := range attachedWizards(t, configuration) {
		t.Run("directory editor/"+name, func(t *testing.T) {
			dashboard.activateWizardControl(dashboard.openWizard(), WizardControlAdd)
			wizard := dashboard.openWizard()
			wizard.MountsMut().source = chat.PathInputFromValue("/opt/other")
			wizard.MountsMut().destination = chat.PathInputFromValue("/mnt/other")
			wizard.Form().Focus(WizardControlMountSource)
			again(t, dashboard, func() DashboardAction {
				return dashboard.activateWizardControl(dashboard.openWizard(), WizardControlAdd)
			}, func(context string) {
				dashboard.ApplyResolvedMountSource(context, "/opt/other", "", nil, unreachable)
				dashboard.openWizard().Form().Focus(WizardControlMountSource)
			})
		})
	}
	t.Run("project directory", func(t *testing.T) {
		dashboard := wzNewDashboard(singleRawConfig(), core.NewStateState())
		readyOpenNewWizard(dashboard)
		typeSource(dashboard, "/work/p")
		again(t, dashboard, func() DashboardAction {
			return readyKey(dashboard, key(tea.KeyEnter))
		}, func(context string) {
			dashboard.ApplyResolvedProjectDirectory(context, "/work/p", "", core.ManagedWorktreeOptions{}, nil, unreachable)
			focusProjectControl(dashboard, WizardControlProjectDirectory)
		})
	})
	t.Run("container settings", func(t *testing.T) {
		dashboard := dialogsOpenContainerEditor(t)
		editor := containerEditor(t, dashboard)
		editor.source.SetValue("~/old")
		editor.form.Focus(ContainerEditFocusSource)
		again(t, dashboard, func() DashboardAction {
			return dashboard.HandleKey(key(tea.KeyEnter))
		}, func(context string) {
			dashboard.ContainerPathResolved(context, "", unreachable)
		})
	})
}

// A path check answered under a dialog can start a Move's preparation there,
// so the preparation's own answer must reach the covered review too.
func TestAMovePreparationReachesACoveredReview(t *testing.T) {
	for _, failed := range []bool{false, true} {
		dashboard := dashboardWithSession(runningSession())
		requestID := openMoveReview(t, dashboard)
		coverWizard(dashboard)
		applied := false
		if failed {
			applied = dashboard.SetMovePreparationFailed("session-1", requestID, errors.New("destination is unavailable"))
		} else {
			applied = dashboard.ApplyMovePreparation(requestID, movePreparation())
		}
		uncoverWizard(dashboard)
		wizard := resumeWizard(dashboard)
		if !applied || wizard.preparing || (wizard.preparationError != nil) != failed || (wizard.preparation != nil) == failed {
			t.Fatalf("failed %t: applied %t, preparing %t, preparation %v, error %v", failed, applied, wizard.preparing, wizard.preparation, wizard.preparationError)
		}
	}
}

// The only target left can be bare, which the wizard passes without asking.
// The restore still waits for its review.
func TestARestoreIsReviewedAgainWhenItsOnlyTargetBecomesBare(t *testing.T) {
	configuration := config()
	configuration.Profiles = map[string]core.HarnessProfile{"codex-1": configuration.Profiles["codex-1"]}
	dashboard := openSizedArchiveRestore(t, configuration)
	wizard := resumeWizard(dashboard)
	wizard.profileStepSkipped = true
	readyKey(dashboard, key(tea.KeyEnter))
	reloaded := configuration
	reloaded.Targets = map[string]core.TargetTemplate{"podman": core.TargetTemplateLocalBare{}}
	dashboard.SetRuntimeConfig(reloaded, core.SharedSnapshot[wiretypes.RuntimeAvailability]{})
	for range 3 {
		if action, ok := dashboard.TakePrerequisiteCheck(); ok && restores(action, "wiki-1") {
			t.Fatal("the restore started by itself")
		}
	}
	if step := resumeWizard(dashboard).step; step != WizardStepReview {
		t.Fatalf("step %v, want Review", step)
	}
}

// A container session with saved directories can go to a bare target, which
// takes none. Whatever the wizard now lists, Resume and Move send no list
// there, because the daemon refuses one. The review says what becomes of each
// directory: Move removes the saved ones, Resume only starts without them, and
// the ones added in the wizard were never saved.
func TestResumeAndMoveOntoABareTargetLeaveDirectoriesOut(t *testing.T) {
	configuration := config()
	configuration.Targets["bare"] = core.TargetTemplateLocalBare{}
	local := "/work/hel"
	bundle := configuration.Bundles["hel"]
	bundle.Repositories = slices.Clone(bundle.Repositories)
	bundle.Repositories[0].Github, bundle.Repositories[0].Local = nil, &local
	configuration.Bundles["hel"] = bundle
	added := core.AdditionalMount{Source: "/opt/new", Destination: "/opt/new", Access: core.MountAccessRo}
	const preview = "This Move drops this session's attached directories /opt/\ncache, which don't apply on a bare target."
	const without = "The session starts without these: "
	for edit, test := range map[string]struct {
		draft        []core.AdditionalMount
		move, resume []string
	}{
		"unchanged":   {[]core.AdditionalMount{cacheMount()}, nil, []string{without + "/opt/cache"}},
		"added":       {[]core.AdditionalMount{cacheMount(), added}, []string{without + "/opt/new"}, []string{without + "/opt/cache, /opt/new"}},
		"replaced":    {[]core.AdditionalMount{added}, []string{without + "/opt/new"}, []string{without + "/opt/cache, /opt/new"}},
		"all removed": {[]core.AdditionalMount{}, nil, []string{without + "/opt/cache"}},
	} {
		opened := attachedWizards(t, configuration)
		for name, expected := range map[string][]string{"resume": test.resume, "move": test.move} {
			t.Run(name+"/"+edit, func(t *testing.T) {
				dashboard := opened[name]
				resumeWizard(dashboard).mounts.mounts = slices.Clone(test.draft)
				choose := func(target string) DashboardAction {
					t.Helper()
					dashboard.activateWizardControl(resumeWizard(dashboard), WizardControlBack)
					readyKey(dashboard, key(tea.KeyUp))
					dashboard.selectWizardTarget(resumeWizard(dashboard), target)
					resumeWizard(dashboard).form.Focus(WizardControlTargetList)
					action := readyKey(dashboard, key(tea.KeyEnter))
					if step := resumeWizard(dashboard).step; step != WizardStepReview {
						t.Fatalf("step %v on %s, want Review", step, target)
					}
					return action
				}
				warnings := func() []string {
					var found []string
					const lead = "This target cannot attach directories. "
					rows := capturedDrawn(dashboard, 200, 50)
					for index, row := range rows {
						// A warning can wrap onto the dialog's next row.
						for column, text := range strings.Split(row, "│") {
							if _, warning, ok := strings.Cut(text, lead); ok {
								next := strings.Split(rows[index+1], "│")[column]
								found = append(found, strings.TrimSpace(strings.TrimSpace(warning)+" "+strings.TrimSpace(next)))
							}
						}
					}
					return found
				}
				sent := func(action DashboardAction) *[]core.AdditionalMount {
					t.Helper()
					if name == "move" {
						return action.(DashboardActionMoveSession).AdditionalMounts
					}
					resumeWizard(dashboard).form.Focus(WizardControlSubmit)
					action = readyKey(dashboard, key(tea.KeyEnter))
					return resumeLaunch(t, action).(DashboardActionResumeSession).AdditionalMounts
				}

				prepare := choose("bare")
				if name == "move" {
					p := movePreparation()
					p.Active = false
					p.Selection.ClearResourceAllocation = true
					p.DroppedSettings = preview
					if !dashboard.ApplyMovePreparation(wzPreparationRequest(t, prepare, "bare"), p) {
						t.Fatal("the preparation did not apply")
					}
					text := wzSpacedText(drawn(dashboard, 200, 50))
					wzContains(t, text, "This Move drops this session's attached directories /opt/ cache")
					wzNotContains(t, text, "source sizing")
				}
				if found := warnings(); !slices.Equal(found, expected) {
					t.Fatalf("the review says %q, want %q", found, expected)
				}
				if mounts := sent(prepare); mounts != nil {
					t.Fatalf("sent %v to a bare target", *mounts)
				}
				prepare = choose("podman")
				if found := warnings(); len(found) != 0 {
					t.Fatalf("the review still says %q on a container target", found)
				}
				if mounts := sent(prepare); mounts == nil || !wzEqual(*mounts, test.draft) {
					t.Fatalf("sent %v to a container target", mounts)
				}
			})
		}
	}
}

// A Resume with one profile and one bare target launches after its checks
// without a review. A reload that removes or redefines one of those choices
// ends the checks, and the replacement is not launched before a review. A
// choice that only became unavailable stays with the checks.
func TestAReloadDuringAnUnreviewedResumeAsksForAReview(t *testing.T) {
	profile := singleRawConfig().Profiles["claude-1"]
	for name, test := range map[string]struct {
		profiles     map[string]core.HarnessProfile
		targets      map[string]core.TargetTemplate
		availability wiretypes.RuntimeAvailability
		want         WizardStep
	}{
		"target on another machine": {targets: map[string]core.TargetTemplate{"local": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "beta"}}}, want: WizardStepReview},
		// This project cannot run on the other target, so its step is shown.
		"target replaced":  {targets: map[string]core.TargetTemplate{"other": core.TargetTemplateLocalBare{}}, want: WizardStepTarget},
		"profile replaced": {profiles: map[string]core.HarnessProfile{"claude-2": profile}, want: WizardStepReview},
		"both replaced": {
			profiles: map[string]core.HarnessProfile{"claude-2": profile},
			targets:  map[string]core.TargetTemplate{"other": core.TargetTemplateLocalBare{}},
			want:     WizardStepTarget,
		},
		"target unavailable": {
			availability: wiretypes.RuntimeAvailability{Targets: map[string]wiretypes.AvailabilityVerdict{"local": {Kind: wiretypes.AvailabilityVerdictMissing, Reason: "not checked"}}},
			want:         WizardStepLaunching,
		},
	} {
		t.Run(name, func(t *testing.T) {
			dashboard := dashboardWithSession(stoppedSession())
			dashboard.config.Set(singleRawConfig())
			wzRawLocalSession(dashboard)
			_, ok := dashboard.BeginResumeFor("session-1").(DashboardActionPreflightResumeRepositories)
			generation := dashboard.SessionPreflightGeneration()
			if !ok || resumeWizard(dashboard).step != WizardStepLaunching {
				t.Fatalf("the Resume does not skip its review: step %v", resumeWizard(dashboard).step)
			}
			reloaded := singleRawConfig()
			if test.profiles != nil {
				reloaded.Profiles = test.profiles
			}
			if test.targets != nil {
				reloaded.Targets = test.targets
			}
			dashboard.SetRuntimeConfig(reloaded, core.NewSharedSnapshot(test.availability))
			if current := generation == dashboard.SessionPreflightGeneration(); current != (test.want == WizardStepLaunching) {
				t.Fatalf("the check still answers for the draft: %t", current)
			}
			for range 4 {
				if action, ok := dashboard.TakePrerequisiteCheck(); ok {
					t.Fatalf("started by itself: %s", wzDebug(action))
				}
			}
			if step := resumeWizard(dashboard).step; step != test.want {
				t.Fatalf("step %v, want %v", step, test.want)
			}
			if test.want == WizardStepReview {
				wzContains(t, strings.Join(capturedDrawn(dashboard, 100, 30), "\n"), "1/1 review")
			}
		})
	}
}

// A session keeps the size and directories it was given for containers. The
// daemon refuses both on a bare target, so no request there repeats them.
func TestSavedContainerSettingsAreNotSentToABareTarget(t *testing.T) {
	configuration := config()
	configuration.Targets["bare"] = core.TargetTemplateLocalBare{}
	directory := "/work/hel"
	for _, target := range []string{"bare", "podman"} {
		session := runningSession()
		session.TargetTemplateID = target
		if target == "bare" {
			session.Target = core.TargetLocatorLocalBare{WorkerRoot: "/w"}
			session.ProjectDirectory = &directory
		}
		session.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8 << 30}
		session.AdditionalMounts = []core.AdditionalMount{cacheMount()}
		sent := func(name string, size core.SessionResourceAllocation, mounts *[]core.AdditionalMount) {
			t.Helper()
			if target == "bare" && (size != nil || mounts != nil) {
				t.Fatalf("%s to a bare target sent size %v and directories %v", name, size, mounts)
			}
			if target != "bare" && (size != session.ResourceAllocation || mounts == nil || !wzEqual(*mounts, session.AdditionalMounts)) {
				t.Fatalf("%s to a container target sent size %v and directories %v", name, size, mounts)
			}
		}

		dashboard := dashboardWithSession(session)
		dashboard.SetConfig(configuration)
		dashboard.FocusSessions()
		dashboard.beginMove()
		wizard := resumeWizard(dashboard)
		selection := wizard.moveSelection(dashboard)
		sent("Move", selection.ResourceAllocation, selection.AdditionalMounts)

		failed := session
		failed.State = core.SessionStateError
		dashboard = dashboardWithSession(failed)
		dashboard.SetConfig(configuration)
		verdict := dashboard.verdict(failed.ID)
		verdict.Resume = wiretypes.SessionOfferReady
		dashboard.setSessionVerdict(failed.ID, verdict)
		dashboard.SetFailedLaunchRetries(map[string]struct{}{failed.ID: {}})
		retry := dashboard.BeginResumeFor(failed.ID).(DashboardActionResumeSession)
		sent("Retry", retry.ResourceAllocation, retry.AdditionalMounts)
	}
}

// The only target left can be bare, which the wizard passes without asking. A
// wizard that waits for a new project does not, or the answer would put a
// project meant for the old target on the new one.
func TestAWizardWaitingForItsProjectPassesNoStep(t *testing.T) {
	for _, step := range []WizardStep{WizardStepNewBundle, WizardStepProjectDirectory} {
		configuration := config()
		configuration.Targets["podman"] = containerTarget("", "image")
		if step == WizardStepProjectDirectory {
			configuration.Targets["podman"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "alpha"}}
		}
		dashboard := wzNewDashboard(configuration, core.NewStateState())
		readyOpenNewWizard(dashboard)
		wizard := newWizard(dashboard)
		wizard.target, wizard.step = "podman", step
		dashboard.askProject(wizard, false)
		reloaded := configuration
		reloaded.Targets = map[string]core.TargetTemplate{"podman": core.TargetTemplateLocalBare{}}
		dashboard.SetRuntimeConfig(reloaded, core.SharedSnapshot[wiretypes.RuntimeAvailability]{})
		dashboard.TakePrerequisiteCheck()
		if step == WizardStepNewBundle {
			dashboard.ApplyCreatedBundle(awaitedProject(dashboard), reloaded, "hel", nil)
		} else {
			dashboard.ApplyCreatedProjectDirectory(awaitedProject(dashboard), "me/fresh", "/old/folder")
		}
		if wizard := newWizard(dashboard); wizard.step != WizardStepTarget || wizard.projectDirectory.Value() == "/old/folder" {
			t.Fatalf("from step %v: step %v with folder %q", step, wizard.step, wizard.projectDirectory.Value())
		}
		dashboard.TakePrerequisiteCheck()
		if step := newWizard(dashboard).step; step != WizardStepProjectDirectory {
			t.Fatalf("step %v after the answer, want the project directory", step)
		}
	}
}

// A reload can send the wizard back while its project is being created. The
// project exists all the same, so the draft keeps what still fits: a saved
// project always does, a folder only on the machine it was cloned on. Going on
// must not create the repository a second time.
func TestAReloadKeepsTheProjectBeingCreated(t *testing.T) {
	for _, kind := range []string{"saved project", "folder"} {
		on := func(host string) core.TargetTemplate {
			if kind == "folder" {
				return core.TargetTemplateSshBare{SSH: core.SshConnection{Host: host}}
			}
			return containerTarget(host, "image")
		}
		for change, want := range map[string]struct {
			step  WizardStep
			moved bool
		}{
			"unchanged":        {step: WizardStepReview},
			"profile gone":     {step: WizardStepProfile},
			"target replaced":  {step: WizardStepTarget, moved: true},
			"target redefined": {step: WizardStepTarget, moved: true},
		} {
			t.Run(kind+"/"+change, func(t *testing.T) {
				configuration := config()
				configuration.Targets = map[string]core.TargetTemplate{"chosen": on("alpha"), "spare": on("gamma")}
				dashboard := wzNewDashboard(configuration, core.NewStateState())
				readyOpenNewWizard(dashboard)
				wizard := newWizard(dashboard)
				wizard.target = "chosen"
				if kind == "folder" {
					wizard.step = WizardStepProjectDirectory
					wizard.projectDirectory = chat.PathInputFromValue("/work/asked")
					wizard.newRepository.enabled = true
				} else {
					wizard.step = WizardStepNewBundle
					wizard.newRepository.name = chat.PathInputFromValue("acme/fresh")
				}
				if action, ok := dashboard.submitNewRepository(wizard, false).(DashboardActionCreateProject); !ok {
					t.Fatalf("no creation: %s", wzDebug(action))
				}

				reloaded := configuration
				reloaded.Targets = maps.Clone(configuration.Targets)
				switch change {
				case "profile gone":
					reloaded.Profiles = maps.Clone(configuration.Profiles)
					delete(reloaded.Profiles, wizard.profile.ID)
				case "target replaced":
					delete(reloaded.Targets, "chosen")
				case "target redefined":
					reloaded.Targets["chosen"] = on("beta")
				}
				dashboard.SetRuntimeConfig(reloaded, core.SharedSnapshot[wiretypes.RuntimeAvailability]{})
				if !newWizard(dashboard).InputLocked() {
					t.Fatal("the reload released the wizard before the answer")
				}
				if kind == "folder" {
					dashboard.ApplyCreatedProjectDirectory(awaitedProject(dashboard), "me/fresh", "/work/created")
				} else {
					reloaded.Bundles = maps.Clone(reloaded.Bundles)
					reloaded.Bundles["zeta"] = reloaded.Bundles["hel"]
					dashboard.ApplyCreatedBundle(awaitedProject(dashboard), reloaded, "zeta", nil)
				}

				wizard = newWizard(dashboard)
				if wizard.InputLocked() || wizard.step != want.step {
					t.Fatalf("step %v, want %v; locked %t", wizard.step, want.step, wizard.InputLocked())
				}
				if kind == "saved project" {
					if id := wizard.bundle; id != "zeta" {
						t.Fatalf("project %q is selected, want the created one", id)
					}
					return
				}
				if want.step == WizardStepReview {
					return
				}
				for range 3 {
					if newWizard(dashboard).step == WizardStepProjectDirectory {
						break
					}
					readyKey(dashboard, key(tea.KeyEnter))
				}
				screen := strings.Join(capturedDrawn(dashboard, 100, 40), "\n")
				if want.moved {
					wzContains(t, screen, "Use the existing repository")
					wzNotContains(t, screen, "/work/created")
					return
				}
				action := activateProjectControl(dashboard, WizardControlNext)
				wzAction(t, action, DashboardActionValidateProjectDirectory{TargetTemplateID: "chosen", Directory: "/work/created"})
			})
		}
	}
}

// An answer about a project must unlock its wizard under a dialog, and must not
// be taken by a wizard opened after the one that asked.
func TestAProjectAnswerReachesOnlyTheWizardThatAsked(t *testing.T) {
	create := func(t *testing.T, dashboard *DashboardState, folder string) {
		wizard := newWizard(dashboard)
		wizard.target, wizard.step = "chosen", WizardStepProjectDirectory
		wizard.projectDirectory = chat.PathInputFromValue(folder)
		wizard.newRepository.enabled = true
		if action, ok := dashboard.submitNewRepository(wizard, false).(DashboardActionCreateProject); !ok || action.RequestID != awaitedProject(dashboard) {
			t.Fatalf("no creation: %s", wzDebug(action))
		}
	}
	remove := func(t *testing.T, dashboard *DashboardState, _ string) {
		wizard := newWizard(dashboard)
		wizard.step = WizardStepBundle
		wizard.bundle = "zeta"
		if action, ok := dashboard.beginBundleRemoval(wizard).(DashboardActionRemoveBundle); !ok || action.RequestID != awaitedProject(dashboard) {
			t.Fatalf("no removal: %s", wzDebug(action))
		}
	}
	for name, test := range map[string]struct {
		ask    func(t *testing.T, dashboard *DashboardState, folder string)
		answer func(dashboard *DashboardState, id uint64)
		// took says whether the wizard has the answer.
		took func(wizard *NewWizard) bool
	}{
		"created project": {create, func(dashboard *DashboardState, id uint64) {
			dashboard.ApplyCreatedBundle(id, *dashboard.config.Get(), "hel", nil)
		}, func(wizard *NewWizard) bool { return wizard.step == WizardStepReview }},
		"created folder": {create, func(dashboard *DashboardState, id uint64) {
			dashboard.ApplyCreatedProjectDirectory(id, "me/created", "/work/created")
		}, func(wizard *NewWizard) bool { return wizard.projectDirectory.Value() == "/work/created" }},
		"failed project": {create, func(dashboard *DashboardState, id uint64) {
			dashboard.FailBundleCreation(id, "no")
		}, func(wizard *NewWizard) bool { return wizard.projectPicker.creationError != nil }},
		"failed folder": {create, func(dashboard *DashboardState, id uint64) {
			dashboard.FailProjectCreation(id, "no", true)
		}, func(wizard *NewWizard) bool {
			return wizard.offersExisting() && wizard.projectDirectoryError != nil
		}},
		"removed project": {remove, func(dashboard *DashboardState, id uint64) {
			dashboard.ApplyRemovedBundle(id, wzConfigWithoutBundle(dashboard.config.Get(), "zeta"), "zeta")
		}, func(wizard *NewWizard) bool { return wizard.bundle == "hel" && !wizard.removingProject() }},
		"failed removal": {remove, func(dashboard *DashboardState, id uint64) {
			dashboard.FailBundleRemoval(id, "no")
		}, func(wizard *NewWizard) bool { return wizard.bundleRemovalOutcome != nil }},
	} {
		open := func(t *testing.T) *DashboardState {
			configuration := twoProjectConfig()
			configuration.Bundles["zeta"] = configuration.Bundles["hel"]
			configuration.Targets = map[string]core.TargetTemplate{
				"chosen": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "alpha"}},
				"spare":  core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "gamma"}},
			}
			dashboard := wzNewDashboard(configuration, core.NewStateState())
			readyOpenNewWizard(dashboard)
			return dashboard
		}
		t.Run(name+"/under dialogs", func(t *testing.T) {
			dashboard := open(t)
			test.ask(t, dashboard, "/work/asked")
			coverWizard(dashboard)
			test.answer(dashboard, awaitedProject(dashboard))
			uncoverWizard(dashboard)
			if wizard := newWizard(dashboard); wizard.InputLocked() || !test.took(wizard) {
				t.Fatalf("locked %t, took the answer %t", wizard.InputLocked(), test.took(wizard))
			}
		})
		t.Run(name+"/after another wizard opened", func(t *testing.T) {
			dashboard := open(t)
			test.ask(t, dashboard, "/work/first")
			first := awaitedProject(dashboard)
			configuration := *dashboard.config.Get()
			empty := configuration
			empty.Targets = map[string]core.TargetTemplate{}
			dashboard.SetRuntimeConfig(empty, core.SharedSnapshot[wiretypes.RuntimeAvailability]{})
			if _, open := dashboard.mode.(ModeNew); open {
				t.Fatal("the first wizard is still open")
			}
			dashboard.SetRuntimeConfig(configuration, core.SharedSnapshot[wiretypes.RuntimeAvailability]{})
			readyOpenNewWizard(dashboard)
			test.ask(t, dashboard, "/work/second")
			asked := newWizard(dashboard)
			step, folder := asked.step, asked.projectDirectory.Value()
			test.answer(dashboard, first)
			wizard := newWizard(dashboard)
			if !wizard.InputLocked() || wizard.step != step || wizard.projectDirectory.Value() != folder || test.took(wizard) {
				t.Fatalf("the first answer changed the second wizard: locked %t, step %v, folder %q", wizard.InputLocked(), wizard.step, wizard.projectDirectory.Value())
			}
			test.answer(dashboard, awaitedProject(dashboard))
			if wizard := newWizard(dashboard); wizard.InputLocked() {
				t.Fatal("the second answer did not unlock its wizard")
			}
		})
	}
}

// openProjectReview goes through New session to the review of project bundleID
// on a container target.
func openProjectReview(t *testing.T, configuration core.Config, bundleID string) *DashboardState {
	t.Helper()
	dashboard := wzNewDashboard(configuration, core.NewStateState())
	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	capturedDrawn(dashboard, 120, 40)
	if step := newWizard(dashboard).step; step != WizardStepBundle {
		t.Fatalf("step %v, want Bundle", step)
	}
	for range len(configuration.Bundles) {
		if newWizard(dashboard).bundle == bundleID {
			break
		}
		readyKey(dashboard, key(tea.KeyDown))
	}
	readyKey(dashboard, key(tea.KeyEnter))
	screen := strings.Join(capturedDrawn(dashboard, 120, 40), "\n")
	if wizard := newWizard(dashboard); wizard.step != WizardStepReview || !strings.Contains(screen, bundleID) {
		t.Fatalf("step %v, want the review of %s:\n%s", wizard.step, bundleID, screen)
	}
	return dashboard
}

// The project list changes under an open wizard: other clients add, remove and
// launch projects. The draft must launch the project that was chosen, or say
// that it is gone and ask again.
func TestNewSessionKeepsItsProjectWhenTheProjectListChanges(t *testing.T) {
	three := twoProjectConfig()
	three.Bundles["zeta"] = three.Bundles["hel"]
	without := func(ids ...string) func(*DashboardState) {
		return func(dashboard *DashboardState) {
			changed := *dashboard.config.Get()
			for _, id := range ids {
				changed = wzConfigWithoutBundle(&changed, id)
			}
			dashboard.SetConfig(changed)
		}
	}
	for name, test := range map[string]struct {
		configuration core.Config
		chosen        string
		change        func(*DashboardState)
		// selected is the project selected afterwards. When it is not the
		// chosen one, the wizard is back on the project step with a notice.
		selected string
	}{
		"another project added": {config(), "hel", func(dashboard *DashboardState) {
			dashboard.SetConfig(twoProjectConfig())
		}, "hel"},
		"another project launched": {three, "bifrost2", func(dashboard *DashboardState) {
			dashboard.SetLaunchRecency([]wiretypes.LaunchRecency{{BundleID: "zeta", NewestCreatedAt: "2026-08-09T00:00:00Z"}})
		}, "bifrost2"},
		"another project removed": {three, "hel", without("bifrost2"), "hel"},
		"first project removed":   {three, "bifrost2", without("bifrost2"), "hel"},
		"middle project removed":  {three, "hel", without("hel"), "zeta"},
		"last project removed":    {three, "zeta", without("zeta"), "hel"},
		"every project removed":   {three, "hel", without("bifrost2", "hel", "zeta"), ""},
		// The answer to a removal asked by a wizard that has since closed.
		"removal answered late": {three, "zeta", func(dashboard *DashboardState) {
			dashboard.ApplyRemovedBundle(999, wzConfigWithoutBundle(dashboard.config.Get(), "zeta"), "zeta")
		}, "hel"},
	} {
		for _, from := range []WizardStep{WizardStepReview, WizardStepMounts} {
			for _, covered := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/step %d/covered %t", name, from, covered), func(t *testing.T) {
					dashboard := openProjectReview(t, test.configuration, test.chosen)
					check, ok := dashboard.TakePrerequisiteCheck()
					if launch, isCheck := check.(DashboardActionPreflightCreateSession); !ok || !isCheck || launch.Launch.(DashboardActionCreateSession).BundleID != test.chosen {
						t.Fatalf("check %s", wzDebug(check))
					}
					generation := dashboard.SessionPreflightGeneration()
					if from == WizardStepMounts {
						dashboard.activateWizardControl(newWizard(dashboard), WizardControlAdd)
						if step := newWizard(dashboard).step; step != from {
							t.Fatalf("step %v, want the directory editor", step)
						}
					}
					if covered {
						coverWizard(dashboard)
					}
					test.change(dashboard)
					capturedDrawn(dashboard, 120, 40)
					if covered {
						uncoverWizard(dashboard)
					}

					screen := strings.Join(capturedDrawn(dashboard, 120, 40), "\n")
					wizard := newWizard(dashboard)
					if wizard.bundle != test.selected {
						t.Fatalf("project %q is selected, want %q", wizard.bundle, test.selected)
					}
					if test.selected == test.chosen {
						if wizard.step != from {
							t.Fatalf("step %v, want %v", wizard.step, from)
						}
						if launch := dashboard.createSessionActionWithoutClosing(wizard).(DashboardActionCreateSession); launch.BundleID != test.chosen {
							t.Fatalf("Create launches %q, want %q", launch.BundleID, test.chosen)
						}
						return
					}
					if wizard.step != WizardStepBundle || dashboard.SessionPreflightGeneration() == generation || wizard.remotePreflightInFlight {
						t.Fatalf("step %v, want the project step without the old check", wizard.step)
					}
					if name != "removal answered late" {
						notice, _ := dashboard.Notice()
						wzContains(t, notice, fmt.Sprintf("Project %s is no longer configured.", test.chosen))
					}
					if test.selected == "" {
						if focused, _ := wizard.form.Focused(); focused != WizardControlAdd {
							t.Fatalf("focus %v, want Add", focused)
						}
						return
					}
					wzContains(t, screen, test.selected+" · ")
					readyKey(dashboard, key(tea.KeyEnter))
					if launch := dashboard.createSessionActionWithoutClosing(newWizard(dashboard)).(DashboardActionCreateSession); launch.BundleID != test.selected {
						t.Fatalf("Create launches %q, want %q", launch.BundleID, test.selected)
					}
				})
			}
		}
	}
}

// A session on a bare target runs in a directory, so losing the saved project it
// never used must not send its wizard back.
func TestABareSessionReviewIgnoresARemovedProject(t *testing.T) {
	configuration := twoProjectConfig()
	configuration.Targets = map[string]core.TargetTemplate{"local": core.TargetTemplateLocalBare{}}
	dashboard := wzNewDashboard(configuration, core.NewStateState())
	readyOpenNewWizard(dashboard)
	wizard := newWizard(dashboard)
	wizard.step, wizard.projectDirectory = WizardStepReview, chat.PathInputFromValue("/work/p")
	chosen := wizard.bundle
	dashboard.SetConfig(wzConfigWithoutBundle(dashboard.config.Get(), chosen))
	if notice, ok := dashboard.Notice(); wizard.step != WizardStepReview || ok || wizard.bundle == chosen {
		t.Fatalf("step %v, project %q, notice %q", wizard.step, wizard.bundle, notice)
	}
	capturedDrawn(dashboard, 120, 40)
}

// Another target or folder must not withdraw the offer of a repository that was
// already created, or the next creation could make a second one.
func TestACreatedRepositoryIsStillOfferedForAnotherDestination(t *testing.T) {
	for name, test := range map[string]struct {
		typed, cloned string
		// offers is the repository the offer asks for; renamed is the same
		// after the folder changes, empty when that withdraws the offer.
		offers, renamed string
	}{
		"created, name from the folder":  {cloned: "me/fresh", offers: "me/fresh", renamed: "me/fresh"},
		"created, typed name":            {typed: "acme/tool", cloned: "acme/tool", offers: "acme/tool", renamed: "acme/tool"},
		"no clone, name from the folder": {offers: "fresh"},
		"no clone, typed name":           {typed: "acme/tool", offers: "acme/tool", renamed: "acme/tool"},
	} {
		open := func(t *testing.T) *DashboardState {
			on := func(host string) core.TargetTemplate {
				return core.TargetTemplateSshBare{SSH: core.SshConnection{Host: host}}
			}
			configuration := config()
			clear(configuration.Bundles)
			configuration.Targets = map[string]core.TargetTemplate{"chosen": on("alpha"), "podman": containerTarget("", "image"), "spare": on("gamma")}
			dashboard := wzNewDashboard(configuration, core.NewStateState())
			readyOpenNewWizard(dashboard)
			wizard := newWizard(dashboard)
			wizard.target, wizard.step = "chosen", WizardStepProjectDirectory
			wizard.projectDirectory = chat.PathInputFromValue("/work/fresh")
			wizard.newRepository.enabled = true
			wizard.newRepository.name = chat.PathInputFromValue(test.typed)
			if action, ok := dashboard.submitNewRepository(wizard, false).(DashboardActionCreateProject); !ok {
				t.Fatalf("no creation: %s", wzDebug(action))
			}
			reloaded := configuration
			reloaded.Targets = maps.Clone(configuration.Targets)
			reloaded.Targets["chosen"] = on("beta")
			dashboard.SetRuntimeConfig(reloaded, core.SharedSnapshot[wiretypes.RuntimeAvailability]{})
			if test.cloned != "" {
				dashboard.ApplyCreatedProjectDirectory(awaitedProject(dashboard), test.cloned, "/work/fresh")
			} else {
				dashboard.FailProjectCreation(awaitedProject(dashboard), "it is on GitHub, but it could not be cloned", true)
			}
			return dashboard
		}
		choose := func(t *testing.T, dashboard *DashboardState, target string, want WizardStep) {
			t.Helper()
			for range 3 {
				if newWizard(dashboard).step == WizardStepTarget {
					dashboard.selectWizardTarget(newWizard(dashboard), target)
				}
				if newWizard(dashboard).step == want {
					return
				}
				readyKey(dashboard, key(tea.KeyEnter))
			}
			t.Fatalf("step %v on %s, want %v", newWizard(dashboard).step, target, want)
		}
		offered := func(dashboard *DashboardState) bool {
			return strings.Contains(strings.Join(capturedDrawn(dashboard, 100, 40), "\n"), "Use the existing repository")
		}
		use := func(t *testing.T, dashboard *DashboardState, want core.CreateProjectRequest) {
			t.Helper()
			if !offered(dashboard) {
				t.Fatal("the repository is not offered")
			}
			want.UseExisting = true
			action := activateProjectControl(dashboard, WizardControlNewRepositoryUseExisting)
			wzAction(t, action, DashboardActionCreateProject{Request: want, RequestID: awaitedProject(dashboard)})
		}
		t.Run(name+"/target", func(t *testing.T) {
			dashboard := open(t)
			choose(t, dashboard, "spare", WizardStepProjectDirectory)
			use(t, dashboard, core.CreateProjectRequest{Repository: test.offers, TargetID: "spare", Directory: "/work/fresh"})
		})
		t.Run(name+"/target and folder", func(t *testing.T) {
			dashboard := open(t)
			choose(t, dashboard, "spare", WizardStepProjectDirectory)
			focusProjectControl(dashboard, WizardControlProjectDirectory)
			typeSource(dashboard, "er")
			if test.renamed == "" {
				if offered(dashboard) {
					t.Fatal("the offer outlived the folder that named it")
				}
				return
			}
			use(t, dashboard, core.CreateProjectRequest{Repository: test.renamed, TargetID: "spare", Directory: "/work/fresher"})
		})
		t.Run(name+"/name", func(t *testing.T) {
			dashboard := open(t)
			choose(t, dashboard, "chosen", WizardStepProjectDirectory)
			focusProjectControl(dashboard, WizardControlNewRepositoryName)
			typeSource(dashboard, "x")
			if offered(dashboard) {
				t.Fatal("the offer outlived its name")
			}
		})
		// A container clones the repository itself, so there is no folder to
		// name it.
		t.Run(name+"/container", func(t *testing.T) {
			dashboard := open(t)
			choose(t, dashboard, "podman", WizardStepNewBundle)
			activateProjectControl(dashboard, WizardControlProjectNew)
			if test.renamed == "" {
				if offered(dashboard) {
					t.Fatal("an unnamed repository is offered")
				}
				return
			}
			use(t, dashboard, core.CreateProjectRequest{Repository: test.renamed})
		})
	}
}

// The offer to use a repository is for the one GitHub reported. Whatever changes
// the draft, it must not turn into an offer of another repository.
func TestTheOfferedRepositoryIsTheOneGithubReported(t *testing.T) {
	const reported = "it is on GitHub, but it could not be cloned"
	open := func(t *testing.T) *DashboardState {
		t.Helper()
		configuration := config()
		clear(configuration.Bundles)
		configuration.Targets = map[string]core.TargetTemplate{
			"local":  core.TargetTemplateLocalBare{},
			"podman": containerTarget("", "image"),
			"remote": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "alpha"}},
		}
		dashboard := wzNewDashboard(configuration, core.NewStateState())
		readyOpenNewWizard(dashboard)
		return dashboard
	}
	refuse := func(t *testing.T, dashboard *DashboardState) {
		t.Helper()
		if action, ok := dashboard.submitNewRepository(newWizard(dashboard), false).(DashboardActionCreateProject); !ok {
			t.Fatalf("no creation: %s", wzDebug(action))
		}
		dashboard.FailProjectCreation(awaitedProject(dashboard), reported, true)
	}
	// inFolder has the repository refused for a folder on the remote target.
	inFolder := func(t *testing.T, name string) *DashboardState {
		t.Helper()
		dashboard := open(t)
		wizard := newWizard(dashboard)
		wizard.target, wizard.step = "remote", WizardStepProjectDirectory
		wizard.projectDirectory = chat.PathInputFromValue("/work/fresh")
		wizard.newRepository.enabled = true
		wizard.newRepository.name = chat.PathInputFromValue(name)
		refuse(t, dashboard)
		return dashboard
	}
	choose := func(dashboard *DashboardState, target string) {
		wizard := newWizard(dashboard)
		wizard.step = WizardStepTarget
		dashboard.selectWizardTarget(wizard, target)
		dashboard.advanceNewWizardStep(newWizard(dashboard))
	}
	offered := func(dashboard *DashboardState) bool {
		return strings.Contains(strings.Join(capturedDrawn(dashboard, 100, 40), "\n"), "Use the existing repository")
	}
	use := func(t *testing.T, dashboard *DashboardState, want core.CreateProjectRequest) {
		t.Helper()
		if !offered(dashboard) {
			t.Fatal("the repository is not offered")
		}
		want.UseExisting = true
		action := activateProjectControl(dashboard, WizardControlNewRepositoryUseExisting)
		wzAction(t, action, DashboardActionCreateProject{Request: want, RequestID: awaitedProject(dashboard)})
	}

	// `mj go` puts its own folder in the draft when the target is chosen.
	t.Run("mj go replaces the folder", func(t *testing.T) {
		for name, offer := range map[string]string{"": "", "acme/tool": "acme/tool"} {
			dashboard := inFolder(t, name)
			dashboard.goMode = &GoMode{Directory: "/work/launched"}
			choose(dashboard, "local")
			if offer == "" {
				if offered(dashboard) {
					t.Fatal("the offer outlived the folder that named it")
				}
				continue
			}
			use(t, dashboard, core.CreateProjectRequest{Repository: offer, TargetID: "local", Directory: "/work/launched"})
		}
	})
	t.Run("a completion changes the folder", func(t *testing.T) {
		dashboard := inFolder(t, "")
		focusProjectControl(dashboard, WizardControlProjectDirectory)
		if _, ok := readyKey(dashboard, wizardsCtrlSpace()).(DashboardActionCompletePath); !ok {
			t.Fatal("no completion")
		}
		dashboard.ApplyPathCompletions(dashboard.PathInputContext(), "/work/fresh", core.PathCompletion{Insert: wzPtr("/work/fresher/")}, nil)
		if offered(dashboard) {
			t.Fatal("the offer outlived the folder that named it")
		}
	})
	t.Run("from a container to a folder", func(t *testing.T) {
		dashboard := open(t)
		choose(dashboard, "podman")
		newWizard(dashboard).openProjects(dashboard)
		dashboard.keep(newWizard(dashboard))
		activateProjectControl(dashboard, WizardControlProjectNew)
		newWizard(dashboard).newRepository.name = chat.PathInputFromValue("acme/tool")
		refuse(t, dashboard)
		choose(dashboard, "remote")
		newWizard(dashboard).projectDirectory = chat.PathInputFromValue("/work/fresh")
		focusProjectControl(dashboard, WizardControlNewRepository)
		readyKey(dashboard, key(tea.KeySpace))
		use(t, dashboard, core.CreateProjectRequest{Repository: "acme/tool", TargetID: "remote", Directory: "/work/fresh"})
	})
	// A folder that cannot be used sends no request, so it says nothing new
	// about the repository.
	t.Run("the folder is refused", func(t *testing.T) {
		dashboard := inFolder(t, "acme/tool")
		newWizard(dashboard).projectDirectory = chat.PathInputFromValue("work")
		if action := activateProjectControl(dashboard, WizardControlNewRepositoryUseExisting); !wizardActionIsNone(action) {
			t.Fatalf("asked for %s", wzDebug(action))
		}
		newWizard(dashboard).projectDirectory = chat.PathInputFromValue("/work/fresh")
		use(t, dashboard, core.CreateProjectRequest{Repository: "acme/tool", TargetID: "remote", Directory: "/work/fresh"})
	})
	// The machine can refuse the folder too. The repository is still there.
	t.Run("the machine refuses the folder", func(t *testing.T) {
		dashboard := inFolder(t, "")
		want := core.CreateProjectRequest{Repository: "fresh", TargetID: "remote", Directory: "/work/fresh"}
		use(t, dashboard, want)
		dashboard.FailProjectCreation(awaitedProject(dashboard), "/work/fresh is not empty", false)
		use(t, dashboard, want)
	})
}

func cacheMount() core.AdditionalMount {
	return core.AdditionalMount{
		Source:      "/opt/cache",
		Destination: "/mnt/cache",
		Access:      core.MountAccessCow,
	}
}

// pressResume walks the resume wizard for the stopped session to its review
// and presses Resume.
func pressResume(t testing.TB, dashboard *DashboardState) DashboardAction {
	t.Helper()
	openResumeWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	if step := resumeWizard(dashboard).step; step != WizardStepReview {
		t.Fatalf("step %v, want Review", step)
	}
	return readyKey(dashboard, key(tea.KeyEnter))
}

// resumeLaunch is the resume launch inside the check that Resume sends.
func resumeLaunch(t testing.TB, check DashboardAction) DashboardAction {
	t.Helper()
	switch check := check.(type) {
	case DashboardActionValidateSessionMounts:
		return resumeLaunch(t, check.Launch)
	case DashboardActionPreflightResumeRepositories:
		if _, ok := check.Launch.(DashboardActionResumeSession); !ok {
			t.Fatalf("launch %s", wzDebug(check.Launch))
		}
		return check.Launch
	default:
	}
	t.Fatalf("expected the resume check, got %s", wzDebug(check))
	return nil
}

func resumeReceipt() core.ResumeRepositorySourceReceipt {
	return core.ResumeRepositorySourceReceipt{
		SessionID:        "session-1",
		BundleID:         "hel",
		CheckpointSha256: strings.Repeat("a", 64),
		Repositories:     []core.ProjectRepository{},
	}
}

// deliverResumeCheckResult is what the dashboard loop does with a result of
// the resume check (SessionMountValidation and ResumeRepositoryPreflight in
// mj-cli/src/dashboard/io.rs): it applies the result while the generation
// the check was sent under is current, and drops it otherwise. Answers
// whether the result was applied.
func deliverResumeCheckResult(dashboard *DashboardState, generation uint64, apply func(*DashboardState)) bool {
	if generation != dashboard.SessionPreflightGeneration() {
		return false
	}
	apply(dashboard)
	return true
}

// Resume on the review stays open while the check runs. A second press used
// to send a second check beside the first, with or without attached
// directories to check first.
// Hard-won: 50b85cae: Resume could send duplicate checks
func TestPressingResumeTwiceSendsOneCheck(t *testing.T) {
	for _, mounts := range [][]core.AdditionalMount{{}, {cacheMount()}} {
		withMounts := len(mounts) != 0
		session := stoppedSession()
		session.AdditionalMounts = mounts
		dashboard := dashboardWithSession(session)

		first := pressResume(t, dashboard)
		if withMounts {
			if !isValidateSessionMounts(first) {
				t.Fatalf("first %s", wzDebug(first))
			}
		} else if _, ok := first.(DashboardActionPreflightResumeRepositories); !ok {
			t.Fatalf("first %s", wzDebug(first))
		}

		wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{}, "with mounts: ", withMounts)
		wzNotice(t, dashboard, "Resume already started.")
		if step := resumeWizard(dashboard).step; step != WizardStepReview {
			t.Fatalf("step %v, want Review", step)
		}
	}
}

// Once the check has reported back, another result sent under the same
// generation is dropped. A late Ready used to close whatever the first
// result had opened and start the launch anyway.
// Hard-won: 50b85cae: late Ready could close the wrong Resume dialog and launch it
func TestALateSecondReadyIsDropped(t *testing.T) {
	for _, first := range []string{"Ready", "RawConversion", "MovedOrigin", "AttachmentFailure"} {
		session := stoppedSession()
		if first == "AttachmentFailure" {
			session.AdditionalMounts = []core.AdditionalMount{cacheMount()}
		}
		dashboard := dashboardWithSession(session)
		launch := resumeLaunch(t, pressResume(t, dashboard))
		// The dashboard loop sends the check under the generation current
		// when it receives the action.
		generation := dashboard.SessionPreflightGeneration()

		applied := deliverResumeCheckResult(dashboard, generation, func(dashboard *DashboardState) {
			switch first {
			case "Ready":
				dashboard.FinishLaunchCheck()
			case "RawConversion":
				dashboard.ShowRawConversionConfirmation(launch, resumeReceipt(), rawConversionPreview())
			case "MovedOrigin":
				dashboard.ShowRepositoryOriginDialog("session-1", "hel", strings.Repeat("b", 40),
					"https://github.com/example/old.git", "https://github.com/example/new.git", launch)
			case "AttachmentFailure":
				dashboard.ApplySessionMountPreflightFailure("/opt/cache",
					"source path /opt/cache does not exist or is not a directory")
			}
		})
		if !applied {
			t.Fatalf("%s: the first result was dropped", first)
		}
		afterFirst := wzSnapshotMode(dashboard.mode)

		late := deliverResumeCheckResult(dashboard, generation, func(dashboard *DashboardState) {
			dashboard.FinishLaunchCheck()
		})
		if late {
			t.Fatalf("%s: the late Ready was applied", first)
		}
		if !wzModeEqual(dashboard.mode, afterFirst) {
			t.Fatalf("%s: the mode changed", first)
		}
	}
}

// A second raw-conversion result for the same check is dropped instead of
// opening a second confirmation over the first. Cancel on the one
// confirmation returns to the wizard, where Resume starts a new check.
// Hard-won: 50b85cae: late raw conversion could stack another confirmation
func TestALateSecondRawConversionResultDoesNotStackADialog(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	launch := resumeLaunch(t, pressResume(t, dashboard))
	generation := dashboard.SessionPreflightGeneration()
	show := func(dashboard *DashboardState) {
		dashboard.ShowRawConversionConfirmation(launch, resumeReceipt(), rawConversionPreview())
	}

	if !deliverResumeCheckResult(dashboard, generation, show) {
		t.Fatal("the first result applies")
	}
	if deliverResumeCheckResult(dashboard, generation, show) {
		t.Fatal("the second result is dropped")
	}
	confirm, ok := dashboard.mode.(ModeConfirm)
	if !ok {
		t.Fatalf("expected the conversion confirmation, got %T", dashboard.mode)
	}
	conversion, ok := confirm.confirmation.(ConfirmationConvertRawCheckout)
	if !ok {
		t.Fatalf("expected the conversion confirmation, got %T", confirm.confirmation)
	}
	if _, ok := conversion.Previous.(ModeResume); !ok {
		t.Fatalf("the confirmation sits over another dialog: %T", conversion.Previous)
	}

	// Cancel is focused first.
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{})
	if step := resumeWizard(dashboard).step; step != WizardStepReview {
		t.Fatalf("step %v, want Review", step)
	}
	again := readyKey(dashboard, key(tea.KeyEnter))
	if _, ok := again.(DashboardActionPreflightResumeRepositories); !ok {
		t.Fatalf("again %s", wzDebug(again))
	}
}

// A failed check ends the hold, so Resume on the same review sends a new
// check. Closing the wizard ends it too: its check's result is dropped and a
// reopened wizard's Resume is not refused.
func TestResumeStartsANewCheckOnceTheFirstFailsOrTheWizardCloses(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	pressResume(t, dashboard)
	generation := dashboard.SessionPreflightGeneration()
	// What the dashboard loop does when the repository check fails.
	if !deliverResumeCheckResult(dashboard, generation, func(dashboard *DashboardState) {
		dashboard.SetNotice("Could not check checkpoint repositories: offline")
		dashboard.EndResumePreflight()
	}) {
		t.Fatal("the failure applies")
	}
	if step := resumeWizard(dashboard).step; step != WizardStepReview {
		t.Fatalf("step %v, want Review", step)
	}
	retry := readyKey(dashboard, key(tea.KeyEnter))
	if _, ok := retry.(DashboardActionPreflightResumeRepositories); !ok {
		t.Fatalf("retry %s", wzDebug(retry))
	}

	generation = dashboard.SessionPreflightGeneration()
	readyKey(dashboard, key(tea.KeyEscape))
	wzInDashboard(t, dashboard)
	if deliverResumeCheckResult(dashboard, generation, func(dashboard *DashboardState) {
		dashboard.FinishLaunchCheck()
	}) {
		t.Fatal("the closed wizard's result is dropped")
	}
	reopened := pressResume(t, dashboard)
	if _, ok := reopened.(DashboardActionPreflightResumeRepositories); !ok {
		t.Fatalf("reopened %s", wzDebug(reopened))
	}
}

func resumeProfileStepAlignsItsColumns(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.config.Mut().Profiles["kimi-1"] = wzKimiProfile()
	openResumeWizard(dashboard)
	terminal := newWizardsTerminal(120, 24)
	terminal.draw(dashboard)
	lines := terminal.lines()
	captureRender(120, 24, lines)
	row := func(needle string) string {
		index := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, needle) })
		if index < 0 {
			t.Fatalf("missing row %q in %q", needle, lines)
		}
		return lines[index]
	}
	// The session runs Codex, so the Claude and Kimi rows carry the note
	// that says the cross-harness resume drops everything but text.
	headings := row("PROFILE")
	profileColumn, harnessColumn, weeklyColumn :=
		cellColumn(headings, "PROFILE"), cellColumn(headings, "HARNESS"), cellColumn(headings, "WEEKLY")
	noteColumn := -1
	for _, profile := range []struct {
		id, harness string
		lossy       bool
	}{
		{"claude-1", "Claude Code", true},
		{"codex-1", "Codex", false},
		{"kimi-1", "Kimi Code", true},
	} {
		line := row(profile.id)
		wzSameColumn(t, cellColumn(line, profile.id), profileColumn, line)
		wzSameColumn(t, cellColumn(line, profile.harness), harnessColumn, line)
		wzSameColumn(t, cellColumn(line, "refreshing"), weeklyColumn, line)
		if profile.lossy {
			column := cellColumn(line, "(lossy: text-only transcript)")
			if column <= weeklyColumn {
				t.Fatalf("%s: the note is left of WEEKLY: %q", profile.id, line)
			}
			if noteColumn < 0 {
				noteColumn = column
			}
			wzSameColumn(t, column, noteColumn, line)
		} else {
			wzNotContains(t, line, "(lossy")
		}
	}
}

func TestTakingMovePreparationClosesOnlyAValidConfirmationHandoff(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	requestID := openMoveReview(t, dashboard)

	// A submission that arrives before preparation is ready must leave the
	// wizard open so the user can wait or reprepare the move.
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{})
	if taken := dashboard.TakeMovePreparation("session-1", nil); taken != nil {
		t.Fatal("nothing is prepared yet")
	}
	if _, ok := dashboard.mode.(ModeResume); !ok {
		t.Fatalf("mode %T, want the move wizard", dashboard.mode)
	}

	preparation := movePreparation()
	inheritedSize := core.SessionResourceAllocation(core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8 << 30})
	resumeWizard(dashboard).resourceAllocation = inheritedSize
	if preparation.Selection.ResourceAllocation != nil {
		t.Fatal("the fixture selection carries no size")
	}
	if !dashboard.ApplyMovePreparation(requestID, preparation) {
		t.Fatal("the preparation applies")
	}
	if allocation := resumeWizard(dashboard).resourceAllocation; !wzEqual(allocation, inheritedSize) {
		t.Fatalf("allocation %s, want the inherited size", wzDebugAllocation(allocation))
	}

	// A stale action for another session must not consume the confirmation.
	if taken := dashboard.TakeMovePreparation("other-session", resumeWizard(dashboard).preparation); taken != nil {
		t.Fatal("another session's handoff took the preparation")
	}
	mode, ok := dashboard.mode.(ModeResume)
	if !ok {
		t.Fatal("invalid session handoff must keep the move wizard open")
	}
	if mode.preparation == nil || !wzEqual(*mode.preparation, preparation) {
		t.Fatal("the preparation is retained")
	}

	// Once ready, one click emits execution directly. The controller then
	// takes the retained preparation as the lifecycle handoff.
	move, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionMoveSession)
	if !ok || move.PreparationRequestID != nil {
		t.Fatal("the ready review executes the move")
	}
	if taken := dashboard.TakeMovePreparation("session-1", move.PreparedMove); taken == nil || !wzEqual(*taken, preparation) {
		t.Fatal("the handoff takes the retained preparation")
	}
	wzInDashboard(t, dashboard)

	// State/lifecycle replies arriving after handoff must not resurrect the
	// confirmation modal or reapply the consumed preparation.
	dashboard.SetState(*dashboard.state.Get())
	if dashboard.ApplyMovePreparation(requestID, preparation) {
		t.Fatal("the consumed preparation was applied again")
	}
	wzInDashboard(t, dashboard)
}

// wzPreparationRequest is the preparation request a Move action carries,
// failing t when it carries none.
func wzPreparationRequest(t testing.TB, action DashboardAction, context string) uint64 {
	t.Helper()
	move, ok := action.(DashboardActionMoveSession)
	if !ok || move.PreparationRequestID == nil {
		t.Fatalf("%s, got %s", context, wzDebug(action))
	}
	return *move.PreparationRequestID
}

func TestFailedMovePreparationStaysVisibleAndRetryRequestsPreparation(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	requestID := openMoveReview(t, dashboard)
	if !dashboard.SetMovePreparationFailed("session-1", requestID, errors.New("destination is unavailable")) {
		t.Fatal("the failure applies")
	}

	mode, ok := dashboard.mode.(ModeResume)
	if !ok {
		t.Fatal("preparation failure should keep the review open")
	}
	if mode.preparing || mode.preparation != nil {
		t.Fatal("the failed preparation is neither running nor ready")
	}
	if mode.preparationError != PreparationIssueFailed("Move preparation failed: destination is unavailable") {
		t.Fatalf("error %v", mode.preparationError)
	}

	terminal := newWizardsTerminal(120, 28)
	terminal.draw(dashboard)
	rendered := strings.Join(terminal.lines(), "\n")
	wzContains(t, rendered, "Move preparation failed: destination is unavailable")
	wzContains(t, rendered, "Retry")

	retryID := wzPreparationRequest(t, readyKey(dashboard, key(tea.KeyEnter)), "retry should request preparation")
	if retryID == requestID {
		t.Fatal("Retry reused the failed request")
	}
	if !resumeWizard(dashboard).preparing || resumeWizard(dashboard).preparationError != nil {
		t.Fatal("Retry prepares again and clears the error")
	}

	preparation := movePreparation()
	if dashboard.ApplyMovePreparation(requestID, preparation) {
		t.Fatal("the failed request's late answer was applied")
	}
	if !dashboard.ApplyMovePreparation(retryID, preparation) {
		t.Fatal("the retry's answer applies")
	}
}

// Hard-won: #1372: a feed update could leave Move prepared for a discarded account.
func TestMoveRepreparesAfterFeedDisablesSelectedProfile(t *testing.T) {
	for _, alreadyPrepared := range []bool{false, true} {
		dashboard := dashboardWithSession(runningSession())
		requestID := openMoveReview(t, dashboard)
		stale := movePreparation()
		selected := resumeWizard(dashboard).destinationProfile()
		if stale.Selection.ProfileID == nil || *stale.Selection.ProfileID != selected {
			t.Fatalf("the fixture prepares %v, the wizard selects %q", stale.Selection.ProfileID, selected)
		}
		if alreadyPrepared && !dashboard.ApplyMovePreparation(requestID, stale) {
			t.Fatal("the preparation applies")
		}

		configuration := *dashboard.config.Get()
		configuration.Profiles = maps.Clone(configuration.Profiles)
		profile := configuration.Profiles[selected]
		profile.Enabled = false
		configuration.Profiles[selected] = profile
		other := configuration.Profiles["claude-1"]
		other.Enabled = false
		configuration.Profiles["claude-1"] = other
		dashboard.SetRuntimeConfig(configuration, core.SharedSnapshot[wiretypes.RuntimeAvailability]{})
		if step := resumeWizard(dashboard).step; step != WizardStepProfile {
			t.Fatalf("step %v, want Profile", step)
		}
		wizard := resumeWizard(dashboard)
		if wizard.ProfileAdvanceEnabled(dashboard) {
			t.Fatal("a removed account requires a new choice")
		}
		// The only remaining account is reached from the unavailable row by
		// selecting its provider and expanding it with the keyboard.
		readyKey(dashboard, key(tea.KeyUp))
		readyKey(dashboard, key(tea.KeyRight))
		readyKey(dashboard, key(tea.KeyRight))
		replacement := wizard.destinationProfile()
		if replacement != "codex-2" {
			t.Fatalf("replacement %q, want codex-2", replacement)
		}

		wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{})
		move, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionMoveSession)
		if !ok || move.PreparationRequestID == nil {
			t.Fatal("the replacement destination must start a new preparation")
		}
		if *move.ProfileID != replacement {
			t.Fatalf("profile %q, want %q", *move.ProfileID, replacement)
		}
		if *move.PreparationRequestID == requestID {
			t.Fatal("the new preparation reused the stale request")
		}
		if dashboard.ApplyMovePreparation(requestID, stale) {
			t.Fatal("the stale preparation was applied")
		}
	}
}

func TestStaleMovePreparationIsIgnoredAfterCancelAndReopen(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	oldRequestID := openMoveReview(t, dashboard)
	preparation := movePreparation()

	readyKey(dashboard, key(tea.KeyEscape))
	wzInDashboard(t, dashboard)
	if dashboard.ApplyMovePreparation(oldRequestID, preparation) {
		t.Fatal("a cancelled move's preparation was applied")
	}
	if dashboard.SetMovePreparationFailed("session-1", oldRequestID, errors.New("late failure")) {
		t.Fatal("a cancelled move's failure was applied")
	}

	newRequestID := openMoveReview(t, dashboard)
	if newRequestID == oldRequestID {
		t.Fatal("the reopened move reused the old request")
	}
	if dashboard.ApplyMovePreparation(oldRequestID, preparation) {
		t.Fatal("the old preparation was applied to the reopened move")
	}
	if !resumeWizard(dashboard).preparing {
		t.Fatal("the reopened move is still preparing")
	}
}

func TestStaleMovePreparationIsIgnoredAfterBackAndReenteringReview(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	oldRequestID := openMoveReview(t, dashboard)
	preparation := movePreparation()

	// Submit is disabled while loading; Tab reaches Back from the form's
	// fallback focus, past the delegation choice a Codex destination offers.
	// Returning to the target picker invalidates the request.
	for range 8 {
		if focused, ok := resumeWizard(dashboard).form.Focused(); ok && focused == WizardControlBack {
			break
		}
		readyKey(dashboard, key(tea.KeyTab))
	}
	wzFocusIs(t, &resumeWizard(dashboard).form, WizardControlBack)
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{})
	if step := resumeWizard(dashboard).step; step != WizardStepTarget {
		t.Fatalf("step %v, want Target", step)
	}
	if dashboard.ApplyMovePreparation(oldRequestID, preparation) {
		t.Fatal("the abandoned preparation was applied")
	}

	newRequestID := wzPreparationRequest(t, readyKey(dashboard, key(tea.KeyEnter)), "reentering review should request preparation")
	if newRequestID == oldRequestID {
		t.Fatal("reentering reused the old request")
	}
	if !resumeWizard(dashboard).preparing {
		t.Fatal("the review is preparing again")
	}
}

func TestQueueChoiceKeepsAReadyMoveConfirmationWhenOnlyPreparedQueueExists(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	requestID := openMoveReview(t, dashboard)
	preparation := movePreparation()
	preparation.QueuedCommands = []core.MaterializedQueuedPrompt{{
		CommandID:  "queued-1",
		Kind:       core.QueuedCommandKindPrompt{},
		Content:    []any{},
		QueuedAtMs: 1,
	}}
	if !dashboard.ApplyMovePreparation(requestID, preparation) {
		t.Fatal("the preparation applies")
	}

	// There is no queue in sessionDetails; the prepared queue still owns the
	// review checkbox and changing its disposition must preserve readiness.
	wzAction(t, readyKey(dashboard, key('q')), DashboardActionNone{})
	if resumeWizard(dashboard).discardQueue {
		t.Fatal("q keeps the queue")
	}
	if prepared := resumeWizard(dashboard).preparation; prepared == nil || !wzEqual(*prepared, preparation) {
		t.Fatal("the disposition change keeps the preparation")
	}

	move, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionMoveSession)
	if !ok || move.PreparationRequestID != nil || move.Queue == nil || *move.Queue != core.ResumeQueueDispositionStart {
		t.Fatal("the ready review executes the move and starts the queue")
	}
}

func TestMoveReviewHonorsLockedQueueRegardlessOfDraft(t *testing.T) {
	for _, locked := range []core.ResumeQueueDisposition{core.ResumeQueueDispositionStart, core.ResumeQueueDispositionDiscard} {
		dashboard := dashboardWithSession(runningSession())
		requestID := openMoveReview(t, dashboard)
		wizard := resumeWizard(dashboard)
		wizard.discardQueue = locked == core.ResumeQueueDispositionStart
		preparation := movePreparation()
		preparation.LockedQueue = &locked
		preparation.QueuedCommands = []core.MaterializedQueuedPrompt{{CommandID: "queued-1", Kind: core.QueuedCommandKindPrompt{}}}
		if !dashboard.ApplyMovePreparation(requestID, preparation) {
			t.Fatal("the preparation applies")
		}
		label := "Start 1 queued command after move"
		if locked == core.ResumeQueueDispositionDiscard {
			label = "Discard 1 queued command after move"
		}
		wzContains(t, strings.Join(drawn(dashboard, 140, 40), "\n"), label)
		before := wizard.discardQueue
		readyKey(dashboard, key('q'))
		if wizard.discardQueue != before {
			t.Fatal("shortcut changed the locked queue")
		}
		wizard.ApplyExtraInteraction(dashboard, chat.InteractionToggle[WizardControl]{ID: WizardControlDiscardQueue})
		if wizard.discardQueue != before {
			t.Fatal("checkbox changed the locked queue")
		}
		move, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionMoveSession)
		if !ok || move.Queue == nil || *move.Queue != locked {
			t.Fatalf("submitted queue %v, want %v", move.Queue, locked)
		}
	}
}

func TestRemovingAMoveAttachmentInvalidatesAndRepreparesTheReview(t *testing.T) {
	session := runningSession()
	session.AdditionalMounts = []core.AdditionalMount{cacheMount()}
	dashboard := dashboardWithSession(session)
	oldRequestID := openMoveReview(t, dashboard)
	if !dashboard.ApplyMovePreparation(oldRequestID, movePreparation()) {
		t.Fatal("the preparation applies")
	}

	// Submit wraps to the attachment list; removing the selected directory
	// changes the move selection and immediately starts a fresh preparation.
	readyKey(dashboard, key(tea.KeyTab))
	wzFocusIs(t, &resumeWizard(dashboard).form, WizardControlReviewAttachments)
	newRequestID := wzPreparationRequest(t, readyKey(dashboard, key(tea.KeyDelete)), "removing an attachment should reprepare")
	if newRequestID == oldRequestID {
		t.Fatal("the removal reused the old request")
	}
	wizard := resumeWizard(dashboard)
	if len(wizard.mounts.mounts) != 0 || wizard.preparation != nil || !wizard.preparing {
		t.Fatal("the removal empties the list and prepares again")
	}
}

// wzCapacityUsage is a probe of a host with totalMemory bytes and cores
// logical CPUs, nothing in use.
func wzCapacityUsage(totalMemory, cores uint64) *core.DeploymentCapacityUsage {
	return &core.DeploymentCapacityUsage{
		MemoryTotalBytes: totalMemory,
		LogicalCores:     cores,
		Storage:          []core.HostStorageSample{},
	}
}

func TestNewSessionDefaultsToTheLatestSizeOnItsHostAndClampsToCapacity(t *testing.T) {
	const gib = uint64(1024 * 1024 * 1024)
	state := core.NewStateState()
	state.ContainerSizes.Insert("local", core.HostContainerSize{Cpus: 24, MemoryBytes: 36 * gib})
	dashboard := wzNewDashboard(config(), state)
	dashboard.setDeploymentCapacityTargets([]core.DeploymentCapacityTarget{{
		ID:                "local",
		Host:              "local",
		TargetIDs:         []string{"podman"},
		Kind:              core.DeploymentCapacityKindHost,
		Local:             true,
		Probes:            []core.CommandSpec{},
		LocalStoragePaths: []string{},
	}})
	dashboard.applyDeploymentCapacity("local", wzCapacityUsage(48*gib, 12), nil, 0)
	setLocalContainerCapacity(dashboard,
		core.HostContainerSize{Cpus: 12, MemoryBytes: 48 * gib},
		core.HostContainerSize{Cpus: 0, MemoryBytes: 0},
		core.HostContainerSize{Cpus: 12, MemoryBytes: 48 * gib * 4 / 5},
		true)

	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	wzDefaultSizeIs(t, dashboard, core.HostContainerSize{Cpus: 12, MemoryBytes: 36 * gib})

	// A size the daemon remembers while the wizard is open is the default
	// from then on; nothing of the wizard's own holds the old one.
	reloaded := *dashboard.state.Get()
	reloaded.ContainerSizes = core.NewSnapshotMap[string, core.HostContainerSize]()
	reloaded.ContainerSizes.Insert("local", core.HostContainerSize{Cpus: 8, MemoryBytes: 24 * gib})
	dashboard.SetState(reloaded)
	wzDefaultSizeIs(t, dashboard, core.HostContainerSize{Cpus: 8, MemoryBytes: 24 * gib})
}

// wzDefaultSizeIs fails t unless the draft shows want as its default size
// while asking the daemon for none.
func wzDefaultSizeIs(t *testing.T, dashboard *DashboardState, want core.HostContainerSize) {
	t.Helper()
	wizard := newWizard(dashboard)
	if wizard.resourceAllocation != nil || wizard.sizingError != nil {
		t.Fatalf("explicit allocation %s, error %v; want none", wzDebugAllocation(wizard.resourceAllocation), wizard.sizingError)
	}
	if shown := dashboard.wizardSize(wizard); !wzEqual(shown, core.SessionResourceAllocation(core.SessionResourceAllocationContainer(want))) {
		t.Fatalf("shown size %s, want %+v", wzDebugAllocation(shown), want)
	}
}

func wizardWithCapacity(template core.TargetTemplate, remaining core.HostContainerSize) *DashboardState {
	configuration := config()
	configuration.Targets["podman"] = template
	dashboard := wzNewDashboard(configuration, core.NewStateState())
	setContainerCapacityForTargets(dashboard, []string{"podman"},
		core.HostContainerSize{Cpus: 12, MemoryBytes: 64 << 30},
		core.HostContainerSize{Cpus: 10, MemoryBytes: 20 << 30},
		remaining, true)
	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	return dashboard
}

// wzAppleContainerTarget is an Apple container target built from the
// fixture's Podman container template.
func wzAppleContainerTarget() core.TargetTemplate {
	return core.TargetTemplateAppleContainer{ContainerTemplate: *config().Targets["podman"].Container()}
}

func TestNonAppleContainerOvercommitWarnsAndCanSubmit(t *testing.T) {
	dashboard := wizardWithCapacity(config().Targets["podman"], core.HostContainerSize{Cpus: 2, MemoryBytes: 2 << 30})
	wizard := newWizard(dashboard)
	wzDefaultSizeIs(t, dashboard, core.HostContainerSize{Cpus: 4, MemoryBytes: 8 << 30})
	if !targetAdvanceEnabled(dashboard, wizard) {
		t.Fatal("an overcommit only warns")
	}
	screen := strings.Join(capturedDrawn(dashboard, 120, 30), "\n")
	if !strings.Contains(screen, "Asks for more RAM than the") || !strings.Contains(screen, "it will still start.") {
		t.Fatalf("no overcommit warning:\n%s", screen)
	}
	wzNotContains(t, screen, "more CPUs")
	readyKey(dashboard, key(tea.KeyEnter))
	if step := newWizard(dashboard).step; step == WizardStepTarget {
		t.Fatal("the overcommitted size can be submitted")
	}
}

func TestAppleContainerCpuOvercommitDoesNotWarnAndCanSubmit(t *testing.T) {
	dashboard := wizardWithCapacity(wzAppleContainerTarget(), core.HostContainerSize{Cpus: 2, MemoryBytes: 48 << 30})
	wizard := newWizard(dashboard)
	wzDefaultSizeIs(t, dashboard, core.HostContainerSize{Cpus: 4, MemoryBytes: 8 << 30})
	if !targetAdvanceEnabled(dashboard, wizard) {
		t.Fatal("a CPU overcommit can advance")
	}
	screen := strings.Join(capturedDrawn(dashboard, 120, 30), "\n")
	wzNotContains(t, screen, "more CPUs")
	wzNotContains(t, screen, "more RAM than")
	readyKey(dashboard, key(tea.KeyEnter))
	if step := newWizard(dashboard).step; step == WizardStepTarget {
		t.Fatal("the CPU overcommit can be submitted")
	}
}

func TestHardRamOvercommitBlocksSubmissionWithTheTargetsReason(t *testing.T) {
	container := *config().Targets["podman"].Container()
	apple := core.TargetTemplateAppleContainer{ContainerTemplate: *config().Targets["podman"].Container()}
	hardLimit := true
	container.MemoryHardLimit = &hardLimit
	docker := core.TargetTemplateLocalDocker{ContainerTemplate: container}
	for _, c := range []struct {
		target core.TargetTemplate
		reason string
	}{
		{apple, "Apple containers do not give freed memory back to macOS"},
		{docker, "this target is configured to enforce RAM limits"},
	} {
		dashboard := wizardWithCapacity(c.target, core.HostContainerSize{Cpus: 12, MemoryBytes: 4 << 30})
		// The default is the daemon's to refuse: the project may yet bring a
		// smaller one. So the wizard only says that it does not fit.
		wzDefaultSizeIs(t, dashboard, core.HostContainerSize{Cpus: 4, MemoryBytes: 8 << 30})
		says := func(reason string) {
			t.Helper()
			screen := strings.Join(capturedDrawn(dashboard, 200, 40), " ")
			words := strings.Join(strings.FieldsFunc(screen, func(r rune) bool { return r == ' ' || r == '│' }), " ")
			wzContains(t, words, "This launch would be refused:")
			wzContains(t, words, reason)
			wzNotContains(t, words, "will still start")
		}
		says(c.reason)
		readyKey(dashboard, key(tea.KeyEnter))
		readyKey(dashboard, key(tea.KeyEnter))
		if step := newWizard(dashboard).step; step != WizardStepReview {
			t.Fatalf("step %v, want the review", step)
		}
		says(c.reason)

		// With a container of unknown size on the host, every size is refused.
		dashboard = wizardWithCapacity(c.target, core.HostContainerSize{Cpus: 12, MemoryBytes: 4 << 30})
		setLocalContainerCapacity(dashboard,
			core.HostContainerSize{Cpus: 12, MemoryBytes: 64 << 30},
			core.HostContainerSize{Cpus: 12, MemoryBytes: 52 << 30},
			core.HostContainerSize{}, false)
		says("a live container on this host has no recorded RAM size")
		if !targetAdvanceEnabled(dashboard, newWizard(dashboard)) {
			t.Fatal("the default size is the daemon's to refuse")
		}

		// A size typed for this session is checked at once.
		dashboard = wizardWithCapacity(c.target, core.HostContainerSize{Cpus: 12, MemoryBytes: 4 << 30})
		readyKey(dashboard, key(tea.KeyTab))
		readyKey(dashboard, key(tea.KeyBackspace))
		readyKey(dashboard, key('2'))
		wizard := newWizard(dashboard)
		if wizard.resourceAllocation != nil {
			t.Fatalf("allocation %s, want none", wzDebugAllocation(wizard.resourceAllocation))
		}
		if wizard.sizingError == nil {
			t.Fatal("a hard RAM overcommit reported no error")
		}
		if message := *wizard.sizingError; !strings.Contains(message, c.reason) {
			t.Fatal(message)
		}
		if targetAdvanceEnabled(dashboard, wizard) {
			t.Fatal("a RAM overcommit cannot advance")
		}
	}
}

func TestNewContainerSizeCheckboxIsExplicitAndReachesTheCreateAction(t *testing.T) {
	dashboard := wzNewDashboard(config(), core.NewStateState())
	dashboard.setDeploymentCapacityTargets([]core.DeploymentCapacityTarget{testCapacityTarget()})
	dashboard.applyDeploymentCapacity("local", wzCapacityUsage(64<<30, 24), nil, 0)
	setLocalContainerCapacity(dashboard,
		core.HostContainerSize{Cpus: 24, MemoryBytes: 64 << 30},
		core.HostContainerSize{Cpus: 0, MemoryBytes: 0},
		core.HostContainerSize{Cpus: 24, MemoryBytes: (64 << 30) * 4 / 5},
		true)
	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	wzDefaultSizeIs(t, dashboard, core.HostContainerSize{Cpus: 4, MemoryBytes: 8 << 30})
	if newWizard(dashboard).rememberContainerSize {
		t.Fatal("saving the size is opt-in")
	}
	screen := strings.Join(capturedDrawn(dashboard, 100, 30), "\n")
	wzContains(t, screen, "Save as default sizing")
	wzContains(t, screen, "RAM left")

	readyKey(dashboard, key(tea.KeyTab))
	readyKey(dashboard, key(tea.KeyTab))
	readyKey(dashboard, key(tea.KeyTab))
	wzFocusIs(t, &newWizard(dashboard).form, WizardControlRememberContainerSize)
	readyKey(dashboard, key(' '))
	if !newWizard(dashboard).rememberContainerSize {
		t.Fatal("Space checks the box")
	}

	action := dashboard.createSessionActionWithoutClosing(newWizard(dashboard))
	if create, ok := action.(DashboardActionCreateSession); !ok || !create.RememberContainerSize || create.ResourceAllocation != nil {
		t.Fatalf("action %s, want a creation that remembers the default size", wzDebug(action))
	}
}

// An unedited size stays the daemon's to resolve: the wizard sends none, and
// shows what the daemon would pick from the configuration as it is now, the
// chosen project's size included. A typed size starts from the one shown and
// outlives a change of project.
func TestUneditedContainerSizeIsShownFromTheCurrentDefaultsAndNeverSent(t *testing.T) {
	const gib = uint64(1024 * 1024 * 1024)
	configuration := config()
	container := *configuration.Targets["podman"].Container()
	state := core.NewStateState()
	state.ContainerSizes.Insert("local", core.HostContainerSize{Cpus: 24, MemoryBytes: 36 * gib})
	dashboard := wzNewDashboard(configuration, state)
	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	wzDefaultSizeIs(t, dashboard, core.HostContainerSize{Cpus: 24, MemoryBytes: 36 * gib})

	// The configuration changes while the wizard is open.
	container.CPUs, container.Memory = wzPtr("6"), wzPtr("12g")
	configuration.Targets["podman"] = core.TargetTemplateLocalPodman{ContainerTemplate: container}
	for id, bundle := range configuration.Bundles {
		bundle.CPUs, bundle.Memory = wzPtr("16"), wzPtr("20g")
		configuration.Bundles[id] = bundle
	}
	dashboard.SetConfig(configuration)
	wzDefaultSizeIs(t, dashboard, core.HostContainerSize{Cpus: 6, MemoryBytes: 12 * gib})
	wzContains(t, strings.Join(capturedDrawn(dashboard, 120, 30), "\n"), "A project that sets its own size uses that instead.")

	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	wzDefaultSizeIs(t, dashboard, core.HostContainerSize{Cpus: 16, MemoryBytes: 20 * gib})
	wzContains(t, strings.Join(capturedDrawn(dashboard, 120, 30), "\n"), "(the project's default size)")
	if create, ok := dashboard.createSessionActionWithoutClosing(newWizard(dashboard)).(DashboardActionCreateSession); !ok || create.ResourceAllocation != nil {
		t.Fatalf("creation %+v, want one without a size", create)
	}

	wizard := newWizard(dashboard)
	wizard.step = WizardStepTarget
	wizard.form.Focus(WizardControlResourceCpu)
	capturedDrawn(dashboard, 120, 30)
	// Moving the cursor chooses no size; typing goes in where it was left.
	readyKey(dashboard, key(tea.KeyLeft))
	wzDefaultSizeIs(t, dashboard, core.HostContainerSize{Cpus: 6, MemoryBytes: 12 * gib})
	readyKey(dashboard, key('1'))
	want := core.SessionResourceAllocation(core.SessionResourceAllocationContainer{Cpus: 16, MemoryBytes: 12 * gib})
	if allocation := newWizard(dashboard).resourceAllocation; !wzEqual(allocation, want) {
		t.Fatalf("typed allocation %s, want %s", wzDebugAllocation(allocation), wzDebugAllocation(want))
	}
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	if create, ok := dashboard.createSessionActionWithoutClosing(newWizard(dashboard)).(DashboardActionCreateSession); !ok || !wzEqual(create.ResourceAllocation, want) {
		t.Fatalf("creation %+v, want the typed size", create)
	}
}

// Leaving the wizard asks before it discards a typed size. A default that
// changed while it was open is not one, nor is a size dropped with its target.
func TestOnlyATypedSizeIsADraftToDiscard(t *testing.T) {
	configuration := config()
	configuration.Targets["another"] = configuration.Targets["podman"]
	open := func() *DashboardState {
		dashboard := wzNewDashboard(configuration, core.NewStateState())
		readyOpenNewWizard(dashboard)
		readyKey(dashboard, key(tea.KeyEnter))
		newWizard(dashboard).form.Focus(WizardControlResourceCpu)
		capturedDrawn(dashboard, 120, 30)
		readyKey(dashboard, key(tea.KeyLeft))
		return dashboard
	}
	leavingAsks := func(dashboard *DashboardState) bool {
		readyKey(dashboard, key(tea.KeyEscape))
		return dashboard.dialogConfirmationOpen()
	}

	dashboard := open()
	changed := config()
	container := *config().Targets["podman"].Container()
	container.CPUs, container.Memory = wzPtr("6"), wzPtr("12g")
	changed.Targets["another"] = core.TargetTemplateLocalPodman{ContainerTemplate: container}
	changed.Targets["podman"] = changed.Targets["another"]
	dashboard.SetConfig(changed)
	readyKey(dashboard, key(tea.KeyLeft))
	wzDefaultSizeIs(t, dashboard, core.HostContainerSize{Cpus: 6, MemoryBytes: 12 * gib})
	if leavingAsks(dashboard) {
		t.Fatal("asks about a default size that changed")
	}

	dashboard = open()
	readyKey(dashboard, key('1'))
	if !leavingAsks(dashboard) {
		t.Fatal("discards a typed size without asking")
	}

	// Typing the shown size back still chooses it: the project cannot change it now.
	dashboard = open()
	readyKey(dashboard, key('1'))
	readyKey(dashboard, key(tea.KeyBackspace))
	if allocation := newWizard(dashboard).resourceAllocation; allocation == nil {
		t.Fatal("the retyped size is not chosen")
	}
	if !leavingAsks(dashboard) {
		t.Fatal("discards a retyped size without asking")
	}

	dashboard = open()
	readyKey(dashboard, key('1'))
	wizard := newWizard(dashboard)
	other := map[string]string{"another": "podman", "podman": "another"}[wizard.target]
	dashboard.selectWizardTarget(wizard, other)
	capturedDrawn(dashboard, 120, 30)
	if leavingAsks(dashboard) {
		t.Fatal("asks about a size dropped with its target")
	}
}

// A typed size and its errors belong to the target they were typed for. A
// reload that removes that target selects another one, and must then start the
// size over as choosing a row does: the daemon refuses a size on a bare target.
func TestReplacingATargetOnReloadDropsItsTypedSize(t *testing.T) {
	saved := core.SessionResourceAllocation(core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 16 * gib})
	replacements := map[string]core.TargetTemplate{
		"local bare":        core.TargetTemplateLocalBare{},
		"remote bare":       core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "alpha"}},
		"another container": core.TargetTemplateLocalDocker{ContainerTemplate: *config().Targets["podman"].Container()},
	}
	for _, kind := range []string{"new", "restore", "resume", "move"} {
		for name, replacement := range replacements {
			for _, covered := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/covered %t", kind, name, covered), func(t *testing.T) {
					// The replacement sorts after podman, so a target kept as a
					// position in the list would also have pointed past its end.
					configuration := config()
					configuration.Targets["spare"] = replacement
					var dashboard *DashboardState
					switch kind {
					case "new":
						dashboard = wzNewDashboard(configuration, core.NewStateState())
						readyOpenNewWizard(dashboard)
					case "restore":
						dashboard = wzNewDashboard(configuration, core.NewStateState())
						dashboard.beginArchiveRestore("wiki-1", "Pomegranate work", nil, wzPtr("podman"))
					default:
						session := stoppedSession()
						if kind == "move" {
							session = runningSession()
						}
						session.ResourceAllocation = saved
						dashboard = dashboardWithSession(session)
						dashboard.SetConfig(configuration)
						if kind == "move" {
							dashboard.FocusSessions()
							dashboard.beginMove()
						} else {
							dashboard.BeginResumeFor(session.ID)
						}
					}
					readyKey(dashboard, key(tea.KeyEnter))
					wizard := dashboard.openWizard()
					wizard.FormMut().Focus(WizardControlResourceCpu)
					capturedDrawn(dashboard, 120, 30)
					readyKey(dashboard, key(tea.KeyLeft))
					readyKey(dashboard, key('1'))
					typed := wizard.ResourceAllocation()
					if wizard.TargetID(dashboard) != "podman" || typed == nil || wzEqual(typed, saved) {
						t.Fatalf("size %s on %s, want a typed one on podman", wzDebugAllocation(typed), wizard.TargetID(dashboard))
					}
					wizard.MountsMut().mounts = []core.AdditionalMount{{Source: "/opt/cache", Destination: "/mnt/cache", Access: core.MountAccessRo}}
					if covered {
						coverWizard(dashboard)
					}

					reloaded := configuration
					reloaded.Targets = map[string]core.TargetTemplate{"spare": replacement}
					dashboard.SetConfig(reloaded)
					capturedDrawn(dashboard, 120, 40)
					if covered {
						uncoverWizard(dashboard)
					}

					container := name == "another container"
					// A resumed or moved session starts from its own size again.
					var want core.SessionResourceAllocation
					if container && (kind == "resume" || kind == "move") {
						want = saved
					}
					if id := wizard.TargetID(dashboard); id != "spare" || !wzEqual(wizard.ResourceAllocation(), want) {
						t.Fatalf("draft size %s on %s, want %s on spare", wzDebugAllocation(wizard.ResourceAllocation()), id, wzDebugAllocation(want))
					}
					var size core.SessionResourceAllocation
					var mounts []core.AdditionalMount
					switch kind {
					case "new":
						launch := dashboard.createSessionActionWithoutClosing(newWizard(dashboard)).(DashboardActionCreateSession)
						size, mounts = launch.ResourceAllocation, launch.AdditionalMounts
					case "restore":
						action := dashboard.preflightResumeSessionAction(resumeWizard(dashboard))
						if check, ok := action.(DashboardActionValidateSessionMounts); ok {
							action = check.Launch
						}
						launch := action.(DashboardActionRestoreArchivedSession)
						size, mounts = launch.ResourceAllocation, launch.AdditionalMounts
					default:
						selection := resumeWizard(dashboard).moveSelection(dashboard)
						size = selection.ResourceAllocation
						if selection.AdditionalMounts != nil {
							mounts = *selection.AdditionalMounts
						}
					}
					if !wzEqual(size, want) || (len(mounts) != 0) != container {
						t.Fatalf("the request asks for size %s and directories %v", wzDebugAllocation(size), mounts)
					}
				})
			}
		}
	}
}

// `mj go` opens the wizard on its recipe. The recipe's size is for the recipe's
// target, so another target starts without it.
func TestAGoRecipesSizeStaysWithItsTarget(t *testing.T) {
	size := core.SessionResourceAllocation(core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8 * gib})
	for _, target := range []string{"podman", "removed"} {
		configuration := config()
		configuration.Targets["localhost"] = core.TargetTemplateLocalBare{}
		dashboard := wzNewDashboard(configuration, core.NewStateState())
		dashboard.goMode = &GoMode{Directory: "/work/p", Recipe: &core.GoRecipe{ProfileID: "claude-1", TargetID: target, ResourceAllocation: size}}
		dashboard.changeGoSetup()
		wantTarget, want := target, size
		if target == "removed" {
			wantTarget, want = "localhost", nil
		}
		launch := dashboard.createSessionActionWithoutClosing(newWizard(dashboard)).(DashboardActionCreateSession)
		if launch.TargetTemplateID != wantTarget || !wzEqual(launch.ResourceAllocation, want) {
			t.Fatalf("recipe for %s: size %s on %s", target, wzDebugAllocation(launch.ResourceAllocation), launch.TargetTemplateID)
		}
	}
}

// A configuration can arrive with the answer to a project change that another
// wizard asked for. It must not move an open Resume to another target.
func TestResumeKeepsItsTargetWhenTheTargetListChanges(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.BeginResumeFor("session-1")
	more := config()
	more.Targets["docker"] = core.TargetTemplateLocalDocker{ContainerTemplate: *more.Targets["podman"].Container()}
	dashboard.ApplyRemovedBundle(999, more, "other")
	if id := resumeWizard(dashboard).TargetID(dashboard); id != "podman" {
		t.Fatalf("Resume names %s, want podman", id)
	}
	fewer := more
	fewer.Targets = map[string]core.TargetTemplate{"docker": more.Targets["docker"]}
	resumeWizard(dashboard).step = WizardStepReview
	dashboard.ApplyRemovedBundle(999, fewer, "other")
	capturedDrawn(dashboard, 120, 40)
	if wizard := resumeWizard(dashboard); wizard.TargetID(dashboard) != "docker" || wizard.step != WizardStepTarget {
		t.Fatalf("step %v on %s, want the target step on docker", wizard.step, wizard.TargetID(dashboard))
	}
}

// A provider selection on the profile step does not depend on the target, so
// replacing the target asks for it again instead of dropping it.
func TestReplacingATargetOnReloadKeepsAPendingProviderSelection(t *testing.T) {
	configuration := config()
	configuration.Targets["spare"] = core.TargetTemplateLocalBare{}
	dashboard := wzNewDashboard(configuration, core.NewStateState())
	dashboard.quotaProviders.settle()
	openNewSessionWizard(dashboard)
	wizard := newWizard(dashboard)
	for range wizard.ProfileListLen(dashboard) {
		if wizard.selectedProvider(dashboard) != nil {
			break
		}
		readyKey(dashboard, key(tea.KeyDown))
	}
	asked, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile)
	if !ok {
		t.Fatal("no provider selection was asked for")
	}
	configuration.Targets = map[string]core.TargetTemplate{"spare": configuration.Targets["spare"]}
	dashboard.SetConfig(configuration)
	again, _ := dashboard.TakePrerequisiteCheck()
	repeated, ok := again.(DashboardActionSelectProviderProfile)
	if !ok || repeated.Generation == asked.Generation || repeated.Request.Provider != asked.Request.Provider || wizard.target != "spare" {
		t.Fatalf("after the reload: %s on %s", wzDebug(again), wizard.target)
	}
}

// A session's own size typed back is the size it had.
func TestRestoringASessionsOwnSizeLeavesNothingToDiscard(t *testing.T) {
	session := stoppedSession()
	session.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 16 * gib}
	state := core.NewStateState()
	state.Sessions.Insert(session.ID, session)
	dashboard := wzNewDashboard(config(), state)
	publishFixtureVerdicts(dashboard)
	dashboard.BeginResumeFor("session-1")
	readyKey(dashboard, key(tea.KeyEnter))
	resumeWizard(dashboard).form.Focus(WizardControlResourceCpu)
	capturedDrawn(dashboard, 120, 30)
	readyKey(dashboard, key('1'))
	readyKey(dashboard, key(tea.KeyBackspace))
	readyKey(dashboard, key(tea.KeyEscape))
	if dashboard.dialogConfirmationOpen() {
		t.Fatal("asks about the size the session already had")
	}
}

// The daemon also refuses a default below the minimum, on every host and
// before it looks at the RAM left.
func TestDefaultSizeBelowTheMinimumIsSaidToBeRefused(t *testing.T) {
	configuration := config()
	container := *configuration.Targets["podman"].Container()
	container.CPUs, container.Memory = wzPtr("1"), wzPtr("8g")
	configuration.Targets["podman"] = core.TargetTemplateLocalPodman{ContainerTemplate: container}
	// No capacity reading has arrived.
	dashboard := wzNewDashboard(configuration, core.NewStateState())
	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	wzContains(t, strings.Join(capturedDrawn(dashboard, 120, 30), "\n"), "This launch would be refused: CPU must be at least 2.")

	setLocalContainerCapacity(dashboard,
		core.HostContainerSize{Cpus: 12, MemoryBytes: 64 << 30},
		core.HostContainerSize{Cpus: 10, MemoryBytes: 50 << 30},
		core.HostContainerSize{Cpus: 2, MemoryBytes: 2 << 30}, true)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	screen := strings.Join(capturedDrawn(dashboard, 120, 30), "\n")
	wzContains(t, screen, "This launch would be refused: CPU must be at least 2.")
	wzNotContains(t, screen, "will still start")
}

// A resumed session may already be counted in what is left, so its wizard
// predicts neither a refusal nor, where RAM is enforced, a start.
func TestResumeOnAnEnforcedHostPromisesNothing(t *testing.T) {
	for _, c := range []struct {
		target   core.TargetTemplate
		promised bool
	}{
		{wzAppleContainerTarget(), false},
		{config().Targets["podman"], true},
	} {
		configuration := config()
		configuration.Targets["podman"] = c.target
		session := stoppedSession()
		// Below the minimum for a new session, which this one may keep.
		session.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 1, MemoryBytes: 16 * gib}
		state := core.NewStateState()
		state.Sessions.Insert(session.ID, session)
		dashboard := wzNewDashboard(configuration, state)
		setLocalContainerCapacity(dashboard,
			core.HostContainerSize{Cpus: 12, MemoryBytes: 64 << 30},
			core.HostContainerSize{Cpus: 10, MemoryBytes: 50 << 30},
			core.HostContainerSize{Cpus: 2, MemoryBytes: 2 << 30}, true)
		publishFixtureVerdicts(dashboard)
		dashboard.BeginResumeFor("session-1")
		readyKey(dashboard, key(tea.KeyEnter))
		if step := resumeWizard(dashboard).step; step != WizardStepTarget {
			t.Fatalf("step %v, want the target step", step)
		}
		screen := strings.Join(capturedDrawn(dashboard, 120, 30), "\n")
		if promised := strings.Contains(screen, "will still start"); promised != c.promised {
			t.Fatalf("says it will start: %t, want %t:\n%s", promised, c.promised, screen)
		}
		wzNotContains(t, screen, "would be refused")
	}
}

func TestUnknownLiveContainerCapacityWarnsInsteadOfBlockingNonAppleTargets(t *testing.T) {
	session := runningSession()
	session.Target = core.TargetLocatorLocalPodman{ContainerID: "unknown-size"}
	session.ResourceAllocation = nil
	state := core.NewStateState()
	state.Sessions.Insert(session.ID, session)
	dashboard := wzNewDashboard(config(), state)
	dashboard.setDeploymentCapacityTargets([]core.DeploymentCapacityTarget{testCapacityTarget()})
	dashboard.applyDeploymentCapacity("local", wzCapacityUsage(64<<30, 24), nil, 0)
	setLocalContainerCapacity(dashboard,
		core.HostContainerSize{Cpus: 24, MemoryBytes: 64 << 30},
		core.HostContainerSize{Cpus: 24, MemoryBytes: (64 << 30) * 4 / 5},
		core.HostContainerSize{Cpus: 0, MemoryBytes: 0},
		false)

	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))

	wizard := newWizard(dashboard)
	wzDefaultSizeIs(t, dashboard, core.HostContainerSize{Cpus: 4, MemoryBytes: 8 << 30})
	if !targetAdvanceEnabled(dashboard, wizard) {
		t.Fatal("unknown capacity only warns")
	}
	screen := strings.Join(capturedDrawn(dashboard, 100, 30), "\n")
	wzContains(t, screen, "RAM left unavailable")
	wzNotContains(t, screen, "RAM left: 0")
	wzNotContains(t, screen, "will still start")
}

// Hard-won: d27eb9f56: the TUI ignored daemon reservations while sizing a new session.
func TestTerminalHeadroomComesFromTheDaemonsReservationAdjustedCapacity(t *testing.T) {
	dashboard := wzNewDashboard(config(), core.NewStateState())
	dashboard.setDeploymentCapacityTargets([]core.DeploymentCapacityTarget{testCapacityTarget()})
	usage := wzCapacityUsage(64<<30, 10)
	usage.CPUPercent = wzPtr(uint8(20))
	usage.MemoryUsedBytes = 16 << 30
	dashboard.applyDeploymentCapacity("local", usage, nil, 0)
	setLocalContainerCapacity(dashboard,
		core.HostContainerSize{Cpus: 10, MemoryBytes: 64 << 30},
		core.HostContainerSize{Cpus: 8, MemoryBytes: 16 << 30},
		core.HostContainerSize{Cpus: 2, MemoryBytes: (64<<30)*4/5 - (16 << 30)},
		true)

	capacity := dashboard.hostContainerCapacity("podman")
	if capacity == nil {
		t.Fatal("the podman host has capacity")
	}
	if capacity.Remaining.Cpus != 2 {
		t.Fatalf("remaining CPUs %d, want 2", capacity.Remaining.Cpus)
	}
	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	screen := strings.Join(capturedDrawn(dashboard, 100, 30), "\n")
	wzContains(t, screen, "2 CPUs")
}

func TestResumeKeepsTheSessionsSizeInsteadOfTheHostsLatestSize(t *testing.T) {
	const gib = uint64(1024 * 1024 * 1024)
	session := stoppedSession()
	session.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 16 * gib}
	state := core.NewStateState()
	state.Sessions.Insert(session.ID, session)
	state.ContainerSizes.Insert("local", core.HostContainerSize{Cpus: 12, MemoryBytes: 48 * gib})
	dashboard := wzNewDashboard(config(), state)

	publishFixtureVerdicts(dashboard)
	dashboard.BeginResumeFor("session-1")
	readyKey(dashboard, key(tea.KeyEnter))
	mode, ok := dashboard.mode.(ModeResume)
	if !ok {
		t.Fatal("expected resume wizard on target step")
	}
	if !wzEqual(mode.resourceAllocation, core.SessionResourceAllocation(core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 16 * gib})) {
		t.Fatalf("allocation %s", wzDebugAllocation(mode.resourceAllocation))
	}
}

func TestResumeKeepsALegacyAllocationBelowTheNewSessionMinimum(t *testing.T) {
	session := stoppedSession()
	session.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 1, MemoryBytes: 2 << 30}
	state := core.NewStateState()
	state.Sessions.Insert(session.ID, session)
	dashboard := wzNewDashboard(config(), state)

	publishFixtureVerdicts(dashboard)
	dashboard.BeginResumeFor("session-1")
	readyKey(dashboard, key(tea.KeyEnter))

	mode, ok := dashboard.mode.(ModeResume)
	if !ok {
		t.Fatal("expected resume wizard on target step")
	}
	if !wzEqual(mode.resourceAllocation, core.SessionResourceAllocation(core.SessionResourceAllocationContainer{Cpus: 1, MemoryBytes: 2 << 30})) {
		t.Fatalf("allocation %s", wzDebugAllocation(mode.resourceAllocation))
	}
	if mode.sizingError != nil {
		t.Fatalf("sizing error %q", *mode.sizingError)
	}
}

func TestCancellingAWizardInvalidatesChecksBeforeReopeningTheSameForm(t *testing.T) {
	dashboard := wzNewDashboard(config(), core.NewStateState())
	readyOpenNewWizard(dashboard)
	pending := dashboard.SessionPreflightGeneration()
	readyKey(dashboard, key(tea.KeyEscape))
	readyOpenNewWizard(dashboard)
	if _, ok := dashboard.mode.(ModeNew); !ok {
		t.Fatalf("mode %T, want the new-session wizard", dashboard.mode)
	}
	if pending == dashboard.SessionPreflightGeneration() {
		t.Fatal("cancelling must invalidate the pending checks")
	}
}

// The host resolves `~` and links before the mount is accepted, so a source
// the shared mount check refuses only shows after resolution; the wizard
// must say so on the entry rather than return to the review with a mount the
// session would refuse.
func TestAResolvedMountSourceTheSharedCheckRefusesStaysOnTheEntry(t *testing.T) {
	dashboard := dashboardAtMountEditor("~/cache")
	context := askPath(t, dashboard)
	if action := dashboard.ApplyResolvedMountSource(context, "~/cache", "/remote/cache,readonly", nil, nil); !wizardActionIsNone(action) {
		t.Fatalf("action %s, want none", wzDebug(action))
	}
	mounts := wizardMounts(dashboard)
	if len(mounts.mounts) != 0 {
		t.Fatalf("a refused source was attached: %+v", mounts.mounts)
	}
	if mode, ok := dashboard.mode.(ModeNew); !ok || mode.step != WizardStepMounts {
		t.Fatalf("the wizard left the mount entry: %T", dashboard.mode)
	}
	if mounts.error == nil || !strings.Contains(*mounts.error, "/remote/cache,readonly") {
		t.Fatalf("the entry shows no refusal naming the source: %v", mounts.error)
	}
}

func TestHomeMountApplyUsesResolvedSourceAndIgnoresChangedDestination(t *testing.T) {
	dashboard := dashboardAtMountEditor("~/cache")
	context := askPath(t, dashboard)
	newWizard(dashboard).mounts.destination.SetValue("/mnt/newer")
	dashboard.ApplyResolvedMountSource(context, "~/cache", "/remote/cache", nil, nil)
	if mounts := wizardMounts(dashboard).mounts; len(mounts) != 0 {
		t.Fatalf("a resolution for a changed entry was applied: %+v", mounts)
	}
	context = askPath(t, dashboard)
	dashboard.ApplyResolvedMountSource(context, "~/cache", "/remote/cache", nil, nil)
	mounts := wizardMounts(dashboard).mounts
	if len(mounts) == 0 || mounts[0].Source != "/remote/cache" || mounts[0].Destination != "/mnt/newer" {
		t.Fatalf("mounts %+v", mounts)
	}
}

func TestRevisitingOrReselectingATargetPreservesEditedResources(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	dashboard.beginNew()
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyTab))
	replaceResourceText(dashboard, "4")
	readyKey(dashboard, wzBackTab())
	edited := newWizard(dashboard).resourceAllocation
	readyKey(dashboard, key(tea.KeyHome))
	wizard := newWizard(dashboard)
	if !wzEqual(wizard.resourceAllocation, edited) {
		t.Fatalf("allocation %s, want %s", wzDebugAllocation(wizard.resourceAllocation), wzDebugAllocation(edited))
	}
	wizard.form.Focus(WizardControlBack)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	wizard = newWizard(dashboard)
	if wizard.step != WizardStepTarget {
		t.Fatalf("step %v, want Target", wizard.step)
	}
	if !wzEqual(wizard.resourceAllocation, edited) {
		t.Fatalf("allocation %s, want %s", wzDebugAllocation(wizard.resourceAllocation), wzDebugAllocation(edited))
	}
}

// wzLocalBareConfig is the fixture with its targets replaced by one bare
// local target, `local`.
func wzLocalBareConfig() core.Config {
	configuration := config()
	configuration.Targets = map[string]core.TargetTemplate{"local": core.TargetTemplateLocalBare{}}
	return configuration
}

func TestRawReviewWaitsForWorktreeInspectionAndPreservesExplicitSelection(t *testing.T) {
	dashboard := wzNewDashboard(wzLocalBareConfig(), core.NewStateState())
	dashboard.beginNew()
	wizard := newWizard(dashboard)
	wizard.step = WizardStepReview
	wizard.projectDirectory = chat.PathInputFromValue("/work/main")
	if check, _ := dashboard.TakePrerequisiteCheck(); !isValidateProjectDirectory(check) {
		t.Fatalf("check %s, want a project directory validation", wzDebug(check))
	}
	context := dashboard.PathInputContext()
	resolved := core.ManagedWorktreeOptions{Available: true, DefaultCreate: true}
	dashboard.ApplyResolvedProjectDirectory(context, "/work/main", "/work/main", resolved, nil, nil)
	wizard = newWizard(dashboard)
	if !wizard.createManagedWorktree {
		t.Fatal("the inspection's default turns the managed worktree on")
	}
	wizard.form.Focus(WizardControlCreateManagedWorktree)
	readyKey(dashboard, key(' '))
	if newWizard(dashboard).createManagedWorktree {
		t.Fatal("Space turns the managed worktree off")
	}
	// Revalidating an unchanged directory keeps the explicit override.
	dashboard.ApplyResolvedProjectDirectory(context, "/work/main", "/work/main", resolved, nil, nil)
	wizard = newWizard(dashboard)
	if wizard.createManagedWorktree {
		t.Fatal("revalidation overrode the explicit choice")
	}
	wizard.form.Focus(WizardControlSubmit)
	action := readyKey(dashboard, key(tea.KeyEnter))
	create, ok := action.(DashboardActionCreateSession)
	if !ok || create.CreateManagedWorktree == nil || *create.CreateManagedWorktree ||
		create.ProjectDirectory == nil || filepath.Clean(*create.ProjectDirectory) != filepath.Clean("/work/main") {
		t.Fatalf("action %s", wzDebug(action))
	}
}

func isValidateProjectDirectory(action DashboardAction) bool {
	_, ok := action.(DashboardActionValidateProjectDirectory)
	return ok
}

func TestWorktreeInspectionIgnoresOldDirectoriesAndAllowsLinkedCheckoutOptIn(t *testing.T) {
	dashboard := wzNewDashboard(wzLocalBareConfig(), core.NewStateState())
	dashboard.beginNew()
	wizard := newWizard(dashboard)
	wizard.step = WizardStepReview
	wizard.projectDirectory = chat.PathInputFromValue("/work/main")
	dashboard.TakePrerequisiteCheck()
	oldContext := dashboard.PathInputContext()
	newWizard(dashboard).projectDirectory = chat.PathInputFromValue("/work/linked")
	dashboard.ApplyResolvedProjectDirectory(oldContext, "/work/main", "/work/main",
		core.ManagedWorktreeOptions{Available: true, DefaultCreate: true}, nil, nil)
	if options := newWizard(dashboard).worktreeOptions; options != nil {
		t.Fatalf("an old directory's inspection was applied: %+v", *options)
	}
	newWizard(dashboard).remotePreflightInFlight = false
	dashboard.TakePrerequisiteCheck()
	dashboard.ApplyResolvedProjectDirectory(dashboard.PathInputContext(), "/work/linked", "/work/linked",
		core.ManagedWorktreeOptions{Available: true, DefaultCreate: false}, nil, nil)
	wizard = newWizard(dashboard)
	if wizard.createManagedWorktree {
		t.Fatal("a linked checkout defaults to no managed worktree")
	}
	wizard.form.Focus(WizardControlCreateManagedWorktree)
	readyKey(dashboard, key(' '))
	newWizard(dashboard).form.Focus(WizardControlSubmit)
	action := readyKey(dashboard, key(tea.KeyEnter))
	if create, ok := action.(DashboardActionCreateSession); !ok || create.CreateManagedWorktree == nil || !*create.CreateManagedWorktree {
		t.Fatalf("action %s, want a creation with a managed worktree", wzDebug(action))
	}
}

// An answer that a runtime is gone removes it from the open picker, and an
// answer that it is back returns it, with no transient checking UI.
func TestAvailabilityAnswersChangeTheOpenPickerOnlyWhenTheyDiffer(t *testing.T) {
	configuration := standardLocalTargetsConfig()
	clear(configuration.DefaultTargets)
	dashboard := wzNewDashboard(configuration, core.NewStateState())
	wzAction(t, dashboard.TakeAvailabilityCheck(), DashboardActionCheckAvailability{})
	openNewSessionWizard(dashboard)
	wzAction(t, dashboard.TakeAvailabilityCheck(), DashboardActionCheckAvailability{})
	dashboard.HandleKey(key(tea.KeyEnter))
	before := strings.Join(drawn(dashboard, 160, 40), "\n")
	wzContains(t, before, "docker")
	wzNotContains(t, before, "checking")

	answerAvailability(dashboard, func(dashboard *DashboardState) wiretypes.RuntimeAvailability {
		return availabilityAnswer(dashboard, []string{"docker"}, nil)
	})
	gone := strings.Join(drawn(dashboard, 160, 40), "\n")
	if !strings.Contains(gone, "docker: docker is not installed here.") {
		t.Fatalf("a configured runtime that is gone is named: %s", gone)
	}
	wzNotContains(t, gone, "unavailable")

	answerAvailability(dashboard, func(dashboard *DashboardState) wiretypes.RuntimeAvailability {
		return availabilityAnswer(dashboard, nil, nil)
	})
	back := strings.Join(drawn(dashboard, 160, 40), "\n")
	wzNotContains(t, back, "not installed")
	if !dashboard.targetOffered("docker") {
		t.Fatal("the returned runtime is offered again")
	}
}

// Hard-won: #1370: an availability answer left a stale profile index, closed a mid-launch wizard, and raced first-run setup.
func TestAvailabilityAnswersUpdateAWizardAndSpareALaunch(t *testing.T) {
	dashboard := wzNewDashboard(config(), core.NewStateState())
	dashboard.HoldAvailabilityCheck()
	if check := dashboard.TakeAvailabilityCheck(); check != nil {
		t.Fatalf("nothing is checked while first-run setup decides: %s", wzDebug(check))
	}
	dashboard.ReleaseAvailabilityCheck()
	wzAction(t, dashboard.TakeAvailabilityCheck(), DashboardActionCheckAvailability{}, "the startup check starts once setup is done")
	openNewSessionWizard(dashboard)
	offered := 0
	for range dashboard.offeredProfiles() {
		offered++
	}
	last := offered - 1
	chosen, ok := dashboard.nthOfferedProfile(last)
	if !ok {
		t.Fatal("the last offered profile exists")
	}
	newWizard(dashboard).profile = profileChoiceProfile(chosen)
	first, ok := dashboard.nthOfferedProfile(0)
	if !ok {
		t.Fatal("the first offered profile exists")
	}
	answerAvailability(dashboard, func(dashboard *DashboardState) wiretypes.RuntimeAvailability {
		answer := availabilityAnswer(dashboard, nil, nil)
		answer.Profiles[first] = wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictMissing, Reason: "gone"}
		return answer
	})
	if profile := newWizard(dashboard).profile; profile != profileChoiceProfile(chosen) {
		t.Fatalf("the wizard keeps its choice: %+v, want %q", profile, chosen)
	}
	drawn(dashboard, 140, 40)

	newWizard(dashboard).step = WizardStepLaunching
	answerAvailability(dashboard, func(dashboard *DashboardState) wiretypes.RuntimeAvailability {
		answer := availabilityAnswer(dashboard, nil, nil)
		for id := range answer.Profiles {
			answer.Profiles[id] = wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictMissing, Reason: "gone"}
		}
		return answer
	})
	if step := newWizard(dashboard).step; step != WizardStepLaunching {
		t.Fatalf("a submitted launch is left to its own preflight: step %v", step)
	}
	drawn(dashboard, 140, 40)
}

// A runtime the wizard already chose that turns out to be gone sends the
// wizard back to the target step with the reason, rather than launching on
// it or silently swapping in another.
func TestAChosenRuntimeThatDisappearsReturnsTheWizardToItsStep(t *testing.T) {
	configuration := standardLocalTargetsConfig()
	clear(configuration.DefaultTargets)
	dashboard := wzNewDashboard(configuration, core.NewStateState())

	openNewSessionWizard(dashboard)
	wizard := newWizard(dashboard)
	wizard.target = "docker"
	wizard.step = WizardStepBundle
	answerAvailability(dashboard, func(dashboard *DashboardState) wiretypes.RuntimeAvailability {
		return availabilityAnswer(dashboard, []string{"docker"}, nil)
	})
	wizard = newWizard(dashboard)
	if wizard.step != WizardStepTarget {
		t.Fatalf("step %v, want Target", wizard.step)
	}
	if wizard.target == "docker" {
		t.Fatal("the gone runtime is still selected")
	}
	if notice, ok := dashboard.Notice(); !ok || !strings.Contains(notice, "docker is no longer available") {
		t.Fatalf("notice %q (%t)", notice, ok)
	}
}

func replaceResourceText(dashboard *DashboardState, text string) {
	readyKey(dashboard, key(tea.KeyEnd))
	readyKey(dashboard, tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl})
	typeSource(dashboard, text)
}

// wzStateWith is State::default holding sessions.
func wzStateWith(sessions ...core.SessionRecord) core.StateState {
	state := core.NewStateState()
	for _, session := range sessions {
		state.Sessions.Insert(session.ID, session)
	}
	return state
}

func newSessionPrefersInteractiveChoicesOverNewerUnattendedSessions(t *testing.T) {
	configuration := config()
	configuration.Targets["docker"] = configuration.Targets["podman"]
	configuration.Bundles["interactive-project"] = configuration.Bundles["hel"]
	latest := stoppedSession()
	dashboard := wzNewDashboard(configuration, wzStateWith(latest))
	dashboard.SetRecentLaunch(&core.RecentLaunch{
		ProfileID: "claude-1",
		TargetID:  "docker",
		BundleID:  "interactive-project",
	})
	// Project ordering still follows session history, independently of
	// selection.
	if first := bundleIDsByRecentCreation(dashboard.config.Get(), dashboard.launchRecency)[0]; first != "hel" {
		t.Fatalf("first project %q, want hel", first)
	}
	openNewSessionWizard(dashboard)
	wizard := newWizard(dashboard)
	if wizard.profile != profileChoiceProfile("claude-1") {
		t.Fatalf("profile %+v, want claude-1", wizard.profile)
	}
	if wizard.target != "docker" {
		t.Fatalf("target %q, want docker", wizard.target)
	}
	if bundle := wizard.bundle; bundle != "interactive-project" {
		t.Fatalf("project %q, want interactive-project", bundle)
	}
	capturedDrawn(dashboard, 140, 40)
	dashboard.HandleKey(key(tea.KeyEnter))
	capturedDrawn(dashboard, 140, 40)
}

// wzAddMachine adds a machine to configuration.
func wzAddMachine(configuration *core.Config, id string, machine core.Machine) {
	if configuration.Machines == nil {
		configuration.Machines = map[core.MachineID]core.Machine{}
	}
	machineID, err := core.NewMachineID(id)
	if err != nil {
		panic(err)
	}
	configuration.Machines[machineID] = machine
}

// aMachineWithoutARuntimeKeepsTheTargetStepAndSaysWhy: a machine no runtime
// runs on has no row, so the target step is kept to name it and say why,
// even when one target is all it offers.
func aMachineWithoutARuntimeKeepsTheTargetStepAndSaysWhy(t *testing.T) {
	configuration := standardLocalTargetsConfig()
	wzAddMachine(&configuration, "nas", core.MachineSsh{
		SSH: core.SshConnection{
			Host:      "nas.example.test",
			User:      wzPtr("dev"),
			ExtraArgs: []string{},
		},
		WorkspacePrefix: core.DefaultWorkspacePrefix,
	})
	dashboard := wzNewDashboard(configuration, core.NewStateState())
	openNewSessionWizard(dashboard)
	answerAvailability(dashboard, func(dashboard *DashboardState) wiretypes.RuntimeAvailability {
		return availabilityAnswer(dashboard, []string{"podman", "docker"}, []string{"nas"})
	})
	dashboard.HandleKey(key(tea.KeyEnter))
	wizard := newWizard(dashboard)
	if wizard.step != WizardStepTarget {
		t.Fatalf("step %v, want Target", wizard.step)
	}
	if wizard.targetStepSkipped {
		t.Fatal("the target step is kept")
	}
	target := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
	if !strings.Contains(target, "nas did not answer.") || strings.Contains(target, "Check that") {
		t.Fatalf("the unanswered machine is named without remediation:\n%s", target)
	}
}

// wzPressAddMachine presses the open wizard's Add machine… from the
// keyboard, as a person who tabbed to it would.
func wzPressAddMachine(t testing.TB, dashboard *DashboardState) DashboardAction {
	t.Helper()
	switch mode := dashboard.mode.(type) {
	case ModeNew:
		mode.form.Focus(WizardControlAddMachine)
	case ModeResume:
		mode.form.Focus(WizardControlAddMachine)
	default:
		t.Fatalf("expected a wizard, got %T", mode)
	}
	return dashboard.HandleKey(key(tea.KeyEnter))
}

// wzNoWizardReturn fails t when the dashboard would open a wizard again now.
func wzNoWizardReturn(t testing.TB, dashboard *DashboardState, context string) {
	t.Helper()
	if action, ok := dashboard.TakeWizardReturn(); ok {
		t.Fatalf("%s: the wizard came back (%s) over %T", context, wzDebug(action), dashboard.mode)
	}
}

// addMachineLeavesTheTargetStepForSettingsAndReturnsToIt: the target step
// lists only where a session can run today, so it carries the way to add
// somewhere else. Add machine… opens Settings on the prompt for the
// machine's SSH destination; the destination names the machine and fills in
// its host and user; and once Settings is saved the same wizard opens on its
// target step again, with the check for what the machine runs asked for.
func addMachineLeavesTheTargetStepForSettingsAndReturnsToIt(t *testing.T) {
	dashboard := wzNewDashboard(standardLocalTargetsConfig(), core.NewStateState())
	openNewSessionWizard(dashboard)
	answerTargetChecks(dashboard, nil)
	dashboard.HandleKey(key(tea.KeyEnter))
	target := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
	wzContains(t, target, "Add machine…     Next")

	wzAction(t, wzPressAddMachine(t, dashboard), DashboardActionNone{})
	prompt := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
	wzContains(t, prompt, "SSH destination: user@host, or a Host from your SSH config")
	wzNoWizardReturn(t, dashboard, "Settings is open")

	dashboard.HandlePaste("dev@builder.example.test")
	dashboard.HandleKey(key(tea.KeyEnter))
	capturedDrawn(dashboard, 140, 40)
	dialog := setupDialog(t, dashboard)
	machine := setupValuePath(dialog.draft, "machines", "builder")
	if !setupValueEqual(setupValueGet(machine, "host"), "builder.example.test") || !setupValueEqual(setupValueGet(machine, "user"), "dev") {
		t.Fatalf("builder = %s", setupValueDisplay(machine))
	}

	save, ok := dashboard.HandleKey(setupCtrl('s')).(DashboardActionSaveSetup)
	if !ok {
		t.Fatal("Ctrl-S saves the draft")
	}
	wzNoWizardReturn(t, dashboard, "the save is in flight")
	// The acknowledgement carries the controller's configuration, which the
	// runtime feed has not brought up to the save yet.
	dashboard.SetupSaved(save.Generation, *dashboard.config.Get(), false, nil)
	wzNotice(t, dashboard, "Saved. Checking what builder can run…")
	reopened, ok := dashboard.TakeWizardReturn()
	if !ok {
		t.Fatal("the wizard opens again once Settings has closed")
	}
	captureAction(reopened)
	dashboard.HandleKey(key(tea.KeyEnter))
	if step := newWizard(dashboard).step; step != WizardStepTarget {
		t.Fatalf("step %v, want Target", step)
	}
	capturedDrawn(dashboard, 140, 40)
	wzNoWizardReturn(t, dashboard, "the wizard has come back once")
}

// aSkippedTargetStepStillOffersAddMachineAndComesBackToTheStep: with one
// runtime and nothing to size, the wizard skips its target step, which is
// the only place it lists runtimes. The step it lands on then says where
// the session runs and carries Add machine… itself.
//
// The save is acknowledged before the runtime feed delivers what it wrote,
// so the wizard opens again against the configuration from before the
// save, which still has one runtime. It must not skip the target step a
// second time on that stale answer: the step is shown, and gains the
// machine's runtimes when the configuration arrives.
func aSkippedTargetStepStillOffersAddMachineAndComesBackToTheStep(t *testing.T) {
	dashboard := wzNewDashboard(singleRawConfig(), core.NewStateState())
	dashboard.beginNew()
	if step := newWizard(dashboard).step; step != WizardStepProjectDirectory {
		t.Fatalf("step %v, want ProjectDirectory", step)
	}
	project := strings.Join(capturedDrawn(dashboard, 100, 30), "\n")
	wzContains(t, project, "the only runtime available")
	wzContains(t, project, "Add machine…     Create")

	wzAction(t, wzPressAddMachine(t, dashboard), DashboardActionNone{})
	dashboard.HandlePaste("dev@builder.example.test")
	check, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionDiscoverSetup)
	if !ok || len(check.Machines) != 1 {
		t.Fatalf("adding a machine asks it what it runs, got %#v", check)
	}
	builder, ok := check.Machines[0].Second.(core.MachineSsh)
	if !ok {
		t.Fatal("builder is an SSH machine")
	}
	runtime := core.TargetTemplateSshBare{
		SSH:             builder.SSH,
		Permissions:     core.PermissionModeGuardian,
		WorkspacePrefix: core.DefaultWorkspacePrefix,
	}
	dashboard.SetupDiscovered(check.Generation, SetupDetection{
		ProfileReadiness: map[string]*string{},
		Scope:            DetectScopeRuntimes,
		Config:           core.DefaultConfig(),
		Machines: []wiretypes.MachineRuntimeProbe{{
			MachineID: "builder",
			Machine:   builder,
			Finding: wiretypes.MachineFindingAnswered{
				Runtimes: []wiretypes.DaemonPair[string, core.TargetTemplate]{{First: "builder", Second: runtime}},
			},
		}},
	}, nil)
	capturedDrawn(dashboard, 100, 30)

	save, ok := dashboard.HandleKey(setupCtrl('s')).(DashboardActionSaveSetup)
	if !ok {
		t.Fatal("Ctrl-S saves the draft")
	}
	// Acknowledged with the controller's configuration, from before the save.
	dashboard.SetupSaved(save.Generation, *dashboard.config.Get(), false, nil)
	wzNotice(t, dashboard, "Saved. builder runs builder.")
	reopened, ok := dashboard.TakeWizardReturn()
	if !ok {
		t.Fatal("the wizard opens again once Settings has closed")
	}
	captureAction(reopened)
	wizard := newWizard(dashboard)
	if wizard.step != WizardStepTarget || wizard.targetStepSkipped {
		t.Fatalf("came back to step %v (target step skipped %t); the saved machine is on its way, so the target step is shown", wizard.step, wizard.targetStepSkipped)
	}
	capturedDrawn(dashboard, 100, 30)

	// The runtime feed delivers what the save wrote.
	configuration := singleRawConfig()
	wzAddMachine(&configuration, "builder", builder)
	configuration.Targets["builder"] = runtime
	answer := availabilityAnswer(wzNewDashboard(configuration, core.NewStateState()), nil, nil)
	dashboard.SetRuntimeConfig(configuration, core.NewSharedSnapshot(answer))
	target := strings.Join(capturedDrawn(dashboard, 100, 30), "\n")
	wzContains(t, target, "builder")
	if len(dashboard.awaitedMachines) != 0 {
		t.Fatalf("the machine has arrived and is still awaited: %v", dashboard.awaitedMachines)
	}
}

// Add machine… leaves the wizard for Settings, and Settings can close three
// ways: saved, cancelled clean, or discarded through its own confirmation.
// The wizard that was left opens again after each of them, and never while
// Settings or that confirmation is still up. A Move comes back as a Move of
// the same session, and a Resume as a Resume of it.
func TestAddMachineReturnsToTheWizardHoweverSettingsCloses(t *testing.T) {
	session := runningSession()
	session.TargetTemplateID = "localhost"
	session.ProjectDirectory = wzPtr("/work/project")
	dashboard := dashboardWithSession(session)
	dashboard.config.Set(standardLocalTargetsConfig())
	dashboard.FocusSessions()
	wzAction(t, dashboard.beginMove(), DashboardActionNone{})
	answerTargetChecks(dashboard, []string{"docker"})
	dashboard.HandleKey(key(tea.KeyEnter))
	if wizard := resumeWizard(dashboard); wizard.step != WizardStepTarget || !wizard.moving {
		t.Fatalf("step %v (moving %t), want Move's target step", wizard.step, wizard.moving)
	}

	// Cancelled clean: Esc closes the prompt, then the page, then Settings.
	wzPressAddMachine(t, dashboard)
	for range 3 {
		wzNoWizardReturn(t, dashboard, "Settings is open")
		dashboard.HandleKey(key(tea.KeyEscape))
	}
	if _, ok := dashboard.TakeWizardReturn(); !ok {
		t.Fatalf("the wizard does not come back from a cancelled Settings; the dashboard shows %T", dashboard.mode)
	}
	dashboard.HandleKey(key(tea.KeyEnter))
	wizard := resumeWizard(dashboard)
	if wizard.step != WizardStepTarget || !wizard.moving || wizard.sessionID != session.ID {
		t.Fatalf("came back to step %v (moving %t) of %s, want Move's target step of %s", wizard.step, wizard.moving, wizard.sessionID, session.ID)
	}

	// Discarded: the draft holds a machine, so leaving asks first, and the
	// wizard waits behind that question too.
	wzPressAddMachine(t, dashboard)
	dashboard.HandlePaste("builder")
	dashboard.HandleKey(key(tea.KeyEnter))
	// Esc leaves the machine's page, then Machines, then Settings.
	for range 3 {
		dashboard.HandleKey(key(tea.KeyEscape))
	}
	confirm, ok := dashboard.mode.(ModeConfirm)
	if !ok {
		t.Fatalf("leaving a changed draft asks first; the dashboard shows %T", dashboard.mode)
	}
	wzNoWizardReturn(t, dashboard, "the discard question is open")
	dashboard.activateConfirmationButton(confirm.confirmation, 1)
	if _, ok := dashboard.TakeWizardReturn(); !ok {
		t.Fatalf("the wizard does not come back from a discarded Settings; the dashboard shows %T", dashboard.mode)
	}
	if wizard := resumeWizard(dashboard); !wizard.moving || wizard.sessionID != session.ID {
		t.Fatalf("came back to moving %t of %s, want a Move of %s", wizard.moving, wizard.sessionID, session.ID)
	}
	if _, known := dashboard.config.Get().Machines["builder"]; known {
		t.Fatal("a discarded draft added its machine")
	}

	// The session starts another operation while Settings is open: the
	// daemon no longer offers Move, so the Move does not come back to be
	// refused at Submit, and the person is told why.
	dashboard.HandleKey(key(tea.KeyEnter))
	if wizard := resumeWizard(dashboard); wizard.step != WizardStepTarget {
		t.Fatalf("step %v, want Move's target step", wizard.step)
	}
	wzPressAddMachine(t, dashboard)
	verdict := dashboard.verdict(session.ID)
	verdict.MoveSession = wiretypes.SessionOfferOperationInProgress
	dashboard.setSessionVerdict(session.ID, verdict)
	for range 3 {
		dashboard.HandleKey(key(tea.KeyEscape))
	}
	if _, ok := dashboard.TakeWizardReturn(); !ok {
		t.Fatal("the return was not decided once Settings closed")
	}
	wzInDashboard(t, dashboard)
	wzNotice(t, dashboard, "Move is unavailable now: an operation is in progress.")
}

// A machine saved from Settings is only useful through its runtimes, which
// the next check adds, so the dashboard waits for that check's answer and
// says why a machine that answered with none runs nothing. The save's
// acknowledgement, the configuration and the check's answer reach the
// dashboard on separate paths, so the reason must be reported whichever
// arrives first, once, and not at all for a machine that gained a runtime.
func TestASavedMachineReportsWhyItRunsNothingInEitherArrivalOrder(t *testing.T) {
	builder := core.MachineSsh{
		SSH:             core.SshConnection{Host: "builder.example.test", ExtraArgs: []string{}},
		WorkspacePrefix: core.DefaultWorkspacePrefix,
	}
	// saveBuilder adds builder in Settings and saves, up to the save's
	// acknowledgement, which the caller delivers.
	saveBuilder := func(t *testing.T) (*DashboardState, uint64) {
		dashboard := wzNewDashboard(standardLocalTargetsConfig(), core.NewStateState())
		answerTargetChecks(dashboard, nil)
		dashboard.TakeAvailabilityCheck()
		dashboard.beginAddMachine()
		dashboard.HandlePaste("builder.example.test")
		dashboard.HandleKey(key(tea.KeyEnter))
		save, ok := dashboard.HandleKey(setupCtrl('s')).(DashboardActionSaveSetup)
		if !ok {
			t.Fatal("Ctrl-S saves the draft")
		}
		return dashboard, save.Generation
	}
	// feed is one runtime feed frame: the configuration with builder and
	// runtimes in it, and a check's answer in which builder did not answer
	// when unreachable, and docker was never installed when withoutDocker.
	feed := func(dashboard *DashboardState, unreachable, withoutDocker bool, runtimes map[string]core.TargetTemplate) {
		configuration := standardLocalTargetsConfig()
		wzAddMachine(&configuration, "builder", builder)
		maps.Copy(configuration.Targets, runtimes)
		var uninstalled, machines []string
		if withoutDocker {
			uninstalled = []string{"docker"}
		}
		if unreachable {
			machines = []string{"builder"}
		}
		// The fixture answers for the configuration it is asked about.
		answer := availabilityAnswer(wzNewDashboard(configuration, core.NewStateState()), uninstalled, machines)
		dashboard.SetRuntimeConfig(configuration, core.NewSharedSnapshot(answer))
	}
	const reason = "Machine builder has no runtime: it did not answer."
	const checking = "Saved. Checking what builder can run…"

	t.Run("acknowledgement, then configuration, then answer", func(t *testing.T) {
		dashboard, generation := saveBuilder(t)
		dashboard.SetupSaved(generation, *dashboard.config.Get(), false, nil)
		wzNotice(t, dashboard, checking)
		feed(dashboard, false, false, nil)
		wzNotice(t, dashboard, checking)
		feed(dashboard, true, false, nil)
		notice, _ := dashboard.Notice()
		wzContains(t, notice, reason)
		// Said once: a later frame that still has no runtime for it does
		// not say it again.
		feed(dashboard, true, true, nil)
		said := 0
		for _, record := range dashboard.notices.History() {
			if strings.Contains(record.Text, reason) {
				said++
			}
		}
		if said != 1 {
			t.Fatalf("the reason was reported %d times, want once", said)
		}
	})

	t.Run("configuration and answer, then acknowledgement", func(t *testing.T) {
		dashboard, generation := saveBuilder(t)
		feed(dashboard, true, false, nil)
		if notice, _ := dashboard.Notice(); strings.Contains(notice, "no runtime") {
			t.Fatalf("the reason was reported before the save was acknowledged: %s", notice)
		}
		dashboard.SetupSaved(generation, *dashboard.config.Get(), false, nil)
		notice, _ := dashboard.Notice()
		wzContains(t, notice, reason)
	})

	t.Run("a machine that gained a runtime is not reported", func(t *testing.T) {
		dashboard, generation := saveBuilder(t)
		dashboard.SetupSaved(generation, *dashboard.config.Get(), false, nil)
		feed(dashboard, false, false, map[string]core.TargetTemplate{"builder": core.TargetTemplateSshBare{
			SSH:             builder.SSH,
			Permissions:     core.PermissionModeGuardian,
			WorkspacePrefix: builder.WorkspacePrefix,
		}})
		wzNotice(t, dashboard, checking)
		if len(dashboard.awaitedMachines) != 0 {
			t.Fatalf("still waiting for %v", dashboard.awaitedMachines)
		}
	})
}

// Hard-won: 2c467ecc9: shortened picker reasons dropped the recovery steps from blocking notices
func TestUnreachableOnlyTargetBlockingNoticeKeepsRemediation(t *testing.T) {
	configuration := config()
	configuration.Targets = map[string]core.TargetTemplate{"machine": bareSshTarget()}
	configuration.DefaultTargets = map[string]struct{}{"machine": {}}
	wzAddMachine(&configuration, "machine", bareSshMachine())
	dashboard := wzNewDashboard(configuration, core.NewStateState())
	openNewSessionWizard(dashboard)
	answerAvailability(dashboard, func(dashboard *DashboardState) wiretypes.RuntimeAvailability {
		return availabilityAnswer(dashboard, nil, []string{"machine"})
	})
	dashboard.beginNewWizard()
	notice, _ := dashboard.notices.Current()
	wzContains(t, notice, "Check that machine is up.")
}

// newSessionSkipsTheTargetStepWhenOnlyOneTargetIsOffered: on a host without
// Podman or Docker, localhost is the only target the target step offers, so
// the wizard chooses it and goes from the profile step to the project step.
// The titles count three steps, Back skips the hidden step, and the review
// names the target.
func newSessionSkipsTheTargetStepWhenOnlyOneTargetIsOffered(t *testing.T) {
	// The last session ran on podman, so the draft starts there.
	dashboard := wzNewDashboard(standardLocalTargetsConfig(), wzStateWith(stoppedSession()))
	openNewSessionWizard(dashboard)
	if target := newWizard(dashboard).target; target != "podman" {
		t.Fatalf("target %q, want podman", target)
	}
	answerTargetChecks(dashboard, []string{"podman", "docker"})
	profile := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
	wzContains(t, profile, "New session · 1/3 profile")

	dashboard.HandleKey(key(tea.KeyEnter))
	wizard := newWizard(dashboard)
	if wizard.step != WizardStepProjectDirectory || !wizard.targetStepSkipped {
		t.Fatalf("step %v (target step skipped %t), want the project step", wizard.step, wizard.targetStepSkipped)
	}
	if wizard.target != "localhost" {
		t.Fatalf("target %q, want localhost", wizard.target)
	}
	project := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
	wzContains(t, project, "New session · 2/3 local project")

	pressBack(t, dashboard)
	if step := newWizard(dashboard).step; step != WizardStepProfile {
		t.Fatalf("step %v, want Profile", step)
	}

	dashboard.HandleKey(key(tea.KeyEnter))
	if step := newWizard(dashboard).step; step != WizardStepProjectDirectory {
		t.Fatalf("step %v, want ProjectDirectory", step)
	}
	dashboard.HandlePaste("/work/project")
	action := dashboard.HandleKey(key(tea.KeyEnter))
	captureAction(action)
	wzAction(t, action, DashboardActionValidateProjectDirectory{
		TargetTemplateID: "localhost",
		Directory:        "/work/project",
	})
	// A folder without Git commits while review is on: the review page says
	// the session will be created with review off.
	dashboard.ApplyResolvedProjectDirectory(dashboard.PathInputContext(), "/work/project", "/work/project",
		core.ManagedWorktreeOptions{}, new(core.PlainDirectoryReviewOff(core.PlainDirectoryNoRepository).English()), nil)
	if step := newWizard(dashboard).step; step != WizardStepReview {
		t.Fatalf("step %v, want Review", step)
	}
	review := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
	wzContains(t, review, "New session · 3/3 review")
	wzContains(t, review, "Target: localhost")

	pressBack(t, dashboard)
	if step := newWizard(dashboard).step; step != WizardStepProjectDirectory {
		t.Fatalf("step %v, want ProjectDirectory", step)
	}
	pressBack(t, dashboard)
	if step := newWizard(dashboard).step; step != WizardStepProfile {
		t.Fatalf("step %v, want Profile", step)
	}
}

// newSessionShowsTheTargetStepWhenASecondTargetMayBeChosen: a second target
// the step could offer keeps the step: one that is there, and one no
// availability answer has reached yet.
func newSessionShowsTheTargetStepWhenASecondTargetMayBeChosen(t *testing.T) {
	for _, podmanReady := range []bool{true, false} {
		dashboard := wzNewDashboard(standardLocalTargetsConfig(), core.NewStateState())
		openNewSessionWizard(dashboard)
		// A check that has not answered leaves every target offered.
		if podmanReady {
			answerTargetChecks(dashboard, []string{"docker"})
		}
		profile := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
		wzContains(t, profile, "New session · 1/4 profile")

		dashboard.HandleKey(key(tea.KeyEnter))
		wizard := newWizard(dashboard)
		if wizard.step != WizardStepTarget {
			t.Fatalf("podman ready: %t: step %v, want Target", podmanReady, wizard.step)
		}
		if wizard.targetStepSkipped {
			t.Fatal("the target step is shown")
		}
		target := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
		wzContains(t, target, "New session · 2/4 target")
	}
}

// aLoneContainerTargetKeepsItsStepForSizing: a container target is sized on
// the target step, so even as the only target its step is shown.
func aLoneContainerTargetKeepsItsStepForSizing(t *testing.T) {
	dashboard := wzNewDashboard(config(), core.NewStateState())
	openNewSessionWizard(dashboard)
	answerTargetChecks(dashboard, nil)

	dashboard.HandleKey(key(tea.KeyEnter))

	if step := newWizard(dashboard).step; step != WizardStepTarget {
		t.Fatalf("step %v, want Target", step)
	}
	target := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
	wzContains(t, target, "New session · 2/4 target")
}

// dashboardWithRawSshSession is a stopped session that opens a directory on
// an SSH host, with that host's bare target added to the standard local
// ones.
func dashboardWithRawSshSession(state core.SessionState) *DashboardState {
	session := stoppedSession()
	session.State = state
	session.TargetTemplateID = "machine"
	session.ProjectDirectory = wzPtr("/srv/project")
	dashboard := dashboardWithSession(session)
	dashboard.config.Set(standardLocalTargetsConfig())
	dashboard.config.Mut().Targets["machine"] = bareSshTarget()
	return dashboard
}

// resumeRawLegacyOffersDaemonDecision: a legacy raw session with a recovery
// copy lets the daemon decide whether the original host is gone before
// offering a workspace restore.
func resumeRawLegacyOffersDaemonDecision(t *testing.T) {
	dashboard := dashboardWithRawSshSession(core.SessionStateStopped)
	action := dashboard.BeginResumeFor("session-1")
	captureAction(action)
	wzAction(t, action, DashboardActionNone{})
	answerTargetChecks(dashboard, nil)
	profile := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
	wzContains(t, profile, "Resume · 1/3 profile")

	dashboard.HandleKey(key(tea.KeyEnter))
	wizard := resumeWizard(dashboard)
	if wizard.step != WizardStepTarget {
		t.Fatalf("step %v, want Target", wizard.step)
	}
	if wizard.targetStepSkipped {
		t.Fatal("the target step is shown")
	}
	target := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
	wzContains(t, target, "Resume · 2/3 new target")
}

// resumeShowsTheTargetStepWhenTwoTargetsSuitTheSession: a checkout on this
// machine can resume in place or move into a container, so a ready podman
// is a second choice and the step is shown.
func resumeShowsTheTargetStepWhenTwoTargetsSuitTheSession(t *testing.T) {
	session := stoppedSession()
	session.TargetTemplateID = "localhost"
	session.ProjectDirectory = wzPtr("/work/project")
	dashboard := dashboardWithSession(session)
	dashboard.config.Set(standardLocalTargetsConfig())
	action := dashboard.BeginResumeFor("session-1")
	captureAction(action)
	wzAction(t, action, DashboardActionNone{})
	answerTargetChecks(dashboard, []string{"docker"})
	profile := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
	wzContains(t, profile, "Resume · 1/3 profile")

	dashboard.HandleKey(key(tea.KeyEnter))

	wizard := resumeWizard(dashboard)
	if wizard.step != WizardStepTarget || wizard.targetStepSkipped {
		t.Fatalf("step %v (target step skipped %t), want the target step", wizard.step, wizard.targetStepSkipped)
	}
	target := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
	wzContains(t, target, "Resume · 2/3 new target")
}

// moveSkipsTheTargetStepWhenOnlyOneTargetSuitsTheSession: Move uses the
// resume wizard's rule: a live session on an SSH host can only move to a
// bare target there, so the step is skipped and the move is prepared for
// that target at once.
func moveSkipsTheTargetStepWhenOnlyOneTargetSuitsTheSession(t *testing.T) {
	dashboard := dashboardWithRawSshSession(core.SessionStateRunning)
	dashboard.FocusSessions()
	action := dashboard.beginMove()
	captureAction(action)
	wzAction(t, action, DashboardActionNone{})
	answerTargetChecks(dashboard, nil)
	profile := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
	wzContains(t, profile, "Move · 1/2 profile")

	preparation := dashboard.HandleKey(key(tea.KeyEnter))
	captureAction(preparation)
	if move, ok := preparation.(DashboardActionMoveSession); !ok || *move.TargetTemplateID != "machine" || move.PreparationRequestID == nil {
		t.Fatalf("preparation %s, want a prepared move to machine", wzDebug(preparation))
	}
	wizard := resumeWizard(dashboard)
	if wizard.step != WizardStepReview || !wizard.targetStepSkipped {
		t.Fatalf("step %v (target step skipped %t), want the review", wizard.step, wizard.targetStepSkipped)
	}
	review := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
	wzContains(t, review, "Move · 2/2 confirm")
	wzContains(t, review, "Target: machine")

	pressBack(t, dashboard)
	wizard = resumeWizard(dashboard)
	if wizard.step != WizardStepProfile {
		t.Fatalf("step %v, want Profile", wizard.step)
	}
	if wizard.preparing {
		t.Fatal("leaving the review drops its preparation")
	}
}

// moveShowsTheTargetStepWhenTwoTargetsSuitTheSession: a live checkout on
// this machine can also move into a ready podman, so the Move wizard shows
// its target step.
func moveShowsTheTargetStepWhenTwoTargetsSuitTheSession(t *testing.T) {
	session := runningSession()
	session.TargetTemplateID = "localhost"
	session.ProjectDirectory = wzPtr("/work/project")
	dashboard := dashboardWithSession(session)
	dashboard.config.Set(standardLocalTargetsConfig())
	dashboard.FocusSessions()
	action := dashboard.beginMove()
	captureAction(action)
	wzAction(t, action, DashboardActionNone{})
	answerTargetChecks(dashboard, []string{"docker"})
	profile := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
	wzContains(t, profile, "Move · 1/3 profile")

	wzAction(t, dashboard.HandleKey(key(tea.KeyEnter)), DashboardActionNone{})

	wizard := resumeWizard(dashboard)
	if wizard.step != WizardStepTarget || wizard.targetStepSkipped {
		t.Fatalf("step %v (target step skipped %t), want the target step", wizard.step, wizard.targetStepSkipped)
	}
	target := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
	wzContains(t, target, "Move · 2/3 new target")
}

// answerChecksWithoutDocker answers the availability check the way the
// dashboard loop does on a host with no Docker: `docker` was never
// installed, `machine` did not answer, and everything else is there.
func answerChecksWithoutDocker(dashboard *DashboardState) {
	answerAvailability(dashboard, func(dashboard *DashboardState) wiretypes.RuntimeAvailability {
		return availabilityAnswer(dashboard, []string{"docker"}, []string{"machine"})
	})
}

// bareSshMachine is the machine bareSshTarget runs on.
func bareSshMachine() core.Machine {
	target, ok := bareSshTarget().(core.TargetTemplateSshBare)
	if !ok {
		panic("a bare SSH target")
	}
	return core.MachineSsh{SSH: target.SSH, WorkspacePrefix: target.WorkspacePrefix}
}

// The user's rule: the pickers list only what is there. A standard runtime
// whose engine was never installed is left out without a word; a runtime
// whose host did not answer is left out and named under the list with the
// reason. The step shows the same rows for New, Resume and Move.
// Hard-won: 2c467ecc9: an SSH auth or host-key failure was muted as "did not answer" in the target picker
func TestTargetStepsListOnlyWhatIsThereAndNameAnUnresponsiveHost(t *testing.T) {
	for _, flow := range []string{"New session", "Resume", "Move"} {
		session := stoppedSession()
		if flow == "Move" {
			session = runningSession()
		}
		session.TargetTemplateID = "localhost"
		session.ProjectDirectory = wzPtr("/work/project")
		dashboard := dashboardWithSession(session)
		dashboard.config.Set(standardLocalTargetsConfig())
		dashboard.config.Mut().Targets["machine"] = bareSshTarget()
		wzAddMachine(dashboard.config.Mut(), "machine", bareSshMachine())
		// A second runtime on the same machine shares its one line.
		ssh := bareSshTarget().(core.TargetTemplateSshBare).SSH
		container := *dashboard.config.Get().Targets["podman"].Container()
		dashboard.config.Mut().Targets["machine-podman"] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: container}
		switch flow {
		case "New session":
			openNewSessionWizard(dashboard)
		case "Resume":
			wzAction(t, dashboard.BeginResumeFor("session-1"), DashboardActionNone{})
		default:
			dashboard.FocusSessions()
			wzAction(t, dashboard.beginMove(), DashboardActionNone{})
		}
		answerChecksWithoutDocker(dashboard)
		dashboard.HandleKey(key(tea.KeyEnter))
		text := strings.Join(capturedDrawn(dashboard, 160, 40), "\n")
		wzContains(t, text, "target")
		wzContains(t, text, "podman")
		if !strings.Contains(text, "machine did not answer; not listing machine, machine-podman.") ||
			strings.Contains(text, "unavailable") ||
			strings.Contains(text, "Connection timed out") ||
			strings.Contains(text, "Check that") {
			t.Fatalf("%s: an unresponsive host is named, not listed: %s", flow, text)
		}
		if count := strings.Count(text, "machine did not answer"); count != 1 {
			t.Fatalf("%s: the machine is named once, not %d times: %s", flow, count, text)
		}
		if strings.Contains(text, "docker") {
			t.Fatalf("%s: a missing runtime is not listed: %s", flow, text)
		}
		if strings.Contains(text, "Docker is not installed") {
			t.Fatalf("%s: nor is its reason: %s", flow, text)
		}

		dashboard.wantAvailabilityCheck()
		answerAvailability(dashboard, func(dashboard *DashboardState) wiretypes.RuntimeAvailability {
			answer := availabilityAnswer(dashboard, []string{"docker"}, nil)
			publishUnreachableMachine(dashboard, &answer, "machine",
				"Permission denied (publickey).",
				"Install your public key with `ssh-copy-id dev@machine`.",
				false)
			return answer
		})
		lines := dashboard.missingTargetLines()
		if len(lines) != 1 || lines[0].Routine {
			t.Fatalf("%s: %+v", flow, lines)
		}
		wzContains(t, lines[0].Text, "SSH to machine failed; not listing machine, machine-podman.")
		wzContains(t, lines[0].Full, "Permission denied")
		missing, ok := dashboard.targetMissingLine("machine")
		if !ok {
			t.Fatal("machine has a missing line")
		}
		wzNotContains(t, missing, "did not answer")
		text = strings.Join(capturedDrawn(dashboard, 160, 40), "\n")
		wzContains(t, text, "podman")
		wzContains(t, text, "Permission denied")
		wzContains(t, text, "ssh-copy-id dev@machine")
		wzNotContains(t, text, "did not answer")
	}
}

// selectingARowSkipsTheHiddenTarget: moving the selection lands on the next
// listed target, not the next config entry, because the hidden target
// shifts the rows.
func selectingARowSkipsTheHiddenTarget(t *testing.T) {
	dashboard := wzNewDashboard(standardLocalTargetsConfig(), core.NewStateState())
	openNewSessionWizard(dashboard)
	answerChecksWithoutDocker(dashboard)
	dashboard.HandleKey(key(tea.KeyEnter))
	// Config order is docker, localhost, podman; the rows are the last two.
	newWizard(dashboard).target = "localhost"
	capturedDrawn(dashboard, 160, 40)
	dashboard.HandleKey(key(tea.KeyDown))
	if target := newWizard(dashboard).target; target != "podman" {
		t.Fatalf("target %q, want podman", target)
	}
	captureDetail("selection", "podman (the next visible row; docker is hidden)")
	capturedDrawn(dashboard, 160, 40)
}

func wizardsCtrlSpace() tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: ' ', Mod: tea.ModCtrl}
}

// A bare SSH target owns the project directory, so its completions come
// from the target's own machine rather than the controller.
func TestProjectDirectoryCompletesOnTheTargetHost(t *testing.T) {
	configuration := config()
	configuration.Targets = map[string]core.TargetTemplate{"remote": core.TargetTemplateSshBare{
		SSH:             core.SshConnection{Host: "example.test", ExtraArgs: []string{}},
		Permissions:     core.PermissionModeGuardian,
		WorkspacePrefix: "workspaces",
	}}
	dashboard := wzNewDashboard(configuration, core.NewStateState())
	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	if mode, ok := dashboard.mode.(ModeNew); !ok || mode.step != WizardStepProjectDirectory {
		t.Fatal("expected the project directory step")
	}
	typeSource(dashboard, "/srv/p")

	wzAction(t, readyKey(dashboard, wizardsCtrlSpace()), DashboardActionCompletePath{
		Host:   core.CompletionHostTarget{ID: "remote"},
		Kind:   core.CompletionKindDirectories,
		Prefix: "/srv/p",
	})
	dashboard.ApplyPathCompletions(dashboard.PathInputContext(), "/srv/p", core.PathCompletion{
		Candidates: []string{"/srv/project/", "/srv/proxy/"},
		Insert:     wzPtr("/srv/pro"),
	}, nil)
	mode, ok := dashboard.mode.(ModeNew)
	if !ok {
		t.Fatal("expected the project directory step")
	}
	if directory := mode.projectDirectory.String(); directory != "/srv/pro" {
		t.Fatalf("directory %q, want /srv/pro", directory)
	}
	if !mode.projectDirectory.IsCompleting() {
		t.Fatal("two candidates open the completion list")
	}

	readyKey(dashboard, key(tea.KeyDown))
	readyKey(dashboard, key(tea.KeyEnter))
	if directory := newWizard(dashboard).projectDirectory.String(); directory != "/srv/proxy/" {
		t.Fatalf("directory %q, want /srv/proxy/", directory)
	}
}

// A reply that arrives after another keystroke belongs to text the field no
// longer holds, so it is dropped without touching what was typed.
func TestStaleCompletionReplyIsDropped(t *testing.T) {
	dashboard := dashboardAtMountEditor("/opt")
	newWizard(dashboard).form.Focus(WizardControlMountSource)
	if _, ok := readyKey(dashboard, wizardsCtrlSpace()).(DashboardActionCompletePath); !ok {
		t.Fatal("Ctrl+Space asks for completions")
	}
	context := dashboard.PathInputContext()
	readyKey(dashboard, key('e'))

	dashboard.ApplyPathCompletions(context, "/opt", core.PathCompletion{
		Candidates: []string{"/opt/one/", "/opt/two/"},
		Insert:     wzPtr("/opt/"),
	}, nil)
	wizard := newWizard(dashboard)
	if source := wizard.mounts.source.String(); source != "/opte" {
		t.Fatalf("source %q, want /opte", source)
	}
	if wizard.mounts.source.IsCompleting() {
		t.Fatal("the stale reply must not open completions")
	}
}

// dashboardAtLocalProjectStep is a dashboard on the local project step of
// the New wizard, with history already remembered for this host.
func dashboardAtLocalProjectStep(history ...string) *DashboardState {
	configuration := config()
	configuration.Targets = map[string]core.TargetTemplate{"localhost": core.TargetTemplateLocalBare{}}
	state := core.NewStateState()
	for _, directory := range history {
		state.RememberProjectDirectory("local", directory)
	}
	dashboard := wzNewDashboard(configuration, state)
	readyOpenNewWizard(dashboard)
	// localhost is the only target, so its step is passed.
	readyKey(dashboard, key(tea.KeyEnter))
	if mode, ok := dashboard.mode.(ModeNew); !ok || mode.step != WizardStepProjectDirectory {
		panic("expected the local project step")
	}
	return dashboard
}

// wizardsRowOf is the row of lines holding label, panicking with the screen
// when it is nowhere on it.
func wizardsRowOf(lines []string, label string) int {
	row := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, label) })
	if row < 0 {
		panic(fmt.Sprintf("missing %q: %q", label, lines))
	}
	return row
}

// `cd ~/demo && mj`: the local project step starts with the repository `mj`
// was started in, ahead of any remembered directory (J-10).
// Hard-won: a16ff9c6: the prefilled repository path was hidden, so Enter launched there without notice
func TestTheLocalProjectStartsAsTheRepositoryMjWasStartedIn(t *testing.T) {
	configuration := config()
	configuration.Targets = map[string]core.TargetTemplate{"localhost": core.TargetTemplateLocalBare{}}
	state := core.NewStateState()
	state.RememberProjectDirectory("local", "/work/remembered")
	dashboard := wzNewDashboard(configuration, state)
	dashboard.SetLaunchProjectDirectory(wzPtr("/home/me/demo"))
	readyOpenNewWizard(dashboard)
	// localhost is the only target, so its step is passed.
	readyKey(dashboard, key(tea.KeyEnter))
	wizard := newWizard(dashboard)
	if wizard.step != WizardStepProjectDirectory {
		t.Fatalf("step %v, want ProjectDirectory", wizard.step)
	}
	if directory := wizard.projectDirectory.String(); directory != "/home/me/demo" {
		t.Fatalf("directory %q, want /home/me/demo", directory)
	}
	// Launch finding R1-1: the step says where the path came from, so a
	// plain Enter is a visible choice of that repository.
	draw := func() string {
		terminal := newWizardsTerminal(140, 36)
		terminal.draw(dashboard)
		return strings.Join(terminal.lines(), "\n")
	}
	wzContains(t, draw(), "Filled in with the repository mj was started in")
	readyKey(dashboard, key(tea.KeyEnter))
	dashboard.ApplyProjectDirectoryValidation("/home/me/demo", nil)
	if mode, ok := dashboard.mode.(ModeNew); !ok || mode.step != WizardStepReview {
		t.Fatal("the validated directory goes to the review")
	}
	wzContains(t, draw(), "/home/me/demo  (the repository mj was started in)")
}

// The step pre-fills a remembered directory, so it has to draw it with the
// caret at its end. A value the field holds but does not show takes every
// character typed after it and turns the path into two paths.
func TestARememberedProjectDirectoryIsDrawnWithTheCaretAtItsEnd(t *testing.T) {
	dashboard := dashboardAtLocalProjectStep("/work/remembered")

	wizard := newWizard(dashboard)
	if directory := wizard.projectDirectory.String(); directory != "/work/remembered" {
		t.Fatalf("directory %q, want /work/remembered", directory)
	}
	if cursor := wizard.projectDirectory.Cursor(); cursor != len("/work/remembered") {
		t.Fatalf("typing must continue at the end of what is drawn: cursor %d", cursor)
	}

	lines := capturedDrawn(dashboard, 140, 40)
	field := wizardsRowOf(lines, "New session · 2/3 local project") + 4
	if !strings.Contains(lines[field], "/work/remembered") {
		t.Fatalf("the field draws its value: %q", lines[field])
	}
}

// Everything the step composes has to be on the screen. The remembered
// directories and the key hints are the last rows it writes, so a dialog
// that is not sized for its own field and buttons loses exactly those.
// Hard-won: ee7ee201: project details, recents, or errors were hidden under wizard controls
func TestTheProjectStepDrawsItsRecentListAndErrorAboveTheButtons(t *testing.T) {
	dashboard := dashboardAtLocalProjectStep("/work/newer", "/work/older")
	typeSource(dashboard, "/work/newer")
	readyKey(dashboard, key(tea.KeyEnter))
	typed := newWizard(dashboard).projectDirectory.String()
	dashboard.ApplyProjectDirectoryValidation(typed,
		errors.New("project directory does not exist or is not a directory"))

	lines := capturedDrawn(dashboard, 140, 40)
	assertDialogSpacing(t, lines, "New session", "Cancel")
	buttons := wizardsRowOf(lines, "Cancel")
	for _, label := range []string{
		"Error: project directory does not exist",
		"Recent on this host",
		"/work/older",
	} {
		if wizardsRowOf(lines, label) >= buttons {
			t.Fatalf("%q is drawn above the button row: %q", label, lines)
		}
	}
}

func clickingARecentProjectFillsTheFieldAndEnterValidatesIt(t *testing.T) {
	dashboard := dashboardAtLocalProjectStep("/work/older", "/work/newer")
	newWizard(dashboard).projectDirectoryError = wzPtr("previous path was invalid")
	lines := capturedDrawn(dashboard, 140, 40)
	row := wizardsRowOf(lines, "/work/older")
	column := utf8.RuneCountInString(lines[row][:strings.Index(lines[row], "/work/older")])
	for _, kind := range []tea.MouseMsg{
		tea.MouseClickMsg{Button: tea.MouseLeft},
		tea.MouseReleaseMsg{Button: tea.MouseLeft},
	} {
		wzAction(t, dashboard.HandleMouse(mouseAt(kind, uv.Pos(column, row))), DashboardActionNone{})
		capturedDrawn(dashboard, 140, 40)
	}
	mode, ok := dashboard.mode.(ModeNew)
	if !ok {
		t.Fatal("clicking a recent directory stays on the project step")
	}
	if directory := mode.projectDirectory.String(); directory != "/work/older" {
		t.Fatalf("directory %q, want /work/older", directory)
	}
	if cursor := mode.projectDirectory.Cursor(); cursor != len("/work/older") {
		t.Fatalf("cursor %d, want the end", cursor)
	}
	if mode.projectHistoryIndex != 1 {
		t.Fatalf("history index %d, want 1", mode.projectHistoryIndex)
	}
	if mode.projectDirectoryError != nil {
		t.Fatalf("error %q survived the choice", *mode.projectDirectoryError)
	}
	wzFocusIs(t, &mode.form, WizardControlProjectDirectory)
	if action := readyKey(dashboard, key(tea.KeyEnter)); !isValidateProjectDirectory(action) {
		t.Fatalf("action %s, want a project directory validation", wzDebug(action))
	}
}

// The completion popup belongs to the dialog that owns the field: it may
// cover the rows under the field, but the button row and the dialog's frame
// stay readable, and no candidate is drawn on the dashboard behind the
// modal.
// Hard-won: 792e7ede: completion suggestions covered Cancel, Back, and Next
func TestTheCompletionPopupKeepsOffTheProjectStepsButtonRow(t *testing.T) {
	dashboard := dashboardAtLocalProjectStep()
	typeSource(dashboard, "/srv/pro")
	wzAction(t, readyKey(dashboard, wizardsCtrlSpace()), DashboardActionCompletePath{
		Host:   core.CompletionHostTarget{ID: "localhost"},
		Kind:   core.CompletionKindDirectories,
		Prefix: "/srv/pro",
	})
	dashboard.ApplyPathCompletions(dashboard.PathInputContext(), "/srv/pro", core.PathCompletion{
		Candidates: []string{"/srv/profile/", "/srv/project/"},
	}, nil)

	lines := capturedDrawn(dashboard, 140, 40)
	field := wizardsRowOf(lines, "New session · 2/3 local project") + 4
	buttons := wizardsRowOf(lines, "Cancel")
	if !strings.Contains(lines[field], "/srv/pro") {
		t.Fatalf("the popup leaves the field readable: %q", lines[field])
	}
	for _, candidate := range []string{"/srv/profile/", "/srv/project/"} {
		row := wizardsRowOf(lines, candidate)
		if row <= field || row >= buttons {
			t.Fatalf("%s is drawn between the field and the buttons: %q", candidate, lines)
		}
		count := 0
		for _, line := range lines {
			if strings.Contains(line, candidate) {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("%s is drawn once, not %d times: %q", candidate, count, lines)
		}
	}
	if !strings.Contains(lines[buttons], "Back") || !strings.Contains(lines[buttons], "Next") {
		t.Fatalf("the button row is whole: %q", lines[buttons])
	}
	title := []rune(lines[wizardsRowOf(lines, "New session · 2/3 local project")])
	modalLeft := slices.Index(title, '╭')
	if modalLeft < 0 {
		t.Fatalf("no modal corner in %q", string(title))
	}
	modalWidth := slices.Index(title[modalLeft+1:], '╮')
	if modalWidth < 0 {
		t.Fatalf("no modal corner in %q", string(title))
	}
	buttonRow := []rune(lines[buttons])
	inside := buttonRow[min(modalLeft+1, len(buttonRow)):min(modalLeft+1+modalWidth, len(buttonRow))]
	if slices.Contains(inside, '─') {
		t.Fatalf("no popup border is drawn through the buttons: %q", lines[buttons])
	}
}

// The review's Compute row states the allocation itself; the " · " that
// joins it to a target name in the target list does not belong there.
// Launch campaign finding C-7.
// Hard-won: b87a404a: review rendered an empty compute value with a stray separator
func TestTheReviewComputeRowDoesNotStartWithASeparator(t *testing.T) {
	dashboard := wzNewDashboard(wzLocalBareConfig(), core.NewStateState())
	dashboard.beginNew()
	wizard := newWizard(dashboard)
	wizard.step = WizardStepReview
	wizard.projectDirectory = chat.PathInputFromValue("/work/main")
	dashboard.TakePrerequisiteCheck()
	context := dashboard.PathInputContext()
	dashboard.ApplyResolvedProjectDirectory(context, "/work/main", "/work/main",
		core.ManagedWorktreeOptions{Available: false, DefaultCreate: false}, nil, nil)

	lines := capturedDrawn(dashboard, 120, 40)
	wzContains(t, lines[wizardsRowOf(lines, "Compute:")], "Compute: fixed/default resources")

	newWizard(dashboard).resourceAllocation = core.SessionResourceAllocationContainer{
		Cpus:        2,
		MemoryBytes: 4 * 1024 * 1024 * 1024,
	}
	lines = capturedDrawn(dashboard, 120, 40)
	wzContains(t, lines[wizardsRowOf(lines, "Compute:")], "Compute: 2 CPU / ")
}

// wzMountHistory is a state's mount history as the map the dashboard
// applies.
func wzMountHistory(state *core.StateState) map[string][]string {
	history := map[string][]string{}
	for host, directories := range state.MountHistory.All() {
		history[host] = slices.Clone(*directories)
	}
	return history
}

// Another surface or this run's own sessions can remember a project
// directory after the dashboard loaded its state. Opening the New wizard
// asks for the stored history again, and the project step offers what comes
// back. Launch campaign finding C-1.
// Hard-won: 5a8c036f: a project created in one run was missing from the next picker until restart
func TestOpeningTheNewWizardRefreshesRecentProjects(t *testing.T) {
	configuration := config()
	configuration.Targets = map[string]core.TargetTemplate{"localhost": core.TargetTemplateLocalBare{}}
	dashboard := wzNewDashboard(configuration, core.NewStateState())
	readyOpenNewWizard(dashboard)
	refresh, ok := dashboard.TakeMountHistoryRefresh()
	if !ok {
		t.Fatal("opening the wizard asks for the history")
	}
	wzAction(t, refresh, DashboardActionLoadMountHistory{})
	if again, ok := dashboard.TakeMountHistoryRefresh(); ok {
		t.Fatalf("one open asks once: %s", wzDebug(again))
	}
	stored := core.NewStateState()
	stored.RememberProjectDirectory("local", "/work/used-this-run")
	dashboard.ApplyMountHistory(wzMountHistory(&stored))

	// localhost is the only target, so its step is passed.
	readyKey(dashboard, key(tea.KeyEnter))
	mode, ok := dashboard.mode.(ModeNew)
	if !ok {
		t.Fatal("expected the New wizard")
	}
	if mode.step != WizardStepProjectDirectory {
		t.Fatalf("step %v, want ProjectDirectory", mode.step)
	}
	if !slices.Equal(mode.projectHistory, []string{"/work/used-this-run"}) {
		t.Fatalf("history %q", mode.projectHistory)
	}
}

func TestRecentProjectsUpdateAnOpenPickerAndFailedDiscoveryHasAnExplicitRetry(t *testing.T) {
	dashboard := wzNewDashboard(config(), core.NewStateState())
	readyOpenNewWizard(dashboard)
	mode, ok := dashboard.mode.(ModeNew)
	if !ok {
		t.Fatal("new wizard")
	}
	dashboard.mode = ModeDashboard{}
	mode.openProjects(dashboard)
	dashboard.mode = mode
	wzAction(t, dashboard.TakeProjectDiscovery(), DashboardActionLoadMountHistory{})
	history := core.NewStateState()
	history.RememberProjectDirectory("local", "/work/discovered")
	dashboard.ApplyMountHistory(wzMountHistory(&history))
	dashboard.ApplyProjectCatalogStatus(core.ProjectCatalogStatus{
		State: core.ProjectCatalogStateFailed,
		Errors: []string{
			"missing native project: " + strings.Repeat("stale checkout; ", 100),
			"fatal: not a git repository",
		},
	})
	wizard := newWizard(dashboard)
	if !slices.ContainsFunc(wizard.projectPicker.entries, func(entry core.ProjectEntry) bool {
		return entry.Source == "/work/discovered"
	}) {
		t.Fatalf("entries %+v", wizard.projectPicker.entries)
	}
	if err := wizard.projectPicker.error; err == nil || *err != "Project discovery reported 2 errors. See daemon logs for details." {
		t.Fatalf("error %v", err)
	}
	terminal := newWizardsTerminal(120, 32)
	terminal.draw(dashboard)
	rendered := strings.Join(terminal.lines(), "\n")
	wzContains(t, rendered, "Project discovery reported 2 errors.")
	wzNotContains(t, rendered, "stale checkout")
	wzNotContains(t, rendered, "fatal:")
	activateProjectControl(dashboard, WizardControlProjectRetry)
	wzAction(t, dashboard.TakeProjectDiscovery(), DashboardActionRefreshProjects{Retry: true})
	if next := dashboard.TakeProjectDiscovery(); next != nil {
		t.Fatalf("a second discovery is pending: %s", wzDebug(next))
	}
}

// Tab moves keyboard focus onto the recent directories, so each one has to
// look different while it holds focus, including the one that is already
// the selected directory. Launch campaign finding C-2.
// Hard-won: 8e3e20d4: focused and unfocused recent rows rendered identically
func TestAFocusedRecentProjectIsDrawnDifferentlyFromItsUnfocusedSelf(t *testing.T) {
	styleOf := func(dashboard *DashboardState, label string) uv.Style {
		terminal := newWizardsTerminal(140, 40)
		terminal.draw(dashboard)
		at := point(bufferLines(terminal.buffer), label)
		return terminal.buffer.CellAt(at.X, at.Y).Style
	}
	labels := []string{"/work/newer", "/work/older"}
	dashboard := dashboardAtLocalProjectStep(labels...)
	unfocused := make([]uv.Style, len(labels))
	for i, label := range labels {
		unfocused[i] = styleOf(dashboard, label)
	}

	checked := 0
	for range 6 {
		readyKey(dashboard, key(tea.KeyTab))
		wizard := newWizard(dashboard)
		focused, ok := wizard.form.Focused()
		if !ok {
			continue
		}
		index, ok := focused.RecentProjectIndex()
		if !ok {
			continue
		}
		label := wizard.projectHistory[index]
		position := slices.Index(labels, label)
		if position < 0 {
			t.Fatalf("unknown recent directory %q", label)
		}
		focusedStyle := styleOf(dashboard, label)
		if focusedStyle.Equal(&unfocused[position]) {
			t.Fatalf("%s looks the same with and without focus", label)
		}
		checked++
	}
	if checked < 2 {
		t.Fatal("Tab reaches both recent directories")
	}
}

// targetStepDrawsATableAndOffersResizeKeysOnlyForSizedTargets: #1175: the
// target step is a table like the profile step, and the resize keys are
// offered only for a target that is sized.
func targetStepDrawsATableAndOffersResizeKeysOnlyForSizedTargets(t *testing.T) {
	configuration := config()
	configuration.Targets["bare"] = core.TargetTemplateLocalBare{}
	bare, podman := "bare", "podman"
	dashboard := wzNewDashboard(configuration, core.NewStateState())
	dashboard.beginNew()
	draw := func(target string) string {
		wizard := newWizard(dashboard)
		wizard.step = WizardStepTarget
		wizard.target = target
		terminal := newWizardsTerminal(140, 32)
		terminal.draw(dashboard)
		lines := terminal.lines()
		captureRender(140, 32, lines)
		return strings.Join(lines, "\n")
	}

	raw := draw(bare)
	if !strings.Contains(raw, "TARGET") || !strings.Contains(raw, "STATUS") {
		t.Fatalf("no table heading:\n%s", raw)
	}
	wzNotContains(t, raw, "+ double")
	wzNotContains(t, raw, "fixed/default resources")

	sized := draw(podman)
	wzNotContains(t, sized, "+ double")
	if !strings.Contains(sized, "CPU") || !strings.Contains(sized, "MEM (GiB)") {
		t.Fatalf("no size fields:\n%s", sized)
	}
}

// wzClick presses and releases the left button at one cell.
func wzClick(dashboard *DashboardState, at uv.Position) {
	dashboard.HandleMouse(mouseAt(tea.MouseClickMsg{Button: tea.MouseLeft}, at))
	dashboard.HandleMouse(mouseAt(tea.MouseReleaseMsg{Button: tea.MouseLeft}, at))
}

func containerFieldsAreUnderlinedBeforeFocusAndClickableOnSmallTerminals(t *testing.T) {
	for _, size := range [][2]int{{140, 40}, {80, 24}, {60, 20}} {
		width, height := size[0], size[1]
		dashboard := wzNewDashboard(config(), core.NewStateState())
		readyOpenNewWizard(dashboard)
		readyKey(dashboard, key(tea.KeyEnter))
		terminal := newWizardsTerminal(width, height)
		terminal.draw(dashboard)
		buffer := terminal.buffer
		lines := bufferLines(buffer)
		captureRender(width, height, lines)
		captureDetail("cell style", "CPU and MEM (GiB) inputs are underlined before focus")
		y := wizardsRowOf(lines, "MEM (GiB)") + 1
		cpuX := point(lines, "CPU").X
		memoryX := point(lines, "MEM (GiB)").X
		for _, field := range []struct {
			x        int
			expected WizardControl
		}{
			{cpuX, WizardControlResourceCpu},
			{memoryX, WizardControlResourceMemory},
		} {
			if cell := buffer.CellAt(field.x, y); cell == nil || cell.Style.Underline == uv.UnderlineNone {
				t.Fatalf("%dx%d: the input is not underlined: %q", width, height, lines)
			}
			wzClick(dashboard, uv.Pos(field.x, y))
			wzFocusIs(t, &newWizard(dashboard).form, field.expected)
			if step := newWizard(dashboard).step; step != WizardStepTarget {
				t.Fatalf("step %v, want Target", step)
			}
		}
		replaceResourceText(dashboard, "12.5")
		capturedDrawn(dashboard, width, height)
		if allocation := newWizard(dashboard).resourceAllocation; !wzEqual(allocation,
			core.SessionResourceAllocation(core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: (12 << 30) + (1 << 29)})) {
			t.Fatalf("allocation %s", wzDebugAllocation(allocation))
		}
		assertDialogSpacing(t, lines, "target", "Next")
	}
}

func TestContainerMemoryErrorsKeepTheDraftAndRefuseSubmissionAboveHostLimits(t *testing.T) {
	dashboard := wzNewDashboard(config(), core.NewStateState())
	dashboard.setDeploymentCapacityTargets([]core.DeploymentCapacityTarget{testCapacityTarget()})
	dashboard.applyDeploymentCapacity("local", wzCapacityUsage(16<<30, 8), nil, 0)
	setLocalContainerCapacity(dashboard,
		core.HostContainerSize{Cpus: 8, MemoryBytes: 16 << 30},
		core.HostContainerSize{Cpus: 0, MemoryBytes: 0},
		core.HostContainerSize{Cpus: 8, MemoryBytes: (16 << 30) * 3 / 5},
		true)
	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyTab))
	replaceResourceText(dashboard, "9")
	if cpu := newWizard(dashboard).resourceEditor.cpu.Value(); cpu != "9" {
		t.Fatalf("CPU %q, want 9", cpu)
	}
	if err := newWizard(dashboard).sizingError; err == nil || !strings.Contains(*err, "CPU exceeds") {
		t.Fatalf("error %v", err)
	}
	replaceResourceText(dashboard, "4")
	readyKey(dashboard, key(tea.KeyTab))
	for _, text := range []string{"", "0", "NaN", "-1", "3", "20", "18446744073709551615"} {
		replaceResourceText(dashboard, text)
		if memory := newWizard(dashboard).resourceEditor.memory.Value(); memory != text {
			t.Fatalf("memory %q, want %q", memory, text)
		}
		if allocation := newWizard(dashboard).resourceAllocation; allocation != nil {
			t.Fatalf("%q: allocation %s, want none", text, wzDebugAllocation(allocation))
		}
		readyKey(dashboard, key(tea.KeyEnter))
		if step := newWizard(dashboard).step; step != WizardStepTarget {
			t.Fatalf("%q: step %v, want Target", text, step)
		}
	}
	replaceResourceText(dashboard, "8.5")
	if allocation := newWizard(dashboard).resourceAllocation; !wzEqual(allocation,
		core.SessionResourceAllocation(core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: (8 << 30) + (1 << 29)})) {
		t.Fatalf("allocation %s", wzDebugAllocation(allocation))
	}
}

func TestInvalidResourceTextSurvivesBackToProfileAndReenteringTarget(t *testing.T) {
	dashboard := wzNewDashboard(config(), core.NewStateState())
	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyTab))
	replaceResourceText(dashboard, "invalid")
	newWizard(dashboard).form.Focus(WizardControlBack)
	wzFocusIs(t, &newWizard(dashboard).form, WizardControlBack)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	if step := newWizard(dashboard).step; step != WizardStepTarget {
		t.Fatalf("step %v, want Target", step)
	}
	if cpu := newWizard(dashboard).resourceEditor.cpu.Value(); cpu != "invalid" {
		t.Fatalf("CPU %q, want invalid", cpu)
	}
	if allocation := newWizard(dashboard).resourceAllocation; allocation != nil {
		t.Fatalf("allocation %s, want none", wzDebugAllocation(allocation))
	}
}

func TestLateHostLimitsPreserveTypedValuesAndBlockAnOversizedDraft(t *testing.T) {
	dashboard := wzNewDashboard(config(), core.NewStateState())
	readyOpenNewWizard(dashboard)
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyTab))
	replaceResourceText(dashboard, "6")
	readyKey(dashboard, key(tea.KeyEnter))
	readyKey(dashboard, key(tea.KeyEnter))
	if step := newWizard(dashboard).step; step != WizardStepReview {
		t.Fatalf("step %v, want Review", step)
	}
	dashboard.TakePrerequisiteCheck()
	dashboard.setDeploymentCapacityTargets([]core.DeploymentCapacityTarget{testCapacityTarget()})
	dashboard.applyDeploymentCapacity("local", wzCapacityUsage(64<<30, 4), nil, 0)
	setLocalContainerCapacity(dashboard,
		core.HostContainerSize{Cpus: 4, MemoryBytes: 64 << 30},
		core.HostContainerSize{Cpus: 0, MemoryBytes: 0},
		core.HostContainerSize{Cpus: 4, MemoryBytes: (64 << 30) * 4 / 5},
		true)
	wizard := newWizard(dashboard)
	if wizard.step != WizardStepTarget {
		t.Fatalf("step %v, want Target", wizard.step)
	}
	if cpu := wizard.resourceEditor.cpu.Value(); cpu != "6" {
		t.Fatalf("CPU %q, want 6", cpu)
	}
	if wizard.resourceAllocation != nil {
		t.Fatalf("allocation %s, want none", wzDebugAllocation(wizard.resourceAllocation))
	}
	if err := wizard.sizingError; err == nil || !strings.Contains(*err, "CPU exceeds") {
		t.Fatalf("error %v", err)
	}
	if wizard.remotePreflightInFlight {
		t.Fatal("the oversized draft is not checked")
	}
	readyKey(dashboard, key(tea.KeyEnter))
	if step := newWizard(dashboard).step; step != WizardStepTarget {
		t.Fatalf("step %v, want Target", step)
	}
	dashboard.applyDeploymentCapacity("local", wzCapacityUsage(64<<30, 8), nil, 1)
	setLocalContainerCapacity(dashboard,
		core.HostContainerSize{Cpus: 8, MemoryBytes: 64 << 30},
		core.HostContainerSize{Cpus: 0, MemoryBytes: 0},
		core.HostContainerSize{Cpus: 8, MemoryBytes: (64 << 30) * 4 / 5},
		true)
	if cpu := newWizard(dashboard).resourceEditor.cpu.Value(); cpu != "6" {
		t.Fatalf("CPU %q, want 6", cpu)
	}
	if allocation := newWizard(dashboard).resourceAllocation; !wzEqual(allocation,
		core.SessionResourceAllocation(core.SessionResourceAllocationContainer{Cpus: 6, MemoryBytes: 8 << 30})) {
		t.Fatalf("allocation %s", wzDebugAllocation(allocation))
	}

	// The target moves: the daemon lists it under its new host, first with a
	// smaller host's totals, then under one that has no reading yet.
	moveTo := func(host string, cores uint64) {
		reading := core.HostCapacityRow{
			ID: "ssh:" + host, Host: host, TargetIDs: []string{"podman"}, Kind: core.DeploymentCapacityKindHost,
			HasReading: cores > 0, LogicalCores: cores, MemoryTotalBytes: 64 << 30,
		}
		capacities := map[string]wiretypes.RuntimeContainerCapacity{}
		if cores > 0 {
			size := core.HostContainerSize{Cpus: cores, MemoryBytes: 64 << 30}
			capacities[reading.ID] = wiretypes.RuntimeContainerCapacity{
				TargetIDs: reading.TargetIDs,
				Capacity:  core.HostContainerCapacity{Total: size, Remaining: size, Complete: true},
			}
		}
		dashboard.SetHostCapacities([]wiretypes.RuntimeHostCapacity{{Reading: reading}})
		dashboard.SetContainerCapacities(capacities)
	}
	moveTo("small", 4)
	if err := newWizard(dashboard).sizingError; err == nil || !strings.Contains(*err, "CPU exceeds") {
		t.Fatalf("error on the smaller host = %v", err)
	}
	moveTo("unread", 0)
	if limits := dashboard.containerLimits("podman"); limits != nil {
		t.Fatalf("limits of a host with no reading = %+v", *limits)
	}
	if err := newWizard(dashboard).sizingError; err != nil {
		t.Fatalf("error on a host with no reading = %s", *err)
	}
}

func singleRawConfig() core.Config {
	configuration := config()
	maps.DeleteFunc(configuration.Profiles, func(id string, _ core.HarnessProfile) bool { return id != "claude-1" })
	configuration.Targets = map[string]core.TargetTemplate{"local": core.TargetTemplateLocalBare{}}
	return configuration
}

func singleProfileAndRawTargetCreateFromProjectWithoutConfirm(t *testing.T) {
	dashboard := wzNewDashboard(singleRawConfig(), core.NewStateState())
	dashboard.beginNew()
	if step := newWizard(dashboard).step; step != WizardStepProjectDirectory {
		t.Fatalf("step %v, want ProjectDirectory", step)
	}
	screen := strings.Join(capturedDrawn(dashboard, 100, 30), "\n")
	wzContains(t, screen, "1/1")
	wzContains(t, screen, "Create")
	wzNotContains(t, screen, "Back")
	if mode, ok := dashboard.mode.(ModeNew); ok {
		mode.projectDirectory = chat.PathInputFromValue("/work/project")
	}
	if action := readyKey(dashboard, key(tea.KeyEnter)); !isValidateProjectDirectory(action) {
		t.Fatalf("action %s, want a project directory validation", wzDebug(action))
	}
	dashboard.ApplyResolvedProjectDirectory(dashboard.PathInputContext(), "/work/project", "/work/project",
		core.ManagedWorktreeOptions{Available: true, DefaultCreate: true}, nil, nil)
	if step := newWizard(dashboard).step; step != WizardStepLaunching {
		t.Fatalf("step %v, want Launching", step)
	}
	wzNotContains(t, strings.Join(capturedDrawn(dashboard, 100, 30), "\n"), "Confirm")
	action, _ := dashboard.TakePrerequisiteCheck()
	captureDetail("action", "CreateSession with managed worktree enabled")
	if create, ok := action.(DashboardActionCreateSession); !ok || create.CreateManagedWorktree == nil || !*create.CreateManagedWorktree {
		t.Fatalf("action %s, want a creation with a managed worktree", wzDebug(action))
	}
	wzInDashboard(t, dashboard)
	if check, ok := dashboard.TakePrerequisiteCheck(); ok {
		t.Fatalf("a second check: %s", wzDebug(check))
	}
}

func singleProfileKeepsContainerSizingAndConfirm(t *testing.T) {
	configuration := config()
	maps.DeleteFunc(configuration.Profiles, func(id string, _ core.HarnessProfile) bool { return id != "claude-1" })
	dashboard := wzNewDashboard(configuration, core.NewStateState())
	readyOpenNewWizard(dashboard)
	if step := newWizard(dashboard).step; step != WizardStepTarget {
		t.Fatalf("step %v, want Target", step)
	}
	screen := strings.Join(capturedDrawn(dashboard, 120, 30), "\n")
	wzContains(t, screen, "1/3")
	wzNotContains(t, screen, "Back")
	readyKey(dashboard, key(tea.KeyEnter))
	if step := newWizard(dashboard).step; step != WizardStepBundle {
		t.Fatalf("step %v, want Bundle", step)
	}
	capturedDrawn(dashboard, 120, 30)
	readyKey(dashboard, key(tea.KeyEnter))
	if step := newWizard(dashboard).step; step != WizardStepReview {
		t.Fatalf("step %v, want Review", step)
	}
	capturedDrawn(dashboard, 120, 30)
}

// wzRawLocalSession points the dashboard's session-1 at a local directory
// on the `local` bare target.
func wzRawLocalSession(dashboard *DashboardState) *core.SessionRecord {
	session := dashboard.state.Mut().Sessions.GetMut("session-1")
	if session == nil {
		panic("no session-1")
	}
	session.ProjectDirectory = wzPtr("/work/project")
	session.TargetTemplateID = "local"
	return session
}

func singleProfileRawResumeStartsChecksWithoutConfirm(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.config.Set(singleRawConfig())
	wzRawLocalSession(dashboard)

	action := dashboard.BeginResumeFor("session-1")
	captureDetail("action", "PreflightResumeRepositories")
	if _, ok := action.(DashboardActionPreflightResumeRepositories); !ok {
		t.Fatalf("action %s", wzDebug(action))
	}
	if step := resumeWizard(dashboard).step; step != WizardStepLaunching {
		t.Fatalf("step %v, want Launching", step)
	}
	if !dashboard.resumePreflightInFlight() {
		t.Fatal("the resume check is running")
	}
	if check, ok := dashboard.TakePrerequisiteCheck(); ok {
		t.Fatalf("a second check: %s", wzDebug(check))
	}
	wzNotContains(t, strings.Join(capturedDrawn(dashboard, 100, 30), "\n"), "Confirm")
}

// wzIsExecutingMove is whether action is a Move that executes rather than
// prepares.
func wzIsExecutingMove(action DashboardAction) bool {
	move, ok := action.(DashboardActionMoveSession)
	return ok && move.PreparationRequestID == nil
}

func TestRawMoveSubmitsDisplayedPolicyWhenBothDestinationPickersAreSkipped(t *testing.T) {
	for _, destination := range []core.HarnessKind{core.HarnessKindClaude, core.HarnessKindDsh} {
		for _, stored := range []core.SubagentPolicy{
			{Mode: core.SubagentPolicyNative},
			{Mode: core.SubagentPolicyMjolnir},
			{Mode: core.SubagentPolicyMjolnir, Straightforward: &core.SubagentChoice{Model: "gpt-6-luna", Effort: wzPtr("max")}},
		} {
			dashboard := dashboardWithSession(runningSession())
			dashboard.config.Set(singleRawConfig())
			profile := dashboard.config.Get().Profiles["claude-1"]
			profile.Kind = destination
			dashboard.config.Mut().Profiles["claude-1"] = profile
			session := wzRawLocalSession(dashboard)
			session.Subagents = wzPtr(stored)
			dashboard.config.Mut().Subagents.Straightforward = []core.SubagentChoice{{Model: "worker"}}
			want := stored
			var change *core.SubagentPolicy
			if stored.IsNative() {
				want = wzPolicyNone
				change = &want
			} else if stored.Straightforward == nil {
				want.NoOracle = true
				change = &want
			} else {
				dashboard.config.Mut().Subagents.Oracle = []core.SubagentChoice{{Model: "advisor"}}
			}

			move, ok := dashboard.beginMove().(DashboardActionMoveSession)
			if !ok || move.PreparationRequestID == nil || !wzEqual(move.Subagents, change) {
				t.Fatal("prepare submits displayed policy")
			}
			request := *move.PreparationRequestID
			if step := resumeWizard(dashboard).step; step != WizardStepReview {
				t.Fatalf("step %v, want Review", step)
			}
			dashboard.takeSubagentDiscovery()
			if selected := resumeWizard(dashboard).subagents.selected(); !wzEqual(selected, want) {
				t.Fatalf("selected %s, want %s", wzDebugPolicy(selected), wzDebugPolicy(want))
			}
			preparation := movePreparation()
			preparation.Active = false
			preparation.Selection.Subagents = move.Subagents
			preparation.Selection.ProfileID = wzPtr("claude-1")
			preparation.Selection.TargetTemplateID = wzPtr("local")
			if !dashboard.ApplyMovePreparation(request, preparation) {
				t.Fatal("the preparation applies")
			}
			if check, _ := dashboard.TakePrerequisiteCheck(); wzIsExecutingMove(check) {
				t.Fatal("the review must not execute by itself")
			}
			capturedDrawn(dashboard, 100, 30)
			if executed, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionMoveSession); !ok || executed.PreparationRequestID != nil || !wzEqual(executed.Subagents, change) {
				t.Fatal("Enter executes the move with the displayed policy")
			}
			if check, _ := dashboard.TakePrerequisiteCheck(); wzIsExecutingMove(check) {
				t.Fatal("the move executes once")
			}
		}
	}
}

func TestRawResumeFastPathFailureWaitsForExplicitRetry(t *testing.T) {
	session := stoppedSession()
	session.ProjectDirectory = wzPtr("/work/project")
	session.TargetTemplateID = "local"
	dashboard := dashboardWithSession(session)
	dashboard.config.Set(singleRawConfig())
	if _, ok := dashboard.BeginResumeFor("session-1").(DashboardActionPreflightResumeRepositories); !ok {
		t.Fatal("the fast path starts the resume check")
	}
	firstGeneration := dashboard.SessionPreflightGeneration()
	capturedDrawn(dashboard, 100, 30)
	dashboard.FailResumePreflight("network unavailable")
	screen := strings.Join(capturedDrawn(dashboard, 100, 30), "\n")
	wzContains(t, screen, "network unavailable")
	wzContains(t, screen, "Retry")
	wzNotContains(t, screen, "confirm")
	if check, ok := dashboard.TakePrerequisiteCheck(); ok {
		t.Fatalf("a failed check waits for Retry: %s", wzDebug(check))
	}
	if _, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionPreflightResumeRepositories); !ok {
		t.Fatal("Retry starts the resume check again")
	}
	if dashboard.SessionPreflightGeneration() == firstGeneration {
		t.Fatal("Retry runs under a new generation")
	}
	if !dashboard.resumePreflightInFlight() {
		t.Fatal("the retried check is running")
	}
	if err := resumeWizard(dashboard).preflightError; err != nil {
		t.Fatalf("error %q survived the retry", *err)
	}
}

func TestMoveCheckboxMouseSelectionPreservesRecordAndReprepares(t *testing.T) {
	mjolnir := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	workersOnly := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, NoOracle: true}
	for _, size := range [][2]int{{120, 40}, {80, 32}, {60, 24}} {
		width, height := size[0], size[1]
		session := runningSession()
		session.ProjectDirectory = wzPtr("/work/project")
		session.TargetTemplateID = "local"
		session.Subagents = wzPtr(mjolnir)
		dashboard := dashboardWithSession(session)
		dashboard.config.Set(singleRawConfig())
		config := &dashboard.config.Mut().Subagents
		config.Straightforward = []core.SubagentChoice{{Model: "worker"}}
		config.Oracle = []core.SubagentChoice{{Model: "advisor"}}
		move, ok := dashboard.beginMove().(DashboardActionMoveSession)
		if !ok || move.PreparationRequestID == nil || move.Subagents != nil {
			t.Fatal("prepare")
		}
		preparation := movePreparation()
		preparation.Selection.Subagents = move.Subagents
		preparation.Selection.ProfileID = wzPtr("claude-1")
		preparation.Selection.TargetTemplateID = wzPtr("local")
		dashboard.ApplyMovePreparation(*move.PreparationRequestID, preparation)
		dashboard.takeSubagentDiscovery()
		resumeWizard(dashboard).form.Focus(WizardControlOracle)
		lines := capturedDrawn(dashboard, width, height)
		choice := point(lines, "Oracle")
		for _, kind := range []tea.MouseMsg{tea.MouseClickMsg{Button: tea.MouseLeft}, tea.MouseReleaseMsg{Button: tea.MouseLeft}} {
			dashboard.HandleMouse(mouseAt(kind, uv.Pos(choice.X+1, choice.Y)))
			capturedDrawn(dashboard, width, height)
		}
		if policy := resumeWizard(dashboard).subagents.policy; !wzEqual(policy, workersOnly) {
			t.Fatalf("policy %s, want worker-only", wzDebugPolicy(policy))
		}
		if resumeWizard(dashboard).preparation != nil {
			t.Fatal("the committed choice drops the preparation")
		}
		if recorded, _ := dashboard.state.Get().Sessions.Get("session-1"); recorded.Subagents == nil || !wzEqual(*recorded.Subagents, mjolnir) {
			t.Fatal("draft does not change recorded policy")
		}
		check, _ := dashboard.TakePrerequisiteCheck()
		prepare, ok := check.(DashboardActionMoveSession)
		if !ok || prepare.Subagents == nil || !wzEqual(*prepare.Subagents, workersOnly) || prepare.PreparationRequestID == nil {
			t.Fatal("the committed worker-only choice must reach preparation")
		}
		// Hard-won: 5390a50d: the displayed delegation choice was sealed as an omitted override.
		wrong := movePreparation()
		wrong.Selection.ProfileID = wzPtr("claude-1")
		wrong.Selection.TargetTemplateID = wzPtr("local")
		if !dashboard.ApplyMovePreparation(*prepare.PreparationRequestID, wrong) {
			t.Fatal("the preparation applies")
		}
		if mode, ok := dashboard.mode.(ModeResume); ok {
			mode.form.Focus(WizardControlSubmit)
		}
		retry, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionMoveSession)
		if !ok || retry.Subagents == nil || !wzEqual(*retry.Subagents, workersOnly) || retry.PreparationRequestID == nil {
			t.Fatal("a preparation that lost worker-only must be prepared again")
		}
		wrong.Selection.Subagents = wzPtr(workersOnly)
		if !dashboard.ApplyMovePreparation(*retry.PreparationRequestID, wrong) {
			t.Fatal("the corrected preparation applies")
		}
		if mode, ok := dashboard.mode.(ModeResume); ok {
			mode.form.Focus(WizardControlSubmit)
		}
		executed, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionMoveSession)
		if !ok || executed.Subagents == nil || !wzEqual(*executed.Subagents, workersOnly) || executed.PreparationRequestID != nil {
			t.Fatal("the move executes with worker-only")
		}
	}
}

// wzScenario is one golden scenario: its label and what it runs.
type wzScenario struct {
	label string
	run   func(*testing.T)
}

// wzCaptureGolden runs scenarios under capture and compares what they
// recorded with the named golden.
func wzCaptureGolden(t *testing.T, name string, scenarios []wzScenario) {
	t.Helper()
	takeGoldenOutput()
	for _, scenario := range scenarios {
		captureScenario(t, scenario.label, scenario.run)
	}
	core.AssertGolden(t, "testdata", name, takeGoldenOutput())
}

func TestGoldenProjectPicker(t *testing.T) {
	wzCaptureGolden(t, "project-picker", []wzScenario{
		{"recent_mount_list_filters_attached_sources_and_scrolls", TestRecentMountListFiltersAttachedSourcesAndScrolls},
		{"project_picker_skips_empty_saved_projects_and_offers_github_from_recent", projectPickerSkipsEmptySavedProjectsAndOffersGithubFromRecent},
		{"saved_projects_show_every_source_of_the_selection_and_stack_add_and_remove", savedProjectsShowEverySourceOfTheSelectionAndStackAddAndRemove},
		{"project_picker_url_enter_creates_one_repository_and_advances_to_review", projectPickerURLEnterCreatesOneRepositoryAndAdvancesToReview},
		{"project_picker_multiple_sources_wait_for_submit_and_remove_selected", projectPickerMultipleSourcesWaitForSubmitAndRemoveSelected},
		{"project_picker_github_search_chooses_the_keyboard_selected_result", projectPickerGithubSearchChoosesTheKeyboardSelectedResult},
		{"project_picker_multiple_discovery_selection_toggles_members_and_can_change_primary", projectPickerMultipleDiscoverySelectionTogglesMembersAndCanChangePrimary},
		{"project_picker_mouse_tabs_and_single_repository_choice_work_on_small_terminals", projectPickerMouseTabsAndSingleRepositoryChoiceWorkOnSmallTerminals},
		{"project_picker_url_or_path_submits_a_local_repository_path", projectPickerURLOrPathSubmitsALocalRepositoryPath},
		{"project_picker_results_remain_visible_with_multiple_selected_repositories", projectPickerResultsRemainVisibleWithMultipleSelectedRepositories},
		{"project_picker_mouse_multiple_toggle_and_url_add_keep_input_above_actions", projectPickerMouseMultipleToggleAndURLAddKeepInputAboveActions},
		{"directory_completion_lists_every_candidate_and_selects_with_keys", directoryCompletionListsEveryCandidateAndSelectsWithKeys},
		{"clicking_a_recent_project_fills_the_field_and_enter_validates_it", clickingARecentProjectFillsTheFieldAndEnterValidatesIt},
		{"new_tab_creates_a_repository_or_takes_the_existing_one", newTabCreatesARepositoryOrTakesTheExistingOne},
		{"directory_step_creates_a_repository_in_a_new_folder", directoryStepCreatesARepositoryInANewFolder},
	})
}

func newTabCreatesARepositoryOrTakesTheExistingOne(t *testing.T) {
	dashboard := dashboardAtProjectPicker(t)
	activateProjectControl(dashboard, WizardControlProjectNew)
	typeSource(dashboard, "acme/fresh")
	focusProjectControl(dashboard, WizardControlNewRepositoryPublic)
	readyKey(dashboard, key(tea.KeySpace))
	capturedDrawn(dashboard, 80, 24)
	create := core.CreateProjectRequest{Repository: "acme/fresh", Public: true}
	wzAction(t, activateProjectControl(dashboard, WizardControlNext), DashboardActionCreateProject{Request: create, RequestID: awaitedProject(dashboard)})
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{})
	// The frame drawn during the request must not leave Enter on Create project.
	drawn(dashboard, 80, 24)
	dashboard.FailProjectCreation(awaitedProject(dashboard), "acme/fresh already exists on GitHub.", true)
	capturedDrawn(dashboard, 80, 24)
	capturedDrawn(dashboard, 60, 20)
	create.UseExisting = true
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionCreateProject{Request: create, RequestID: awaitedProject(dashboard)})
	created := config()
	dashboard.ApplyCreatedBundle(awaitedProject(dashboard), created, slices.Sorted(maps.Keys(created.Bundles))[0], nil)
	if step := projectWizard(dashboard).step; step != WizardStepReview {
		t.Fatalf("step %v, want Review", step)
	}
}

func directoryStepCreatesARepositoryInANewFolder(t *testing.T) {
	dashboard := wzNewDashboard(singleRawConfig(), core.NewStateState())
	readyOpenNewWizard(dashboard)
	wizard := newWizard(dashboard)
	if wizard.step != WizardStepProjectDirectory {
		t.Fatalf("step %v, want ProjectDirectory", wizard.step)
	}
	capturedDrawn(dashboard, 80, 24)
	typeSource(dashboard, "/work/fresh")
	focusProjectControl(dashboard, WizardControlNewRepository)
	readyKey(dashboard, key(tea.KeySpace))
	capturedDrawn(dashboard, 80, 24)
	target, directory := wizard.target, "/work/fresh"
	create := core.CreateProjectRequest{Repository: "fresh", TargetID: target, Directory: directory}
	wzAction(t, activateProjectControl(dashboard, WizardControlNext), DashboardActionCreateProject{Request: create, RequestID: awaitedProject(dashboard)})
	capturedDrawn(dashboard, 80, 24)
	dashboard.FailProjectCreation(awaitedProject(dashboard), "me/fresh is on GitHub, but it could not be cloned into /work/fresh: no route to host", true)
	capturedDrawn(dashboard, 80, 24)
	create.UseExisting = true
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionCreateProject{Request: create, RequestID: awaitedProject(dashboard)})
	dashboard.FailProjectCreation(awaitedProject(dashboard), "fresh already exists on GitHub.", true)
	focusProjectControl(dashboard, WizardControlProjectDirectory)
	typeSource(dashboard, "er")
	if newWizard(dashboard).offersExisting() {
		t.Fatal("the offer to use fresh outlived its folder")
	}
	newWizard(dashboard).projectDirectory.SetValue(directory)
	dashboard.askProject(newWizard(dashboard), false)
	dashboard.ApplyCreatedProjectDirectory(awaitedProject(dashboard), "me/fresh", directory)
	// The new folder goes through the same check as any other.
	check, _ := dashboard.TakePrerequisiteCheck()
	wzAction(t, check, DashboardActionValidateProjectDirectory{TargetTemplateID: target, Directory: directory})
}

// A folder check that answers while the repository is created is about the
// folder as it was: it must neither move the draft on nor outlive the clone.
func TestCreatingARepositoryDropsAnEarlierFolderCheck(t *testing.T) {
	dashboard := wzNewDashboard(singleRawConfig(), core.NewStateState())
	readyOpenNewWizard(dashboard)
	target, directory := newWizard(dashboard).target, "/work/fresh"
	typeSource(dashboard, directory)
	check := DashboardActionValidateProjectDirectory{TargetTemplateID: target, Directory: directory}
	wzAction(t, activateProjectControl(dashboard, WizardControlNext), check)
	pending := dashboard.PathInputContext()
	dashboard.ApplyResolvedProjectDirectory(pending, directory, directory, core.ManagedWorktreeOptions{}, new(core.PlainDirectoryReviewOff(core.PlainDirectoryNoRepository).English()), nil)
	newWizard(dashboard).step = WizardStepProjectDirectory
	wzAction(t, activateProjectControl(dashboard, WizardControlNext), check)
	pending = dashboard.PathInputContext()

	newWizard(dashboard).newRepository.enabled = true
	wzAction(t, dashboard.submitNewRepository(newWizard(dashboard), false), DashboardActionCreateProject{
		RequestID: awaitedProject(dashboard),
		Request:   core.CreateProjectRequest{Repository: "fresh", TargetID: target, Directory: directory},
	})
	dashboard.ApplyResolvedProjectDirectory(pending, directory, directory, core.ManagedWorktreeOptions{}, new(core.PlainDirectoryReviewOff(core.PlainDirectoryNoRepository).English()), nil)
	if step := newWizard(dashboard).step; step != WizardStepProjectDirectory {
		t.Fatalf("the earlier check moved the draft to step %v", step)
	}
	dashboard.ApplyCreatedProjectDirectory(awaitedProject(dashboard), "me/fresh", directory)
	if wizard := newWizard(dashboard); wizard.InputLocked() || wizard.selectedReviewNotice() != nil {
		t.Fatalf("locked %v, review off %v", wizard.InputLocked(), wizard.selectedReviewNotice() != nil)
	}
	again, _ := dashboard.TakePrerequisiteCheck()
	wzAction(t, again, check)
}

func TestGoldenProfilePickerTable(t *testing.T) {
	wzCaptureGolden(t, "profile-picker-table", []wzScenario{
		{"new_session_remembers_provider_expansion", newSessionRemembersProviderExpansion},
		{"new_session_profile_step_aligns_its_columns", newSessionProfileStepAlignsItsColumns},
		{"new_session_profile_step_shows_weekly_and_five_hour_percentages", newSessionProfileStepShowsWeeklyAndFiveHourPercentages},
		{"resume_profile_step_aligns_its_columns", resumeProfileStepAlignsItsColumns},
		{"a_missing_profile_is_left_out_of_the_profile_step_and_named", aMissingProfileIsLeftOutOfTheProfileStepAndNamed},
	})
}

func newSessionRemembersProviderExpansion(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	openNewSessionWizard(dashboard)
	if expanded := newWizard(dashboard).expandedProviders; len(expanded) != 0 {
		t.Fatalf("expanded providers %v, want none", expanded)
	}
	if id, ok := newWizard(dashboard).selectedProfileID(dashboard); !ok || id != "codex-1" {
		t.Fatalf("selected profile %q (%t), want codex-1", id, ok)
	}
	capturedDrawn(dashboard, 120, 30)
	// Expand a different provider from the recent launch's OPENAI selection.
	readyKey(dashboard, key(tea.KeyUp))
	readyKey(dashboard, key(tea.KeyRight))
	expanded := maps.Clone(newWizard(dashboard).expandedProviders)
	if len(expanded) == 0 {
		t.Fatal("Right must expand the focused provider")
	}
	// Move onto a concrete profile, then reopen: its provider stays expanded.
	readyKey(dashboard, key(tea.KeyRight))
	readyKey(dashboard, key(tea.KeyEscape))
	openNewSessionWizard(dashboard)
	if got := newWizard(dashboard).expandedProviders; !maps.Equal(got, expanded) {
		t.Fatalf("expanded providers %v, want %v", got, expanded)
	}
	capturedDrawn(dashboard, 120, 30)
	readyKey(dashboard, key(tea.KeyUp))
	readyKey(dashboard, key(tea.KeyLeft))
	readyKey(dashboard, key(tea.KeyEscape))
	openNewSessionWizard(dashboard)
	if got := newWizard(dashboard).expandedProviders; len(got) != 0 {
		t.Fatalf("expanded providers %v, want none", got)
	}
	if got := newWizard(dashboard).effectiveExpandedProviders(dashboard); len(got) != 0 {
		t.Fatalf("effective expanded providers %v, want none", got)
	}
	capturedDrawn(dashboard, 120, 30)
}

func newSessionWizardKeepsItsFrameAcrossSteps(t *testing.T) {
	for _, size := range [][2]int{{140, 40}, {60, 22}} {
		width, height := size[0], size[1]
		dashboard := dashboardWithSession(stoppedSession())
		dashboard.beginNewWizard()
		var frameBounds *[4]int
		for _, step := range []WizardStep{
			WizardStepProfile,
			WizardStepTarget,
			WizardStepBundle,
			WizardStepNewBundle,
			WizardStepProjectDirectory,
			WizardStepReview,
			WizardStepMounts,
			WizardStepLaunching,
		} {
			wizard := newWizard(dashboard)
			wizard.step = step
			wizard.form = chat.NewDialog[WizardControl]()
			// Hard-won: ee7ee2012: wizard steps moved and resized the frame around their content.
			lines := capturedDrawn(dashboard, width, height)
			title := "New session"
			switch step {
			case WizardStepNewBundle:
				title = "Choose a project"
			case WizardStepMounts:
				title = "Add attached directory"
			case WizardStepLaunching:
				title = "Creating session"
			default:
			}
			top := wizardsRowOf(lines, title)
			row := []rune(lines[top])
			left := slices.Index(row, '╭')
			right := -1
			for index := len(row) - 1; index >= 0; index-- {
				if row[index] == '╮' {
					right = index
					break
				}
			}
			if left < 0 || right < 0 {
				t.Fatalf("%v: no frame corners on %q", step, lines[top])
			}
			bottom := -1
			for y := top + 1; y < len(lines); y++ {
				if cells := []rune(lines[y]); left < len(cells) && cells[left] == '╰' {
					bottom = y
					break
				}
			}
			if bottom < 0 {
				t.Fatalf("%v: no frame bottom: %q", step, lines)
			}
			bounds := [4]int{left, top, right - left + 1, bottom - top + 1}
			if frameBounds == nil {
				frameBounds = &bounds
			}
			if *frameBounds != bounds {
				t.Fatalf("%v: frame %v, want %v", step, bounds, *frameBounds)
			}
			if bounds[2] > 84 || bounds[3] > 24 {
				t.Fatalf("%v: frame %v is too large", step, bounds)
			}
		}
	}
}

func newReviewAllowsMjolnirGuardianOnRawHosts(t *testing.T) {
	build := func(withPodman bool) *DashboardState {
		configuration := config()
		configuration.Profiles = map[string]core.HarnessProfile{"kimi-1": wzKimiProfile()}
		podman := config().Targets["podman"]
		configuration.Targets = map[string]core.TargetTemplate{"localhost": core.TargetTemplateLocalBare{}}
		if withPodman {
			configuration.Targets["podman"] = podman
		}
		dashboard := wzNewDashboard(configuration, core.NewStateState())
		dashboard.beginNew()
		wizard := newWizard(dashboard)
		wizard.projectDirectory.SetValue("/home/me/project")
		wizard.target = "localhost"
		wizard.profileStepSkipped = false
		wizard.targetStepSkipped = false
		wizard.step = WizardStepReview
		return dashboard
	}
	draw := func(dashboard *DashboardState) string {
		terminal := newWizardsTerminal(140, 32)
		terminal.draw(dashboard)
		lines := terminal.lines()
		captureRender(140, 32, lines)
		return strings.Join(lines, "\n")
	}

	for _, withPodman := range []bool{false, true} {
		screen := draw(build(withPodman))
		wzContains(t, screen, "kimi-1")
		if strings.Contains(screen, "sandbox") || strings.Contains(screen, "runs directly on the host") {
			t.Fatalf("a raw host is not warned about:\n%s", screen)
		}
	}
}

func resumeReviewAllowsMjolnirGuardianOnRawHosts(t *testing.T) {
	session := stoppedSession()
	session.TargetTemplateID = "localhost"
	session.ProjectDirectory = wzPtr("/work/project")
	session.HarnessKind = core.HarnessKindKimi
	session.LastProfile = "kimi-1"
	dashboard := dashboardWithSession(session)
	dashboard.config.Set(standardLocalTargetsConfig())
	dashboard.config.Mut().Profiles = map[string]core.HarnessProfile{"kimi-1": wzKimiProfile()}
	action := dashboard.BeginResumeFor("session-1")
	captureAction(action)
	answerTargetChecks(dashboard, nil)
	wizard := resumeWizard(dashboard)
	wizard.target = "localhost"
	wizard.profileStepSkipped = false
	wizard.targetStepSkipped = false
	wizard.step = WizardStepReview
	review := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
	wzContains(t, review, "kimi-1")
	if strings.Contains(review, "sandbox") {
		t.Fatalf("a raw host is not warned about:\n%s", review)
	}
}

func moveRecoveryReviewShowsCheckpointTime(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	requestID := openMoveReview(t, dashboard)
	preparation := movePreparation()
	preparation.SourceRecovery = &core.MoveRecoveryNotice{CreatedAt: "2026-12-04T12:00:00Z", LiveCheckpoint: true}
	if !dashboard.ApplyMovePreparation(requestID, preparation) {
		t.Fatal("the preparation was not applied")
	}
	lines := strings.Join(capturedDrawn(dashboard, 140, 40), "\n")
	if !strings.Contains(lines, "2026-12-04T12:00:00Z") {
		t.Fatalf("the review does not show the checkpoint time:\n%s", lines)
	}
}

func TestGoldenWizardTargetStep(t *testing.T) {
	wzCaptureGolden(t, "wizard-target-step", []wzScenario{
		{"move_recovery_review_shows_checkpoint_time", moveRecoveryReviewShowsCheckpointTime},
		{"new_review_allows_mjolnir_guardian_on_raw_hosts", newReviewAllowsMjolnirGuardianOnRawHosts},
		{"resume_review_allows_mjolnir_guardian_on_raw_hosts", resumeReviewAllowsMjolnirGuardianOnRawHosts},
		{"new_session_wizard_keeps_its_frame_across_steps", newSessionWizardKeepsItsFrameAcrossSteps},
		{"new_session_prefers_interactive_choices_over_newer_unattended_sessions", newSessionPrefersInteractiveChoicesOverNewerUnattendedSessions},
		{"new_session_skips_the_target_step_when_only_one_target_is_offered", newSessionSkipsTheTargetStepWhenOnlyOneTargetIsOffered},
		{"a_machine_without_a_runtime_keeps_the_target_step_and_says_why", aMachineWithoutARuntimeKeepsTheTargetStepAndSaysWhy},
		{"add_machine_leaves_the_target_step_for_settings_and_returns_to_it", addMachineLeavesTheTargetStepForSettingsAndReturnsToIt},
		{"new_session_shows_the_target_step_when_a_second_target_may_be_chosen", newSessionShowsTheTargetStepWhenASecondTargetMayBeChosen},
		{"a_lone_container_target_keeps_its_step_for_sizing", aLoneContainerTargetKeepsItsStepForSizing},
		{"resume_raw_legacy_offers_daemon_decision", resumeRawLegacyOffersDaemonDecision},
		{"resume_shows_the_target_step_when_two_targets_suit_the_session", resumeShowsTheTargetStepWhenTwoTargetsSuitTheSession},
		{"move_skips_the_target_step_when_only_one_target_suits_the_session", moveSkipsTheTargetStepWhenOnlyOneTargetSuitsTheSession},
		{"move_shows_the_target_step_when_two_targets_suit_the_session", moveShowsTheTargetStepWhenTwoTargetsSuitTheSession},
		{"selecting_a_row_skips_the_hidden_target", selectingARowSkipsTheHiddenTarget},
		{"target_step_draws_a_table_and_offers_resize_keys_only_for_sized_targets", targetStepDrawsATableAndOffersResizeKeysOnlyForSizedTargets},
		{"container_fields_are_underlined_before_focus_and_clickable_on_small_terminals", containerFieldsAreUnderlinedBeforeFocusAndClickableOnSmallTerminals},
	})
}

func TestGoldenSingleChoiceFastPaths(t *testing.T) {
	wzCaptureGolden(t, "single-choice-fast-paths", []wzScenario{
		{"single_profile_and_raw_target_create_from_project_without_confirm", singleProfileAndRawTargetCreateFromProjectWithoutConfirm},
		{"single_profile_keeps_container_sizing_and_confirm", singleProfileKeepsContainerSizingAndConfirm},
		{"single_profile_raw_resume_starts_checks_without_confirm", singleProfileRawResumeStartsChecksWithoutConfirm},
		{"a_skipped_target_step_still_offers_add_machine_and_comes_back_to_the_step", aSkippedTargetStepStillOffersAddMachineAndComesBackToTheStep},
	})
}

var (
	wzPolicyNative  = core.SubagentPolicy{Mode: core.SubagentPolicyNative}
	wzPolicyMjolnir = core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	wzPolicyNone    = core.SubagentPolicy{Mode: core.SubagentPolicyNone}
)

// wzPolicyIs fails t unless policy is want.
func wzPolicyIs(t testing.TB, policy, want core.SubagentPolicy) {
	t.Helper()
	if !wzEqual(policy, want) {
		t.Fatalf("policy %s, want %s", wzDebugPolicy(policy), wzDebugPolicy(want))
	}
}

// wzRememberPolicy records policy as the last delegation choice for
// profile.
func wzRememberPolicy(dashboard *DashboardState, profile string, policy core.SubagentPolicy) {
	state := dashboard.state.Mut()
	if state.LastSubagentPolicies == nil {
		state.LastSubagentPolicies = map[string]core.SubagentPolicy{}
	}
	state.LastSubagentPolicies[profile] = policy
}

// wzSetProfileKind changes the harness of one configured profile.
func wzSetProfileKind(dashboard *DashboardState, id string, kind core.HarnessKind) {
	profile := dashboard.config.Get().Profiles[id]
	profile.Kind = kind
	dashboard.config.Mut().Profiles[id] = profile
}

// wzCreateSubagents is the delegation the open new-session wizard would
// create with.
func wzCreateSubagents(t testing.TB, dashboard *DashboardState) *core.SubagentPolicy {
	t.Helper()
	create, ok := dashboard.createSessionActionWithoutClosing(newWizard(dashboard)).(DashboardActionCreateSession)
	if !ok {
		t.Fatal("create")
	}
	return create.Subagents
}

func TestGoldenCreateDelegationAvailabilityAndSubmission(t *testing.T) {
	var output strings.Builder
	for _, configured := range []bool{false, true} {
		dashboard := dashboardWithSession(stoppedSession())
		if configured {
			choice := core.SubagentChoice{Model: "model"}
			subagents := &dashboard.config.Mut().Subagents
			subagents.Primary = []core.SubagentChoice{choice}
			subagents.Straightforward = []core.SubagentChoice{choice}
			subagents.Subtle = []core.SubagentChoice{choice}
			subagents.Oracle = []core.SubagentChoice{{Model: "advisor", Effort: wzPtr("high")}}
		}
		dashboard.beginNewWizard()
		newWizard(dashboard).step = WizardStepReview
		dashboard.takeSubagentDiscovery()
		screen := strings.Join(drawn(dashboard, 140, 40), "\n")
		fmt.Fprintf(&output, "=== configured=%t ===\n%s\n", configured, screen)
		if !configured {
			wzPolicyIs(t, *wzCreateSubagents(t, dashboard), wzPolicyNone)
			continue
		}
		wzPolicyIs(t, *wzCreateSubagents(t, dashboard), wzPolicyMjolnir)
		toggle := func(control WizardControl, want core.SubagentPolicy) {
			t.Helper()
			newWizard(dashboard).form.Focus(control)
			drawn(dashboard, 140, 40)
			dashboard.HandleKey(key(' '))
			dashboard.takeSubagentDiscovery()
			got := wzCreateSubagents(t, dashboard)
			if got == nil || !got.Equal(want) {
				t.Fatalf("submitted %+v, want %+v", got, want)
			}
		}
		oracleOnly := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, NoWorkers: true}
		toggle(WizardControlWorkers, oracleOnly)
		fmt.Fprintf(&output, "=== oracle only ===\n%s\n", strings.Join(drawn(dashboard, 140, 40), "\n"))
		toggle(WizardControlOrchestrators, core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: true})
		fmt.Fprintf(&output, "=== orchestrators enabled ===\n%s\n", strings.Join(drawn(dashboard, 140, 40), "\n"))
		toggle(WizardControlWorkers, oracleOnly)
		toggle(WizardControlOracle, wzPolicyNone)
		wzRememberPolicy(dashboard, "", oracleOnly)
		dashboard.beginNewWizard()
		dashboard.takeSubagentDiscovery()
		wzPolicyIs(t, newWizard(dashboard).subagents.policy, oracleOnly)
	}
	core.AssertGolden(t, "testdata", "create-delegation", output.String())
}

func TestMoveUnconfiguredDelegationRetainsNoneUntilChanged(t *testing.T) {
	session := runningSession()
	session.ProjectDirectory = wzPtr("/work/project")
	session.TargetTemplateID = "local"
	session.Subagents = wzPtr(wzPolicyNone)
	dashboard := dashboardWithSession(session)
	dashboard.config.Set(singleRawConfig())
	dashboard.beginMove()
	dashboard.takeSubagentDiscovery()
	wizard := resumeWizard(dashboard)
	wzPolicyIs(t, wizard.subagents.policy, wzPolicyNone)
	if reason, ok := wizard.subagents.unavailableReason(); !ok || !strings.Contains(reason, "Settings") {
		t.Fatalf("reason %q (%t)", reason, ok)
	}
	if wizard.subagents.toggle(WizardControlWorkers) {
		t.Fatal("unconfigured Mjolnir cannot be chosen")
	}
	if change := resumeWizard(dashboard).subagentChange(dashboard); change != nil {
		t.Fatalf("change %s, want none", wzDebugPolicy(*change))
	}
	wzContains(t, strings.Join(drawn(dashboard, 140, 40), "\n"), "Set up workers")
}

func TestDelegationRejectsDisabledMjolnirOnCreateAndMove(t *testing.T) {
	draft := newSubagentDraft(wzPolicyNone)
	configuration := config()
	configuration.Subagents.Oracle = []core.SubagentChoice{{Model: "advisor"}}
	draft.updateChoices("claude-1", &configuration)
	if draft.toggle(WizardControlWorkers) || !draft.toggle(WizardControlOracle) {
		t.Fatal("the oracle should work without a worker pool")
	}
	wzPolicyIs(t, draft.selected(), core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, NoWorkers: true})
	profile := configuration.Profiles["claude-1"]
	profile.Kind = core.HarnessKindKimi
	configuration.Profiles["claude-1"] = profile
	draft = newSubagentDraft(core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: true})
	draft.updateChoices("claude-1", &configuration)
	if !draft.toggle(WizardControlWorkers) || !draft.toggle(WizardControlOracle) {
		t.Fatal("Move must let the user clear existing grants on an unsupported profile")
	}
	wzPolicyIs(t, draft.selected(), wzPolicyNone)
	if reason, failed := draft.error(); failed {
		t.Fatal(reason)
	}
	if draft.toggle(WizardControlWorkers) || draft.toggle(WizardControlOracle) || draft.toggle(WizardControlOrchestrators) {
		t.Fatal("Kimi cannot use Mjolnir")
	}
}

func TestMoveValidatesDisplayedGrantsOnUnsupportedProfile(t *testing.T) {
	for _, noWorkers := range []bool{false, true} {
		session := runningSession()
		session.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, NoWorkers: noWorkers, NoOracle: !noWorkers}
		dashboard := dashboardWithSession(session)
		dashboard.config.Mut().Subagents.Straightforward = []core.SubagentChoice{{Model: "worker"}}
		dashboard.beginMove()
		wizard := resumeWizard(dashboard)
		wzSetProfileKind(dashboard, wizard.destinationProfile(), core.HarnessKindKimi)
		wizard.step = WizardStepReview
		dashboard.takeSubagentDiscovery()
		if !noWorkers {
			if !wizard.invalidDelegation(dashboard) || !wizard.subagents.toggle(WizardControlWorkers) {
				t.Fatal("checked Workers must be clearable before moving to Kimi")
			}
		}
		if wizard.invalidDelegation(dashboard) {
			t.Fatal("no grants are displayed after clearing Workers or losing the Oracle model")
		}
		move, ok := dashboard.startMovePreparation(wizard).(DashboardActionMoveSession)
		if !ok || move.Subagents == nil || !move.Subagents.Equal(wzPolicyNone) {
			t.Fatalf("expected a move with all grants cleared, got %+v", move)
		}
	}
}

// wzMjolnirWith is Mjolnir delegation with model as the straightforward
// choice.
func wzMjolnirWith(model string) core.SubagentPolicy {
	return core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, NoOracle: true, Straightforward: &core.SubagentChoice{Model: model}}
}

// Hard-won: P2 review: changing Create's profile stranded remembered Mjolnir on an unsupported harness.
func TestCreateDelegationTracksProfileAvailabilityInBothDirections(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	choice := core.SubagentChoice{Model: "model"}
	dashboard.config.Mut().Subagents.Straightforward = []core.SubagentChoice{choice}
	dashboard.config.Mut().Subagents.Subtle = []core.SubagentChoice{choice}
	wzSetProfileKind(dashboard, "claude-1", core.HarnessKindGrok)
	wzRememberPolicy(dashboard, "codex-1", wzMjolnirWith("codex-model"))
	wzRememberPolicy(dashboard, "claude-1", wzMjolnirWith("grok-model"))
	dashboard.beginNewWizard()
	supported := profileChoiceProfile("codex-1")
	unsupported := profileChoiceProfile("claude-1")
	for _, step := range []struct {
		profile  ProfileChoice
		expected core.SubagentPolicy
	}{
		{supported, wzMjolnirWith("codex-model")},
		{unsupported, wzPolicyNone},
		{supported, wzMjolnirWith("codex-model")},
	} {
		newWizard(dashboard).setProfileChoice(step.profile)
		dashboard.takeSubagentDiscovery()
		wizard := newWizard(dashboard)
		wzPolicyIs(t, wizard.subagents.policy, step.expected)
		if message, ok := wizard.subagents.error(); ok {
			t.Fatalf("error %q", message)
		}
	}
	// A same-profile explicit choice survives availability refreshes.
	// Switching profiles loads that destination's saved policy.
	newWizard(dashboard).setProfileChoice(unsupported)
	dashboard.takeSubagentDiscovery()
	wizard := newWizard(dashboard)
	wizard.subagents.toggle(WizardControlWorkers)
	wizard.setProfileChoice(supported)
	dashboard.takeSubagentDiscovery()
	wzPolicyIs(t, newWizard(dashboard).subagents.policy, wzMjolnirWith("codex-model"))
}

// Hard-won: P2 review: Create did not reconcile delegation after global availability changed.
func TestCreateDelegationTracksConfigAvailabilityWithoutOverwritingExplicitChoices(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.beginNewWizard()
	supported := profileChoiceProfile("codex-1")
	wizard := newWizard(dashboard)
	wizard.setProfileChoice(supported)
	wizard.step = WizardStepReview
	workersOnly := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, NoOracle: true}
	choice := core.SubagentChoice{Model: "model"}
	subagents := func() *core.SubagentConfig { return &dashboard.config.Mut().Subagents }
	subagents().Straightforward = []core.SubagentChoice{choice}
	subagents().Subtle = []core.SubagentChoice{choice}
	dashboard.SetProfileCapabilities(core.ProfileCapabilitiesSnapshot{})
	wzPolicyIs(t, newWizard(dashboard).subagents.policy, workersOnly)
	// Subtle is optional: straightforward alone keeps Mjolnir available.
	subagents().Subtle = nil
	dashboard.SetProfileCapabilities(core.ProfileCapabilitiesSnapshot{})
	wzPolicyIs(t, newWizard(dashboard).subagents.policy, workersOnly)
	// Subtle alone is never enough.
	subagents().Straightforward = nil
	subagents().Subtle = []core.SubagentChoice{choice}
	dashboard.SetProfileCapabilities(core.ProfileCapabilitiesSnapshot{})
	wzPolicyIs(t, newWizard(dashboard).subagents.policy, wzPolicyNone)
	if message, ok := newWizard(dashboard).subagents.error(); ok {
		t.Fatalf("error %q", message)
	}
	wzPolicyIs(t, *newWizard(dashboard).subagents.createSelection(), wzPolicyNone)
	subagents().Straightforward = []core.SubagentChoice{choice}
	dashboard.SetProfileCapabilities(core.ProfileCapabilitiesSnapshot{})
	wizard = newWizard(dashboard)
	wzPolicyIs(t, wizard.subagents.policy, workersOnly)
	created := wzCreateSubagents(t, dashboard)
	wzPolicyIs(t, *created, workersOnly)
	subagents().Oracle = []core.SubagentChoice{{Model: "later"}}
	session := core.SessionRecord{Subagents: created, HarnessKind: core.HarnessKindCodex}
	if len(session.EffectiveOracle(subagents())) != 0 {
		t.Fatal("configuring an oracle later must not grant it to this session")
	}
	subagents().Oracle = nil
	wizard.subagents.toggle(WizardControlWorkers)
	wizard.subagents.toggle(WizardControlWorkers)
	subagents().Straightforward = nil
	dashboard.SetProfileCapabilities(core.ProfileCapabilitiesSnapshot{})
	wzPolicyIs(t, newWizard(dashboard).subagents.policy, wzPolicyNone)
	subagents().Straightforward = []core.SubagentChoice{choice}
	wzRememberPolicy(dashboard, "", wzPolicyNative)
	dashboard.SetProfileCapabilities(core.ProfileCapabilitiesSnapshot{})
	wzPolicyIs(t, newWizard(dashboard).subagents.policy, core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, NoOracle: true})
	if selection := newWizard(dashboard).subagents.createSelection(); selection == nil || !selection.WorkersEnabled() || selection.OracleEnabled() {
		t.Fatalf("selection %v, want Mjolnir", selection)
	}
}

// wzWorkerRelation is a worker sub-agent relation of child under parent.
func wzWorkerRelation(child *core.SessionRecord, parentID string) core.SubagentMetadata {
	return core.SubagentMetadata{
		Kind:            core.SubagentKindWorker,
		ChildSessionID:  child.ID,
		ParentSessionID: parentID,
		TaskName:        "Inspect parser",
		ProfileID:       child.LastProfile,
		RequestKey:      "request-1",
		CreatedAt:       child.CreatedAt,
	}
}

// wzAddSubagent records child as a sub-agent of the relation's parent.
func wzAddSubagent(dashboard *DashboardState, child core.SessionRecord, relation core.SubagentMetadata) {
	state := *dashboard.state.Get()
	state.EnvironmentOwners.Insert(child.ID, relation.ParentSessionID)
	state.Sessions.Insert(child.ID, child)
	state.Subagents.Insert(child.ID, relation)
	dashboard.SetState(state)
}

// "New session with these settings" on a sub-agent that works in its
// parent's managed worktree must start a top-level session that asks for a
// worktree of its own in the parent's source directory (never the parent's
// worktree path), takes delegation and review from the owning session (the
// child's own are fixed by the launch), and replaces a profile that can no
// longer be used instead of refusing. A profile that is still configured
// names its provider instead, so the daemon picks the profile inside it.
func TestNewSessionLikeAChildInAManagedWorktreeIsTopLevelWithItsOwnWorktree(t *testing.T) {
	parent := legacyManagedSession(runningSession())
	parent.TargetTemplateID = "localhost"
	// Mjolnir delegation with no sub-agent model configured, and an oracle
	// with no oracle model: the copy cannot keep either.
	parent.Subagents = wzPtr(wzPolicyMjolnir)
	parent.Review = wzPtr(core.SessionReview(core.SessionReviewOff{}))
	parent.NoGithubCredentials = true
	worktreeRoot := *parent.ProjectDirectory
	child := runningSession()
	child.ID = "child-session"
	child.TargetTemplateID = "localhost"
	child.ProjectDirectory = parent.ProjectDirectory
	child.ManagedWorktree = nil
	child.Subagents = wzPtr(wzPolicyNone)
	child.Review = nil
	child.NoGithubCredentials = true
	// Size overrides are a container's; a bare runtime has none to carry.
	child.LastProfile = "retired-profile"
	relation := wzWorkerRelation(&child, parent.ID)
	dashboard := dashboardWithSession(parent)
	dashboard.config.Mut().Targets["localhost"] = core.TargetTemplateLocalBare{}
	wzAddSubagent(dashboard, child, relation)

	create, ok := dashboard.beginNewSessionLike(child.ID).(DashboardActionCreateSession)
	if !ok {
		t.Fatal("the copy creates a session without a dialog")
	}
	if create.ProjectDirectory == nil || *create.ProjectDirectory != "/srv/project" {
		t.Fatalf("project directory %v, want /srv/project", create.ProjectDirectory)
	}
	if *create.ProjectDirectory == worktreeRoot {
		t.Fatal("the copy must not reuse the parent's worktree")
	}
	if create.CreateManagedWorktree == nil || !*create.CreateManagedWorktree {
		t.Fatal("the copy asks for a worktree of its own")
	}
	if create.Subagents == nil || !wzEqual(*create.Subagents, wzPolicyMjolnir) {
		t.Fatalf("subagents %v, want Mjolnir", create.Subagents)
	}
	if create.Review == nil || !wzEqual(*create.Review, core.SessionReview(core.SessionReviewOff{})) {
		t.Fatalf("review %v, want Off", create.Review)
	}
	if create.ProfileID != "" || create.Provider != nil || create.ProviderOfProfile != child.LastProfile {
		t.Fatalf("copy placement: %+v", create)
	}
	if !create.Carried.NoGithubCredentials {
		t.Fatal("the copy keeps no-GitHub-credentials")
	}

	// The parent's own profile is still configured, so the copy asks for its
	// provider and lets the daemon choose the profile inside it.
	copyOfParent := func() {
		t.Helper()
		create, ok := dashboard.beginNewSessionLike(parent.ID).(DashboardActionCreateSession)
		if !ok {
			t.Fatal("the copy creates a session without a dialog")
		}
		if create.ProfileID != "" {
			t.Fatalf("profile %q", create.ProfileID)
		}
		if create.Provider != nil || create.ProviderOfProfile != parent.LastProfile {
			t.Fatalf("copy placement: %+v", create)
		}
		note := ""
		if create.Carried.Note != nil {
			note = *create.Carried.Note
		}
		if strings.Contains(note, parent.LastProfile) {
			t.Fatalf("note %q", note)
		}
	}
	copyOfParent()
	// An exhausted or logged-out source profile no longer forces a replacement
	// either: its provider still has profiles the daemon can choose from.
	answerAvailability(dashboard, func(dashboard *DashboardState) wiretypes.RuntimeAvailability {
		answer := availabilityAnswer(dashboard, nil, nil)
		answer.Profiles[parent.LastProfile] = wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictMissing, Reason: "gone"}
		return answer
	})
	copyOfParent()
}

// "New session with these settings" carries the owner's requested
// allocation, including when the selected session borrows its owner's
// container.
func TestNewSessionLikeCarriesTheContainerOwnersSize(t *testing.T) {
	source := runningSession()
	source.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 6 << 30}
	dashboard := dashboardWithSession(source)

	create, ok := dashboard.beginNewSessionLike(source.ID).(DashboardActionCreateSession)
	if !ok {
		t.Fatal("the copy creates a session without a dialog")
	}
	if !wzEqual(create.ResourceAllocation, source.ResourceAllocation) {
		t.Fatalf("allocation %s, want %s", wzDebugAllocation(create.ResourceAllocation), wzDebugAllocation(source.ResourceAllocation))
	}

	// Hard-won: 6ddd61a06: a sub-agent's copy read the child's own size,
	// which is not updated when its parent's container is resized.
	child := runningSession()
	child.ID = "resized-child"
	child.ProjectDirectory = source.ProjectDirectory
	wzAddSubagent(dashboard, child, wzWorkerRelation(&child, source.ID))
	create, ok = dashboard.beginNewSessionLike(child.ID).(DashboardActionCreateSession)
	if !ok {
		t.Fatal("the copy of a sub-agent creates a session without a dialog")
	}
	if !wzEqual(create.ResourceAllocation, source.ResourceAllocation) {
		t.Fatalf("allocation %s, want the owner's %s", wzDebugAllocation(create.ResourceAllocation), wzDebugAllocation(source.ResourceAllocation))
	}
}

// A copied launch skips the new-session key, so it must wait for the host's
// Git identity check the way a fast-start launch does, then run as copied.
// Hard-won: aa2206c29: the copied launch bypassed the Git identity gate.
func TestNewSessionLikeWaitsForTheGitIdentityCheck(t *testing.T) {
	source := legacyManagedSession(runningSession())
	source.TargetTemplateID = "localhost"
	dashboard := dashboardWithSession(source)
	dashboard.config.Mut().Targets["localhost"] = core.TargetTemplateLocalBare{}
	dashboard.RequireGitIdentityCheck()

	wzAction(t, dashboard.beginNewSessionLike(source.ID), DashboardActionCheckGitIdentity{})
	dashboard.ApplyGitIdentityCheck(client.GitIdentity{
		Name:         wzPtr("Ada"),
		Email:        wzPtr("ada@example.test"),
		PerDirectory: false,
	}, nil)
	if _, ok := dashboard.TakeGitIdentityFollowup().(DashboardActionCreateSession); !ok {
		t.Fatal("the copied launch runs once the identity is known")
	}
}

func TestBorrowedSubagentMoveKeepsTargetAndSkipsTargetEdits(t *testing.T) {
	for _, orchestrator := range []bool{false, true} {
		session := runningSession()
		session.TargetTemplateID = "podman"
		session.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: false}
		session.AdditionalMounts = []core.AdditionalMount{{
			Source:      "/shared",
			Destination: "/shared",
			Access:      core.MountAccessRo,
		}}
		session.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8 << 30}
		mounts := slices.Clone(session.AdditionalMounts)
		resources := session.ResourceAllocation
		// Container Settings saved for the next container differ from the
		// container the session has. Review shows the applied ones.
		runtime := core.TargetRuntimeSettingsFromTemplate(standardLocalTargetsConfig().Targets["podman"])
		runtime.ContainerSettings = &core.ContainerSettings{AdditionalMounts: slices.Clone(mounts), ResourceAllocation: resources}
		session.TargetRuntime = &runtime
		session.AdditionalMounts = append(slices.Clone(mounts), core.AdditionalMount{Source: "/pending", Destination: "/pending", Access: core.MountAccessRw})
		session.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 8, MemoryBytes: 16 << 30}
		dashboard := dashboardWithSession(session)
		dashboard.config.Set(standardLocalTargetsConfig())
		configuration := dashboard.config.Mut()
		configuration.Subagents.Primary = append(configuration.Subagents.Primary, core.SubagentChoice{Model: "claude-sonnet"})
		configuration.Subagents.Straightforward = slices.Clone(configuration.Subagents.Primary)
		relation := wzWorkerRelation(&session, "parent")
		relation.Orchestrator = orchestrator
		state := *dashboard.state.Get()
		state.Subagents.Insert(session.ID, relation)
		dashboard.SetState(state)
		configuration = dashboard.config.Mut()
		configuration.DisabledTargets = map[string]struct{}{}
		for id := range configuration.Targets {
			configuration.DisabledTargets[id] = struct{}{}
		}
		if offered := dashboard.offeredTargets(); len(offered) != 0 {
			t.Fatalf("offered targets %v", offered)
		}
		state = *dashboard.state.Get()
		parent := session
		parent.ID = "parent"
		state.Sessions.Insert(parent.ID, parent)
		state.EnvironmentOwners.Insert(parent.ID, parent.ID)
		state.EnvironmentOwners.Insert(session.ID, parent.ID)
		dashboard.SetState(state)
		dashboard.FocusSessions()
		wzAction(t, dashboard.beginMove(), DashboardActionNone{})
		if target := resumeWizard(dashboard).target; target != "podman" {
			t.Fatalf("orchestrator %v: target %q", orchestrator, target)
		}
		move, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionMoveSession)
		if !ok {
			t.Fatal("subagent Move prepares directly from Profile")
		}
		if *move.TargetTemplateID != "podman" {
			t.Fatalf("target %q", *move.TargetTemplateID)
		}
		if move.ExpectedProvider != nil {
			t.Fatal("named accounts must not carry an automatic provider expectation")
		}
		// The daemon keeps the environment of a Move that names none, and
		// accepting a Move saves what it names over the saved settings.
		if move.AdditionalMounts != nil || move.ResourceAllocation != nil || move.ClearResourceAllocation {
			t.Fatalf("a sub-agent Move names settings: mounts %v, allocation %s, clear %v",
				move.AdditionalMounts, wzDebugAllocation(move.ResourceAllocation), move.ClearResourceAllocation)
		}
		dashboard.takeSubagentDiscovery()
		wizard := resumeWizard(dashboard)
		if wizard.subagents.orchestratorsConfigured {
			t.Fatal("a sub-agent cannot add another orchestrator level")
		}
		if wizard.step != WizardStepReview {
			t.Fatalf("step %v", wizard.step)
		}
		view := museReviewText(dashboard)
		wzContains(t, view, "/shared → /shared")
		wzNotContains(t, view, "/pending")
		if wizard.form.IsEnabled(WizardControlReviewAttachments) || wizard.form.IsEnabled(WizardControlAdd) {
			t.Fatal("Review offers to change a sub-agent's directories")
		}
		if !wizard.targetStepSkipped {
			t.Fatal("the target step is skipped")
		}
		if got := wizard.subagentChoiceApplies(dashboard); got != orchestrator {
			t.Fatalf("subagent choice applies = %v, want %v", got, orchestrator)
		}
		if !orchestrator {
			if move.Subagents != nil {
				t.Fatalf("subagents %#v", *move.Subagents)
			}
		}
		pressBack(t, dashboard)
		if step := resumeWizard(dashboard).step; step != WizardStepProfile {
			t.Fatalf("step after back %v", step)
		}
	}
}

// A standalone orchestrator owns its environment, so Move offers it the
// target step and carries the chosen target, as for a top-level session.
func TestStandaloneOrchestratorMoveChoosesItsTarget(t *testing.T) {
	session := runningSession()
	dashboard := dashboardWithSession(session)
	configuration := standardLocalTargetsConfig()
	configuration.Targets["builder"] = bareSshTarget()
	dashboard.config.Set(configuration)
	relation := wzWorkerRelation(&session, "parent")
	relation.Orchestrator = true
	state := *dashboard.state.Get()
	state.Subagents.Insert(session.ID, relation)
	state.EnvironmentOwners.Insert(session.ID, session.ID)
	dashboard.SetState(state)
	dashboard.FocusSessions()
	wzAction(t, dashboard.beginMove(), DashboardActionNone{})
	wzAction(t, readyKey(dashboard, key(tea.KeyEnter)), DashboardActionNone{},
		"profile selection advances to the move target")
	wizard := resumeWizard(dashboard)
	if wizard.step != WizardStepTarget || wizard.targetStepSkipped {
		t.Fatalf("step %v, skipped %v", wizard.step, wizard.targetStepSkipped)
	}
	destination := "docker"
	if session.TargetTemplateID == destination {
		destination = "podman"
	}
	dashboard.selectWizardTarget(wizard, destination)
	move, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionMoveSession)
	if !ok {
		t.Fatalf("the target step prepares the Move; mode %T, notice %v", dashboard.mode, dashboard.notices)
	}
	if *move.TargetTemplateID != destination {
		t.Fatalf("target %q, want %q", *move.TargetTemplateID, destination)
	}

	// A bare destination drops the container size, as a top-level Move does.
	pressBack(t, dashboard)
	wizard = resumeWizard(dashboard)
	if wizard.step != WizardStepTarget {
		t.Fatalf("step after back %v", wizard.step)
	}
	dashboard.selectWizardTarget(wizard, "builder")
	move, ok = readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionMoveSession)
	if !ok || *move.TargetTemplateID != "builder" || !move.ClearResourceAllocation {
		t.Fatalf("bare destination: ok %v, target %q, clear %v", ok, *move.TargetTemplateID, move.ClearResourceAllocation)
	}
}

func TestNewSessionLikeIgnoresProviderDiscovery(t *testing.T) {
	for _, state := range []string{"empty", "in flight", "stale", "failed", "disabled"} {
		t.Run(state, func(t *testing.T) {
			source := runningSession()
			dashboard := dashboardWithSession(source)
			profile := dashboard.config.Get().Profiles[source.LastProfile]
			switch state {
			case "empty":
				dashboard.quotaProviders = ProviderDiscovery{}
			case "in flight":
				dashboard.quotaProviders = ProviderDiscovery{tasks: map[string]*ProviderTask{source.LastProfile: {profile: profile}}}
			case "stale":
				dashboard.quotaProviders = ProviderDiscovery{resolved: Providers{source.LastProfile: {Profile: profile, Provider: core.QuotaProviderOther{Value: "previous provider"}}}}
			case "failed":
				dashboard.quotaProviders = ProviderDiscovery{spawnFailures: []string{source.LastProfile}}
			case "disabled":
				profile.Enabled = false
				dashboard.config.Mut().Profiles[source.LastProfile] = profile
			}
			action, err := dashboard.newSessionLikeRequest(&source)
			if err != nil {
				t.Fatal(err)
			}
			create := action.(DashboardActionCreateSession)
			if create.ProfileID != "" || create.Provider != nil || create.ProviderOfProfile != source.LastProfile {
				t.Fatalf("placement: %+v", create)
			}
		})
	}
}

func chooseMoveProvider(t *testing.T, d *DashboardState) {
	t.Helper()
	wzAction(t, readyKey(d, key(tea.KeyEnter)), DashboardActionNone{})
	w := resumeWizard(d)
	if w.step != WizardStepTarget || w.picker.focusedProvider == nil || w.destinationProfile() != "" || w.SelectionPending() {
		t.Fatalf("expected provider awaiting target, step %v picker %+v", w.step, w.picker)
	}
}

func drawMoveProvider(t *testing.T, d *DashboardState) DashboardActionSelectProviderProfile {
	t.Helper()
	target := resumeWizard(d).TargetID(d)
	action := readyKey(d, key(tea.KeyEnter))
	draw, ok := action.(DashboardActionSelectProviderProfile)
	if !ok || draw.Request.TargetTemplateID == nil || *draw.Request.TargetTemplateID != target || draw.Request.ProfileID != nil {
		t.Fatalf("expected automatic draw for %q, got %#v", target, action)
	}
	return draw
}

func TestMoveProviderSelectionStaysPinnedAndRejectsStaleReplies(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.config.Mut().Targets["localhost"] = core.TargetTemplateLocalBare{}
	dashboard.FocusSessions()
	wzAction(t, dashboard.beginMove(), DashboardActionNone{})
	wizard := resumeWizard(dashboard)
	picker := &wizard.picker
	if got := wizard.destinationProfile(); got != "codex-1" {
		t.Fatalf("default profile %q", got)
	}
	items := newWizardProfileItems(dashboard, picker.effectiveExpandedProviders(dashboard), wizard.sessionID)
	row := slices.IndexFunc(items, func(item ProfilePickerItem) bool {
		p, ok := item.(ProfilePickerItemProvider)
		return ok && p.Provider == (core.QuotaProviderOpenAI{})
	})
	if row < 0 {
		t.Fatal("OpenAI provider missing")
	}
	wizard.SelectProfileRow(dashboard, row, false)
	chooseMoveProvider(t, dashboard)
	first := drawMoveProvider(t, dashboard)
	if !wizard.SelectionPending() {
		t.Fatal("selection must remain pending")
	}
	pressBack(t, dashboard)
	wizard.SelectProfileRow(dashboard, row, false)
	chooseMoveProvider(t, dashboard)
	second := drawMoveProvider(t, dashboard)
	dashboard.ApplyProviderProfileSelection(first.Generation, "codex-1", nil)
	if wizard.step != WizardStepTarget || wizard.picker.profileSelectionRequest == nil {
		t.Fatal("stale reply advanced or cleared current selection")
	}
	action := dashboard.ApplyProviderProfileSelection(second.Generation, "codex-2", nil)
	if wizard.step != WizardStepReview || wizard.destinationProfile() != "codex-2" {
		t.Fatalf("step %v profile %s", wizard.step, wizard.destinationProfile())
	}
	move, ok := action.(DashboardActionMoveSession)
	if !ok || *move.ProfileID != "codex-2" {
		t.Fatalf("preparation must use resolved profile: %#v", action)
	}
}

func TestMoveProviderSelectionFailureCanRetry(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.FocusSessions()
	wzAction(t, dashboard.beginMove(), DashboardActionNone{})
	wizard := resumeWizard(dashboard)
	picker := &wizard.picker
	items := newWizardProfileItems(dashboard, picker.effectiveExpandedProviders(dashboard), wizard.sessionID)
	row := slices.IndexFunc(items, func(item ProfilePickerItem) bool {
		p, ok := item.(ProfilePickerItemProvider)
		return ok && p.Provider == (core.QuotaProviderOpenAI{})
	})
	if row < 0 {
		t.Fatal("OpenAI provider missing")
	}
	wizard.SelectProfileRow(dashboard, row, false)
	chooseMoveProvider(t, dashboard)
	selection := drawMoveProvider(t, dashboard)
	dashboard.ApplyProviderProfileSelection(selection.Generation, "", errors.New("unavailable"))
	if wizard.step != WizardStepTarget || wizard.SelectionPending() {
		t.Fatal("failure should leave picker ready to retry")
	}
	notice, _ := dashboard.notices.Current()
	wzContains(t, notice, "unavailable")
	drawMoveProvider(t, dashboard)
}

func addMoveReviewDirectory(t *testing.T, d *DashboardState) {
	t.Helper()
	w := resumeWizard(d)
	w.form.Focus(WizardControlAdd)
	readyKey(d, key(tea.KeyEnter))
	setWizardMountHistory(d, "/opt/cache")
	w.form.Focus(WizardControlMountHistory)
	if !isValidateMountSource(readyKey(d, key(tea.KeyEnter))) {
		t.Fatal("expected mount validation")
	}
	d.ApplyMountSourceValidation("/opt/cache", nil, nil)
}

func TestMoveReviewProviderDisappearsDuringDraw(t *testing.T) {
	for _, name := range []string{"reload", "covered"} {
		t.Run(name, func(t *testing.T) {
			session := runningSession()
			session.HarnessKind = core.HarnessKindClaude
			session.LastProfile = "claude-1"
			d := dashboardWithSession(session)
			d.FocusSessions()
			wzAction(t, d.beginMove(), DashboardActionNone{})
			w := resumeWizard(d)
			w.picker.profile = ProfileChoice{}
			w.picker.focusedProvider = core.QuotaProviderOpenAI{}
			chooseMoveProvider(t, d)
			draw := drawMoveProvider(t, d)
			if _, ok := d.ApplyProviderProfileSelection(draw.Generation, "codex-2", nil).(DashboardActionMoveSession); !ok {
				t.Fatal("expected preparation")
			}
			addMoveReviewDirectory(t, d)
			action, _ := d.TakePrerequisiteCheck()
			redraw, ok := action.(DashboardActionSelectProviderProfile)
			if !ok || !redraw.Request.HasAdditionalMounts {
				t.Fatalf("redraw %#v", action)
			}
			checkDraft := func() {
				t.Helper()
				if w.step != WizardStepProfile || w.SelectionPending() || w.destinationProfile() != "codex-2" || w.ProfileAdvanceEnabled(d) || len(w.mounts.mounts) != 1 {
					t.Fatalf("lost unavailable choice or draft: step %v picker %+v", w.step, w.picker)
				}
			}
			if name == "covered" {
				d.ShowLaunchFailure("failed", nil)
				// A reviewer can only move to its own harness. The state update
				// removes OpenAI without changing the draw's config revision.
				// This one owns its environment, so the Move still names the
				// directories it drew for.
				state := *d.state.Get()
				relation := wzWorkerRelation(&session, "parent")
				relation.Kind = core.SubagentKindReviewer
				relation.Orchestrator = true
				state.Subagents.Insert(session.ID, relation)
				state.EnvironmentOwners.Insert(session.ID, session.ID)
				d.SetState(state)
				if w.picker.providerOffered(d, redraw.Request.Provider) {
					t.Fatal("OpenAI still offered to reviewer")
				}
			} else {
				cfg := *d.config.Get()
				cfg.Profiles = maps.Clone(cfg.Profiles)
				delete(cfg.Profiles, "codex-1")
				delete(cfg.Profiles, "codex-2")
				d.SetConfig(cfg)
			}
			checkDraft()
			wzAction(t, d.ApplyProviderProfileSelection(redraw.Generation, "codex-1", nil), DashboardActionNone{})
			if name == "covered" {
				if _, ok := d.mode.(ModeConfirm); !ok {
					t.Fatal("late draw dismissed launch failure")
				}
				checkDraft()
				d.HandleKey(key(tea.KeyEsc))
			}
			if resumeWizard(d) != w {
				t.Fatal("replaced move wizard")
			}
			checkDraft()
			for _, profile := range []string{"codex-1", "codex-2"} {
				if a, again := d.TakePrerequisiteCheck(); again {
					t.Fatalf("unexpected action %#v", a)
				}
				wzAction(t, d.ApplyProviderProfileSelection(redraw.Generation, profile, nil), DashboardActionNone{})
				checkDraft()
			}
		})
	}
}

// A Move to a provider draws the provider's account for the target the
// session will run on, so the target's own refusals (a harness that cannot
// launch there, a login that system cannot read) decide the draw. The draw
// waits for the target step when the target is still to be chosen, is made
// again for a different target, and a sub-agent's fixed target is used at
// once.
func TestMoveDrawsProviderProfileForItsDestinationTarget(t *testing.T) {
	session := runningSession()
	session.AdditionalMounts = []core.AdditionalMount{{Source: "/extra", Destination: "/extra", Access: core.MountAccessRo}}
	d := dashboardWithSession(session)
	d.config.Mut().Targets["builder"] = bareSshTarget()
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	readyKey(d, key(tea.KeyUp))
	w := resumeWizard(d)
	if w.picker.focusedProvider != (core.QuotaProviderOpenAI{}) {
		t.Fatalf("focused provider %#v", w.picker.focusedProvider)
	}
	if action := readyKey(d, key(tea.KeyEnter)); !wizardActionIsNone(action) {
		t.Fatalf("the profile step drew an account before the target was chosen: %#v", action)
	}
	if w.step != WizardStepTarget {
		t.Fatalf("step %v", w.step)
	}
	d.selectWizardTarget(w, "podman")
	draw, ok := readyKey(d, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile)
	if !ok || !draw.Request.HasAdditionalMounts || draw.Request.TargetTemplateID == nil || *draw.Request.TargetTemplateID != "podman" ||
		draw.Request.MoveSessionID == nil || *draw.Request.MoveSessionID != session.ID ||
		draw.Request.Provider != (core.QuotaProviderOpenAI{}) || draw.Request.ProfileID != nil {
		t.Fatalf("draw %#v", draw)
	}
	// Next again, or the poll offering the only target left, while the draw
	// is in flight asks nothing more.
	wzAction(t, d.advanceResumeWizard(w), DashboardActionNone{})
	disabled := d.config.Mut()
	disabled.DisabledTargets = map[string]struct{}{"podman": {}}
	if action, _ := d.TakePrerequisiteCheck(); action != nil {
		if _, drew := action.(DashboardActionSelectProviderProfile); drew {
			t.Fatalf("the poll drew again: %#v", action)
		}
	}
	disabled.DisabledTargets = nil
	// A reply drawn for a target the person has since left is not used.
	d.selectWizardTarget(w, "builder")
	wzAction(t, d.ApplyProviderProfileSelection(draw.Generation, "codex-2", nil), DashboardActionNone{})
	if w.step != WizardStepTarget || w.destinationProfile() != "" || w.SelectionPending() {
		t.Fatalf("stale draw applied: step %v choice %+v pending %v", w.step, w.picker.profile, w.SelectionPending())
	}
	d.selectWizardTarget(w, "podman")
	draw = readyKey(d, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile)
	move, ok := d.ApplyProviderProfileSelection(draw.Generation, "codex-2", nil).(DashboardActionMoveSession)
	if !ok || *move.ProfileID != "codex-2" || *move.TargetTemplateID != "podman" || move.ExpectedProvider != (core.QuotaProviderOpenAI{}) {
		t.Fatalf("preparation %#v", move)
	}
	// The draw names the size and directories the Move is prepared with, and
	// a change to either on Review draws again.
	if draw.Request.AdditionalMounts == nil || !slices.Equal(*draw.Request.AdditionalMounts, *move.AdditionalMounts) ||
		!reflect.DeepEqual(draw.Request.ResourceAllocation, move.ResourceAllocation) || draw.Request.ClearResourceAllocation != move.ClearResourceAllocation {
		t.Fatalf("draw %#v is not for the Move %#v", draw.Request, move.MoveSelection)
	}
	size := core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8 << 30}
	w.resourceAllocation = size
	action, _ := d.TakePrerequisiteCheck()
	resized, ok := action.(DashboardActionSelectProviderProfile)
	if !ok || resized.Request.ResourceAllocation != size || w.step != WizardStepReview {
		t.Fatalf("a new size did not redraw: step %v action %#v", w.step, action)
	}
	move, ok = d.ApplyProviderProfileSelection(resized.Generation, "codex-2", nil).(DashboardActionMoveSession)
	if !ok || move.ResourceAllocation != size {
		t.Fatalf("resized preparation %#v", move)
	}
	w.resourceAllocation = nil
	action, _ = d.TakePrerequisiteCheck()
	resized, ok = action.(DashboardActionSelectProviderProfile)
	if !ok || resized.Request.ResourceAllocation != nil {
		t.Fatalf("clearing the size did not redraw: %#v", action)
	}
	if _, ok := d.ApplyProviderProfileSelection(resized.Generation, "codex-2", nil).(DashboardActionMoveSession); !ok {
		t.Fatal("the redraw for the unchanged size did not prepare")
	}
	// Removing the last directory redraws in place on Review.
	w.form.Focus(WizardControlReviewAttachments)
	readyKey(d, key(tea.KeyDelete))
	if w.step != WizardStepReview || len(w.mounts.mounts) != 0 || w.picker.profile.ID != "codex-2" {
		t.Fatalf("after removal: step %v, mounts %v, profile %q", w.step, w.mounts.mounts, w.picker.profile.ID)
	}
	action, _ = d.TakePrerequisiteCheck()
	draw, ok = action.(DashboardActionSelectProviderProfile)
	if w.step != WizardStepReview || !ok || draw.Request.HasAdditionalMounts {
		t.Fatalf("redraw without the removed directory %#v", draw)
	}
	move, ok = d.ApplyProviderProfileSelection(draw.Generation, "codex-2", nil).(DashboardActionMoveSession)
	if !ok || move.AdditionalMounts == nil || len(*move.AdditionalMounts) != 0 {
		t.Fatalf("redrawn preparation %#v", move)
	}
	// Adding it back also stays on Review. Delete while that draw is
	// pending. The original account still answers the reverted draft.
	addMoveReviewDirectory(t, d)
	action, _ = d.TakePrerequisiteCheck()
	pending, ok := action.(DashboardActionSelectProviderProfile)
	if !ok || !pending.Request.HasAdditionalMounts || w.step != WizardStepReview {
		t.Fatalf("after add: step %v action %#v", w.step, action)
	}
	w.form.Focus(WizardControlReviewAttachments)
	readyKey(d, key(tea.KeyDelete))
	action, _ = d.TakePrerequisiteCheck()
	move, ok = action.(DashboardActionMoveSession)
	if !ok || *move.ProfileID != "codex-2" || w.step != WizardStepReview || w.SelectionPending() {
		t.Fatalf("after delete: step %v action %#v", w.step, action)
	}
	wzAction(t, d.ApplyProviderProfileSelection(pending.Generation, "codex-1", nil), DashboardActionNone{})
	if w.destinationProfile() != "codex-2" {
		t.Fatal("superseded draw replaced the kept account")
	}
	// Back on the same target keeps the account; another target draws again.
	pressBack(t, d)
	if w.step != WizardStepTarget {
		t.Fatalf("step after back %v", w.step)
	}
	if _, ok := readyKey(d, key(tea.KeyEnter)).(DashboardActionMoveSession); !ok {
		t.Fatal("the same target must keep the drawn account")
	}
	pressBack(t, d)
	d.selectWizardTarget(w, "builder")
	redraw, ok := readyKey(d, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile)
	if !ok || redraw.Request.HasAdditionalMounts || *redraw.Request.TargetTemplateID != "builder" || redraw.Request.ProfileID != nil {
		t.Fatalf("redraw %#v", redraw)
	}
	// Going back to the profile step drops a draw still in flight.
	pressBack(t, d)
	if w.step != WizardStepProfile || w.SelectionPending() {
		t.Fatalf("step %v pending %v", w.step, w.SelectionPending())
	}
	wzAction(t, d.ApplyProviderProfileSelection(redraw.Generation, "codex-1", nil), DashboardActionNone{})
	if w.step != WizardStepProfile {
		t.Fatalf("a dropped draw advanced the wizard to %v", w.step)
	}

	// A sub-agent moves on its parent's target, so its draw names it at once.
	child := runningSession()
	child.ID = "child"
	d = dashboardWithSession(child)
	relation := wzWorkerRelation(&child, "parent")
	relation.Kind = core.SubagentKindReviewer
	state := *d.state.Get()
	state.Subagents.Insert(child.ID, relation)
	d.SetState(state)
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	readyKey(d, key(tea.KeyUp))
	fixed, ok := readyKey(d, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile)
	if !ok || fixed.Request.TargetTemplateID == nil || *fixed.Request.TargetTemplateID != child.TargetTemplateID {
		t.Fatalf("fixed-target draw %#v", fixed)
	}
	// The provider's other account goes while the draw is in flight, leaving
	// one. The profile step then waits for Next instead of drawing again on
	// every event, which would repeat a failed draw without end.
	config := *d.config.Get()
	config.Profiles = maps.Clone(config.Profiles)
	codex := config.Profiles["codex-1"]
	codex.Enabled = false
	config.Profiles["codex-1"] = codex
	d.SetConfig(config)
	d.ApplyProviderProfileSelection(fixed.Generation, "", errors.New("unavailable"))
	if w := resumeWizard(d); w.step != WizardStepProfile || w.ProfileCount(d) != 1 || w.SelectionPending() {
		t.Fatalf("fixture: step %v, %d profiles, pending %v", w.step, w.ProfileCount(d), w.SelectionPending())
	}
	for range 2 {
		if action, _ := d.TakePrerequisiteCheck(); action != nil {
			if _, drew := action.(DashboardActionSelectProviderProfile); drew {
				t.Fatalf("the poll drew again: %#v", action)
			}
		}
	}
	if _, ok := readyKey(d, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile); !ok {
		t.Fatal("Next must draw again")
	}

	// The only target the session can use is drawn for at once, also while
	// the wizard still holds another offered row, and its reply prepares
	// the Move there without drawing again.
	d = dashboardWithSession(session)
	d.config.Mut().Targets = map[string]core.TargetTemplate{"a-local": core.TargetTemplateLocalBare{}, "b-ssh": bareSshTarget()}
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	readyKey(d, key(tea.KeyUp))
	if lone, ok := d.loneTarget(resumeWizard(d)); !ok || lone != "b-ssh" || resumeWizard(d).target == lone {
		t.Fatalf("fixture: lone %q (%v), row %q", lone, ok, resumeWizard(d).target)
	}
	lone, ok := readyKey(d, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile)
	if !ok || *lone.Request.TargetTemplateID != "b-ssh" {
		t.Fatalf("lone-target draw %#v", lone)
	}
	// The draw holds for the machine its target named. Repointing b-ssh at
	// another machine while the draft still shows a-local drops the draw in
	// flight and its reply.
	repoint := func(host string) {
		t.Helper()
		config := *d.config.Get()
		config.Targets = maps.Clone(config.Targets)
		target := bareSshTarget().(core.TargetTemplateSshBare)
		target.SSH.Host = host
		config.Targets["b-ssh"] = target
		d.SetConfig(config)
	}
	w = resumeWizard(d)
	repoint("other.example.com")
	if w.SelectionPending() {
		t.Fatal("a draw for a repointed target is still pending")
	}
	wzAction(t, d.ApplyProviderProfileSelection(lone.Generation, "codex-2", nil), DashboardActionNone{})
	if w.step != WizardStepProfile || w.destinationProfile() != "" {
		t.Fatalf("a draw for the old machine applied: step %v choice %+v", w.step, w.picker.profile)
	}
	lone, ok = readyKey(d, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile)
	if !ok || *lone.Request.TargetTemplateID != "b-ssh" {
		t.Fatalf("lone-target redraw %#v", lone)
	}
	move, ok = d.ApplyProviderProfileSelection(lone.Generation, "codex-2", nil).(DashboardActionMoveSession)
	if !ok || *move.TargetTemplateID != "b-ssh" || *move.ProfileID != "codex-2" {
		t.Fatalf("lone-target preparation %#v", move)
	}
	// A drawn account does not survive its target naming another machine,
	// whether the draft shows that target then or another row.
	repoint("third.example.com")
	if w.step != WizardStepTarget {
		t.Fatalf("step after redefinition %v", w.step)
	}
	redraw, ok = readyKey(d, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile)
	if !ok || *redraw.Request.TargetTemplateID != "b-ssh" {
		t.Fatalf("redraw after redefinition %#v", redraw)
	}
	if _, ok := d.ApplyProviderProfileSelection(redraw.Generation, "codex-2", nil).(DashboardActionMoveSession); !ok {
		t.Fatal("the redraw did not prepare the Move")
	}
	pressBack(t, d)
	d.selectWizardTarget(w, "a-local")
	repoint("fourth.example.com")
	d.selectWizardTarget(w, "b-ssh")
	redraw, ok = readyKey(d, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile)
	if !ok || *redraw.Request.TargetTemplateID != "b-ssh" {
		t.Fatalf("redraw after a redefinition seen from another row %#v", redraw)
	}

	// Any other change to the configuration counts too, such as the cloud
	// login a container target hands the agent: the daemon's draw may have
	// read it. A draw in flight is dropped and its reply refused; a drawn
	// account stays with its review but is drawn again from the target step.
	d = dashboardWithSession(session)
	setEnvironment := func(value string) {
		t.Helper()
		config := *d.config.Get()
		config.Targets = maps.Clone(config.Targets)
		podman := config.Targets["podman"].(core.TargetTemplateLocalPodman)
		podman.ContainerTemplate.Environment = core.EnvironmentFromMap(map[string]string{"ANTHROPIC_BASE_URL": value})
		config.Targets["podman"] = podman
		d.SetConfig(config)
	}
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	readyKey(d, key(tea.KeyUp))
	chooseMoveProvider(t, d)
	w = resumeWizard(d)
	draw = drawMoveProvider(t, d)
	setEnvironment("https://one.example.com")
	if w.SelectionPending() {
		t.Fatal("a draw asked under the old environment is still pending")
	}
	wzAction(t, d.ApplyProviderProfileSelection(draw.Generation, "codex-2", nil), DashboardActionNone{})
	if w.destinationProfile() != "" {
		t.Fatalf("a draw for the old environment applied: %+v", w.picker.profile)
	}
	draw = drawMoveProvider(t, d)
	if _, ok := d.ApplyProviderProfileSelection(draw.Generation, "codex-2", nil).(DashboardActionMoveSession); !ok {
		t.Fatal("the redraw did not prepare the Move")
	}
	setEnvironment("https://two.example.com")
	if w.step != WizardStepReview || w.destinationProfile() != "codex-2" {
		t.Fatalf("an environment edit interrupted the review: step %v choice %+v", w.step, w.picker.profile)
	}
	pressBack(t, d)
	draw = drawMoveProvider(t, d)
	wzAction(t, d.ApplyProviderProfileSelection(draw.Generation, "", core.RefusalUnusable("redraw refused").WithCode(core.WorkspaceLaunchRefusedCode)), DashboardActionNone{})
	if w.step != WizardStepReview || w.destinationProfile() != "" || w.preparing || w.preparation != nil {
		t.Fatalf("failed redraw retained old account: step %v choice %+v", w.step, w.picker.profile)
	}
	if action, ok := d.TakePrerequisiteCheck(); ok {
		t.Fatalf("automatic retry %#v", action)
	}
	view := museReviewText(d)
	wzContains(t, view, "redraw refused")
	wzContains(t, view, "Retry")
	w.form.Focus(WizardControlSubmit)
	retry := drawMoveProvider(t, d)
	move, ok = d.ApplyProviderProfileSelection(retry.Generation, "codex-1", nil).(DashboardActionMoveSession)
	if !ok || move.PreparationRequestID == nil || *move.ProfileID != "codex-1" {
		t.Fatalf("retry preparation %#v", move)
	}

	// A second target the session can use comes online while a draw for the
	// only one is in flight. The profile step no longer knows the target, so
	// the draw is dropped at once instead of holding Next until its reply,
	// and the reply is refused.
	d = dashboardWithSession(session)
	second := bareSshTarget().(core.TargetTemplateSshBare)
	second.SSH.Host = "second.example.com"
	d.config.Mut().Targets = map[string]core.TargetTemplate{"a-local": core.TargetTemplateLocalBare{}, "b-ssh": bareSshTarget(), "c-ssh": second}
	answerAvailability(d, func(d *DashboardState) wiretypes.RuntimeAvailability {
		answer := availabilityAnswer(d, nil, nil)
		answer.Targets["c-ssh"] = wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictMissing, Reason: "unreachable"}
		return answer
	})
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	readyKey(d, key(tea.KeyUp))
	lone, ok = readyKey(d, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile)
	if !ok || *lone.Request.TargetTemplateID != "b-ssh" {
		t.Fatalf("lone-target draw %#v", lone)
	}
	w = resumeWizard(d)
	revision := d.config.Revision()
	answerTargetChecks(d, nil)
	capturedDrawn(d, 120, 30)
	if d.config.Revision() != revision || !d.targetOffered("c-ssh") {
		t.Fatalf("fixture: revision moved %v, c-ssh offered %v", d.config.Revision() != revision, d.targetOffered("c-ssh"))
	}
	if w.SelectionPending() || !w.ProfileAdvanceEnabled(d) {
		t.Fatal("an obsolete draw still holds the profile step")
	}
	wzAction(t, d.ApplyProviderProfileSelection(lone.Generation, "codex-2", nil), DashboardActionNone{})
	if w.step != WizardStepProfile || w.destinationProfile() != "" {
		t.Fatalf("an obsolete draw applied: step %v choice %+v", w.step, w.picker.profile)
	}
	chooseMoveProvider(t, d)
}

func TestMoveProviderPickerNavigationAndLossyAccount(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.FocusSessions()
	wzAction(t, dashboard.beginMove(), DashboardActionNone{})
	terminal := newWizardsTerminal(120, 30)
	terminal.draw(dashboard)
	rendered := strings.Join(terminal.lines(), "\n")
	wzContains(t, rendered, "PROVIDER")
	wzNotContains(t, rendered, "Auto (Primary)")
	readyKey(dashboard, key(tea.KeyUp))
	readyKey(dashboard, key(tea.KeyUp))
	readyKey(dashboard, key(tea.KeyRight))
	terminal.draw(dashboard)
	rendered = strings.Join(terminal.lines(), "\n")
	wzContains(t, rendered, "(lossy: text-only transcript)")
	readyKey(dashboard, key(tea.KeyRight))
	wizard := resumeWizard(dashboard)
	if got := wizard.destinationProfile(); got != "claude-1" {
		t.Fatalf("explicit profile = %q", got)
	}
	terminal.draw(dashboard)
	wzContains(t, strings.Join(terminal.lines(), "\n"), "Lossy: text only")
	if _, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile); ok {
		t.Fatal("explicit account must stay pinned")
	}
}

func TestMoveDiscoveryKeepsExplicitAccountUntilProvidersAreKnown(t *testing.T) {
	source := stoppedSession()
	source.LastProfile = "claude-1"
	dashboard := dashboardWithSession(source)
	dashboard.quotaProviders.tasks = make(map[string]*ProviderTask)
	for _, id := range []string{"codex-1", "codex-2"} {
		delete(dashboard.quotaProviders.resolved, id)
		dashboard.quotaProviders.tasks[id] = &ProviderTask{profile: dashboard.config.Get().Profiles[id], handle: &providerTaskHandle{done: make(chan struct{})}}
	}
	dashboard.FocusSessions()
	wzAction(t, dashboard.beginMove(), DashboardActionNone{})
	wizard := resumeWizard(dashboard)
	terminal := newWizardsTerminal(120, 30)
	draw := func() {
		terminal.buffer = uv.NewBuffer(120, 30)
		renderCombinedWithThemeAndSymbols(chat.NewFrame(terminal.buffer), dashboard, map[string]*chat.ActiveChat{}, ConversationAccess{opening: map[PaneId]string{}, canShow: func(PaneId, string) bool { return true }}, false, chat.Resolve(dashboard.config.Get().Theme, false, nil).Theme, core.SymbolSetUnicode)
	}
	picker := &wizard.picker
	assertAccount := func(id string) {
		t.Helper()
		draw()
		items := newWizardProfileItems(dashboard, picker.effectiveExpandedProviders(dashboard), wizard.sessionID)
		account, ok := items[wizard.ProfileListSelected(dashboard)].(ProfilePickerItemProfile)
		if !ok || account.ID != id {
			t.Fatalf("selected row %#v, want %s", items[wizard.ProfileListSelected(dashboard)], id)
		}
	}
	assertAccount("claude-1")
	items := newWizardProfileItems(dashboard, picker.effectiveExpandedProviders(dashboard), wizard.sessionID)
	if _, ok := items[0].(ProfilePickerItemProfile); !ok {
		t.Fatal("unresolved accounts must precede provider groups")
	}
	readyKey(dashboard, key(tea.KeyUp))
	readyKey(dashboard, key(tea.KeyUp))
	assertAccount("codex-2")
	readyKey(dashboard, key(tea.KeyLeft))
	readyKey(dashboard, key(tea.KeyRight))
	if picker.focusedProvider != nil {
		t.Fatal("shortcuts must not select a temporary provider")
	}
	resolve := func(id string, provider core.QuotaProvider) {
		profile := dashboard.config.Get().Profiles[id]
		dashboard.quotaProviders.resolved[id] = ResolvedProvider{Profile: profile, Provider: provider, Generation: dashboard.quotaProviders.generation}
		delete(dashboard.quotaProviders.tasks, id)
	}
	resolve("codex-1", core.QuotaProviderOpenAI{})
	assertAccount("codex-2")
	resolve("codex-2", core.QuotaProviderOther{Value: "proxy"})
	assertAccount("codex-2")
	if !wizard.form.IsEnabled(WizardControlNext) {
		t.Fatal("explicit account should be available")
	}
	readyKey(dashboard, key(tea.KeyLeft))
	if picker.focusedProvider != (core.QuotaProviderOther{Value: "proxy"}) {
		t.Fatal("Left must focus the selected account's provider")
	}
	if _, open := picker.effectiveExpandedProviders(dashboard)[picker.focusedProvider]; open {
		t.Fatal("Left must collapse the selected provider")
	}
	chooseMoveProvider(t, dashboard)
	selection := drawMoveProvider(t, dashboard)
	if selection.Request.Provider != (core.QuotaProviderOther{Value: "proxy"}) {
		t.Fatalf("resolved provider selection %#v", selection)
	}
	draw()
	if wizard.form.IsEnabled(WizardControlNext) {
		t.Fatal("rendered Next must be disabled while selection is pending")
	}
	if action := readyKey(dashboard, key(tea.KeyEnter)); !wizardActionIsNone(action) {
		t.Fatalf("pending selection advanced: %#v", action)
	}
	dashboard.ApplyProviderProfileSelection(selection.Generation, "codex-2", nil)
	if wizard.destinationProfile() != "codex-2" {
		t.Fatal("resolved account not selected")
	}
}

func TestMoveSingleProviderOffersAutomaticSelectionFromCurrentAccount(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	delete(dashboard.config.Mut().Profiles, "claude-1")
	dashboard.FocusSessions()
	wzAction(t, dashboard.beginMove(), DashboardActionNone{})
	wizard := resumeWizard(dashboard)
	picker := &wizard.picker
	items := newWizardProfileItems(dashboard, picker.effectiveExpandedProviders(dashboard), wizard.sessionID)
	selected := wizard.ProfileListSelected(dashboard)
	account, ok := items[selected].(ProfilePickerItemProfile)
	if !ok || account.ID != "codex-1" {
		t.Fatalf("initial row %#v, want current account", items[selected])
	}
	terminal := newWizardsTerminal(120, 30)
	terminal.draw(dashboard)
	readyKey(dashboard, key(tea.KeyUp))
	readyKey(dashboard, key(tea.KeyDown))
	if picker.focusedProvider != nil || wizard.destinationProfile() != "codex-1" {
		t.Fatal("moving to the provider header must leave its accounts visible")
	}
	readyKey(dashboard, key(tea.KeyUp))
	chooseMoveProvider(t, dashboard)
	selection := drawMoveProvider(t, dashboard)

	if selection.Request.Provider != (core.QuotaProviderOpenAI{}) || selection.Request.ProfileID != nil ||
		selection.Request.MoveSessionID == nil || *selection.Request.MoveSessionID != wizard.sessionID {
		t.Fatalf("selection %#v", selection.Request)
	}
	otherRequest := selection.Request
	otherID := "another-session"
	otherRequest.MoveSessionID = &otherID
	if providerSelectionRequestsEqual(&selection.Request, &otherRequest) {
		t.Fatal("different Move sessions must not share a selection request")
	}
	otherRequest.MoveSessionID = nil
	if providerSelectionRequestsEqual(&selection.Request, &otherRequest) {
		t.Fatal("Move and Create selection requests must differ")
	}
	dashboard.ApplyProviderProfileSelection(selection.Generation, "codex-2", nil)
	if got := wizard.destinationProfile(); got != "codex-2" {
		t.Fatalf("resolved profile %q", got)
	}
}

func TestMoveKeepsAccountAcrossDirectConfigInsertion(t *testing.T) {
	for _, beforeProfile := range []bool{true, false} {
		t.Run(fmt.Sprintf("beforeProfile=%t", beforeProfile), func(t *testing.T) {
			d := dashboardWithSession(runningSession())
			d.FocusSessions()
			wzAction(t, d.beginMove(), DashboardActionNone{})
			if !beforeProfile {
				wzAction(t, readyKey(d, key(tea.KeyEnter)), DashboardActionNone{})
			}
			config := *d.config.Get()
			config.Profiles = maps.Clone(config.Profiles)
			config.Profiles["aaa"] = core.NewHarnessProfile(core.HarnessKindCodex, "/profiles/aaa")
			d.SetConfig(config)
			if got := resumeWizard(d).destinationProfile(); got != "codex-1" {
				t.Fatalf("selected %q", got)
			}
			if beforeProfile {
				wzAction(t, readyKey(d, key(tea.KeyEnter)), DashboardActionNone{})
			}
			action := readyKey(d, key(tea.KeyEnter))
			move, ok := action.(DashboardActionMoveSession)
			if !ok || *move.ProfileID != "codex-1" {
				t.Fatalf("preparation %#v", action)
			}
		})
	}
}

func TestMoveUnavailableProviderRetainsChoiceAndRejectsLateSelection(t *testing.T) {
	for _, scenario := range []struct{ keepMember, allUnavailable bool }{{false, false}, {true, false}, {false, true}} {
		keepMember, allUnavailable := scenario.keepMember, scenario.allUnavailable
		t.Run(fmt.Sprintf("keepMember=%t/allUnavailable=%t", keepMember, allUnavailable), func(t *testing.T) {
			d := dashboardWithSession(runningSession())
			d.FocusSessions()
			wzAction(t, d.beginMove(), DashboardActionNone{})
			w := resumeWizard(d)
			// The current account is in an expanded OpenAI group; Up selects it.
			readyKey(d, key(tea.KeyUp))
			chooseMoveProvider(t, d)
			pending := drawMoveProvider(t, d)

			if w.destinationProfile() != "" {
				t.Fatal("provider choice retained an unrelated account")
			}
			config := *d.config.Get()
			config.Profiles = maps.Clone(config.Profiles)
			for _, id := range []string{"codex-1", "codex-2"} {
				if allUnavailable {
					continue
				}
				if keepMember && id == "codex-2" {
					continue
				}
				p := config.Profiles[id]
				p.Enabled = false
				config.Profiles[id] = p
			}
			if allUnavailable {
				availability := availabilityAnswer(d, nil, nil)
				for id := range config.Profiles {
					availability.Profiles[id] = wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictMissing, Reason: "not installed"}
				}
				d.SetRuntimeConfig(config, core.NewSharedSnapshot(availability))
			} else {
				d.SetConfig(config)
			}
			if _, ok := d.mode.(ModeResume); !ok {
				t.Fatal("Move must remain open without available accounts")
			}
			if w.picker.focusedProvider != (core.QuotaProviderOpenAI{}) {
				t.Fatal("provider choice was discarded")
			}
			if keepMember {
				// The draw was asked under the old configuration, so its reply
				// is refused and Next draws again under the new one.
				if w.SelectionPending() {
					t.Fatal("a draw asked under the old configuration is still pending")
				}
				d.ApplyProviderProfileSelection(pending.Generation, "codex-2", nil)
				if w.destinationProfile() != "" {
					t.Fatal("a reply drawn under the old configuration chose the account")
				}
				again := drawMoveProvider(t, d)
				d.ApplyProviderProfileSelection(again.Generation, "codex-2", nil)
				if w.destinationProfile() != "codex-2" {
					t.Fatal("a valid provider should resolve after the old account disappears")
				}
				return
			}
			d.ApplyProviderProfileSelection(pending.Generation, "codex-2", nil)
			if w.step != WizardStepProfile || w.destinationProfile() != "" || w.ProfileAdvanceEnabled(d) {
				t.Fatal("unavailable provider must remain selected and disabled")
			}
			terminal := newWizardsTerminal(120, 30)
			terminal.draw(d)
			rendered := strings.Join(terminal.lines(), "\n")
			wzContains(t, rendered, "(unavailable)")
			wzContains(t, rendered, "Choose an available profile or provider.")
			wzNotContains(t, rendered, "Same agent: the conversation continues natively.")
			items := w.picker.items(d, w.picker.effectiveExpandedProviders(d))
			if p, ok := items[w.ProfileListSelected(d)].(ProfilePickerItemProvider); !ok || p.Provider != (core.QuotaProviderOpenAI{}) {
				t.Fatal("unavailable provider is not visibly selected")
			}
			if allUnavailable {
				availability := availabilityAnswer(d, nil, nil)
				for _, id := range []string{"codex-1", "codex-2"} {
					availability.Profiles[id] = wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictMissing, Reason: "not installed"}
				}
				d.SetRuntimeConfig(config, core.NewSharedSnapshot(availability))
				if w.picker.focusedProvider != (core.QuotaProviderOpenAI{}) || w.ProfileAdvanceEnabled(d) {
					t.Fatal("a newly available account must not silently replace the unavailable provider")
				}
			}
			// One remaining provider: Up, Right, Right explicitly picks its account.
			readyKey(d, key(tea.KeyUp))
			readyKey(d, key(tea.KeyRight))
			readyKey(d, key(tea.KeyRight))
			if w.destinationProfile() != "claude-1" {
				t.Fatalf("replacement %q", w.destinationProfile())
			}
			if !w.ProfileAdvanceEnabled(d) {
				t.Fatal("replacement should be actionable")
			}
		})
	}
}

func TestMoveReopensSkippedProfileAfterAccountDisappears(t *testing.T) {
	d := dashboardWithSession(runningSession())
	config := *d.config.Get()
	config.Profiles = maps.Clone(config.Profiles)
	for _, id := range []string{"claude-1", "codex-2"} {
		p := config.Profiles[id]
		p.Enabled = false
		config.Profiles[id] = p
	}
	d.SetConfig(config)
	d.FocusSessions()
	d.beginMove()
	w := resumeWizard(d)
	if !w.profileStepSkipped || w.step != WizardStepTarget {
		t.Fatal("single account must skip its profile page")
	}
	config.Profiles = maps.Clone(config.Profiles)
	p := config.Profiles["codex-1"]
	p.Enabled = false
	config.Profiles["codex-1"] = p
	p = config.Profiles["codex-2"]
	p.Enabled = true
	config.Profiles["codex-2"] = p
	d.SetConfig(config)
	if w.step != WizardStepProfile || w.profileStepSkipped {
		t.Fatal("a lost choice must reopen the profile page")
	}
	if action := d.startMovePreparation(w); !wizardActionIsNone(action) {
		t.Fatalf("stale destination prepared: %#v", action)
	}
	readyKey(d, key(tea.KeyEscape))
	if _, ok := d.mode.(ModeDashboard); !ok {
		t.Fatal("unavailable choice must remain cancellable")
	}
}

func TestMoveRetainsUnavailableAccountWhenAllProfilesDisappear(t *testing.T) {
	d := dashboardWithSession(runningSession())
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	wzAction(t, readyKey(d, key(tea.KeyEnter)), DashboardActionNone{})
	w := resumeWizard(d)
	if w.step != WizardStepTarget {
		t.Fatal("expected target page")
	}
	config := *d.config.Get()
	config.Profiles = maps.Clone(config.Profiles)
	for id, profile := range config.Profiles {
		profile.Enabled = false
		config.Profiles[id] = profile
	}
	d.SetConfig(config)
	if _, ok := d.mode.(ModeResume); !ok {
		t.Fatal("Move must remain open")
	}
	if w.step != WizardStepProfile || w.destinationProfile() != "codex-1" || w.ProfileAdvanceEnabled(d) {
		t.Fatal("lost account must remain selected and unavailable")
	}
	terminal := newWizardsTerminal(120, 30)
	terminal.draw(d)
	rendered := strings.Join(terminal.lines(), "\n")
	wzContains(t, rendered, "codex-1")
	wzContains(t, rendered, "(unavailable)")
	wzContains(t, rendered, "Choose an available profile or provider.")
	readyKey(d, key(tea.KeyEscape))
	if _, ok := d.mode.(ModeDashboard); !ok {
		t.Fatal("Move must remain cancellable")
	}
}

func TestWizardStillClosesWhenRequiredChoicesDisappear(t *testing.T) {
	for _, test := range []struct {
		name          string
		moving        bool
		removeTargets bool
	}{
		{name: "resume without profiles"},
		{name: "move without targets", moving: true, removeTargets: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			d := dashboardWithSession(stoppedSession())
			if test.moving {
				d.FocusSessions()
				d.beginMove()
			} else {
				openResumeWizard(d)
			}
			config := *d.config.Get()
			if test.removeTargets {
				config.Targets = map[string]core.TargetTemplate{}
			} else {
				config.Profiles = maps.Clone(config.Profiles)
				for id, profile := range config.Profiles {
					profile.Enabled = false
					config.Profiles[id] = profile
				}
			}
			d.SetConfig(config)
			if _, ok := d.mode.(ModeDashboard); !ok {
				t.Fatal("wizard must close when its required choices disappear")
			}
			if notice, ok := d.notices.Current(); !ok || notice == "" {
				t.Fatal("closing the wizard must explain why")
			}
		})
	}
}

func TestMoveReviewShowsPreparedCrossHarnessWarningForAutoProvider(t *testing.T) {
	for _, crossHarness := range []bool{false, true} {
		t.Run(fmt.Sprintf("crossHarness=%t", crossHarness), func(t *testing.T) {
			d := dashboardWithSession(runningSession())
			for _, id := range []string{"codex-1", "codex-2"} {
				profile := d.config.Get().Profiles[id]
				d.quotaProviders.resolved[id] = ResolvedProvider{Profile: profile, Provider: core.QuotaProviderAnthropic{}, Generation: d.quotaProviders.generation}
			}
			d.FocusSessions()
			wzAction(t, d.beginMove(), DashboardActionNone{})
			readyKey(d, key(tea.KeyHome))
			chooseMoveProvider(t, d)
			selection := drawMoveProvider(t, d)
			if selection.Request.Provider != (core.QuotaProviderAnthropic{}) {
				t.Fatalf("provider selection %#v", selection)
			}
			action := d.ApplyProviderProfileSelection(selection.Generation, "claude-1", nil)
			move, ok := action.(DashboardActionMoveSession)
			if !ok || move.PreparationRequestID == nil || *move.ProfileID != "claude-1" {
				t.Fatalf("preparation request %#v", action)
			}
			preparation := movePreparation()
			preparation.Selection.ProfileID = wzPtr("claude-1")
			preparation.CrossHarness = crossHarness
			if !d.ApplyMovePreparation(*move.PreparationRequestID, preparation) {
				t.Fatal("preparation was not accepted")
			}
			terminal := newWizardsTerminal(120, 30)
			terminal.draw(d)
			rendered := strings.Join(terminal.lines(), "\n")
			if crossHarness {
				wzContains(t, rendered, "Lossy: text only; tool calls + reasoning dropped.")
			} else {
				wzNotContains(t, rendered, "Lossy: text only; tool calls + reasoning dropped.")
			}
		})
	}
}

func TestMoveAutoAccountProviderChangeInvalidatesPreparedMove(t *testing.T) {
	d := dashboardWithSession(runningSession())
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	readyKey(d, key(tea.KeyUp))
	chooseMoveProvider(t, d)
	selection := drawMoveProvider(t, d)

	action := d.ApplyProviderProfileSelection(selection.Generation, "codex-2", nil)
	w := resumeWizard(d)
	if w.picker.profile.ExpectedProvider != (core.QuotaProviderOpenAI{}) {
		t.Fatal("resolved account lost the provider choice")
	}
	move, ok := action.(DashboardActionMoveSession)
	if !ok || move.PreparationRequestID == nil {
		t.Fatalf("preparation %#v", action)
	}
	preparation := movePreparation()
	preparation.Selection.ProfileID = wzPtr("codex-2")
	if !d.ApplyMovePreparation(*move.PreparationRequestID, preparation) {
		t.Fatal("preparation did not apply")
	}
	// Finish a background provider discovery while the review is open.
	profile := d.config.Get().Profiles["codex-2"]
	handle := &providerTaskHandle{done: make(chan struct{}), provider: core.QuotaProviderOther{Value: "proxy"}}
	close(handle.done)
	if d.quotaProviders.tasks == nil {
		d.quotaProviders.tasks = make(map[string]*ProviderTask)
	}
	d.quotaProviders.tasks["codex-2"] = &ProviderTask{profile: profile, generation: d.quotaProviders.generation, handle: handle}
	terminal := newWizardsTerminal(120, 30)
	renderCombinedWithThemeAndSymbols(chat.NewFrame(terminal.buffer), d, map[string]*chat.ActiveChat{}, ConversationAccess{opening: map[PaneId]string{}, canShow: func(PaneId, string) bool { return true }}, false, chat.Resolve(d.config.Get().Theme, false, nil).Theme, core.SymbolSetUnicode)
	if w.step != WizardStepProfile || w.preparation != nil || !w.picker.profile.Invalid || w.ProfileAdvanceEnabled(d) {
		t.Fatal("changed provider must invalidate the preparation and require a new selection")
	}
	rendered := strings.Join(terminal.lines(), "\n")
	wzContains(t, rendered, "(unavailable)")
	wzContains(t, rendered, "Choose an available profile or provider.")
	if action := d.preflightResumeSessionAction(w); !wizardActionIsNone(action) {
		t.Fatalf("stale Move confirmed: %#v", action)
	}
	if d.ApplyMovePreparation(*move.PreparationRequestID, preparation) {
		t.Fatal("stale preparation reply must be ignored")
	}
	// Even if the old identity returns, an observed reassignment requires an
	// explicit new choice.
	d.quotaProviders.resolved["codex-2"] = ResolvedProvider{Profile: profile, Provider: core.QuotaProviderOpenAI{}, Generation: d.quotaProviders.generation}
	if w.ProfileAdvanceEnabled(d) {
		t.Fatal("restoring the old provider must not silently restore a discarded choice")
	}
	// The same account remains available as a deliberate named choice under
	// its new provider, separate from the retained unavailable Auto choice.
	proxy := core.QuotaProviderOther{Value: "proxy"}
	d.quotaProviders.resolved["codex-2"] = ResolvedProvider{Profile: profile, Provider: proxy, Generation: d.quotaProviders.generation}
	if w.picker.expandedProviders == nil {
		w.picker.expandedProviders = make(map[core.QuotaProvider]struct{})
	}
	w.picker.expandedProviders[proxy] = struct{}{}
	items := w.picker.items(d, w.picker.effectiveExpandedProviders(d))
	row := slices.IndexFunc(items, func(item ProfilePickerItem) bool {
		p, ok := item.(ProfilePickerItemProfile)
		return ok && p.ID == "codex-2" && !p.Unavailable
	})
	if row < 0 {
		t.Fatal("named account under its new provider is missing")
	}
	w.SelectProfileRow(d, row, false)
	if !w.ProfileAdvanceEnabled(d) || w.destinationProfile() != "codex-2" || w.picker.profile.ExpectedProvider != nil {
		t.Fatal("explicit replacement must clear the old provider expectation")
	}
	wzAction(t, d.advanceResumeWizard(w), DashboardActionNone{})
	replacement := d.advanceResumeWizard(w)
	if move, ok := replacement.(DashboardActionMoveSession); !ok || *move.ProfileID != "codex-2" {
		t.Fatalf("replacement preparation %#v", replacement)
	}
}

func TestMoveAutoAccountWaitsForProviderRediscovery(t *testing.T) {
	d := dashboardWithSession(runningSession())
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	readyKey(d, key(tea.KeyUp))
	chooseMoveProvider(t, d)
	selection := drawMoveProvider(t, d)
	d.ApplyProviderProfileSelection(selection.Generation, "codex-2", nil)
	w := resumeWizard(d)
	d.quotaProviders.requestRefresh()
	if w.picker.moveAccountEligible(d) {
		t.Fatal("a requested refresh must block the old provider reading")
	}
	if action := d.startMovePreparation(w); !wizardActionIsNone(action) {
		t.Fatalf("refreshing provider prepared: %#v", action)
	}
	if w.picker.profile.Invalid {
		t.Fatal("a pending refresh is not evidence of a provider change")
	}
	d.quotaProviders.refreshRequested = false
	config := *d.config.Get()
	config.Profiles = maps.Clone(config.Profiles)
	profile := config.Profiles["codex-2"]
	profile.Home = "/profiles/new-codex-two"
	config.Profiles["codex-2"] = profile
	d.SetConfig(config)
	if w.step != WizardStepProfile {
		t.Fatal("a config refresh with unknown provider must return to Profile")
	}
	if w.picker.moveAccountEligible(d) {
		t.Fatal("an unresolved provider must not validate an automatic choice")
	}
	if action := d.startMovePreparation(w); !wizardActionIsNone(action) {
		t.Fatalf("unresolved provider prepared: %#v", action)
	}
	if w.picker.profile.Invalid {
		t.Fatal("pending discovery is not evidence of a provider change")
	}
	d.quotaProviders.resolved["codex-2"] = ResolvedProvider{Profile: profile, Provider: core.QuotaProviderOpenAI{}, Generation: d.quotaProviders.generation}
	if !w.picker.moveAccountEligible(d) {
		t.Fatal("the unchanged provider should validate after discovery")
	}
}

func TestMoveAutoProviderRefreshInvalidatesReviewUntilDiscovered(t *testing.T) {
	d := dashboardWithSession(runningSession())
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	readyKey(d, key(tea.KeyUp))
	chooseMoveProvider(t, d)
	selection := drawMoveProvider(t, d)
	action := d.ApplyProviderProfileSelection(selection.Generation, "codex-2", nil)

	move, ok := action.(DashboardActionMoveSession)
	if !ok || move.PreparationRequestID == nil {
		t.Fatalf("preparation %#v", action)
	}
	preparation := movePreparation()
	preparation.Selection.ProfileID = wzPtr("codex-2")
	if !d.ApplyMovePreparation(*move.PreparationRequestID, preparation) {
		t.Fatal("preparation did not apply")
	}
	w := resumeWizard(d)
	d.quotaProviders.requestRefresh()
	terminal := newWizardsTerminal(120, 30)
	renderCombinedWithThemeAndSymbols(chat.NewFrame(terminal.buffer), d, map[string]*chat.ActiveChat{}, ConversationAccess{opening: map[PaneId]string{}, canShow: func(PaneId, string) bool { return true }}, false, chat.Resolve(d.config.Get().Theme, false, nil).Theme, core.SymbolSetUnicode)
	if w.step != WizardStepProfile || w.preparation != nil || w.picker.profile.Invalid || w.ProfileAdvanceEnabled(d) {
		t.Fatal("refresh must discard review and wait for discovery without declaring a provider change")
	}
}

func TestMoveAutoAccountDisappearanceDuringRefreshRequiresNewChoice(t *testing.T) {
	d := dashboardWithSession(runningSession())
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	readyKey(d, key(tea.KeyUp))
	chooseMoveProvider(t, d)
	selection := drawMoveProvider(t, d)
	d.ApplyProviderProfileSelection(selection.Generation, "codex-2", nil)
	w := resumeWizard(d)
	d.quotaProviders.requestRefresh()
	config := *d.config.Get()
	config.Profiles = maps.Clone(config.Profiles)
	profile := config.Profiles["codex-2"]
	profile.Enabled = false
	config.Profiles["codex-2"] = profile
	d.SetConfig(config)
	if !w.picker.profile.Invalid {
		t.Fatal("account disappearance must invalidate the choice even during refresh")
	}
	config.Profiles = maps.Clone(config.Profiles)
	profile.Enabled = true
	config.Profiles["codex-2"] = profile
	d.SetConfig(config)
	d.quotaProviders.refreshRequested = false
	if w.picker.moveAccountEligible(d) {
		t.Fatal("returning account must require a fresh choice")
	}
}

func TestMoveAutoProviderChangeRejectsPreparationBeforeDraw(t *testing.T) {
	d := dashboardWithSession(runningSession())
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	readyKey(d, key(tea.KeyUp))
	chooseMoveProvider(t, d)
	selection := drawMoveProvider(t, d)
	move := d.ApplyProviderProfileSelection(selection.Generation, "codex-2", nil).(DashboardActionMoveSession)
	profile := d.config.Get().Profiles["codex-2"]
	d.quotaProviders.resolved["codex-2"] = ResolvedProvider{Profile: profile, Provider: core.QuotaProviderOther{Value: "proxy"}, Generation: d.quotaProviders.generation}
	preparation := movePreparation()
	preparation.Selection.ProfileID = wzPtr("codex-2")
	if d.ApplyMovePreparation(*move.PreparationRequestID, preparation) {
		t.Fatal("a preparation for a changed provider must not apply")
	}
	w := resumeWizard(d)
	if w.step != WizardStepProfile || w.preparation != nil || w.preparing || !w.picker.profile.Invalid {
		t.Fatal("changed provider must invalidate the pending preparation")
	}
}

func TestReviewerMoveFiltersProvidersAccountsAndPrediction(t *testing.T) {
	session := runningSession()
	d := dashboardWithSession(session)
	d.config.Mut().Profiles["kimi-1"] = wzKimiProfile()
	relation := wzWorkerRelation(&session, "parent")
	relation.Kind = core.SubagentKindReviewer
	state := *d.state.Get()
	state.Subagents.Insert(session.ID, relation)
	d.SetState(state)
	// The ineligible Claude account and both eligible Codex accounts share
	// one provider. The ineligible Kimi account owns another provider alone.
	for _, id := range []string{"codex-1", "codex-2"} {
		profile := d.config.Get().Profiles[id]
		d.quotaProviders.resolved[id] = ResolvedProvider{Profile: profile, Provider: core.QuotaProviderAnthropic{}, Generation: d.quotaProviders.generation}
	}
	if global, ok := d.predictedProviderProfile(core.QuotaProviderAnthropic{}); !ok || global != "claude-1" {
		t.Fatalf("fixture global prediction %q (%t)", global, ok)
	}
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	w := resumeWizard(d)
	if got := w.destinationProfile(); got != "codex-1" {
		t.Fatalf("default %q", got)
	}
	terminal := newWizardsTerminal(120, 30)
	terminal.draw(d)
	rendered := strings.Join(terminal.lines(), "\n")
	wzNotContains(t, rendered, "claude-1")
	wzNotContains(t, rendered, "MOONSHOT")
	wzNotContains(t, rendered, "kimi-1")
	wzContains(t, rendered, "codex-1")
	wzContains(t, rendered, "codex-2")
	// The provider preview must rank its eligible accounts, not the global
	// prediction, even while the provider header is selected.
	readyKey(d, key(tea.KeyUp))
	terminal.draw(d)
	lines := terminal.lines()
	row := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "ANTHROPIC") })
	if row < 0 || !strings.Contains(lines[row], "codex-1") {
		t.Fatalf("eligible prediction missing:\n%s", strings.Join(lines, "\n"))
	}
	selection, ok := readyKey(d, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile)
	if !ok || selection.Request.MoveSessionID == nil || *selection.Request.MoveSessionID != session.ID {
		t.Fatalf("selection %#v", selection)
	}
	// A late or incorrect daemon response naming an ineligible account cannot
	// advance the wizard, even when that account shares the chosen provider.
	d.ApplyProviderProfileSelection(selection.Generation, "claude-1", nil)
	if w.step != WizardStepProfile || w.destinationProfile() != "" {
		t.Fatal("ineligible account must not advance Move")
	}
	retry, ok := d.advanceResumeWizard(w).(DashboardActionSelectProviderProfile)
	if !ok {
		t.Fatal("provider choice should remain retryable")
	}
	action := d.ApplyProviderProfileSelection(retry.Generation, "codex-2", nil)
	move, ok := action.(DashboardActionMoveSession)
	if !ok || *move.ProfileID != "codex-2" || *move.TargetTemplateID != session.TargetTemplateID {
		t.Fatalf("eligible reviewer preparation %#v", action)
	}
}

func TestMoveReviewerEligibilityChangeInvalidatesReview(t *testing.T) {
	session := runningSession()
	d := dashboardWithSession(session)
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	w := resumeWizard(d)
	items := w.picker.items(d, w.picker.effectiveExpandedProviders(d))
	claudeProvider := slices.IndexFunc(items, func(item ProfilePickerItem) bool {
		p, ok := item.(ProfilePickerItemProvider)
		return ok && p.Provider == (core.QuotaProviderAnthropic{})
	})
	if claudeProvider < 0 {
		t.Fatal("Claude provider missing")
	}
	w.SelectProfileRow(d, claudeProvider, true)
	items = w.picker.items(d, w.picker.effectiveExpandedProviders(d))
	claudeAccount := slices.IndexFunc(items, func(item ProfilePickerItem) bool {
		p, ok := item.(ProfilePickerItemProfile)
		return ok && p.ID == "claude-1" && !p.Unavailable
	})
	if claudeAccount < 0 {
		t.Fatal("Claude account missing")
	}
	w.SelectProfileRow(d, claudeAccount, false)
	wzAction(t, d.advanceResumeWizard(w), DashboardActionNone{})
	action := d.advanceResumeWizard(w)
	move, ok := action.(DashboardActionMoveSession)
	if !ok || move.PreparationRequestID == nil {
		t.Fatalf("preparation %#v", action)
	}
	preparation := movePreparation()
	preparation.Selection.ProfileID = wzPtr("claude-1")
	if !d.ApplyMovePreparation(*move.PreparationRequestID, preparation) {
		t.Fatal("preparation was not accepted")
	}
	state := *d.state.Get()
	relation := wzWorkerRelation(&session, "parent")
	relation.Kind = core.SubagentKindReviewer
	state.Subagents.Insert(session.ID, relation)
	d.SetState(state)
	if w.step != WizardStepProfile || w.preparation != nil || w.ProfileAdvanceEnabled(d) {
		t.Fatal("reviewer eligibility change must invalidate the old destination")
	}
	if action := d.preflightResumeSessionAction(w); !wizardActionIsNone(action) {
		t.Fatalf("ineligible destination confirmed: %#v", action)
	}
}

func TestMovePickerUsesActualCheckoutForMuseEligibility(t *testing.T) {
	session := runningSession()
	d := dashboardWithSession(session)
	config := d.config.Mut()
	config.Profiles["muse-1"] = core.NewHarnessProfile(core.HarnessKindMuse, "/profiles/muse")
	bundle := config.Bundles["hel"]
	bundle.Repositories = append(bundle.Repositories, core.ProjectRepository{ID: "second", Destination: "second"})
	config.Bundles["hel"] = bundle
	if slices.ContainsFunc(d.moveProfiles(session.ID), func(p CompatibleProfile) bool { return p.ID == "muse-1" }) {
		t.Fatal("multi-root workspace must exclude Muse ACP")
	}
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	w := resumeWizard(d)
	items := w.picker.items(d, w.picker.effectiveExpandedProviders(d))
	if slices.ContainsFunc(items, func(item ProfilePickerItem) bool {
		p, ok := item.(ProfilePickerItemProfile)
		return ok && p.ID == "muse-1"
	}) {
		t.Fatal("ineligible Muse account must not be offered")
	}
	// A session borrowing an attached checkout has one actual root even if
	// the session record still names a multi-root bundle.
	parent := runningSession()
	parent.ID = "parent"
	parent.ProjectDirectory = wzPtr("/attached/project")
	state := *d.state.Get()
	state.Sessions.Insert(parent.ID, parent)
	state.EnvironmentOwners.Insert(parent.ID, parent.ID)
	state.EnvironmentOwners.Insert(session.ID, parent.ID)
	d.SetState(state)
	if !slices.ContainsFunc(d.moveProfiles(session.ID), func(p CompatibleProfile) bool { return p.ID == "muse-1" }) {
		t.Fatal("borrowed attached checkout must allow Muse ACP")
	}
}

func TestMoveAddMachineRetainsSoleAutomaticChoice(t *testing.T) {
	d := dashboardWithSession(runningSession())
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	readyKey(d, key(tea.KeyUp))
	chooseMoveProvider(t, d)
	wzPressAddMachine(t, d)
	for range 3 {
		readyKey(d, key(tea.KeyEscape))
	}
	if _, ok := d.TakeWizardReturn(); !ok {
		t.Fatal("Move did not reopen")
	}
	if w := resumeWizard(d); w.step != WizardStepProfile || w.picker.focusedProvider != (core.QuotaProviderOpenAI{}) || w.destinationProfile() != "" {
		t.Fatalf("pending provider lost across Add machine: step %v provider %#v profile %+v", w.step, w.picker.focusedProvider, w.picker.profile)
	}
	chooseMoveProvider(t, d)
	selection := drawMoveProvider(t, d)
	d.ApplyProviderProfileSelection(selection.Generation, "codex-2", nil)
	pressBack(t, d)
	w := resumeWizard(d)
	if w.step != WizardStepTarget {
		t.Fatal("automatic choice must reach Target")
	}
	wzPressAddMachine(t, d)
	if d.wizardReturn == nil || d.wizardReturn.profileID != nil {
		t.Fatal("Move must carry one account choice without a duplicate profile ID")
	}
	config := *d.config.Get()
	config.Profiles = maps.Clone(config.Profiles)
	for _, id := range []string{"claude-1", "codex-1"} {
		p := config.Profiles[id]
		p.Enabled = false
		config.Profiles[id] = p
	}
	d.SetConfig(config)
	wzNoWizardReturn(t, d, "Settings owns the modal")
	for range 3 {
		readyKey(d, key(tea.KeyEscape))
	}
	if _, ok := d.TakeWizardReturn(); !ok {
		t.Fatal("Move did not reopen after Cancel")
	}
	w = resumeWizard(d)
	if w.step != WizardStepTarget || w.destinationProfile() != "codex-2" || w.picker.profile.Target != "podman" || w.picker.profile.ExpectedProvider != (core.QuotaProviderOpenAI{}) || w.picker.profile.Invalid {
		t.Fatalf("automatic choice was not retained: step %v choice %+v", w.step, w.picker.profile)
	}
	profile := config.Profiles["codex-2"]
	d.quotaProviders.resolved["codex-2"] = ResolvedProvider{Profile: profile, Provider: core.QuotaProviderOther{Value: "proxy"}, Generation: d.quotaProviders.generation}
	d.reconcileResumeDestination()
	if w.step != WizardStepProfile || !w.picker.profile.Invalid || w.ProfileAdvanceEnabled(d) {
		t.Fatal("provider change after reopening must require a fresh choice")
	}
}

func TestMoveAddMachineRetainsUnavailableChoiceWithoutFallback(t *testing.T) {
	for _, keepAlternative := range []bool{false, true} {
		t.Run(fmt.Sprintf("alternative=%t", keepAlternative), func(t *testing.T) {
			d := dashboardWithSession(runningSession())
			d.FocusSessions()
			wzAction(t, d.beginMove(), DashboardActionNone{})
			wzAction(t, readyKey(d, key(tea.KeyEnter)), DashboardActionNone{})
			wzPressAddMachine(t, d)
			config := *d.config.Get()
			config.Profiles = maps.Clone(config.Profiles)
			for id, p := range config.Profiles {
				p.Enabled = keepAlternative && id == "codex-2"
				config.Profiles[id] = p
			}
			d.SetConfig(config)
			if d.wizardReturn == nil || !d.wizardReturn.moveChoice.Invalid {
				t.Fatal("Settings must latch the removed account")
			}
			wzNoWizardReturn(t, d, "Settings owns the modal")
			for range 3 {
				readyKey(d, key(tea.KeyEscape))
			}
			if _, ok := d.TakeWizardReturn(); !ok {
				t.Fatal("Move did not reopen")
			}
			w := resumeWizard(d)
			if w.step != WizardStepProfile || w.destinationProfile() != "codex-1" || !w.picker.profile.Invalid || w.ProfileAdvanceEnabled(d) {
				t.Fatal("unavailable choice must remain on Profile without fallback")
			}
			terminal := newWizardsTerminal(120, 30)
			terminal.draw(d)
			wzContains(t, strings.Join(terminal.lines(), "\n"), "Choose an available profile or provider.")
		})
	}
}

func TestMoveNamedAccountLossIsStickyWhileActiveAndInSettings(t *testing.T) {
	for _, dormant := range []bool{false, true} {
		for _, source := range []string{"config", "availability", "state"} {
			t.Run(fmt.Sprintf("dormant=%t/%s", dormant, source), func(t *testing.T) {
				d := dashboardWithSession(runningSession())
				d.FocusSessions()
				wzAction(t, d.beginMove(), DashboardActionNone{})
				wzAction(t, readyKey(d, key(tea.KeyEnter)), DashboardActionNone{})
				w := resumeWizard(d)
				if dormant {
					wzPressAddMachine(t, d)
				}
				config := *d.config.Get()
				switch source {
				case "config":
					changed := config
					changed.Profiles = maps.Clone(config.Profiles)
					p := changed.Profiles["codex-1"]
					p.Enabled = false
					changed.Profiles["codex-1"] = p
					d.SetConfig(changed)
					d.SetConfig(config)
				case "availability":
					missing := availabilityAnswer(d, nil, nil)
					missing.Profiles["codex-1"] = wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictMissing, Reason: "not installed"}
					d.SetRuntimeConfig(config, core.NewSharedSnapshot(missing))
					available := availabilityAnswer(d, nil, nil)
					d.SetRuntimeConfig(config, core.NewSharedSnapshot(available))
				case "state":
					original := *d.state.Get()
					missing := original
					missing.EnvironmentOwners.Remove("session-1")
					d.SetState(missing)
					d.SetState(original)
				}
				if dormant {
					if d.wizardReturn == nil || !d.wizardReturn.moveChoice.Invalid {
						t.Fatal("Settings must retain observed account loss")
					}
					wzNoWizardReturn(t, d, "Settings owns the modal")
					for range 3 {
						readyKey(d, key(tea.KeyEscape))
					}
					if _, ok := d.TakeWizardReturn(); !ok {
						t.Fatal("Move did not reopen")
					}
					w = resumeWizard(d)
				}
				if !w.picker.accountOffered(d, "codex-1") {
					t.Fatal("fixture must restore the same available account")
				}
				if w.step != WizardStepProfile || w.destinationProfile() != "codex-1" || !w.picker.profile.Invalid || w.ProfileAdvanceEnabled(d) {
					t.Fatal("restored account must require a fresh choice")
				}
			})
		}
	}
}

func TestMoveFocusedProviderLossRequiresReselection(t *testing.T) {
	d := dashboardWithSession(runningSession())
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	readyKey(d, key(tea.KeyUp))
	chooseMoveProvider(t, d)
	pending := drawMoveProvider(t, d)
	w := resumeWizard(d)
	original := *d.config.Get()
	changed := original
	changed.Profiles = maps.Clone(original.Profiles)
	for _, id := range []string{"codex-1", "codex-2"} {
		p := changed.Profiles[id]
		p.Enabled = false
		changed.Profiles[id] = p
	}
	d.SetConfig(changed)
	notice, _ := d.notices.Current()
	wzContains(t, notice, "OpenAI is no longer available")
	if w.step != WizardStepProfile {
		t.Fatal("lost provider must return to Profile")
	}
	if !w.picker.profile.Invalid {
		t.Fatal("observed provider loss must be latched")
	}
	d.SetConfig(original)
	d.ApplyProviderProfileSelection(pending.Generation, "codex-2", nil)
	if w.picker.focusedProvider != (core.QuotaProviderOpenAI{}) || !w.picker.profile.Invalid || w.ProfileAdvanceEnabled(d) {
		t.Fatal("restored provider must require a new choice")
	}
	items := w.picker.items(d, w.picker.effectiveExpandedProviders(d))
	selected := items[w.ProfileListSelected(d)]
	if p, ok := selected.(ProfilePickerItemProvider); !ok || !p.Unavailable {
		t.Fatal("the unavailable provider must remain visibly selected")
	}
	capturedDrawn(d, 120, 30)
	readyKey(d, key(tea.KeyUp))
	if !w.ProfileAdvanceEnabled(d) {
		t.Fatal("an explicit fresh selection should recover the picker")
	}
}

func TestMoveFocusedProviderDiscoveryDoesNotLatchUnknown(t *testing.T) {
	d := dashboardWithSession(runningSession())
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	readyKey(d, key(tea.KeyUp))
	w := resumeWizard(d)
	config := *d.config.Get()
	config.Profiles = maps.Clone(config.Profiles)
	for _, id := range []string{"codex-1", "codex-2"} {
		p := config.Profiles[id]
		p.Home += "-changed"
		config.Profiles[id] = p
	}
	d.SetConfig(config)
	if w.picker.profile.Invalid || w.ProfileAdvanceEnabled(d) {
		t.Fatal("unresolved discovery must block without latching a provider loss")
	}
	for _, id := range []string{"codex-1", "codex-2"} {
		p := config.Profiles[id]
		d.quotaProviders.resolved[id] = ResolvedProvider{Profile: p, Provider: core.QuotaProviderOpenAI{}, Generation: d.quotaProviders.generation}
	}
	d.reconcileResumeDestination()
	if w.picker.profile.Invalid || !w.ProfileAdvanceEnabled(d) {
		t.Fatal("the same provider should be selectable after discovery")
	}
}

func TestMoveAddMachineObservesProviderDiscovery(t *testing.T) {
	d := dashboardWithSession(runningSession())
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	readyKey(d, key(tea.KeyUp))
	chooseMoveProvider(t, d)
	selection := drawMoveProvider(t, d)
	d.ApplyProviderProfileSelection(selection.Generation, "codex-2", nil)
	pressBack(t, d)
	wzPressAddMachine(t, d)
	profile := d.config.Get().Profiles["codex-2"]
	handle := &providerTaskHandle{done: make(chan struct{}), provider: core.QuotaProviderOther{Value: "proxy"}}
	close(handle.done)
	if d.quotaProviders.tasks == nil {
		d.quotaProviders.tasks = make(map[string]*ProviderTask)
	}
	d.quotaProviders.tasks["codex-2"] = &ProviderTask{profile: profile, generation: d.quotaProviders.generation, handle: handle}
	terminal := newWizardsTerminal(120, 30)
	renderCombinedWithThemeAndSymbols(chat.NewFrame(terminal.buffer), d, map[string]*chat.ActiveChat{}, ConversationAccess{opening: map[PaneId]string{}, canShow: func(PaneId, string) bool { return true }}, false, chat.Resolve(d.config.Get().Theme, false, nil).Theme, core.SymbolSetUnicode)
	if d.wizardReturn == nil || !d.wizardReturn.moveChoice.Invalid {
		t.Fatal("Settings must latch discovery's changed provider")
	}
	wzNoWizardReturn(t, d, "Settings owns the modal")
	for range 3 {
		readyKey(d, key(tea.KeyEscape))
	}
	if _, ok := d.TakeWizardReturn(); !ok {
		t.Fatal("Move did not reopen")
	}
	w := resumeWizard(d)
	if w.step != WizardStepProfile || !w.picker.profile.Invalid || w.ProfileAdvanceEnabled(d) {
		t.Fatal("changed provider must require a fresh choice after Settings")
	}
}

func TestMoveAddMachineDropsOldPreparation(t *testing.T) {
	session := runningSession()
	session.TargetTemplateID = "local"
	session.ProjectDirectory = wzPtr("/work/project")
	d := dashboardWithSession(session)
	config := *d.config.Get()
	config.Targets = map[string]core.TargetTemplate{"local": core.TargetTemplateLocalBare{}}
	d.SetConfig(config)
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	readyKey(d, key(tea.KeyUp))
	selection := readyKey(d, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile)
	action := d.ApplyProviderProfileSelection(selection.Generation, "codex-2", nil)
	move, ok := action.(DashboardActionMoveSession)
	if !ok && resumeWizard(d).step == WizardStepTarget {
		action = readyKey(d, key(tea.KeyEnter))
		move, ok = action.(DashboardActionMoveSession)
	}
	if !ok || move.PreparationRequestID == nil {
		t.Fatalf("preparation %#v at step %v", action, resumeWizard(d).step)
	}
	capturedDrawn(d, 120, 30)
	wzAction(t, d.activateWizardControl(resumeWizard(d), WizardControlAddMachine), DashboardActionNone{})
	if _, ok := d.mode.(ModeResume); ok {
		t.Fatal("Add machine did not open Settings")
	}
	preparation := movePreparation()
	preparation.Selection.ProfileID = wzPtr("codex-2")
	preparation.Selection.TargetTemplateID = wzPtr("local")
	if d.ApplyMovePreparation(*move.PreparationRequestID, preparation) {
		t.Fatal("old preparation must be ignored while Settings is open")
	}
	for range 3 {
		readyKey(d, key(tea.KeyEscape))
	}
	if _, ok := d.TakeWizardReturn(); !ok {
		t.Fatal("Move did not reopen")
	}
	if d.ApplyMovePreparation(*move.PreparationRequestID, preparation) {
		t.Fatal("old preparation must be ignored after reopening")
	}
}

func TestBorrowedMoveRefreshKeepsLockedTarget(t *testing.T) {
	for _, alternate := range []bool{false, true} {
		t.Run(fmt.Sprintf("alternate=%t", alternate), func(t *testing.T) {
			session := runningSession()
			session.TargetTemplateID = "localhost"
			d := dashboardWithSession(session)
			config := standardLocalTargetsConfig()
			config.DisabledTargets = map[string]struct{}{"localhost": {}, "podman": {}, "docker": {}}
			if alternate {
				delete(config.DisabledTargets, "docker")
			}
			d.SetConfig(config)
			state := *d.state.Get()
			parent := session
			parent.ID = "parent"
			state.Sessions.Insert(parent.ID, parent)
			state.EnvironmentOwners.Insert(parent.ID, parent.ID)
			state.EnvironmentOwners.Insert(session.ID, parent.ID)
			state.Subagents.Insert(session.ID, wzWorkerRelation(&session, parent.ID))
			d.SetState(state)
			d.FocusSessions()
			wzAction(t, d.beginMove(), DashboardActionNone{})
			readyKey(d, key(tea.KeyUp))
			selection, ok := readyKey(d, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile)
			if !ok {
				t.Fatal("provider selection did not start")
			}
			action := d.ApplyProviderProfileSelection(selection.Generation, "codex-2", nil)
			move, ok := action.(DashboardActionMoveSession)
			if !ok || move.PreparationRequestID == nil || *move.TargetTemplateID != "localhost" || move.ExpectedProvider != (core.QuotaProviderOpenAI{}) {
				t.Fatalf("preparation %#v", action)
			}
			preparation := movePreparation()
			preparation.Selection.ProfileID = wzPtr("codex-2")
			preparation.Selection.TargetTemplateID = wzPtr("localhost")
			if !d.ApplyMovePreparation(*move.PreparationRequestID, preparation) {
				t.Fatal("preparation was not applied")
			}
			w := resumeWizard(d)
			d.SetState(*d.state.Get())
			availability := availabilityAnswer(d, nil, nil)
			availability.Targets["localhost"] = wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictMissing, Reason: "not available"}
			d.SetRuntimeConfig(*d.config.Get(), core.NewSharedSnapshot(availability))
			profile := d.config.Get().Profiles["codex-1"]
			handle := &providerTaskHandle{done: make(chan struct{}), provider: core.QuotaProviderOpenAI{}}
			close(handle.done)
			if d.quotaProviders.tasks == nil {
				d.quotaProviders.tasks = make(map[string]*ProviderTask)
			}
			d.quotaProviders.tasks["codex-1"] = &ProviderTask{profile: profile, generation: d.quotaProviders.generation, handle: handle}
			terminal := newWizardsTerminal(120, 30)
			renderCombinedWithThemeAndSymbols(chat.NewFrame(terminal.buffer), d, map[string]*chat.ActiveChat{}, ConversationAccess{opening: map[PaneId]string{}, canShow: func(PaneId, string) bool { return true }}, false, chat.Resolve(d.config.Get().Theme, false, nil).Theme, core.SymbolSetUnicode)
			if mode, ok := d.mode.(ModeResume); !ok || mode.ResumeWizard != w {
				t.Fatal("refresh dismissed the Move")
			}
			if w.step != WizardStepReview || !w.targetStepSkipped || w.TargetID(d) != "localhost" || w.target != "localhost" || w.preparation == nil {
				t.Fatal("refresh changed the locked target or discarded valid preparation")
			}
			confirmed := d.preflightResumeSessionAction(w)
			final, ok := confirmed.(DashboardActionMoveSession)
			if !ok || *final.TargetTemplateID != "localhost" || final.ExpectedProvider != (core.QuotaProviderOpenAI{}) || final.PreparedMove != w.preparation {
				t.Fatalf("confirmation %#v", confirmed)
			}
			if got := d.TakeMovePreparation(session.ID, final.PreparedMove); got == nil {
				t.Fatal("configured locked target must hand off even when unavailable for new sessions")
			}
		})
	}
}

func TestBorrowedMoveRemovedTargetRefusesWithoutFallback(t *testing.T) {
	session := runningSession()
	session.TargetTemplateID = "localhost"
	d := dashboardWithSession(session)
	d.SetConfig(standardLocalTargetsConfig())
	state := *d.state.Get()
	parent := session
	parent.ID = "parent"
	state.Sessions.Insert(parent.ID, parent)
	state.EnvironmentOwners.Insert(parent.ID, parent.ID)
	state.EnvironmentOwners.Insert(session.ID, parent.ID)
	state.Subagents.Insert(session.ID, wzWorkerRelation(&session, parent.ID))
	d.SetState(state)
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	action := readyKey(d, key(tea.KeyEnter))
	move, ok := action.(DashboardActionMoveSession)
	if !ok || move.PreparationRequestID == nil {
		t.Fatalf("preparation %#v", action)
	}
	preparation := movePreparation()
	preparation.Selection.TargetTemplateID = wzPtr("localhost")
	if !d.ApplyMovePreparation(*move.PreparationRequestID, preparation) {
		t.Fatal("preparation not applied")
	}
	w := resumeWizard(d)
	config := *d.config.Get()
	config.Targets = maps.Clone(config.Targets)
	original := config.Targets["localhost"]
	delete(config.Targets, "localhost")
	d.SetConfig(config)
	if _, ok := d.mode.(ModeResume); !ok || w.step != WizardStepProfile || w.TargetID(d) != "localhost" || w.preparation != nil {
		t.Fatal("removed locked target must not fall back")
	}
	notice, _ := d.notices.Current()
	wzContains(t, notice, "The sub-agent's current target is no longer configured.")
	capturedDrawn(d, 120, 30)
	if action := d.advanceResumeWizard(w); !wizardActionIsNone(action) {
		t.Fatalf("removed target prepared %#v", action)
	}
	config.Targets = maps.Clone(config.Targets)
	config.Targets["localhost"] = original
	d.SetConfig(config)
	action = d.advanceResumeWizard(w)
	retry, ok := action.(DashboardActionMoveSession)
	if !ok || *retry.TargetTemplateID != "localhost" || retry.PreparationRequestID == nil || *retry.PreparationRequestID == *move.PreparationRequestID {
		t.Fatalf("restored target retry %#v", action)
	}
}

func TestBorrowedMoveRemovedLastTargetKeepsVisibleRefusal(t *testing.T) {
	session := runningSession()
	session.TargetTemplateID = "podman"
	d := dashboardWithSession(session)
	state := *d.state.Get()
	parent := session
	parent.ID = "parent"
	state.Sessions.Insert(parent.ID, parent)
	state.EnvironmentOwners.Insert(parent.ID, parent.ID)
	state.EnvironmentOwners.Insert(session.ID, parent.ID)
	state.Subagents.Insert(session.ID, wzWorkerRelation(&session, parent.ID))
	d.SetState(state)
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	w := resumeWizard(d)
	config := *d.config.Get()
	config.Targets = map[string]core.TargetTemplate{}
	d.SetConfig(config)
	if _, ok := d.mode.(ModeResume); !ok || w.TargetID(d) != "podman" {
		t.Fatal("missing locked target must stay visible without fallback")
	}
	capturedDrawn(d, 120, 30)
	d.SetContainerCapacities(map[string]wiretypes.RuntimeContainerCapacity{})
	if action := d.advanceResumeWizard(w); !wizardActionIsNone(action) {
		t.Fatalf("missing target prepared %#v", action)
	}
	notice, _ := d.notices.Current()
	wzContains(t, notice, "The sub-agent's current target is no longer configured.")
}

func TestBorrowedMoveSourceTargetChangeInvalidatesPreparation(t *testing.T) {
	session := runningSession()
	session.TargetTemplateID = "localhost"
	d := dashboardWithSession(session)
	d.SetConfig(standardLocalTargetsConfig())
	state := *d.state.Get()
	parent := session
	parent.ID = "parent"
	state.Sessions.Insert(parent.ID, parent)
	state.EnvironmentOwners.Insert(parent.ID, parent.ID)
	state.EnvironmentOwners.Insert(session.ID, parent.ID)
	state.Subagents.Insert(session.ID, wzWorkerRelation(&session, parent.ID))
	d.SetState(state)
	d.FocusSessions()
	d.beginMove()
	move := readyKey(d, key(tea.KeyEnter)).(DashboardActionMoveSession)
	preparation := movePreparation()
	preparation.Selection.TargetTemplateID = wzPtr("localhost")
	if !d.ApplyMovePreparation(*move.PreparationRequestID, preparation) {
		t.Fatal("preparation not applied")
	}
	w := resumeWizard(d)
	state = *d.state.Get()
	session.TargetTemplateID = "docker"
	state.Sessions.Insert(session.ID, session)
	d.SetState(state)
	if w.step != WizardStepProfile || w.preparation != nil || w.TargetID(d) != "docker" || w.target != "docker" {
		t.Fatal("new locked source target must invalidate the old preparation")
	}
	action := d.advanceResumeWizard(w)
	retry, ok := action.(DashboardActionMoveSession)
	if !ok || *retry.TargetTemplateID != "docker" || retry.PreparationRequestID == nil || *retry.PreparationRequestID == *move.PreparationRequestID {
		t.Fatalf("preparation for changed source target %#v", action)
	}
	if d.ApplyMovePreparation(*move.PreparationRequestID, preparation) {
		t.Fatal("old source target preparation must be ignored")
	}
}

func openAutomaticMoveReview(t *testing.T) (*DashboardState, *ResumeWizard) {
	t.Helper()
	d := dashboardWithSession(runningSession())
	d.FocusSessions()
	wzAction(t, d.beginMove(), DashboardActionNone{})
	readyKey(d, key(tea.KeyUp))
	chooseMoveProvider(t, d)
	selection := drawMoveProvider(t, d)

	action := d.ApplyProviderProfileSelection(selection.Generation, "codex-2", nil)

	move, ok := action.(DashboardActionMoveSession)
	if !ok || move.PreparationRequestID == nil {
		t.Fatalf("preparation %#v", action)
	}
	preparation := movePreparation()
	preparation.Selection.ProfileID = wzPtr("codex-2")
	preparation.QueuedCommands = []core.MaterializedQueuedPrompt{{CommandID: "queued-1", Kind: core.QueuedCommandKindPrompt{}, Content: []any{}, QueuedAtMs: 1}}
	if !d.ApplyMovePreparation(*move.PreparationRequestID, preparation) {
		t.Fatal("preparation did not apply")
	}
	return d, resumeWizard(d)
}

func TestMoveAutomaticReviewSubmitsSealedSelection(t *testing.T) {
	d, w := openAutomaticMoveReview(t)
	prepared := *w.preparation
	move, ok := readyKey(d, key(tea.KeyEnter)).(DashboardActionMoveSession)
	if !ok || !wzEqual(*move.PreparedMove, prepared) || *move.ProfileID != "codex-2" || *move.TargetTemplateID != "podman" || move.ExpectedProvider != (core.QuotaProviderOpenAI{}) || move.Queue == nil || *move.Queue != core.ResumeQueueDispositionDiscard {
		t.Fatalf("sealed action %#v", move)
	}
	other := prepared
	if d.TakeMovePreparation(w.sessionID, &other) != nil {
		t.Fatal("different preparation consumed")
	}
	if d.TakeMovePreparation(w.sessionID, move.PreparedMove) != move.PreparedMove {
		t.Fatal("sealed preparation not consumed")
	}
}

func TestMoveDeferredSubmissionCannotTakeLaterConfirmation(t *testing.T) {
	d, w := openAutomaticMoveReview(t)
	first := d.preflightResumeSessionAction(w).(DashboardActionMoveSession)
	w.ApplyExtraInteraction(d, chat.InteractionToggle[WizardControl]{ID: WizardControlDiscardQueue})
	second := d.preflightResumeSessionAction(w).(DashboardActionMoveSession)
	if first.PreparedMove == second.PreparedMove || *first.Queue == *second.Queue {
		t.Fatal("each submission must seal its own review")
	}
	if d.TakeMovePreparation(w.sessionID, first.PreparedMove) != nil {
		t.Fatal("old action consumed newer preparation")
	}
	if d.TakeMovePreparation(w.sessionID, second.PreparedMove) != second.PreparedMove {
		t.Fatal("current preparation not consumed")
	}
}

func TestMoveHandoffRevalidatesCurrentAccountAndTarget(t *testing.T) {
	for _, change := range []string{"account", "disabled target", "removed target", "removed last target", "target removed at handoff"} {
		t.Run(change, func(t *testing.T) {
			d, w := openAutomaticMoveReview(t)
			withDocker := *d.config.Get()
			withDocker.Targets = maps.Clone(withDocker.Targets)
			withDocker.Targets["docker"] = core.TargetTemplateLocalDocker{ContainerTemplate: withDocker.Targets["podman"].(core.TargetTemplateLocalPodman).ContainerTemplate}
			if change == "removed last target" {
				d.SetConfig(withDocker)
			}
			action := readyKey(d, key(tea.KeyEnter))
			move, ok := action.(DashboardActionMoveSession)
			if !ok {
				t.Fatalf("confirmation %#v", action)
			}
			config := *d.config.Get()
			switch change {
			case "account":
				config.Profiles = maps.Clone(config.Profiles)
				p := config.Profiles["codex-2"]
				p.Enabled = false
				config.Profiles["codex-2"] = p
			case "disabled target":
				config = withDocker
				config.DisabledTargets = map[string]struct{}{"podman": {}}
			default:
				config.Targets = map[string]core.TargetTemplate{"docker": withDocker.Targets["docker"]}
			}
			// A confirmed Move cannot wait on a target that is gone, so a reload
			// ends it at once. The handoff checks the target itself too.
			ended := change == "removed target" || change == "removed last target"
			if change == "target removed at handoff" {
				d.config.Set(config)
			} else {
				d.SetConfig(config)
				capturedDrawn(d, 120, 30)
			}
			if ended {
				if w.form.SubmissionPending() || w.preparation != nil || w.step != WizardStepTarget || w.TargetID(d) != "docker" {
					t.Fatalf("after the reload: step %v on %s, pending %t", w.step, w.TargetID(d), w.form.SubmissionPending())
				}
			} else if !w.form.SubmissionPending() || w.preparation != move.PreparedMove {
				t.Fatal("accepted review should remain sealed until handoff")
			}
			if got := d.TakeMovePreparation(w.sessionID, move.PreparedMove); got != nil {
				t.Fatal("changed account or target must not be handed to CLI")
			}
			if _, ok := d.mode.(ModeResume); !ok {
				t.Fatal("wizard must remain usable")
			}
			if w.form.SubmissionPending() || w.preparation != nil {
				t.Fatal("failed handoff must reset its current attempt")
			}
			if change == "account" {
				if w.step != WizardStepProfile || w.ProfileAdvanceEnabled(d) {
					t.Fatal("lost account must require a fresh choice")
				}
			} else {
				if w.step != WizardStepTarget || w.TargetID(d) != "docker" {
					t.Fatal("normal Move must return to an available target choice")
				}
			}
		})
	}
}

// Without another target the wizard closes, also for a retry, which never
// takes another destination.
func TestAConfirmedMoveClosesWhenItsOnlyTargetIsRemoved(t *testing.T) {
	for _, retry := range []bool{false, true} {
		d, w := openAutomaticMoveReview(t)
		if retry {
			w.retry = &core.MoveOperation{Selection: w.preparation.Selection, Phase: core.MovePhaseFailed, QueueAdmissionStarted: true}
			if !w.destinationLocked() {
				t.Fatal("the retry does not hold its destination")
			}
		}
		move := readyKey(d, key(tea.KeyEnter)).(DashboardActionMoveSession)
		config := *d.config.Get()
		config.Targets = map[string]core.TargetTemplate{}
		if retry {
			config.Targets["docker"] = core.TargetTemplateLocalBare{}
		}
		d.SetConfig(config)
		if _, open := d.mode.(ModeResume); open || d.TakeMovePreparation(w.sessionID, move.PreparedMove) != nil {
			t.Fatalf("retry %t: the Move goes on without its target", retry)
		}
		if notice, _ := d.Notice(); !strings.Contains(notice, "No runtime is available here.") {
			t.Fatalf("retry %t: notice %q", retry, notice)
		}
	}
}

func TestBorrowedMoveHandoffRejectsChangedLockedTarget(t *testing.T) {
	session := runningSession()
	session.TargetTemplateID = "localhost"
	d := dashboardWithSession(session)
	d.SetConfig(standardLocalTargetsConfig())
	state := *d.state.Get()
	parent := session
	parent.ID = "parent"
	state.Sessions.Insert(parent.ID, parent)
	state.EnvironmentOwners.Insert(parent.ID, parent.ID)
	state.EnvironmentOwners.Insert(session.ID, parent.ID)
	state.Subagents.Insert(session.ID, wzWorkerRelation(&session, parent.ID))
	d.SetState(state)
	d.FocusSessions()
	d.beginMove()
	readyKey(d, key(tea.KeyUp))
	check := readyKey(d, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile)
	prepare := d.ApplyProviderProfileSelection(check.Generation, "codex-2", nil).(DashboardActionMoveSession)
	preparation := movePreparation()
	preparation.Selection.ProfileID = wzPtr("codex-2")
	preparation.Selection.TargetTemplateID = wzPtr("localhost")
	if !d.ApplyMovePreparation(*prepare.PreparationRequestID, preparation) {
		t.Fatal("preparation not applied")
	}
	w := resumeWizard(d)
	move := d.preflightResumeSessionAction(w).(DashboardActionMoveSession)
	state = *d.state.Get()
	session.TargetTemplateID = "docker"
	state.Sessions.Insert(session.ID, session)
	d.SetState(state)
	if got := d.TakeMovePreparation(session.ID, move.PreparedMove); got != nil {
		t.Fatal("changed locked source target must not be handed to CLI")
	}
	if _, ok := d.mode.(ModeResume); !ok || w.step != WizardStepProfile || w.TargetID(d) != "docker" || w.preparation != nil || w.form.SubmissionPending() {
		t.Fatal("changed source target must reset the attempt and keep Move usable")
	}
}

func TestMoveProviderChangedReopensOnlySameSourceWithoutModal(t *testing.T) {
	for _, situation := range []string{"same", "modal", "moved", "stopped"} {
		t.Run(situation, func(t *testing.T) {
			source := runningSession()
			d := dashboardWithSession(source)
			choice := ProfileChoice{ID: "codex-2", ExpectedProvider: core.QuotaProviderOpenAI{}}
			switch situation {
			case "modal":
				d.beginMove()
			case "moved":
				state := *d.state.Get()
				changed := source
				changed.LastProfile = "another"
				state.Sessions.Insert(source.ID, changed)
				d.SetState(state)
			case "stopped":
				state := *d.state.Get()
				state.Sessions.Remove(source.ID)
				d.SetState(state)
			}
			opened := d.ReopenMoveAfterProviderChange(source, choice)
			if opened != (situation == "same") {
				t.Fatalf("opened %v", opened)
			}
			if opened {
				w := resumeWizard(d)
				if w.step != WizardStepProfile || !w.picker.profile.Invalid || w.picker.profile.ID != choice.ID || w.ProfileAdvanceEnabled(d) || !d.quotaProviders.refreshRequested {
					t.Fatal("fresh profile choice required")
				}
			}
		})
	}
}

func TestWizardDaemonFailureText(t *testing.T) {
	for _, tc := range []struct {
		err     error
		want    string
		refused bool
	}{
		{&client.HttpApiError{Status: 409, Message: "Choose another."}, "Choose another.", true},
		{errors.New("offline"), "offline", false},
	} {
		check := func(view, prefix string) {
			t.Helper()
			want := prefix + tc.want
			if tc.refused {
				want = tc.want
				if strings.Contains(view, prefix) {
					t.Errorf("unexpected %q before refusal:\n%s", prefix, view)
				}
			}
			if !strings.Contains(view, want) || strings.Contains(view, "HTTP 409") {
				t.Errorf("want %q:\n%s", want, view)
			}
		}

		d := dashboardWithSession(runningSession())
		request := openMoveReview(t, d)
		d.SetMovePreparationFailed("session-1", request, tc.err)
		check(strings.Join(capturedDrawn(d, 140, 40), "\n"), "Move preparation failed: ")

		d = museAutoReview(t, "pair", nil)
		action, _ := d.TakePrerequisiteCheck()
		d.ApplyProviderProfileSelection(action.(DashboardActionSelectProviderProfile).Generation, "", tc.err)
		check(museReviewText(d), "Could not select profile: ")

		d = dashboardAtLocalProjectStep("/work/newer")
		typeSource(d, "/work/newer")
		readyKey(d, key(tea.KeyEnter))
		d.ApplyProjectDirectoryValidation(newWizard(d).projectDirectory.String(), tc.err)
		wzContains(t, strings.Join(capturedDrawn(d, 140, 40), "\n"), "Error: "+tc.want)
	}
}

// "New session with these settings" opens the new-session wizard when the
// copy cannot be built. The wizard has no step for the settings the copy
// carries, so it must keep them: its account draw and its launch withhold
// GitHub credentials as the copied session did, and the notice says what
// carries over. Holding the wizard for the Git identity check must not lose
// them or launch the copy instead, and the next plain wizard starts without
// them.
func TestNewSessionLikeWizardFallbackKeepsCarriedSettings(t *testing.T) {
	for _, gitCheck := range []bool{false, true} {
		source := runningSession()
		source.BundleID = "retired-project"
		source.NoProjectMemory = true
		source.NoGithubEvents = true
		source.NoGithubCredentials = true
		dashboard := dashboardWithSession(source)
		if gitCheck {
			dashboard.RequireGitIdentityCheck()
			wzAction(t, dashboard.beginNewSessionLike(source.ID), DashboardActionCheckGitIdentity{})
			// The copy becomes possible while the check runs, as when the
			// availability refresh it asked for reports the runtime back. The
			// person was told they would choose new settings, so the wizard
			// still opens.
			bundles := dashboard.config.Mut().Bundles
			bundles[source.BundleID] = bundles["hel"]
			if _, err := dashboard.newSessionLikeRequest(&source); err != nil {
				t.Fatalf("the copy can be built now: %v", err)
			}
			dashboard.ApplyGitIdentityCheck(client.GitIdentity{Name: wzPtr("Ada"), Email: wzPtr("ada@example.test")}, nil)
			if followup, launched := dashboard.TakeGitIdentityFollowup().(DashboardActionCreateSession); launched {
				t.Fatalf("the check launched %+v instead of opening the wizard", followup)
			}
		} else {
			dashboard.beginNewSessionLike(source.ID)
		}
		if _, ok := dashboard.mode.(ModeNew); !ok {
			t.Fatalf("git check %v: mode %T, want the new-session wizard", gitCheck, dashboard.mode)
		}
		notice, _ := dashboard.notices.Current()
		for _, sentence := range []string{
			"Project retired-project is no longer configured.",
			"Like the copied session, the new session starts with no project memory.",
			"Like the copied session, the new session receives no GitHub events.",
			"Like the copied session, the new session gets no GitHub credentials.",
		} {
			if !strings.Contains(notice, sentence) {
				t.Errorf("git check %v: notice %q does not say %q", gitCheck, notice, sentence)
			}
		}

		wizard := newWizard(dashboard)
		wizard.step = WizardStepTarget
		wizard.resolvedProfile = &newWizardResolvedProfile{id: source.LastProfile, provider: core.QuotaProviderOther{Value: "provider"}}
		if request := wizard.providerSelectionRequest(dashboard); request == nil || !request.NoGithubCredentials {
			t.Errorf("git check %v: account draw %+v, want it to withhold GitHub credentials", gitCheck, request)
		}
		create, ok := dashboard.createSessionActionWithoutClosing(wizard).(DashboardActionCreateSession)
		if !ok {
			t.Fatal("create")
		}
		carried := create.Carried
		if !carried.NoProjectMemory || !carried.NoGithubEvents || !carried.NoGithubCredentials {
			t.Errorf("git check %v: launch carries %+v, want all three settings", gitCheck, carried)
		}
		if launch := DashboardActionAnnotateLaunchNotice(create, "Launching…"); !strings.Contains(launch,
			"Launching… Like the copied session, the new session starts with no project memory.") {
			t.Errorf("git check %v: launch notice %q", gitCheck, launch)
		}

		dashboard.mode = ModeDashboard{}
		dashboard.beginNewWizard()
		plain, ok := dashboard.createSessionActionWithoutClosing(newWizard(dashboard)).(DashboardActionCreateSession)
		if !ok || plain.Carried != (CarriedLaunchSettings{}) {
			t.Fatalf("git check %v: a plain wizard carries %+v", gitCheck, plain.Carried)
		}
	}
}

func TestProjectDisplayWizardSource(t *testing.T) {
	url := "https://host/repo?access_token=secret"
	if got := repositorySource(&core.ProjectRepository{Github: &url}); got != "https://host/repo" {
		t.Fatalf("wizard source = %q", got)
	}
}

func TestResumeOriginReplacement(t *testing.T) {
	for _, result := range []string{"failure", "next", "ready"} {
		t.Run(result, func(t *testing.T) {
			d, _ := resumeOrigin(t, false)
			d.HandlePaste("owner/repo")
			check := d.HandleKey(key(tea.KeyEnter)).(DashboardActionReplaceResumeRepositoryOrigin)
			generation := d.SessionPreflightGeneration()
			d.ShowImportFailure("unrelated")
			if !d.LaunchCheckCurrent(generation) {
				t.Fatal("lost replacement check")
			}
			switch result {
			case "failure":
				d.ApplyRepositoryOriginFailure("hel", "absent")
			case "next":
				d.ShowRepositoryOriginDialog("session-1", "other", "abcdef", "old", "configured", check.Launch)
			case "ready":
				d.FinishLaunchCheck()
			}
			if !isMode[ModeConfirm](d.mode) {
				t.Fatal("lost import confirmation")
			}
			d.HandleKey(key(tea.KeyEscape))
			if result == "ready" {
				wzInDashboard(t, d)
				if d.LaunchCheckCurrent(generation) {
					t.Fatal("duplicate Ready accepted")
				}
				return
			}
			origin := dialogsRepositoryOrigin(t, d)
			if result == "failure" {
				if origin.error == nil || *origin.error != "absent" || origin.replacement.Value() != "owner/repo" {
					t.Fatal("missing inline error or typed replacement")
				}
				return
			}
			if origin.repositoryID != "other" || origin.replacement.Value() != "" {
				t.Fatal("expected fresh prompt for next repository")
			}
			d.HandleKey(key(tea.KeyEscape))
			wzInDashboard(t, d)
		})
	}
}
