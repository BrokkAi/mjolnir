// Port of mj-targets/src/targets/container_listing.rs.
//
// Reading the sessions Mjolnir manages out of a container engine's listing.

package targets

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ManagedSession is one managed container in a listing: the session it is
// labelled for, the name the engine lists it under, and the instance label that
// created it when the container carries one. A session can have more than one
// container, because a Move creates its destination under a name of its own
// (core.MoveResourceName).
type ManagedSession struct {
	SessionID string
	Container string
	Instance  *string
}

// compareManagedSessions orders by session, then container, then with no
// instance before any instance.
func compareManagedSessions(left, right ManagedSession) int {
	if order := cmp.Or(strings.Compare(left.SessionID, right.SessionID), strings.Compare(left.Container, right.Container)); order != 0 {
		return order
	}
	switch {
	case left.Instance == nil && right.Instance == nil:
		return 0
	case left.Instance == nil:
		return -1
	case right.Instance == nil:
		return 1
	}
	return cmp.Compare(*left.Instance, *right.Instance)
}

// ManagedSessionsFromContainerJSON is the managed containers in a listing,
// sorted and without duplicates. stdout is a stream of JSON values.
func ManagedSessionsFromContainerJSON(stdout []byte) ([]ManagedSession, error) {
	decoder := json.NewDecoder(bytes.NewReader(stdout))
	var values []any
	for {
		var value any
		err := decoder.Decode(&value)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse container list JSON: %w", err)
		}
		values = append(values, value)
	}
	sessions := []ManagedSession{}
	for _, value := range values {
		collectManagedSessions(value, &sessions)
	}
	slices.SortFunc(sessions, compareManagedSessions)
	sessions = slices.CompactFunc(sessions, func(left, right ManagedSession) bool {
		return compareManagedSessions(left, right) == 0
	})
	return sessions, nil
}

func collectManagedSessions(value any, sessions *[]ManagedSession) {
	switch value := value.(type) {
	case []any:
		for _, item := range value {
			collectManagedSessions(item, sessions)
		}
	case map[string]any:
		for _, labelKey := range []string{"Labels", "labels"} {
			labels, ok := value[labelKey]
			if !ok {
				continue
			}
			if session, err := managedContainerOwner(labels); err == nil {
				entry := ManagedSession{SessionID: session, Container: containerListedName(value)}
				if instance, ok := labelValue(labels, core.InstanceLabel); ok {
					entry.Instance = &instance
				}
				*sessions = append(*sessions, entry)
			}
		}
		for _, item := range value {
			collectManagedSessions(item, sessions)
		}
	}
}

// containerListedName is the name in a listing's object that holds a
// container's labels. Podman and the Nitro engine list `Names`, and Docker one
// string of them, which also has the container's links ("other/alias"). Docker's
// own API writes each name with a leading slash. Apple has no names: a
// container's `id` is the name it was created with.
func containerListedName(container map[string]any) string {
	var names []string
	switch listed := container["Names"].(type) {
	case []any:
		for _, value := range listed {
			if name, ok := value.(string); ok {
				names = append(names, name)
			}
		}
	case string:
		names = strings.Split(listed, ",")
	}
	for _, name := range names {
		if name = listedName(name); name != "" && !strings.Contains(name, "/") {
			return name
		}
	}
	name, _ := container["id"].(string)
	return name
}

func listedName(name string) string {
	return strings.TrimPrefix(strings.TrimSpace(name), "/")
}

func labelValue(labels any, key string) (string, bool) {
	switch labels := labels.(type) {
	case map[string]any:
		text, ok := labels[key].(string)
		return text, ok
	case string:
		for _, label := range strings.Split(labels, ",") {
			name, value, ok := strings.Cut(strings.TrimSpace(label), "=")
			if ok && name == key {
				return value, true
			}
		}
	}
	return "", false
}

// Listings may encode labels as comma-separated text. Inspections require
// the engine's label map before applying the same ownership rules.
func managedContainerOwner(labels any) (string, error) {
	if managed, _ := labelValue(labels, core.ManagedLabel); managed != "true" {
		return "", errors.New("container target Mjolnir does not own")
	}
	session, ok := labelValue(labels, core.SessionLabel)
	if !ok || session == "" {
		return "", errors.New("container session target has no readable session label")
	}
	return session, nil
}

var ErrContainerOwnerMismatch = errors.New("the container does not belong to this session")

func checkContainerOwnership(labels map[string]any, sessionID string) error {
	if labels == nil {
		return fmt.Errorf("%w: container session target has no ownership labels", ErrContainerOwnerMismatch)
	}
	owner, err := managedContainerOwner(labels)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrContainerOwnerMismatch, err)
	}
	if owner != sessionID {
		return fmt.Errorf("%w: container target owned by another session", ErrContainerOwnerMismatch)
	}
	return nil
}

// Podman lists ownership and state even when removal has made inspect
// impossible. Docker's text listing supplies only identity, never labels.
type listedContainer struct {
	ID     string
	Names  []string
	Labels map[string]any
	State  string
}

func listedRecoveryContainer(endpoint core.ContainerEndpoint, stdout []byte) (*listedContainer, error) {
	if !utf8.Valid(stdout) {
		return nil, errors.New("container listing is not valid UTF-8")
	}
	var rows []listedContainer
	switch endpoint.Engine {
	case "podman":
		if err := json.Unmarshal(stdout, &rows); err != nil {
			return nil, fmt.Errorf("parse Podman container list: %w", err)
		}
		if rows == nil {
			return nil, errors.New("expected a Podman container list")
		}
	case "docker":
		for _, line := range libLines(string(stdout)) {
			id, names, _ := strings.Cut(line, " ")
			rows = append(rows, listedContainer{ID: id, Names: strings.Split(names, ",")})
		}
	default:
		panic("engine has no container listing")
	}

	want := endpoint.ContainerID
	byID := core.IsRuntimeContainerID(want)
	if byID {
		want = strings.ToLower(want)
	}
	var match *listedContainer
	for i := range rows {
		row := &rows[i]
		if !fullRuntimeID(row.ID) || len(row.Names) == 0 {
			return nil, errors.New("container listing has an unreadable identity")
		}
		matches := byID && strings.HasPrefix(row.ID, want)
		for _, name := range row.Names {
			name = listedName(name)
			if name == "" || strings.ContainsAny(name, " \t\n\r") {
				return nil, errors.New("container listing has an unreadable name")
			}
			if name == want {
				if byID && !matches {
					return nil, fmt.Errorf("container name %q conflicts with the recorded ID", name)
				}
				matches = true
			}
		}
		if matches {
			if match != nil {
				return nil, fmt.Errorf("container identity %q is ambiguous", want)
			}
			match = row
		}
	}
	return match, nil
}

// A locator may use an ID prefix. Engine observations must supply the full
// 32-byte ID before we can address a command to that container.
func fullRuntimeID(id string) bool {
	return len(id) == 64 && core.IsRuntimeContainerID(id)
}

// findRecoveryTarget is also the lock-free negative check. Only a successful
// lookup with no match returns (nil, nil). Docker and Nitro still need an
// inspection before a positive result can authorize any action.
func findRecoveryTarget(executor core.CommandExecutor, plan *core.TargetRecoveryPlan) (*listedContainer, error) {
	output, err := executor.Execute(&plan.Exists)
	if err != nil {
		return nil, fmt.Errorf("check whether container session target exists: %w", err)
	}
	if plan.Endpoint.Engine == core.MicrovmEngine && output.Status == 1 {
		return nil, nil
	}
	if _, err := core.CheckedCommandOutput(&plan.Exists, output); err != nil {
		// A stopped Docker daemon or broken rootless Podman runtime can
		// make a direct listing exit 1. Nitro's exists uses 1 for absence.
		switch {
		case output.Status == core.SSHTransportExitStatus && plan.Endpoint.SSH != nil,
			output.Status == 125,
			output.Status == 1 && (plan.Endpoint.Engine == "podman" || plan.Endpoint.Engine == "docker"):
			return nil, fmt.Errorf("%w: %w", errContainerUnreachable, err)
		default:
			return nil, fmt.Errorf("check whether container session target exists: %w", err)
		}
	}
	if plan.Endpoint.Engine == core.MicrovmEngine {
		// Nitro's exists command supplies no ID or labels.
		return &listedContainer{}, nil
	}
	row, err := listedRecoveryContainer(plan.Endpoint, output.Stdout)
	if err != nil || row == nil || plan.Endpoint.Engine != "podman" {
		return row, err
	}
	if err := checkContainerOwnership(row.Labels, plan.SessionID); err != nil {
		return nil, err
	}
	switch row.State {
	case "":
		return nil, errors.New("Podman container listing has no state")
	case "removing":
		return nil, ErrContainerRemovalInterrupted
	}
	return row, nil
}

// recoveryObservation binds one operation to the full ID whose labels we
// verified. The shared plan keeps its original locator for the next attempt.
type recoveryObservation struct {
	core.ContainerEndpoint
	status string
}

func observeRecoveryTarget(executor core.CommandExecutor, plan *core.TargetRecoveryPlan) (*recoveryObservation, error) {
	row, err := findRecoveryTarget(executor, plan)
	if err != nil || row == nil {
		return nil, err
	}
	if plan.Endpoint.Engine != "podman" {
		return inspectRecoveryTarget(executor, plan, row.ID)
	}
	endpoint := plan.Endpoint
	endpoint.ContainerID = row.ID
	return &recoveryObservation{endpoint, row.State}, nil
}

// Only Nitro's initial inspection needs to resolve the recorded operand.
// Every later inspection must find the same ID and original generated name.
func inspectRecoveryTarget(executor core.CommandExecutor, plan *core.TargetRecoveryPlan, expectedID string) (*recoveryObservation, error) {
	endpoint := plan.Endpoint
	operand := expectedID
	if endpoint.Engine == core.MicrovmEngine && expectedID == "" {
		operand = endpoint.ContainerID
	}
	inspect := recoveryCommand(endpoint, "inspect", "container", "inspect", operand)
	output, err := executor.Execute(&inspect)
	if err != nil {
		return nil, err
	}
	if _, err := core.CheckedCommandOutput(&inspect, output); err != nil {
		return nil, fmt.Errorf("inspect container session target for recovery: %w", err)
	}
	var values []struct {
		ID, Name string
		Config   struct{ Labels map[string]any }
		State    struct{ Status string }
	}
	if err := json.Unmarshal(output.Stdout, &values); err != nil {
		return nil, fmt.Errorf("parse container target inspection: %w", err)
	}
	if len(values) != 1 {
		return nil, fmt.Errorf("container inspection returned %d targets instead of one", len(values))
	}
	target := values[0]
	if err := checkContainerOwnership(target.Config.Labels, plan.SessionID); err != nil {
		return nil, err
	}
	if !fullRuntimeID(target.ID) || expectedID != "" && target.ID != expectedID {
		return nil, errors.New("container inspection did not confirm the expected runtime ID")
	}
	want := endpoint.ContainerID
	if core.IsRuntimeContainerID(want) {
		if !strings.HasPrefix(target.ID, strings.ToLower(want)) {
			return nil, errors.New("inspected container ID does not match the recorded ID")
		}
	} else if listedName(target.Name) != want {
		return nil, errors.New("inspected container no longer has the recorded name")
	}
	if target.State.Status == "" {
		return nil, errors.New("container session target inspection has no state")
	}
	endpoint.ContainerID = target.ID
	return &recoveryObservation{endpoint, target.State.Status}, nil
}

type TargetAvailability int

const (
	TargetAvailabilityReachable TargetAvailability = iota
	TargetAvailabilityMissing
	TargetAvailabilityUnreachable
)

var errContainerUnreachable = errors.New("the container engine is unreachable")

func (p *ParkedContainer) appleContainerAvailability(executor core.CommandExecutor, check ContainerCheck) (TargetAvailability, error) {
	state, err := p.appleContainerState(executor)
	if err == nil && check == StartIfStopped && state == ContainerStateStopped {
		if _, err = retainedAppleContainerCommand(p.endpoint, executor, []string{"start", p.endpoint.ContainerID}, "start retained Apple container"); err == nil {
			state, err = p.appleContainerState(executor)
			if err == nil && state != ContainerStateRunning {
				return 0, errors.New("retained Apple container did not become running")
			}
		}
	}
	switch {
	case errors.Is(err, errContainerUnreachable):
		return TargetAvailabilityUnreachable, nil
	case err != nil:
		return 0, err
	case state == ContainerStateStopping && check != CheckRetention:
		return 0, ErrContainerStopping
	case state == ContainerStateStopped && check == CheckBeforeExec:
		return 0, errors.New("the Apple container is stopped. Start the owning session before trying again")
	case state == ContainerStateMissing:
		return TargetAvailabilityMissing, nil
	default:
		return TargetAvailabilityReachable, nil
	}
}

// Read the ID, ownership and state from the same listing. Recovery scans
// discard unmanaged rows, but here only an absent ID proves absence.
func (p *ParkedContainer) appleContainerState(executor core.CommandExecutor) (ContainerState, error) {
	stdout, err := retainedAppleContainerCommand(p.endpoint, executor, []string{"list", "--all", "--format", "json"}, "check retained Apple container")
	if err != nil {
		return 0, err
	}
	var rows []struct {
		Configuration struct {
			ID     string
			Labels map[string]any
		}
		Status any
	}
	if err := json.Unmarshal(stdout, &rows); err != nil {
		return 0, fmt.Errorf("parse Apple container list: %w", err)
	}
	if rows == nil {
		return 0, errors.New("expected an Apple container list")
	}
	for _, row := range rows {
		if row.Configuration.ID == "" {
			return 0, errors.New("Apple container listing has no configuration ID")
		}
		if row.Configuration.ID != p.endpoint.ContainerID {
			continue
		}
		if err := checkContainerOwnership(row.Configuration.Labels, p.owner); err != nil {
			return 0, err
		}
		// Apple container 1.0 moved the status string to status.state.
		status, ok := row.Status.(string)
		if !ok {
			fields, _ := row.Status.(map[string]any)
			status, _ = fields["state"].(string)
		}
		switch status {
		case "running":
			return ContainerStateRunning, nil
		case "stopping":
			return ContainerStateStopping, nil
		case "stopped":
			return ContainerStateStopped, nil
		default:
			return 0, fmt.Errorf("unexpected Apple container state %q", status)
		}
	}
	return ContainerStateMissing, nil
}

func retainedAppleContainerCommand(endpoint core.ContainerEndpoint, executor core.CommandExecutor, args []string, purpose string) ([]byte, error) {
	command := endpoint.HostCommand(core.SshTrafficClassControl,
		core.NewCommandSpec("container", args).WithPurpose(purpose))
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", command.Purpose, err)
	}
	if output.Status == 255 && endpoint.SSH != nil {
		return nil, errContainerUnreachable
	}
	if output.Status != 0 {
		return nil, fmt.Errorf("%s failed with status %d: %s", command.Purpose, output.Status,
			strings.TrimSpace(lossyText(output.Stderr)))
	}
	return output.Stdout, nil
}
