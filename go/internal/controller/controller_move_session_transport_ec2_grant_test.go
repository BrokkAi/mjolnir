// Port of the `#[cfg(test)]` block of
// mj-controller/src/controller/move_session/transport/ec2_grant.rs.

package controller

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
)

// fakeEc2Scope is `(operation, group, region, aws_profile)` for one scoped call.
type fakeEc2Scope struct {
	operation  string
	group      string
	region     *string
	awsProfile *string
}

type fakeEc2State struct {
	rules                            map[string][]Ec2IngressRule
	authorizeCalls                   int
	revokeCalls                      int
	failNextAuthorizeAfterCreating   bool
	failNextAuthorizeWithoutCreating bool
	forceNextAuthorizeDuplicate      bool
	onDescribe                       func()
	// Runs once at the start of the next `authorize_ingress`, with the
	// fake's lock released, before the rule exists.
	onAuthorize func()
	scopes      []fakeEc2Scope
	instances   map[string]Ec2InstanceNetwork
}

// fakeEc2Client is `FakeEc2Client`: clones share one state (an `Arc`).
type fakeEc2Client struct {
	state *async.Mutex[fakeEc2State]
}

func newFakeEc2Client() *fakeEc2Client {
	return &fakeEc2Client{state: async.NewMutex(fakeEc2State{
		rules:     map[string][]Ec2IngressRule{},
		instances: map[string]Ec2InstanceNetwork{},
	})}
}

func (c *fakeEc2Client) addRule(groupID string, rule Ec2IngressRule) {
	c.state.With(func(state *fakeEc2State) {
		state.rules[groupID] = append(state.rules[groupID], rule)
	})
}

func (c *fakeEc2Client) rulesFor(groupID string) []Ec2IngressRule {
	var rules []Ec2IngressRule
	c.state.With(func(state *fakeEc2State) {
		rules = slices.Clone(state.rules[groupID])
	})
	return rules
}

func (c *fakeEc2Client) revokeCalls() int {
	var calls int
	c.state.With(func(state *fakeEc2State) { calls = state.revokeCalls })
	return calls
}

func (c *fakeEc2Client) scopes() []fakeEc2Scope {
	var scopes []fakeEc2Scope
	c.state.With(func(state *fakeEc2State) { scopes = slices.Clone(state.scopes) })
	return scopes
}

func (c *fakeEc2Client) AuthorizeIngress(key *Ec2GrantKey, route *Ec2GrantRoute, description string) error {
	var hook func()
	c.state.With(func(state *fakeEc2State) {
		hook = state.onAuthorize
		state.onAuthorize = nil
	})
	if hook != nil {
		hook()
	}
	var result error
	c.state.With(func(state *fakeEc2State) {
		state.scopes = append(state.scopes, fakeEc2Scope{
			operation: "authorize", group: key.SecurityGroupID,
			region: copyOptionalString(route.RegionField), awsProfile: copyOptionalString(route.AwsProfileField),
		})
		state.authorizeCalls++
		if state.forceNextAuthorizeDuplicate {
			state.forceNextAuthorizeDuplicate = false
			result = Ec2ApiErrorDuplicate{}
			return
		}
		if state.failNextAuthorizeWithoutCreating {
			state.failNextAuthorizeWithoutCreating = false
			result = Ec2ApiErrorOther{Value: "simulated timeout"}
			return
		}
		list := state.rules[key.SecurityGroupID]
		for _, rule := range list {
			if rule.Port == key.Port && rule.CidrIP == key.CidrIP {
				result = Ec2ApiErrorDuplicate{}
				return
			}
		}
		state.rules[key.SecurityGroupID] = append(list, Ec2IngressRule{Port: key.Port, CidrIP: key.CidrIP, Description: &description})
		if state.failNextAuthorizeAfterCreating {
			state.failNextAuthorizeAfterCreating = false
			result = Ec2ApiErrorOther{Value: "simulated lost response"}
		}
	})
	return result
}

func (c *fakeEc2Client) RevokeIngress(key *Ec2GrantKey, route *Ec2GrantRoute) error {
	var result error
	c.state.With(func(state *fakeEc2State) {
		state.scopes = append(state.scopes, fakeEc2Scope{
			operation: "revoke", group: key.SecurityGroupID,
			region: copyOptionalString(route.RegionField), awsProfile: copyOptionalString(route.AwsProfileField),
		})
		state.revokeCalls++
		list := state.rules[key.SecurityGroupID]
		before := len(list)
		kept := list[:0:0]
		for _, rule := range list {
			if !(rule.Port == key.Port && rule.CidrIP == key.CidrIP) {
				kept = append(kept, rule)
			}
		}
		state.rules[key.SecurityGroupID] = kept
		if len(kept) == before {
			result = Ec2ApiErrorNotFound{}
		}
	})
	return result
}

func (c *fakeEc2Client) DescribeIngressRules(groupID string, region *string, awsProfile *string) ([]Ec2IngressRule, error) {
	var hook func()
	c.state.With(func(state *fakeEc2State) {
		state.scopes = append(state.scopes, fakeEc2Scope{
			operation: "describe", group: groupID,
			region: copyOptionalString(region), awsProfile: copyOptionalString(awsProfile),
		})
		hook = state.onDescribe
		state.onDescribe = nil
	})
	if hook != nil {
		hook()
	}
	return c.rulesFor(groupID), nil
}

func (c *fakeEc2Client) DescribeInstance(instanceID string, _ *string, _ *string) (Ec2InstanceNetwork, error) {
	var network Ec2InstanceNetwork
	var found bool
	c.state.With(func(state *fakeEc2State) { network, found = state.instances[instanceID] })
	if !found {
		return Ec2InstanceNetwork{}, Ec2ApiErrorOther{Value: "no fake instance " + instanceID}
	}
	return network, nil
}

func ec2TestTarget(key Ec2GrantKey) Ec2GrantTarget {
	return NewEc2GrantTarget(key, Ec2GrantRoute{})
}

func ec2FastConfig() Ec2GrantConfig {
	return Ec2GrantConfig{Backoff: time.Millisecond, MaxWaitAttempts: 5}
}

func ec2Users(users ...string) map[string]struct{} {
	set := map[string]struct{}{}
	for _, user := range users {
		set[user] = struct{}{}
	}
	return set
}

// ec2Seed inserts one record through the store's transaction.
func ec2Seed(t *testing.T, grantStore Ec2GrantStore, record Ec2GrantRecord) {
	t.Helper()
	if _, err := grantStore.WithTransaction(func(records map[Ec2GrantKey]Ec2GrantRecord) (any, error) {
		records[record.Key] = record
		return nil, nil
	}); err != nil {
		t.Fatalf("seed %s: %v", record.State, err)
	}
}

func ec2Description(text string) *string { return &text }

func ec2MustAcquire(t *testing.T, mgr interface {
	Acquire(*Ec2GrantTarget, string) (AcquireOutcome, error)
}, target Ec2GrantTarget, operationID string) AcquireOutcome {
	t.Helper()
	outcome, err := mgr.Acquire(&target, operationID)
	if err != nil {
		t.Fatalf("acquire %s: %v", operationID, err)
	}
	return outcome
}

func TestConcurrentSharersRevokeOnlyWhenLastUserReleases(t *testing.T) {
	grantStore := NewInMemoryGrantStore()
	client := newFakeEc2Client()
	mgr := NewEc2GrantManager(&grantStore, client, "daemon-a", ec2FastConfig())
	key := Ec2GrantKeySSH("sg-1", "10.0.0.5/32")

	if got := ec2MustAcquire(t, &mgr, ec2TestTarget(key), "op-1"); got != AcquireOutcomeGranted {
		t.Fatalf("acquire 1 = %v, want Granted", got)
	}
	if got := ec2MustAcquire(t, &mgr, ec2TestTarget(key), "op-2"); got != AcquireOutcomeGranted {
		t.Fatalf("acquire 2 = %v, want Granted", got)
	}
	if got := len(client.rulesFor("sg-1")); got != 1 {
		t.Fatalf("rules = %d, want 1", got)
	}
	if got := client.revokeCalls(); got != 0 {
		t.Fatalf("revoke calls = %d, want 0", got)
	}

	if err := mgr.Release(&key, "op-1"); err != nil {
		t.Fatalf("release 1: %v", err)
	}
	if got := len(client.rulesFor("sg-1")); got != 1 {
		t.Fatalf("rule must remain while op-2 holds it, got %d rules", got)
	}
	if got := client.revokeCalls(); got != 0 {
		t.Fatalf("revoke calls = %d, want 0", got)
	}

	if err := mgr.Release(&key, "op-2"); err != nil {
		t.Fatalf("release 2: %v", err)
	}
	if got := client.rulesFor("sg-1"); len(got) != 0 {
		t.Fatalf("rule must be revoked on last release, got %+v", got)
	}
	if got := client.revokeCalls(); got != 1 {
		t.Fatalf("revoke calls = %d, want 1", got)
	}
	if got := mgr.Store().Snapshot(); len(got) != 0 {
		t.Fatalf("store = %+v, want empty", got)
	}
}

func TestExternalPreexistingRuleIsNeverRevoked(t *testing.T) {
	grantStore := NewInMemoryGrantStore()
	client := newFakeEc2Client()
	client.addRule("sg-ext", Ec2IngressRule{Port: 22, CidrIP: "10.0.0.9/32", Description: ec2Description("user-managed-ssh")})
	mgr := NewEc2GrantManager(&grantStore, client, "daemon-a", ec2FastConfig())
	key := Ec2GrantKeySSH("sg-ext", "10.0.0.9/32")

	if got := ec2MustAcquire(t, &mgr, ec2TestTarget(key), "op-1"); got != AcquireOutcomeGranted {
		t.Fatalf("acquire = %v, want Granted", got)
	}
	record, ok := mgr.Store().Snapshot()[key]
	if !ok || record.State != Ec2GrantStateExternal {
		t.Fatalf("state = %+v (present %v), want External", record, ok)
	}

	if err := mgr.Release(&key, "op-1"); err != nil {
		t.Fatalf("release: %v", err)
	}
	if got := len(client.rulesFor("sg-ext")); got != 1 {
		t.Fatalf("external rule must never be revoked, got %d rules", got)
	}
	if got := client.revokeCalls(); got != 0 {
		t.Fatalf("revoke calls = %d, want 0", got)
	}
	if got := mgr.Store().Snapshot(); len(got) != 0 {
		t.Fatalf("store = %+v, want empty", got)
	}
}

func TestAmbiguousInstallFailureWithNoUsersReconcilesToRevoked(t *testing.T) {
	grantStore := NewInMemoryGrantStore()
	client := newFakeEc2Client()
	// Simulate a rule that AWS created late while the record sat in
	// `Installing` with 0 remaining users (the move fell back to daemon stream).
	client.addRule("sg-ambig", Ec2IngressRule{Port: 22, CidrIP: "10.0.0.12/32", Description: ec2Description(GrantDescription("daemon-a"))})
	key := Ec2GrantKeySSH("sg-ambig", "10.0.0.12/32")
	ec2Seed(t, &grantStore, Ec2GrantRecord{
		Key: key, State: Ec2GrantStateInstalling, Users: ec2Users(), AbsentChecks: 0, AttemptID: 1, Route: Ec2GrantRoute{},
	})

	mgr := NewEc2GrantManager(&grantStore, client, "daemon-a", ec2FastConfig())
	report, err := mgr.ReconcileGroup("sg-ambig", &Ec2GrantRoute{})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if report.RevokedRules != 1 {
		t.Fatalf("revoked rules = %d, want 1", report.RevokedRules)
	}
	if got := client.rulesFor("sg-ambig"); len(got) != 0 {
		t.Fatalf("rules = %+v, want none", got)
	}
	if got := mgr.Store().Snapshot(); len(got) != 0 {
		t.Fatalf("store = %+v, want empty", got)
	}
}

func TestInstanceScopedOrphanReconciliationIgnoresOtherInstances(t *testing.T) {
	grantStore := NewInMemoryGrantStore()
	client := newFakeEc2Client()
	client.addRule("sg-shared", Ec2IngressRule{Port: 22, CidrIP: "10.0.0.21/32", Description: ec2Description(GrantDescription("daemon-a"))})
	client.addRule("sg-shared", Ec2IngressRule{Port: 22, CidrIP: "10.0.0.22/32", Description: ec2Description(GrantDescription("daemon-b"))})
	mgr := NewEc2GrantManager(&grantStore, client, "daemon-a", ec2FastConfig())

	report, err := mgr.ReconcileGroup("sg-shared", &Ec2GrantRoute{})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if report.RevokedRules != 1 {
		t.Fatalf("revoked rules = %d, want 1", report.RevokedRules)
	}

	remaining := client.rulesFor("sg-shared")
	if len(remaining) != 1 {
		t.Fatalf("remaining = %+v, want 1 rule", remaining)
	}
	if remaining[0].CidrIP != "10.0.0.22/32" {
		t.Fatalf("remaining cidr = %q, want 10.0.0.22/32", remaining[0].CidrIP)
	}
	if remaining[0].Description == nil || *remaining[0].Description != "mj-move-grant:daemon-b" {
		t.Fatalf("remaining description = %v, want mj-move-grant:daemon-b", remaining[0].Description)
	}
}

func TestAmbiguousAbsentInstallRequiresTwoSeparatedChecksToDrop(t *testing.T) {
	grantStore := NewInMemoryGrantStore()
	client := newFakeEc2Client()
	client.state.With(func(state *fakeEc2State) { state.failNextAuthorizeWithoutCreating = true })
	mgr := NewEc2GrantManager(&grantStore, client, "daemon-a", ec2FastConfig())
	key := Ec2GrantKeySSH("sg-abs", "10.0.0.30/32")

	if outcome := ec2MustAcquire(t, &mgr, ec2TestTarget(key), "op-1"); outcome != AcquireOutcomeFallbackToDaemonStream {
		t.Fatalf("outcome = %v, want FallbackToDaemonStream", outcome)
	}
	// After 1st absent check, record must still be in `Removing` (not dropped).
	snapshot := mgr.Store().Snapshot()
	record, ok := snapshot[key]
	if !ok || record.State != Ec2GrantStateRemoving {
		t.Fatalf("record = %+v (present %v), want Removing", record, ok)
	}
	if record.AbsentChecks != 1 {
		t.Fatalf("absent checks = %d, want 1", record.AbsentChecks)
	}

	// Second separated reconcile check confirms absence and drops the record.
	report, err := mgr.ReconcileGroup("sg-abs", &Ec2GrantRoute{})
	if err != nil {
		t.Fatalf("reconcile 2: %v", err)
	}
	if report.DroppedRecords != 1 {
		t.Fatalf("dropped records = %d, want 1", report.DroppedRecords)
	}
	if got := mgr.Store().Snapshot(); len(got) != 0 {
		t.Fatalf("store = %+v, want empty", got)
	}
}

func TestDuplicateWithEmptyDescribeNeverRevokesUnknownRule(t *testing.T) {
	grantStore := NewInMemoryGrantStore()
	client := newFakeEc2Client()
	client.state.With(func(state *fakeEc2State) { state.forceNextAuthorizeDuplicate = true })
	mgr := NewEc2GrantManager(&grantStore, client, "daemon-a", ec2FastConfig())
	key := Ec2GrantKeySSH("sg-dup", "10.0.0.40/32")

	if outcome := ec2MustAcquire(t, &mgr, ec2TestTarget(key), "op-1"); outcome != AcquireOutcomeFallbackToDaemonStream {
		t.Fatalf("outcome = %v, want FallbackToDaemonStream", outcome)
	}
	if got := client.revokeCalls(); got != 0 {
		t.Fatalf("Duplicate + empty describe must NEVER invoke revoke_ingress, got %d calls", got)
	}
	record, ok := mgr.Store().Snapshot()[key]
	if !ok || record.State != Ec2GrantStateInstalling {
		t.Fatalf("record = %+v (present %v), want Installing", record, ok)
	}
}

func TestReconcileDoesNotClobberGrantAcquiredDuringDescribe(t *testing.T) {
	inner := NewInMemoryGrantStore()
	client := newFakeEc2Client()
	newKey := Ec2GrantKeySSH("sg-race", "10.0.0.50/32")

	// While `describe_ingress_rules` is in flight, simulate a concurrent
	// `acquire` inserting a brand-new `Installing` record into the store.
	client.state.With(func(state *fakeEc2State) {
		state.onDescribe = func() {
			ec2Seed(t, &inner, Ec2GrantRecord{
				Key: newKey, State: Ec2GrantStateInstalling, Users: ec2Users("op-concurrent"),
				AbsentChecks: 0, AttemptID: 99, Route: Ec2GrantRoute{},
			})
		}
	})

	mgr := NewEc2GrantManager(sharedGrantStore{inner: &inner}, client, "daemon-a", ec2FastConfig())
	if _, err := mgr.ReconcileGroup("sg-race", &Ec2GrantRoute{}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	record, ok := inner.Snapshot()[newKey]
	if !ok || record.State != Ec2GrantStateInstalling {
		t.Fatalf("grant acquired during describe must not be clobbered to Removing, got %+v (present %v)", record, ok)
	}
	if got := client.revokeCalls(); got != 0 {
		t.Fatalf("revoke calls = %d, want 0", got)
	}
}

func TestConcurrentReconcileSkipsInFlightRevokeAndPreservesReacquiredGrant(t *testing.T) {
	grantStore := NewInMemoryGrantStore()
	client := newFakeEc2Client()
	key := Ec2GrantKeySSH("sg-rev", "10.0.0.60/32")
	client.addRule("sg-rev", Ec2IngressRule{Port: 22, CidrIP: "10.0.0.60/32", Description: ec2Description(GrantDescription("daemon-a"))})
	ec2Seed(t, &grantStore, Ec2GrantRecord{
		Key: key, State: Ec2GrantStateRemoving, Users: ec2Users(), AbsentChecks: 0, AttemptID: 7, Route: Ec2GrantRoute{},
	})

	mgr := NewEc2GrantManager(&grantStore, client, "daemon-a", ec2FastConfig())
	// Simulate another task currently revoking `key`.
	mgr.coordination.inFlightRevokes.With(func(revokes *map[Ec2GrantKey]struct{}) {
		if *revokes == nil {
			*revokes = map[Ec2GrantKey]struct{}{}
		}
		(*revokes)[key] = struct{}{}
	})

	report, err := mgr.ReconcileGroup("sg-rev", &Ec2GrantRoute{})
	if err != nil {
		t.Fatalf("concurrent reconcile: %v", err)
	}
	if report.RevokedRules != 0 {
		t.Fatalf("second reconciler must skip key already in in_flight_revokes, revoked %d", report.RevokedRules)
	}
	if got := client.revokeCalls(); got != 0 {
		t.Fatalf("revoke calls = %d, want 0", got)
	}

	// Even if AWS describes the rule as absent across multiple passes while
	// the revoke is still in flight, reconciliation must keep the `Removing`
	// reservation intact so a concurrent acquire cannot race the revoke.
	var savedRules map[string][]Ec2IngressRule
	client.state.With(func(state *fakeEc2State) {
		savedRules = state.rules
		state.rules = map[string][]Ec2IngressRule{}
	})
	for range 3 {
		absentReport, err := mgr.ReconcileGroup("sg-rev", &Ec2GrantRoute{})
		if err != nil {
			t.Fatalf("reconcile while absent and revoking: %v", err)
		}
		if absentReport.DroppedRecords != 0 {
			t.Fatalf("dropped records = %d, want 0", absentReport.DroppedRecords)
		}
		if absentReport.RemainingPending != 1 {
			t.Fatalf("remaining pending = %d, want 1", absentReport.RemainingPending)
		}
	}
	stillReserved, err := ec2GrantTransaction(mgr.Store(), func(records map[Ec2GrantKey]Ec2GrantRecord) (bool, error) {
		record, ok := records[key]
		return ok && record.State == Ec2GrantStateRemoving && record.AbsentChecks == 0, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !stillReserved {
		t.Fatal("Removing grant must remain reserved while revoke is in flight")
	}
	client.state.With(func(state *fakeEc2State) { state.rules = savedRules })

	// Now finish the first revoke, re-acquire a fresh grant (generation 42 != 7),
	// and verify a stale revoke for generation 7 makes ZERO AWS revoke calls
	// and leaves the new `Installed` grant intact.
	mgr.coordination.inFlightRevokes.With(func(revokes *map[Ec2GrantKey]struct{}) { clear(*revokes) })
	ec2Seed(t, mgr.Store(), Ec2GrantRecord{
		Key: key, State: Ec2GrantStateInstalled, Users: ec2Users("op-new"), AbsentChecks: 0, AttemptID: 42, Route: Ec2GrantRoute{},
	})

	revoked, err := mgr.revokeConfirmedAndDelete(&key, 7)
	if err != nil {
		t.Fatalf("stale revoke returns Ok(false): %v", err)
	}
	if revoked {
		t.Fatal("stale revoke reported a revoke")
	}
	if got := client.revokeCalls(); got != 0 {
		t.Fatalf("stale revoke for old generation must make ZERO AWS revoke calls, got %d", got)
	}
	record, ok := mgr.Store().Snapshot()[key]
	if !ok || record.AttemptID != 42 {
		t.Fatalf("stale revoke for old generation must not delete re-acquired grant, got %+v (present %v)", record, ok)
	}
	if got := len(client.rulesFor("sg-rev")); got != 1 {
		t.Fatalf("rules = %d, want 1", got)
	}
}

// raceStore is `RaceStore`: a store that transitions the grant to `Installed`
// (and removes `op-installer`) right after `op-waiter` registers, simulating
// the installer finishing and releasing right before the waiter times out.
type raceStore struct {
	inner *InMemoryGrantStore
	key   Ec2GrantKey
}

func (s *raceStore) Coordination() *Ec2GrantCoordination {
	return s.inner.Coordination()
}

func (s *raceStore) WithTransaction(f func(map[Ec2GrantKey]Ec2GrantRecord) (any, error)) (any, error) {
	return s.inner.WithTransaction(func(records map[Ec2GrantKey]Ec2GrantRecord) (any, error) {
		result, err := f(records)
		if err != nil {
			return nil, err
		}
		if record, ok := records[s.key]; ok && record.State == Ec2GrantStateInstalling {
			if _, waiting := record.Users["op-waiter"]; waiting {
				delete(record.Users, "op-installer")
				record.State = Ec2GrantStateInstalled
				records[s.key] = record
			}
		}
		return result, nil
	})
}

func TestTimedOutWaiterRevokesNewlyInstalledUnusedGrant(t *testing.T) {
	inner := NewInMemoryGrantStore()
	client := newFakeEc2Client()
	key := Ec2GrantKeySSH("sg-wait", "10.0.0.70/32")
	client.addRule("sg-wait", Ec2IngressRule{Port: 22, CidrIP: "10.0.0.70/32", Description: ec2Description(GrantDescription("daemon-a"))})
	// Seed an `Installing` grant owned by `op-installer` with `max_wait_attempts = 0`
	// so the waiter registers on attempt 1, then immediately hits timeout.
	ec2Seed(t, &inner, Ec2GrantRecord{
		Key: key, State: Ec2GrantStateInstalling, Users: ec2Users("op-installer"), AbsentChecks: 0, AttemptID: 1, Route: Ec2GrantRoute{},
	})

	mgr := NewEc2GrantManager(&raceStore{inner: &inner, key: key}, client, "daemon-a",
		Ec2GrantConfig{Backoff: time.Millisecond, MaxWaitAttempts: 0})

	outcome := ec2MustAcquire(t, &mgr, ec2TestTarget(key), "op-waiter")
	if outcome != AcquireOutcomeFallbackToDaemonStream {
		t.Fatalf("outcome = %v, want FallbackToDaemonStream", outcome)
	}
	if got := client.rulesFor("sg-wait"); len(got) != 0 {
		t.Fatalf("timed-out waiter must revoke now-unused Installed rule, got %+v", got)
	}
	if got := client.revokeCalls(); got != 1 {
		t.Fatalf("revoke calls = %d, want 1", got)
	}
	if got := mgr.Store().inner.Snapshot(); len(got) != 0 {
		t.Fatalf("store = %+v, want empty", got)
	}
}

func TestLiveReconcileNeverPrunesActiveUsersWhileStartupPrunesDeadUsers(t *testing.T) {
	grantStore := NewInMemoryGrantStore()
	client := newFakeEc2Client()
	mgr := NewEc2GrantManager(&grantStore, client, "daemon-a", ec2FastConfig())
	key := Ec2GrantKeySSH("sg-live", "10.0.0.80/32")

	if got := ec2MustAcquire(t, &mgr, ec2TestTarget(key), "op-live"); got != AcquireOutcomeGranted {
		t.Fatalf("acquire = %v, want Granted", got)
	}

	// Live reconciliation must never prune `op-live` or revoke its rule.
	liveReport, err := mgr.ReconcileGroup("sg-live", &Ec2GrantRoute{})
	if err != nil {
		t.Fatalf("live reconcile: %v", err)
	}
	if liveReport.RevokedRules != 0 {
		t.Fatalf("live revoked rules = %d, want 0", liveReport.RevokedRules)
	}
	if got := len(client.rulesFor("sg-live")); got != 1 {
		t.Fatalf("rules = %d, want 1", got)
	}
	record, ok := mgr.Store().Snapshot()[key]
	if _, live := record.Users["op-live"]; !ok || !live {
		t.Fatalf("live reconcile pruned op-live: %+v (present %v)", record, ok)
	}

	// Startup reconciliation with `is_active = false` prunes the dead op and revokes.
	startupReport, err := mgr.ReconcileGroupStartup("sg-live", &Ec2GrantRoute{}, func(string) bool { return false })
	if err != nil {
		t.Fatalf("startup reconcile: %v", err)
	}
	if startupReport.RevokedRules != 1 {
		t.Fatalf("startup revoked rules = %d, want 1", startupReport.RevokedRules)
	}
	if got := client.rulesFor("sg-live"); len(got) != 0 {
		t.Fatalf("rules = %+v, want none", got)
	}
	if got := mgr.Store().Snapshot(); len(got) != 0 {
		t.Fatalf("store = %+v, want empty", got)
	}
}

func TestSqliteEc2GrantStoreCommitsAndRollsBackAtomically(t *testing.T) {
	if !inRegistrationChild(t, "MJ_SQLITE_EC2_GRANT_CHILD") {
		return
	}
	installIsolatedWriter(t)
	grantStore := &SqliteEc2GrantStore{}
	key := Ec2GrantKeySSH("sg-sqlite", "10.0.1.5/32")

	// Commit a grant row atomically.
	ec2Seed(t, grantStore, Ec2GrantRecord{
		Key: key, State: Ec2GrantStateInstalled, Users: ec2Users("op-commit"), AbsentChecks: 0, AttemptID: 1, Route: Ec2GrantRoute{},
	})

	// Return Err after mutating: SQLite must roll back and retain the committed row.
	_, err := ec2GrantTransaction(grantStore, func(records map[Ec2GrantKey]Ec2GrantRecord) (struct{}, error) {
		records[key].Users["op-rolled-back"] = struct{}{}
		return struct{}{}, errSimulatedRollback
	})
	if err == nil {
		t.Fatal("the failing transaction must return its error")
	}
	if !strings.Contains(err.Error(), "simulated rollback") {
		t.Fatalf("error = %v, want simulated rollback", err)
	}

	// Verify only the committed user persisted.
	users, err := ec2GrantTransaction(grantStore, func(records map[Ec2GrantKey]Ec2GrantRecord) (map[string]struct{}, error) {
		record, ok := records[key]
		if !ok {
			return nil, nil
		}
		return maps.Clone(record.Users), nil
	})
	if err != nil {
		t.Fatalf("read grant: %v", err)
	}
	if !reflect.DeepEqual(users, ec2Users("op-commit")) {
		t.Fatalf("users = %v, want only op-commit", users)
	}

	// The route is part of the record, so it survives the SQLite round trip.
	regional := Ec2GrantKeySSH("sg-regional", "10.0.2.5/32")
	region, profile := "eu-west-1", "team"
	route := NewEc2GrantRoute(&region, &profile)
	ec2Seed(t, grantStore, Ec2GrantRecord{
		Key: regional, State: Ec2GrantStateInstalled, Users: ec2Users("op-regional"), AbsentChecks: 0, AttemptID: 2, Route: route,
	})
	reloaded, err := ec2GrantTransaction(grantStore, func(records map[Ec2GrantKey]Ec2GrantRecord) (*Ec2GrantRoute, error) {
		record, ok := records[regional]
		if !ok {
			return nil, nil
		}
		route := record.Route.clone()
		return &route, nil
	})
	if err != nil {
		t.Fatalf("reload grants: %v", err)
	}
	if reloaded == nil || !reflect.DeepEqual(*reloaded, route) {
		t.Fatalf("reloaded route = %+v, want %+v", reloaded, route)
	}
	first, second := &SqliteEc2GrantStore{}, &SqliteEc2GrantStore{}
	if first.Coordination() != second.Coordination() {
		t.Fatal("the SQLite store must share one coordination per data directory")
	}
}

type simulatedRollback struct{}

func (simulatedRollback) Error() string { return "simulated rollback" }

var errSimulatedRollback error = simulatedRollback{}

// One rule reached with different routes is one record with one set of
// users: the first non-empty route is kept and the rule is revoked only
// when its last user leaves.
func sharedRuleScenario(t *testing.T, grantStore Ec2GrantStore) {
	t.Helper()
	client := newFakeEc2Client()
	mgr := NewEc2GrantManager(grantStore, client, "daemon-a", ec2FastConfig())
	key := Ec2GrantKeySSH("sg-shared-route", "10.0.0.5/32")
	eastRegion, eastProfile := "us-east-1", "team"
	westRegion, westProfile := "eu-west-1", "other"
	east := NewEc2GrantRoute(&eastRegion, &eastProfile)
	west := NewEc2GrantRoute(&westRegion, &westProfile)
	acquire := func(route Ec2GrantRoute, operationID string) AcquireOutcome {
		t.Helper()
		return ec2MustAcquire(t, &mgr, NewEc2GrantTarget(key, route), operationID)
	}
	// A legacy record without a route, then an explicit route, then another.
	if got := acquire(Ec2GrantRoute{}, "op-legacy"); got != AcquireOutcomeGranted {
		t.Fatalf("legacy acquire = %v, want Granted", got)
	}
	if got := acquire(east, "op-east"); got != AcquireOutcomeGranted {
		t.Fatalf("east acquire = %v, want Granted", got)
	}
	if got := acquire(west, "op-west"); got != AcquireOutcomeGranted {
		t.Fatalf("west acquire = %v, want Granted", got)
	}

	records, err := ec2GrantTransaction(mgr.Store(), func(records map[Ec2GrantKey]Ec2GrantRecord) (map[Ec2GrantKey]Ec2GrantRecord, error) {
		cloned := map[Ec2GrantKey]Ec2GrantRecord{}
		for key, record := range records {
			cloned[key] = record.clone()
		}
		return cloned, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 {
		t.Fatalf("one rule is one record: %+v", records)
	}
	record := records[key]
	if !reflect.DeepEqual(record.Users, ec2Users("op-legacy", "op-east", "op-west")) {
		t.Fatalf("users = %v, want legacy, east and west", record.Users)
	}
	if !reflect.DeepEqual(record.Route, east) {
		t.Fatalf("a later caller cannot reroute the record: route = %+v, want %+v", record.Route, east)
	}
	if got := len(client.rulesFor("sg-shared-route")); got != 1 {
		t.Fatalf("rules = %d, want 1", got)
	}

	for _, operationID := range []string{"op-legacy", "op-east"} {
		if err := mgr.Release(&key, operationID); err != nil {
			t.Fatalf("release %s: %v", operationID, err)
		}
	}
	if got := client.revokeCalls(); got != 0 {
		t.Fatalf("a user is still active, revoke calls = %d", got)
	}
	if got := len(client.rulesFor("sg-shared-route")); got != 1 {
		t.Fatalf("rules = %d, want 1", got)
	}
	if err := mgr.Release(&key, "op-west"); err != nil {
		t.Fatalf("release op-west: %v", err)
	}
	if got := client.revokeCalls(); got != 1 {
		t.Fatalf("revoke calls = %d, want 1", got)
	}
	if got := client.rulesFor("sg-shared-route"); len(got) != 0 {
		t.Fatalf("rules = %+v, want none", got)
	}
	var revoked *fakeEc2Scope
	for _, scope := range client.scopes() {
		if scope.operation == "revoke" {
			revoked = &scope
			break
		}
	}
	if revoked == nil {
		t.Fatal("no revoke call was recorded")
	}
	if revoked.region == nil || *revoked.region != "us-east-1" || revoked.awsProfile == nil || *revoked.awsProfile != "team" {
		t.Fatalf("AWS calls follow the record's route: got region %v profile %v, want us-east-1 team", revoked.region, revoked.awsProfile)
	}
}

func TestInMemoryRuleReachedWithDifferentRoutesSharesOneRecordAndUserSet(t *testing.T) {
	grantStore := NewInMemoryGrantStore()
	sharedRuleScenario(t, &grantStore)
}

func TestSqliteRuleReachedWithDifferentRoutesSharesOneRecordAndUserSet(t *testing.T) {
	if !inRegistrationChild(t, "MJ_SQLITE_EC2_SHARED_ROUTE_CHILD") {
		return
	}
	installIsolatedWriter(t)
	sharedRuleScenario(t, &SqliteEc2GrantStore{})
}

// A reconciler beside a live Move (two managers, one store) must see the
// Move's pending `authorize-security-group-ingress` and leave its
// `Installing` record alone, even though AWS does not show the rule yet.
func TestReconcilerBuiltBesideALiveInstallDoesNotRemoveItsInstallingRecord(t *testing.T) {
	inner := NewInMemoryGrantStore()
	client := newFakeEc2Client()
	inAuthorize := make(chan struct{}, 1)
	proceed := make(chan struct{}, 1)
	client.state.With(func(state *fakeEc2State) {
		state.onAuthorize = func() {
			inAuthorize <- struct{}{}
			<-proceed
		}
	})
	key := Ec2GrantKeySSH("sg-live-install", "10.0.0.70/32")
	installer := NewEc2GrantManager(sharedGrantStore{inner: &inner}, client, "daemon-a", ec2FastConfig())
	reconciler := NewEc2GrantManager(sharedGrantStore{inner: &inner}, client, "daemon-a", ec2FastConfig())

	type acquired struct {
		outcome AcquireOutcome
		err     error
	}
	acquiredCh := make(chan acquired, 1)
	go func() {
		target := ec2TestTarget(key)
		outcome, err := installer.Acquire(&target, "op-live")
		acquiredCh <- acquired{outcome, err}
	}()
	<-inAuthorize
	before := inner.Snapshot()[key]
	if before.State != Ec2GrantStateInstalling {
		t.Fatalf("before state = %v, want Installing", before.State)
	}

	report, err := reconciler.ReconcileGroup("sg-live-install", &Ec2GrantRoute{})
	if err != nil {
		t.Fatal(err)
	}
	after := inner.Snapshot()[key]
	if after.State != Ec2GrantStateInstalling {
		t.Fatalf("after state = %v, want Installing: %+v", after.State, report)
	}
	if after.AttemptID != before.AttemptID {
		t.Fatalf("attempt id changed: %d -> %d", before.AttemptID, after.AttemptID)
	}
	if !reflect.DeepEqual(after.Users, before.Users) {
		t.Fatalf("users changed: %v -> %v", before.Users, after.Users)
	}
	if got := client.revokeCalls(); got != 0 {
		t.Fatalf("revoke calls = %d, want 0", got)
	}

	proceed <- struct{}{}
	result := <-acquiredCh
	if result.err != nil {
		t.Fatal(result.err)
	}
	if result.outcome != AcquireOutcomeGranted {
		t.Fatalf("outcome = %v, want Granted", result.outcome)
	}
	if got := inner.Snapshot()[key].State; got != Ec2GrantStateInstalled {
		t.Fatalf("final state = %v, want Installed", got)
	}
}

func TestAttemptIDsNeverReuseAStoredOrHandedOutGeneration(t *testing.T) {
	coordination := &Ec2GrantCoordination{}
	if got := coordination.nextAttemptID(0); got != 1 {
		t.Fatalf("next(0) = %d, want 1", got)
	}
	if got := coordination.nextAttemptID(0); got != 2 {
		t.Fatalf("next(0) = %d, want 2", got)
	}
	if got := coordination.nextAttemptID(40); got != 41 {
		t.Fatalf("next(40) = %d, want 41 (above a persisted id)", got)
	}
	if got := coordination.nextAttemptID(3); got != 42 {
		t.Fatalf("next(3) = %d, want 42", got)
	}
}

func TestGrantCallsCarryTheRecordsRegionAndProfileThroughAcquireReleaseAndReconcile(t *testing.T) {
	client := newFakeEc2Client()
	grantStore := NewInMemoryGrantStore()
	mgr := NewEc2GrantManager(&grantStore, client, "daemon-a", ec2FastConfig())
	key := Ec2GrantKeySSH("sg-east", "10.0.0.5/32")
	region, profile := "us-east-2", "team"
	route := NewEc2GrantRoute(&region, &profile)
	if got := ec2MustAcquire(t, &mgr, NewEc2GrantTarget(key, route), "op-1"); got != AcquireOutcomeGranted {
		t.Fatalf("acquire = %v, want Granted", got)
	}
	if err := mgr.Release(&key, "op-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.ReconcileGroup("sg-east", &route); err != nil {
		t.Fatal(err)
	}
	scopes := client.scopes()
	if len(scopes) == 0 {
		t.Fatal("no scoped call was recorded")
	}
	for _, expected := range []string{"authorize", "describe", "revoke"} {
		found := false
		for _, scope := range scopes {
			if scope.operation == expected && scope.group == "sg-east" &&
				scope.region != nil && *scope.region == "us-east-2" &&
				scope.awsProfile != nil && *scope.awsProfile == "team" {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s: no call carried us-east-2/team: %+v", expected, scopes)
		}
	}
	for _, scope := range scopes {
		if scope.region == nil || *scope.region != "us-east-2" || scope.awsProfile == nil || *scope.awsProfile != "team" {
			t.Fatalf("a call lost the record's route: %+v", scopes)
		}
	}
}
