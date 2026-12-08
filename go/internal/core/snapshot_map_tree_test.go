package core

import (
	"cmp"
	"encoding/json"
	"math"
	"reflect"
	"testing"
	"unsafe"
)

type namedInt int
type namedString string

func checkSnapshotOrder[K cmp.Ordered](t *testing.T, keys []K) {
	t.Helper()
	var m SnapshotMap[K, int]
	for i, k := range keys {
		m.Insert(k, i)
	}
	var got []K
	for k := range m.Keys() {
		got = append(got, k)
	}
	for i := 1; i < len(got); i++ {
		if cmp.Compare(got[i-1], got[i]) >= 0 {
			t.Fatalf("out of order: %v", got)
		}
	}
	for _, k := range keys {
		if _, ok := m.Get(k); !ok {
			t.Fatalf("missing %v", k)
		}
	}
}
func TestSnapshotTreeOrderedAndIsolation(t *testing.T) {
	checkSnapshotOrder(t, []namedString{"z", "a", "b"})
	checkSnapshotOrder(t, []namedInt{4, -2, 0})
	checkSnapshotOrder(t, []uint64{0, math.MaxUint64, 1})
	checkSnapshotOrder(t, []float64{math.NaN(), math.Inf(1), -1, 0})
	var m SnapshotMap[string, int]
	var empty SnapshotMap[string, int]
	m.Insert("a", 1)
	old := m
	*m.GetMut("a") = 2
	m.Insert("b", 3)
	m.Remove("a")
	if v, _ := old.Get("a"); v != 1 {
		t.Fatal(v)
	}
	m.Remove("b")
	if !reflect.DeepEqual(m, empty) {
		t.Fatal("empty is not zero value")
	}
	if err := json.Unmarshal([]byte(`{"z":2,"a":1}`), &m); err != nil {
		t.Fatal(err)
	}
	before := m
	if err := json.Unmarshal([]byte(`{"broken":`), &m); err == nil || !reflect.DeepEqual(m, before) {
		t.Fatal("failed decode changed map")
	}
	data, err := json.Marshal(m)
	if err != nil || string(data) != `{"a":1,"z":2}` {
		t.Fatalf("%s %v", data, err)
	}
	if err := json.Unmarshal([]byte(`null`), &m); err != nil || !reflect.DeepEqual(m, empty) {
		t.Fatal("null did not produce empty map")
	}
}

// Type erasure must not permit conversions that reinterpret stored values.
func TestSnapshotMapTypeSeparation(t *testing.T) {
	if got, want := unsafe.Sizeof(SnapshotMap[string, int]{}), unsafe.Sizeof(snapshotTree{}); got != want {
		t.Fatalf("SnapshotMap size = %d, want %d", got, want)
	}
	source := reflect.TypeFor[SnapshotMap[string, int]]()
	for _, target := range []reflect.Type{
		reflect.TypeFor[SnapshotMap[string, string]](),
		reflect.TypeFor[SnapshotMap[namedString, int]](),
	} {
		if source.ConvertibleTo(target) || reflect.PointerTo(source).ConvertibleTo(reflect.PointerTo(target)) {
			t.Errorf("%v converts to %v", source, target)
		}
	}
}
