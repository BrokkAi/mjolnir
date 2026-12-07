// Port of mj-core/src/credentials/mcode.rs.

// MiniMax Code's paired file credential store.

package core

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

// McodeAuthStateFile is the state file mcode pairs with its `auth.json`
// record store (Rust's `credentials::MCODE_AUTH_STATE_FILE`).
const McodeAuthStateFile = "auth/prod/en/mcode-public/auth-state.json"

// mcodeLock is the lock mcode 0.8.2 takes with proper-lockfile on auth.lock,
// with 30s stale and 15s update. Release is Rust's Drop.
type mcodeLock struct {
	path string
	// stop ends the heartbeat; done is closed when it has returned.
	stop chan struct{}
	done chan struct{}
	// mu guards expected, the modification time this holder last published
	// on the lock directory. nil once the lock was compromised.
	mu       sync.Mutex
	expected *time.Time
	released sync.Once
}

// mcodeLockAcquire is Rust's `Lock::acquire`.
func mcodeLockAcquire(marker string) (*mcodeLock, error) {
	directory, ok := credentialParent(marker)
	if !ok {
		return nil, errors.New("mcode credential has no namespace")
	}
	if err := CreateOwnerOnlyDirectory(directory); err != nil {
		return nil, err
	}
	sentinel := Join(directory, "auth.lock")
	if err := refuseSymlinkedToken("mcode lock", sentinel); err != nil {
		return nil, err
	}
	sentinelFile, err := os.OpenFile(sentinel, os.O_CREATE|os.O_APPEND|os.O_WRONLY|mcodeSentinelFlags, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := sentinelFile.Stat()
	if err != nil {
		_ = sentinelFile.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = sentinelFile.Close()
		return nil, errors.New("mcode lock sentinel is not a regular file")
	}
	_ = sentinelFile.Close()
	path := Join(directory, "auth.lock.lock")
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := os.Mkdir(path, 0o777)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("acquire mcode auth lock: %w", err)
		}
		if info, err := os.Stat(path); err == nil {
			// `SystemTime::duration_since` is an error for a time in the
			// future.
			if age := time.Since(info.ModTime()); age >= 0 && age > 30*time.Second {
				err := os.Remove(path)
				if err == nil || errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return nil, fmt.Errorf("remove stale mcode lock: %w", err)
			}
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("timed out waiting for mcode auth lock %s", path)
		}
		time.Sleep(100 * time.Millisecond)
	}
	info, err = os.Stat(path)
	if err != nil {
		if cleanup := os.Remove(path); cleanup != nil {
			slog.Warn("release mcode lock after metadata failure", "cleanup", cleanup)
		}
		return nil, fmt.Errorf("inspect acquired mcode lock: %w", err)
	}
	modified := info.ModTime()
	lock := &mcodeLock{
		path:     path,
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
		expected: &modified,
	}
	go lock.heartbeat()
	return lock, nil
}

// heartbeat republishes the lock directory's modification time every 15
// seconds until the lock is released or found compromised.
func (l *mcodeLock) heartbeat() {
	defer close(l.done)
	for {
		// Release closes stop, so a stop that came before this loop first
		// waited is never lost, as a flag checked before the first wait
		// would otherwise have to guarantee.
		select {
		case <-l.stop:
			return
		case <-time.After(15 * time.Second):
		}
		select {
		case <-l.stop:
			return
		default:
		}
		l.mu.Lock()
		if l.expected == nil || !mcodeModified(l.path).Equal(*l.expected) {
			slog.Warn("mcode auth lock was compromised")
			l.expected = nil
			l.mu.Unlock()
			return
		}
		if err := touch(l.path, time.Now()); err != nil {
			slog.Warn("mcode auth lock heartbeat failed", "error", err)
			l.expected = nil
			l.mu.Unlock()
			return
		}
		modified, ok := mcodeModifiedTime(l.path)
		if !ok {
			l.expected = nil
			slog.Warn("mcode auth lock metadata disappeared")
			l.mu.Unlock()
			return
		}
		l.expected = &modified
		l.mu.Unlock()
	}
}

// mcodeModifiedTime is path's modification time, false when it cannot be read.
func mcodeModifiedTime(path string) (time.Time, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}, false
	}
	return info.ModTime(), true
}

// mcodeModified is mcodeModifiedTime for a comparison where an unreadable
// time never equals a held one.
func mcodeModified(path string) time.Time {
	modified, ok := mcodeModifiedTime(path)
	if !ok {
		return time.Time{}
	}
	return modified
}

// Check fails when another process took the lock directory over.
func (l *mcodeLock) Check() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.expected == nil {
		return errors.New("mcode auth lock was compromised")
	}
	modified, ok := mcodeModifiedTime(l.path)
	if !ok || !modified.Equal(*l.expected) {
		return errors.New("mcode auth lock was compromised")
	}
	return nil
}

// Release stops the heartbeat and removes the lock directory when it is
// still ours.
func (l *mcodeLock) Release() {
	l.released.Do(func() {
		close(l.stop)
		<-l.done
		if l.Check() == nil {
			if err := os.Remove(l.path); err != nil {
				slog.Warn("release mcode auth lock", "error", err)
			}
		}
	})
}

// mcodeRecordKey is the key mcode files this data directory's login under.
func mcodeRecordKey(path string) (string, error) {
	namespace, ok := pathParent(path)
	if !ok {
		return "", errors.New("missing mcode namespace")
	}
	regionDirectory, _ := pathParent(namespace)
	region, ok := pathFileName(regionDirectory)
	if !ok || !utf8.ValidString(region) {
		return "", errors.New("missing mcode region")
	}
	environmentDirectory, _ := pathParent(regionDirectory)
	environment, ok := pathFileName(environmentDirectory)
	if !ok || !utf8.ValidString(environment) {
		return "", errors.New("missing mcode environment")
	}
	auth, ok := pathParent(environmentDirectory)
	if !ok {
		return "", errors.New("missing mcode auth directory")
	}
	if !filepath.IsAbs(auth) {
		current, err := os.Getwd()
		if err != nil {
			return "", err
		}
		auth = Join(current, auth)
	}
	auth = Normalize(auth)
	if !utf8.ValidString(auth) {
		return "", errors.New("mcode auth path is not UTF-8")
	}
	hash := sha256.Sum256([]byte(auth + "\x00mcode-public"))
	return fmt.Sprintf("com.minimax.mcode.oauth.%s.%s\x00%s", environment, region, base64.RawURLEncoding.EncodeToString(hash[:])), nil
}

// mcodeReadLocked reads the record for path's data directory while the
// caller holds the lock; nil bytes when there is no login.
func mcodeReadLocked(path string) ([]byte, error) {
	bytes, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		_, statErr := os.Stat(mcodeStatePath(path))
		switch {
		case statErr == nil:
			return nil, errors.New("mcode credential state is not ready")
		case errors.Is(statErr, fs.ErrNotExist):
			return nil, nil
		}
		return nil, statErr
	}
	payload, err := jsonvalue.Parse(bytes)
	if err != nil {
		return nil, fmt.Errorf("parse mcode credentials: %w", err)
	}
	if version, ok := jvUint64(jvGet(payload, "schemaVersion")); !ok || version != 1 {
		return nil, errors.New("invalid mcode credential store")
	}
	// Every reader and writer holds mcode's lock, so a store without a state
	// is a write or staged copy interrupted between its two renames (mcode
	// itself writes the state first). Report it absent so the next install
	// replaces it.
	stateBytes, err := os.ReadFile(mcodeStatePath(path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	state, err := jsonvalue.Parse(stateBytes)
	if err != nil {
		return nil, fmt.Errorf("parse mcode auth state: %w", err)
	}
	key, err := mcodeRecordKey(path)
	if err != nil {
		return nil, err
	}
	records, _ := jvGet(payload, "records")
	token, ok := jvGet(records, key)
	if !ok {
		return nil, errors.New("mcode credential record is not ready")
	}
	status, _ := jvString(jvGet(state, "status"))
	stateGeneration, stateHas := jvGet(state, "generation")
	tokenGeneration, tokenHas := jvGet(token, "generation")
	if status != "authenticated" || !stateHas || !tokenHas || !jsonvalue.Equal(stateGeneration, tokenGeneration) {
		return nil, errors.New("mcode credential state is not ready")
	}
	return jsonvalue.Marshal(token)
}

// mcodeStatePath is the state file mcode pairs with the record store at path.
func mcodeStatePath(path string) string {
	directory, _ := pathParent(path)
	return Join(directory, "auth-state.json")
}

// mcodeFingerprint is the fingerprint of a credential without its
// generation, which a rewrite keeps from the destination.
func mcodeFingerprint(bytes []byte) string {
	if value, err := jsonvalue.Parse(bytes); err == nil {
		if object, ok := value.(jsonvalue.Object); ok {
			// serde_json's `Map::remove` with preserve_order is a swap remove.
			object.SwapDelete("generation")
			if normalized, err := jsonvalue.Marshal(object); err == nil {
				return CredentialFingerprint(normalized)
			}
		}
	}
	return CredentialFingerprint(bytes)
}

// mcodeWriteLocked writes bytes as this data directory's record while the
// caller holds the lock. A namespace file belongs to one data directory,
// whose path keys its record, so any other record is a copy's stale key from
// another path and is dropped in the same write.
func mcodeWriteLocked(lock *mcodeLock, path string, bytes []byte) error {
	value, err := jsonvalue.Parse(bytes)
	if err != nil {
		return fmt.Errorf("parse mcode credentials: %w", err)
	}
	token, _ := value.(jsonvalue.Object)
	nonEmpty := func(key string) bool {
		text, ok := jvString(jvGet(token, key))
		return ok && text != ""
	}
	validScopes := func() bool {
		scopes, ok := jvGetValue(token, "scopes").([]any)
		if !ok {
			return false
		}
		agentDefault := false
		for _, scope := range scopes {
			text, isString := scope.(string)
			if !isString {
				return false
			}
			agentDefault = agentDefault || text == "agent.default"
		}
		return agentDefault
	}
	version, hasVersion := jvUint64(jvGet(token, "schemaVersion"))
	clientID, _ := jvString(jvGet(token, "clientId"))
	audience, _ := jvString(jvGet(token, "audience"))
	tokenType, _ := jvString(jvGet(token, "tokenType"))
	_, hasExpiry := jvInt64(jvGet(token, "expiresAtMs"))
	_, hasGeneration := jvUint64(jvGet(token, "generation"))
	if !(hasVersion && version == 1 && clientID == "mcode-public" && audience == "agent-backend" &&
		tokenType == "Bearer" && nonEmpty("accessToken") && nonEmpty("refreshToken") && nonEmpty("loginEpoch") &&
		validScopes() && hasExpiry && hasGeneration) {
		return errors.New("invalid mcode credential")
	}
	namespace, ok := pathParent(path)
	if !ok {
		return errors.New("mcode credential has no namespace")
	}
	regionDirectory, _ := pathParent(namespace)
	region, ok := pathFileName(regionDirectory)
	if !ok || !utf8.ValidString(region) {
		return errors.New("mcode credential has no region")
	}
	environmentDirectory, _ := pathParent(regionDirectory)
	buildEnv, ok := pathFileName(environmentDirectory)
	if !ok || !utf8.ValidString(buildEnv) {
		return errors.New("mcode credential has no build environment")
	}
	statePath := Join(namespace, "auth-state.json")
	if err := refuseSymlinkedToken("mcode auth state", statePath); err != nil {
		return err
	}
	if err := refuseSymlinkedToken("mcode credential", path); err != nil {
		return err
	}
	var payload jsonvalue.Object
	existing, err := os.ReadFile(path)
	switch {
	case err == nil:
		parsed, err := jsonvalue.Parse(existing)
		if err != nil {
			return fmt.Errorf("parse existing mcode credentials: %w", err)
		}
		payload, _ = parsed.(jsonvalue.Object)
	case errors.Is(err, fs.ErrNotExist):
		payload = jsonvalue.Object{
			{Key: "schemaVersion", Value: int64(1)},
			{Key: "records", Value: jsonvalue.Object{}},
		}
	default:
		return err
	}
	records, ok := jvGetValue(payload, "records").(jsonvalue.Object)
	if !ok {
		return errors.New("invalid mcode credential records")
	}
	key, err := mcodeRecordKey(path)
	if err != nil {
		return err
	}
	if current, ok := records.Get(key); ok {
		generation, ok := jvUint64(jvGet(current, "generation"))
		if !ok {
			return errors.New("existing mcode credential has no generation")
		}
		stateBytes, err := os.ReadFile(statePath)
		switch {
		case err == nil:
			state, err := jsonvalue.Parse(stateBytes)
			if err != nil {
				return err
			}
			status, _ := jvString(jvGet(state, "status"))
			stateGeneration, hasStateGeneration := jvUint64(jvGet(state, "generation"))
			if status != "authenticated" || !hasStateGeneration || stateGeneration != generation {
				return errors.New("existing mcode credential state is not ready")
			}
		case errors.Is(err, fs.ErrNotExist):
			// An interrupted write of ours (see mcodeReadLocked): repair it.
		default:
			return err
		}
		token.Set("generation", generation)
	}
	records = jsonvalue.Object{}
	state := jsonvalue.Object{
		{Key: "schemaVersion", Value: int64(2)},
		{Key: "status", Value: "authenticated"},
		{Key: "storeKind", Value: "file"},
		{Key: "clientId", Value: jvGetValue(token, "clientId")},
		{Key: "scopes", Value: jvGetValue(token, "scopes")},
		{Key: "audience", Value: jvGetValue(token, "audience")},
		{Key: "buildEnv", Value: buildEnv},
		{Key: "region", Value: region},
		{Key: "generation", Value: jvGetValue(token, "generation")},
		{Key: "expiresAtMs", Value: jvGetValue(token, "expiresAtMs")},
	}
	records.Set(key, token)
	payload.Set("records", records)
	// mcode-tools may keep its old access-token lease until expiry or rejection.
	if err := lock.Check(); err != nil {
		return err
	}
	encoded, err := jsonvalue.Marshal(payload)
	if err != nil {
		return err
	}
	if err := AtomicWrite(path, encoded); err != nil {
		return err
	}
	if err := lock.Check(); err != nil {
		return err
	}
	encodedState, err := jsonvalue.Marshal(state)
	if err != nil {
		return err
	}
	return AtomicWrite(statePath, encodedState)
}

// jvGetValue is serde_json's `Value[key]`: the member, or null for a missing
// one.
func jvGetValue(value any, key string) any {
	member, _ := jvGet(value, key)
	return member
}

// mcodeRelocateStaged re-keys the one credential copied into a session after
// profile transfer.
func mcodeRelocateStaged(path string) error {
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	lock, err := mcodeLockAcquire(path)
	if err != nil {
		return err
	}
	defer lock.Release()
	bytes, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	payload, err := jsonvalue.Parse(bytes)
	if err != nil {
		return err
	}
	records, ok := jvGetValue(payload, "records").(jsonvalue.Object)
	if !ok {
		return errors.New("invalid staged mcode credential store")
	}
	key, err := mcodeRecordKey(path)
	if err != nil {
		return err
	}
	if _, ok := records.Get(key); ok {
		return lock.Check()
	}
	if len(records.Keys()) != 1 {
		return errors.New("staged mcode credential has an ambiguous source key")
	}
	token, _ := records.Get(records.Keys()[0])
	stateBytes, err := os.ReadFile(mcodeStatePath(path))
	if errors.Is(err, fs.ErrNotExist) {
		// Interrupted staging reads as absent; credential sync supplies it.
		return lock.Check()
	}
	if err != nil {
		return err
	}
	state, err := jsonvalue.Parse(stateBytes)
	if err != nil {
		return err
	}
	status, _ := jvString(jvGet(state, "status"))
	tokenGeneration, tokenHas := jvGet(token, "generation")
	stateGeneration, _ := jvGet(state, "generation")
	if status != "authenticated" || !tokenHas || !jsonvalue.Equal(tokenGeneration, stateGeneration) {
		return errors.New("staged mcode credential is not ready")
	}
	encoded, err := jsonvalue.Marshal(token)
	if err != nil {
		return err
	}
	if err := mcodeWriteLocked(lock, path, encoded); err != nil {
		return err
	}
	return lock.Check()
}
