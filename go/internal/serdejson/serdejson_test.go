package serdejson

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"unsafe"
)

type fixtureInner struct {
	Shared string `json:"shared"`
}

type fixture struct {
	fixtureInner
	Name     string          `json:"name"`
	Count    uint32          `json:"count"`
	Items    []string        `json:"items"`
	Maybe    *string         `json:"maybe"`
	Opt      string          `json:"opt,omitempty"`
	Defaults string          `json:"defaults" serde:"default"`
	Any      json.RawMessage `json:"any" serde:"nullable"`
	Skipped  string          `json:"-"`
	hidden   string          //nolint:unused // the encoder must skip an unexported field
}

type fixtureCase struct {
	name string
	json string
	opts Options
}

// TestCheckWording is the golden for every refusal serdejson makes, in
// serde's words.
func TestCheckWording(t *testing.T) {
	const valid = `"shared":"s","name":"n","count":1,"items":["a"],"any":null`
	cases := []fixtureCase{
		{"valid", `{` + valid + `}`, Options{Deny: true}},
		{"optional members absent", `{` + valid + `,"maybe":null}`, Options{}},
		{"required absent, first in declaration order", `{"items":["a"]}`, Options{}},
		{"required absent, embedded flattened first", `{"name":"n","count":1,"items":[],"any":1}`, Options{}},
		{"required order override", `{"items":[]}`, Options{Required: []string{"count", "name"}}},
		{"null struct", `null`, Options{}},
		{"null struct named struct", `null`, Options{Noun: "struct"}},
		{"array for struct", `[1]`, Options{}},
		{"string for struct", `"x"`, Options{Noun: "struct"}},
		{"invalid JSON", `{"name":`, Options{}},
		{"non-object lenient", `[1]`, Options{LenientNonObject: true}},
		{"null lenient", `null`, Options{LenientNonObject: true}},
		{"invalid JSON lenient", `{"name":`, Options{LenientNonObject: true}},
		{"trailing characters", `{} {}`, Options{}},
		{"null field refused", `{` + valid + `,"count":null}`, Options{RejectNull: true}},
		{"null field left to decoder", `{` + valid + `,"count":null}`, Options{}},
		{"null for a pointer and a nullable field", `{` + valid + `,"maybe":null,"any":null}`, Options{RejectNull: true}},
		{"null string-list element", `{` + valid + `,"items":["a",null]}`, Options{StringLists: []string{"items"}}},
		{"string list that is not a list", `{` + valid + `,"items":"a"}`, Options{StringLists: []string{"items"}}},
		{"unknown field", `{` + valid + `,"zzz":1}`, Options{Deny: true}},
		{"unknown field allowed as extra", `{` + valid + `,"kind":"k"}`, Options{Deny: true, Extra: []string{"kind"}}},
		{"unknown field not denied", `{` + valid + `,"zzz":1}`, Options{}},
		{"unknown member comes before missing field", `{"zzz":1}`, Options{Deny: true}},
		{"first unknown in input order", `{` + valid + `,"yyy":1,"aaa":2}`, Options{Deny: true}},
		{"trailing comma", `{"name":"n",}`, Options{}},
		{"non-string key", `{1:2}`, Options{}},
		{"missing colon", `{"name" "n"}`, Options{}},
		{"truncated string", `{"name":"n`, Options{}},
		{"truncated container", `{"items":["a"`, Options{}},
		{"syntax error before EOF", `{"items":[wat`, Options{}},
		{"bad value", `{"name":tru}`, Options{}},
		{"empty object", ` { } `, Options{}},
		{"escapes and unicode key", `{` + valid + `,"na\u006de":"q\"\\","x\"":1}`, Options{}},
		{"repeated member keeps last", `{` + valid + `,"count":null,"count":2}`, Options{RejectNull: true}},
		{"case mismatch is unknown", `{` + valid + `,"NAME":"x"}`, Options{Deny: true}},
	}
	var out strings.Builder
	for _, c := range cases {
		_, err := Check([]byte(c.json), reflect.TypeOf(&fixture{}), c.opts)
		fmt.Fprintf(&out, "%s: %v\n", c.name, err)
	}
	for _, names := range [][]string{{"a"}, {"a", "b"}} {
		fmt.Fprintf(&out, "RequireFields %v on {\"b\":1}: %v\n", names, RequireFields([]byte(`{"b":1}`), names...))
	}
	fmt.Fprintf(&out, "RequireFields on null: %v\n", RequireFields([]byte(`null`), "a"))
	fmt.Fprintf(&out, "required names without a struct, null refused: %v\n",
		func() error {
			_, err := Check([]byte(`{"a":null}`), nil, Options{Required: []string{"a"}, RejectNull: true})
			return err
		}())
	for _, object := range []string{`{"a":1,"b":null}`, `{"a":1}`} {
		_, err := Check([]byte(object), nil, Options{Required: []string{"a"}, NonNull: []string{"b"}, RejectNull: true})
		fmt.Fprintf(&out, "NonNull b beside required a on %s: %v\n", object, err)
	}
	fmt.Fprintf(&out, "Unexpected null: %s\n", Unexpected([]byte(`null`)))
	for _, names := range [][]string{nil, {"a"}, {"a", "b"}, {"a", "b", "c"}} {
		fmt.Fprintf(&out, "Expected %v: %s\n", names, Expected(names))
	}

	golden := "testdata/wording.golden"
	if os.Getenv("MJ_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(golden, []byte(out.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v\nset MJ_UPDATE_GOLDEN=1 to create it", err)
	}
	if string(want) != out.String() {
		t.Fatalf("wording changed (MJ_UPDATE_GOLDEN=1 to accept)\n--- want\n%s--- got\n%s", want, out.String())
	}
}

// TestReadObjectDoesNotCopyValues keeps a large member's value a subslice of
// the input, as a relay body carrying a base64 attachment needs.
func TestReadObjectDoesNotCopyValues(t *testing.T) {
	payload := strings.Repeat("A", 2<<20)
	data := []byte(`{"name":"` + payload + `","count":1,"items":[],"any":null,"shared":"s"}`)
	members, err := Check(data, reflect.TypeFor[fixture](), Options{Deny: true})
	if err != nil {
		t.Fatal(err)
	}
	value := members["name"]
	if len(value) != len(payload)+2 || unsafe.SliceData(value) != &data[len(`{"name":`)] {
		t.Fatalf("name is not a subslice of the input")
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := Check(data, reflect.TypeFor[fixture](), Options{Deny: true}); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 64<<10 {
		t.Fatalf("Check allocated %d bytes for a %d byte body", grew, len(data))
	}
}
