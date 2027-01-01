// Port of the tests in mj-core/src/relay/protocol.rs.

package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

func TestMemoryWirePreservesLegacyBytesAndRejectsCorruptCompression(t *testing.T) {
	legacy := `{"files":{"/MEMORY.md":"notes\n"}}`
	plain, err := UnmarshalProjectMemoryWireTreeJSON([]byte(legacy))
	if err != nil {
		t.Fatal(err)
	}
	if encoded, err := relayMarshalJSON(plain); err != nil || string(encoded) != legacy {
		t.Fatalf("legacy bytes changed: %s (%v)", encoded, err)
	}
	tree, err := ProjectMemoryWireTreeDecode(plain)
	if err != nil {
		t.Fatal(err)
	}
	compressed, err := ProjectMemoryWireTreeEncode(tree, 44)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := relayMarshalJSON(compressed)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := UnmarshalProjectMemoryWireTreeJSON(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if round, err := ProjectMemoryWireTreeDecode(decoded); err != nil || !reflect.DeepEqual(round, tree) {
		t.Fatalf("compressed tree did not round trip: %#v (%v)", round, err)
	}
	if _, err := ProjectMemoryWireTreeDecode(ProjectMemoryWireTreeGzip{Gzip: "invalid base64"}); err == nil {
		t.Fatal("invalid base64 decoded")
	}
	if _, err := ProjectMemoryWireTreeDecode(ProjectMemoryWireTreeGzip{Gzip: "e30="}); err == nil {
		t.Fatal("uncompressed bytes decoded")
	}
	gzipped, ok := compressed.(ProjectMemoryWireTreeGzip)
	if !ok {
		t.Fatal("expected gzip")
	}
	gzipped.Gzip = gzipped.Gzip[:len(gzipped.Gzip)/2]
	if _, err := ProjectMemoryWireTreeDecode(gzipped); err == nil {
		t.Fatal("truncated gzip decoded")
	}
}

// The worker writes result before payload; another encoder may not. Both
// orders decode the same, an unknown field is ignored as the derived decoder
// ignored it, and a result that contradicts the body is refused.
func TestARelayResponseDecodesInAnyFieldOrder(t *testing.T) {
	three := uint64(3)
	ok := RelayResponseEnvelope{
		RequestID:       "r",
		ProtocolVersion: 7,
		Body:            RelayResponseBodyOk{Payload: RelayResponsePayloadIdleReservation{Ordinal: &three}},
	}
	failure := UnsupportedRelayMethodResponse("r", 7, "nope")
	for _, expected := range []RelayResponseEnvelope{ok, failure} {
		written, err := relayMarshalJSON(expected)
		if err != nil {
			t.Fatal(err)
		}
		members, _, err := serdejson.Members(written)
		if err != nil {
			t.Fatal(err)
		}
		var reversed bytes.Buffer
		reversed.WriteString(`{"added_later":{"x":1}`)
		for _, member := range slices.Backward(members) {
			reversed.WriteByte(',')
			reversed.Write(member.Literal)
			reversed.WriteByte(':')
			reversed.Write(member.Value)
		}
		reversed.WriteByte('}')
		text := reversed.String()
		body := strings.Index(text, `"payload"`)
		if body < 0 {
			body = strings.Index(text, `"error"`)
		}
		if body >= strings.Index(text, `"result"`) {
			t.Fatalf("body is not before result: %s", text)
		}
		for _, text := range []string{string(written), text} {
			var decoded RelayResponseEnvelope
			if err := json.Unmarshal([]byte(text), &decoded); err != nil {
				t.Fatalf("%s: %v", text, err)
			}
			if !reflect.DeepEqual(decoded, expected) {
				t.Fatalf("%s decoded as %#v", text, decoded)
			}
		}
	}
	contradiction := `{"request_id":"r","protocol_version":7,"result":"error","payload":{"type":"idle_reservation","data":{"ordinal":null}}}`
	var decoded RelayResponseEnvelope
	if err := json.Unmarshal([]byte(contradiction), &decoded); err == nil {
		t.Fatal("a contradicting result decoded")
	}
}

// Hard-won: 390e88f94: the Rust daemon refused the Go worker's
// command_retention_state response (null where serde wants a set), so
// every session stayed "launching". encoding/json writes a nil slice or
// map as null and serde refuses null for a Vec, set or map, so each type the
// worker writes to the relay, at any depth, must write an always-present
// collection as [] or {}.
func TestRelayWireWritesEmptyCollectionsAsSerdeDoes(t *testing.T) {
	registries := []any{
		relayResponseBodyVariants, relayResponsePayloadVariants, relayErrorDetailVariants,
		relayObservationVariants, relayCommandOutcomeVariants, relayCommandVariants,
		workerEventVariants, harnessPreparationVariants, reviewerRequestVariants,
		projectMemoryTransferActionVariants, projectMemoryUploadKindVariants, projectMemoryTransferResultVariants,
	}
	// The variants of each sealed interface, so the walk follows a field
	// that holds one.
	variants := map[reflect.Type][]reflect.Type{}
	// Variants whose body serde requires: a null body is refused, as serde
	// refuses it, so they are decoded from a valid body.
	bodies := map[string]string{
		"checkpoint_mailbox_page":   `{"page":"","next_offset":null}`,
		"checkpoint_quota_input":    `{"page":"","next_offset":null}`,
		"begin_turn_snapshot":       `{"absorbed":null,"head_version":""}`,
		"begin_turn_manifest":       `{"absorbed":null,"head_version":""}`,
		"read_turn_blobs":           `{"id":"","digests":[]}`,
		"deliver":                   `{"id":"","version":""}`,
		"deliver_delta":             `{"id":"","version":""}`,
		"delivered":                 `{"outcome":"delivered"}`,
		"peer_mailbox_accepted":     `{"command_id":"","ordinal":0}`,
		"pinned_finished_keys":      `{"pins":[],"next_after":""}`,
		"subagent_requests_claimed": `{"claimed":[]}`,
		"set_review_open":           `{"open":false}`,
		"keep_s3_scanned":           `{"files":[],"skipped_symlinks":0}`,
		"keep_s3_uploaded":          `{"uploads":[]}`,
		"live_sync_progress":        `{"sequence":1}`,
		"sync_prepared":             `{"prepare_id":"","files":[],"worker_fields_ordinal":0,"git":[]}`,
		"sync_range":                `{"data":""}`,
		"record_local_handback":     `{"handback":{"command_id":"","message":"","recorded_at_ms":0}}`,
		"record_local_finish":       `{"receipt":{"completed_ordinal":0,"command_id":"","event_key":"","identity":{"kind":"turn","start_position":0,"completed_ordinal":0,"state":""}}}`,
	}
	for _, registry := range registries {
		decoders := reflect.ValueOf(registry).MapRange()
		for decoders.Next() {
			body := "null"
			if valid, ok := bodies[decoders.Key().String()]; ok {
				body = valid
			}
			results := decoders.Value().Call([]reflect.Value{reflect.ValueOf(json.RawMessage(body))})
			if !results[1].IsNil() {
				t.Fatalf("variant %v: %v", decoders.Key(), results[1])
			}
			sealed := decoders.Value().Type().Out(0)
			variants[sealed] = append(variants[sealed], results[0].Elem().Type())
		}
	}
	pending := []reflect.Type{
		reflect.TypeFor[RelayResponseEnvelope](), reflect.TypeFor[RelayEvent](),
		reflect.TypeFor[RelaySnapshot](), reflect.TypeFor[RelayOperationalState](),
		reflect.TypeFor[LiveSessionBaseline](),
	}
	for _, types := range variants {
		pending = append(pending, types...)
	}
	seen := map[reflect.Type]bool{}
	checked := 0
	for len(pending) > 0 {
		typ := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array || typ.Kind() == reflect.Map {
			if typ.Kind() == reflect.Map {
				pending = append(pending, typ.Key())
			}
			typ = typ.Elem()
		}
		if seen[typ] {
			continue
		}
		seen[typ] = true
		if typ.Kind() == reflect.Interface {
			pending = append(pending, variants[typ]...)
			continue
		}
		if typ.Kind() != reflect.Struct {
			continue
		}
		var collections []string
		for i := range typ.NumField() {
			field := typ.Field(i)
			pending = append(pending, field.Type)
			name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
			kind := field.Type.Kind()
			if !field.IsExported() || name == "-" || serdeTagHasOption(options, "omitempty") ||
				serdeTagHasOption(options, "omitzero") ||
				(kind != reflect.Map && (kind != reflect.Slice || field.Type.Elem().Kind() == reflect.Uint8)) {
				continue
			}
			if name == "" {
				name = field.Name
			}
			collections = append(collections, name)
		}
		if len(collections) == 0 {
			continue
		}
		written, err := relayMarshalJSON(reflect.New(typ).Elem().Interface())
		if err != nil {
			// A type that cannot encode its zero value would otherwise
			// drop out of this check unnoticed.
			t.Errorf("%v cannot encode its zero value, so its collections go unchecked: %v", typ, err)
			continue
		}
		checked++
		for _, name := range collections {
			if bytes.Contains(written, []byte(`"`+name+`":null`)) {
				t.Errorf("%v writes an empty %s as null: %s", typ, name, written)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no relay type holds a collection")
	}
}

// The retired-login wire types carry secrets, so they refuse exactly what
// serde refuses: nulls for fields that are not Options, keys that differ in
// case (serde ignores them, leaving the field missing), and base64 that the
// STANDARD engine would not decode.
func TestRetiredLoginWireTypesRefuseWhatSerdeRefuses(t *testing.T) {
	snapshot := func(id, bytes string) string {
		return `{"id":` + id + `,"profile_id":"p","harness":"claude","store_id":"s","login_relative_path":".credentials.json","bytes":` + bytes + `}`
	}
	response := func(fields string) string {
		return `{"type":"retired_logins","data":{` + fields + `}}`
	}
	decoded, err := UnmarshalRelayResponsePayloadJSON([]byte(response(`"logins":[` + snapshot(`"a"`, `"aGk="`) + `]`)))
	if err != nil {
		t.Fatal(err)
	}
	logins := decoded.(RelayResponsePayloadRetiredLogins)
	if len(logins.Logins) != 1 || string(logins.Logins[0].Bytes) != "hi" || logins.HasMore || logins.Deferred {
		t.Fatalf("%+v", logins)
	}
	for _, refused := range []string{
		response(`"logins":[` + snapshot(`null`, `"aGk="`) + `]`),
		response(`"logins":[` + snapshot(`"a"`, `"aG\nk="`) + `]`),
		response(`"logins":[` + snapshot(`"a"`, `"aG\rk="`) + `]`),
		response(`"logins":[` + snapshot(`"a"`, `"aGl="`) + `]`),
		response(`"logins":[` + snapshot(`"a"`, `"aGk"`) + `]`),
		response(`"logins":[` + strings.Replace(snapshot(`"a"`, `"aGk="`), `"id"`, `"ID"`, 1) + `]`),
		response(`"logins":[],"has_more":null`),
		response(`"logins":[],"deferred":null`),
		response(`"logins":null`),
		response(`"Logins":[]`),
	} {
		if value, err := UnmarshalRelayResponsePayloadJSON([]byte(refused)); err == nil {
			t.Fatalf("accepted %s as %+v", refused, value)
		}
	}

	request, err := UnmarshalRelayRequestJSON([]byte(`{"method":"ack_retired_login","params":{"id":"a","fingerprint":"f"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if ack := request.(RelayRequestAckRetiredLogin); ack.ID != "a" || ack.Fingerprint != "f" {
		t.Fatalf("%+v", ack)
	}
	for _, refused := range []string{
		`{"method":"ack_retired_login","params":{"id":null,"fingerprint":"f"}}`,
		`{"method":"ack_retired_login","params":{"id":"a","fingerprint":null}}`,
		`{"method":"ack_retired_login","params":{"ID":"a","fingerprint":"f"}}`,
	} {
		if value, err := UnmarshalRelayRequestJSON([]byte(refused)); err == nil {
			t.Fatalf("accepted %s as %+v", refused, value)
		}
	}
}

// Not a Rust test: the protocol 101 variants refuse a null for a field serde
// requires, and a missing body by serde's content key (review 41).
func TestColocatedP2PVariantsRefuseNullAndMissingFields(t *testing.T) {
	for _, refused := range []struct {
		text   string
		decode func([]byte) (any, error)
	}{
		{`{"type":"peer_mailbox_accepted","data":{"command_id":null,"ordinal":null}}`, func(data []byte) (any, error) {
			return UnmarshalRelayResponsePayloadJSON(data)
		}},
		{`{"type":"subagent_requests_claimed","data":{"claimed":null}}`, func(data []byte) (any, error) {
			return UnmarshalRelayResponsePayloadJSON(data)
		}},
		{`{"method":"claim_subagent_requests","params":{"request_ids":null}}`, func(data []byte) (any, error) {
			return UnmarshalRelayRequestJSON(data)
		}},
		{`{"type":"set_review_open","data":{"open":null}}`, func(data []byte) (any, error) {
			return UnmarshalRelayCommandJSON(data)
		}},
	} {
		if value, err := refused.decode([]byte(refused.text)); err == nil {
			t.Fatalf("accepted %s as %+v", refused.text, value)
		}
	}
	if value, err := UnmarshalRelayResponsePayloadJSON([]byte(`{"type":"subagent_requests_claimed"}`)); err == nil ||
		!strings.Contains(err.Error(), "missing field `data`") {
		t.Fatalf("%+v, %v; want missing field `data`", value, err)
	}
}

func TestLiveSyncProtocolRequiresNewWorker(t *testing.T) {
	for _, request := range []RelayRequest{
		RelayRequestPrepareSync{
			Known: []KnownFile{},
			Repositories: []SyncRepository{{
				ID:             "secondary",
				Checkout:       "/workspace/secondary",
				Primary:        false,
				OriginOverride: relayTestString("https://example.test/repo"),
				Cutoff:         &[]string{"abc"},
			}},
		},
		RelayRequestReadSyncRange{PrepareID: "p", File: "f", Offset: 0, Len: 1},
		RelayRequestReleaseSync{PrepareID: "p"},
	} {
		if got := RelayRequestMinimumProtocol(request); got != RelayLiveSyncProtocol {
			t.Fatalf("%T: minimum protocol %d, want %d", request, got, RelayLiveSyncProtocol)
		}
		if RelayRequestSupportedAt(request, RelayLiveSyncProtocol-1) {
			t.Fatalf("%T: supported before protocol %d", request, RelayLiveSyncProtocol)
		}
		if !RelayRequestSupportedAt(request, RelayLiveSyncProtocol) {
			t.Fatalf("%T: unsupported at protocol %d", request, RelayLiveSyncProtocol)
		}
		encoded, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := UnmarshalRelayRequestJSON(encoded)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(decoded, request) {
			t.Fatalf("%s decoded as %#v, want %#v", encoded, decoded, request)
		}
	}
}

func TestMultiRepoLiveProtocolResponseRoundtrip(t *testing.T) {
	answer := RelayResponsePayloadSyncPrepared{
		PrepareID:           "p",
		Files:               []SyncFile{},
		WorkerFieldsOrdinal: 7,
		Git: []RepositoryGitCapture{
			{ID: "a", Capture: GitCaptureCaptured{}},
			{ID: "b", Capture: GitCaptureFailed{Error: "failure"}},
		},
	}
	encoded, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := UnmarshalRelayResponsePayloadJSON(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, answer) {
		t.Fatalf("%s decoded as %#v, want %#v", encoded, decoded, answer)
	}
}

func relayTestString(text string) *string { return &text }

// Not a Rust test: serde requires every field of the project memory turn
// sync variants that is not an Option, so a body missing one is refused
// (review of batch 34).
func TestProjectMemoryTurnSyncVariantsRequireTheirFields(t *testing.T) {
	for _, entry := range []struct {
		body   string
		decode func([]byte) (any, error)
		field  string
	}{
		{`{"action":"begin_turn_snapshot","params":{}}`, func(data []byte) (any, error) {
			return UnmarshalProjectMemoryTransferActionJSON(data)
		}, "head_version"},
		{`{"kind":"deliver","params":{"version":"v"}}`, func(data []byte) (any, error) {
			return UnmarshalProjectMemoryUploadKindJSON(data)
		}, "id"},
		{`{"kind":"deliver","params":{"id":"i"}}`, func(data []byte) (any, error) {
			return UnmarshalProjectMemoryUploadKindJSON(data)
		}, "version"},
		{`{"action":"delivered","data":{}}`, func(data []byte) (any, error) {
			return UnmarshalProjectMemoryTransferResultJSON(data)
		}, "outcome"},
	} {
		value, err := entry.decode([]byte(entry.body))
		if err == nil || !strings.Contains(err.Error(), "missing field `"+entry.field+"`") {
			t.Fatalf("%s: %+v, %v; want missing field `%s`", entry.body, value, err, entry.field)
		}
	}
	// absorbed is an Option and may be missing.
	action, err := UnmarshalProjectMemoryTransferActionJSON([]byte(`{"action":"begin_turn_snapshot","params":{"head_version":"v"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if want := (ProjectMemoryTransferActionBeginTurnSnapshot{HeadVersion: "v"}); action != want {
		t.Fatalf("%+v, want %+v", action, want)
	}
}

// The expected texts are what a compiled Rust 1.99.1 prints for
// `format!("{:?}", text)`: the space separators, the spacing marks and
// default-ignorable letters its escape_debug does not consider printable or
// grapheme-extending, and the characters it prints as they are.
func TestRustDebugStringMatchesWhatRustPrints(t *testing.T) {
	for _, test := range []struct{ text, want string }{
		{"no\u00a0break", `"no\u{a0}break"`},
		{"ogham\u1680space", `"ogham\u{1680}space"`},
		{"en\u2000quad em\u2003space hair\u200aspace", `"en\u{2000}quad em\u{2003}space hair\u{200a}space"`},
		{"narrow\u202fnbsp medium\u205fmath ideographic\u3000space", `"narrow\u{202f}nbsp medium\u{205f}math ideographic\u{3000}space"`},
		{"line\u2028sep para\u2029sep", `"line\u{2028}sep para\u{2029}sep"`},
		{"zero\u200bwidth bom\ufeff soft\u00adhyphen", `"zero\u{200b}width bom\u{feff} soft\u{ad}hyphen"`},
		{"fill\u3164er \u115f\u1160 half\uffa0", `"fill\u{3164}er \u{115f}\u{1160} half\u{ffa0}"`},
		{"bengali\u09be musical\U0001d165", `"bengali\u{9be} musical\u{1d165}"`},
		{"kana\uff9e\uff9f cafe\u0301 \U0001F600 it's \"q\" back\\slash tab\t nul\x00", "\"kana\uff9e\uff9f cafe\\u{301} \U0001F600 it's \\\"q\\\" back\\\\slash tab\\t nul\\0\""},
		{"\ue000private \u0378unassigned", `"\u{e000}private \u{378}unassigned"`},
	} {
		if got := RustDebugString(test.text); got != test.want {
			t.Errorf("%q: %s, want %s", test.text, got, test.want)
		}
	}
}

// Go: reflect.Copy panicked on an array of one pointer-shaped element (a map
// or a pointer) that serdeCollectionsValue had to change.
func TestSerdeCollectionsWalksArraysOfPointerShapedElements(t *testing.T) {
	type holder struct {
		Items []string `json:"items"`
	}
	for name, test := range map[string]struct {
		value any
		want  string
	}{
		"a nil map becomes {}":           {[1]map[string]int{nil}, `[{}]`},
		"a pointer to a nil slice":       {[1]*holder{{}}, `[{"items":[]}]`},
		"a nil pointer stays null":       {[1]*holder{nil}, `[null]`},
		"a nil slice in a larger array":  {[2][]int{{1}, nil}, `[[1],[]]`},
		"an array already complete":      {[2]string{"a", "b"}, `["a","b"]`},
		"a nested map in an array's map": {[1]map[string]map[string]int{{"k": nil}}, `[{"k":{}}]`},
	} {
		encoded, err := SerdeJSON(test.value)
		if err != nil || string(encoded) != test.want {
			t.Errorf("%s: %s, %v; want %s", name, encoded, err, test.want)
		}
	}
}

// relayTestObject is value's serde_json::to_value: its wire form as a decoded
// JSON object.
func relayTestObject(t *testing.T, value any) map[string]any {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]any
	if err := json.Unmarshal(encoded, &object); err != nil {
		t.Fatal(err)
	}
	return object
}

func TestPrepareSyncReportDirectoriesAreBackwardCompatible(t *testing.T) {
	old := `{"method":"prepare_sync","params":{"known":[],"repositories":[]}}`
	decoded, err := UnmarshalRelayRequestJSON([]byte(old))
	if err != nil {
		t.Fatal(err)
	}
	if prepare, ok := decoded.(RelayRequestPrepareSync); !ok || prepare.ReportDirectories != nil {
		t.Fatalf("decoded %#v", decoded)
	}
	var wantOld map[string]any
	if err := json.Unmarshal([]byte(old), &wantOld); err != nil {
		t.Fatal(err)
	}
	if got := relayTestObject(t, decoded); !reflect.DeepEqual(got, wantOld) {
		t.Fatalf("re-encoded as %#v, want %#v", got, wantOld)
	}
	unmanaged := SyncRepository{ID: "raw", Checkout: "/raw"}
	wire := relayTestObject(t, unmanaged)
	if _, present := wire["managed"]; present {
		t.Fatalf("an unmanaged repository wrote managed: %#v", wire)
	}
	encoded, err := json.Marshal(unmanaged)
	if err != nil {
		t.Fatal(err)
	}
	var roundTripped SyncRepository
	if err := json.Unmarshal(encoded, &roundTripped); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(roundTripped, unmanaged) {
		t.Fatalf("decoded %#v, want %#v", roundTripped, unmanaged)
	}
	managed := unmanaged
	managed.Managed = true
	encoded, err = json.Marshal(managed)
	if err != nil {
		t.Fatal(err)
	}
	if wire := relayTestObject(t, managed); wire["managed"] != true {
		t.Fatalf("managed = %v", wire["managed"])
	}
	roundTripped = SyncRepository{}
	if err := json.Unmarshal(encoded, &roundTripped); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(roundTripped, managed) {
		t.Fatalf("decoded %#v, want %#v", roundTripped, managed)
	}
	current := RelayRequestPrepareSync{
		Known: []KnownFile{},
		Repositories: []SyncRepository{{
			ID:             "repo",
			Checkout:       "/repo",
			Primary:        true,
			AcceptedOrigin: AcceptedOrigin{Kind: AcceptedOriginKindNoOrigin},
		}},
		ReportDirectories: &[]string{"/reports/child"},
	}
	encoded, err = json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	var params struct {
		Params struct {
			ReportDirectories []string `json:"report_directories"`
		} `json:"params"`
	}
	if err := json.Unmarshal(encoded, &params); err != nil || params.Params.ReportDirectories[0] != "/reports/child" {
		t.Fatalf("%s: %v", encoded, err)
	}
	decodedCurrent, err := UnmarshalRelayRequestJSON(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decodedCurrent, current) {
		t.Fatalf("decoded %#v, want %#v", decodedCurrent, current)
	}
	legacy := RelayRequestEnvelope{RequestID: "old-worker", ProtocolVersion: RelayLiveSyncProtocol, Request: current}
	encoded, err = json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var legacyWire struct {
		Request struct {
			Params map[string]json.RawMessage `json:"params"`
		} `json:"request"`
	}
	if err := json.Unmarshal(encoded, &legacyWire); err != nil {
		t.Fatal(err)
	}
	if _, present := legacyWire.Request.Params["report_directories"]; present {
		t.Fatalf("an old worker was sent report_directories: %s", encoded)
	}
	var repositories []map[string]json.RawMessage
	if err := json.Unmarshal(legacyWire.Request.Params["repositories"], &repositories); err != nil {
		t.Fatal(err)
	}
	if _, present := repositories[0]["accepted_origin"]; present {
		t.Fatalf("an old worker was sent accepted_origin: %s", encoded)
	}
}

// Borrowed (#1873) follows managed: the envelope strips it below the
// protocol that carries it, an unborrowed repository omits it, and a
// worker from before it reads the omitted form as false.
func TestBorrowedSyncRepositoryIsVersioned(t *testing.T) {
	unborrowed := SyncRepository{ID: "raw", Checkout: "/raw"}
	wire := relayTestObject(t, unborrowed)
	if _, present := wire["borrowed"]; present {
		t.Fatalf("an unborrowed repository wrote borrowed: %#v", wire)
	}
	borrowedRepo := unborrowed
	borrowedRepo.Borrowed = true
	encoded, err := json.Marshal(borrowedRepo)
	if err != nil {
		t.Fatal(err)
	}
	if wire := relayTestObject(t, borrowedRepo); wire["borrowed"] != true {
		t.Fatalf("borrowed = %v", wire["borrowed"])
	}
	var roundTripped SyncRepository
	if err := json.Unmarshal(encoded, &roundTripped); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(roundTripped, borrowedRepo) {
		t.Fatalf("decoded %#v, want %#v", roundTripped, borrowedRepo)
	}
	for _, version := range []uint32{RelaySyncRepositoryBorrowedProtocol - 1, RelaySyncRepositoryBorrowedProtocol} {
		envelope := RelayRequestEnvelope{
			RequestID:       "test",
			ProtocolVersion: version,
			Request: RelayRequestPrepareSync{
				Known:        []KnownFile{},
				Repositories: []SyncRepository{{ID: "repo", Checkout: "/repo", Primary: true, Borrowed: true}},
			},
		}
		encoded, err := json.Marshal(envelope)
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Request struct {
				Params struct {
					Repositories []map[string]json.RawMessage `json:"repositories"`
				} `json:"params"`
			} `json:"request"`
		}
		if err := json.Unmarshal(encoded, &wire); err != nil {
			t.Fatal(err)
		}
		_, present := wire.Request.Params.Repositories[0]["borrowed"]
		if present != (version >= RelaySyncRepositoryBorrowedProtocol) {
			t.Fatalf("protocol %d wrote borrowed = %v: %s", version, present, encoded)
		}
	}
	old := `{"method":"prepare_sync","params":{"known":[],"repositories":[{"id":"repo","checkout":"/repo","primary":true,"cutoff":null,"origin_override":null}]}}`
	decoded, err := UnmarshalRelayRequestJSON([]byte(old))
	if err != nil {
		t.Fatal(err)
	}
	prepare, ok := decoded.(RelayRequestPrepareSync)
	if !ok || len(prepare.Repositories) != 1 || prepare.Repositories[0].Borrowed {
		t.Fatalf("decoded %#v", decoded)
	}
}

func TestManagedSyncRepositoryIsVersioned(t *testing.T) {
	for _, version := range []uint32{RelayManagedWorktreeSyncProtocol - 1, RelayManagedWorktreeSyncProtocol} {
		envelope := RelayRequestEnvelope{
			RequestID:       "test",
			ProtocolVersion: version,
			Request: RelayRequestPrepareSync{
				Known:        []KnownFile{},
				Repositories: []SyncRepository{{ID: "repo", Checkout: "/repo", Primary: true, Managed: true}},
			},
		}
		encoded, err := json.Marshal(envelope)
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Request struct {
				Params struct {
					Repositories []map[string]json.RawMessage `json:"repositories"`
				} `json:"params"`
			} `json:"request"`
		}
		if err := json.Unmarshal(encoded, &wire); err != nil {
			t.Fatal(err)
		}
		_, present := wire.Request.Params.Repositories[0]["managed"]
		if present != (version >= RelayManagedWorktreeSyncProtocol) {
			t.Fatalf("protocol %d wrote managed = %v: %s", version, present, encoded)
		}
	}
}

// Not a Rust test: serde_json's Map::remove, which the protocol downgrade of
// a PrepareSync envelope uses, swaps the last member into the removed
// member's place when serde_json keeps insertion order, so the bytes an older
// worker reads are in that order.
func TestAProtocolDowngradeRemovesMembersAsSerdeJSONDoes(t *testing.T) {
	envelope := RelayRequestEnvelope{
		RequestID:       "old-worker",
		ProtocolVersion: RelayLiveSyncProtocol,
		Request: RelayRequestPrepareSync{
			Known: []KnownFile{},
			Repositories: []SyncRepository{{
				ID:             "repo",
				Checkout:       "/repo",
				Primary:        true,
				Managed:        true,
				AcceptedOrigin: AcceptedOrigin{Kind: AcceptedOriginKindNoOrigin},
				Cutoff:         &[]string{"abc"},
			}},
			ReportDirectories: &[]string{"/reports/child"},
		},
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"request_id":"old-worker","protocol_version":104,"request":{"method":"prepare_sync","params":` +
		`{"known":[],"repositories":[{"id":"repo","checkout":"/repo","primary":true,"cutoff":["abc"],"origin_override":null}]}}}`
	if string(encoded) != want {
		t.Fatalf("wrote\n%s\nwant\n%s", encoded, want)
	}
}

func TestQuiescenceRequestRequiresProtocol107(t *testing.T) {
	request := RelayRequestRequestQuiesce{
		Operation:        "operation",
		Checkout:         "/checkout",
		ChildSessions:    []string{"child"},
		BarrierCommandID: "barrier",
		Expected:         RelayCursor{Ordinal: 7, Digest: "digest"},
	}
	if RelayRequestSupportedAt(request, 106) {
		t.Fatal("supported at protocol 106")
	}
	if !RelayRequestSupportedAt(request, 107) {
		t.Fatal("unsupported at protocol 107")
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := UnmarshalRelayRequestJSON(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, request) {
		t.Fatalf("decoded %#v, want %#v", decoded, request)
	}
}

func TestIdleMoveProtocol(t *testing.T) {
	for _, request := range []RelayRequest{
		RelayRequestRequestQuiesce{IdleFor: MovePurposeManual, ChildSessions: []string{}},
		RelayRequestRestartHarnessInPlace{IdleFor: MovePurposeQuotaRetry, LaunchConfig: workerLaunchMustDecode(t, workerLaunchJSON())},
	} {
		if RelayRequestSupportedAt(request, 124) || !RelayRequestSupportedAt(request, 125) {
			t.Fatalf("%T requires the worker's final activity check", request)
		}
		wire, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := UnmarshalRelayRequestJSON(wire)
		if err != nil || RelayRequestMinimumProtocol(decoded) != RelayIdleMoveProtocol {
			t.Fatalf("%T lost its activity check on the wire: %v", request, err)
		}
	}
}

func TestLoginRecoveryMoveProtocol(t *testing.T) {
	for _, request := range []RelayRequest{
		RelayRequestRequestQuiesce{IdleFor: MovePurposeLoginRecovery, ChildSessions: []string{}},
		RelayRequestRestartHarnessInPlace{IdleFor: MovePurposeLoginRecovery, LaunchConfig: workerLaunchMustDecode(t, workerLaunchJSON())},
	} {
		if RelayRequestSupportedAt(request, RelayLoginRecoveryMoveProtocol-1) || !RelayRequestSupportedAt(request, RelayLoginRecoveryMoveProtocol) {
			t.Fatalf("%T must require protocol %d", request, RelayLoginRecoveryMoveProtocol)
		}
		wire, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := UnmarshalRelayRequestJSON(wire)
		if err != nil || RelayRequestMinimumProtocol(decoded) != RelayLoginRecoveryMoveProtocol {
			t.Fatalf("%T lost its login recovery purpose on the wire: %v", request, err)
		}
	}
	if got, ok := SourceCutMachineRequiredProtocol(MovePurposeLoginRecovery, false, false, false); !ok || got != RelayLoginRecoveryMoveProtocol {
		t.Fatalf("source cut requires protocol %d, %v", got, ok)
	}
}

func TestAtomicSuspendWireAndProtocolVersion(t *testing.T) {
	stop := RelayRequestRequestQuiesce{IdleSuspend: true, ChildSessions: []string{}}
	if RelayRequestSupportedAt(stop, 120) || !RelayRequestSupportedAt(stop, 121) {
		t.Fatal("idle stop requires protocol 121")
	}
	wire, err := json.Marshal(stop)
	if err != nil {
		t.Fatal(err)
	}
	gotStop, err := UnmarshalRelayRequestJSON(wire)
	if err != nil || !reflect.DeepEqual(gotStop, stop) {
		t.Fatalf("idle stop decoded as %#v: %v", gotStop, err)
	}
	request := RelayRequestReserveSuspendIdle{CommandID: "c"}
	if got := RelayRequestMethodName(request); got != "reserve_suspend_idle" {
		t.Fatalf("method %q", got)
	}
	if got := RelayRequestMinimumProtocol(request); got != RelayAtomicSuspendProtocol {
		t.Fatalf("minimum protocol %d", got)
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := UnmarshalRelayRequestJSON(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := decoded.(RelayRequestReserveSuspendIdle); !ok || got.CommandID != "c" {
		t.Fatalf("decoded %#v", decoded)
	}
	description := "monitor"
	payload := RelayResponsePayloadSuspendReservation{
		Refused: SuspendBusyReasonLiveMonitor{Count: 1, Description: &description},
	}
	encoded, err = json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	decodedPayload, err := UnmarshalRelayResponsePayloadJSON(encoded)
	if err != nil {
		t.Fatal(err)
	}
	reservation, ok := decodedPayload.(RelayResponsePayloadSuspendReservation)
	if !ok {
		t.Fatalf("decoded %#v", decodedPayload)
	}
	if monitor, ok := reservation.Refused.(SuspendBusyReasonLiveMonitor); !ok || monitor.Count != 1 {
		t.Fatalf("refused %#v", reservation.Refused)
	}
}

// Not a Rust test: serde writes AcceptedOrigin adjacently tagged (type, url)
// and SyncRepository skips the default, and the retained capture is a
// "retained" variant carrying the checkout.
func TestAcceptedOriginAndRetainedCaptureWireForms(t *testing.T) {
	for _, origin := range []struct {
		value AcceptedOrigin
		wire  string
	}{
		{AcceptedOrigin{}, `{"type":"not_accepted"}`},
		{AcceptedOrigin{Kind: AcceptedOriginKindURL, URL: "https://example.test/repo"}, `{"type":"url","url":"https://example.test/repo"}`},
		{AcceptedOrigin{Kind: AcceptedOriginKindNoOrigin}, `{"type":"no_origin"}`},
		{AcceptedOrigin{Kind: AcceptedOriginKindPresentURLUnknown}, `{"type":"present_url_unknown"}`},
	} {
		encoded, err := json.Marshal(origin.value)
		if err != nil || string(encoded) != origin.wire {
			t.Fatalf("wrote %s (%v), want %s", encoded, err, origin.wire)
		}
		var decoded AcceptedOrigin
		if err := json.Unmarshal([]byte(origin.wire), &decoded); err != nil || decoded != origin.value {
			t.Fatalf("%s decoded as %#v (%v)", origin.wire, decoded, err)
		}
	}
	for _, refused := range []string{`{"type":"url"}`, `{"type":"url","url":null}`, `{"type":"no_origin","url":"x"}`, `{"type":"other"}`, `null`} {
		var decoded AcceptedOrigin
		if err := json.Unmarshal([]byte(refused), &decoded); err == nil {
			t.Fatalf("%s decoded as %#v", refused, decoded)
		}
	}
	encoded, err := json.Marshal(SyncRepository{ID: "r", Checkout: "/r", AcceptedOrigin: AcceptedOrigin{Kind: AcceptedOriginKindNoOrigin}})
	const wantRepository = `{"id":"r","checkout":"/r","primary":false,"origin_override":null,"accepted_origin":{"type":"no_origin"},"cutoff":null}`
	if err != nil || string(encoded) != wantRepository {
		t.Fatalf("wrote %s (%v), want %s", encoded, err, wantRepository)
	}
	var withNull SyncRepository
	if err := json.Unmarshal([]byte(`{"id":"r","checkout":"/r","primary":false,"origin_override":null,"accepted_origin":null,"cutoff":null}`), &withNull); err == nil {
		t.Fatal("a null accepted_origin decoded")
	}

	retained := RepositoryGitCapture{ID: "a", Capture: GitCaptureRetained{Checkout: "/retained"}}
	encoded, err = json.Marshal(retained)
	const wantCapture = `{"id":"a","capture":{"type":"retained","checkout":"/retained"}}`
	if err != nil || string(encoded) != wantCapture {
		t.Fatalf("wrote %s (%v), want %s", encoded, err, wantCapture)
	}
	var decodedCapture RepositoryGitCapture
	if err := json.Unmarshal(encoded, &decodedCapture); err != nil || !reflect.DeepEqual(decodedCapture, retained) {
		t.Fatalf("decoded %#v (%v)", decodedCapture, err)
	}
}

func TestStackedReviewFieldsGateProtocolAndRoundTrip(t *testing.T) {
	capture := func(defaultBase bool, repositories *[]string) RelayRequest {
		return RelayRequestReviewer{Request: ReviewerRequestCaptureDelta{
			Repositories: repositories,
			Scope:        CaptureScopePushableCommits,
			Baselines:    map[string]string{},
			DefaultBase:  defaultBase,
		}}
	}
	empty := []string{}
	if got := RelayRequestMinimumProtocol(capture(false, nil)); got != 43 {
		t.Fatalf("got %d", got)
	}
	if got := RelayRequestMinimumProtocol(capture(false, &empty)); got != 49 {
		t.Fatalf("got %d", got)
	}
	if got := RelayRequestMinimumProtocol(capture(true, nil)); got != 108 {
		t.Fatalf("got %d", got)
	}
	for _, row := range []struct {
		overridden bool
		expected   uint32
	}{{false, 43}, {true, 52}} {
		for _, stacked := range []map[string]string{nil, {"/repo": strings.Repeat("a", 40)}} {
			var request ReviewerRequest = ReviewerRequestRecordReviewed{Trees: map[string][2]string{}, Stacked: stacked}
			if row.overridden {
				request = ReviewerRequestRecordOverridden{Trees: map[string][2]string{}, Stacked: stacked}
			}
			want := row.expected
			if len(stacked) != 0 {
				want = 108
			}
			if got := RelayRequestMinimumProtocol(RelayRequestReviewer{Request: request}); got != want {
				t.Fatalf("overridden=%v stacked=%v: got %d, want %d", row.overridden, stacked, got, want)
			}
		}
	}
	var delta RepoDelta
	encoded, err := json.Marshal(delta)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), `"stacked"`) {
		t.Fatalf("%s", encoded)
	}
	stacked := strings.Repeat("a", 40)
	delta.Stacked = &stacked
	encoded, err = json.Marshal(delta)
	if err != nil {
		t.Fatal(err)
	}
	var decoded RepoDelta
	if err := json.Unmarshal(encoded, &decoded); err != nil || !reflect.DeepEqual(decoded, delta) {
		t.Fatalf("decoded = %+v (%v)", decoded, err)
	}
}

func TestOverrideTreesProtocolAndRoundTrip(t *testing.T) {
	capture := ReviewerRequestCaptureDelta{Scope: CaptureScopeOverrideTrees, Repositories: &[]string{"/repo"}, Baselines: map[string]string{}, DefaultBase: true, ChainHeads: map[string]string{"/repo": "head"}}
	request := RelayRequestReviewer{Request: capture}
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := UnmarshalRelayRequestJSON(encoded)
	if err != nil || !reflect.DeepEqual(decoded, request) || RelayRequestSupportedAt(decoded, 121) || !RelayRequestSupportedAt(decoded, 122) {
		t.Fatalf("override scope: %#v, %v", decoded, err)
	}
	if err := json.Unmarshal([]byte(`{}`), &capture); err != nil || capture.Scope != CaptureScopePushableCommits {
		t.Fatalf("legacy scope: %#v, %v", capture, err)
	}
}

func TestReviewLandingFieldsGateProtocolAndRoundTrip(t *testing.T) {
	capture := func(heads map[string]string) RelayRequest {
		return RelayRequestReviewer{Request: ReviewerRequestCaptureDelta{
			Scope:      CaptureScopePushableCommits,
			Baselines:  map[string]string{},
			ChainHeads: heads,
		}}
	}
	for _, heads := range []map[string]string{nil, {}} {
		if got := RelayRequestMinimumProtocol(capture(heads)); got != 43 {
			t.Fatalf("heads %v: minimum protocol %d, want 43", heads, got)
		}
	}
	heads := map[string]string{"/repo": strings.Repeat("a", 40)}
	request := capture(heads)
	if got := RelayRequestMinimumProtocol(request); got != RelayReviewLandingProtocol {
		t.Fatalf("a capture with chain heads needs protocol %d, got %d", RelayReviewLandingProtocol, got)
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := UnmarshalRelayRequestJSON(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, request) {
		t.Fatalf("decoded %#v, want %#v", decoded, request)
	}
	response := RelayResponsePayloadReviewDelta{Repositories: []RepoDelta{}, LandedRoots: []string{"/repo"}}
	encoded, err = json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	decodedResponse, err := UnmarshalRelayResponsePayloadJSON(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decodedResponse, response) {
		t.Fatalf("decoded %#v, want %#v", decodedResponse, response)
	}
}

func TestLegacyPushFindingsDefaultToNoStackedRoots(t *testing.T) {
	var record PushFindingsRecord
	if err := json.Unmarshal([]byte(`{"review_id":"old", "trees":{}, "synthesis":"findings"}`), &record); err != nil {
		t.Fatal(err)
	}
	if len(record.Stacked) != 0 || len(record.BaseCommits) != 0 {
		t.Fatalf("record = %+v", record)
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &members); err != nil {
		t.Fatal(err)
	}
	if _, ok := members["base_commits"]; ok {
		t.Fatalf("%s", encoded)
	}
	if _, ok := members["stacked"]; ok {
		t.Fatalf("%s", encoded)
	}
}

func TestDeltaTransferRequestsNeedProtocol111AndBlobRequestsFillExactlyOneFrame(t *testing.T) {
	delta := RelayProjectMemoryDeltaProtocol
	transfer := func(action ProjectMemoryTransferAction) RelayRequest {
		return RelayRequestProjectMemoryTransfer{Action: action}
	}
	version := TreeVersion("v")
	for _, request := range []RelayRequest{
		transfer(ProjectMemoryTransferActionBeginTurnManifest{HeadVersion: version}),
		transfer(ProjectMemoryTransferActionReadTurnBlobs{ID: "h", Digests: []string{}}),
		transfer(ProjectMemoryTransferActionBeginUpload{Kind: ProjectMemoryUploadKindDeliverDelta{ID: "h", Version: version}}),
	} {
		if got := RelayRequestMinimumProtocol(request); got != delta {
			t.Fatalf("%T: minimum %d", request, got)
		}
		if RelayRequestSupportedAt(request, delta-1) || !RelayRequestSupportedAt(request, delta) {
			t.Fatalf("%T: wrong support", request)
		}
	}
	// The whole-tree turn sync older workers speak keeps its version.
	for _, request := range []RelayRequest{
		transfer(ProjectMemoryTransferActionBeginTurnSnapshot{HeadVersion: version}),
		transfer(ProjectMemoryTransferActionBeginUpload{Kind: ProjectMemoryUploadKindDeliver{ID: "h", Version: version}}),
	} {
		if got := RelayRequestMinimumProtocol(request); got != RelayProjectMemoryTurnSyncProtocol {
			t.Fatalf("%T: minimum %d", request, got)
		}
	}

	requestID, handout := "relay-0123456789abcdef-18446744073709551615", "handout-1"
	most, err := ProjectMemoryReadBlobsMaxDigests(delta, requestID, handout)
	if err != nil {
		t.Fatal(err)
	}
	if most <= 1000 {
		t.Fatalf("most = %d", most)
	}
	frameWith := func(count int) int {
		digests := make([]string, count)
		for i := range digests {
			digests[i] = strings.Repeat("f", 64)
		}
		encoded, err := relayMarshalJSON(RelayRequestEnvelope{
			RequestID:       requestID,
			ProtocolVersion: delta,
			Request:         transfer(ProjectMemoryTransferActionReadTurnBlobs{ID: handout, Digests: digests}),
		})
		if err != nil {
			t.Fatal(err)
		}
		return len(encoded) + 1
	}
	if frameWith(most) > MaxFrameBytes {
		t.Fatalf("%d digests overflow the frame", most)
	}
	if frameWith(most+1) <= MaxFrameBytes {
		t.Fatalf("%d digests still fit the frame", most+1)
	}
}

func TestGzipJSONRoundtripsPastAPipeBufferAndRejectsTruncation(t *testing.T) {
	batch := ProjectMemoryBlobBatch{Blobs: map[string]string{}}
	for index := 0; index < 64; index++ {
		content := strings.Repeat(fmt.Sprintf("memory note %d\n", index), 500)
		batch.Blobs[FileContentDigest(content)] = content
	}
	plain, err := json.Marshal(batch)
	if err != nil {
		t.Fatal(err)
	}
	if len(plain) <= 64*1024 {
		t.Fatalf("batch is %d bytes", len(plain))
	}
	compressed, err := EncodeGzipJSON(batch)
	if err != nil {
		t.Fatal(err)
	}
	if len(compressed) >= len(plain)/4 {
		t.Fatalf("compressed to %d of %d bytes", len(compressed), len(plain))
	}
	var decoded ProjectMemoryBlobBatch
	if err := DecodeGzipJSON(compressed, &decoded); err != nil || !reflect.DeepEqual(decoded, batch) {
		t.Fatalf("decoded = %v", err)
	}
	var truncated ProjectMemoryBlobBatch
	if DecodeGzipJSON(compressed[:len(compressed)-20], &truncated) == nil {
		t.Fatal("a truncated stream must not decode")
	}
	var other ProjectMemoryDeliverDelta
	if DecodeGzipJSON(compressed, &other) == nil {
		t.Fatal("a different shape must not decode")
	}
}

// oldSuspendBusyReason is the enum as a worker that predates `detail` shipped
// it: the kind, and the count of the two variants that carry one.
type oldSuspendBusyReason struct {
	Kind  string `json:"kind"`
	Count int    `json:"count,omitempty"`
}

func TestBusyReasonDetailsAreCompatibleBothWays(t *testing.T) {
	decodeNew := func(text string) SuspendBusyReason {
		t.Helper()
		reason, err := UnmarshalSuspendBusyReasonJSON([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		return reason
	}
	encode := func(reason SuspendBusyReason) string {
		t.Helper()
		encoded, err := json.Marshal(reason)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	decodeOld := func(text string) oldSuspendBusyReason {
		t.Helper()
		var old oldSuspendBusyReason
		if err := json.Unmarshal([]byte(text), &old); err != nil {
			t.Fatal(err)
		}
		return old
	}
	detail := func(text string) *string { return &text }

	old := decodeNew(`{"kind":"running_or_starting_turn"}`)
	if !reflect.DeepEqual(old, SuspendBusyReason(SuspendBusyReasonRunningOrStartingTurn{})) {
		t.Fatalf("old = %#v", old)
	}
	if got := encode(old); got != `{"kind":"running_or_starting_turn"}` {
		t.Fatalf("got %s", got)
	}
	var newReason SuspendBusyReason = SuspendBusyReasonRunningOrStartingTurn{Detail: detail("tool call in flight")}
	text := encode(newReason)
	if got := decodeOld(text); got != (oldSuspendBusyReason{Kind: "running_or_starting_turn"}) {
		t.Fatalf("old reads %+v", got)
	}
	if got := decodeNew(text); !reflect.DeepEqual(got, newReason) {
		t.Fatalf("new reads %#v", got)
	}
	if newReason.String() != "tool call in flight" || old.String() != "a turn is running or starting" {
		t.Fatalf("%q, %q", newReason.String(), old.String())
	}

	old = decodeNew(`{"kind":"unknown_background_work"}`)
	if !reflect.DeepEqual(old, SuspendBusyReason(SuspendBusyReasonUnknownBackgroundWork{})) {
		t.Fatalf("old = %#v", old)
	}
	if got := encode(old); got != `{"kind":"unknown_background_work"}` {
		t.Fatalf("got %s", got)
	}
	if old.String() != "background work inventory is unknown" {
		t.Fatal(old.String())
	}
	newReason = SuspendBusyReasonUnknownBackgroundWork{Detail: detail("goal state not reported")}
	text = encode(newReason)
	if got := decodeOld(text); got != (oldSuspendBusyReason{Kind: "unknown_background_work"}) {
		t.Fatalf("old reads %+v", got)
	}
	if got := decodeNew(text); !reflect.DeepEqual(got, newReason) {
		t.Fatalf("new reads %#v", got)
	}
	if newReason.String() != "goal state not reported" {
		t.Fatal(newReason.String())
	}

	for _, row := range []struct {
		json      string
		oldReason oldSuspendBusyReason
		new       SuspendBusyReason
		fixed     string
	}{
		{`{"kind":"queued_prompts","count":2}`, oldSuspendBusyReason{Kind: "queued_prompts", Count: 2},
			SuspendBusyReasonQueuedPrompts{Count: 2, Detail: detail("two prompts waiting")}, "2 queued prompt(s)"},
		{`{"kind":"undelivered_mailbox","count":2}`, oldSuspendBusyReason{Kind: "undelivered_mailbox", Count: 2},
			SuspendBusyReasonUndeliveredMailbox{Count: 2, Detail: detail("two events waiting")}, "2 undelivered mailbox event(s)"},
		{`{"kind":"review_in_progress"}`, oldSuspendBusyReason{Kind: "review_in_progress"},
			SuspendBusyReasonReviewInProgress{Detail: detail("review running")}, "a review is in progress"},
		{`{"kind":"active_checkpoint_barrier"}`, oldSuspendBusyReason{Kind: "active_checkpoint_barrier"},
			SuspendBusyReasonActiveCheckpointBarrier{Detail: detail("reservation cancelled")}, "a checkpoint barrier is active"},
	} {
		old := decodeNew(row.json)
		if got := encode(old); got != row.json {
			t.Fatalf("got %s, want %s", got, row.json)
		}
		if old.String() != row.fixed {
			t.Fatalf("old displays %q", old.String())
		}
		text := encode(row.new)
		if got := decodeOld(text); got != row.oldReason {
			t.Fatalf("old reads %+v, want %+v", got, row.oldReason)
		}
		if got := decodeNew(text); !reflect.DeepEqual(got, row.new) {
			t.Fatalf("new reads %#v", got)
		}
		if row.new.String() == row.fixed {
			t.Fatalf("detail %q did not replace the fixed text", row.new.String())
		}
	}
}

// The session terminal is spoken from protocol 115 on, and what a daemon
// sends an older worker is unchanged by it: an idle reservation that is not
// marked as unrequested is the same bytes as before, which a worker
// that refuses unknown fields still accepts.
func TestSessionTerminalRequiresProtocol115AndLeavesOlderReservationsUnchanged(t *testing.T) {
	request := RelayRequestSessionTerminal{Operation: RelaySessionTerminalRead, TerminalID: "t", After: 7}
	if got := RelayRequestMethodName(request); got != "session_terminal" {
		t.Fatalf("method %q", got)
	}
	if RelayRequestSupportedAt(request, RelaySessionTerminalProtocol-1) || !RelayRequestSupportedAt(request, RelaySessionTerminalProtocol) {
		t.Fatalf("a session terminal request must need protocol %d exactly", RelaySessionTerminalProtocol)
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := UnmarshalRelayRequestJSON(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := decoded.(RelayRequestSessionTerminal); !ok || got != request {
		t.Fatalf("decoded %#v", decoded)
	}
	failure := "no pseudo-terminal"
	payload := RelayResponsePayloadSessionTerminal{TerminalID: "t", Offset: 7, Data: "aGk=", Reset: true, Exited: true, ExitCode: 3, Failure: &failure}
	encoded, err = json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	decodedPayload, err := UnmarshalRelayResponsePayloadJSON(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := decodedPayload.(RelayResponsePayloadSessionTerminal); !ok || got.TerminalID != "t" || got.Offset != 7 || got.Data != "aGk=" || !got.Reset || !got.Exited || got.ExitCode != 3 || got.Failure == nil || *got.Failure != failure {
		t.Fatalf("decoded %#v", decodedPayload)
	}

	plain, err := json.Marshal(RelayRequestReserveIdle{CommandID: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if string(plain) != `{"method":"reserve_idle","params":{"command_id":"c"}}` {
		t.Fatalf("a reservation an older worker must still accept changed: %s", plain)
	}
	marked, err := json.Marshal(RelayRequestReserveIdle{CommandID: "c", Unrequested: true})
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := UnmarshalRelayRequestJSON(marked)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := reservation.(RelayRequestReserveIdle); !ok || !got.Unrequested || got.CommandID != "c" {
		t.Fatalf("decoded %#v", reservation)
	}
}

// A session terminal write's viewer attachment and sequence round-trip from
// protocol 123, while an older worker receives the same write without them.
func TestSessionTerminalInputIdentityRoundTripsAndIsStrippedForOlderWorkers(t *testing.T) {
	request := RelayRequestSessionTerminal{
		Operation: RelaySessionTerminalWrite, TerminalID: "t", Data: "eA==",
		InputAttachment: "viewer-a", InputSequence: 7,
	}
	if got := RelayRequestMinimumProtocol(request); got != RelaySessionTerminalProtocol {
		t.Fatalf("minimum protocol = %d, want %d", got, RelaySessionTerminalProtocol)
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := UnmarshalRelayRequestJSON(encoded)
	if err != nil || decoded != request {
		t.Fatalf("decoded %#v, %v", decoded, err)
	}
	current := RelayRequestEnvelope{RequestID: "current", ProtocolVersion: RelaySessionTerminalInputProtocol, Request: request}
	wire, err := json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(wire), `"input_attachment":"viewer-a"`) || !strings.Contains(string(wire), `"input_sequence":7`) {
		t.Fatalf("current worker wire = %s", wire)
	}
	older := RelayRequestEnvelope{RequestID: "older", ProtocolVersion: RelaySessionTerminalInputProtocol - 1, Request: request}
	wire, err = json.Marshal(older)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), "input_attachment") || strings.Contains(string(wire), "input_sequence") {
		t.Fatalf("older worker wire = %s", wire)
	}
	var envelope struct {
		Request json.RawMessage `json:"request"`
	}
	if err := json.Unmarshal(wire, &envelope); err != nil {
		t.Fatal(err)
	}
	legacy, err := UnmarshalRelayRequestJSON(envelope.Request)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := legacy.(RelayRequestSessionTerminal); !ok || got.InputAttachment != "" || got.InputSequence != 0 {
		t.Fatalf("older worker decoded %#v", legacy)
	}
}

// The unreadable-history flag rides the Desynchronized detail: present it
// decodes true, absent (an older worker) it decodes false, and an older
// build without the field still decodes the flagged detail.
func TestDesynchronizedDetailUnreadableHistoryFlag(t *testing.T) {
	base := `"kind":"desynchronized","requested_after":2,"requested_digest":"prev","earliest_available":3,"earliest_digest":"next","latest":3,"latest_digest":"next"`
	for _, row := range []struct {
		json string
		want bool
	}{
		{`{` + base + `,"unreadable_history":true}`, true},
		{`{` + base + `}`, false},
	} {
		decoded, err := UnmarshalRelayErrorDetailJSON([]byte(row.json))
		if err != nil {
			t.Fatal(err)
		}
		detail, ok := decoded.(RelayErrorDetailDesynchronized)
		if !ok {
			t.Fatalf("wrong detail %#v", decoded)
		}
		if detail.UnreadableHistory != row.want {
			t.Fatalf("%s: UnreadableHistory = %v, want %v", row.json, detail.UnreadableHistory, row.want)
		}
	}
	// An older build's struct has no such field; the flagged detail must
	// still decode there (unknown keys ignored), or this field could not
	// ship in the detail.
	type legacyDesynchronized struct {
		RequestedAfter    uint64 `json:"requested_after"`
		RequestedDigest   string `json:"requested_digest"`
		EarliestAvailable uint64 `json:"earliest_available"`
		EarliestDigest    string `json:"earliest_digest"`
		Latest            uint64 `json:"latest"`
		LatestDigest      string `json:"latest_digest"`
	}
	var legacy legacyDesynchronized
	if err := json.Unmarshal([]byte(`{`+base+`,"unreadable_history":true}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.EarliestAvailable != 3 {
		t.Fatalf("legacy decode = %+v", legacy)
	}
	// Encoding omits the flag when false, as omitempty promises, so an
	// ordinary desynchronization stays byte-identical to older builds.
	encoded, err := relayMarshalJSON(RelayErrorDetailDesynchronized{RequestedAfter: 2})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "unreadable_history") {
		t.Fatalf("unflagged detail carries the flag: %s", encoded)
	}
	flagged, err := relayMarshalJSON(RelayErrorDetailDesynchronized{UnreadableHistory: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(flagged), `"unreadable_history":true`) {
		t.Fatalf("flagged detail missing the flag: %s", flagged)
	}
}

func TestCrashReportsProtocolBoundary(t *testing.T) {
	request := RelayRequestCrashReports{Acknowledge: []string{"0123456789abcdef0123456789abcdef"}}
	if RelayCrashReportsProtocol != 119 || RelayRequestSupportedAt(request, 118) || !RelayRequestSupportedAt(request, 119) {
		t.Fatal("crash reports protocol boundary")
	}
}

func TestRetireFinishedKeysProtocolBoundary(t *testing.T) {
	if RelayProtocolVersion != RelayCodexLoginRetryProtocol || RelayCodexLoginRetryProtocol != 139 || RelayCodexTokenIdentityProtocol != 138 || RelayLoginRecoveryMoveProtocol != 137 || RelayUnrequestedProcessCheckProtocol != 136 || RelayLiveSyncProgressProtocol != 135 || RelayWorkerLogReportsProtocol != 134 || RelayMergeAutostashProtocol != 133 || RelayParkCommitProtocol != 132 || RelayOperationEditsProtocol != 131 || RelayIdleParkProtocol != 130 || RelayLastReplyIDProtocol != 128 || RelayChildOracleProtocol != 127 || RelayHistoryV4Protocol != 126 || RelayIdleMoveProtocol != 125 || RelayHistoryV3Protocol != 124 || RelaySessionTerminalInputProtocol != 123 || RelayOverrideTreesProtocol != 122 || RelaySkipCheckoutHoldersProtocol != 121 || RelayKeepS3Protocol != 120 || RelayRetireFinishedKeysProtocol != 117 || RelayNoticeWordsProtocol != 118 {
		t.Fatalf("protocol version = %d, keep S3 gate = %d, retirement gate = %d, notice words = %d; want 139, 120, 117, 118", RelayProtocolVersion, RelayKeepS3Protocol, RelayRetireFinishedKeysProtocol, RelayNoticeWordsProtocol)
	}
	for _, request := range []RelayRequest{RelayRequestRetireFinishedKeys{}, RelayRequestListPinnedFinishedKeys{}} {
		if RelayRequestSupportedAt(request, 116) || !RelayRequestSupportedAt(request, 117) {
			t.Fatalf("%T must be supported starting at protocol 117", request)
		}
	}
}

func TestFinishedPinPageWireRoundTrip(t *testing.T) {
	request := RelayRequestListPinnedFinishedKeys{AfterKey: "subagent-finished-a"}
	data, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := UnmarshalRelayRequestJSON(data)
	if err != nil || decoded != request {
		t.Fatalf("request %s => %#v: %v", data, decoded, err)
	}
	page := RelayResponsePayloadPinnedFinishedKeys{Pins: []FinishedKeyPin{{EventKey: "subagent-finished-b", PinID: "pin-123"}}, NextAfter: "subagent-finished-b"}
	data, err = json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := UnmarshalRelayResponsePayloadJSON(data)
	if err != nil || !reflect.DeepEqual(payload, page) {
		t.Fatalf("page %s => %#v: %v", data, payload, err)
	}
}

// Park terms, the reason of a refusal and the park question exist from protocol
// 130. A reservation without them is, byte for byte, what an older peer sends
// and expects.
func TestIdleParkMembersAreAbsentUnlessTheReservationIsForParking(t *testing.T) {
	ordinal, reason := uint64(7), "2 process(es) are still running"
	encode := func(value any) string {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	parked := RelayRequestReserveIdle{CommandID: "c", Unrequested: true, Park: &IdleParkTerms{MinIdleMs: 60_000}}
	refused := RelayResponsePayloadIdleReservation{Refused: &reason}
	cut := RelayCursor{Ordinal: 7, Digest: "d"}
	quiesce := RelayRequestRequestQuiesce{Operation: "c", BarrierCommandID: "c", Expected: cut}
	commit := quiesce
	commit.Park = true
	for _, row := range []struct {
		value any
		want  string
	}{
		{RelayRequestReserveIdle{CommandID: "c", Unrequested: true}, `{"method":"reserve_idle","params":{"command_id":"c","unrequested":true}}`},
		{parked, `{"method":"reserve_idle","params":{"command_id":"c","unrequested":true,"park":{"min_idle_ms":60000}}}`},
		{RelayResponsePayloadIdleReservation{Ordinal: &ordinal}, `{"type":"idle_reservation","data":{"ordinal":7}}`},
		{RelayResponsePayloadIdleReservation{}, `{"type":"idle_reservation","data":{"ordinal":null}}`},
		{refused, `{"type":"idle_reservation","data":{"ordinal":null,"refused":"2 process(es) are still running"}}`},
		{quiesce, `{"method":"request_quiesce","params":{"operation":"c","checkout":"","child_sessions":[],"barrier_command_id":"c","expected":{"ordinal":7,"digest":"d"}}}`},
		{commit, `{"method":"request_quiesce","params":{"park":true,"operation":"c","checkout":"","child_sessions":[],"barrier_command_id":"c","expected":{"ordinal":7,"digest":"d"}}}`},
	} {
		if got := encode(row.value); got != row.want {
			t.Errorf("%#v is %s, want %s", row.value, got, row.want)
		}
	}
	request, err := UnmarshalRelayRequestJSON([]byte(encode(parked)))
	if err != nil || !ValueEqual(request, RelayRequest(parked)) {
		t.Fatalf("decoded %#v, %v", request, err)
	}
	if request, err := UnmarshalRelayRequestJSON([]byte(encode(commit))); err != nil || !ValueEqual(request, RelayRequest(commit)) {
		t.Fatalf("decoded %#v, %v", request, err)
	}
	payload, err := UnmarshalRelayResponsePayloadJSON([]byte(encode(refused)))
	if err != nil || !ValueEqual(payload, RelayResponsePayload(refused)) {
		t.Fatalf("decoded %#v, %v", payload, err)
	}
	question := RelayRequestSubmit{CommandID: ParkQuestionCommandID(7), Command: RelayCommandParkQuestion{MinIdleMs: 60_000}}
	if request, err := UnmarshalRelayRequestJSON([]byte(encode(question))); err != nil || !ValueEqual(request, RelayRequest(question)) {
		t.Fatalf("decoded %#v, %v", request, err)
	}
	if RelayRequestSupportedAt(question, 129) || !RelayRequestSupportedAt(question, 130) ||
		RelayRequestSupportedAt(parked, 129) || !RelayRequestSupportedAt(parked, 130) ||
		RelayRequestSupportedAt(commit, 131) || !RelayRequestSupportedAt(commit, 132) || !RelayRequestSupportedAt(quiesce, 130) ||
		!RelayRequestSupportedAt(RelayRequestReserveIdle{CommandID: "c"}, 128) {
		t.Fatal("park protocol boundary")
	}
}

// Each level a value nests in used to encode or decode its bytes again, so a
// large frame cost 10 passes to write and 18 to 26 to read. A pass that
// repeats the work also copies the bytes, so the bytes allocated show it.
//
// Hard-won: #2564: large relay frames were scanned once or more per nesting level
func TestALargeRelayFrameIsCopiedAFixedNumberOfTimes(t *testing.T) {
	chunk := strings.Repeat("QUJD", 1<<20)
	request := RelayRequestEnvelope{RequestID: "r", ProtocolVersion: RelayProtocolVersion, Request: RelayRequestProjectMemoryTransfer{
		Action: ProjectMemoryTransferActionAppendUpload{Chunk: chunk},
	}}
	response := RelayResponseEnvelope{RequestID: "r", ProtocolVersion: RelayProtocolVersion, Body: RelayResponseBodyOk{
		Payload: RelayResponsePayloadProjectMemoryTransfer{Result: ProjectMemoryTransferResultSnapshotPage{Chunk: chunk}},
	}}
	requestFrame, responseFrame := encodedFrame(t, request), encodedFrame(t, response)
	for _, step := range []struct {
		name   string
		copies uint64
		run    func() error
	}{
		// The encoder's buffer grows by doubling, then its bytes are cloned.
		{"encode a request", 5, func() error { _, err := SerdeJSON(request); return err }},
		{"encode a response", 5, func() error { _, err := SerdeJSON(response); return err }},
		{"decode a request", 1, func() error {
			if decoded := DecodeRelayRequest(requestFrame); !reflect.DeepEqual(decoded, DecodedRelayRequestKnown{Envelope: &request}) {
				return fmt.Errorf("decoded as %T", decoded)
			}
			return nil
		}},
		{"decode a response", 1, func() error {
			var decoded RelayResponseEnvelope
			return json.Unmarshal(responseFrame, &decoded)
		}},
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if err := step.run(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		runtime.ReadMemStats(&after)
		allocated := after.TotalAlloc - before.TotalAlloc
		if limit := step.copies*uint64(len(chunk)) + 1<<20; allocated > limit {
			t.Errorf("%s allocated %d bytes for a %d byte chunk, want at most %d", step.name, allocated, len(chunk), limit)
		}
		t.Logf("%s: %.2f copies", step.name, float64(allocated)/float64(len(chunk)))
	}
}

func encodedFrame(t *testing.T, envelope any) []byte {
	t.Helper()
	encoded, err := SerdeJSON(envelope)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// The decoders under a checked frame only split it, so an exported one has to
// refuse malformed JSON itself, wherever in the document it is.
func TestExportedRelayDecodersRefuseMalformedJSON(t *testing.T) {
	for name, decode := range map[string]func([]byte) error{
		"RelayCommand":                func(data []byte) error { _, err := UnmarshalRelayCommandJSON(data); return err },
		"HarnessPreparation":          func(data []byte) error { _, err := UnmarshalHarnessPreparationJSON(data); return err },
		"RelayObservation":            func(data []byte) error { _, err := UnmarshalRelayObservationJSON(data); return err },
		"RelayCommandOutcome":         func(data []byte) error { _, err := UnmarshalRelayCommandOutcomeJSON(data); return err },
		"WorkerEvent":                 func(data []byte) error { _, err := UnmarshalWorkerEventJSON(data); return err },
		"KnownFileState":              func(data []byte) error { _, err := UnmarshalKnownFileStateJSON(data); return err },
		"GitCapture":                  func(data []byte) error { _, err := UnmarshalGitCaptureJSON(data); return err },
		"SyncFileDelta":               func(data []byte) error { _, err := UnmarshalSyncFileDeltaJSON(data); return err },
		"ProjectMemoryWireTree":       func(data []byte) error { _, err := UnmarshalProjectMemoryWireTreeJSON(data); return err },
		"ProjectMemoryTransferAction": func(data []byte) error { _, err := UnmarshalProjectMemoryTransferActionJSON(data); return err },
		"ProjectMemoryUploadKind":     func(data []byte) error { _, err := UnmarshalProjectMemoryUploadKindJSON(data); return err },
		"ProjectMemoryTransferResult": func(data []byte) error { _, err := UnmarshalProjectMemoryTransferResultJSON(data); return err },
		"RelayRequest":                func(data []byte) error { _, err := UnmarshalRelayRequestJSON(data); return err },
		"ReviewerRequest":             func(data []byte) error { _, err := UnmarshalReviewerRequestJSON(data); return err },
		"RelayResponseBody":           func(data []byte) error { _, err := UnmarshalRelayResponseBodyJSON(data); return err },
		"RelayResponsePayload":        func(data []byte) error { _, err := UnmarshalRelayResponsePayloadJSON(data); return err },
		"RelayErrorDetail":            func(data []byte) error { _, err := UnmarshalRelayErrorDetailJSON(data); return err },
		"SuspendBusyReason":           func(data []byte) error { _, err := UnmarshalSuspendBusyReasonJSON(data); return err },
		"TurnInterruptTarget":         func(data []byte) error { _, err := UnmarshalTurnInterruptTargetJSON(data); return err },
	} {
		for _, malformed := range []string{
			``, `{`, `{"type":"x"} y`, `{"type":"x","other":{]}`, `{"type":"x","data":{"a":01}}`, "{\"type\":\"x\",\"data\":\"\x01\"}",
		} {
			var syntax *json.SyntaxError
			if err := decode([]byte(malformed)); !errors.As(err, &syntax) {
				t.Errorf("%s of %q: %v, want a syntax error", name, malformed, err)
			}
		}
	}
}

// An event keeps the bytes its observation was read from. They must be its
// own: shared, they would keep a whole frame in memory and change with it.
func TestADecodedRelayEventDoesNotShareTheFrame(t *testing.T) {
	frame := encodedFrame(t, RelayEvent{Format: 2, Ordinal: 1, Observation: RelayObservationWarning{Message: "kept"}})
	var event RelayEvent
	if err := json.Unmarshal(frame, &event); err != nil {
		t.Fatal(err)
	}
	want := string(event.observationJSON)
	clear(frame)
	if got := string(event.observationJSON); got != want || !strings.Contains(got, "kept") {
		t.Fatalf("the event's bytes changed with the frame: %q, want %q", got, want)
	}
}

// Requests with a form for older peers are rewritten only for those peers: a
// member is sent from the protocol that added it, and a peer that takes every
// member is written the request itself, not a separate encoding of it.
func TestRequestsAreRewrittenOnlyForPeersThatNeedIt(t *testing.T) {
	sync := RelayRequestPrepareSync{
		Repositories: []SyncRepository{{
			ID: "r", Checkout: "/r", Managed: true, Borrowed: true, AcceptedOrigin: AcceptedOrigin{Kind: AcceptedOriginKindNoOrigin},
		}},
		ReportDirectories: &[]string{"/reports"},
	}
	terminal := RelayRequestSessionTerminal{Operation: RelaySessionTerminalWrite, TerminalID: "t", InputAttachment: "viewer", InputSequence: 7}
	for _, step := range []struct {
		request RelayRequest
		added   map[string]uint32
	}{
		{sync, map[string]uint32{
			"report_directories": RelaySyncReportDirectoriesProtocol, "accepted_origin": RelaySyncReportDirectoriesProtocol,
			"managed": RelayManagedWorktreeSyncProtocol, "borrowed": RelaySyncRepositoryBorrowedProtocol, "checkout": 0,
		}},
		{terminal, map[string]uint32{
			"input_attachment": RelaySessionTerminalInputProtocol, "input_sequence": RelaySessionTerminalInputProtocol, "terminal_id": 0,
		}},
	} {
		newest := slices.Max(slices.Collect(maps.Values(step.added)))
		for version := RelayLegacyMailboxProtocol; version <= RelayProtocolVersion; version++ {
			envelope := RelayRequestEnvelope{RequestID: "r", ProtocolVersion: version, Request: step.request}
			frame := string(encodedFrame(t, envelope))
			for member, since := range step.added {
				if sent := strings.Contains(frame, `"`+member+`":`); sent != (version >= since) {
					t.Errorf("protocol %d, %q sent: %v: %s", version, member, sent, frame)
				}
			}
			forPeer, err := envelope.requestForPeer()
			if err != nil {
				t.Fatal(err)
			}
			if _, rewritten := forPeer.(json.RawMessage); rewritten != (version < newest) {
				t.Errorf("protocol %d, %T encoded separately: %v", version, step.request, rewritten)
			}
		}
	}
}

// encoding/json matches a member name that differs only in case and keeps the
// last of repeated members. It also decodes a json.RawMessage into the bytes
// the field already has, which here are the frame's own.
func TestRawMembersFollowEncodingJSONAndLeaveTheFrameAlone(t *testing.T) {
	type target struct {
		ID   int             `json:"id"`
		Body json.RawMessage `json:"body_rest"`
	}
	names := []string{"body_rest", "BODY_REST", "Body_Rest", "body_re\u017ft", "bodyrest", "body-rest"}
	for _, first := range names {
		for _, second := range names {
			for _, values := range [][2]string{{`"long value"`, `1`}, {`1`, `"long value"`}, {`{"a":1}`, `null`}} {
				frame := fmt.Sprintf(`{%q:%s,"ID":1,%q:%s,"id":2}`, first, values[0], second, values[1])
				var want, got target
				if err := json.Unmarshal([]byte(frame), &want); err != nil {
					t.Fatal(err)
				}
				data := []byte(frame)
				if err := relayUnmarshalRaw(data, &got); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s decoded as %d %s, want %d %s", frame, got.ID, got.Body, want.ID, want.Body)
				}
				_ = append(got.Body, "overwrites what follows"...)
				if string(data) != frame {
					t.Errorf("decoding changed the frame %s to %s", frame, data)
				}
			}
		}
	}
}

// A pointer to a variant is a variant too, and is written as the value is: in
// the older form for an older peer, and flattened into a response.
func TestEnvelopesWritePointersAsTheirValues(t *testing.T) {
	sync := RelayRequestPrepareSync{
		Repositories:      []SyncRepository{{ID: "r", Checkout: "/r", Managed: true, Borrowed: true}},
		ReportDirectories: &[]string{"/reports"},
	}
	terminal := RelayRequestSessionTerminal{Operation: RelaySessionTerminalWrite, InputAttachment: "viewer", InputSequence: 7}
	ok := RelayResponseBodyOk{Payload: RelayResponsePayloadProjectMemoryTransfer{Result: ProjectMemoryTransferResultSnapshotPage{Chunk: "c"}}}
	failure := RelayResponseBodyError{Error: RelayProtocolError{Code: "internal", Message: "m"}}
	for _, version := range []uint32{RelayLegacyMailboxProtocol, RelaySyncReportDirectoriesProtocol, RelaySyncRepositoryBorrowedProtocol, RelayProtocolVersion} {
		for _, pair := range [][2]RelayRequest{{sync, &sync}, {terminal, &terminal}} {
			value := encodedFrame(t, RelayRequestEnvelope{RequestID: "r", ProtocolVersion: version, Request: pair[0]})
			pointer := encodedFrame(t, RelayRequestEnvelope{RequestID: "r", ProtocolVersion: version, Request: pair[1]})
			if !bytes.Equal(pointer, value) {
				t.Errorf("protocol %d: a pointer is written %s, its value %s", version, pointer, value)
			}
		}
		for _, missing := range []RelayRequest{nil, (*RelayRequestPrepareSync)(nil), (*RelayRequestSessionTerminal)(nil)} {
			frame := encodedFrame(t, RelayRequestEnvelope{RequestID: "r", ProtocolVersion: version, Request: missing})
			if !bytes.HasSuffix(frame, []byte(`"request":null}`)) {
				t.Errorf("protocol %d: %T is written %s", version, missing, frame)
			}
		}
	}
	for _, pair := range [][2]RelayResponseBody{{ok, &ok}, {failure, &failure}} {
		value, pointer := encodedFrame(t, RelayResponseEnvelope{Body: pair[0]}), encodedFrame(t, RelayResponseEnvelope{Body: pair[1]})
		if !bytes.Equal(pointer, value) {
			t.Errorf("a pointer is written %s, its value %s", pointer, value)
		}
	}
	for _, missing := range []RelayResponseBody{nil, (*RelayResponseBodyOk)(nil), (*RelayResponseBodyError)(nil)} {
		if _, err := SerdeJSON(RelayResponseEnvelope{Body: missing}); err == nil || !strings.Contains(err.Error(), "relay response body is not an object") {
			t.Errorf("%T: %v", missing, err)
		}
	}
}

// The depth limit counts from the frame, not from the member that is deep, so
// what this accepts is what encoding/json accepts.
func TestARequestFrameIsRefusedOneLevelPastTheDepthLimit(t *testing.T) {
	const limit = 10000 // encoding/json's maximum nesting depth
	for _, depth := range []int{limit, limit + 1} {
		arrays := depth - 2 // inside the frame and its request
		frame := []byte(`{"request_id":"r","protocol_version":123,"request":{"method":"nope","params":` +
			strings.Repeat("[", arrays) + strings.Repeat("]", arrays) + `}}`)
		_, unknown := DecodeRelayRequest(frame).(DecodedRelayRequestUnknown)
		if unknown != (depth <= limit) || unknown != json.Valid(frame) {
			t.Errorf("%d levels: read as a request: %v, valid JSON: %v", depth, unknown, json.Valid(frame))
		}
	}
}

func TestSyncWorkerFieldsSteeringWire(t *testing.T) {
	held := &SyncSteeringState{Uncertain: &CanonicalUncertainSteering{
		CommandID: "steer", ActivePromptID: "active", QueuedPromptID: "queued",
	}}
	for _, tc := range []struct {
		name  string
		state *SyncSteeringState
		wire  string
	}{
		{"legacy", nil, ""},
		{"clear", &SyncSteeringState{}, "{}"},
		{"held", held, `{"uncertain":{"command_id":"steer","active_prompt_id":"active","queued_prompt_id":"queued","message":null}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(SyncWorkerFields{Ordinal: 42, Steering: tc.state})
			if err != nil {
				t.Fatal(err)
			}
			var members map[string]json.RawMessage
			if err := json.Unmarshal(data, &members); err != nil {
				t.Fatal(err)
			}
			if got := string(members["steering"]); got != tc.wire {
				t.Fatalf("steering = %q, want %q", got, tc.wire)
			}
			decoded := SyncWorkerFields{Steering: held}
			if err := json.Unmarshal(data, &decoded); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decoded.Steering, tc.state) {
				t.Fatalf("steering = %#v, want %#v", decoded.Steering, tc.state)
			}
		})
	}
}

func TestWorkerLogReportsProtocolBoundary(t *testing.T) {
	request := RelayRequestWorkerLogReports{Acknowledge: []string{}}
	if RelayWorkerLogReportsProtocol != 134 || RelayRequestSupportedAt(request, 133) || !RelayRequestSupportedAt(request, 134) {
		t.Fatal("worker log protocol boundary")
	}
	for _, r := range []RelayRequestWorkerLogReports{request, {After: "abc", Acknowledge: []string{"def"}}} {
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		got, err := UnmarshalRelayRequestJSON(data)
		if err != nil || !reflect.DeepEqual(got, r) {
			t.Fatalf("request %s => %#v: %v", data, got, err)
		}
	}
	for _, r := range []RelayResponsePayloadWorkerLogReports{{Reports: []RelayWorkerLogReport{}, Acknowledged: []string{}}, {Reports: []RelayWorkerLogReport{{Nonce: "a", ErrorClasses: []string{}, Fields: map[string]string{}}}, Acknowledged: []string{"b"}}} {
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		got, err := UnmarshalRelayResponsePayloadJSON(data)
		if err != nil || !reflect.DeepEqual(got, r) {
			t.Fatalf("response %s => %#v: %v", data, got, err)
		}
	}
}

func TestStopBackgroundTaskProtocol(t *testing.T) {
	req := RelayRequestStopBackgroundTask{BackgroundTaskID: "task"}
	if got := RelayRequestMinimumProtocol(req); got != 9 {
		t.Fatal(got)
	}
	req.IfIdle = &StopBackgroundTaskIfIdle{ExpectedCompletedOrdinal: 10, RequireUnneeded: true}
	if got := RelayRequestMinimumProtocol(req); got != 136 {
		t.Fatal(got)
	}
	if RelayRequestSupportedAt(req, 135) || !RelayRequestSupportedAt(req, 136) {
		t.Fatal("conditional stop requires protocol 136")
	}
	encoded, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := UnmarshalRelayRequestJSON(encoded)
	if err != nil || !reflect.DeepEqual(decoded, req) {
		t.Fatalf("decoded %s as %#v: %v", encoded, decoded, err)
	}
}
