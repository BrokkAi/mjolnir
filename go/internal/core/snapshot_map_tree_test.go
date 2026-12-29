package core

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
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

func TestSnapshotTreeSharingAndHeightChanges(t *testing.T) {
	var m SnapshotMap[int, int]
	for i := 0; i < 4096; i++ {
		m.Insert(i, i)
	}
	original := m
	eq := func(a, b *int) bool { return *a == *b }
	m.Insert(2048, -1)
	changes, visits := 0, 0
	snapshotDiff(original.tree.root, m.tree.root, func(_, a, b any) bool {
		if a != b {
			changes++
		}
		return true
	}, &visits)
	if changes != 1 || visits >= 512 {
		t.Fatalf("changes=%d visits=%d", changes, visits)
	}
	if original.Equal(m, eq) {
		t.Fatal("changed map equal")
	}
	m.CopyEntry(original, 2048, true)
	if !original.Equal(m, eq) {
		t.Fatal("restored map differs")
	}
	for i := 4096; i < 4160; i++ {
		m.Insert(i, i)
	}
	for i := 0; i < 128; i++ {
		m.Remove(i)
	}
	count := 0
	for range original.Changes(m, eq) {
		count++
	}
	if count != 192 {
		t.Fatalf("split/merge changes = %d", count)
	}
	for i := 0; i < 128; i++ {
		m.Insert(i, i)
	}
	for i := 4096; i < 4160; i++ {
		m.Remove(i)
	}
	if !original.Equal(m, eq) {
		t.Fatal("split/merge restoration differs")
	}
}

func TestSnapshotTreeBuilderFreezeAndSeek(t *testing.T) {
	b := newSnapshotTreeBuilder[string]()
	for i := 0; i < 80; i++ {
		b.Set(fmt.Sprintf("key%03d", i), new(int))
	}
	before := b.Map()
	b.Set("key040", new(int))
	b.Set("key080", new(int))
	after := b.Map()
	if before.Len() != 80 || after.Len() != 81 {
		t.Fatal("builder changed published tree")
	}
	old, _ := before.Get("key040")
	now, _ := after.Get("key040")
	if old == now {
		t.Fatal("replacement not published")
	}
	it := before.Iterator()
	it.Seek("key040x")
	k, _, ok := it.Next()
	if !ok || k != "key041" {
		t.Fatalf("seek: %v %v", k, ok)
	}
}

func TestSnapshotTreeRandomSnapshots(t *testing.T) {
	rng := rand.New(rand.NewSource(72))
	var m SnapshotMap[int, int]
	reference := map[int]int{}
	type saved struct {
		m      SnapshotMap[int, int]
		values map[int]int
	}
	var versions []saved
	eq := func(a, b *int) bool { return *a == *b }
	for step := 0; step < 2500; step++ {
		k := rng.Intn(300)
		if rng.Intn(3) == 0 {
			m.Remove(k)
			delete(reference, k)
		} else {
			v := rng.Intn(1000)
			m.Insert(k, v)
			reference[k] = v
		}
		if step%100 == 0 {
			copyMap := make(map[int]int, len(reference))
			for k, v := range reference {
				copyMap[k] = v
			}
			versions = append(versions, saved{m, copyMap})
		}
		if step%37 == 0 {
			copied := m
			copied.CopyEntry(m, k, true)
			if copied.tree != m.tree {
				t.Fatal("copying identical entry changed tree")
			}
			copied.CopyEntry(m, k, false)
			if copied.ContainsKey(k) {
				t.Fatal("copy removal failed")
			}
			filtered := m.Filtered(func(key int, _ *int) bool { return key%2 == 0 })
			retained := m
			retained.Retain(func(key int, _ *int) bool { return key%2 == 0 })
			if !filtered.Equal(retained, eq) {
				t.Fatal("filter and retain differ")
			}
			var extended SnapshotMap[int, int]
			extended.Extend(func(yield func(int, int) bool) {
				for key, value := range reference {
					if !yield(key, value) {
						return
					}
				}
			})
			if !extended.Equal(m, eq) {
				t.Fatal("empty extend differs")
			}
			extended.Extend(func(yield func(int, int) bool) { yield(301, step) })
			if value, ok := extended.Get(301); !ok || value != step {
				t.Fatal("nonempty extend failed")
			}
		}
		if m.Len() != len(reference) {
			t.Fatalf("step %d length", step)
		}
		last := -1
		count := 0
		for key, value := range m.All() {
			if key <= last || *value != reference[key] {
				t.Fatalf("step %d key %d", step, key)
			}
			last = key
			count++
		}
		if count != len(reference) {
			t.Fatalf("step %d iteration count", step)
		}
	}
	for _, version := range versions {
		if version.m.Len() != len(version.values) {
			t.Fatal("snapshot length changed")
		}
		for k, v := range version.values {
			if got, ok := version.m.Get(k); !ok || got != v {
				t.Fatalf("snapshot key %d", k)
			}
		}
		actual := map[int]int{}
		for k, v := range version.values {
			actual[k] = v
		}
		for k, v := range version.m.Changes(m, eq) {
			if v == nil {
				delete(actual, k)
			} else {
				actual[k] = *v
			}
		}
		if !reflect.DeepEqual(actual, reference) {
			t.Fatal("changes differ from map")
		}
	}
}

func TestSnapshotTreeSplitMergeVisits(t *testing.T) {
	var base SnapshotMap[int, int]
	for i := 0; i < 4096; i++ {
		base.Insert(i, i)
	}
	for _, change := range []struct {
		name string
		edit func(*SnapshotMap[int, int])
	}{
		{"split", func(m *SnapshotMap[int, int]) { m.Insert(4096, 4096) }},
		{"merge", func(m *SnapshotMap[int, int]) { m.Remove(0) }},
	} {
		t.Run(change.name, func(t *testing.T) {
			modified := base
			change.edit(&modified)
			visits, deltas := 0, 0
			snapshotDiff(base.tree.root, modified.tree.root, func(_, a, b any) bool {
				if a != b {
					deltas++
				}
				return true
			}, &visits)
			if deltas != 1 || visits >= 512 {
				t.Fatalf("deltas=%d visits=%d", deltas, visits)
			}
		})
	}
}

func TestSnapshotTreeMapOperations(t *testing.T) {
	var m SnapshotMap[string, int]
	m.Extend(func(yield func(string, int) bool) {
		for _, k := range []string{"aa", "ab", "ba"} {
			if !yield(k, len(k)) {
				return
			}
		}
	})
	old := m
	m.Extend(func(yield func(string, int) bool) { yield("ac", 3) })
	var keys []string
	for k := range SnapshotMapKeysWithPrefix(m, "a") {
		keys = append(keys, k)
	}
	if !reflect.DeepEqual(keys, []string{"aa", "ab", "ac"}) {
		t.Fatal(keys)
	}
	filtered := m.Filtered(func(k string, _ *int) bool { return k != "ba" })
	filtered.Retain(func(k string, _ *int) bool { return k != "ab" })
	filtered.CopyEntry(old, "ba", true)
	filtered.CopyEntry(old, "aa", false)
	if filtered.Len() != 2 || !filtered.ContainsKey("ac") || !filtered.ContainsKey("ba") {
		t.Fatal("filter/retain/copy")
	}
	held := m.tree
	value, _ := m.tree.Get("aa")
	if m.tree.Set("aa", value) != held {
		t.Fatal("same-pointer Set copied path")
	}
	m.CopyEntry(m, "aa", true)
	if m.tree != held {
		t.Fatal("same pointer copied path")
	}
}

func TestSnapshotMapStringMarshalMatchesSerdeJSON(t *testing.T) {
	attention := NewSnapshotMap[string, SessionAttention]()
	entries := map[string]*SessionAttention{}
	for key, value := range map[string]SessionAttention{
		"plain":           SessionAttentionInactive,
		"html<>&":         SessionAttentionWorking,
		"quote\"slash\\":  SessionAttentionNeedsInput,
		"ctrl\n\x1f\x7f":  SessionAttentionFailed,
		"sep\u2028\u2029": SessionAttentionUnread,
		"bad\xffutf8":     SessionAttention("val\xff"),
	} {
		v := value
		attention.Insert(key, v)
		entries[key] = &v
	}
	attention.store("nil", nil)
	entries["nil"] = nil
	got, err := attention.MarshalJSON()
	if err != nil {
		t.Fatalf("MarshalJSON: %v", err)
	}
	want, err := relayMarshalJSON(entries)
	if err != nil {
		t.Fatalf("relayMarshalJSON: %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("MarshalJSON mismatch:\n got: %s\nwant: %s", got, want)
	}
}

func TestSnapshotTreeNodeSliceCapacityBounded(t *testing.T) {
	check := func(name string, root *snapshotNode) {
		t.Helper()
		var walk func(*snapshotNode)
		walk = func(n *snapshotNode) {
			if n == nil {
				return
			}
			if cap(n.keys) > snapshotMaxEntries || cap(n.values) > snapshotMaxEntries || cap(n.children) > snapshotMaxEntries {
				t.Fatalf("%s: node len=%d caps=(%d,%d,%d) exceed %d", name, len(n.keys), cap(n.keys), cap(n.values), cap(n.children), snapshotMaxEntries)
			}
			for _, c := range n.children {
				walk(c)
			}
		}
		walk(root)
	}
	var persistent SnapshotMap[int, int]
	for i := range 2048 {
		persistent.Insert(i, i)
	}
	check("persistent-insert", persistent.tree.root.node)
	for i := 0; i < 1024; i += 2 {
		persistent.Remove(i)
	}
	check("persistent-delete", persistent.tree.root.node)
	var merged SnapshotMap[int, int]
	for i := range snapshotMaxEntries + 1 {
		merged.Insert(i, i)
	}
	merged.Insert(-1, -1)
	merged.Remove(snapshotMaxEntries - 1)
	merged.Remove(snapshotMaxEntries)
	check("persistent-merge-17-15", merged.tree.root.node)
	var built SnapshotMap[int, int]
	built.Extend(func(yield func(int, int) bool) {
		for i := range 2048 {
			if !yield(i, i) {
				return
			}
		}
	})
	check("builder", built.tree.root.node)
}

var benchSink int

func BenchmarkSnapshotTreeStringGet(b *testing.B) {
	const n = 10000
	keys := make([]string, n)
	builder := newSnapshotTreeBuilder[string]()
	for i := range n {
		keys[i] = fmt.Sprintf("key%05d", i)
		builder.Set(keys[i], i)
	}
	tree := builder.Map()
	b.ResetTimer()
	sink := 0
	for i := 0; i < b.N; i++ {
		v, ok := tree.Get(keys[i%n])
		if !ok {
			b.Fatal("missing key")
		}
		sink += v.(int)
	}
	benchSink = sink
}

func BenchmarkSnapshotMapStringGetShared(b *testing.B) {
	const n = 10000
	keys := make([]string, n)
	var m SnapshotMap[string, int]
	for i := range n {
		keys[i] = fmt.Sprintf("key%05d", i)
		m.Insert(keys[i], i)
	}
	b.ResetTimer()
	sink := 0
	for i := 0; i < b.N; i++ {
		v := m.GetShared(keys[i%n])
		if v == nil {
			b.Fatal("missing key")
		}
		sink += *v
	}
	benchSink = sink
}

func TestSnapshotJSONSizeAndEncoding(t *testing.T) {
	var m SnapshotMap[string, uint64]
	m.Insert("z", math.MaxUint64)
	m.Insert("a", 0)
	m.store("nil", nil)
	for _, value := range []any{m, NewSharedSnapshot(m)} {
		const want = `{"a":0,"nil":null,"z":18446744073709551615}`
		for _, encode := range []func(any) ([]byte, error){SerdeJSON, json.Marshal} {
			data, err := encode(value)
			if err != nil || string(data) != want {
				t.Fatalf("%T: got %s, %v", value, data, err)
			}
		}
		size, err := SerdeJSONSize(value)
		if err != nil || size != len(want) {
			t.Fatalf("%T: size %d, %v, want %d", value, size, err, len(want))
		}
	}
}
