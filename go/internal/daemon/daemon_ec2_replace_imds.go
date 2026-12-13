package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const ec2ImdsWatchScript = `t=$(curl -fsS --max-time 2 -X PUT http://169.254.169.254/latest/api/token -H 'X-aws-ec2-metadata-token-ttl-seconds: 120') || exit 76
[ -n "$t" ] || exit 76
i=0
while [ "$i" -lt 12 ]; do
  code=$(curl -sS --max-time 2 -o /dev/null -w '%{http_code}' -H "X-aws-ec2-metadata-token: $t" http://169.254.169.254/latest/meta-data/spot/instance-action) || exit 76
  if [ "$code" = "200" ]; then
    curl -sS --max-time 2 -H "X-aws-ec2-metadata-token: $t" http://169.254.169.254/latest/meta-data/spot/instance-action || true
    exit 0
  fi
  if [ "$code" != "404" ]; then
    exit 76
  fi
  i=$((i + 1))
  if [ "$i" -lt 12 ]; then
    sleep 5
  fi
done
exit 75`

type ec2ImdsWatcher struct {
	operation string
	cancel    context.CancelFunc
}

func (s *ec2ReplacementService) ensureImdsWatcher(name, operation string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.imdsExecutorFactory == nil || s.ctx.Err() != nil {
		return
	}
	if current := s.imdsWatchers[name]; current != nil {
		if current.operation == operation {
			return
		}
		current.cancel()
	}
	ctx, cancel := ec2DrainContext(s.ctx)
	watcher := &ec2ImdsWatcher{operation: operation, cancel: cancel}
	s.imdsWatchers[name] = watcher
	s.wg.Add(1)
	go s.runImdsWatcher(ctx, name, watcher)
}
func (s *ec2ReplacementService) stopImdsWatcher(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if watcher := s.imdsWatchers[name]; watcher != nil {
		watcher.cancel()
		delete(s.imdsWatchers, name)
	}
}
func (s *ec2ReplacementService) isInterruptionNoticed(op string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.interruptionNoticed[op]
	return ok
}

// imdsEligible reloads durable state off the UI and actor paths before every cycle.
func (s *ec2ReplacementService) imdsEligible(ctx context.Context, name, op string) (core.SshTarget, []string, bool) {
	var empty core.SshTarget
	if ctx.Err() != nil {
		return empty, nil, false
	}
	cfg, err := core.ConfigLoadFrom(s.cfg.configPath)
	if err != nil {
		slog.Warn("EC2 interruption watcher could not load configuration", "target_id", name, "error", err)
		return empty, nil, false
	}
	if _, err := os.Stat(s.cfg.configPath); os.IsNotExist(err) {
		cfg = WithConfigOf(s.state, func(c *core.Config) core.Config { return *c })
	} else if err != nil {
		slog.Warn("EC2 interruption watcher could not inspect configuration", "target_id", name, "error", err)
		return empty, nil, false
	}
	identity := filepath.Join(s.cfg.recordsRoot, op, "id_ed25519")
	if !ec2ClaimEIPConfig(cfg, name, identity) {
		return empty, nil, false
	}
	rec, found, err := controller.LoadEc2Record(s.cfg.recordsRoot, op)
	if err != nil {
		slog.Warn("EC2 interruption watcher could not read record", "target_id", name, "operation", op, "error", err)
		return empty, nil, false
	}
	if !found || rec.State != controller.Ec2RecordStateActive || !rec.Spot || !rec.AutoReplace || rec.DestroyRequested || rec.InstanceTerminated || rec.LaunchSpec == nil || rec.LaunchSpec.Runtime != controller.Ec2Runtime("podman") || rec.InstanceID == nil {
		return empty, nil, false
	}
	row, err := store.LoadEc2HostReplacement(name)
	if err != nil {
		slog.Warn("EC2 interruption watcher could not load replacement", "target_id", name, "error", err)
		return empty, nil, false
	}
	if row != nil && row.Phase.IsInFlight() {
		return empty, nil, false
	}
	state, err := store.LoadState()
	if err != nil {
		slog.Warn("EC2 interruption watcher could not load sessions", "target_id", name, "error", err)
		return empty, nil, false
	}
	var sessions []string
	active := false
	for session := range state.Sessions.Values() {
		if !ec2FenceMatches(session, identity) {
			continue
		}
		if session.State == core.SessionStateRunning {
			active = true
			sessions = append(sessions, session.ID)
		} else if session.State == core.SessionStateDisconnected {
			active = true
		}
	}
	if !active || ctx.Err() != nil {
		return empty, nil, false
	}
	machine := cfg.Machines[core.MachineID(name)].(core.MachineSsh)
	return core.SshTargetFromSshConnection(&machine.SSH), sessions, true
}
func ec2ImdsWait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
func (s *ec2ReplacementService) runImdsWatcher(ctx context.Context, name string, watcher *ec2ImdsWatcher) {
	defer s.wg.Done()
	defer watcher.cancel()
	defer func() {
		s.mu.Lock()
		if s.imdsWatchers[name] == watcher {
			delete(s.imdsWatchers, name)
		}
		s.mu.Unlock()
	}()
	op := watcher.operation
	for {
		ssh, _, ok := s.imdsEligible(ctx, name, op)
		if !ok {
			return
		}
		command := core.SSHProbeCommand(&ssh, []string{"sh", "-c", ec2ImdsWatchScript}, "watch EC2 Spot interruption notice")
		out, err := s.cfg.imdsExecutorFactory(ctx).Execute(&command)
		if ctx.Err() != nil {
			return
		}
		if err == nil && out.Status == 75 {
			continue
		}
		if err != nil || out.Status != 0 {
			if !ec2ImdsWait(ctx, s.cfg.imdsRetryDelay) {
				return
			}
			continue
		}
		_, sessions, ok := s.imdsEligible(ctx, name, op)
		if !ok {
			return
		}
		s.mu.Lock()
		if ctx.Err() != nil || s.imdsWatchers[name] != watcher {
			s.mu.Unlock()
			return
		}
		_, seen := s.interruptionNoticed[op]
		if !seen {
			s.interruptionNoticed[op] = struct{}{}
			s.interruptionAt[op] = time.Now()
		}
		started := s.interruptionAt[op]
		s.mu.Unlock()
		if !seen {
			slog.Info("EC2 Spot interruption notice received", "target_id", name, "operation", op, "detail", strings.TrimSpace(string(out.Stdout)))
			s.emitNotice(l10n.F("Spot interruption notice received for %s; flushing session mirrors before termination.", name))
		}
		for {
			if ctx.Err() != nil {
				return
			}
			for _, id := range sessions {
				s.cfg.triggerLiveSync(ctx, id, "ec2_spot_interruption")
			}
			if time.Since(started) >= s.cfg.imdsFallbackWakeDelay {
				s.wakes.wake(name, true)
				return
			}
			if !ec2ImdsWait(ctx, s.cfg.imdsFlushInterval) {
				return
			}
			_, sessions, ok = s.imdsEligible(ctx, name, op)
			if !ok {
				return
			}
		}
	}
}
