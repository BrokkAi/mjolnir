// Port of mj-core/src/targets/capacity_report.rs.
//
// The per-host capacity readings the daemon serves and `mj hosts` prints.
//
// One row stands for one deployment host, or for one EC2 fleet. A host row
// reports how much CPU and RAM is in use; a fleet has no percentage of its
// own and reports the cores and memory it is running. Free space comes from
// the storage owner's verdicts, the same ones that refuse writes.

package core

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// CapacityWindowSummary is a host's readings over a recent window.
type CapacityWindowSummary struct {
	WindowSeconds      uint64   `json:"window_seconds"`
	SampleCount        uint32   `json:"sample_count"`
	CPUPercentAvg      *float64 `json:"cpu_percent_avg"`
	CPUPercentMax      *uint8   `json:"cpu_percent_max"`
	MemoryUsedBytesAvg uint64   `json:"memory_used_bytes_avg"`
	MemoryUsedBytesMax uint64   `json:"memory_used_bytes_max"`
}

// MarshalJSON writes the average as serde writes an f64, with a decimal
// point.
func (s CapacityWindowSummary) MarshalJSON() ([]byte, error) {
	var average json.RawMessage
	if s.CPUPercentAvg != nil {
		encoded, err := jsonvalue.Marshal(*s.CPUPercentAvg)
		if err != nil {
			return nil, err
		}
		average = encoded
	} else {
		average = json.RawMessage("null")
	}
	return json.Marshal(struct {
		WindowSeconds      uint64          `json:"window_seconds"`
		SampleCount        uint32          `json:"sample_count"`
		CPUPercentAvg      json.RawMessage `json:"cpu_percent_avg"`
		CPUPercentMax      *uint8          `json:"cpu_percent_max"`
		MemoryUsedBytesAvg uint64          `json:"memory_used_bytes_avg"`
		MemoryUsedBytesMax uint64          `json:"memory_used_bytes_max"`
	}{s.WindowSeconds, s.SampleCount, average, s.CPUPercentMax, s.MemoryUsedBytesAvg, s.MemoryUsedBytesMax})
}

func (s *CapacityWindowSummary) UnmarshalJSON(data []byte) error {
	type plain CapacityWindowSummary
	return transcriptStrictDecode(data, (*plain)(s), false)
}

// CapacitySampleStaleAfterSeconds: a reading older than this stopped
// tracking the host. The poller samples every 30 seconds, so three missed
// rounds mean the number shown is no longer what the host is doing.
const CapacitySampleStaleAfterSeconds uint64 = 90

// CapacitySampleIsStale reports whether a reading sampled at sampledAt has
// stopped tracking its host. Every surface that marks capacity stale asks
// this one rule.
func CapacitySampleIsStale(sampledAt, nowEpochSeconds uint64) bool {
	var age uint64
	if nowEpochSeconds > sampledAt {
		age = nowEpochSeconds - sampledAt
	}
	return age > CapacitySampleStaleAfterSeconds
}

// CapacityStaleness says why a reading cannot be trusted, if it cannot: a
// probe that failed, or a sample that stopped refreshing. false means the
// reading is current. The text is in the interface's language: the terminal
// and `mj hosts` show it, and nothing stores it.
func CapacityStaleness(hasReading bool, probeError *string, sampledAtEpochSeconds *uint64, nowEpochSeconds uint64) (string, bool) {
	if probeError != nil {
		// A probe that never produced a reading already says "unavailable";
		// only say more when stale numbers are still shown and could be
		// mistaken for current.
		if hasReading {
			return l10n.F("stale: %s", *probeError), true
		}
		return "", false
	}
	if sampledAtEpochSeconds == nil || !CapacitySampleIsStale(*sampledAtEpochSeconds, nowEpochSeconds) {
		return "", false
	}
	return l10n.F("stale: sampled %s", RefreshAge(nowEpochSeconds, *sampledAtEpochSeconds)), true
}

// TargetCapacityState is everything the capacity service knows about one
// probe target. One value owns the last good reading, when it was taken, the
// latest failure and whether the fleet answered empty, so no reader can pair
// a fresh sample time with an older reading. Writers change it only through
// Apply.
type TargetCapacityState struct {
	// Usage is the last good reading. A failed probe leaves it in place.
	Usage *DeploymentCapacityUsage
	// SampledAtEpochSeconds is when Usage (or the empty-fleet answer) was taken.
	SampledAtEpochSeconds *uint64
	// ProbeError is set when the latest probe failed.
	ProbeError *string
	// OnDemand: the fleet answered and has no instances running. Cleared by a
	// failed probe: after a failure the fleet's size is unknown, not zero.
	OnDemand bool
	// AnsweredRefresh is the newest refresh request that a probe began after.
	// A result whose probe started after request n answers every request up
	// to n; one that started earlier, or a scheduled round, does not answer a
	// later request. A surface that nudges the poller waits for this to reach
	// the generation it was given.
	AnsweredRefresh uint64
}

// HasAnswered reports whether any probe has answered, successfully or not.
// Until then the target is loading, not idle.
func (s *TargetCapacityState) HasAnswered() bool {
	return s.SampledAtEpochSeconds != nil || s.ProbeError != nil
}

// FleetInstances is how many instances a fleet is running, when the last
// probe answered. false for a plain host, and for a fleet whose size is
// unknown because its probe failed without a reading to fall back on.
func (s *TargetCapacityState) FleetInstances(target *DeploymentCapacityTarget) (int, bool) {
	if target.Kind == DeploymentCapacityKindAwsFleet && (s.Usage != nil || s.OnDemand) {
		return len(target.Probes), true
	}
	return 0, false
}

// Apply folds one probe result into the state. probeErr non-nil is the Rust
// Err(String); otherwise usage is the Ok value (nil for an empty fleet).
func (s *TargetCapacityState) Apply(usage *DeploymentCapacityUsage, probeErr *string, sampledAtEpochSeconds, refreshGeneration uint64) {
	s.AnsweredRefresh = max(s.AnsweredRefresh, refreshGeneration)
	if probeErr != nil {
		s.OnDemand = false
		message := *probeErr
		s.ProbeError = &message
		return
	}
	s.OnDemand = usage == nil
	if usage == nil {
		s.Usage = nil
	} else {
		cloned := *usage
		s.Usage = &cloned
	}
	sampled := sampledAtEpochSeconds
	s.SampledAtEpochSeconds = &sampled
	s.ProbeError = nil
}

// HostFilesystemRow is one filesystem Mjolnir writes to on a host, with the
// storage verdict.
type HostFilesystemRow struct {
	// Host is the machine measured: the host, or one instance of a fleet.
	Host           string           `json:"host"`
	Mount          string           `json:"mount"`
	AvailableBytes uint64           `json:"available_bytes"`
	TotalBytes     uint64           `json:"total_bytes"`
	Condition      StorageCondition `json:"condition"`
}

// HostCapacityRow is one row of the Targets capacity table.
type HostCapacityRow struct {
	ID   string `json:"id"`
	Host string `json:"host"`
	// TargetIDs are the configured targets that deploy to this host or fleet.
	TargetIDs []string               `json:"target_ids"`
	Kind      DeploymentCapacityKind `json:"kind"`
	// FleetInstances is how many instances a fleet is running. A host is one
	// machine and has no count; its probes are alternative connections to
	// that machine.
	FleetInstances *int `json:"fleet_instances,omitempty"`
	// HasReading indicates CPU and memory usage. Storage can arrive alone.
	HasReading            bool                `json:"has_reading"`
	CPUPercent            *uint8              `json:"cpu_percent"`
	EC2InstanceType       *string             `json:"ec2_instance_type,omitempty"`
	PhysicalMemory        *HostMemoryUsage    `json:"physical_memory,omitempty"`
	MemoryUsedBytes       uint64              `json:"memory_used_bytes"`
	MemoryTotalBytes      uint64              `json:"memory_total_bytes"`
	LogicalCores          uint64              `json:"logical_cores"`
	Filesystems           []HostFilesystemRow `json:"filesystems"`
	StorageWarning        *string             `json:"storage_warning,omitempty"`
	SampledAtEpochSeconds *uint64             `json:"sampled_at_epoch_seconds"`
	ProbeError            *string             `json:"probe_error"`
	OnDemand              bool                `json:"on_demand"`
	// StorageViews lets the daemon render the same filesystems with their
	// full explanations without selecting the connections a second time.
	StorageViews []*TargetStorageView `json:"-"`
}

// MarshalJSON writes empty lists as [], as serde does.
func (r HostCapacityRow) MarshalJSON() ([]byte, error) {
	type plain HostCapacityRow
	if r.TargetIDs == nil {
		r.TargetIDs = []string{}
	}
	if r.Filesystems == nil {
		r.Filesystems = []HostFilesystemRow{}
	}
	return json.Marshal(plain(r))
}

// NewHostCapacityRow builds the row for target from its state and the
// storage views (Rust: HostCapacityRow::new).
func NewHostCapacityRow(target *DeploymentCapacityTarget, state *TargetCapacityState, storage []TargetStorageView) HostCapacityRow {
	usage := state.Usage
	views := CapacityStorageViews(target, state, storage)
	filesystems := []HostFilesystemRow{}
	for _, view := range views {
		for _, filesystem := range view.Filesystems {
			filesystems = append(filesystems, HostFilesystemRow{
				Host:           view.Host,
				Mount:          filesystem.Mount,
				AvailableBytes: filesystem.AvailableBytes,
				TotalBytes:     filesystem.TotalBytes,
				Condition:      filesystem.Condition,
			})
		}
	}
	row := HostCapacityRow{
		StorageWarning:        target.StorageWarning,
		ID:                    target.ID,
		Host:                  target.Host,
		TargetIDs:             append([]string{}, target.TargetIDs...),
		Kind:                  target.Kind,
		HasReading:            usage != nil,
		Filesystems:           filesystems,
		StorageViews:          views,
		SampledAtEpochSeconds: state.SampledAtEpochSeconds,
		ProbeError:            state.ProbeError,
		OnDemand:              target.Kind == DeploymentCapacityKindAwsFleet && state.OnDemand,
	}
	// A storage-only poll can finish without refreshing any filesystem.
	// Its completion time says nothing about the age of retained readings.
	if len(views) != 0 && (!row.HasReading || row.SampledAtEpochSeconds == nil) {
		row.SampledAtEpochSeconds = oldestStorageSample(views)
	}
	if instances, ok := state.FleetInstances(target); ok {
		row.FleetInstances = &instances
	}
	if usage != nil {
		row.CPUPercent = usage.CPUPercent
		row.EC2InstanceType = usage.EC2InstanceType
		row.PhysicalMemory = usage.PhysicalMemory
		row.MemoryUsedBytes = usage.MemoryUsedBytes
		row.MemoryTotalBytes = usage.MemoryTotalBytes
		row.LogicalCores = usage.LogicalCores
	}
	return row
}

// HostMemory is the host's physical memory reading, or false without a
// reading.
func (r *HostCapacityRow) HostMemory() (HostMemoryUsage, bool) {
	if !r.HasReading {
		return HostMemoryUsage{}, false
	}
	if r.PhysicalMemory != nil {
		return *r.PhysicalMemory, true
	}
	return HostMemoryUsage{UsedBytes: r.MemoryUsedBytes, TotalBytes: r.MemoryTotalBytes}, true
}

// Matches reports whether name selects this row: its host, or a target it
// contains.
func (r *HostCapacityRow) Matches(name string) bool {
	if r.Host == name {
		return true
	}
	for _, id := range r.TargetIDs {
		if id == name {
			return true
		}
	}
	return false
}

// StorageOnlyReading reports whether the row has disk readings alone.
func (r *HostCapacityRow) StorageOnlyReading() bool {
	// The daemon keeps StorageViews locally and sends Filesystems to clients.
	return !r.HasReading && (len(r.StorageViews) != 0 || len(r.Filesystems) != 0)
}

// Staleness says why the row's reading cannot be trusted, if it cannot.
func (r *HostCapacityRow) Staleness(nowEpochSeconds uint64) (string, bool) {
	if r.StorageOnlyReading() {
		// A CPU and memory probe failure says nothing about the age of the disk sample.
		return CapacityStaleness(false, nil, r.SampledAtEpochSeconds, nowEpochSeconds)
	}
	return CapacityStaleness(r.HasReading, r.ProbeError, r.SampledAtEpochSeconds, nowEpochSeconds)
}

// MemoryPercent is used memory as a whole percent, or false when the total is
// unknown.
func (r *HostCapacityRow) MemoryPercent() (uint8, bool) {
	if r.MemoryTotalBytes == 0 {
		return 0, false
	}
	var used, total, percent big.Int
	used.SetUint64(r.MemoryUsedBytes)
	total.SetUint64(r.MemoryTotalBytes)
	percent.Quo(used.Mul(&used, big.NewInt(100)), &total)
	if percent.Cmp(big.NewInt(100)) > 0 {
		return 100, true
	}
	return uint8(percent.Uint64()), true
}

// FleetMachinesLabel counts the fleet's VMs.
func (r *HostCapacityRow) FleetMachinesLabel() string {
	count := 0
	if r.FleetInstances != nil {
		count = *r.FleetInstances
	}
	return l10n.Count(count, "%d VM", "%d VMs", count)
}

// CPUAndMemory are the CPU and RAM cells, in the interface's language.
func (r *HostCapacityRow) CPUAndMemory() (cpu, memory string) {
	unavailable := l10n.T("unavailable")
	switch {
	case r.Kind == DeploymentCapacityKindHost && r.HasReading:
		cpu, memory = unavailable, unavailable
		if r.CPUPercent != nil {
			cpu = fmt.Sprintf("%d%%", *r.CPUPercent)
		}
		if percent, ok := r.MemoryPercent(); ok {
			memory = fmt.Sprintf("%d%% (%s/%s)", percent, FormatResourceBytes(r.MemoryUsedBytes), FormatResourceBytes(r.MemoryTotalBytes))
		}
		return cpu, memory
	case r.Kind == DeploymentCapacityKindAwsFleet && r.HasReading:
		return l10n.F("%d cores on %s", r.LogicalCores, r.FleetMachinesLabel()), FormatResourceBytes(r.MemoryTotalBytes)
	case r.Kind == DeploymentCapacityKindAwsFleet && r.OnDemand:
		// A fleet with nothing running has no capacity figures, and the
		// count is the whole answer.
		return r.FleetMachinesLabel(), ""
	}
	return unavailable, ""
}

// FilesystemPlace is where a filesystem is: its mount, qualified by machine
// for a fleet.
func (r *HostCapacityRow) FilesystemPlace(filesystem *HostFilesystemRow) string {
	if r.Kind == DeploymentCapacityKindAwsFleet {
		return fmt.Sprintf("%s %s", filesystem.Host, filesystem.Mount)
	}
	return filesystem.Mount
}

// StorageConditionFlag is the condition suffix after a filesystem's free
// space, in the interface's language.
func StorageConditionFlag(condition StorageCondition) string {
	switch condition {
	case StorageConditionFull:
		return l10n.Tc("storage condition", " full")
	case StorageConditionLow:
		return l10n.Tc("storage condition", " low")
	default:
		return ""
	}
}

// RenderHostCapacity is `mj hosts` text: a table of hosts with CPU and RAM,
// then each host's filesystems and why its reading is stale, if it is, in
// the interface's language.
func RenderHostCapacity(rows []HostCapacityRow, nowEpochSeconds uint64) string {
	if len(rows) == 0 {
		return l10n.T("no hosts")
	}
	cells := make([][4]string, len(rows))
	for i := range rows {
		cpu, memory := rows[i].CPUAndMemory()
		cells[i] = [4]string{rows[i].Host, strings.Join(rows[i].TargetIDs, ", "), cpu, memory}
	}
	headers := [4]string{l10n.T("HOST / FLEET"), l10n.T("TARGETS"), "CPU", "RAM"}
	var widths [4]int
	for column := range widths {
		widths[column] = utf8.RuneCountInString(headers[column])
		for _, cell := range cells {
			widths[column] = max(widths[column], utf8.RuneCountInString(cell[column]))
		}
	}
	line := func(cell [4]string) string {
		var text strings.Builder
		for column, value := range cell {
			if column+1 == len(cell) {
				text.WriteString(value)
			} else {
				// Rust's `{:<width$}` pads by characters.
				text.WriteString(value)
				text.WriteString(strings.Repeat(" ", max(0, widths[column]-utf8.RuneCountInString(value))))
				text.WriteString("  ")
			}
		}
		return strings.TrimRightFunc(text.String(), unicode.IsSpace)
	}
	lines := []string{line(headers)}
	for i := range rows {
		row := &rows[i]
		lines = append(lines, line(cells[i]))
		for j := range row.Filesystems {
			filesystem := &row.Filesystems[j]
			lines = append(lines, "  "+l10n.F("%s %s free of %s%s",
				row.FilesystemPlace(filesystem),
				FormatResourceBytes(filesystem.AvailableBytes),
				FormatResourceBytes(filesystem.TotalBytes),
				StorageConditionFlag(filesystem.Condition)))
		}
		if row.StorageWarning != nil {
			lines = append(lines, "  "+*row.StorageWarning)
		}
		if stale, ok := row.Staleness(nowEpochSeconds); ok {
			lines = append(lines, "  "+stale)
		}
	}
	return strings.Join(lines, "\n")
}
