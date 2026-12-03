package core

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// No Rust counterpart: serde matches member names exactly and refuses a null
// element of a Vec<String> by construction. Go's decoder matches names
// ignoring case and reads a null element as "", so the reload write-ahead
// types (all deny_unknown_fields in mj-core/src/worker_launch.rs) check both
// themselves.
func TestReloadWalTypesRejectWhatSerdeRejects(t *testing.T) {
	const manifest = `{"operation_id":"move","expected_store_id":"store","candidate_id":"candidate",` +
		`"harness":"codex","target_profile_home":"/home","clear_paths":["config.toml"],` +
		`"protected_paths":[],"shared_login":{"relative_marker":"auth.json","source_path":"/login"}` +
		`%s}`
	var accepted ReloadCandidateManifest
	if err := json.Unmarshal([]byte(strings.Replace(manifest, "%s", `,"clear_github_token":true`, 1)), &accepted); err != nil {
		t.Fatal(err)
	}
	want := ReloadCandidateManifest{
		OperationID: "move", ExpectedStoreID: "store", CandidateID: "candidate", Harness: HarnessKindCodex,
		TargetProfileHome: "/home", ClearPaths: []string{"config.toml"}, ProtectedPaths: []string{},
		SharedLogin:      &ReloadSharedLogin{RelativeMarker: "auth.json", SourcePath: "/login"},
		ClearGithubToken: true,
	}
	if !reflect.DeepEqual(accepted, want) {
		t.Fatalf("%#v", accepted)
	}

	refused := []struct {
		name    string
		target  any
		text    string
		message string
	}{
		{"manifest key in another case", &ReloadCandidateManifest{},
			strings.Replace(manifest, "%s", `,"CLEAR_GITHUB_TOKEN":true`, 1), "unknown field `CLEAR_GITHUB_TOKEN`"},
		{"null clear path", &ReloadCandidateManifest{},
			strings.Replace(strings.Replace(manifest, "%s", "", 1), `["config.toml"]`, `["config.toml",null]`, 1),
			"invalid type: null, expected a string"},
		{"null protected path", &ReloadCandidateManifest{},
			strings.Replace(strings.Replace(manifest, "%s", "", 1), `"protected_paths":[]`, `"protected_paths":[null]`, 1),
			"invalid type: null, expected a string"},
		{"shared login key in another case", &ReloadSharedLogin{},
			`{"relative_marker":"auth.json","source_path":"/login","Source_Path":"/other"}`, "unknown field `Source_Path`"},
		{"pending reload key in another case", &PendingInPlaceReload{},
			`{"operation_id":"move","expected_store_id":"store","candidate_id":"candidate","Git_Setup_Name":"x"}`,
			"unknown field `Git_Setup_Name`"},
	}
	for _, refusal := range refused {
		err := json.Unmarshal([]byte(refusal.text), refusal.target)
		if err == nil || !strings.Contains(err.Error(), refusal.message) {
			t.Fatalf("%s: %v", refusal.name, err)
		}
	}

	var pending PendingInPlaceReload
	if err := json.Unmarshal([]byte(`{"operation_id":"move","expected_store_id":"store","candidate_id":"candidate","git_setup_name":null}`), &pending); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(pending, PendingInPlaceReload{OperationID: "move", ExpectedStoreID: "store", CandidateID: "candidate"}) {
		t.Fatalf("%#v", pending)
	}
}
