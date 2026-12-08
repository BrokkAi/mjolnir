package snapshotcanary

import "github.com/BrokkAi/mjolnir/go/internal/core"

// Exercise keeps downstream instantiations and their operations in the archive.
func Exercise() (int, error) {
	var a core.SnapshotMap[string, int]
	a.Insert("a", 1)
	a.Get("a")
	if v := a.GetMut("a"); v != nil {
		*v = 2
	}
	b := a
	a.Remove("a")
	b.Extend(func(yield func(string, int) bool) { yield("b", 3) })
	c := b.Filtered(func(_ string, _ *int) bool { return true })
	n := 0
	for _, v := range c.All() {
		n += *v
	}
	for range core.SnapshotMapKeysWithPrefix(c, "a") {
		n++
	}
	if b.Equal(c, func(x, y *int) bool { return *x == *y }) {
		n++
	}
	data, err := c.MarshalJSON()
	if err != nil {
		return n, err
	}
	err = a.UnmarshalJSON(data)
	if err != nil {
		return n, err
	}
	var d core.SnapshotMap[int, string]
	d.Insert(1, "x")
	d.Get(1)
	d.GetMut(1)
	e := d
	d.Remove(1)
	e.Extend(func(yield func(int, string) bool) { yield(2, "y") })
	f := e.Filtered(func(_ int, _ *string) bool { return true })
	for _, v := range f.All() {
		n += len(*v)
	}
	if e.Equal(f, func(x, y *string) bool { return *x == *y }) {
		n++
	}
	data, err = f.MarshalJSON()
	if err != nil {
		return n, err
	}
	err = d.UnmarshalJSON(data)
	return n, err
}
