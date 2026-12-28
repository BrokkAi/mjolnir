// Port of mj-tui/src/wizards/resources.rs.
//
// Editable container sizing.
package tui

import (
	"errors"
	"math/big"
	"math/bits"
	"slices"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

const gib uint64 = 1 << 30

// ResourcePicker is the sizing control a wizard's target step shows. A nil
// ResourcePicker is Rust's `None`: the target takes no size.
//
//sumtype:decl
type ResourcePicker interface {
	isResourcePicker()
}

// ResourcePickerContainer sizes a container session. SaveAsDefault is nil
// when the wizard cannot remember the size, otherwise whether it will.
type ResourcePickerContainer struct {
	Editor        *ResourceEditor
	SaveAsDefault *bool
}

func (ResourcePickerContainer) isResourcePicker() {}

// HostLimits is a host's total CPUs and memory bytes, which an editor's
// values may not exceed (Rust's `Option<(u64, u64)>` limits pair; a nil
// *HostLimits is `None`).
type HostLimits struct {
	Cpus        uint64
	MemoryBytes uint64
}

func targetResources(dashboard *DashboardState, wizard WizardDraft) ResourcePicker {
	if wizard.Step() != WizardStepTarget {
		return nil
	}
	targets := dashboard.config.Get().Targets
	id := wizard.TargetID(dashboard)
	if _, rejected := wizard.TargetRejection(dashboard, id); rejected {
		return nil
	}
	if !core.IsContainerTarget(targets[id]) {
		return nil
	}
	editor := dashboard.shownResourceEditor(wizard)
	picker := ResourcePickerContainer{Editor: &editor}
	if remember, ok := wizard.RememberContainerSize(); ok {
		picker.SaveAsDefault = &remember
	}
	return picker
}

// wizardDefaultSize is the default size the daemon would give this draft now,
// for display only. The project's own size counts once the project is known.
// False for a target that takes no container size.
func (d *DashboardState) wizardDefaultSize(wizard WizardDraft) (core.ResolvedContainerSize, bool) {
	config := d.config.Get()
	targetID := wizard.TargetID(d)
	target, ok := config.Targets[targetID]
	if !ok {
		return core.ResolvedContainerSize{}, false
	}
	var bundle *core.HostContainerSize
	if id, known := wizard.SizingBundle(d); known {
		bundle = config.BundleContainerSize(id)
	}
	return core.DefaultContainerSize(target, bundle, d.state.Get().ContainerSizes, d.containerLimits(targetID))
}

// sizeChosen is whether the draft holds a size of its own, valid or not,
// rather than showing the default.
func sizeChosen(wizard WizardDraft) bool {
	return wizard.ResourceAllocation() != nil || wizard.ResourceEditor().edited
}

// chosenSizeText is the draft's own size as its fields hold it, which leaving
// the wizard would lose; nil while they show the default.
func chosenSizeText(wizard WizardDraft) []string {
	if !sizeChosen(wizard) {
		return nil
	}
	return wizard.ResourceEditor().draftValues()
}

// wizardSize is the size this draft would start with, for display: the one
// chosen for it, else the default. Nil when there is none, or while the
// typed size is not valid.
func (d *DashboardState) wizardSize(wizard WizardDraft) core.SessionResourceAllocation {
	if sizeChosen(wizard) {
		return wizard.ResourceAllocation()
	}
	if resolved, ok := d.wizardDefaultSize(wizard); ok {
		return core.SessionResourceAllocationContainer(resolved.Size)
	}
	return nil
}

// shownResourceEditor is the size fields as drawn and as an edit starts from:
// the draft's own once edited, else the default as it is now. Fields that
// already read as the default are kept, and with them the cursor.
func (d *DashboardState) shownResourceEditor(wizard WizardDraft) ResourceEditor {
	editor := *wizard.ResourceEditor()
	if editor.edited {
		return editor
	}
	shown := editor
	shown.reset(d.wizardSize(wizard))
	if slices.Equal(shown.draftValues(), editor.draftValues()) {
		return editor
	}
	return shown
}

// projectMayChangeSize is whether the project, still to be chosen, could
// replace the default size shown.
func (d *DashboardState) projectMayChangeSize(wizard WizardDraft) bool {
	if _, known := wizard.SizingBundle(d); known {
		return false
	}
	for _, bundle := range d.config.Get().Bundles {
		if bundle.DefaultHostContainerSize() != nil {
			return true
		}
	}
	return false
}

// projectSizeNote qualifies a default size shown while projectMayChangeSize.
func projectSizeNote() string {
	return l10n.T("Default size. A project that sets its own size uses that instead.")
}

// containerSizeRefusal is why the daemon would refuse a new container of this
// size on a host that enforces its RAM budget.
func (d *DashboardState) containerSizeRefusal(targetID string, size core.SessionResourceAllocation) (string, bool) {
	capacity := d.hostContainerCapacity(targetID)
	target, ok := d.config.Get().Targets[targetID]
	if capacity == nil || !ok {
		return "", false
	}
	reason, hard := core.ContainerMemoryHardLimitReason(target)
	if !hard || !capacity.Refuses(size, true) {
		return "", false
	}
	return capacity.RefusalWords(size, reason.Explanation()).In(l10n.Current()), true
}

// wizardSizeWarning is what the wizard says about a size the daemon would
// refuse or that does not fit the RAM left on its host, checked in the order
// the daemon admits a launch; empty when there is nothing to say. A resumed
// or moved session keeps a size below the minimum, and is never told it would
// be refused for RAM: it may already be counted in what is left.
func (d *DashboardState) wizardSizeWarning(wizard WizardDraft, size core.SessionResourceAllocation) string {
	if w, ok := wizard.(*NewWizard); ok && w.step == WizardStepReview && w.goDirectory != "" && !sizeChosen(w) && d.projectMayChangeSize(w) {
		return ""
	}
	container, ok := size.(core.SessionResourceAllocationContainer)
	if !ok {
		return ""
	}
	targetID := wizard.TargetID(d)
	isNew := wizard.StartsNewSession()
	refusal := ""
	if isNew || !wizard.ResourceEditor().edited {
		refusal = belowMinimumSize(container)
	}
	if isNew && refusal == "" {
		refusal, _ = d.containerSizeRefusal(targetID, size)
	}
	if refusal != "" {
		return l10n.F("This launch would be refused: %s", refusal)
	}
	capacity := d.hostContainerCapacity(targetID)
	if capacity == nil {
		return ""
	}
	if _, hard := core.ContainerMemoryHardLimitReason(d.config.Get().Targets[targetID]); hard {
		return ""
	}
	// The target step's Host line already says when the RAM left is unknown.
	if !capacity.Complete && wizard.Step() == WizardStepTarget {
		return ""
	}
	warning, _ := capacity.DisplayOvercommitWarning(size)
	return warning
}

// defaultSizeNote says where the review's default size comes from; empty for
// a size chosen for this session. An archive's project is found only when the
// daemon restores it, so its review can only say the project may set another.
func (d *DashboardState) defaultSizeNote(wizard WizardDraft) string {
	if wizard.ResourceAllocation() != nil {
		return ""
	}
	if d.projectMayChangeSize(wizard) {
		return "  " + projectSizeNote()
	}
	resolved, ok := d.wizardDefaultSize(wizard)
	if !ok {
		return ""
	}
	switch resolved.Source {
	case core.ContainerSizeSourceBundle:
		return "  " + l10n.T("(the project's default size)")
	case core.ContainerSizeSourceTarget:
		return "  " + l10n.T("(the target's default size)")
	case core.ContainerSizeSourceRemembered:
		return "  " + l10n.T("(the size saved for this host)")
	case core.ContainerSizeSourceBaseline:
	}
	return "  " + l10n.T("(Mjolnir's default size)")
}

func declareResourceControls(form *chat.Dialog[WizardControl], resources ResourcePicker) {
	container, ok := resources.(ResourcePickerContainer)
	if !ok {
		return
	}
	form.DeclareWithEnabled(WizardControlResourceCpu, chat.ControlKindTextField{}, true)
	form.DeclareWithEnabled(WizardControlResourceMemory, chat.ControlKindTextField{}, true)
	if container.SaveAsDefault != nil {
		form.DeclareWithEnabled(WizardControlRememberContainerSize, chat.ControlKindCheckbox{}, true)
	}
}

// ResourceEditor is the CPU and memory fields of a container size. The zero
// value is Rust's Default.
type ResourceEditor struct {
	targetID *string
	cpu      chat.TextInput
	memory   chat.TextInput
	// edited is whether the fields hold a size chosen for this session.
	// Until then the wizard has no size of its own: it shows the default and
	// asks for none, so the daemon resolves it.
	edited bool
}

// Equal is Rust's derived PartialEq.
func (e *ResourceEditor) Equal(other *ResourceEditor) bool {
	if (e.targetID == nil) != (other.targetID == nil) ||
		(e.targetID != nil && *e.targetID != *other.targetID) {
		return false
	}
	return e.edited == other.edited && e.cpu.Equal(&other.cpu) && e.memory.Equal(&other.memory)
}

func (e *ResourceEditor) draftValues() []string {
	return []string{e.cpu.String(), e.memory.String()}
}

// reset fills the fields from allocation; a nil allocation clears them.
func (e *ResourceEditor) reset(allocation core.SessionResourceAllocation) {
	if container, ok := allocation.(core.SessionResourceAllocationContainer); ok {
		e.cpu = chat.TextInputFromValue(strconv.FormatUint(container.Cpus, 10))
		e.memory = chat.TextInputFromValue(memoryGibText(container.MemoryBytes))
		return
	}
	e.cpu.Clear()
	e.memory.Clear()
}

// allocation validates the fields into a container allocation, or returns
// the message the wizard shows. limits nil means the host's totals are
// unknown.
func (e *ResourceEditor) allocation(limits *HostLimits, requireNewMinimum bool) (core.SessionResourceAllocation, error) {
	cpu := strings.TrimSpace(e.cpu.String())
	cpus, err := strconv.ParseUint(cpu, 10, 64)
	if err != nil || cpus == 0 || !resourceTextIsDigits(cpu) {
		return nil, errors.New(l10n.T("CPU must be a positive whole number."))
	}
	memoryBytes, ok := parseMemoryGib(strings.TrimSpace(e.memory.String()))
	if !ok || memoryBytes == 0 {
		return nil, errors.New(l10n.T("MEM must be a positive number of GiB (up to 30 decimal places)."))
	}
	size := core.SessionResourceAllocationContainer{Cpus: cpus, MemoryBytes: memoryBytes}
	if requireNewMinimum {
		if message := belowMinimumSize(size); message != "" {
			return nil, errors.New(message)
		}
	}
	if limits != nil {
		if cpus > limits.Cpus {
			return nil, errors.New(l10n.Count(limits.Cpus, "CPU exceeds this host's %d CPU.", "CPU exceeds this host's %d CPUs.", limits.Cpus))
		}
		if memoryBytes > limits.MemoryBytes {
			return nil, errors.New(l10n.F("RAM exceeds this host's %s GiB.", hostLimitGibText(limits.MemoryBytes)))
		}
	}
	return size, nil
}

// belowMinimumSize is why size is too small for a new container; empty when
// it is not.
func belowMinimumSize(size core.SessionResourceAllocationContainer) string {
	switch {
	case size.Cpus < core.MinimumContainerCpus:
		return l10n.F("CPU must be at least %d.", core.MinimumContainerCpus)
	case size.MemoryBytes < core.MinimumContainerMemoryBytes:
		return l10n.T("RAM must be at least 4 GiB.")
	}
	return ""
}

// resourceTextIsDigits is whether every byte of text is an ASCII digit
// (true for the empty text, as Rust's `bytes().all` is).
func resourceTextIsDigits(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] < '0' || text[i] > '9' {
			return false
		}
	}
	return true
}

// hostLimitGibText is a host limit for a message: rounded down to one
// decimal, so the number shown is itself accepted when typed back.
func hostLimitGibText(bytes uint64) string {
	return core.FloorGibTenths(bytes)
}

// memoryGibText is exact decimal GiB: even a host limit ending in a partial
// GiB round-trips.
func memoryGibText(bytes uint64) string {
	text := []byte(strconv.FormatUint(bytes/gib, 10))
	remainder := bytes % gib
	if remainder != 0 {
		text = append(text, '.')
		for remainder != 0 {
			remainder *= 10
			text = append(text, byte('0'+remainder/gib))
			remainder %= gib
		}
	}
	return string(text)
}

// capacityGibText: a capacity total is descriptive rather than an editable
// value, so show one decimal place and avoid the long repeating fraction of
// an exact byte count.
func capacityGibText(bytes uint64) string {
	return core.FloorGibTenths(bytes)
}

// parseMemoryGib reads decimal GiB (up to 30 decimal places) as bytes,
// rounded to the nearest byte; false when the text is not such a number or
// the result does not fit.
func parseMemoryGib(text string) (uint64, bool) {
	whole, fraction, _ := strings.Cut(text, ".")
	if (whole == "" && fraction == "") ||
		!resourceTextIsDigits(whole) ||
		len(fraction) > 30 ||
		!resourceTextIsDigits(fraction) {
		return 0, false
	}
	if whole == "" {
		whole = "0"
	}
	wholeGib, err := strconv.ParseUint(whole, 10, 64)
	if err != nil {
		return 0, false
	}
	hi, wholeBytes := bits.Mul64(wholeGib, gib)
	if hi != 0 {
		return 0, false
	}
	if fraction == "" {
		return wholeBytes, true
	}
	// Cancel powers of two before multiplication to avoid overflow for the
	// exact 30-place decimal representation of a single byte.
	digits := len(fraction)
	denominator := new(big.Int).Exp(big.NewInt(5), big.NewInt(int64(digits)), nil)
	numerator, ok := new(big.Int).SetString(fraction, 10)
	if !ok {
		return 0, false
	}
	numerator.Lsh(numerator, uint(30-digits))
	half := new(big.Int).Rsh(denominator, 1)
	fractionBytes := numerator.Add(numerator, half).Quo(numerator, denominator)
	if !fractionBytes.IsUint64() {
		return 0, false
	}
	sum, carry := bits.Add64(wholeBytes, fractionBytes.Uint64(), 0)
	if carry != 0 {
		return 0, false
	}
	return sum, true
}
