// Port of mj-core/src/snapshot_map.rs.
//
// Immutable snapshots with copy-on-write updates to individual records.
//
// Go has no reference counts to tell a shared value from a unique one, so
// every edit copies what it changes and leaves every previously published
// value intact. SnapshotMap keeps its records in a persistent B+tree
// (immutable.SortedMap), as Rust keeps them in imbl's OrdMap: copying a map
// copies one pointer, and an insert or removal copies only the O(log n)
// nodes on the path to its key, sharing the rest with earlier snapshots.
// Editing a record also copies that one record. Copies of V are shallow: a
// record whose fields are slices or maps must not be mutated through those
// in place after it has been published.

package core

import (
	"cmp"
	"encoding/json"
	"iter"
	"strings"

	"github.com/benbjohnson/immutable"
)

// SharedSnapshot is an immutable publication whose copies and unchanged
// comparisons are cheap. Copy-on-write edits leave every previously
// published value intact. The wire representation is exactly the inner
// value, including for older readers. The zero value holds a zero T.
type SharedSnapshot[T any] struct {
	value *T
}

// NewSharedSnapshot publishes value (Rust's From<T>).
func NewSharedSnapshot[T any](value T) SharedSnapshot[T] {
	return SharedSnapshot[T]{value: &value}
}

func (s SharedSnapshot[T]) PtrEq(other SharedSnapshot[T]) bool {
	return s.value == other.value
}

// IntoInner is a copy of the published value.
func (s SharedSnapshot[T]) IntoInner() T {
	return *s.Get()
}

// Equal compares by identity first, then by eq.
func (s SharedSnapshot[T]) Equal(other SharedSnapshot[T], eq func(a, b *T) bool) bool {
	return s.PtrEq(other) || eq(s.Get(), other.Get())
}

// Get is the published value (Rust's Deref). Callers must not mutate it.
func (s SharedSnapshot[T]) Get() *T {
	if s.value == nil {
		return new(T)
	}
	return s.value
}

// Mut copies the published value and returns the copy for editing (Rust's
// DerefMut through Arc::make_mut).
func (s *SharedSnapshot[T]) Mut() *T {
	clone := *s.Get()
	s.value = &clone
	return s.value
}

// MarshalJSON writes the inner value (serde transparent).
func (s SharedSnapshot[T]) MarshalJSON() ([]byte, error) {
	return relayMarshalJSON(s.Get())
}

// UnmarshalJSON reads the inner value (serde transparent).
func (s *SharedSnapshot[T]) UnmarshalJSON(data []byte) error {
	var value T
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	s.value = &value
	return nil
}

// SnapshotMap is an ordered map whose copies share records. Mutating a
// record copies only that record, even while readers hold an older snapshot.
// It serializes as a JSON object (serde transparent). The zero value is an
// empty map.
type SnapshotMap[K cmp.Ordered, V any] struct {
	// Preserve type separation without changing size or comparability.
	_ [0]*K
	_ [0]*V

	// A nil tree field is the only empty map, so empty maps stay reflect.DeepEqual. A
	// tree is never edited in place: each edit replaces it with a new tree
	// that shares every untouched node, so other copies of the map keep
	// seeing their own snapshot. reflect.DeepEqual sees the tree's shape,
	// which depends on edit history once a map outgrows one 32-record leaf;
	// compare maps with Equal.
	tree snapshotTree
}

// The opaque any fields keep immutable's concrete types out of export data.
// Every noinline below prevents cross-package inlining from reintroducing those
// types into downstream archives. TestSnapshotMapDoesNotLeakImmutableIntoDownstreamArchive
// guards both requirements.
// snapshotTree owns the sole instantiation of the persistent tree.
type snapshotTree struct {
	tree any
}
type snapshotBuilder struct {
	builder any
}
type snapshotIterator struct {
	iterator any
}

//go:noinline
func (t snapshotTree) Len() int { return t.tree.(*immutable.SortedMap[any, any]).Len() }

//go:noinline
func (t snapshotTree) Get(key any) (any, bool) {
	return t.tree.(*immutable.SortedMap[any, any]).Get(key)
}

//go:noinline
func (t snapshotTree) Set(key, value any) snapshotTree {
	return snapshotTree{t.tree.(*immutable.SortedMap[any, any]).Set(key, value)}
}

//go:noinline
func (t snapshotTree) Delete(key any) snapshotTree {
	return settled(snapshotTree{t.tree.(*immutable.SortedMap[any, any]).Delete(key)})
}

//go:noinline
func (t snapshotTree) Iterator() snapshotIterator {
	return snapshotIterator{t.tree.(*immutable.SortedMap[any, any]).Iterator()}
}

//go:noinline
func (i snapshotIterator) Next() (any, any, bool) {
	return i.iterator.(*immutable.SortedMapIterator[any, any]).Next()
}

//go:noinline
func (i snapshotIterator) Seek(key any) {
	i.iterator.(*immutable.SortedMapIterator[any, any]).Seek(key)
}

//go:noinline
func (i snapshotIterator) Done() bool {
	return i.iterator.(*immutable.SortedMapIterator[any, any]).Done()
}

//go:noinline
func (b snapshotBuilder) Set(key, value any) {
	b.builder.(*immutable.SortedMapBuilder[any, any]).Set(key, value)
}

//go:noinline
func (b snapshotBuilder) Map() snapshotTree {
	return settled(snapshotTree{b.builder.(*immutable.SortedMapBuilder[any, any]).Map()})
}
func settled(tree snapshotTree) snapshotTree {
	if tree.tree == nil || tree.Len() == 0 {
		return snapshotTree{}
	}
	return tree
}

type snapshotKeyOrder[K cmp.Ordered] struct{}

func (snapshotKeyOrder[K]) Compare(a, b any) int { return cmp.Compare(a.(K), b.(K)) }
func newSnapshotTreeBuilder[K cmp.Ordered]() snapshotBuilder {
	return makeSnapshotBuilder(snapshotKeyOrder[K]{})
}

//go:noinline
func makeSnapshotBuilder(order interface{ Compare(any, any) int }) snapshotBuilder {
	return snapshotBuilder{immutable.NewSortedMapBuilder[any, any](order)}
}
func newSnapshotTree[K cmp.Ordered]() snapshotTree { return makeSnapshotTree(snapshotKeyOrder[K]{}) }

//go:noinline
func makeSnapshotTree(order interface{ Compare(any, any) int }) snapshotTree {
	return snapshotTree{immutable.NewSortedMap[any, any](order)}
}

func NewSnapshotMap[K cmp.Ordered, V any]() SnapshotMap[K, V] {
	return SnapshotMap[K, V]{}
}

// CollectSnapshotMap builds a map from pairs (Rust's FromIterator and From
// of an array).
func CollectSnapshotMap[K cmp.Ordered, V any](pairs iter.Seq2[K, V]) SnapshotMap[K, V] {
	var m SnapshotMap[K, V]
	m.Extend(pairs)
	return m
}

func (m SnapshotMap[K, V]) lookup(key K) (*V, bool) {
	if m.tree.tree == nil {
		return nil, false
	}
	value, ok := m.tree.Get(key)
	if !ok {
		return nil, false
	}
	return value.(*V), true
}

func (m *SnapshotMap[K, V]) store(key K, value *V) {
	if m.tree.tree == nil {
		m.tree = newSnapshotTree[K]()
	}
	m.tree = m.tree.Set(key, value)
}

// snapshotCursor walks a tree in key order, holding the current entry.
type snapshotCursor[K cmp.Ordered, V any] struct {
	entries snapshotIterator
	key     K
	value   *V
	ok      bool
}

func (m SnapshotMap[K, V]) cursor() *snapshotCursor[K, V] {
	c := &snapshotCursor[K, V]{}
	if m.tree.tree != nil {
		c.entries = m.tree.Iterator()
	}
	c.advance()
	return c
}

func (c *snapshotCursor[K, V]) advance() {
	if c.entries.iterator == nil {
		c.ok = false
		return
	}
	key, value, ok := c.entries.Next()
	c.ok = ok
	if ok {
		c.key, c.value = key.(K), value.(*V)
	}
}

func (m SnapshotMap[K, V]) Len() int {
	if m.tree.tree == nil {
		return 0
	}
	return m.tree.Len()
}

func (m SnapshotMap[K, V]) IsEmpty() bool { return m.Len() == 0 }

// Get is a copy of the record at key.
func (m SnapshotMap[K, V]) Get(key K) (V, bool) {
	if value, ok := m.lookup(key); ok {
		return *value, true
	}
	var zero V
	return zero, false
}

// GetShared retains one immutable record without copying its contents.
// Callers must not mutate it.
func (m SnapshotMap[K, V]) GetShared(key K) *V {
	value, _ := m.lookup(key)
	return value
}

// GetMut copies the record at key into this map and returns it for editing.
func (m *SnapshotMap[K, V]) GetMut(key K) *V {
	value, ok := m.lookup(key)
	if !ok {
		return nil
	}
	clone := *value
	m.store(key, &clone)
	return &clone
}

func (m SnapshotMap[K, V]) ContainsKey(key K) bool {
	_, ok := m.lookup(key)
	return ok
}

// Insert stores value at key and returns the previous record, if any.
func (m *SnapshotMap[K, V]) Insert(key K, value V) (V, bool) {
	previous, ok := m.InsertShared(key, value)
	if !ok {
		var zero V
		return zero, false
	}
	return *previous, true
}

// InsertShared replaces a record without copying the previous value for the
// caller.
func (m *SnapshotMap[K, V]) InsertShared(key K, value V) (*V, bool) {
	previous, ok := m.lookup(key)
	m.store(key, &value)
	return previous, ok
}

func (m *SnapshotMap[K, V]) Remove(key K) (V, bool) {
	previous := m.RemoveShared(key)
	if previous == nil {
		var zero V
		return zero, false
	}
	return *previous, true
}

// RemoveShared removes a record while retaining its shared contents for
// existing readers.
func (m *SnapshotMap[K, V]) RemoveShared(key K) *V {
	previous, ok := m.lookup(key)
	if !ok {
		return nil
	}
	m.tree = m.tree.Delete(key)
	return previous
}

func (m *SnapshotMap[K, V]) Clear() {
	m.tree = snapshotTree{}
}

// All yields every key and its shared record in key order. Callers must not
// mutate the records.
func (m SnapshotMap[K, V]) All() iter.Seq2[K, *V] {
	return func(yield func(K, *V) bool) {
		for c := m.cursor(); c.ok; c.advance() {
			if !yield(c.key, c.value) {
				return
			}
		}
	}
}

func (m SnapshotMap[K, V]) Keys() iter.Seq[K] {
	return func(yield func(K) bool) {
		for key := range m.All() {
			if !yield(key) {
				return
			}
		}
	}
}

// Values yields the shared records in key order. Callers must not mutate them.
func (m SnapshotMap[K, V]) Values() iter.Seq[*V] {
	return func(yield func(*V) bool) {
		for _, value := range m.All() {
			if !yield(value) {
				return
			}
		}
	}
}

// Changes yields what is needed to turn this snapshot into next: each key
// whose record was added or changed with its new record, and each removed
// key with nil, in key order. Shared records are skipped without calling eq,
// and an unchanged map is not walked at all.
//
// Rust's imbl diff also skips shared subtrees of maps that differ;
// immutable.SortedMap does not expose its nodes, so this walks both maps
// once in order.
func (m SnapshotMap[K, V]) Changes(next SnapshotMap[K, V], eq func(a, b *V) bool) iter.Seq2[K, *V] {
	return func(yield func(K, *V) bool) {
		if m.tree == next.tree {
			return
		}
		old, current := m.cursor(), next.cursor()
		for old.ok || current.ok {
			order := 0
			switch {
			case !current.ok:
				order = -1
			case !old.ok:
				order = 1
			default:
				order = cmp.Compare(old.key, current.key)
			}
			switch {
			case order < 0:
				if !yield(old.key, nil) {
					return
				}
				old.advance()
			case order > 0:
				if !yield(current.key, current.value) {
					return
				}
				current.advance()
			default:
				if old.value != current.value && !eq(old.value, current.value) {
					if !yield(current.key, current.value) {
						return
					}
				}
				old.advance()
				current.advance()
			}
		}
	}
}

// IntoValues yields copies of the records in key order.
func (m SnapshotMap[K, V]) IntoValues() iter.Seq[V] {
	return func(yield func(V) bool) {
		for _, value := range m.All() {
			if !yield(*value) {
				return
			}
		}
	}
}

// FirstValueMut is the first record, copied for editing; nil when empty.
func (m *SnapshotMap[K, V]) FirstValueMut() *V {
	first := m.cursor()
	if !first.ok {
		return nil
	}
	return m.GetMut(first.key)
}

func (m *SnapshotMap[K, V]) Entry(key K) SnapshotEntry[K, V] {
	return SnapshotEntry[K, V]{snapshotMap: m, key: key}
}

func (m *SnapshotMap[K, V]) Retain(keep func(K, *V) bool) {
	var removed []K
	for key, value := range m.All() {
		if !keep(key, value) {
			removed = append(removed, key)
		}
	}
	for _, key := range removed {
		m.tree = m.tree.Delete(key)
	}
	m.tree = settled(m.tree)
}

// CopyEntry makes key hold source's entry when keep is true and removes it
// otherwise. An entry that already shares source's value is left alone, so
// the tree path stays shared with earlier versions of this map.
func (m *SnapshotMap[K, V]) CopyEntry(source SnapshotMap[K, V], key K, keep bool) {
	value, ok := source.lookup(key)
	if !ok || !keep {
		m.RemoveShared(key)
		return
	}
	if held, ok := m.lookup(key); !ok || held != value {
		m.store(key, value)
	}
}

// Filtered selects a smaller view while sharing the retained records'
// contents.
func (m SnapshotMap[K, V]) Filtered(keep func(K, *V) bool) SnapshotMap[K, V] {
	filtered := newSnapshotTreeBuilder[K]()
	for key, value := range m.All() {
		if keep(key, value) {
			filtered.Set(key, value)
		}
	}
	return SnapshotMap[K, V]{tree: filtered.Map()}
}

// Extend inserts every pair.
func (m *SnapshotMap[K, V]) Extend(pairs iter.Seq2[K, V]) {
	if m.IsEmpty() {
		// Nothing else holds a fresh tree, so it may be built in place.
		fresh := newSnapshotTreeBuilder[K]()
		for key, value := range pairs {
			fresh.Set(key, &value)
		}
		m.tree = fresh.Map()
		return
	}
	for key, value := range pairs {
		m.store(key, &value)
	}
}

// Index is the shared record at key; it panics when the key is absent.
func (m SnapshotMap[K, V]) Index(key K) *V {
	value, ok := m.lookup(key)
	if !ok {
		panic("snapshot map key is absent")
	}
	return value
}

// IndexMut is the record at key, copied for editing; it panics when the key
// is absent.
func (m *SnapshotMap[K, V]) IndexMut(key K) *V {
	value := m.GetMut(key)
	if value == nil {
		panic("snapshot map key is absent")
	}
	return value
}

// Equal compares two maps record by record (Rust's derived PartialEq).
// Shared records, and copies of the same map, compare equal without eq.
func (m SnapshotMap[K, V]) Equal(other SnapshotMap[K, V], eq func(a, b *V) bool) bool {
	if m.Len() != other.Len() {
		return false
	}
	if m.tree == other.tree {
		return true
	}
	a, b := m.cursor(), other.cursor()
	for ; a.ok; a.advance() {
		if cmp.Compare(a.key, b.key) != 0 || (a.value != b.value && !eq(a.value, b.value)) {
			return false
		}
		b.advance()
	}
	return true
}

// MarshalJSON writes the map as a JSON object, with members ordered as
// encoding/json orders a Go map's.
func (m SnapshotMap[K, V]) MarshalJSON() ([]byte, error) {
	if m.IsEmpty() {
		return []byte("{}"), nil
	}
	entries := make(map[K]*V, m.Len())
	for key, value := range m.All() {
		entries[key] = value
	}
	return relayMarshalJSON(entries)
}

// UnmarshalJSON reads a JSON object.
func (m *SnapshotMap[K, V]) UnmarshalJSON(data []byte) error {
	var entries map[K]*V
	if err := json.Unmarshal(data, &entries); err != nil {
		return err
	}
	tree := newSnapshotTreeBuilder[K]()
	for key, value := range entries {
		tree.Set(key, value)
	}
	m.tree = tree.Map()
	return nil
}

// SnapshotMapKeysWithPrefix yields the keys that begin with prefix, in order,
// without visiting the others (Rust's keys_with_prefix on a String-keyed
// map).
func SnapshotMapKeysWithPrefix[V any](m SnapshotMap[string, V], prefix string) iter.Seq[string] {
	return func(yield func(string) bool) {
		if m.tree.tree == nil {
			return
		}
		entries := m.tree.Iterator()
		entries.Seek(prefix)
		for !entries.Done() {
			key, _, _ := entries.Next()
			if !strings.HasPrefix(key.(string), prefix) || !yield(key.(string)) {
				return
			}
		}
	}
}

type SnapshotEntry[K cmp.Ordered, V any] struct {
	snapshotMap *SnapshotMap[K, V]
	key         K
}

func (e SnapshotEntry[K, V]) OrInsertWith(value func() V) *V {
	if !e.snapshotMap.ContainsKey(e.key) {
		e.snapshotMap.Insert(e.key, value())
	}
	return e.snapshotMap.GetMut(e.key)
}
