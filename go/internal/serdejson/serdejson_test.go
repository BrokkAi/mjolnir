package serdejson

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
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
	hidden   string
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
		{"case mismatch is unknown", `{` + valid + `,"NAME":"x"}`, Options{Deny: true, ExactCase: true}},
		{"duplicate field", `{` + valid + `,"name":"again"}`, Options{RejectDup: true}},
		{"duplicate of unknown member ignored", `{` + valid + `,"zzz":1,"zzz":2}`, Options{RejectDup: true}},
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

func TestStructDescribesTags(t *testing.T) {
	s := Of(reflect.TypeOf(&fixture{}))
	check := func(label string, got, want []string) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %v, want %v", label, got, want)
		}
	}
	check("Known", s.Known, []string{"shared", "name", "count", "items", "maybe", "opt", "defaults", "any"})
	check("Required", s.Required, []string{"shared", "name", "count", "items", "any"})
	check("NonNull", s.NonNull, []string{"shared", "name", "count", "items", "opt", "defaults"})
	if s.Name != "fixture" || Of(reflect.TypeOf(fixture{})) != s {
		t.Errorf("Of is not cached per type: %q", s.Name)
	}
}

func TestDecodeExactCaseDropsFoldedMembers(t *testing.T) {
	var v fixture
	data := `{"shared":"s","name":"n","count":1,"items":[],"any":1,"MAYBE":"folded"}`
	if err := Decode([]byte(data), &v, Options{ExactCase: true}); err != nil {
		t.Fatal(err)
	}
	if v.Maybe != nil {
		t.Errorf("a member of another case filled maybe: %q", *v.Maybe)
	}
	v = fixture{}
	if err := Decode([]byte(data), &v, Options{}); err != nil || v.Maybe == nil {
		t.Errorf("without ExactCase encoding/json takes MAYBE: %v %v", v.Maybe, err)
	}
}
