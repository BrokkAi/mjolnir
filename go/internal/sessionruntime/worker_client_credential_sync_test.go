// Port of the `#[cfg(test)]` modules of mj-session-runtime/src/worker_client/credential_sync.rs
// (`retired_tests`, `host_bare_ownership_tests` and `delivery_registration_tests`).

package sessionruntime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

func TestCredentialPrefetchKeepsSiblingStepsAfterOneFramedRejection(t *testing.T) {
	for _, rejectSkills := range []bool{false, true} {
		home := t.TempDir()
		target := SkillsSyncTarget(home)
		target.SkipsLoginFileSync = true
		target.SyncGithubToken = true
		target.SkillsScope = core.SkillsScopeIsolated
		skills := CollectCanonicalSkills(&target)
		archive, err := skills.forFormat(core.SkillsArchiveFormatGzip, target.SkillsScope)
		if err != nil {
			t.Fatal(err)
		}
		expected := archive.State()
		canonical := &SessionCanonical{
			Login:        async.Result[*CanonicalLogin]{Err: errors.New("no login file")},
			Skills:       skills,
			Github:       GithubSyncKnown{},
			SlopcopLogin: HostSlopcopLoginSignedOut{},
		}
		controller, worker := net.Pipe()
		client := duplexRelayClient(controller, SessionID)
		peer := make(chan error, 1)
		go func() {
			defer worker.Close()
			peer <- func() error {
				reader := bufio.NewReader(worker)
				var requests []core.RelayRequestEnvelope
				// No responses until the whole prefetch is on the wire.
				for range 3 {
					request, err := readRequestFrame(reader)
					if err != nil {
						return err
					}
					requests = append(requests, request)
				}
				var methods []string
				for _, request := range requests {
					methods = append(methods, core.RelayRequestMethodName(request.Request))
				}
				if !slices.Equal(methods, []string{"skills_state", "github_token_state", "slopcop_login_state"}) {
					return errors.New("unexpected prefetch: " + joinForTest(methods))
				}
				for _, request := range requests {
					var body core.RelayResponseBody
					switch request.Request.(type) {
					case core.RelayRequestSkillsState:
						if rejectSkills {
							body = core.RelayError(core.RelayErrorCodeInternal, "skills failed", false, nil)
						} else {
							body = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadSkillsState{Present: expected.Present, Fingerprint: expected.Fingerprint}}
						}
					case core.RelayRequestGithubTokenState:
						body = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadGithubTokenState{}}
					case core.RelayRequestSlopcopLoginState:
						body = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadCredentialState{}}
					default:
						return errors.New("unreachable request")
					}
					if err := writeResponseFrame(worker, core.RelayResponseEnvelope{
						RequestID: request.RequestID, ProtocolVersion: request.ProtocolVersion, Body: body,
					}); err != nil {
						return err
					}
				}
				return nil
			}()
		}()
		sync, err := ReconcileOn(context.Background(), client, &target, canonical)
		if err != nil {
			t.Fatal(err)
		}
		if len(sync.Actions) != 0 {
			t.Fatalf("actions: %v", sync.Actions)
		}
		wantFailures := 0
		if rejectSkills {
			wantFailures = 1
		}
		if len(sync.Failures) != wantFailures {
			t.Fatalf("failures: %v", sync.Failures)
		}
		if rejectSkills && sync.Failures[0].Step != core.SyncStepSkills {
			t.Fatalf("failed step: %v", sync.Failures[0].Step)
		}
		if client.abandoned != nil {
			t.Fatalf("the connection was abandoned: %s", *client.abandoned)
		}
		if err := <-peer; err != nil {
			t.Fatal(err)
		}
		client.Close()
	}
}

func joinForTest(items []string) string {
	text := ""
	for index, item := range items {
		if index > 0 {
			text += ", "
		}
		text += item
	}
	return text
}

func authorize(login core.RetiredLoginSnapshot) core.PendingRetiredLogin {
	return core.PendingRetiredLogin{
		OperationID:     login.ID,
		SourceProfileID: login.ProfileID,
		HarnessKind:     login.Harness,
		StoreID:         login.StoreID,
	}
}

// retiredLoginPeer is a recorded relay peer: it exercises the wire client and
// the canonical store and locks.
const retiredLoginPeer = `
import json, sys, os
path, protocol = sys.argv[1], int(sys.argv[2])
for line in sys.stdin:
    req = json.loads(line)
    method = req['request']['method']
    if method == 'hello':
        payload = {'type':'hello','data':{'negotiated':protocol,'relay_version':'retired-login-fixture','session_id':'retired-test'}}
    elif method == 'read_retired_logins':
        with open(path) as f: logins = json.load(f)
        after = req['request'].get('params', {}).get('after')
        logins = sorted([login for login in logins if after is None or login['id'] > after], key=lambda login:login['id'])
        page, charged = [], 0
        for login in logins:
            size = len(__import__('base64').b64decode(login['bytes']))
            if page and charged + size > 2 * 1024 * 1024: break
            page.append(login)
            charged += size
        payload = {'type':'retired_logins','data':{'logins':page,'has_more':len(page) < len(logins),'deferred':os.path.exists(path + '.deferred')}}
    elif method == 'credential_state':
        worker = path + '.worker'
        data = open(worker, 'rb').read() if os.path.exists(worker) else None
        payload = {'type':'credential_state','data':{'present':data is not None,'fingerprint':__import__('hashlib').sha256(data).hexdigest() if data else '', 'freshness_epoch_ms':None}}
    elif method == 'install_credentials':
        data = __import__('base64').b64decode(req['request']['params']['data'])
        with open(path + '.worker', 'wb') as f: f.write(data)
        payload = {'type':'credential_state','data':{'present':True,'fingerprint':__import__('hashlib').sha256(data).hexdigest(),'freshness_epoch_ms':None}}
    elif method == 'ack_retired_login':
        with open(path) as f: logins = json.load(f)
        import hashlib, base64
        replacement = path + '.replace-on-ack'
        if os.path.exists(replacement):
            with open(replacement) as f: logins = json.load(f)
            with open(path, 'w') as f: json.dump(logins, f)
            os.remove(replacement)
        params = req['request']['params']
        for login in logins:
            if login['id'] == params['id'] and hashlib.sha256(base64.b64decode(login['bytes'])).hexdigest() != params['fingerprint']:
                print(json.dumps({'request_id':req['request_id'],'protocol_version':protocol,'result':'error','error':{'code':'invalid_state','message':'retired login receipt changed before acknowledgement'}}), flush=True)
                break
        else:
            logins = [login for login in logins if login['id'] != params['id']]
            with open(path, 'w') as f: json.dump(logins, f)
            print(json.dumps({'request_id':req['request_id'],'protocol_version':protocol,'result':'ok','payload':{'type':'retired_login_acknowledged'}}), flush=True)
        continue
        with open(path, 'w') as f: json.dump(logins, f)
        payload = {'type':'retired_login_acknowledged'}
    else:
        raise AssertionError(method)
    response = json.dumps({'request_id':req['request_id'],'protocol_version':protocol,'result':'ok','payload':payload})
    assert len(response.encode()) < 8 * 1024 * 1024
    print(response, flush=True)
`

// retiredLoginAuthority is the daemon's Move authority as the retired login
// tests need it (Rust's `Authority`).
type retiredLoginAuthority struct {
	profile core.HarnessProfile
	mu      sync.Mutex
	pending map[string]core.PendingRetiredLogin
	active  bool
}

func newRetiredLoginAuthority(profile core.HarnessProfile, active bool, logins ...core.PendingRetiredLogin) *retiredLoginAuthority {
	pending := map[string]core.PendingRetiredLogin{}
	for _, login := range logins {
		pending[login.OperationID] = login
	}
	return &retiredLoginAuthority{profile: profile, pending: pending, active: active}
}

func (a *retiredLoginAuthority) pendingCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.pending)
}

func (a *retiredLoginAuthority) CredentialProfile(string) (*core.HarnessProfile, bool) {
	profile := a.profile
	return &profile, true
}

func (a *retiredLoginAuthority) PendingRetiredLogins(string) ([]core.PendingRetiredLogin, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ids := make([]string, 0, len(a.pending))
	for id := range a.pending {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	pending := make([]core.PendingRetiredLogin, 0, len(ids))
	for _, id := range ids {
		pending = append(pending, a.pending[id])
	}
	return pending, nil
}

func (a *retiredLoginAuthority) ClearPendingRetiredLogin(_ string, id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.pending, id)
	return nil
}

func (a *retiredLoginAuthority) RetiredLoginMoveActive(string, string) (bool, error) {
	return a.active, nil
}

func (a *retiredLoginAuthority) CredentialTargets() *async.WatchCell[[]core.CredentialSyncTarget] {
	panic("unreachable")
}

func (a *retiredLoginAuthority) CredentialSessionIDs() core.SnapshotMap[string, core.SessionRecord] {
	panic("unreachable")
}

func (a *retiredLoginAuthority) CredentialSessionEnded(string) bool { panic("unreachable") }

func (a *retiredLoginAuthority) CredentialProfileSourceIsCurrent(*core.CredentialSyncTarget) bool {
	return true
}

func (a *retiredLoginAuthority) CredentialTargetIsCurrent(*core.CredentialSyncTarget) (bool, error) {
	panic("unreachable")
}

func (a *retiredLoginAuthority) CredentialSyncSkips(string, bool, *string, func(string) bool) []CredentialSyncSkip {
	panic("unreachable")
}

func drainAuthorized(t *testing.T, client *RelayClient, authority *retiredLoginAuthority) (map[string]struct{}, error) {
	t.Helper()
	pending, err := authority.PendingRetiredLogins("session")
	if err != nil {
		t.Fatal(err)
	}
	return DrainRetiredLogins(context.Background(), client, core.SshHostOsPosix, pending,
		authority.CredentialProfile,
		func(id string) error { return authority.ClearPendingRetiredLogin("session", id) },
		func(id string) (bool, error) {
			active, err := authority.RetiredLoginMoveActive("session", id)
			return !active, err
		})
}

func retiredLoginReceipt() core.RetiredLoginSnapshot {
	return core.RetiredLoginSnapshot{
		ID:                "move",
		ProfileID:         "source",
		Harness:           core.HarnessKindCodex,
		StoreID:           "store",
		LoginRelativePath: "auth.json",
		Bytes:             []byte(`{"tokens":{"refresh_token":"grant"},"last_refresh":"2026-11-25T00:00:00Z"}`),
	}
}

func retiredLoginPeerSpec(path string, protocol string) *core.CommandSpec {
	spec := core.NewCommandSpec(core.TestPython(), []string{"-c", retiredLoginPeer, path, protocol})
	return &spec
}

// readReceipts is what the peer's receipt list holds now.
func readReceipts(t *testing.T, client *RelayClient) []core.RetiredLoginSnapshot {
	t.Helper()
	logins, _, _, err := client.ReadRetiredLoginsAfter(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return logins
}

func writeReceipts(t *testing.T, path string, logins ...core.RetiredLoginSnapshot) {
	t.Helper()
	encoded, err := core.SerdeJSON(append([]core.RetiredLoginSnapshot{}, logins...))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encoded, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCredentialSyncAuthorizesEveryReceiptIdentityFieldBeforeAdoption(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	home := filepath.Join(root, "canonical")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	old := []byte(`{"tokens":{"refresh_token":"grant"},"last_refresh":"2026-11-24T00:00:00Z"}`)
	path := filepath.Join(root, "receipts.json")
	login := retiredLoginReceipt()
	authority := newRetiredLoginAuthority(core.NewHarnessProfile(core.HarnessKindCodex, home), false, authorize(login))
	client, err := ConnectRelayClient(ctx, retiredLoginPeerSpec(path, "93"), "retired-test")
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"profile", "operation", "harness", "store"} {
		if err := os.WriteFile(filepath.Join(home, "auth.json"), old, 0o644); err != nil {
			t.Fatal(err)
		}
		forged := login
		switch field {
		case "profile":
			forged.ProfileID = "victim-profile"
		case "operation":
			forged.ID = "unrelated-operation"
		case "harness":
			forged.Harness = core.HarnessKindKimi
		case "store":
			forged.StoreID = "other-store"
		}
		// Keep the legitimate Move active: no absent-record pruning.
		writeReceipts(t, path, forged)
		_, err := DrainRetiredLogins(ctx, client, core.SshHostOsPosix, []core.PendingRetiredLogin{authorize(login)},
			func(string) (*core.HarnessProfile, bool) { panic("forged receipt reached canonical store") },
			func(string) error { panic("forged receipt acknowledged or active authority pruned") },
			func(string) (bool, error) { return false, nil })
		if err == nil {
			t.Fatalf("%s: the forged receipt was accepted", field)
		}
		current, readErr := os.ReadFile(filepath.Join(home, "auth.json"))
		if readErr != nil {
			t.Fatal(readErr)
		}
		requireEqual(t, old, current, field)
		requireEqual(t, []core.RetiredLoginSnapshot{forged}, readReceipts(t, client), field)
	}
	writeReceipts(t, path, login)
	adopted, err := drainAuthorized(t, client, authority)
	if err != nil {
		t.Fatal(err)
	}
	requireEqual(t, map[string]struct{}{"source": {}}, adopted, "adopted profiles")
	if authority.pendingCount() != 0 {
		t.Fatal("the authority still holds a pending receipt")
	}
	current, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	requireEqual(t, login.Bytes, current, "adopted login")
	// An empty authority skips the RPC even when the worker cannot list.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := drainAuthorized(t, client, authority); err != nil {
		t.Fatal(err)
	}
	if err := client.Detach(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCredentialSyncDeferredAndActiveMovesRetainAbsentAuthority(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "receipts.json")
	if err := os.WriteFile(path, []byte("[]"), 0o644); err != nil {
		t.Fatal(err)
	}
	login := retiredLoginReceipt()
	authority := newRetiredLoginAuthority(core.NewHarnessProfile(core.HarnessKindCodex, root), true, authorize(login))
	client, err := ConnectRelayClient(ctx, retiredLoginPeerSpec(path, "93"), "retired-test")
	if err != nil {
		t.Fatal(err)
	}
	// Rust's `path.with_extension("json.deferred")` on `receipts.json`.
	deferred := filepath.Join(root, "receipts.json.deferred")
	if err := os.WriteFile(deferred, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	drain := func() {
		t.Helper()
		if _, err := drainAuthorized(t, client, authority); err != nil {
			t.Fatal(err)
		}
	}
	drain()
	if authority.pendingCount() != 1 {
		t.Fatalf("pending: %d", authority.pendingCount())
	}
	authority.active = false
	drain()
	if authority.pendingCount() != 1 {
		t.Fatal("even settled Moves retain authority during deferred scans")
	}
	if err := os.Remove(deferred); err != nil {
		t.Fatal(err)
	}
	authority.active = true
	drain()
	if authority.pendingCount() != 1 {
		t.Fatalf("pending: %d", authority.pendingCount())
	}
	authority.active = false
	drain()
	if authority.pendingCount() != 0 {
		t.Fatalf("pending: %d", authority.pendingCount())
	}
	if err := client.Detach(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCredentialSyncStaleAckRetainsReplacedReceiptAndAuthority(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "receipts.json")
	original := retiredLoginReceipt()
	login := original
	login.Bytes = []byte(`{"tokens":{"refresh_token":"grant"},"last_refresh":"2026-11-26T00:00:00Z"}`)
	writeReceipts(t, path, original)
	writeReceipts(t, filepath.Join(root, "receipts.json.replace-on-ack"), login)
	authority := newRetiredLoginAuthority(core.NewHarnessProfile(core.HarnessKindCodex, root), false, authorize(login))
	client, err := ConnectRelayClient(ctx, retiredLoginPeerSpec(path, "93"), "retired-test")
	if err != nil {
		t.Fatal(err)
	}
	adopted, err := drainAuthorized(t, client, authority)
	if err == nil {
		t.Fatal("a stale acknowledgement was accepted")
	}
	if _, ok := adopted["source"]; !ok {
		t.Fatal("adoption survives a later ack error")
	}
	requireEqual(t, []core.RetiredLoginSnapshot{login}, readReceipts(t, client), "receipts")
	if authority.pendingCount() != 1 {
		t.Fatalf("pending: %d", authority.pendingCount())
	}
	if _, err := drainAuthorized(t, client, authority); err != nil {
		t.Fatal(err)
	}
	if authority.pendingCount() != 0 {
		t.Fatalf("pending: %d", authority.pendingCount())
	}
	if err := client.Detach(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCredentialSyncFullRefreshesOwnerAfterRetiredAdoptionBeforePush(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	home := filepath.Join(root, "canonical")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	old := []byte(`{"tokens":{"refresh_token":"grant"},"last_refresh":"2026-11-24T00:00:00Z"}`)
	if err := os.WriteFile(filepath.Join(home, "auth.json"), old, 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "receipts.json")
	login := retiredLoginReceipt()
	writeReceipts(t, path, login)
	authority := newRetiredLoginAuthority(core.NewHarnessProfile(core.HarnessKindCodex, home), false, authorize(login))
	target := SkillsSyncTarget(home)
	target.Harness = core.HarnessKindCodex
	target.ProfileID = "source"
	owner := NewProfileLogin(nil, &DeliveryRegistry{})
	owner.Refresh(ctx, nil, &target, false)
	canonical := ReadSessionCanonical(&target, failedCanonicalSkills("no skills in this fixture"), GithubSyncKnown{}, PassLoginShared{Profile: owner})
	if canonical.Login.Err != nil {
		t.Fatal(canonical.Login.Err)
	}
	requireEqual(t, old, canonical.Login.Value.Bytes, "the owner's login before adoption")
	client, err := ConnectRelayClient(ctx, retiredLoginPeerSpec(path, "93"), "retired-test")
	if err != nil {
		t.Fatal(err)
	}
	sync, err := runWork(ctx, client, &target, SyncWorkFull{Canonical: canonical}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(sync.Actions, core.CredentialSyncActionPushed) {
		t.Fatalf("no push: %v", sync.Failures)
	}
	worker, err := os.ReadFile(filepath.Join(root, "receipts.json.worker"))
	if err != nil {
		t.Fatal(err)
	}
	// The session's copy omits the refresh token the profile adopted.
	requireEqual(t, core.CredentialCopyForHarness(core.HarnessKindCodex, login.Bytes), worker, "the worker's login")
	held, err := owner.forTarget(&target)
	if err != nil {
		t.Fatal(err)
	}
	requireEqual(t, login.Bytes, held.Bytes, "the owner's login")
	if err := client.Detach(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCredentialSyncRetiredBacklogAdoptsLaterPagesDespiteAnEarlierFailure(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	badHome := filepath.Join(root, "bad")
	goodHome := filepath.Join(root, "good")
	if err := os.MkdirAll(filepath.Join(badHome, "auth.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(goodHome, 0o755); err != nil {
		t.Fatal(err)
	}
	bytes, err := core.SerdeJSON(map[string]any{
		"tokens":       map[string]any{"refresh_token": "grant"},
		"last_refresh": "2026-11-25T00:00:00Z",
		"padding":      string(slices.Repeat([]byte("x"), 800000)),
	})
	if err != nil {
		t.Fatal(err)
	}
	var logins []core.RetiredLoginSnapshot
	for _, id := range []string{"a", "b", "c", "d"} {
		profile := "good"
		if id == "a" {
			profile = "bad"
		}
		logins = append(logins, core.RetiredLoginSnapshot{
			ID:                id,
			ProfileID:         profile,
			Harness:           core.HarnessKindCodex,
			StoreID:           "store",
			LoginRelativePath: "auth.json",
			Bytes:             slices.Clone(bytes),
		})
	}
	receipts := filepath.Join(root, "receipts.json")
	writeReceipts(t, receipts, logins...)
	client, err := ConnectRelayClient(ctx, retiredLoginPeerSpec(receipts, "93"), "retired-test")
	if err != nil {
		t.Fatal(err)
	}
	first, more, _, err := client.ReadRetiredLoginsAfter(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 2 || !more {
		t.Fatalf("first page: %d logins, more %v", len(first), more)
	}
	after := "b"
	second, more, _, err := client.ReadRetiredLoginsAfter(ctx, &after)
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 2 || more {
		t.Fatalf("second page: %d logins, more %v", len(second), more)
	}
	var pending []core.PendingRetiredLogin
	for _, login := range logins {
		pending = append(pending, authorize(login))
	}
	_, err = DrainRetiredLogins(ctx, client, core.SshHostOsPosix, pending,
		func(id string) (*core.HarnessProfile, bool) {
			home := goodHome
			if id == "bad" {
				home = badHome
			}
			profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
			return &profile, true
		},
		func(string) error { return nil },
		func(string) (bool, error) { return true, nil })
	if err == nil {
		t.Fatal("the failing adoption was not reported")
	}
	adopted, err := os.ReadFile(filepath.Join(goodHome, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	requireEqual(t, bytes, adopted, "adopted login")
	requireEqual(t, []core.RetiredLoginSnapshot{logins[0]}, readReceipts(t, client), "receipts")
	if err := client.Detach(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCredentialSyncRetiredGrantsRetryFailedAdoptionAndAckOnlyAfterInstall(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	for _, kind := range []core.HarnessKind{
		core.HarnessKindCodex, core.HarnessKindKimi, core.HarnessKindGrok,
		core.HarnessKindMuse, core.HarnessKindAntigravity, core.HarnessKindClaude,
	} {
		if kind == core.HarnessKindClaude && runtime.GOOS == "darwin" {
			continue
		}
		home := filepath.Join(root, kind.ID())
		if err := os.MkdirAll(home, 0o755); err != nil {
			t.Fatal(err)
		}
		marker := core.HarnessAuthenticationMarker(kind, home)
		if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
			t.Fatal(err)
		}
		// A directory at the canonical file makes adoption fail visibly.
		if err := os.Mkdir(marker, 0o755); err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		switch kind {
		case core.HarnessKindCodex:
			body = map[string]any{"tokens": map[string]any{"refresh_token": "grant"}, "last_refresh": "2026-11-25T00:00:00Z"}
		case core.HarnessKindKimi:
			body = map[string]any{"expires_at": int64(1795564800)}
		case core.HarnessKindGrok:
			body = map[string]any{"issuer::id": map[string]any{"expires_at": "2026-11-25T00:00:00Z"}}
		case core.HarnessKindMuse:
			body = map[string]any{"providers": map[string]any{"meta": map[string]any{"expires_at": int64(1795564800)}}}
		case core.HarnessKindAntigravity:
			body = map[string]any{"token": map[string]any{"expiry": "2026-11-25T00:00:00Z"}}
		case core.HarnessKindClaude:
			body = map[string]any{"claudeAiOauth": map[string]any{"expiresAt": int64(1795564800000), "refreshToken": "grant"}}
		default:
			t.Fatalf("unexpected harness %s", kind.ID())
		}
		body["padding"] = string(slices.Repeat([]byte("x"), 70000))
		bytes, err := core.SerdeJSON(body)
		if err != nil {
			t.Fatal(err)
		}
		login := core.RetiredLoginSnapshot{
			ID:                "move",
			ProfileID:         "source-profile",
			Harness:           kind,
			StoreID:           "store",
			LoginRelativePath: kind.CredentialFileName(),
			Bytes:             slices.Clone(bytes),
		}
		receipts := filepath.Join(home, "receipts.json")
		writeReceipts(t, receipts, login)
		client, err := ConnectRelayClient(ctx, retiredLoginPeerSpec(receipts, "93"), "retired-test")
		if err != nil {
			t.Fatal(err)
		}
		profile := core.NewHarnessProfile(kind, home)
		drain := func() error {
			_, err := DrainRetiredLogins(ctx, client, core.SshHostOsPosix, []core.PendingRetiredLogin{authorize(login)},
				func(string) (*core.HarnessProfile, bool) { return &profile, true },
				func(string) error { return nil },
				func(string) (bool, error) { return true, nil })
			return err
		}
		readMarker := func() []byte {
			t.Helper()
			current, err := os.ReadFile(marker)
			if err != nil {
				t.Fatal(err)
			}
			return current
		}
		if drain() == nil {
			t.Fatalf("%s: adoption into a directory succeeded", kind.ID())
		}
		requireEqual(t, []core.RetiredLoginSnapshot{login}, readReceipts(t, client), kind.ID())
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
		if kind == core.HarnessKindClaude {
			// Only a Windows host reads this name, so a session there never
			// used the login; the drains below take it from a POSIX host.
			profile.Environment = core.EnvironmentFromMap(map[string]string{"Claude_Code_Use_Bedrock": "1"})
			if _, err := AdoptCopiedLogin(ctx, &profile, core.SshHostOsWindows, login.Bytes); err == nil {
				t.Fatal("a Windows host's Bedrock session adopted a login")
			}
		}
		if err := drain(); err != nil {
			t.Fatalf("%s: %v", kind.ID(), err)
		}
		requireEqual(t, bytes, readMarker(), kind.ID())
		if got := readReceipts(t, client); len(got) != 0 {
			t.Fatalf("%s: receipts left: %v", kind.ID(), got)
		}
		// A lost ack can replay installation without changing canonical bytes.
		writeReceipts(t, receipts, login)
		if err := drain(); err != nil {
			t.Fatalf("%s: %v", kind.ID(), err)
		}
		requireEqual(t, bytes, readMarker(), kind.ID())
		// Equal timestamps do not order distinct rotating grants either.
		tied := login
		var rotated map[string]any
		if err := json.Unmarshal(bytes, &rotated); err != nil {
			t.Fatal(err)
		}
		switch kind {
		case core.HarnessKindCodex:
			rotated["tokens"] = map[string]any{"refresh_token": "rotated"}
		case core.HarnessKindKimi:
			rotated["refresh_token"] = "rotated"
		case core.HarnessKindGrok:
			rotated["issuer::id"].(map[string]any)["refresh_token"] = "rotated"
		case core.HarnessKindMuse:
			rotated["providers"].(map[string]any)["meta"].(map[string]any)["refresh_token"] = "rotated"
		case core.HarnessKindAntigravity:
			rotated["token"].(map[string]any)["refresh_token"] = "rotated"
		case core.HarnessKindClaude:
			rotated["claudeAiOauth"].(map[string]any)["refreshToken"] = "rotated"
		default:
			t.Fatalf("unexpected harness %s", kind.ID())
		}
		tied.Bytes, err = core.SerdeJSON(rotated)
		if err != nil {
			t.Fatal(err)
		}
		tiedFreshness := core.CredentialSnapshotOf(kind, tied.Bytes).FreshnessEpochMs
		bytesFreshness := core.CredentialSnapshotOf(kind, bytes).FreshnessEpochMs
		requireEqual(t, bytesFreshness, tiedFreshness, kind.ID()+" freshness")
		writeReceipts(t, receipts, tied)
		if drain() == nil {
			t.Fatalf("%s: a tied grant replaced the canonical login", kind.ID())
		}
		requireEqual(t, []core.RetiredLoginSnapshot{tied}, readReceipts(t, client), kind.ID())
		requireEqual(t, bytes, readMarker(), kind.ID())
		// Unknown, unequal grants have no safe discard ordering.
		ambiguous := login
		unknownCanonical := []byte(`{"refresh_token":"unknown-old"}`)
		ambiguous.Bytes = []byte(`{"refresh_token":"unknown-new"}`)
		if kind == core.HarnessKindClaude {
			ambiguous.Bytes = []byte(`{"claudeAiOauth":{"refreshToken":"unknown-new"}}`)
			unknownCanonical = []byte(`{"claudeAiOauth":{"refreshToken":"unknown-old"}}`)
		}
		if err := os.WriteFile(marker, unknownCanonical, 0o644); err != nil {
			t.Fatal(err)
		}
		writeReceipts(t, receipts, ambiguous)
		if drain() == nil {
			t.Fatalf("%s: an unordered grant replaced the canonical login", kind.ID())
		}
		requireEqual(t, []core.RetiredLoginSnapshot{ambiguous}, readReceipts(t, client), kind.ID())
		requireEqual(t, unknownCanonical, readMarker(), kind.ID())
		if err := os.WriteFile(marker, bytes, 0o644); err != nil {
			t.Fatal(err)
		}
		writeReceipts(t, receipts, login)
		if _, err := DrainRetiredLogins(ctx, client, core.SshHostOsPosix, []core.PendingRetiredLogin{authorize(login)},
			func(string) (*core.HarnessProfile, bool) { return nil, false },
			func(string) error { return nil },
			func(string) (bool, error) { return true, nil }); err != nil {
			t.Fatalf("%s: %v", kind.ID(), err)
		}
		if got := readReceipts(t, client); len(got) != 0 {
			t.Fatalf("%s: receipts left: %v", kind.ID(), got)
		}
		requireEqual(t, bytes, readMarker(), kind.ID())
		if err := client.Detach(ctx); err != nil {
			t.Fatal(err)
		}
		// Pre-93 workers must never receive an unknown retired-login RPC.
		old, err := ConnectRelayClient(ctx, retiredLoginPeerSpec(receipts, "92"), "retired-test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DrainRetiredLogins(ctx, old, core.SshHostOsPosix, []core.PendingRetiredLogin{authorize(login)},
			func(string) (*core.HarnessProfile, bool) { panic("old worker has no snapshots") },
			func(string) error { panic("old worker cannot prove absence") },
			func(string) (bool, error) { return true, nil }); err != nil {
			t.Fatalf("%s: %v", kind.ID(), err)
		}
		if err := old.Detach(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

const remoteSessionID = "0123456789abcdef0123456789abcdef"

func remoteSession() core.SessionRecord {
	session := store.CheckpointTestSession(remoteSessionID)
	session.Target = core.TargetLocatorSshHostBare{Host: "source", DataRoot: "/remote"}
	runtimeSettings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	runtimeSettings.Kind = "ssh-host-bare"
	runtimeSettings.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: "source"}}
	session.TargetRuntime = &runtimeSettings
	return session
}

// waitIdle waits for the session's ownership probe to finish.
func waitIdle(t *testing.T, wakes *CredentialWakes, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		wakes.mu.Lock()
		entry, ok := wakes.profiles[id]
		idle := !ok || entry.inFlight == nil
		wakes.mu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("probe completed")
		}
		time.Sleep(time.Millisecond)
	}
}

func nextProbeDeadline(t *testing.T, wakes *CredentialWakes) time.Time {
	t.Helper()
	wakes.mu.Lock()
	defer wakes.mu.Unlock()
	next := wakes.profiles[remoteSessionID].nextProbeAt
	if next == nil {
		t.Fatal("no next probe time")
	}
	return *next
}

// waitProfileUpdate waits for the next published change of an ownership
// observation.
func waitProfileUpdate(t *testing.T, updates *async.WatchReceiver[uint64]) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := updates.Changed(ctx); err != nil {
		t.Fatal(err)
	}
}

func waitProbesFinished(t *testing.T, wakes *CredentialWakes, description string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for wakes.probes.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatal(description)
		}
		time.Sleep(time.Millisecond)
	}
}

type ownershipVerdict struct {
	ownership workerlaunch.StagedProfileOwnership
	known     bool
}

func verdictOf(ownership workerlaunch.StagedProfileOwnership) func() (workerlaunch.StagedProfileOwnership, bool) {
	return func() (workerlaunch.StagedProfileOwnership, bool) { return ownership, true }
}

func unknownVerdict() (workerlaunch.StagedProfileOwnership, bool) { return 0, false }

func requireVerdict(t *testing.T, want ownershipVerdict, ownership workerlaunch.StagedProfileOwnership, known bool, description string) {
	t.Helper()
	if want.known != known || (known && want.ownership != ownership) {
		t.Fatalf("%s: want %+v, got %v, %v", description, want, ownership, known)
	}
}

// A stalled probe must not block other worker targets.
func TestOwnershipProbeIsCachedAndReconnectDiscardsInflightResult(t *testing.T) {
	wakes := NewCredentialWakes()
	updates := wakes.SubscribeProfileUpdates()
	config := core.DefaultConfig()
	remote := remoteSession()
	backendLocator := wakes.profileBackend(&remote, &config)
	if backendLocator == nil {
		t.Fatal("no profile backend")
	}
	backend := *backendLocator
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "profile"), 0o755); err != nil {
		t.Fatal(err)
	}
	healthy := store.CheckpointTestSession("healthy")
	healthy.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	var state core.StateState
	state.Sessions.Insert(remote.ID, remote)
	state.Sessions.Insert(healthy.ID, healthy)
	started := make(chan struct{})
	release := make(chan struct{})
	var count int
	var countMu sync.Mutex
	ownership, known := wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, false, time.Now(), func() (workerlaunch.StagedProfileOwnership, bool) {
		countMu.Lock()
		count++
		countMu.Unlock()
		close(started)
		<-release
		return workerlaunch.StagedProfileOwnedSharedLogin, true
	})
	requireVerdict(t, ownershipVerdict{}, ownership, known, "the first probe has no verdict yet")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the probe never started")
	}
	for range 2 {
		staged := StagedCredentialSessionsWithCache(context.Background(), &config, &state, wakes, false)
		if got, ok := staged["healthy"]; !ok || got != workerlaunch.StagedProfileOwned {
			t.Fatalf("healthy: %v, %v", got, ok)
		}
		if _, ok := staged[remoteSessionID]; ok {
			t.Fatal("the remote session is not staged yet")
		}
	}
	probeHolders := wakes.probes.Load()
	duplicateRelease := make(chan struct{})
	ownership, known = wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, false, time.Now(), func() (workerlaunch.StagedProfileOwnership, bool) {
		<-duplicateRelease
		return workerlaunch.StagedProfileOwned, true
	})
	requireVerdict(t, ownershipVerdict{}, ownership, known, "a duplicate probe has no verdict")
	if wakes.probes.Load() != probeHolders {
		t.Fatal("duplicate probe spawned")
	}
	close(duplicateRelease)
	countMu.Lock()
	if count != 1 {
		t.Fatalf("probes run: %d", count)
	}
	countMu.Unlock()
	close(release)
	waitProfileUpdate(t, updates)
	staged := StagedCredentialSessionsWithCache(context.Background(), &config, &state, wakes, false)
	if got, ok := staged[remoteSessionID]; !ok || got != workerlaunch.StagedProfileOwnedSharedLogin {
		t.Fatalf("remote: %v, %v", got, ok)
	}
	if wakes.ProfileIsCurrent(&remote, &config, false) {
		t.Fatal("a shared login is not current for a target that writes login files")
	}
	if !wakes.ProfileIsCurrent(&remote, &config, true) {
		t.Fatal("a shared login is current for a target that skips login files")
	}

	started = make(chan struct{})
	release = make(chan struct{})
	due := nextProbeDeadline(t, wakes)
	ownership, known = wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, true, due.Add(-time.Nanosecond), func() (workerlaunch.StagedProfileOwnership, bool) {
		panic("reprobed before backoff")
	})
	requireVerdict(t, ownershipVerdict{workerlaunch.StagedProfileOwnedSharedLogin, true}, ownership, known, "before the backoff")
	ownership, known = wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, true, due, func() (workerlaunch.StagedProfileOwnership, bool) {
		close(started)
		<-release
		return workerlaunch.StagedProfileOwned, true
	})
	requireVerdict(t, ownershipVerdict{workerlaunch.StagedProfileOwnedSharedLogin, true}, ownership, known, "at the backoff")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the reprobe never started")
	}
	ownership, known = wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, true, due, func() (workerlaunch.StagedProfileOwnership, bool) {
		panic("duplicate probe")
	})
	requireVerdict(t, ownershipVerdict{workerlaunch.StagedProfileOwnedSharedLogin, true}, ownership, known, "during the reprobe")
	if wakes.ProfileIsCurrent(&remote, &config, false) {
		t.Fatal("a shared login stays not current until the reprobe finishes")
	}
	close(release)
	waitProfileUpdate(t, updates)
	ownership, known = wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, true, time.Now(), func() (workerlaunch.StagedProfileOwnership, bool) {
		panic("owned home was reprobed")
	})
	requireVerdict(t, ownershipVerdict{workerlaunch.StagedProfileOwned, true}, ownership, known, "owned home")
	if !wakes.ProfileIsCurrent(&remote, &config, false) {
		t.Fatal("an owned home is current")
	}

	wakes.InvalidateProfile(remoteSessionID)
	started = make(chan struct{})
	release = make(chan struct{})
	wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, false, time.Now(), func() (workerlaunch.StagedProfileOwnership, bool) {
		close(started)
		<-release
		return workerlaunch.StagedProfileOwned, true
	})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the probe never started")
	}
	wakes.InvalidateProfile(remoteSessionID)
	close(release)
	waitProbesFinished(t, wakes, "obsolete probe finished")
	if wakes.ProfileIsCurrent(&remote, &config, false) {
		t.Fatal("an obsolete probe's verdict was recorded")
	}
}

// Failed observations retry without discarding a conservative shared verdict.
func TestOwnershipProbeRetriesUnknownAndKeepsSharedVerdictOnFailure(t *testing.T) {
	wakes := NewCredentialWakes()
	updates := wakes.SubscribeProfileUpdates()
	remote := remoteSession()
	config := core.DefaultConfig()
	backendLocator := wakes.profileBackend(&remote, &config)
	if backendLocator == nil {
		t.Fatal("no profile backend")
	}
	backend := *backendLocator
	probe := func(ownership workerlaunch.StagedProfileOwnership, known bool) func() (workerlaunch.StagedProfileOwnership, bool) {
		return func() (workerlaunch.StagedProfileOwnership, bool) { return ownership, known }
	}
	refused := func() (workerlaunch.StagedProfileOwnership, bool) { panic("probe before it was due") }
	ownership, known := wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, false, time.Now(), unknownVerdict)
	requireVerdict(t, ownershipVerdict{}, ownership, known, "first")
	waitIdle(t, wakes, remoteSessionID)
	due := nextProbeDeadline(t, wakes)
	ownership, known = wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, false, due.Add(-time.Nanosecond), refused)
	requireVerdict(t, ownershipVerdict{}, ownership, known, "retried before backoff")
	ownership, known = wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, false, due, probe(workerlaunch.StagedProfileSharedHome, true))
	requireVerdict(t, ownershipVerdict{}, ownership, known, "retry")
	waitProfileUpdate(t, updates)
	due = nextProbeDeadline(t, wakes)
	ownership, known = wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, true, due.Add(-time.Nanosecond), refused)
	requireVerdict(t, ownershipVerdict{workerlaunch.StagedProfileSharedHome, true}, ownership, known, "reprobed before backoff")
	ownership, known = wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, true, due, unknownVerdict)
	requireVerdict(t, ownershipVerdict{workerlaunch.StagedProfileSharedHome, true}, ownership, known, "reprobe")
	waitIdle(t, wakes, remoteSessionID)
	ownership, known = wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, false, time.Now(), func() (workerlaunch.StagedProfileOwnership, bool) {
		panic("shared verdict disappeared")
	})
	requireVerdict(t, ownershipVerdict{workerlaunch.StagedProfileSharedHome, true}, ownership, known, "shared verdict")
	if wakes.ProfileIsCurrent(&remote, &config, true) {
		t.Fatal("a shared home is never current")
	}
}

// Repeated failures back off without delaying a new attachment or backend.
func TestOwnershipProbeBackoffCapsAndResetsOnInvalidationAndBackendChange(t *testing.T) {
	wakes := NewCredentialWakes()
	remote := remoteSession()
	config := core.DefaultConfig()
	backendLocator := wakes.profileBackend(&remote, &config)
	if backendLocator == nil {
		t.Fatal("no profile backend")
	}
	backend := *backendLocator
	now := time.Now()
	for attempt, seconds := range []int{2, 4, 8, 16, 32, 60, 60} {
		before := time.Now()
		ownership, known := wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, false, now, unknownVerdict)
		requireVerdict(t, ownershipVerdict{}, ownership, known, "probe")
		waitIdle(t, wakes, remoteSessionID)
		after := time.Now()
		wakes.mu.Lock()
		entry := wakes.profiles[remoteSessionID]
		next := *entry.nextProbeAt
		attempts := entry.probeAttempts
		wakes.mu.Unlock()
		window := time.Duration(seconds) * time.Second
		if next.Before(before.Add(window)) {
			t.Fatalf("attempt %d: next probe %v is before %v", attempt, next, before.Add(window))
		}
		if next.After(after.Add(window)) {
			t.Fatalf("attempt %d: next probe %v is after %v", attempt, next, after.Add(window))
		}
		if attempts != uint32(attempt+1) {
			t.Fatalf("attempts: %d", attempts)
		}
		waitProbesFinished(t, wakes, "probe finished")
		held := wakes.probes.Load()
		ownership, known = wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, false, next.Add(-time.Nanosecond), func() (workerlaunch.StagedProfileOwnership, bool) {
			panic("retried early")
		})
		requireVerdict(t, ownershipVerdict{}, ownership, known, "early")
		if wakes.probes.Load() != held {
			t.Fatal("a probe was spawned early")
		}
		now = next
	}
	wakes.InvalidateProfile(remoteSessionID)
	wakes.mu.Lock()
	if wakes.profiles[remoteSessionID].probeAttempts != 0 || wakes.profiles[remoteSessionID].nextProbeAt != nil {
		t.Fatal("invalidation keeps the backoff")
	}
	wakes.mu.Unlock()
	ownership, known := wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, false, time.Now(), unknownVerdict)
	requireVerdict(t, ownershipVerdict{}, ownership, known, "after invalidation")
	waitIdle(t, wakes, remoteSessionID)
	changed := backend
	changed.DataRoot = "/other"
	updates := wakes.SubscribeProfileUpdates()
	ownership, known = wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, changed, false, time.Now(), verdictOf(workerlaunch.StagedProfileOwned))
	requireVerdict(t, ownershipVerdict{}, ownership, known, "after the backend changed")
	waitProfileUpdate(t, updates)
	wakes.mu.Lock()
	defer wakes.mu.Unlock()
	if wakes.profiles[remoteSessionID].probeAttempts != 0 || wakes.profiles[remoteSessionID].nextProbeAt != nil {
		t.Fatal("a backend change keeps the backoff")
	}
}

// A panicking ownership probe is held for its backend until a reconnect or
// backend change resets the entry.
func TestOwnershipProbePanicIsHeldUntilInvalidated(t *testing.T) {
	wakes := NewCredentialWakes()
	remote := remoteSession()
	config := core.DefaultConfig()
	backendLocator := wakes.profileBackend(&remote, &config)
	if backendLocator == nil {
		t.Fatal("no profile backend")
	}
	backend := *backendLocator
	var probes atomic.Int64
	panicking := func() (workerlaunch.StagedProfileOwnership, bool) {
		probes.Add(1)
		panic("probe boom")
	}
	now := time.Now()
	for range 3 {
		ownership, known := wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, false, now, panicking)
		requireVerdict(t, ownershipVerdict{}, ownership, known, "panicking probe")
		waitIdle(t, wakes, remoteSessionID)
		now = now.Add(time.Hour)
	}
	if got := probes.Load(); got != 1 {
		t.Fatalf("probes run = %d, want 1", got)
	}
	wakes.InvalidateProfile(remoteSessionID)
	ownership, known := wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, false, time.Now(), panicking)
	requireVerdict(t, ownershipVerdict{}, ownership, known, "probe after invalidation")
	waitIdle(t, wakes, remoteSessionID)
	if got := probes.Load(); got != 2 {
		t.Fatalf("probes run after invalidation = %d, want 2", got)
	}
}

func TestOwnershipProbeRuntimeShutdownIsNotHeldAsPanic(t *testing.T) {
	const marker = "MJ_TEST_CREDENTIAL_PROBE_SHUTDOWN"
	if !smIsChild(marker) {
		smRunInIsolatedChild(t, marker, "TestOwnershipProbeRuntimeShutdownIsNotHeldAsPanic")
		return
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	wakes := NewCredentialWakes()
	remote := remoteSession()
	config := core.DefaultConfig()
	backendLocator := wakes.profileBackend(&remote, &config)
	if backendLocator == nil {
		t.Fatal("no profile backend")
	}
	backend := *backendLocator
	core.Shutdown(core.CurrentRuntime(), core.BlockingWorkAbandon{}, time.Second)
	ownership, known := wakes.cachedOrSpawnProfileProbeWith(remoteSessionID, backend, false, time.Now(), func() (workerlaunch.StagedProfileOwnership, bool) {
		t.Error("probe ran after runtime shutdown")
		return 0, false
	})
	requireVerdict(t, ownershipVerdict{}, ownership, known, "shutdown probe")
	waitIdle(t, wakes, remoteSessionID)
	wakes.mu.Lock()
	panicked := wakes.profiles[remoteSessionID].panicked
	wakes.mu.Unlock()
	if panicked {
		t.Fatal("runtime shutdown marked the probe panicked")
	}
	got := logs.String()
	if !strings.Contains(got, "level=DEBUG msg=\"remote profile ownership probe stopped\"") ||
		strings.Contains(got, "level=ERROR msg=\"remote profile ownership probe stopped\"") {
		t.Fatalf("unexpected log: %s", got)
	}
}

// A reattached shared login invalidates queued targets that would write login files.
func TestSharedLoginInvalidatesAPreparedTargetThatWouldWriteLogin(t *testing.T) {
	wakes := NewCredentialWakes()
	remote := remoteSession()
	config := core.DefaultConfig()
	backend := wakes.profileBackend(&remote, &config)
	if backend == nil {
		t.Fatal("no profile backend")
	}
	wakes.mu.Lock()
	wakes.entry(remoteSessionID).observed = &profileObservation{locator: *backend, ownership: workerlaunch.StagedProfileOwnedSharedLogin}
	wakes.mu.Unlock()
	if wakes.ProfileIsCurrent(&remote, &config, false) {
		t.Fatal("a shared login is not current for a target that writes login files")
	}
	if !wakes.ProfileIsCurrent(&remote, &config, true) {
		t.Fatal("a shared login is current for a target that skips login files")
	}
}

func deliveryRegistrationTarget() core.CredentialSyncTarget {
	return core.CredentialSyncTarget{
		SessionID:    "child",
		ProfileID:    "profile",
		Harness:      core.HarnessKindClaude,
		ProfileHome:  "home",
		SkillSources: core.SkillSourcesForHome("home"),
		Github:       core.DefaultGithubConfig(),
		SkillsScope:  core.SkillsScopeLocalhost,
		Spec:         core.NewCommandSpec("unused", []string{}),
	}
}

// consumeTargets takes a publication of targets under the registry's lock.
func consumeTargets(registry *DeliveryRegistry, targets ...core.CredentialSyncTarget) *core.TargetPublication {
	registry.Mu.Lock()
	defer registry.Mu.Unlock()
	return registry.Logins.ConsumeTargets(targets)
}

// A session with a pending delivery is left out of a publication and returns
// with the same target, at a new generation. If the profile's login cannot be
// read on that pass, the pass registers first and the wait on the old entry
// ends; it does not stay pending because the entry is not the pass's own.
func TestAnUnreadableLoginSettlesTheEntryOfATargetThatLeftAndCameBack(t *testing.T) {
	registry := &DeliveryRegistry{}
	// Never read: the login is unreadable.
	profile := NewProfileLogin(nil, registry)
	target := deliveryRegistrationTarget()
	pending := func() core.LoginDeliveryState {
		registry.Mu.Lock()
		defer registry.Mu.Unlock()
		return registry.Logins.DeliveryState("profile", "child")
	}
	first := consumeTargets(registry, target)
	registry.Mu.Lock()
	registry.Logins.StartDelivery(first.PassTargetOf(&target), "renewed", "renewed")
	registry.Mu.Unlock()
	if _, ok := pending().(core.LoginDeliveryStatePending); !ok {
		t.Fatalf("delivery state: %#v", pending())
	}
	consumeTargets(registry)
	returned := consumeTargets(registry, target)
	profile.beginDelivery(nil, returned.PassTargetOf(&target))
	if _, ok := pending().(core.LoginDeliveryStateConcluded); !ok {
		t.Fatalf("delivery state: %#v", pending())
	}
}

const codexRegistrationLogin = `{"auth_mode":"chatgpt","tokens":{"access_token":"access"},"last_refresh":"2026-09-25T21:00:00Z"}`

const codexRegistrationKept = `{"auth_mode":"chatgpt","tokens":{"access_token":"kept"},"last_refresh":"2026-09-25T20:30:00Z"}`

// A worker rejected an install, then the session was left out of a publication
// and came back with the same target and the same profile login, at a new
// generation. What the worker read back is still the evidence, so
// reconciliation does not send the login again.
func TestAReturningTargetKeepsWhatTheWorkerReadBack(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	login := []byte(codexRegistrationLogin)
	if err := os.WriteFile(filepath.Join(home, "auth.json"), login, 0o644); err != nil {
		t.Fatal(err)
	}
	target := deliveryRegistrationTarget()
	target.Harness = core.HarnessKindCodex
	target.ProfileHome = home
	registry := &DeliveryRegistry{}
	profile := NewProfileLogin(nil, registry)
	profile.Refresh(ctx, nil, &target, false)
	reading, _ := profile.forTarget(&target)
	fingerprint, copyFingerprint := loginFingerprints(&target, reading)
	if fingerprint == nil {
		t.Fatal("a readable login")
	}
	observed := core.CredentialSnapshotOf(core.HarnessKindCodex, []byte(codexRegistrationKept))
	first := consumeTargets(registry, target)
	pass := first.PassTargetOf(&target)
	profile.beginDelivery(nil, pass)
	_ = loginInstallMismatch(profile, &target, pass.Generation, login, observed)
	rejected := func() bool {
		registry.Mu.Lock()
		defer registry.Mu.Unlock()
		return registry.Logins.DeliveryMismatch(&target, copyFingerprint, &observed)
	}
	if !rejected() {
		t.Fatal("the rejected install was forgotten")
	}
	consumeTargets(registry)
	returned := consumeTargets(registry, target)
	pass = returned.PassTargetOf(&target)
	profile.beginDelivery(nil, pass)
	if !rejected() {
		t.Fatal("the returning pass forgot what the worker read back")
	}
	// A metadata edit ends it even with the same access token.
	next := `{"auth_mode":"chatgpt","tokens":{"access_token":"access"},"last_refresh":"2026-09-26T21:00:00Z"}`
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(next), 0o644); err != nil {
		t.Fatal(err)
	}
	profile.Refresh(ctx, nil, &target, false)
	profile.beginDelivery(nil, pass)
	if rejected() {
		t.Fatal("a changed profile login did not end the rejection")
	}
	_ = loginInstallMismatch(profile, &target, pass.Generation, login, observed)
	if rejected() || registry.Logins.DeliveryMismatch(&target, core.LoginCopyFingerprint(target.Harness, []byte(next)), &observed) {
		t.Fatal("late reply reinstated rejection")
	}
	if _, ok := registry.Logins.DeliveryState(target.ProfileID, target.SessionID).(core.LoginDeliveryStatePending); !ok {
		t.Fatal("late reply concluded edited copy")
	}
}

// credentialStateFailsRelay plays a worker whose credential_state read fails.
// Its first argument is the protocol it negotiates.
const credentialStateFailsRelay = `
import json, sys
protocol, session = int(sys.argv[1]), sys.argv[2]
for line in sys.stdin:
    req = json.loads(line)
    method = req["request"]["method"]
    if method == "hello":
        payload = {"type": "hello", "data": {"negotiated": protocol, "relay_version": "credential-state-fails", "session_id": session}}
    else:
        print(json.dumps({"request_id": req["request_id"], "protocol_version": protocol, "result": "error",
                          "error": {"code": "internal", "message": method + " failed", "retryable": False}}), flush=True)
        continue
    print(json.dumps({"request_id": req["request_id"], "protocol_version": protocol, "result": "ok", "payload": payload}), flush=True)
`

// A failure-triggered pass pinned login A; the profile moved to B before the
// pass registered, so the entry is B's and reconciliation reads B. When the
// worker's credential_state read then fails, the pass settles the copy it
// delivered (B), not its pinned reading (A): the entry ends without another
// pass.
func TestAFailedAttemptSettlesTheCopyReconciliationUsedNotThePinnedOne(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	write := func(login []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "auth.json"), login, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(codexLogin(t, "2026-09-25T21:00:00Z"))
	target := deliveryRegistrationTarget()
	target.Harness = core.HarnessKindCodex
	target.ProfileHome = home
	target.Spec = core.NewCommandSpec(core.TestPython(), []string{"-u", "-c", credentialStateFailsRelay,
		strconv.FormatUint(uint64(core.RelayProtocolVersion), 10), target.SessionID}).
		WithPurpose("credential state failure test relay")
	registry := &DeliveryRegistry{}
	profile := NewProfileLogin(nil, registry)
	_, pinned := profile.Refresh(ctx, nil, &target, true)
	if pinned == nil {
		t.Fatal("the pass reads its own login")
	}
	write(codexLogin(t, "2026-09-25T22:00:00Z"))
	profile.Refresh(ctx, nil, &target, false)
	publication := newSyncPublication(consumeTargets(registry, target), nil)
	profile.beginDelivery(nil, publication.PassTargetOf(&target))
	state := func() core.LoginDeliveryState {
		registry.Mu.Lock()
		defer registry.Mu.Unlock()
		return registry.Logins.DeliveryState(target.ProfileID, target.SessionID)
	}
	if _, ok := state().(core.LoginDeliveryStatePending); !ok {
		t.Fatalf("delivery state before the attempt: %#v", state())
	}
	pass := &passContext{
		relays:       SessionRelaysDirect{},
		skills:       failedCanonicalSkills("no skills in this test"),
		slopcopLogin: HostSlopcopLoginUnknown{},
		login:        PassLoginShared{Profile: profile},
		profile:      profile,
		publication:  publication,
		triggeredBy:  &target.SessionID,
		ownLogin:     pinned,
	}
	result := reconcileTarget(ctx, pass, &target, 0, false)
	if result.outcome == nil || !slices.ContainsFunc(result.outcome.StepFailures, func(failure core.StepFailure) bool {
		return failure.Step == core.SyncStepHarnessLogin
	}) {
		t.Fatalf("the credential_state read should fail the login step: %#v", result)
	}
	if _, ok := state().(core.LoginDeliveryStateConcluded); !ok {
		t.Fatalf("delivery state after the failed attempt: %#v", state())
	}
}

// The same, with the session returning while an install is in flight: the
// returning pass registers its new generation before the old install's reply
// arrives. The reply is the old pass's, which no longer owns the entry, but
// the evidence is about the login and the target, so the returning pass does
// not send the login again.
func TestAReplyToAnInstallInFlightSurvivesTheTargetReturning(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	login := []byte(codexRegistrationLogin)
	if err := os.WriteFile(filepath.Join(home, "auth.json"), login, 0o644); err != nil {
		t.Fatal(err)
	}
	target := deliveryRegistrationTarget()
	target.Harness = core.HarnessKindCodex
	target.ProfileHome = home
	registry := &DeliveryRegistry{}
	profile := NewProfileLogin(nil, registry)
	profile.Refresh(ctx, nil, &target, false)
	reading, _ := profile.forTarget(&target)
	fingerprint, copyFingerprint := loginFingerprints(&target, reading)
	if fingerprint == nil {
		t.Fatal("a readable login")
	}
	observed := core.CredentialSnapshotOf(core.HarnessKindCodex, []byte(codexRegistrationKept))
	first := consumeTargets(registry, target)
	inFlight := first.PassTargetOf(&target)
	profile.beginDelivery(nil, inFlight)
	consumeTargets(registry)
	returned := consumeTargets(registry, target)
	returning := returned.PassTargetOf(&target)
	if returning.Generation <= inFlight.Generation {
		t.Fatalf("generations: %d, %d", returning.Generation, inFlight.Generation)
	}
	profile.beginDelivery(nil, returning)
	// The old install's reply: the worker did not keep the login.
	_ = loginInstallMismatch(profile, &target, inFlight.Generation, login, observed)
	registry.Mu.Lock()
	defer registry.Mu.Unlock()
	if !registry.Logins.DeliveryMismatch(&target, copyFingerprint, &observed) {
		t.Fatal("the old install's reply was lost")
	}
	if _, ok := registry.Logins.DeliveryState("profile", "child").(core.LoginDeliveryStatePending); !ok {
		t.Fatalf("the returning pass's entry stays its own: %#v", registry.Logins.DeliveryState("profile", "child"))
	}
}

// A push tries its write directly and reports a refusal (#2783). A periodic
// pass reports a current worker's refusal too, and skips only a worker too old
// to know GitHub token sync (#3217).
func TestGithubTokenRefusalOnPushAndPeriodicSync(t *testing.T) {
	ctx := t.Context()
	controller, worker := net.Pipe()
	client := duplexRelayClient(controller, SessionID)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer worker.Close()
		reader := bufio.NewReader(worker)
		for _, want := range []string{"install_github_token", "remove_github_token", "github_token_state"} {
			request, err := readRequestFrame(reader)
			if err != nil {
				t.Error(err)
				return
			}
			if method := core.RelayRequestMethodName(request.Request); method != want {
				t.Errorf("request = %s, want %s", method, want)
			}
			if err := writeResponseFrame(worker, core.RelayResponseEnvelope{
				RequestID: request.RequestID, ProtocolVersion: request.ProtocolVersion,
				Body: core.RelayError(core.RelayErrorCodeInvalidRequest, "token operation refused", false, nil),
			}); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for _, token := range []*string{new("replacement"), nil} {
		reply, response := async.NewOneshot[error]()
		job := syncGithubTokenJob{sessionID: SessionID, token: token, reply: reply}
		job.Run(ctx, client)
		result, err := response.Recv(ctx)
		if err != nil || result == nil || !strings.Contains(result.Error(), "token operation refused") {
			t.Errorf("push job (remove=%v) returned %v, receive error %v, want worker refusal", token == nil, result, err)
		}
	}
	target := core.CredentialSyncTarget{SessionID: SessionID, SyncGithubToken: true}
	if action, err := ReconcileGithubToken(ctx, client, &target, new("replacement")); action != nil || err == nil || !strings.Contains(err.Error(), "token operation refused") {
		t.Errorf("periodic sync = %v, %v, want the current worker's refusal", action, err)
	}
	client.Close()
	<-done

	// The same answer from a worker at protocol 5, which predates the method.
	controller, worker = net.Pipe()
	old := duplexRelayClientAt(controller, SessionID, 5)
	done = make(chan struct{})
	go func() {
		defer close(done)
		defer worker.Close()
		request, err := readRequestFrame(bufio.NewReader(worker))
		if err != nil {
			t.Error(err)
			return
		}
		if err := writeResponseFrame(worker, core.RelayResponseEnvelope{
			RequestID: request.RequestID, ProtocolVersion: request.ProtocolVersion,
			Body: core.RelayError(core.RelayErrorCodeInvalidRequest, "unsupported method", false, nil),
		}); err != nil {
			t.Error(err)
		}
	}()
	if action, err := ReconcileGithubToken(ctx, old, &target, new("replacement")); action != nil || err != nil {
		t.Errorf("periodic sync of an old worker = %v, %v, want skipped", action, err)
	}
	old.Close()
	<-done
}

func TestCanonicalSkillsCache(t *testing.T) {
	var cache CanonicalSkillsCache
	home := t.TempDir()
	target := core.CredentialSyncTarget{Harness: core.HarnessKindClaude, ProfileHome: home}
	dir := filepath.Join(home, "skills")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "sample")
	if err := os.WriteFile(file, []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	write := func(content string) {
		if err := os.WriteFile(file, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
	check := func(snapshot *CanonicalSkills, content string) {
		t.Helper()
		for _, format := range []core.SkillsArchiveFormat{core.SkillsArchiveFormatPlain, core.SkillsArchiveFormatGzip} {
			slot, err := snapshot.scoped(format, core.SkillsScopeIsolated)
			if err != nil {
				t.Fatal(err)
			}
			entries := slot.archive.Entries()
			if len(entries) != 1 || string(entries[0].Bytes) != content || slot.state != slot.archive.State() {
				t.Fatalf("wrong snapshot for %q", content)
			}
		}
	}
	a := cache.collect(&target)
	write("two")
	check(a, "one")
	b := cache.collect(&target)
	write("one")
	check(b, "two")
	restored := cache.collect(&target)
	check(restored, "one")
	if cache.collect(&target).formats != restored.formats {
		t.Fatal("unchanged formats discarded")
	}
}

func TestCanonicalSkillsCacheIndependentFormats(t *testing.T) {
	var cache CanonicalSkillsCache
	target := core.CredentialSyncTarget{Harness: core.HarnessKindClaude, ProfileHome: t.TempDir()}
	dir := filepath.Join(target.ProfileHome, "skills")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, core.MaxSkillsFileBytes)
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := cache.collect(&target)
	for _, scope := range []core.SkillsScope{core.SkillsScopeIsolated, core.SkillsScopeLocalhost} {
		if slot, err := snapshot.scoped(core.SkillsArchiveFormatPlain, scope); err == nil || !slot.archive.IsEmpty() {
			t.Fatal("expected empty failed plain slot")
		}
		if _, err := snapshot.scoped(core.SkillsArchiveFormatGzip, scope); err != nil {
			t.Fatal(err)
		}
	}
	if cache.collect(&target).formats != snapshot.formats {
		t.Fatal("unchanged formats discarded")
	}
	for _, name := range []string{"d", "e"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cache.collect(&target).forFormat(core.SkillsArchiveFormatPlain, core.SkillsScopeIsolated); err != nil {
		t.Fatal(err)
	}
}

func TestCanonicalSkillsCacheRetainsLiveSources(t *testing.T) {
	var cache CanonicalSkillsCache
	target := core.CredentialSyncTarget{Harness: core.HarnessKindClaude, ProfileHome: t.TempDir()}
	other := target
	other.ProfileHome = t.TempDir()
	cache.retainTargets([]core.CredentialSyncTarget{target, other})
	snapshot := cache.collect(&target)
	cache.collect(&other)
	cache.retainTargets([]core.CredentialSyncTarget{target})
	if len(cache.snapshots) != 1 || cache.collect(&target).formats != snapshot.formats {
		t.Fatal("expected only the unchanged source to remain")
	}
	cache.retainTargets(nil)
	cache.collect(&target) // A late pass must not repopulate the cache.
	if len(cache.snapshots) != 0 {
		t.Fatal("retained inactive source")
	}
}

// A Codex session holds its profile's login without the refresh token. The
// pass's expected identity and the one the worker publishes for that copy
// must be the same, or the delivery stays pending although the session holds
// exactly what was sent. Before protocol 138 only the stripped file matches.
func TestAPushedStrippedCodexCopySettlesTheDeliveryItWasSentFor(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	scratch := t.TempDir()
	canonical := codexGrantLogin(t, "2026-09-25T21:00:00.000Z")
	if err := os.WriteFile(filepath.Join(home, "auth.json"), canonical, 0o644); err != nil {
		t.Fatal(err)
	}
	received := filepath.Join(scratch, "held")
	// The session starts behind the profile, so the pass pushes.
	target := codexSyncTarget(t, home, "child", "2026-09-25T20:00:00.000Z", received)
	reconcileProfile(ctx, []core.CredentialSyncTarget{target}, nil)
	snapshot, copied, err := core.ReadCredentialFile(core.HarnessKindCodex, received)
	if err != nil {
		t.Fatal(err)
	}
	if core.CredentialHoldsRefreshToken(core.HarnessKindCodex, copied) {
		t.Fatalf("the session was sent a refresh token: %s", copied)
	}

	registry := &DeliveryRegistry{}
	profile := NewProfileLogin(nil, registry)
	profile.Refresh(ctx, nil, &target, false)
	reading, _ := profile.forTarget(&target)
	expected, _ := loginFingerprints(&target, reading)
	token, ok := core.CodexAccessTokenFingerprint(copied)
	if !ok || expected == nil || *expected != token {
		t.Fatalf("the pass expects %v, the worker holds %s", expected, token)
	}
	state := func() core.LoginDeliveryState {
		registry.Mu.Lock()
		defer registry.Mu.Unlock()
		return registry.Logins.DeliveryState(target.ProfileID, target.SessionID)
	}
	publish := func(protocol uint32, held string) {
		registry.Mu.Lock()
		defer registry.Mu.Unlock()
		publication := core.NewWorkerPublication(&held, nil, 1)
		publication.SetProtocol(&protocol)
		registry.Logins.ObserveWorker(target.ProfileID, target.SessionID, &publication)
	}
	pass := consumeTargets(registry, target).PassTargetOf(&target)
	profile.beginDelivery(nil, pass)
	// The worker holds the profile's own file, an older install.
	publish(137, core.CredentialFingerprint(canonical))
	if _, pending := state().(core.LoginDeliveryStatePending); !pending {
		t.Fatalf("the full file is not the stripped copy: %#v", state())
	}
	publish(137, snapshot.Fingerprint)
	if _, settled := state().(core.LoginDeliveryStateConcluded); !settled {
		t.Fatalf("the stripped copy the pass sent: %#v", state())
	}
	publish(138, token)
	profile.beginDelivery(nil, pass)
	if _, settled := state().(core.LoginDeliveryStateConcluded); !settled {
		t.Fatalf("the upgraded worker already holds this token: %#v", state())
	}
}
