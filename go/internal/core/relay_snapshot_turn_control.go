// Port of mj-core/src/relay/snapshot/turn_control.rs.
//
// Published control choices; only the worker decides their availability.

package core

import (
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

type TurnControlStatus string

const (
	TurnControlStatusReady       TurnControlStatus = "ready"
	TurnControlStatusPending     TurnControlStatus = "pending"
	TurnControlStatusUnconfirmed TurnControlStatus = "unconfirmed"
	TurnControlStatusUnavailable TurnControlStatus = "unavailable"
)

type TurnControlKind string

const (
	TurnControlKindSteer       TurnControlKind = "steer"
	TurnControlKindApplyQueued TurnControlKind = "apply_queued"
	TurnControlKindInterrupt   TurnControlKind = "interrupt"
)

// TurnInterruptTarget is the exact turn a worker-published interrupt stops:
// a TurnInterruptTargetActivePrompt, TurnInterruptTargetQueuedRestart,
// TurnInterruptTargetAutonomous, TurnInterruptTargetGoalResume,
// TurnInterruptTargetCapacityRetry or TurnInterruptTargetQuotaRecovery.
// Serialized internally tagged by "kind"; unknown fields are refused.
//
//sumtype:decl
type TurnInterruptTarget interface {
	json.Marshaler
	isTurnInterruptTarget()
}

type TurnInterruptTargetActivePrompt struct {
	CommandID string `json:"command_id"`
}

type TurnInterruptTargetQueuedRestart struct {
	CommandID string `json:"command_id"`
}

type TurnInterruptTargetAutonomous struct {
	StartOrdinal uint64 `json:"start_ordinal"`
}

type TurnInterruptTargetGoalResume struct {
	CommandID string `json:"command_id"`
}

type TurnInterruptTargetCapacityRetry struct {
	CommandID string `json:"command_id"`
}

type TurnInterruptTargetQuotaRecovery struct {
	CompletedCommandID string `json:"completed_command_id"`
}

func (TurnInterruptTargetActivePrompt) isTurnInterruptTarget()  {}
func (TurnInterruptTargetQueuedRestart) isTurnInterruptTarget() {}
func (TurnInterruptTargetAutonomous) isTurnInterruptTarget()    {}
func (TurnInterruptTargetGoalResume) isTurnInterruptTarget()    {}
func (TurnInterruptTargetCapacityRetry) isTurnInterruptTarget() {}
func (TurnInterruptTargetQuotaRecovery) isTurnInterruptTarget() {}

// MarshalJSON writes the serde-tagged form of TurnInterruptTargetActivePrompt.
func (v TurnInterruptTargetActivePrompt) MarshalJSON() ([]byte, error) {
	type plain TurnInterruptTargetActivePrompt
	return relayInternalJSON("kind", "active_prompt", plain(v))
}

// MarshalJSON writes the serde-tagged form of TurnInterruptTargetQueuedRestart.
func (v TurnInterruptTargetQueuedRestart) MarshalJSON() ([]byte, error) {
	type plain TurnInterruptTargetQueuedRestart
	return relayInternalJSON("kind", "queued_restart", plain(v))
}

// MarshalJSON writes the serde-tagged form of TurnInterruptTargetAutonomous.
func (v TurnInterruptTargetAutonomous) MarshalJSON() ([]byte, error) {
	type plain TurnInterruptTargetAutonomous
	return relayInternalJSON("kind", "autonomous", plain(v))
}

// MarshalJSON writes the serde-tagged form of TurnInterruptTargetGoalResume.
func (v TurnInterruptTargetGoalResume) MarshalJSON() ([]byte, error) {
	type plain TurnInterruptTargetGoalResume
	return relayInternalJSON("kind", "goal_resume", plain(v))
}

// MarshalJSON writes the serde-tagged form of TurnInterruptTargetCapacityRetry.
func (v TurnInterruptTargetCapacityRetry) MarshalJSON() ([]byte, error) {
	type plain TurnInterruptTargetCapacityRetry
	return relayInternalJSON("kind", "capacity_retry", plain(v))
}

// MarshalJSON writes the serde-tagged form of TurnInterruptTargetQuotaRecovery.
func (v TurnInterruptTargetQuotaRecovery) MarshalJSON() ([]byte, error) {
	type plain TurnInterruptTargetQuotaRecovery
	return relayInternalJSON("kind", "quota_recovery", plain(v))
}

// turnInterruptTargetVariants decodes each TurnInterruptTarget variant by its
// wire name, refusing unknown fields (deny_unknown_fields).
var turnInterruptTargetVariants = map[string]func(json.RawMessage) (TurnInterruptTarget, error){
	"active_prompt":  turnInterruptTargetVariant[TurnInterruptTargetActivePrompt](),
	"queued_restart": turnInterruptTargetVariant[TurnInterruptTargetQueuedRestart](),
	"autonomous":     turnInterruptTargetVariant[TurnInterruptTargetAutonomous](),
	"goal_resume":    turnInterruptTargetVariant[TurnInterruptTargetGoalResume](),
	"capacity_retry": turnInterruptTargetVariant[TurnInterruptTargetCapacityRetry](),
	"quota_recovery": turnInterruptTargetVariant[TurnInterruptTargetQuotaRecovery](),
}

// turnInterruptTargetVariant decodes one variant, then requires its fields
// as serde does (every field of every variant is required).
func turnInterruptTargetVariant[T any]() func(json.RawMessage) (TurnInterruptTarget, error) {
	decode := relayInternalVariant[T, TurnInterruptTarget]("kind", true)
	return func(body json.RawMessage) (TurnInterruptTarget, error) {
		value, err := decode(body)
		if err != nil {
			return nil, err
		}
		if _, err := serdejson.Check(body, reflect.TypeFor[T](), serdejson.Options{RejectNull: true}); err != nil {
			return nil, err
		}
		return value, nil
	}
}

// UnmarshalTurnInterruptTargetJSON decodes the serde-tagged form of
// TurnInterruptTarget.
func UnmarshalTurnInterruptTargetJSON(data []byte) (TurnInterruptTarget, error) {
	return relayChecked(data, unmarshalTurnInterruptTargetJSON)
}

// unmarshalTurnInterruptTargetJSON is UnmarshalTurnInterruptTargetJSON for data known to be valid JSON.
func unmarshalTurnInterruptTargetJSON(data []byte) (TurnInterruptTarget, error) {
	name, err := relaySplitInternal(data, "kind")
	if err != nil {
		return nil, fmt.Errorf("decode TurnInterruptTarget: %w", err)
	}
	decode, ok := turnInterruptTargetVariants[name]
	if !ok {
		return nil, fmt.Errorf("decode TurnInterruptTarget: unknown variant %q", name)
	}
	return decode(data)
}

type TurnControlAction struct {
	Kind    TurnControlKind `json:"kind"`
	Command RelayCommand    `json:"command"`
}

// UnmarshalJSON decodes Command through its variant table.
func (a *TurnControlAction) UnmarshalJSON(data []byte) error {
	type plain TurnControlAction
	aux := struct {
		*plain
		Command json.RawMessage `json:"command"`
	}{plain: (*plain)(a)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	command, err := unmarshalRelayCommandJSON(aux.Command)
	if err != nil {
		return err
	}
	a.Command = command
	return nil
}

type TurnControls struct {
	Status  TurnControlStatus  `json:"status"`
	Primary *TurnControlAction `json:"primary"`
	// Explicit interruption remains separate from delivering queued input.
	// Nil is serialized as null (Rust Option without skip).
	Interrupt RelayCommand `json:"interrupt"`
	// Short, wrapping product explanation, separate from the button label.
	Message *string `json:"message"`
}

// UnmarshalJSON decodes Interrupt through its variant table.
func (c *TurnControls) UnmarshalJSON(data []byte) error {
	type plain TurnControls
	aux := struct {
		*plain
		Interrupt json.RawMessage `json:"interrupt"`
	}{plain: (*plain)(c)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	c.Interrupt = nil
	if len(aux.Interrupt) > 0 && string(aux.Interrupt) != "null" {
		command, err := unmarshalRelayCommandJSON(aux.Interrupt)
		if err != nil {
			return err
		}
		c.Interrupt = command
	}
	return nil
}
