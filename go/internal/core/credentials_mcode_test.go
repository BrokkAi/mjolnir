// Port of the tests in mj-core/src/credentials/mcode.rs.

package core

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

// mcodeTestToken is the `json!` credential the tests start from, its members
// in the order Rust's preserve_order map keeps them.
func mcodeTestToken(accessToken, refreshToken string, expiresAtMs, generation int64, loginEpoch string) jsonvalue.Object {
	return jsonvalue.Object{
		{Key: "schemaVersion", Value: int64(1)},
		{Key: "accessToken", Value: accessToken},
		{Key: "refreshToken", Value: refreshToken},
		{Key: "tokenType", Value: "Bearer"},
		{Key: "clientId", Value: "mcode-public"},
		{Key: "scopes", Value: []any{"agent.default"}},
		{Key: "audience", Value: "agent-backend"},
		{Key: "expiresAtMs", Value: expiresAtMs},
		{Key: "generation", Value: generation},
		{Key: "loginEpoch", Value: loginEpoch},
	}
}

func mcodeTestMarshal(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := jsonvalue.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func mcodeTestRead(t *testing.T, path string) jsonvalue.Object {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	value, err := jsonvalue.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	object, ok := value.(jsonvalue.Object)
	if !ok {
		t.Fatalf("%s is not an object", path)
	}
	return object
}

func TestPairedCredentialsRejectMismatchedGenerationsAndRestoreAfterRotation(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "auth/prod/en/mcode-public/auth.json")
	credential := mcodeTestToken("access-1", "refresh-1", 1000, 1, "epoch")
	if err := WriteCredentialFile(HarnessKindMcode, marker, mcodeTestMarshal(t, credential)); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(filepath.Dir(marker), "auth-state.json")
	state := mcodeTestRead(t, statePath)
	state.Set("generation", int64(2))
	if err := os.WriteFile(statePath, mcodeTestMarshal(t, state), 0o666); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadCredentialFile(HarnessKindMcode, marker); err == nil {
		t.Fatal("a state of another generation must not read")
	}
	credential.Set("generation", int64(2))
	credential.Set("refreshToken", "refresh-2")
	credential.Set("expiresAtMs", int64(2000))
	written := mcodeTestMarshal(t, credential)
	if err := WriteCredentialFile(HarnessKindMcode, marker, written); err == nil {
		t.Fatal("a write over a state of another generation must fail")
	}
	state.Set("generation", int64(1))
	if err := os.WriteFile(statePath, mcodeTestMarshal(t, state), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := WriteCredentialFile(HarnessKindMcode, marker, written); err != nil {
		t.Fatal(err)
	}
	snapshot, read, err := ReadCredentialFile(HarnessKindMcode, marker)
	if err != nil {
		t.Fatal(err)
	}
	if want := CredentialSnapshotOf(HarnessKindMcode, written).Fingerprint; snapshot.Fingerprint != want {
		t.Fatalf("fingerprint %q, want %q", snapshot.Fingerprint, want)
	}
	credential.Set("generation", int64(1))
	if want := mcodeTestMarshal(t, credential); !bytes.Equal(read, want) {
		t.Fatalf("read %s, want %s", read, want)
	}
	if snapshot.FreshnessEpochMs == nil || *snapshot.FreshnessEpochMs != 2000 {
		t.Fatalf("freshness %v", snapshot.FreshnessEpochMs)
	}
	state = mcodeTestRead(t, statePath)
	if status, _ := jvString(state.Get("status")); status != "authenticated" {
		t.Fatalf("status %q", status)
	}
	if generation, _ := jvInt64(state.Get("generation")); generation != 1 {
		t.Fatalf("generation %d", generation)
	}
	// A write interrupted before its state rename reads as absent and the
	// next write repairs it.
	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}
	if absent, _, err := ReadCredentialFile(HarnessKindMcode, marker); err != nil || absent.Present {
		t.Fatalf("a record without its state must read as absent: present %v, err %v", absent.Present, err)
	}
	if err := WriteCredentialFile(HarnessKindMcode, marker, written); err != nil {
		t.Fatal(err)
	}
	if repaired, _, err := ReadCredentialFile(HarnessKindMcode, marker); err != nil || !repaired.Present {
		t.Fatalf("the next write must repair it: present %v, err %v", repaired.Present, err)
	}
}

func TestNewCanonicalLoginReplacesALongerLivedOldSessionLogin(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "auth/prod/en/mcode-public/auth.json")
	token := mcodeTestToken("old", "old-refresh", 3000, 3, "old-epoch")
	if err := WriteCredentialFile(HarnessKindMcode, marker, mcodeTestMarshal(t, token)); err != nil {
		t.Fatal(err)
	}
	token.Set("loginEpoch", "new-epoch")
	token.Set("accessToken", "new")
	token.Set("refreshToken", "new-refresh")
	token.Set("generation", int64(1))
	token.Set("expiresAtMs", int64(1000))
	incoming := mcodeTestMarshal(t, token)
	install, err := InstallSessionCredentials(context.Background(), HarnessKindMcode, marker, incoming)
	if err != nil {
		t.Fatal(err)
	}
	if !install.Installed {
		t.Fatal("a new login epoch must replace the old session login")
	}
	token.Set("generation", int64(3))
	_, read, err := ReadCredentialFile(HarnessKindMcode, marker)
	if err != nil {
		t.Fatal(err)
	}
	if want := mcodeTestMarshal(t, token); !bytes.Equal(read, want) {
		t.Fatalf("read %s, want %s", read, want)
	}
}

func TestCopiedLoginIsRekeyedForTheTargetDataDirectory(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source/auth/prod/en/mcode-public/auth.json")
	destination := filepath.Join(dir, "destination/auth/prod/en/mcode-public/auth.json")
	token := mcodeTestToken("access", "refresh", 1000, 1, "epoch")
	login := mcodeTestMarshal(t, token)
	if err := WriteCredentialFile(HarnessKindMcode, source, login); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o777); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"auth.json", "auth-state.json"} {
		data, err := os.ReadFile(filepath.Join(filepath.Dir(source), name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(destination), name), data, 0o666); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := ReadCredentialFile(HarnessKindMcode, destination); err == nil {
		t.Fatal("a copy keyed for another data directory must not read")
	}
	// A copy that lost its state on the way reads as absent under the
	// source's key too, so the canonical login can repair it.
	if err := os.Remove(filepath.Join(filepath.Dir(destination), "auth-state.json")); err != nil {
		t.Fatal(err)
	}
	if err := mcodeRelocateStaged(destination); err != nil {
		t.Fatal(err)
	}
	if absent, _, err := ReadCredentialFile(HarnessKindMcode, destination); err != nil || absent.Present {
		t.Fatalf("a copy without its state must read as absent: present %v, err %v", absent.Present, err)
	}
	if err := WriteCredentialFile(HarnessKindMcode, destination, login); err != nil {
		t.Fatal(err)
	}
	_, read, err := ReadCredentialFile(HarnessKindMcode, destination)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(read, login) {
		t.Fatalf("read %s, want %s", read, login)
	}
	// A second transfer re-keys again only if the first left one record.
	second := filepath.Join(dir, "second/auth/prod/en/mcode-public/auth.json")
	if err := os.MkdirAll(filepath.Dir(second), 0o777); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"auth.json", "auth-state.json"} {
		data, err := os.ReadFile(filepath.Join(filepath.Dir(destination), name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(second), name), data, 0o666); err != nil {
			t.Fatal(err)
		}
	}
	if err := mcodeRelocateStaged(second); err != nil {
		t.Fatal(err)
	}
	_, read, err = ReadCredentialFile(HarnessKindMcode, second)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(read, login) {
		t.Fatalf("read %s, want %s", read, login)
	}
}
