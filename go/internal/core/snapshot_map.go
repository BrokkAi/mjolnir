// Port of mj-core/src/snapshot_map.rs.
//
// Immutable snapshots with copy-on-write updates to individual records.
//
// Go has no reference counts to tell a shared value from a unique one, so
// every edit copies what it changes and leaves every previously published
// value intact. SnapshotMap keeps its records in a persistent B+tree
// (a persistent B+tree), as Rust keeps them in imbl's OrdMap: copying a map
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
	if m.tree.root == nil {
		return nil, false
	}
	if m.tree.root.strings {
		s, _ := any(key).(string)
		value, ok := m.tree.GetString(s)
		if !ok {
			return nil, false
		}
		return value.(*V), true
	}
	value, ok := m.tree.Get(key)
	if !ok {
		return nil, false
	}
	return value.(*V), true
}

func (m *SnapshotMap[K, V]) store(key K, value *V) {
	if m.tree.root == nil {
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
	if m.tree.root != nil {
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
	if m.tree.root == nil {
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
func (m SnapshotMap[K, V]) Changes(next SnapshotMap[K, V], eq func(a, b *V) bool) iter.Seq2[K, *V] {
	return func(yield func(K, *V) bool) {
		if m.tree == next.tree {
			return
		}
		snapshotDiff(m.tree.root, next.tree.root, func(key, old, current any) bool {
			var before, after *V
			if old != nil {
				before = old.(*V)
			}
			if current != nil {
				after = current.(*V)
			}
			if old != nil && current != nil && (before == after || eq(before, after)) {
				return true
			}
			return yield(key.(K), after)
		}, nil)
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
	equal := true
	snapshotDiff(m.tree.root, other.tree.root, func(_, a, b any) bool {
		if a == nil || b == nil || (a != b && !eq(a.(*V), b.(*V))) {
			equal = false
			return false
		}
		return true
	}, nil)
	return equal
}

func appendSerdePlainString(dst []byte, s string) ([]byte, error) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x7f || c == '"' || c == '\\' {
			encoded, err := SerdeJSON(s)
			if err != nil {
				return nil, err
			}
			return append(dst, encoded...), nil
		}
	}
	dst = append(dst, '"')
	dst = append(dst, s...)
	return append(dst, '"'), nil
}

func marshalStringSnapshotMap[V ~string](m SnapshotMap[string, V]) ([]byte, error) {
	buf := make([]byte, 0, m.Len()*48+2)
	buf = append(buf, '{')
	first := true
	var err error
	for key, value := range m.All() {
		if !first {
			buf = append(buf, ',')
		}
		first = false
		if buf, err = appendSerdePlainString(buf, key); err != nil {
			return nil, err
		}
		buf = append(buf, ':')
		if value == nil {
			buf = append(buf, "null"...)
			continue
		}
		if buf, err = appendSerdePlainString(buf, string(*value)); err != nil {
			return nil, err
		}
	}
	return append(buf, '}'), nil
}

// MarshalJSON writes the map as a JSON object, with members ordered as
// encoding/json orders a Go map's.
func (m SnapshotMap[K, V]) MarshalJSON() ([]byte, error) {
	if m.IsEmpty() {
		return []byte("{}"), nil
	}
	switch typed := any(m).(type) {
	case SnapshotMap[string, SessionAttention]:
		return marshalStringSnapshotMap(typed)
	case SnapshotMap[string, string]:
		return marshalStringSnapshotMap(typed)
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
		if m.tree.root == nil {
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
