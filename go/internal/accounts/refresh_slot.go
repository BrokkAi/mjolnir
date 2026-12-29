package accounts

import (
	"context"
	"net/http"
	"path/filepath"
	"sync"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A daemon remembers one refused exchange per stored login. Profiles sharing
// a login share its record, even if their quota clients come and go. Kimi can
// store several issuers' logins under the same home.
type refreshSlotKey struct {
	kind   core.HarnessKind
	marker string
}

var (
	refreshSlotsMutex sync.Mutex
	refreshSlots      = map[refreshSlotKey]*refreshSlot{}
)

func slotRecord(kind core.HarnessKind, marker string) *refreshSlot {
	directory := gateKey(filepath.Dir(marker))
	key := refreshSlotKey{kind, filepath.Join(directory, filepath.Base(marker))}
	refreshSlotsMutex.Lock()
	defer refreshSlotsMutex.Unlock()
	slot := refreshSlots[key]
	if slot == nil {
		slot = &refreshSlot{owner: make(chan struct{}, 1)}
		refreshSlots[key] = slot
	}
	return slot
}

// The credential guard serializes exchanges through recording the result.
// Claude also transfers an exclusive hold to its renewal goroutine so the
// exchange can outlive cancellation of its caller.
type refreshSlot struct {
	owner    chan struct{}
	mu       sync.Mutex
	revision uint64
	refused  *refreshRefusal
}

type refreshRefusal struct {
	fingerprint uint64
	err         error
}

func (s *refreshSlot) lockOwner(ctx context.Context) (func(), error) {
	select {
	case s.owner <- struct{}{}:
		return func() { <-s.owner }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *refreshSlot) version() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.revision
}

// observe attaches one snapshot of the refusal and its error to a decision.
// A changed login or confirmed sign-out (nil) clears the record, but only if
// no newer observation or exchange overtook this read. Failed reads do neither.
func (s *refreshSlot) observe(seen uint64, facts *core.GrantFacts) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.refused
	if r == nil {
		return nil
	}
	same := facts != nil && facts.RefreshFingerprint != nil && *facts.RefreshFingerprint == r.fingerprint
	if !same {
		if s.revision == seen {
			s.refused = nil
			s.revision++
		}
		return nil
	}
	facts.RefusedFingerprint = &r.fingerprint
	return r.err
}

// A successful exchange supersedes observations made before it finished.
func (s *refreshSlot) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refused = nil
	s.revision++
}

// refuse records only an exchange the provider definitively rejected.
// The caller holds the profile's credential guard and supplies a sanitized error.
func (s *refreshSlot) refuse(spent *uint64, err error) {
	if spent == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refused = &refreshRefusal{fingerprint: *spent, err: err}
	s.revision++
}

func refreshFingerprint(token string) *uint64 {
	if token == "" {
		return nil
	}
	fingerprint := core.RefreshTokenFingerprint(token)
	return &fingerprint
}

// Only the OAuth invalid_grant error identifies the rejected grant.
// A gateway can also answer 401/403, even with an empty body.
func refusedGrant(status int, body []byte) bool {
	if status != http.StatusBadRequest && status != http.StatusUnauthorized && status != http.StatusForbidden {
		return false
	}
	payload, err := jsonvalue.Parse(body)
	if err != nil {
		return false
	}
	code, _ := quotaJSONGetString(payload, "error")
	return code == "invalid_grant"
}

// A sign-out has no grant whose refusal the caller could report.
func (s *refreshSlot) signedOut(seen uint64) {
	_ = s.observe(seen, nil)
}
