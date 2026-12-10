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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Prefix for Mjolnir-owned EC2 security-group ingress rule descriptions.
const EC2GrantDescriptionPrefix = "mj-move-grant:"

// Format the instance-scoped EC2 ingress rule description.
func GrantDescription(daemonInstanceID string) string {
	return EC2GrantDescriptionPrefix + daemonInstanceID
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
	return Ec2GrantKey{SecurityGroupID: securityGroupID, CidrIP: cidrIP, Port: 22}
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
	return Ec2GrantRoute{RegionField: region, AwsProfileField: awsProfile}
}

func (e *Ec2GrantRoute) Region() (string, bool) {
	if e.RegionField == nil {
		return "", false
	}
	return *e.RegionField, true
}

func (e *Ec2GrantRoute) AwsProfile() (string, bool) {
	if e.AwsProfileField == nil {
		return "", false
	}
	return *e.AwsProfileField, true
}

func (e *Ec2GrantRoute) IsDefault() bool {
	return e.RegionField == nil && e.AwsProfileField == nil
}

// Fill the fields this route lacks from `other`. A field that is already
// set keeps its value, so a later caller cannot reroute the first owner.
func (e *Ec2GrantRoute) FillFrom(other *Ec2GrantRoute) {
	if e.RegionField == nil {
		e.RegionField = copyOptionalString(other.RegionField)
	}
	if e.AwsProfileField == nil {
		e.AwsProfileField = copyOptionalString(other.AwsProfileField)
	}
}

// copyOptionalString is `Option<String>::clone`: a copy that shares nothing.
func copyOptionalString(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// clone is `Ec2GrantRoute::clone`.
func (e Ec2GrantRoute) clone() Ec2GrantRoute {
	return Ec2GrantRoute{RegionField: copyOptionalString(e.RegionField), AwsProfileField: copyOptionalString(e.AwsProfileField)}
}

// A rule to open and the AWS region and profile that own its security group.
type Ec2GrantTarget struct {
	Key   Ec2GrantKey
	Route Ec2GrantRoute
}

// Rust: `Ec2GrantTarget::new`.
func NewEc2GrantTarget(key Ec2GrantKey, route Ec2GrantRoute) Ec2GrantTarget {
	return Ec2GrantTarget{Key: key, Route: route}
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

// clone is `Ec2GrantRecord::clone`: the users set and the route are copied.
func (r Ec2GrantRecord) clone() Ec2GrantRecord {
	r.Users = maps.Clone(r.Users)
	r.Route = r.Route.clone()
	return r
}

// sortedUsers is the record's users in `BTreeSet` order.
func (r *Ec2GrantRecord) sortedUsers() []string {
	users := make([]string, 0, len(r.Users))
	for user := range r.Users {
		users = append(users, user)
	}
	slices.Sort(users)
	return users
}

// addUser is `users.insert(operation_id)`.
func (r *Ec2GrantRecord) addUser(operationID string) {
	if r.Users == nil {
		r.Users = map[string]struct{}{}
	}
	r.Users[operationID] = struct{}{}
}

// One TCP ingress rule returned by AWS `describe-security-groups`.
type Ec2IngressRule struct {
	Port        uint16
	CidrIP      string
	Description *string
}

// Typed AWS EC2 error classification for grant state transitions.
//
//sumtype:decl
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

// Rust's `impl std::error::Error for Ec2ApiError`: the three variants are the
// errors the AWS client returns, so callers recognize them by type.
func (e Ec2ApiErrorDuplicate) Error() string { return Ec2ApiErrorError(e) }
func (e Ec2ApiErrorNotFound) Error() string  { return Ec2ApiErrorError(e) }
func (e Ec2ApiErrorOther) Error() string     { return Ec2ApiErrorError(e) }

// Rust: `Display::fmt` for `Ec2ApiError`.
func Ec2ApiErrorError(self Ec2ApiError) string {
	switch variant := self.(type) {
	case Ec2ApiErrorDuplicate:
		return "InvalidPermission.Duplicate"
	case Ec2ApiErrorNotFound:
		return "InvalidPermission.NotFound"
	case Ec2ApiErrorOther:
		return variant.Value
	}
	panic(fmt.Sprintf("unknown Ec2ApiError variant %T", self))
}

// classifyEc2Error is the `Ec2ApiError` an error returned by an
// [`Ec2SecurityGroupClient`] stands for. Rust's trait can only return the
// three variants; a Go client returns `error`, and anything that is not
// `Duplicate` or `NotFound` is the ambiguous `Other`.
func classifyEc2Error(err error) Ec2ApiError {
	var duplicate Ec2ApiErrorDuplicate
	if errors.As(err, &duplicate) {
		return duplicate
	}
	var notFound Ec2ApiErrorNotFound
	if errors.As(err, &notFound) {
		return notFound
	}
	var other Ec2ApiErrorOther
	if errors.As(err, &other) {
		return other
	}
	return Ec2ApiErrorOther{Value: err.Error()}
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

// ec2GrantTransaction is `Ec2GrantStore::with_transaction<R, F>` with its
// result type: Go interface methods cannot be generic, so the store's
// `any`-typed result is converted back here.
func ec2GrantTransaction[R any](grantStore Ec2GrantStore, f func(map[Ec2GrantKey]Ec2GrantRecord) (R, error)) (R, error) {
	var zero R
	value, err := grantStore.WithTransaction(func(records map[Ec2GrantKey]Ec2GrantRecord) (any, error) {
		result, err := f(records)
		if err != nil {
			return nil, err
		}
		return result, nil
	})
	if err != nil {
		return zero, err
	}
	if value == nil {
		return zero, nil
	}
	return value.(R), nil
}

// ec2GrantInFlightInstall is one `(key, attempt_id)` an installer is running.
type ec2GrantInFlightInstall = struct {
	V0 Ec2GrantKey
	V1 uint64
}

// In-flight AWS work and attempt numbering shared by every
// [`Ec2GrantManager`] over one store.
//
// Rust derives: Debug, Default
type Ec2GrantCoordination struct {
	lastAttemptID    atomic.Uint64
	inFlightInstalls async.Mutex[map[struct {
		V0 Ec2GrantKey
		V1 uint64
	}]struct{}]
	inFlightRevokes async.Mutex[map[Ec2GrantKey]struct{}]
}

// The next attempt number: above every number this process handed out and
// above `persisted_max`, so a restart never reuses a stored generation.
func (e *Ec2GrantCoordination) nextAttemptID(persistedMax uint64) uint64 {
	for {
		last := e.lastAttemptID.Load()
		next := max(last, persistedMax) + 1
		if e.lastAttemptID.CompareAndSwap(last, next) {
			return next
		}
	}
}

// In-memory mutex-backed [`Ec2GrantStore`] for tests and standalone use.
//
// Rust derives: Debug, Default
type InMemoryGrantStore struct {
	records      *async.Mutex[map[Ec2GrantKey]Ec2GrantRecord]
	coordination *Ec2GrantCoordination
}

// Rust: `InMemoryGrantStore::new`.
func NewInMemoryGrantStore() InMemoryGrantStore {
	return InMemoryGrantStore{
		records:      async.NewMutex(map[Ec2GrantKey]Ec2GrantRecord{}),
		coordination: &Ec2GrantCoordination{},
	}
}

func (i *InMemoryGrantStore) Snapshot() map[Ec2GrantKey]Ec2GrantRecord {
	records := i.records.Lock()
	defer i.records.Unlock()
	snapshot := make(map[Ec2GrantKey]Ec2GrantRecord, len(*records))
	for key, record := range *records {
		snapshot[key] = record.clone()
	}
	return snapshot
}

// Rust: `Ec2GrantStore::coordination`.
func (i *InMemoryGrantStore) Coordination() *Ec2GrantCoordination {
	return i.coordination
}

// Rust: `Ec2GrantStore::with_transaction`.
func (i *InMemoryGrantStore) WithTransaction(f func(map[Ec2GrantKey]Ec2GrantRecord) (any, error)) (any, error) {
	records := i.records.Lock()
	defer i.records.Unlock()
	if *records == nil {
		*records = map[Ec2GrantKey]Ec2GrantRecord{}
	}
	return f(*records)
}

// One coordination per daemon database: every Move and reconciler in this
// process that reads the same `ec2_move_grants` table shares it.
func sqliteCoordination() *Ec2GrantCoordination {
	registry := sqliteCoordinationByDataDir.Lock()
	defer sqliteCoordinationByDataDir.Unlock()
	root := core.CurrentDataLayout().Root()
	coordination, ok := (*registry)[root]
	if !ok {
		coordination = &Ec2GrantCoordination{}
		(*registry)[root] = coordination
	}
	return coordination
}

// Nested in `sqlite_coordination` in Rust. Rust's `OnceLock` only defers
// building the map to the first call, which a package variable does at load.
var sqliteCoordinationByDataDir = async.NewMutex(map[string]*Ec2GrantCoordination{})

// SQLite-backed [`Ec2GrantStore`] persisted in the daemon's `ec2_move_grants` table.
//
// Rust derives: Debug, Default, Clone, Copy
type SqliteEc2GrantStore struct{}

// Rust: `SqliteEc2GrantStore::state_to_str`.
func sqliteEc2GrantStoreStateToStr(state Ec2GrantState) string {
	switch state {
	case Ec2GrantStateInstalling:
		return "installing"
	case Ec2GrantStateInstalled:
		return "installed"
	case Ec2GrantStateRemoving:
		return "removing"
	case Ec2GrantStateExternal:
		return "external"
	}
	panic(fmt.Sprintf("unknown Ec2GrantState %q", string(state)))
}

// Rust: `SqliteEc2GrantStore::str_to_state`.
func sqliteEc2GrantStoreStrToState(state string) (Ec2GrantState, error) {
	switch state {
	case "installing":
		return Ec2GrantStateInstalling, nil
	case "installed":
		return Ec2GrantStateInstalled, nil
	case "removing":
		return Ec2GrantStateRemoving, nil
	case "external":
		return Ec2GrantStateExternal, nil
	}
	return "", fmt.Errorf("unknown ec2_move_grants state `%s`", state)
}

// Rust: `Ec2GrantStore::coordination`.
func (s *SqliteEc2GrantStore) Coordination() *Ec2GrantCoordination {
	return sqliteCoordination()
}

// Rust: `Ec2GrantStore::with_transaction`.
//
// The SQLite transaction runs on the database writer's goroutine. `f` runs
// on this one, between the read and the write, so it may itself use the
// database (a startup `is_active` predicate does); the writer waits for it.
// If `f` fails or panics, the writer is told to abort and rolls back.
func (s *SqliteEc2GrantStore) WithTransaction(f func(map[Ec2GrantKey]Ec2GrantRecord) (any, error)) (any, error) {
	toCaller := make(chan map[Ec2GrantKey]Ec2GrantRecord, 1)
	toWriter := make(chan map[Ec2GrantKey]Ec2GrantRecord, 1)
	finished := make(chan error, 1)

	go func() {
		_, err := store.WithEc2MoveGrantsTransaction(func(rows map[store.Ec2MoveGrantKeyRow]*store.Ec2MoveGrantRow) (struct{}, error) {
			records := make(map[Ec2GrantKey]Ec2GrantRecord, len(rows))
			for rowKey, row := range rows {
				key := Ec2GrantKey{SecurityGroupID: rowKey.SecurityGroupID, CidrIP: rowKey.CidrIP, Port: rowKey.Port}
				state, err := sqliteEc2GrantStoreStrToState(row.State)
				if err != nil {
					return struct{}{}, err
				}
				records[key] = Ec2GrantRecord{
					Key:          key,
					State:        state,
					Users:        maps.Clone(row.Users),
					AbsentChecks: row.AbsentChecks,
					AttemptID:    row.AttemptID,
					Route:        NewEc2GrantRoute(copyOptionalString(row.Region), copyOptionalString(row.AwsProfile)),
				}
			}
			toCaller <- records
			updated, ok := <-toWriter
			if !ok {
				return struct{}{}, errors.New("ec2 grant transaction aborted")
			}
			clear(rows)
			for key, record := range updated {
				keyRow := store.Ec2MoveGrantKeyRow{SecurityGroupID: key.SecurityGroupID, CidrIP: key.CidrIP, Port: key.Port}
				rows[keyRow] = &store.Ec2MoveGrantRow{
					Key:          keyRow,
					State:        sqliteEc2GrantStoreStateToStr(record.State),
					Users:        record.Users,
					AbsentChecks: record.AbsentChecks,
					AttemptID:    record.AttemptID,
					Region:       record.Route.RegionField,
					AwsProfile:   record.Route.AwsProfileField,
				}
			}
			return struct{}{}, nil
		})
		finished <- err
		close(toCaller)
	}()

	records, ok := <-toCaller
	if !ok {
		close(toWriter)
		if err := <-finished; err != nil {
			return nil, err
		}
		return nil, errors.New("ec2 grant transaction closed without yielding state")
	}
	aborted := true
	defer func() {
		// `f` panicked: closing `toWriter` aborts and rolls back the
		// transaction, and the writer is released before this unwinds.
		if aborted {
			close(toWriter)
			<-finished //nolint:errcheck // the abort this asked for
		}
	}()
	value, err := f(records)
	aborted = false
	if err != nil {
		// Closing `toWriter` aborts and rolls back the SQLite transaction.
		close(toWriter)
		<-finished //nolint:errcheck // the abort this asked for; err is the cause
		return nil, err
	}
	toWriter <- records
	if err := <-finished; err != nil {
		return nil, err
	}
	return value, nil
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
//
// A failure is one of the [`Ec2ApiError`] values (Duplicate, NotFound, Other),
// returned as the `error`.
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
	return AwsCliEc2Client{Program: "aws"}
}

// IPv4 networks admitting SSH, including wider port ranges and all-protocol rules.
func (a *AwsCliEc2Client) DescribeSSHIngressCidrs(groupID string, region *string, awsProfile *string) ([]string, error) {
	response, err := a.ec2("describe-security-groups", region, awsProfile, map[string]any{"GroupIds": []string{groupID}})
	if err != nil {
		return nil, err
	}
	groups, ok := awsValueArray(jsonField(response, "SecurityGroups"))
	if !ok {
		return nil, Ec2ApiErrorOther{Value: "describe-security-groups omitted SecurityGroups"}
	}
	cidrs := []string{}
	for _, group := range groups {
		permissions, _ := awsValueArray(jsonField(group, "IpPermissions"))
		for _, permission := range permissions {
			protocol, hasProtocol := jsonString(jsonField(permission, "IpProtocol"))
			admits := hasProtocol && protocol == "-1"
			if !admits && hasProtocol && (protocol == "tcp" || protocol == "6") {
				from, fromOK := awsValueInt64(jsonField(permission, "FromPort"))
				to, toOK := awsValueInt64(jsonField(permission, "ToPort"))
				admits = fromOK && from <= 22 && toOK && to >= 22
			}
			if !admits {
				continue
			}
			ranges, _ := awsValueArray(jsonField(permission, "IpRanges"))
			for _, ipRange := range ranges {
				if cidr, ok := jsonString(jsonField(ipRange, "CidrIp")); ok {
					cidrs = append(cidrs, cidr)
				}
			}
		}
	}
	return cidrs, nil
}

func (a *AwsCliEc2Client) ec2(operation string, region *string, awsProfile *string, request any) (any, error) {
	args := []string{"--no-cli-pager", "--output", "json", "--cli-binary-format", "base64"}
	if region == nil {
		region = a.Region
	}
	if region != nil {
		args = append(args, "--region", *region)
	}
	if awsProfile == nil {
		awsProfile = a.AwsProfile
	}
	if awsProfile != nil {
		args = append(args, "--profile", *awsProfile)
	}
	// serde_json's `Value::to_string`: compact JSON. Go writes object keys in
	// sorted order, as serde_json's default map does.
	body, err := json.Marshal(request)
	if err != nil {
		return nil, Ec2ApiErrorOther{Value: fmt.Sprintf("aws ec2 %s: encode request: %v", operation, err)}
	}
	args = append(args, "ec2", operation, "--cli-input-json", string(body))
	output, err := core.RunWithInput(exec.Command(a.Program, args...), nil)
	if err != nil {
		return nil, Ec2ApiErrorOther{Value: fmt.Sprintf("aws ec2 %s: %v", operation, err)}
	}
	if !output.Status.Success() {
		stderr := core.LossyUTF8(output.Stderr)
		var code string
		if _, rest, found := strings.Cut(stderr, "An error occurred ("); found {
			if head, _, found := strings.Cut(rest, ") when calling "); found {
				code = head
			}
		}
		switch code {
		case "InvalidPermission.Duplicate":
			return nil, Ec2ApiErrorDuplicate{}
		case "InvalidPermission.NotFound":
			return nil, Ec2ApiErrorNotFound{}
		}
		stdout := core.LossyUTF8(output.Stdout)
		return nil, Ec2ApiErrorOther{Value: fmt.Sprintf("%s: %s%s",
			client.ExitStatusDisplay(output.Status), strings.TrimSpace(stdout), strings.TrimSpace(stderr))}
	}
	if !slices.ContainsFunc(output.Stdout, func(b byte) bool { return !isASCIIWhitespaceByte(b) }) {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(output.Stdout))
	decoder.UseNumber()
	var response any
	if err := decoder.Decode(&response); err != nil {
		return nil, Ec2ApiErrorOther{Value: fmt.Sprintf("decode AWS CLI JSON response: %v", err)}
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, Ec2ApiErrorOther{Value: "decode AWS CLI JSON response: trailing characters"}
	}
	return response, nil
}

// isASCIIWhitespaceByte is `u8::is_ascii_whitespace`: space, tab, line feed,
// form feed and carriage return (not vertical tab).
func isASCIIWhitespaceByte(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\f', '\r':
		return true
	}
	return false
}

// awsValueAt is `Value::index(usize)`.
func awsValueAt(value any, index int) any {
	array, ok := value.([]any)
	if !ok || index >= len(array) {
		return nil
	}
	return array[index]
}

// awsValueArray is `Value::as_array`.
func awsValueArray(value any) ([]any, bool) {
	array, ok := value.([]any)
	return array, ok
}

// awsValueInt64 is `Value::as_i64`: only an integer number that fits.
func awsValueInt64(value any) (int64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	parsed, err := strconv.ParseInt(number.String(), 10, 64)
	return parsed, err == nil
}

// awsValueUint64 is `Value::as_u64`: only a non-negative integer number.
func awsValueUint64(value any) (uint64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	parsed, err := strconv.ParseUint(number.String(), 10, 64)
	return parsed, err == nil
}

// awsValueIsObject is `Value::is_object`.
func awsValueIsObject(value any) bool {
	_, ok := value.(map[string]any)
	return ok
}

// ec2IngressPermission is the `IpPermissions` entry for one TCP port and CIDR.
func ec2IngressPermission(key *Ec2GrantKey, description *string) map[string]any {
	ipRange := map[string]any{"CidrIp": key.CidrIP}
	if description != nil {
		ipRange["Description"] = *description
	}
	return map[string]any{
		"IpProtocol": "tcp",
		"FromPort":   key.Port,
		"ToPort":     key.Port,
		"IpRanges":   []any{ipRange},
	}
}

// Rust: `Ec2SecurityGroupClient::authorize_ingress`.
func (a *AwsCliEc2Client) AuthorizeIngress(key *Ec2GrantKey, route *Ec2GrantRoute, description string) error {
	_, err := a.ec2("authorize-security-group-ingress", route.RegionField, route.AwsProfileField, map[string]any{
		"GroupId":       key.SecurityGroupID,
		"IpPermissions": []any{ec2IngressPermission(key, &description)},
	})
	return err
}

// Rust: `Ec2SecurityGroupClient::revoke_ingress`.
func (a *AwsCliEc2Client) RevokeIngress(key *Ec2GrantKey, route *Ec2GrantRoute) error {
	_, err := a.ec2("revoke-security-group-ingress", route.RegionField, route.AwsProfileField, map[string]any{
		"GroupId":       key.SecurityGroupID,
		"IpPermissions": []any{ec2IngressPermission(key, nil)},
	})
	return err
}

// Rust: `Ec2SecurityGroupClient::describe_instance`.
func (a *AwsCliEc2Client) DescribeInstance(instanceID string, region *string, awsProfile *string) (Ec2InstanceNetwork, error) {
	response, err := a.ec2("describe-instances", region, awsProfile, map[string]any{"InstanceIds": []string{instanceID}})
	if err != nil {
		return Ec2InstanceNetwork{}, err
	}
	instance := awsValueAt(jsonField(awsValueAt(jsonField(response, "Reservations"), 0), "Instances"), 0)
	if !awsValueIsObject(instance) {
		return Ec2InstanceNetwork{}, Ec2ApiErrorOther{Value: fmt.Sprintf("describe-instances returned no instance %s", instanceID)}
	}
	text := func(value any) *string {
		if text, ok := jsonString(value); ok {
			return &text
		}
		return nil
	}
	network := Ec2InstanceNetwork{
		VpcID:            text(jsonField(instance, "VpcId")),
		PrivateIP:        text(jsonField(instance, "PrivateIpAddress")),
		PublicIP:         text(jsonField(instance, "PublicIpAddress")),
		SecurityGroupIDs: []string{},
	}
	groups, _ := awsValueArray(jsonField(instance, "SecurityGroups"))
	for _, group := range groups {
		if id := text(jsonField(group, "GroupId")); id != nil {
			network.SecurityGroupIDs = append(network.SecurityGroupIDs, *id)
		}
	}
	return network, nil
}

// Rust: `Ec2SecurityGroupClient::describe_ingress_rules`.
func (a *AwsCliEc2Client) DescribeIngressRules(groupID string, region *string, awsProfile *string) ([]Ec2IngressRule, error) {
	response, err := a.ec2("describe-security-groups", region, awsProfile, map[string]any{"GroupIds": []string{groupID}})
	if err != nil {
		return nil, err
	}
	rules := []Ec2IngressRule{}
	groups, ok := awsValueArray(jsonField(response, "SecurityGroups"))
	if !ok {
		return rules, nil
	}
	for _, group := range groups {
		permissions, ok := awsValueArray(jsonField(group, "IpPermissions"))
		if !ok {
			continue
		}
		for _, permission := range permissions {
			if protocol, ok := jsonString(jsonField(permission, "IpProtocol")); !ok || protocol != "tcp" {
				continue
			}
			fromPort, ok := awsValueUint64(jsonField(permission, "FromPort"))
			if !ok {
				continue
			}
			toPort, ok := awsValueUint64(jsonField(permission, "ToPort"))
			if !ok {
				continue
			}
			if fromPort != toPort || fromPort > math.MaxUint16 {
				continue
			}
			ranges, ok := awsValueArray(jsonField(permission, "IpRanges"))
			if !ok {
				continue
			}
			for _, ipRange := range ranges {
				cidrIP, ok := jsonString(jsonField(ipRange, "CidrIp"))
				if !ok {
					continue
				}
				var description *string
				if text, ok := jsonString(jsonField(ipRange, "Description")); ok {
					description = &text
				}
				rules = append(rules, Ec2IngressRule{Port: uint16(fromPort), CidrIP: cidrIP, Description: description})
			}
		}
	}
	return rules, nil
}

// Tuning parameters for backoff waits in [`Ec2GrantManager`].
type Ec2GrantConfig struct {
	Backoff         time.Duration
	MaxWaitAttempts int
}

// Rust: `Default::default` for `Ec2GrantConfig`.
func DefaultEc2GrantConfig() Ec2GrantConfig {
	return Ec2GrantConfig{Backoff: 50 * time.Millisecond, MaxWaitAttempts: 40}
}

// Coordinates transactional shared EC2 security-group ingress grants.
type Ec2GrantManager[S Ec2GrantStore, C Ec2SecurityGroupClient] struct {
	store            S
	client           C
	daemonInstanceID string
	config           Ec2GrantConfig
	// Owned by the store, not the manager; see [`Ec2GrantStore::coordination`].
	coordination *Ec2GrantCoordination
}

type inFlightTokenGuard struct {
	set *async.Mutex[map[struct {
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
	i.set.With(func(set *map[struct {
		V0 Ec2GrantKey
		V1 uint64
	}]struct{}) {
		delete(*set, i.token)
	})
}

type inFlightRevokeGuard struct {
	set *async.Mutex[map[Ec2GrantKey]struct{}]
	key Ec2GrantKey
}

// Rust: `Drop::drop`.
func (i *inFlightRevokeGuard) Drop() {
	i.set.With(func(set *map[Ec2GrantKey]struct{}) {
		delete(*set, i.key)
	})
}

//sumtype:decl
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
	coordination := storeArg.Coordination()
	return Ec2GrantManager[S, C]{
		store:            storeArg,
		client:           clientArg,
		daemonInstanceID: daemonInstanceID,
		config:           config,
		coordination:     coordination,
	}
}

func (e *Ec2GrantManager[S, C]) Store() S {
	return e.store
}

func (e *Ec2GrantManager[S, C]) Client() C {
	return e.client
}

func (e *Ec2GrantManager[S, C]) Description() string {
	return GrantDescription(e.daemonInstanceID)
}

// Acquire a shared EC2 security-group ingress grant for `operation_id`.
//
// The grant's identity is `target.key` alone. If a record for it already
// exists, this operation joins its users and the record keeps its route;
// the caller's route only fills a field the record lacks.
func (e *Ec2GrantManager[S, C]) Acquire(target *Ec2GrantTarget, operationID string) (AcquireOutcome, error) {
	key := target.Key
	attempts := 0
	for {
		// Hold `in_flight_installs` across the store transaction (consistent
		// lock order: `in_flight_installs` -> `store`) so `reconcile_group`
		// can never observe a newly committed `Installing` record without
		// also seeing it in `in_flight_installs`.
		var step acquireStep
		var stepErr error
		e.coordination.inFlightInstalls.With(func(inFlight *map[ec2GrantInFlightInstall]struct{}) {
			step, stepErr = ec2GrantTransaction(e.store, func(records map[Ec2GrantKey]Ec2GrantRecord) (acquireStep, error) {
				record, exists := records[key]
				if !exists {
					attemptID := e.nextAttemptID(records)
					created := Ec2GrantRecord{
						Key:          key,
						State:        Ec2GrantStateInstalling,
						Users:        map[string]struct{}{},
						AbsentChecks: 0,
						AttemptID:    attemptID,
						Route:        target.Route.clone(),
					}
					created.addUser(operationID)
					records[key] = created
					return acquireStepBecomeInstaller{value: attemptID}, nil
				}
				switch record.State {
				case Ec2GrantStateInstalled, Ec2GrantStateExternal:
					record.addUser(operationID)
					record.Route.FillFrom(&target.Route)
					records[key] = record
					return acquireStepGranted{}, nil
				case Ec2GrantStateInstalling:
					record.addUser(operationID)
					record.Route.FillFrom(&target.Route)
					records[key] = record
					return acquireStepWaitForInstaller{}, nil
				default:
					// Do not register while removing; wait until gone.
					return acquireStepWaitForRemoval{}, nil
				}
			})
			if stepErr != nil {
				return
			}
			if installer, ok := step.(acquireStepBecomeInstaller); ok {
				if *inFlight == nil {
					*inFlight = map[ec2GrantInFlightInstall]struct{}{}
				}
				(*inFlight)[ec2GrantInFlightInstall{V0: key, V1: installer.value}] = struct{}{}
			}
		})
		if stepErr != nil {
			return AcquireOutcomeFallbackToDaemonStream, stepErr
		}

		switch step := step.(type) {
		case acquireStepGranted:
			return AcquireOutcomeGranted, nil
		case acquireStepBecomeInstaller:
			guard := inFlightTokenGuard{
				set:   &e.coordination.inFlightInstalls,
				token: ec2GrantInFlightInstall{V0: key, V1: step.value},
			}
			defer guard.Drop()
			return e.runInstaller(target, step.value, operationID)
		case acquireStepWaitForInstaller:
			attempts++
			if attempts > e.config.MaxWaitAttempts {
				// Use atomic `release` so if the installer finished and
				// released before we timed out, we transition `Installed`
				// -> `Removing` and revoke instead of leaking the rule.
				if err := e.Release(&key, operationID); err != nil {
					return AcquireOutcomeFallbackToDaemonStream, err
				}
				return AcquireOutcomeFallbackToDaemonStream, nil
			}
			time.Sleep(e.config.Backoff)
		case acquireStepWaitForRemoval:
			attempts++
			if attempts > e.config.MaxWaitAttempts {
				return AcquireOutcomeFallbackToDaemonStream, nil
			}
			time.Sleep(e.config.Backoff)
		}
	}
}

// A fresh attempt number above every stored and every handed-out one.
func (e *Ec2GrantManager[S, C]) nextAttemptID(records map[Ec2GrantKey]Ec2GrantRecord) uint64 {
	var persisted uint64
	for _, record := range records {
		persisted = max(persisted, record.AttemptID)
	}
	return e.coordination.nextAttemptID(persisted)
}

func (e *Ec2GrantManager[S, C]) runInstaller(target *Ec2GrantTarget, attemptID uint64, operationID string) (AcquireOutcome, error) {
	key := &target.Key
	route := &target.Route
	ourDesc := e.Description()
	err := e.client.AuthorizeIngress(key, route, ourDesc)
	if err == nil {
		return e.finishInstalledOrRevoke(key, attemptID, Ec2GrantStateInstalled)
	}
	switch classifyEc2Error(err).(type) {
	case Ec2ApiErrorDuplicate:
		// Rule already existed; inspect description to distinguish
		// Mjolnir's rule from an external user-managed rule.
		rules, err := e.client.DescribeIngressRules(key.SecurityGroupID, route.RegionField, route.AwsProfileField)
		if err != nil {
			if err := e.unregisterUserOnly(key, operationID); err != nil {
				return AcquireOutcomeFallbackToDaemonStream, err
			}
			return AcquireOutcomeFallbackToDaemonStream, nil
		}
		matching := findMatchingRule(rules, key)
		switch {
		case matching != nil && ec2DescriptionIs(matching.Description, ourDesc):
			return e.finishInstalledOrRevoke(key, attemptID, Ec2GrantStateInstalled)
		case matching != nil:
			return e.finishInstalledOrRevoke(key, attemptID, Ec2GrantStateExternal)
		default:
			// Eventual consistency: AWS reported Duplicate, so a
			// pre-existing user-managed rule may exist. NEVER
			// revoke a rule whose ownership is unknown; release
			// this user, leave `Installing` for reconciliation, and
			// fall back to daemon stream.
			if err := e.unregisterUserOnly(key, operationID); err != nil {
				return AcquireOutcomeFallbackToDaemonStream, err
			}
			return AcquireOutcomeFallbackToDaemonStream, nil
		}
	default:
		// Ambiguous failure: query AWS before changing state.
		rules, err := e.client.DescribeIngressRules(key.SecurityGroupID, route.RegionField, route.AwsProfileField)
		if err != nil {
			// Query itself failed: leave record in `Installing` for
			// background/startup reconciliation, release this user,
			// and fall back to daemon stream.
			if err := e.unregisterUserOnly(key, operationID); err != nil {
				return AcquireOutcomeFallbackToDaemonStream, err
			}
			return AcquireOutcomeFallbackToDaemonStream, nil
		}
		if rule := findMatchingRule(rules, key); rule != nil {
			if ec2DescriptionIs(rule.Description, ourDesc) {
				return e.finishInstalledOrRevoke(key, attemptID, Ec2GrantStateInstalled)
			}
			return e.finishInstalledOrRevoke(key, attemptID, Ec2GrantStateExternal)
		}
		// Absent on first check: move to `Removing` with `absent_checks = 1`
		// and NEVER call `revoke_ingress` without positively observing
		// our own description. Reconciliation will either observe our
		// description later and revoke it, or drop the record on a
		// second separated absent check.
		if err := e.transitionInstallingToRemovingWithoutRevoke(key, attemptID); err != nil {
			return AcquireOutcomeFallbackToDaemonStream, err
		}
		return AcquireOutcomeFallbackToDaemonStream, nil
	}
}

// ec2DescriptionIs is `description.as_deref() == Some(expected)`.
func ec2DescriptionIs(description *string, expected string) bool {
	return description != nil && *description == expected
}

func (e *Ec2GrantManager[S, C]) finishInstalledOrRevoke(key *Ec2GrantKey, attemptID uint64, targetState Ec2GrantState) (AcquireOutcome, error) {
	decision, err := ec2GrantTransaction(e.store, func(records map[Ec2GrantKey]Ec2GrantRecord) (finishInstalledOrRevokeFinishDecision, error) {
		record, ok := records[*key]
		if !ok {
			return finishInstalledOrRevokeFinishDecisionFallback, nil
		}
		if record.State != Ec2GrantStateInstalling || record.AttemptID != attemptID {
			return finishInstalledOrRevokeFinishDecisionFallback, nil
		}
		if len(record.Users) == 0 {
			if targetState == Ec2GrantStateExternal {
				delete(records, *key)
				return finishInstalledOrRevokeFinishDecisionFallback, nil
			}
			record.State = Ec2GrantStateRemoving
			record.AbsentChecks = 0
			records[*key] = record
			return finishInstalledOrRevokeFinishDecisionRevoke, nil
		}
		record.State = targetState
		record.AbsentChecks = 0
		records[*key] = record
		return finishInstalledOrRevokeFinishDecisionGranted, nil
	})
	if err != nil {
		return AcquireOutcomeFallbackToDaemonStream, err
	}
	switch decision {
	case finishInstalledOrRevokeFinishDecisionGranted:
		return AcquireOutcomeGranted, nil
	case finishInstalledOrRevokeFinishDecisionRevoke:
		if _, err := e.revokeConfirmedAndDelete(key, attemptID); err != nil {
			return AcquireOutcomeFallbackToDaemonStream, err
		}
		return AcquireOutcomeFallbackToDaemonStream, nil
	default:
		return AcquireOutcomeFallbackToDaemonStream, nil
	}
}

// Nested in `finish_installed_or_revoke` in Rust.
type finishInstalledOrRevokeFinishDecision int

const (
	finishInstalledOrRevokeFinishDecisionGranted finishInstalledOrRevokeFinishDecision = iota
	finishInstalledOrRevokeFinishDecisionRevoke
	finishInstalledOrRevokeFinishDecisionFallback
)

func (e *Ec2GrantManager[S, C]) transitionInstallingToRemovingWithoutRevoke(key *Ec2GrantKey, attemptID uint64) error {
	_, err := ec2GrantTransaction(e.store, func(records map[Ec2GrantKey]Ec2GrantRecord) (struct{}, error) {
		if record, ok := records[*key]; ok && record.State == Ec2GrantStateInstalling && record.AttemptID == attemptID {
			clear(record.Users)
			record.State = Ec2GrantStateRemoving
			record.AbsentChecks = 1
			records[*key] = record
		}
		return struct{}{}, nil
	})
	return err
}

func (e *Ec2GrantManager[S, C]) unregisterUserOnly(key *Ec2GrantKey, operationID string) error {
	_, err := ec2GrantTransaction(e.store, func(records map[Ec2GrantKey]Ec2GrantRecord) (struct{}, error) {
		if record, ok := records[*key]; ok {
			delete(record.Users, operationID)
		}
		return struct{}{}, nil
	})
	return err
}

// Release `operation_id`'s use of `key`. If it was the last user of a
// Mjolnir-created rule, marks `Removing`, revokes in AWS, and deletes the
// record. Never revokes an `External` rule.
func (e *Ec2GrantManager[S, C]) Release(key *Ec2GrantKey, operationID string) error {
	revokeAttempt, err := ec2GrantTransaction(e.store, func(records map[Ec2GrantKey]Ec2GrantRecord) (*uint64, error) {
		record, ok := records[*key]
		if !ok {
			return nil, nil
		}
		delete(record.Users, operationID)
		if len(record.Users) != 0 {
			return nil, nil
		}
		switch record.State {
		case Ec2GrantStateExternal:
			delete(records, *key)
			return nil, nil
		case Ec2GrantStateInstalled:
			record.State = Ec2GrantStateRemoving
			record.AbsentChecks = 0
			records[*key] = record
			attemptID := record.AttemptID
			return &attemptID, nil
		default:
			return nil, nil
		}
	})
	if err != nil {
		return err
	}
	if revokeAttempt != nil {
		if _, err := e.revokeConfirmedAndDelete(key, *revokeAttempt); err != nil {
			return err
		}
	}
	return nil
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
	claimed := false
	e.coordination.inFlightRevokes.With(func(revokes *map[Ec2GrantKey]struct{}) {
		if *revokes == nil {
			*revokes = map[Ec2GrantKey]struct{}{}
		}
		if _, present := (*revokes)[*key]; !present {
			(*revokes)[*key] = struct{}{}
			claimed = true
		}
	})
	if !claimed {
		return false, nil
	}
	guard := inFlightRevokeGuard{set: &e.coordination.inFlightRevokes, key: *key}
	defer guard.Drop()

	// Re-verify under the store transaction BEFORE any AWS call that this
	// key is still in `Removing` for `expected_attempt_id`. Because `acquire`
	// waits while `Removing`, no newer generation can start until we finish.
	route, err := ec2GrantTransaction(e.store, func(records map[Ec2GrantKey]Ec2GrantRecord) (*Ec2GrantRoute, error) {
		record, ok := records[*key]
		if !ok || record.State != Ec2GrantStateRemoving || record.AttemptID != expectedAttemptID {
			return nil, nil
		}
		route := record.Route.clone()
		return &route, nil
	})
	if err != nil {
		return false, err
	}
	if route == nil {
		return false, nil
	}

	ourDesc := e.Description()
	rules, err := e.client.DescribeIngressRules(key.SecurityGroupID, route.RegionField, route.AwsProfileField)
	if err != nil {
		return false, fmt.Errorf("describe EC2 security group %s before revoke: %s", key.SecurityGroupID, ec2ErrorText(err))
	}
	matching := findMatchingRule(rules, key)
	ownedByUs := matching != nil && ec2DescriptionIs(matching.Description, ourDesc)
	if !ownedByUs {
		// Confirm absence across two separated checks before dropping,
		// only if the stored record still matches `expected_attempt_id`.
		if err := e.noteAbsentCheck(key, expectedAttemptID); err != nil {
			return false, err
		}
		return false, nil
	}

	err = e.client.RevokeIngress(key, route)
	if err == nil {
		_, err := ec2GrantTransaction(e.store, func(records map[Ec2GrantKey]Ec2GrantRecord) (struct{}, error) {
			if record, ok := records[*key]; ok && record.AttemptID == expectedAttemptID {
				delete(records, *key)
			}
			return struct{}{}, nil
		})
		if err != nil {
			return false, err
		}
		return true, nil
	}
	switch classifyEc2Error(err).(type) {
	case Ec2ApiErrorNotFound:
		if err := e.noteAbsentCheck(key, expectedAttemptID); err != nil {
			return false, err
		}
		return false, nil
	default:
		return false, fmt.Errorf("revoke EC2 ingress rule %s:%d/%s failed: %s",
			key.SecurityGroupID, key.Port, key.CidrIP, ec2ErrorText(err))
	}
}

// noteAbsentCheck records one more check that found the rule absent, and drops
// the record on the second, only if it is still the same generation.
func (e *Ec2GrantManager[S, C]) noteAbsentCheck(key *Ec2GrantKey, expectedAttemptID uint64) error {
	_, err := ec2GrantTransaction(e.store, func(records map[Ec2GrantKey]Ec2GrantRecord) (struct{}, error) {
		if record, ok := records[*key]; ok && record.AttemptID == expectedAttemptID {
			record.AbsentChecks = saturatingAddU32(record.AbsentChecks, 1)
			if record.AbsentChecks >= 2 {
				delete(records, *key)
			} else {
				records[*key] = record
			}
		}
		return struct{}{}, nil
	})
	return err
}

// saturatingAddU32 is `u32::saturating_add`.
func saturatingAddU32(value uint32, addend uint32) uint32 {
	if value > math.MaxUint32-addend {
		return math.MaxUint32
	}
	return value + addend
}

// ec2ErrorText is the `Display` of an AWS client error.
func ec2ErrorText(err error) string {
	return Ec2ApiErrorError(classifyEc2Error(err))
}

// Live reconciliation for `group_id`.
//
// Never prunes registered users against an external snapshot (so a
// concurrently acquired Move user can never be pruned). Only cleans up
// zero-user records, advances orphaned `Installing`/`Removing` records,
// and claims/revokes AWS rules carrying this daemon instance's description
// (`mj-move-grant:<daemon_instance_id>`) that have no live users.
func (e *Ec2GrantManager[S, C]) ReconcileGroup(groupID string, route *Ec2GrantRoute) (ReconcileReport, error) {
	return e.reconcileGroupInner(groupID, route, nil)
}

// Startup reconciliation for `group_id`.
//
// Must run before live Move admission (or with a store-backed `is_active`
// predicate evaluated inside `with_transaction`). Prunes any recorded
// users for which `is_active(op_id)` returns `false`, then reconciles
// orphaned AWS rules and `Installing`/`Removing` records.
func (e *Ec2GrantManager[S, C]) ReconcileGroupStartup(groupID string, route *Ec2GrantRoute, isActive func(string) bool) (ReconcileReport, error) {
	return e.reconcileGroupInner(groupID, route, isActive)
}

// ec2RevokeCandidate is one `(key, attempt_id)` to revoke.
type ec2RevokeCandidate = struct {
	V0 Ec2GrantKey
	V1 uint64
}

// sortedGroupKeys is the keys of `group_id`'s records in `BTreeMap` order.
func sortedGroupKeys(records map[Ec2GrantKey]Ec2GrantRecord, groupID string) []Ec2GrantKey {
	keys := []Ec2GrantKey{}
	for key := range records {
		if key.SecurityGroupID == groupID {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, ec2GrantKeyCompare)
	return keys
}

func (e *Ec2GrantManager[S, C]) reconcileGroupInner(groupID string, route *Ec2GrantRoute, startupIsActive func(string) bool) (ReconcileReport, error) {
	var report ReconcileReport
	ourDesc := e.Description()

	// 1. On startup reconciliation, prune inactive users inside the store
	// transaction; on live reconciliation, never prune registered users.
	// Always snapshot which `Installing` attempts existed BEFORE `describe`.
	keysToRevoke := []ec2RevokeCandidate{}
	preDescribeInstalling := map[Ec2GrantKey]uint64{}
	_, err := ec2GrantTransaction(e.store, func(records map[Ec2GrantKey]Ec2GrantRecord) (struct{}, error) {
		for _, key := range sortedGroupKeys(records, groupID) {
			record := records[key]
			record.Route.FillFrom(route)
			if startupIsActive != nil {
				for _, operationID := range record.sortedUsers() {
					if !startupIsActive(operationID) {
						delete(record.Users, operationID)
					}
				}
			}
			if record.State == Ec2GrantStateInstalling {
				preDescribeInstalling[key] = record.AttemptID
			}
			removeRecord := false
			if len(record.Users) == 0 {
				switch record.State {
				case Ec2GrantStateExternal:
					removeRecord = true
				case Ec2GrantStateInstalled:
					record.State = Ec2GrantStateRemoving
					record.AbsentChecks = 0
					keysToRevoke = append(keysToRevoke, ec2RevokeCandidate{V0: key, V1: record.AttemptID})
				case Ec2GrantStateInstalling, Ec2GrantStateRemoving:
				}
			}
			records[key] = record
			if removeRecord {
				delete(records, key)
				report.DroppedRecords++
			}
		}
		return struct{}{}, nil
	})
	if err != nil {
		return ReconcileReport{}, err
	}

	// 2. Query AWS for current rules in `group_id`.
	awsRules, err := e.client.DescribeIngressRules(groupID, route.RegionField, route.AwsProfileField)
	if err != nil {
		return ReconcileReport{}, fmt.Errorf("describe EC2 security group %s: %s", groupID, ec2ErrorText(err))
	}

	ourAwsKeySet := map[Ec2GrantKey]struct{}{}
	for _, rule := range awsRules {
		if ec2DescriptionIs(rule.Description, ourDesc) {
			ourAwsKeySet[Ec2GrantKey{SecurityGroupID: groupID, CidrIP: rule.CidrIP, Port: rule.Port}] = struct{}{}
		}
	}
	ourAwsKeys := make([]Ec2GrantKey, 0, len(ourAwsKeySet))
	for key := range ourAwsKeySet {
		ourAwsKeys = append(ourAwsKeys, key)
	}
	slices.SortFunc(ourAwsKeys, ec2GrantKeyCompare)

	// 3. Reconcile recorded `Installing` / `Removing` and orphaned AWS rules
	// in one transaction while holding `in_flight_installs` (same lock order
	// as `acquire`: `in_flight_installs` -> `store`).
	revokeCandidates := map[ec2RevokeCandidate]struct{}{}
	for _, candidate := range keysToRevoke {
		revokeCandidates[candidate] = struct{}{}
	}
	var transactionErr error
	e.coordination.inFlightInstalls.With(func(inFlight *map[ec2GrantInFlightInstall]struct{}) {
		_, transactionErr = ec2GrantTransaction(e.store, func(records map[Ec2GrantKey]Ec2GrantRecord) (struct{}, error) {
			// Claim any AWS rule with our description that has no live user record.
			for _, key := range ourAwsKeys {
				record, exists := records[key]
				switch {
				case !exists:
					attemptID := e.nextAttemptID(records)
					records[key] = Ec2GrantRecord{
						Key:          key,
						State:        Ec2GrantStateRemoving,
						Users:        map[string]struct{}{},
						AbsentChecks: 0,
						AttemptID:    attemptID,
						Route:        route.clone(),
					}
					revokeCandidates[ec2RevokeCandidate{V0: key, V1: attemptID}] = struct{}{}
				case len(record.Users) == 0:
					record.State = Ec2GrantStateRemoving
					record.AbsentChecks = 0
					records[key] = record
					revokeCandidates[ec2RevokeCandidate{V0: key, V1: record.AttemptID}] = struct{}{}
				}
			}

			// Advance recorded `Installing` and `Removing` records.
			for _, key := range sortedGroupKeys(records, groupID) {
				_, present := ourAwsKeySet[key]
				dropNow := false
				record, exists := records[key]
				if exists {
					switch record.State {
					case Ec2GrantStateInstalling:
						// Never clobber an `Installing` attempt that is
						// still actively running in this daemon, or that
						// was acquired after `describe_ingress_rules` began.
						if _, running := (*inFlight)[ec2GrantInFlightInstall{V0: key, V1: record.AttemptID}]; running {
							continue
						}
						if attemptID, seen := preDescribeInstalling[key]; !seen || attemptID != record.AttemptID {
							continue
						}
						if present {
							if len(record.Users) == 0 {
								record.State = Ec2GrantStateRemoving
								record.AbsentChecks = 0
								revokeCandidates[ec2RevokeCandidate{V0: key, V1: record.AttemptID}] = struct{}{}
							} else {
								record.State = Ec2GrantStateInstalled
								record.AbsentChecks = 0
								report.ResolvedInstalled++
							}
						} else {
							record.State = Ec2GrantStateRemoving
							record.AbsentChecks = 1
							report.RemainingPending++
						}
					case Ec2GrantStateRemoving:
						revokeInFlight := false
						e.coordination.inFlightRevokes.With(func(revokes *map[Ec2GrantKey]struct{}) {
							_, revokeInFlight = (*revokes)[key]
						})
						switch {
						case revokeInFlight:
							// Keep the Removing reservation intact until
							// the active revoke completes so a concurrent
							// acquire cannot adopt the rule mid-revoke.
							report.RemainingPending++
						case present:
							record.AbsentChecks = 0
							revokeCandidates[ec2RevokeCandidate{V0: key, V1: record.AttemptID}] = struct{}{}
						default:
							record.AbsentChecks = saturatingAddU32(record.AbsentChecks, 1)
							if record.AbsentChecks >= 2 {
								dropNow = true
							} else {
								report.RemainingPending++
							}
						}
					case Ec2GrantStateInstalled, Ec2GrantStateExternal:
					}
					records[key] = record
				}
				if dropNow {
					delete(records, key)
					report.DroppedRecords++
				}
			}
			return struct{}{}, nil
		})
	})
	if transactionErr != nil {
		return ReconcileReport{}, transactionErr
	}

	// 4. Execute revokes outside the transaction, serialized per `(key, attempt_id)`.
	candidates := make([]ec2RevokeCandidate, 0, len(revokeCandidates))
	for candidate := range revokeCandidates {
		candidates = append(candidates, candidate)
	}
	slices.SortFunc(candidates, func(a, b ec2RevokeCandidate) int {
		if order := ec2GrantKeyCompare(a.V0, b.V0); order != 0 {
			return order
		}
		switch {
		case a.V1 < b.V1:
			return -1
		case a.V1 > b.V1:
			return 1
		}
		return 0
	})
	for _, candidate := range candidates {
		revoked, err := e.revokeConfirmedAndDelete(&candidate.V0, candidate.V1)
		if err != nil {
			return ReconcileReport{}, err
		}
		if revoked {
			report.RevokedRules++
		}
	}

	return report, nil
}

func findMatchingRule(rules []Ec2IngressRule, key *Ec2GrantKey) *Ec2IngressRule {
	for index := range rules {
		if rules[index].Port == key.Port && rules[index].CidrIP == key.CidrIP {
			return &rules[index]
		}
	}
	return nil
}
