package core

import (
	"cmp"
	"slices"
	"sort"
)

const snapshotMaxEntries = 32
const snapshotMinEntries = 16

type snapshotOrder interface{ Compare(any, any) int }
type snapshotKeyOrder[K cmp.Ordered] struct{}

func (snapshotKeyOrder[K]) Compare(a, b any) int { return cmp.Compare(a.(K), b.(K)) }

type snapshotNode struct {
	keys     []any           // leaf keys, or the first key of each child
	values   []any           // only leaves
	children []*snapshotNode // only internal nodes
	owner    *snapshotOwner
}
type snapshotOwner struct{ _ byte }
type snapshotRoot struct {
	node    *snapshotNode
	size    int
	order   snapshotOrder
	strings bool
}
type snapshotTree struct{ root *snapshotRoot }
type snapshotBuilder struct{ builder *snapshotBuildState }
type snapshotBuildState struct {
	tree  snapshotTree
	owner *snapshotOwner
}
type snapshotIterator struct{ iterator *snapshotWalk }

func (r *snapshotRoot) compare(a, b any) int {
	if r.strings {
		return cmp.Compare(a.(string), b.(string))
	}
	return r.order.Compare(a, b)
}
func newSnapshotTreeBuilder[K cmp.Ordered]() snapshotBuilder {
	var k K
	_, strings := any(k).(string)
	return makeSnapshotBuilder(snapshotKeyOrder[K]{}, strings)
}
func newSnapshotTree[K cmp.Ordered]() snapshotTree {
	var k K
	_, strings := any(k).(string)
	return makeSnapshotTree(snapshotKeyOrder[K]{}, strings)
}

//go:noinline
func makeSnapshotTree(order snapshotOrder, strings bool) snapshotTree {
	return snapshotTree{&snapshotRoot{order: order, strings: strings}}
}

//go:noinline
func makeSnapshotBuilder(order snapshotOrder, strings bool) snapshotBuilder {
	return snapshotBuilder{&snapshotBuildState{tree: makeSnapshotTree(order, strings), owner: &snapshotOwner{}}}
}
func settled(t snapshotTree) snapshotTree {
	if t.root == nil || t.root.size == 0 {
		return snapshotTree{}
	}
	return t
}
func cloneNode(n *snapshotNode, owner *snapshotOwner) *snapshotNode {
	if owner != nil && n.owner == owner {
		return n
	}
	return &snapshotNode{keys: append([]any(nil), n.keys...), values: append([]any(nil), n.values...), children: append([]*snapshotNode(nil), n.children...), owner: owner}
}
func nodeIndex(r *snapshotRoot, n *snapshotNode, key any) int {
	if r != nil && r.strings {
		k := key.(string)
		lo, hi := 0, len(n.keys)
		for lo < hi {
			mid := (lo + hi) >> 1
			if n.keys[mid].(string) < k {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		return lo
	}
	return sort.Search(len(n.keys), func(i int) bool { return r.compare(n.keys[i], key) >= 0 })
}
func childIndex(r *snapshotRoot, n *snapshotNode, key any) int {
	if r != nil && r.strings {
		k := key.(string)
		lo, hi := 0, len(n.keys)
		for lo < hi {
			mid := (lo + hi) >> 1
			if n.keys[mid].(string) <= k {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo > 0 {
			lo--
		}
		return lo
	}
	i := sort.Search(len(n.keys), func(i int) bool { return r.compare(n.keys[i], key) > 0 })
	if i > 0 {
		i--
	}
	return i
}
func refresh(n *snapshotNode) {
	for i, c := range n.children {
		n.keys[i] = c.keys[0]
	}
}
func insertSlice[T any](s []T, i int, v T, owned bool) []T {
	if owned {
		if len(s) < cap(s) {
			s = append(s, v)
			copy(s[i+1:], s[i:])
			s[i] = v
			return s
		}
		next := min(max(cap(s)*2, 4), snapshotMaxEntries)
		if next <= len(s) {
			next = len(s) + 1
		}
		out := make([]T, len(s)+1, next)
		copy(out, s[:i])
		out[i] = v
		copy(out[i+1:], s[i:])
		return out
	}
	out := make([]T, len(s)+1)
	copy(out, s[:i])
	out[i] = v
	copy(out[i+1:], s[i:])
	return out
}
func insertNode(r *snapshotRoot, n *snapshotNode, key, value any, owner *snapshotOwner) (*snapshotNode, *snapshotNode, bool, bool) {
	owned := owner != nil && n.owner == owner
	if len(n.children) == 0 {
		i := nodeIndex(r, n, key)
		if i < len(n.keys) && r.compare(n.keys[i], key) == 0 {
			if n.values[i] == value {
				return n, nil, false, false
			}
			n = cloneNode(n, owner)
			n.values[i] = value
			return n, nil, false, true
		}
		if owned {
			n.keys = insertSlice(n.keys, i, key, true)
			n.values = insertSlice(n.values, i, value, true)
		} else {
			n = &snapshotNode{
				keys:   insertSlice(n.keys, i, key, false),
				values: insertSlice(n.values, i, value, false),
				owner:  owner,
			}
		}
	} else {
		i := childIndex(r, n, key)
		c, split, added, changed := insertNode(r, n.children[i], key, value, owner)
		if !changed {
			return n, nil, false, false
		}
		if split == nil {
			n = cloneNode(n, owner)
			n.children[i] = c
		} else if owned {
			n.children[i] = c
			n.children = insertSlice(n.children, i+1, split, true)
			n.keys = insertSlice(n.keys, i+1, split.keys[0], true)
		} else {
			children := insertSlice(n.children, i+1, split, false)
			children[i] = c
			n = &snapshotNode{
				keys:     insertSlice(n.keys, i+1, split.keys[0], false),
				children: children,
				owner:    owner,
			}
		}
		refresh(n)
		if len(n.keys) <= snapshotMaxEntries {
			return n, nil, added, true
		}
		right := &snapshotNode{keys: slices.Clone(n.keys[snapshotMinEntries:]), children: slices.Clone(n.children[snapshotMinEntries:]), owner: owner}
		n.keys = slices.Clone(n.keys[:snapshotMinEntries])
		n.children = slices.Clone(n.children[:snapshotMinEntries])
		return n, right, added, true
	}
	if len(n.keys) <= snapshotMaxEntries {
		return n, nil, true, true
	}
	right := &snapshotNode{keys: slices.Clone(n.keys[snapshotMinEntries:]), values: slices.Clone(n.values[snapshotMinEntries:]), owner: owner}
	n.keys = slices.Clone(n.keys[:snapshotMinEntries])
	n.values = slices.Clone(n.values[:snapshotMinEntries])
	return n, right, true, true
}
func treeSet(t snapshotTree, key, value any, owner *snapshotOwner) snapshotTree {
	r := t.root
	if r.node == nil {
		nr := *r
		nr.node = &snapshotNode{keys: []any{key}, values: []any{value}, owner: owner}
		nr.size = 1
		return snapshotTree{&nr}
	}
	n, split, added, changed := insertNode(r, r.node, key, value, owner)
	if !changed {
		return t
	}
	nr := *r
	if added {
		nr.size++
	}
	if split != nil {
		n = &snapshotNode{keys: []any{n.keys[0], split.keys[0]}, children: []*snapshotNode{n, split}, owner: owner}
	}
	nr.node = n
	return snapshotTree{&nr}
}

//go:noinline
func (t snapshotTree) Set(k, v any) snapshotTree { return treeSet(t, k, v, nil) }

//go:noinline
func (t snapshotTree) Len() int { return t.root.size }

func (t snapshotTree) getString(k string) (any, bool) {
	n := t.root.node
	if n == nil {
		return nil, false
	}
	for len(n.children) > 0 {
		lo, hi := 0, len(n.keys)
		for lo < hi {
			mid := (lo + hi) >> 1
			if n.keys[mid].(string) <= k {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo > 0 {
			lo--
		}
		n = n.children[lo]
	}
	lo, hi := 0, len(n.keys)
	for lo < hi {
		mid := (lo + hi) >> 1
		if n.keys[mid].(string) < k {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(n.keys) && n.keys[lo].(string) == k {
		return n.values[lo], true
	}
	return nil, false
}

//go:noinline
func (t snapshotTree) GetString(k string) (any, bool) {
	if t.root == nil {
		return nil, false
	}
	if !t.root.strings {
		return t.Get(k)
	}
	return t.getString(k)
}

//go:noinline
func (t snapshotTree) Get(key any) (any, bool) {
	if t.root != nil && t.root.strings {
		return t.getString(key.(string))
	}
	n := t.root.node
	for n != nil && len(n.children) > 0 {
		n = n.children[childIndex(t.root, n, key)]
	}
	if n == nil {
		return nil, false
	}
	i := nodeIndex(t.root, n, key)
	if i < len(n.keys) && t.root.compare(n.keys[i], key) == 0 {
		return n.values[i], true
	}
	return nil, false
}
func deleteNode(r *snapshotRoot, n *snapshotNode, key any) (*snapshotNode, bool) {
	if len(n.children) == 0 {
		i := nodeIndex(r, n, key)
		if i == len(n.keys) || r.compare(n.keys[i], key) != 0 {
			return n, false
		}
		n = cloneNode(n, nil)
		copy(n.keys[i:], n.keys[i+1:])
		copy(n.values[i:], n.values[i+1:])
		n.keys[len(n.keys)-1] = nil
		n.values[len(n.values)-1] = nil
		n.keys = n.keys[:len(n.keys)-1]
		n.values = n.values[:len(n.values)-1]
		return n, true
	}
	i := childIndex(r, n, key)
	c, ok := deleteNode(r, n.children[i], key)
	if !ok {
		return n, false
	}
	n = cloneNode(n, nil)
	n.children[i] = c
	if len(c.keys) < snapshotMinEntries && len(n.children) > 1 {
		left := i
		if left > 0 {
			left--
		}
		leftNode := n.children[left]
		rightNode := n.children[left+1]
		keys := slices.Concat(leftNode.keys, rightNode.keys)
		var values []any
		var children []*snapshotNode
		if len(leftNode.children) > 0 {
			children = slices.Concat(leftNode.children, rightNode.children)
		} else {
			values = slices.Concat(leftNode.values, rightNode.values)
		}
		if len(keys) <= snapshotMaxEntries {
			n.children[left] = &snapshotNode{keys: keys, values: values, children: children}
			copy(n.children[left+1:], n.children[left+2:])
			copy(n.keys[left+1:], n.keys[left+2:])
			n.children[len(n.children)-1] = nil
			n.keys[len(n.keys)-1] = nil
			n.children = n.children[:len(n.children)-1]
			n.keys = n.keys[:len(n.keys)-1]
		} else {
			mid := len(keys) / 2
			a := &snapshotNode{keys: slices.Clone(keys[:mid])}
			b := &snapshotNode{keys: slices.Clone(keys[mid:])}
			if len(children) > 0 {
				a.children = slices.Clone(children[:mid])
				b.children = slices.Clone(children[mid:])
			} else {
				a.values = slices.Clone(values[:mid])
				b.values = slices.Clone(values[mid:])
			}
			n.children[left] = a
			n.children[left+1] = b
		}
	}
	refresh(n)
	return n, true
}

//go:noinline
func (t snapshotTree) Delete(key any) snapshotTree {
	n, ok := deleteNode(t.root, t.root.node, key)
	if !ok {
		return t
	}
	r := *t.root
	r.size--
	if r.size == 0 {
		return snapshotTree{}
	}
	if len(n.children) == 1 {
		n = n.children[0]
	}
	r.node = n
	return snapshotTree{&r}
}

//go:noinline
func (b snapshotBuilder) Set(k, v any) {
	b.builder.tree = treeSet(b.builder.tree, k, v, b.builder.owner)
}

//go:noinline
func (b snapshotBuilder) Map() snapshotTree {
	t := settled(b.builder.tree)
	b.builder.owner = &snapshotOwner{}
	return t
}

type snapshotFrame struct {
	node  *snapshotNode
	index int
}
type snapshotWalk struct {
	root *snapshotRoot
	path []snapshotFrame
	buf  [8]snapshotFrame
}

func (w *snapshotWalk) init(r *snapshotRoot) {
	w.root = r
	w.path = w.buf[:0]
	if r != nil && r.node != nil {
		w.descend(r.node)
	}
}

func newSnapshotWalk(r *snapshotRoot) *snapshotWalk {
	w := &snapshotWalk{}
	w.init(r)
	return w
}
func (w *snapshotWalk) descend(n *snapshotNode) {
	for {
		w.path = append(w.path, snapshotFrame{node: n})
		if len(n.children) == 0 {
			return
		}
		n = n.children[0]
	}
}
func (w *snapshotWalk) done() bool           { return len(w.path) == 0 }
func (w *snapshotWalk) leaf() *snapshotFrame { return &w.path[len(w.path)-1] }
func (w *snapshotWalk) past(depth int) {
	w.path = w.path[:depth]
	for len(w.path) > 0 {
		f := &w.path[len(w.path)-1]
		f.index++
		if f.index < len(f.node.children) {
			w.descend(f.node.children[f.index])
			return
		}
		w.path = w.path[:len(w.path)-1]
	}
}
func (w *snapshotWalk) advance() {
	f := w.leaf()
	f.index++
	if f.index == len(f.node.keys) {
		w.past(len(w.path) - 1)
	}
}
func (w *snapshotWalk) seek(key any) {
	w.path = w.buf[:0]
	if w.root == nil || w.root.node == nil {
		return
	}
	n := w.root.node
	for len(n.children) > 0 {
		i := childIndex(w.root, n, key)
		w.path = append(w.path, snapshotFrame{n, i})
		n = n.children[i]
	}
	i := nodeIndex(w.root, n, key)
	w.path = append(w.path, snapshotFrame{n, i})
	if i == len(n.keys) {
		w.past(len(w.path) - 1)
	}
}

//go:noinline
func (t snapshotTree) Iterator() snapshotIterator { return snapshotIterator{newSnapshotWalk(t.root)} }

//go:noinline
func (i snapshotIterator) Next() (any, any, bool) {
	w := i.iterator
	if w.done() {
		return nil, nil, false
	}
	f := w.leaf()
	k, v := f.node.keys[f.index], f.node.values[f.index]
	w.advance()
	return k, v, true
}

//go:noinline
func (i snapshotIterator) Seek(key any) { i.iterator.seek(key) }

//go:noinline
func (i snapshotIterator) Done() bool { return i.iterator.done() }

// snapshotDiff merges two walks, bypassing any shared subtree at its left edge.
// visits, when provided by tests, counts inspected leaf entries and skipped nodes.
func snapshotDiff(old, next *snapshotRoot, yield func(any, any, any) bool, visits *int) {
	var a, b snapshotWalk
	a.init(old)
	b.init(next)
	for !a.done() || !b.done() {
		if !a.done() && !b.done() && a.leaf().index == 0 && b.leaf().index == 0 {
			// The start of a subtree is reached when every child index below it is zero.
			ai, bi := len(a.path)-1, len(b.path)-1
			amin, bmin := ai, bi
			for amin > 0 && a.path[amin-1].index == 0 {
				amin--
			}
			for bmin > 0 && b.path[bmin-1].index == 0 {
				bmin--
			}
			foundA, foundB := -1, -1
			for x := amin; x <= ai && foundA < 0; x++ {
				for y := bmin; y <= bi; y++ {
					if a.path[x].node == b.path[y].node {
						foundA, foundB = x, y
						break
					}
				}
			}
			if foundA >= 0 {
				if visits != nil {
					*visits++
				}
				a.past(foundA)
				b.past(foundB)
				continue
			}
		}
		if visits != nil {
			*visits++
		}
		order := 0
		switch {
		case a.done():
			order = 1
		case b.done():
			order = -1
		default:
			af, bf := a.leaf(), b.leaf()
			order = old.compare(af.node.keys[af.index], bf.node.keys[bf.index])
		}
		switch {
		case order < 0:
			f := a.leaf()
			if !yield(f.node.keys[f.index], f.node.values[f.index], nil) {
				return
			}
			a.advance()
		case order > 0:
			f := b.leaf()
			if !yield(f.node.keys[f.index], nil, f.node.values[f.index]) {
				return
			}
			b.advance()
		default:
			af, bf := a.leaf(), b.leaf()
			av, bv := af.node.values[af.index], bf.node.values[bf.index]
			if av != bv && !yield(bf.node.keys[bf.index], av, bv) {
				return
			}
			a.advance()
			b.advance()
		}
	}
}
