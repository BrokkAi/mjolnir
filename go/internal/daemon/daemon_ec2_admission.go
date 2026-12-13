package daemon

import (
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type ec2AdmissionError struct{ target string }

func (e *ec2AdmissionError) Error() string {
	return fmt.Sprintf("target %s EC2 Spot host was terminated or replaced; choose another target such as localhost", e.target)
}

type deadEc2OperationInfo struct{ TargetName, OldOperation, Reason string }

func canonicalEc2Identity(identity string) string {
	if identity == "" {
		return ""
	}
	identity = filepath.Clean(identity)
	dir := filepath.Dir(identity)
	if filepath.Base(identity) != "id_ed25519" || filepath.Dir(dir) != filepath.Clean(core.Ec2RecordsDir()) || filepath.Base(dir) == "." {
		return ""
	}
	operation := filepath.Base(dir)
	if len(operation) != 32 {
		return ""
	}
	if _, err := hex.DecodeString(operation); err != nil {
		return ""
	}
	return identity
}

func (r *RuntimeState) ec2IdentityForTargetInConfig(cfg *core.Config, targetTemplateID string) string {
	target := cfg.Targets[targetTemplateID]
	if target == nil {
		return ""
	}
	ssh := target.SSHConnection()
	if ssh == nil || ssh.IdentityFile == nil {
		return ""
	}
	return canonicalEc2Identity(*ssh.IdentityFile)
}

func (r *RuntimeState) markEc2OperationDead(identityPath, targetName, oldOperation, reason string) {
	identityPath = canonicalEc2Identity(identityPath)
	if identityPath == "" {
		return
	}
	withOwner(r, func(o *runtimeStateOwner) struct{} {
		if o.deadConfiguredEc2Operations == nil {
			o.deadConfiguredEc2Operations = make(map[string]deadEc2OperationInfo)
		}
		o.deadConfiguredEc2Operations[identityPath] = deadEc2OperationInfo{targetName, oldOperation, reason}
		return struct{}{}
	})
}
func (r *RuntimeState) clearEc2OperationDeadAfterReload(identityPath string) {
	withOwner(r, func(o *runtimeStateOwner) struct{} {
		delete(o.deadConfiguredEc2Operations, canonicalEc2Identity(identityPath))
		return struct{}{}
	})
}
func (r *RuntimeState) hasPreSwapAdmissionsForEc2Identity(identityPath string) bool {
	return withOwner(r, func(o *runtimeStateOwner) bool { return o.preSwapAdmissions[canonicalEc2Identity(identityPath)] > 0 })
}
func (r *RuntimeState) acquireEc2AdmissionGuard(cfg *core.Config, targetID string) (func(), error) {
	selected := r.ec2IdentityForTargetInConfig(cfg, targetID)
	allowed := withOwner(r, func(o *runtimeStateOwner) bool {
		current := r.ec2IdentityForTargetInConfig(&o.controllerField.Config, targetID)
		dead := make(map[string]struct{}, len(o.deadConfiguredEc2Operations))
		for k := range o.deadConfiguredEc2Operations {
			dead[k] = struct{}{}
		}
		if !core.Ec2AdmissionAllowed(selected, current, dead) {
			return false
		}
		if selected != "" {
			if o.preSwapAdmissions == nil {
				o.preSwapAdmissions = make(map[string]int)
			}
			o.preSwapAdmissions[selected]++
		}
		return true
	})
	if !allowed {
		return nil, &ec2AdmissionError{target: targetID}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			if selected != "" {
				withOwner(r, func(o *runtimeStateOwner) struct{} {
					o.preSwapAdmissions[selected]--
					if o.preSwapAdmissions[selected] == 0 {
						delete(o.preSwapAdmissions, selected)
					}
					return struct{}{}
				})
			}
		})
	}, nil
}

func (r *RuntimeState) hydrateDeadConfiguredEc2Operations(ctx context.Context) error {
	cfg := withOwner(r, func(o *runtimeStateOwner) core.Config { return o.controllerField.Config })
	for name, machine := range cfg.Machines {
		if err := ctx.Err(); err != nil {
			return err
		}
		ssh, ok := machine.(core.MachineSsh)
		if !ok || ssh.SSH.IdentityFile == nil {
			continue
		}
		identity := canonicalEc2Identity(*ssh.SSH.IdentityFile)
		if identity == "" {
			continue
		}
		operation := filepath.Base(filepath.Dir(identity))
		row, err := store.LoadEc2HostReplacement(string(name))
		if err != nil {
			return err
		}
		if row != nil && row.OldOperation == operation && row.Phase != core.Ec2ReplacementPhaseCompleted {
			r.markEc2OperationDead(identity, string(name), operation, "replacement in progress")
		}
		record, found, err := controller.LoadEc2Record(core.Ec2RecordsDir(), operation)
		if err != nil {
			slog.Warn("could not read EC2 host record during startup hydration; blocking target", "target_id", string(name), "operation", operation, "error", err)
			r.pushNotice("", l10n.F("EC2 host %s record %s could not be read: %s", string(name), operation, err.Error()))
			r.markEc2OperationDead(identity, string(name), operation, "unreadable EC2 record")
			continue
		}
		if found && record.InstanceTerminated && record.ReplacementTombstone {
			r.markEc2OperationDead(identity, string(name), operation, "confirmed terminated")
		}
	}
	return nil
}
