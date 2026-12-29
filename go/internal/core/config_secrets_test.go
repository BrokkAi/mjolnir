// Port of the tests in mj-core/src/config/secrets.rs.

package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func fixedSecretResolver() SecretResolver {
	return SecretResolverFixed(
		map[string]string{"FROM_PROCESS": "process-value"},
		map[string]string{"STORED": "stored-value"},
	)
}

// readEnvironmentTOML is `toml::from_str::<Environment>` under the scope the
// caller opened.
func readEnvironmentTOML(text string) (Environment, error) {
	var environment Environment
	err := unmarshalTOML(text, &environment)
	return environment, err
}

func readEnvironmentJSON(data []byte) (Environment, error) {
	var environment Environment
	err := json.Unmarshal(data, &environment)
	return environment, err
}

type environmentRead struct {
	environment Environment
	err         error
}

func TestEveryReferenceFormResolvesAndSerializesAsWritten(t *testing.T) {
	text := "LITERAL = \"plain\"\nA = { from_env = \"FROM_PROCESS\" }\nB = { from_secret = \"STORED\" }\n"
	read := WithSecretResolver(fixedSecretResolver(), func() environmentRead {
		environment, err := readEnvironmentTOML(text)
		return environmentRead{environment, err}
	})
	if read.err != nil {
		t.Fatal(read.err)
	}
	environment := read.environment
	for key, want := range map[string]string{"LITERAL": "plain", "A": "process-value", "B": "stored-value"} {
		if got, ok := environment.Get(key, ThisMachineOS()); !ok || got != want {
			t.Fatalf("%s = %q, %v", key, got, ok)
		}
	}
	if got := environment.Sources()["A"]; got != (EnvironmentValueFromEnv{Value: "FROM_PROCESS"}) {
		t.Fatalf("A's source = %#v", got)
	}
	written, err := marshalTOMLPretty(environment)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`from_env = "FROM_PROCESS"`, `from_secret = "STORED"`} {
		if !strings.Contains(written, want) {
			t.Fatal(written)
		}
	}
	for _, secret := range []string{"process-value", "stored-value"} {
		if strings.Contains(written, secret) {
			t.Fatal(written)
		}
	}
	encoded, err := json.Marshal(environment)
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err := json.Unmarshal(encoded, &value); err != nil {
		t.Fatal(err)
	}
	if got := value["B"].(map[string]any)["from_secret"]; got != "STORED" {
		t.Fatalf("B = %v", value["B"])
	}
	back := WithSecretResolver(fixedSecretResolver(), func() environmentRead {
		environment, err := readEnvironmentJSON(encoded)
		return environmentRead{environment, err}
	})
	if back.err != nil {
		t.Fatal(back.err)
	}
	if !back.environment.Equal(environment) {
		t.Fatalf("%+v != %+v", back.environment, environment)
	}
}

func TestSourceProjectionsNeedNoCredentialsAndPreserveReferencesForBackgroundResolution(t *testing.T) {
	document := []byte(`{"A": {"from_env": "UNDEFINED"}, "B": {"from_secret": "UNDEFINED"}, "C": "literal"}`)
	var want any
	if err := json.Unmarshal(document, &want); err != nil {
		t.Fatal(err)
	}
	WithSecretResolver(SecretResolverFixed(map[string]string{}, map[string]string{}), func() struct{} {
		projected := WithEnvironmentSourcesOnly(func() environmentRead {
			environment, err := readEnvironmentJSON(document)
			return environmentRead{environment, err}
		})
		if projected.err != nil {
			t.Fatal(projected.err)
		}
		if len(projected.environment.Resolved(ThisMachineOS())) != 0 {
			t.Fatalf("%v", projected.environment.Resolved(ThisMachineOS()))
		}
		encoded, err := json.Marshal(projected.environment)
		if err != nil {
			t.Fatal(err)
		}
		var got any
		if err := json.Unmarshal(encoded, &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s", encoded)
		}
		resolved, err := readEnvironmentJSON(document)
		if err != nil {
			t.Fatal(err)
		}
		if len(resolved.Resolved(ThisMachineOS())) != 1 {
			t.Fatalf("%v", resolved.Resolved(ThisMachineOS()))
		}
		if resolved.EnsureResolved(ThisMachineOS()) == nil {
			t.Fatal("normal reads still resolve, and report what is missing")
		}
		malformed := WithEnvironmentSourcesOnly(func() environmentRead {
			environment, err := readEnvironmentJSON([]byte(`{"A": {"from_secret": ""}}`))
			return environmentRead{environment, err}
		})
		if malformed.err == nil {
			t.Fatal("projections still validate source syntax")
		}
		return struct{}{}
	})
}

// Hard-won: 871a4d9: an absent secret made config loading fail and blocked daemon startup/upgrade.
func TestAMissingSecretOrVariableStillReadsAndNamesWhatToSet(t *testing.T) {
	missingSecret := WithSecretResolver(fixedSecretResolver(), func() environmentRead {
		environment, err := readEnvironmentTOML("KEY = { from_secret = \"ABSENT\" }\nOTHER = \"kept\"")
		return environmentRead{environment, err}
	})
	if missingSecret.err != nil {
		t.Fatal(missingSecret.err)
	}
	if _, ok := missingSecret.environment.Get("KEY", ThisMachineOS()); ok {
		t.Fatal("an absent secret has a value")
	}
	if got, _ := missingSecret.environment.Get("OTHER", ThisMachineOS()); got != "kept" {
		t.Fatalf("OTHER = %q", got)
	}
	err := missingSecret.environment.EnsureResolved(ThisMachineOS())
	if err == nil || !strings.Contains(err.Error(), "ABSENT") || !strings.Contains(err.Error(), "KEY") {
		t.Fatalf("%v", err)
	}
	missingVariable := WithSecretResolver(fixedSecretResolver(), func() environmentRead {
		environment, err := readEnvironmentTOML("KEY = { from_env = \"ABSENT\" }")
		return environmentRead{environment, err}
	})
	if missingVariable.err != nil {
		t.Fatal(missingVariable.err)
	}
	environment := missingVariable.environment
	err = environment.EnsureResolved(ThisMachineOS())
	if err == nil || !strings.Contains(err.Error(), "ABSENT set") {
		t.Fatalf("%v", err)
	}
	// A save still writes the reference back.
	written, err := marshalTOMLPretty(environment)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(written, `from_env = "ABSENT"`) {
		t.Fatal(written)
	}
	environment.Insert("KEY", "set")
	if err := environment.EnsureResolved(ThisMachineOS()); err != nil {
		t.Fatal(err)
	}
}

func TestTheSecretsFileIsAFlatTableOfStrings(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, SecretsFile)
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("A = \"1\"\nB = \"2\"\n")
	secrets, err := LoadSecrets(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(secrets, map[string]string{"A": "1", "B": "2"}) {
		t.Fatalf("%v", secrets)
	}
	write("A = 1\n")
	if _, err := LoadSecrets(path); err == nil || !strings.Contains(err.Error(), "`A` must be a string") {
		t.Fatalf("%v", err)
	}
	write("[nested]\nA = \"1\"\n")
	if _, err := LoadSecrets(path); err == nil {
		t.Fatal("a nested table loaded")
	}
	config := filepath.Join(directory, "config.toml")
	write("STORED = \"from-file\"\n")
	read := WithSecretResolver(SecretResolverBeside(config), func() environmentRead {
		environment, err := readEnvironmentTOML("KEY = { from_secret = \"STORED\" }")
		return environmentRead{environment, err}
	})
	if read.err != nil {
		t.Fatal(read.err)
	}
	if got, _ := read.environment.Get("KEY", ThisMachineOS()); got != "from-file" {
		t.Fatalf("KEY = %q", got)
	}
}

func TestASharedSecretsFileIsReported(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are a Unix check")
	}
	path := filepath.Join(t.TempDir(), SecretsFile)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, found, err := SecretsPermissionProblem(path); err != nil || !found {
		t.Fatalf("found %v, %v", found, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, found, err := SecretsPermissionProblem(path); err != nil || found {
		t.Fatalf("found %v, %v", found, err)
	}
}

// A key saved from setup reads back through the same loader, keeps the other
// entries of the file, and is private to its owner.
func TestSavedSecretsReadBackAndStayPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), SecretsFile)
	if err := SaveSecrets(path, map[string]string{"STORED": "stored-value"}); err != nil {
		t.Fatal(err)
	}
	if err := SaveSecrets(path, map[string]string{"DEEPSEEK_API_KEY": "sk-test"}); err != nil {
		t.Fatal(err)
	}
	secrets, err := LoadSecrets(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(secrets, map[string]string{"STORED": "stored-value", "DEEPSEEK_API_KEY": "sk-test"}) {
		t.Fatalf("secrets = %v", secrets)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("mode = %o, want 600", mode)
		}
	}
}

// A key saved from setup is the value a profile's from_secret entry reads,
// when the secrets file sits beside the configuration.
func TestAKeySavedFromSetupIsWhatTheProfileEntryReads(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.toml")
	if err := SaveSecrets(SecretsPathBeside(configPath), map[string]string{"MINIMAX_API_KEY": "sk-minimax"}); err != nil {
		t.Fatal(err)
	}
	read := WithSecretResolver(SecretResolverBeside(configPath), func() environmentRead {
		environment, err := readEnvironmentTOML(`MINIMAX_API_KEY = { from_secret = "MINIMAX_API_KEY" }`)
		return environmentRead{environment, err}
	})
	if read.err != nil {
		t.Fatal(read.err)
	}
	if got, ok := read.environment.Get("MINIMAX_API_KEY", ThisMachineOS()); !ok || got != "sk-minimax" {
		t.Fatalf("MINIMAX_API_KEY = %q, %v", got, ok)
	}
}

func TestSecretResolverFromSecretsBytesMatchesFile(t *testing.T) {
	for _, body := range []string{"", "invalid = [", `OTHER = "value"`, `KEY = " "`, `KEY = "valid"`} {
		config := filepath.Join(t.TempDir(), "config.toml")
		path := SecretsPathBeside(config)
		if body != "" {
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		ref := EnvironmentValueFromSecret{Value: "KEY"}
		want, wantErr := SecretResolverBeside(config).resolve("TEST", ref)
		data, readErr := os.ReadFile(path)
		if err := os.WriteFile(path, []byte(`KEY = "changed"`), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := SecretResolverFromSecretsBytes(path, data, readErr).resolve("TEST", ref)
		if got != want || (err == nil) != (wantErr == nil) || (err != nil && err.Error() != wantErr.Error()) {
			t.Fatalf("input %q: got (%q, %v), want (%q, %v)", body, got, err, want, wantErr)
		}
	}
}
