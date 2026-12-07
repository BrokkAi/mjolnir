// Port of mj-controller/src/controller/move_session/transport/ec2_grant.rs.

// Transactional shared EC2 security-group ingress grant state machine.
//
// AWS rejects duplicate security-group ingress rules, so concurrent Moves
// between the same hosts share one ingress rule. Because a SQLite transaction
// cannot roll back an AWS API call, every AWS call happens between two
// committed state transitions (`Installing` -> `Installed` -> `Removing`), and
// pre-existing non-Mjolnir rules are recorded as `External` and never revoked.

package controller

import (
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Prefix for Mjolnir-owned EC2 security-group ingress rule descriptions.
const EC2GrantDescriptionPrefix = "mj-move-grant:"

// Format the instance-scoped EC2 ingress rule description.
func GrantDescription(daemonInstanceID string) string {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs grant_description")
}

// Unique key for a shared TCP ingress rule on an EC2 security group. It is
// exactly the durable primary key `(security_group_id, cidr_ip, port)`, so one
// rule has one record and one set of users however it was reached.
//
// Rust derives: Debug, Clone, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize, Deserialize
type Ec2GrantKey struct {
	SecurityGroupID string `json:"security_group_id"`
	CidrIP          string `json:"cidr_ip"`
	Port            uint16 `json:"port"`
}

// Rust: `Ec2GrantKey::ssh`.
func Ec2GrantKeySSH(securityGroupID string, cidrIP string) Ec2GrantKey {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantKey::ssh")
}

// Where to reach the AWS API for a security group: routing metadata that
// belongs to the record, never to its identity. `None` uses the client's
// default region or profile.
//
// Rust derives: Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize
type Ec2GrantRoute struct {
	RegionField     *string `json:"region"`      // serde(default)
	AwsProfileField *string `json:"aws_profile"` // serde(default)
}

// Rust: `Ec2GrantRoute::new`.
func NewEc2GrantRoute(region *string, awsProfile *string) Ec2GrantRoute {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantRoute::new")
}

func (e *Ec2GrantRoute) Region() (string, bool) {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantRoute::region")
}

func (e *Ec2GrantRoute) AwsProfile() (string, bool) {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantRoute::aws_profile")
}

func (e *Ec2GrantRoute) IsDefault() bool {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantRoute::is_default")
}

// Fill the fields this route lacks from `other`. A field that is already
// set keeps its value, so a later caller cannot reroute the first owner.
func (e *Ec2GrantRoute) FillFrom(other *Ec2GrantRoute) {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantRoute::fill_from")
}

// A rule to open and the AWS region and profile that own its security group.
type Ec2GrantTarget struct {
	Key   Ec2GrantKey
	Route Ec2GrantRoute
}

// Rust: `Ec2GrantTarget::new`.
func NewEc2GrantTarget(key Ec2GrantKey, route Ec2GrantRoute) Ec2GrantTarget {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantTarget::new")
}

// Durable lifecycle state of a shared EC2 security-group ingress grant.
//
// Rust: #[serde(rename_all = "snake_case")]
type Ec2GrantState string

const (
	Ec2GrantStateInstalling Ec2GrantState = "installing"
	Ec2GrantStateInstalled  Ec2GrantState = "installed"
	Ec2GrantStateRemoving   Ec2GrantState = "removing"
	Ec2GrantStateExternal   Ec2GrantState = "external"
)

// Durable record for one shared EC2 security-group ingress grant.
//
// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type Ec2GrantRecord struct {
	Key   Ec2GrantKey         `json:"key"`
	State Ec2GrantState       `json:"state"`
	Users map[string]struct{} `json:"users"`
	// Number of consecutive separated AWS `describe` checks that reported the
	// rule absent while in `Removing`. A record is dropped only once this
	// reaches 2 (or after a revoke succeeds).
	AbsentChecks uint32 `json:"absent_checks"` // serde(default)
	// Monotonic generation identifying the install attempt so reconciliation
	// never transitions a newly-acquired `Installing` record against a stale
	// pre-acquire AWS `describe` snapshot.
	AttemptID uint64 `json:"attempt_id"` // serde(default)
	// Where AWS calls for this rule go. Shared by every user of the record.
	Route Ec2GrantRoute `json:"route"` // serde(default)
}

// One TCP ingress rule returned by AWS `describe-security-groups`.
type Ec2IngressRule struct {
	Port        uint16
	CidrIP      string
	Description *string
}

// Typed AWS EC2 error classification for grant state transitions.
type Ec2ApiError interface{ isEc2ApiError() }

// AWS returned `InvalidPermission.Duplicate`.
type Ec2ApiErrorDuplicate struct{}

// AWS returned `InvalidPermission.NotFound` on revoke.
type Ec2ApiErrorNotFound struct{}

// Any other or ambiguous failure (timeout, lost response, transient 5xx).
type Ec2ApiErrorOther struct {
	Value string
}

func (Ec2ApiErrorDuplicate) isEc2ApiError() {}
func (Ec2ApiErrorNotFound) isEc2ApiError()  {}
func (Ec2ApiErrorOther) isEc2ApiError()     {}

// Rust: `Display::fmt` for `Ec2ApiError`.
func Ec2ApiErrorError(self Ec2ApiError) string {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2ApiError::fmt")
}

// Outcome of attempting to acquire a shared EC2 security-group grant.
type AcquireOutcome int

const (
	// The ingress rule is ready (`Installed` or `External`) and this operation
	// is registered as a user. Caller must call `release` on every exit path.
	AcquireOutcomeGranted AcquireOutcome = iota
	// Another move is still installing or AWS could not be queried within the
	// wait budget; this operation's registration has been released so the
	// caller should fall back to `TransferRoute::DaemonStream`.
	AcquireOutcomeFallbackToDaemonStream
)

// Summary of one `reconcile_group` pass.
//
// Rust derives: Debug, Clone, Default, PartialEq, Eq
type ReconcileReport struct {
	RevokedRules      int
	DroppedRecords    int
	ResolvedInstalled int
	RemainingPending  int
}

// Transactional persistence abstraction for EC2 grant records.
//
// Slice 5D plugs SQLite persistence into this trait; tests use
// [`InMemoryGrantStore`].
type Ec2GrantStore interface {
	// The one owner of in-flight work for this store. Every manager over the
	// same durable records must share it, or a reconciler built beside a live
	// Move cannot see that Move's pending AWS call.
	Coordination() *Ec2GrantCoordination
	WithTransaction(f func(map[Ec2GrantKey]Ec2GrantRecord) (any, error)) (any, error)
}

// In-flight AWS work and attempt numbering shared by every
// [`Ec2GrantManager`] over one store.
//
// Rust derives: Debug, Default
type Ec2GrantCoordination struct {
	lastAttemptID    atomic.Uint64
	inFlightInstalls Mutex[map[struct {
		V0 Ec2GrantKey
		V1 uint64
	}]struct{}]
	inFlightRevokes Mutex[map[Ec2GrantKey]struct{}]
}

// The next attempt number: above every number this process handed out and
// above `persisted_max`, so a restart never reuses a stored generation.
func (e *Ec2GrantCoordination) nextAttemptID(persistedMax uint64) uint64 {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantCoordination::next_attempt_id")
}

// In-memory mutex-backed [`Ec2GrantStore`] for tests and standalone use.
//
// Rust derives: Debug, Default
type InMemoryGrantStore struct {
	records      Mutex[map[Ec2GrantKey]Ec2GrantRecord]
	coordination *Ec2GrantCoordination
}

// Rust: `InMemoryGrantStore::new`.
func NewInMemoryGrantStore() InMemoryGrantStore {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs InMemoryGrantStore::new")
}

func (i *InMemoryGrantStore) Snapshot() map[Ec2GrantKey]Ec2GrantRecord {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs InMemoryGrantStore::snapshot")
}

// Rust: `Ec2GrantStore::coordination`.
func (i *InMemoryGrantStore) Coordination() *Ec2GrantCoordination {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs InMemoryGrantStore::coordination")
}

// Rust: `Ec2GrantStore::with_transaction`.
func (i *InMemoryGrantStore) WithTransaction(f func(map[Ec2GrantKey]Ec2GrantRecord) (any, error)) (any, error) {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs InMemoryGrantStore::with_transaction")
}

// One coordination per daemon database: every Move and reconciler in this
// process that reads the same `ec2_move_grants` table shares it.
func sqliteCoordination() *Ec2GrantCoordination {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs sqlite_coordination")
}

// Nested in `sqlite_coordination` in Rust.
// unported value: OnceLock::new()
var sqliteCoordinationBYDATADIR sessionruntime.OnceLock[Mutex[map[string]*Ec2GrantCoordination]]

// SQLite-backed [`Ec2GrantStore`] persisted in the daemon's `ec2_move_grants` table.
//
// Rust derives: Debug, Default, Clone, Copy
type SqliteEc2GrantStore struct{}

// Rust: `SqliteEc2GrantStore::state_to_str`.
func sqliteEc2GrantStoreStateToStr(state Ec2GrantState) string {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs SqliteEc2GrantStore::state_to_str")
}

// Rust: `SqliteEc2GrantStore::str_to_state`.
func sqliteEc2GrantStoreStrToState(state string) (Ec2GrantState, error) {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs SqliteEc2GrantStore::str_to_state")
}

// Rust: `Ec2GrantStore::coordination`.
func (s *SqliteEc2GrantStore) Coordination() *Ec2GrantCoordination {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs SqliteEc2GrantStore::coordination")
}

// Rust: `Ec2GrantStore::with_transaction`.
func (s *SqliteEc2GrantStore) WithTransaction(f func(map[Ec2GrantKey]Ec2GrantRecord) (any, error)) (any, error) {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs SqliteEc2GrantStore::with_transaction")
}

// Network placement of one EC2 instance from `describe-instances`.
//
// Rust derives: Debug, Clone, Default, PartialEq, Eq
type Ec2InstanceNetwork struct {
	VpcID            *string
	PrivateIP        *string
	PublicIP         *string
	SecurityGroupIDs []string
}

// Abstraction over AWS EC2 API calls. Every call carries the region and AWS
// CLI profile of the resource; `None` falls back to the client's default.
type Ec2SecurityGroupClient interface {
	// Authorize `key.port` from `key.cidr_ip` on `key.security_group_id`.
	AuthorizeIngress(key *Ec2GrantKey, route *Ec2GrantRoute, description string) error
	RevokeIngress(key *Ec2GrantKey, route *Ec2GrantRoute) error
	DescribeIngressRules(groupID string, region *string, awsProfile *string) ([]Ec2IngressRule, error)
	DescribeInstance(instanceID string, region *string, awsProfile *string) (Ec2InstanceNetwork, error)
}

// Real AWS CLI implementation patterned after `mj-cli/src/ec2.rs:295-345, 1145`.
type AwsCliEc2Client struct {
	Program    string
	Region     *string
	AwsProfile *string
}

// Rust: `Default::default` for `AwsCliEc2Client`.
func DefaultAwsCliEc2Client() AwsCliEc2Client {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs AwsCliEc2Client::default")
}

// IPv4 networks admitting SSH, including wider port ranges and all-protocol rules.
func (a *AwsCliEc2Client) DescribeSSHIngressCidrs(groupID string, region *string, awsProfile *string) ([]string, error) {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs AwsCliEc2Client::describe_ssh_ingress_cidrs")
}

func (a *AwsCliEc2Client) ec2(operation string, region *string, awsProfile *string, request any) (any, error) {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs AwsCliEc2Client::ec2")
}

// Rust: `Ec2SecurityGroupClient::authorize_ingress`.
func (a *AwsCliEc2Client) AuthorizeIngress(key *Ec2GrantKey, route *Ec2GrantRoute, description string) error {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs AwsCliEc2Client::authorize_ingress")
}

// Rust: `Ec2SecurityGroupClient::revoke_ingress`.
func (a *AwsCliEc2Client) RevokeIngress(key *Ec2GrantKey, route *Ec2GrantRoute) error {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs AwsCliEc2Client::revoke_ingress")
}

// Rust: `Ec2SecurityGroupClient::describe_instance`.
func (a *AwsCliEc2Client) DescribeInstance(instanceID string, region *string, awsProfile *string) (Ec2InstanceNetwork, error) {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs AwsCliEc2Client::describe_instance")
}

// Rust: `Ec2SecurityGroupClient::describe_ingress_rules`.
func (a *AwsCliEc2Client) DescribeIngressRules(groupID string, region *string, awsProfile *string) ([]Ec2IngressRule, error) {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs AwsCliEc2Client::describe_ingress_rules")
}

// Tuning parameters for backoff waits in [`Ec2GrantManager`].
type Ec2GrantConfig struct {
	Backoff         time.Duration
	MaxWaitAttempts int
}

// Rust: `Default::default` for `Ec2GrantConfig`.
func DefaultEc2GrantConfig() Ec2GrantConfig {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantConfig::default")
}

// Coordinates transactional shared EC2 security-group ingress grants.
type Ec2GrantManager[S any, C any] struct {
	store            S
	client           C
	daemonInstanceID string
	config           Ec2GrantConfig
	// Owned by the store, not the manager; see [`Ec2GrantStore::coordination`].
	coordination *Ec2GrantCoordination
}

type inFlightTokenGuard struct {
	set *Mutex[map[struct {
		V0 Ec2GrantKey
		V1 uint64
	}]struct{}]
	token struct {
		V0 Ec2GrantKey
		V1 uint64
	}
}

// Rust: `Drop::drop`.
func (i *inFlightTokenGuard) Drop() {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs InFlightTokenGuard::drop")
}

type inFlightRevokeGuard struct {
	set *Mutex[map[Ec2GrantKey]struct{}]
	key Ec2GrantKey
}

// Rust: `Drop::drop`.
func (i *inFlightRevokeGuard) Drop() {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs InFlightRevokeGuard::drop")
}

type acquireStep interface{ isAcquireStep() }

type acquireStepGranted struct{}

type acquireStepBecomeInstaller struct {
	value uint64
}

type acquireStepWaitForInstaller struct{}

type acquireStepWaitForRemoval struct{}

func (acquireStepGranted) isAcquireStep()          {}
func (acquireStepBecomeInstaller) isAcquireStep()  {}
func (acquireStepWaitForInstaller) isAcquireStep() {}
func (acquireStepWaitForRemoval) isAcquireStep()   {}

// Rust: `Ec2GrantManager::new`.
func NewEc2GrantManager[S Ec2GrantStore, C Ec2SecurityGroupClient](storeArg S, clientArg C, daemonInstanceID string, config Ec2GrantConfig) Ec2GrantManager[S, C] {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantManager::new")
}

func (e *Ec2GrantManager[S, C]) Store() S {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantManager::store")
}

func (e *Ec2GrantManager[S, C]) Client() C {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantManager::client")
}

func (e *Ec2GrantManager[S, C]) Description() string {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantManager::description")
}

// Acquire a shared EC2 security-group ingress grant for `operation_id`.
//
// The grant's identity is `target.key` alone. If a record for it already
// exists, this operation joins its users and the record keeps its route;
// the caller's route only fills a field the record lacks.
func (e *Ec2GrantManager[S, C]) Acquire(target *Ec2GrantTarget, operationID string) (AcquireOutcome, error) {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantManager::acquire")
}

// A fresh attempt number above every stored and every handed-out one.
func (e *Ec2GrantManager[S, C]) nextAttemptID(records map[Ec2GrantKey]Ec2GrantRecord) uint64 {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantManager::next_attempt_id")
}

func (e *Ec2GrantManager[S, C]) runInstaller(target *Ec2GrantTarget, attemptID uint64, operationID string) (AcquireOutcome, error) {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantManager::run_installer")
}

func (e *Ec2GrantManager[S, C]) finishInstalledOrRevoke(key *Ec2GrantKey, attemptID uint64, targetState Ec2GrantState) (AcquireOutcome, error) {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantManager::finish_installed_or_revoke")
}

// Nested in `finish_installed_or_revoke` in Rust.
type finishInstalledOrRevokeFinishDecision int

const (
	finishInstalledOrRevokeFinishDecisionGranted finishInstalledOrRevokeFinishDecision = iota
	finishInstalledOrRevokeFinishDecisionRevoke
	finishInstalledOrRevokeFinishDecisionFallback
)

func (e *Ec2GrantManager[S, C]) transitionInstallingToRemovingWithoutRevoke(key *Ec2GrantKey, attemptID uint64) error {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantManager::transition_installing_to_removing_without_revoke")
}

func (e *Ec2GrantManager[S, C]) unregisterUserOnly(key *Ec2GrantKey, operationID string) error {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantManager::unregister_user_only")
}

// Release `operation_id`'s use of `key`. If it was the last user of a
// Mjolnir-created rule, marks `Removing`, revokes in AWS, and deletes the
// record. Never revokes an `External` rule.
func (e *Ec2GrantManager[S, C]) Release(key *Ec2GrantKey, operationID string) error {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantManager::release")
}

// Revoke `(key, expected_attempt_id)` ONLY after `describe_ingress_rules`
// positively confirms a rule carrying this daemon instance's description
// (`mj-move-grant:<id>`). Serialized per `(key, expected_attempt_id)` via
// `in_flight_revokes` so a concurrent reconciler never issues a duplicate
// revoke or deletes a re-acquired record with a newer `attempt_id`.
//
// Returns `Ok(true)` if this call executed a revoke, `Ok(false)` if
// skipped because another task is already revoking this generation or the
// rule was not owned by us.
func (e *Ec2GrantManager[S, C]) revokeConfirmedAndDelete(key *Ec2GrantKey, expectedAttemptID uint64) (bool, error) {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantManager::revoke_confirmed_and_delete")
}

// Live reconciliation for `group_id`.
//
// Never prunes registered users against an external snapshot (so a
// concurrently acquired Move user can never be pruned). Only cleans up
// zero-user records, advances orphaned `Installing`/`Removing` records,
// and claims/revokes AWS rules carrying this daemon instance's description
// (`mj-move-grant:<daemon_instance_id>`) that have no live users.
func (e *Ec2GrantManager[S, C]) ReconcileGroup(groupID string, route *Ec2GrantRoute) (ReconcileReport, error) {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantManager::reconcile_group")
}

// Startup reconciliation for `group_id`.
//
// Must run before live Move admission (or with a store-backed `is_active`
// predicate evaluated inside `with_transaction`). Prunes any recorded
// users for which `is_active(op_id)` returns `false`, then reconciles
// orphaned AWS rules and `Installing`/`Removing` records.
func (e *Ec2GrantManager[S, C]) ReconcileGroupStartup(groupID string, route *Ec2GrantRoute, isActive func(string) bool) (ReconcileReport, error) {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantManager::reconcile_group_startup")
}

func (e *Ec2GrantManager[S, C]) reconcileGroupInner(groupID string, route *Ec2GrantRoute, startupIsActive func(string) bool) (ReconcileReport, error) {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs Ec2GrantManager::reconcile_group_inner")
}

func findMatchingRule(rules []Ec2IngressRule, key *Ec2GrantKey) *Ec2IngressRule {
	panic("unported: mj-controller/src/controller/move_session/transport/ec2_grant.rs find_matching_rule")
}
