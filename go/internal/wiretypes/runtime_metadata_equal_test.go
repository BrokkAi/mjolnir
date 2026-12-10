package wiretypes

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The guard below walks a fully populated RuntimeMetadata by reflection and
// changes one value at a time, at every depth: a field added to the metadata
// or to a type it owns, but left out of Equal, fails here. A change counts
// only when it alters the serialized form, which is what Equal promises to
// compare; the fields serde skips but Equal compares (MountHistory, the
// browser reasons of an availability) are required to differ regardless.

var metadataGuardInterfaces = map[reflect.Type][]any{
	reflect.TypeFor[core.NotificationDismissal](): {
		core.NotificationDismissalFailure{}, core.NotificationDismissalQuestion{},
		core.NotificationDismissalReadThrough{}, core.NotificationDismissalStack{},
	},
	reflect.TypeFor[core.EntryMessage](): {
		core.EntryMessageLocating{}, core.EntryMessageFound{}, core.EntryMessageNone{},
	},
	reflect.TypeFor[core.TurnReviewPhase](): {
		core.TurnReviewPhaseCapturingDelta{}, core.TurnReviewPhaseRunning{},
	},
	reflect.TypeFor[UiAction](): {UiActionPaneSize{}},
}

// compared lists the fields tagged json:"-" that Equal compares anyway.
var metadataGuardComparedUnserialized = map[string]bool{"MountHistory": true, "Browser": true}

func isGuardSnapshotMap(t reflect.Type) bool { return strings.HasPrefix(t.Name(), "SnapshotMap[") }
func isGuardShared(t reflect.Type) bool      { return strings.HasPrefix(t.Name(), "SharedSnapshot[") }

// populate gives every reachable value a non-zero form, one element per
// collection.
func populate(v reflect.Value) {
	t := v.Type()
	switch {
	case t == reflect.TypeFor[core.Config]():
		v.Set(reflect.ValueOf(core.DefaultConfig()))
		return
	case t == reflect.TypeFor[CardFormSource]():
		v.SetInt(int64(CardFormSourceElicitation))
		return
	case t == reflect.TypeFor[[]ReviewerQuestion]():
		// A question's form holds unions the guard does not build; a
		// review's questions are compared by their serialized form.
		return
	case isGuardSnapshotMap(t):
		insert := v.Addr().MethodByName("Insert")
		element := reflect.New(insert.Type().In(1)).Elem()
		populate(element)
		insert.Call([]reflect.Value{reflect.ValueOf("k"), element})
		return
	case isGuardShared(t):
		populate(v.Addr().MethodByName("Mut").Call(nil)[0].Elem())
		return
	}
	// Types that write only some of their fields, by a mode they carry, are
	// populated in the mode that writes the most.
	defer func() {
		switch t {
		case reflect.TypeFor[core.SubagentPolicy]():
			v.FieldByName("Mode").SetString(string(core.SubagentPolicyMjolnir))
		case reflect.TypeFor[core.ProvisionStage]():
			v.FieldByName("Kind").SetString(string(core.ProvisionStagePreparingHarness))
		}
	}()
	switch t.Kind() {
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1.5)
	case reflect.String:
		v.SetString("x")
	case reflect.Pointer:
		v.Set(reflect.New(t.Elem()))
		populate(v.Elem())
	case reflect.Slice:
		v.Set(reflect.MakeSlice(t, 1, 1))
		populate(v.Index(0))
	case reflect.Array:
		for i := range v.Len() {
			populate(v.Index(i))
		}
	case reflect.Map:
		v.Set(reflect.MakeMap(t))
		key := reflect.New(t.Key()).Elem()
		if key.Kind() == reflect.String {
			key.SetString("k")
		}
		element := reflect.New(t.Elem()).Elem()
		populate(element)
		v.SetMapIndex(key, element)
	case reflect.Struct:
		for i := range t.NumField() {
			if t.Field(i).IsExported() {
				populate(v.Field(i))
			}
		}
	case reflect.Interface:
		if impls := metadataGuardInterfaces[t]; len(impls) > 0 {
			impl := reflect.New(reflect.TypeOf(impls[0])).Elem()
			populate(impl)
			v.Set(impl)
		}
	default:
		// Channels, functions and the like hold nothing serialized.
	}
}

func populatedMetadata() *RuntimeMetadata {
	var m RuntimeMetadata
	populate(reflect.ValueOf(&m).Elem())
	return &m
}

// guardWalk visits the values of a metadata in a fixed order. Each site is
// one place a value can be changed. The site numbered target is changed and
// the walk stops; with target -1 the sites are only counted.
type guardWalk struct {
	target int
	seen   int
	hit    bool
	// emptiness selects the variants of collection sites: the collection
	// emptied when false, absent (nil) when true. Only collection sites
	// count in the emptiness walks.
	emptiness  bool
	absent     bool
	site       string
	unserialed bool
}

// at counts one site; it applies the change when the site is the target.
func (w *guardWalk) at(name string, apply func()) {
	if w.hit {
		return
	}
	if w.seen == w.target {
		w.hit = true
		w.site = name
		apply()
	}
	w.seen++
}

func (w *guardWalk) walk(path string, v reflect.Value, unserialized bool) {
	if w.hit {
		return
	}
	t := v.Type()
	collection := func(empty func(), absent func()) {
		w.at(path, func() {
			w.unserialed = unserialized
			if w.absent {
				absent()
			} else {
				empty()
			}
		})
	}
	switch {
	case t == reflect.TypeFor[core.Config]():
		if !w.emptiness {
			w.at(path, func() {
				w.unserialed = unserialized
				v.Addr().Interface().(*core.Config).SidebarSize = core.PaneSizeMaximized
			})
		}
		return
	case isGuardSnapshotMap(t):
		if !w.emptiness {
			w.at(path+" (cleared)", func() {
				w.unserialed = unserialized
				v.Addr().MethodByName("Clear").Call(nil)
			})
		}
		entry := v.Addr().MethodByName("GetMut").Call([]reflect.Value{reflect.ValueOf("k")})[0]
		if !entry.IsNil() {
			w.walk(path+"[k]", entry.Elem(), unserialized)
		}
		return
	case isGuardShared(t):
		inner := v.Addr().MethodByName("Mut").Call(nil)[0].Elem()
		if w.emptiness {
			if k := inner.Kind(); k == reflect.Slice || k == reflect.Map {
				// A snapshot that was never published reads as an empty one.
				w.at(path+" (unpublished)", func() {
					w.unserialed = unserialized
					if w.absent {
						v.Set(reflect.Zero(t))
					} else {
						if k == reflect.Map {
							inner.Set(reflect.MakeMap(inner.Type()))
						} else {
							inner.Set(reflect.MakeSlice(inner.Type(), 0, 0))
						}
					}
				})
			}
		} else {
			w.at(path+" (unpublished)", func() {
				w.unserialed = unserialized
				v.Set(reflect.Zero(t))
			})
		}
		w.walk(path+".*", inner, unserialized)
		return
	}
	switch t.Kind() {
	case reflect.Bool:
		if !w.emptiness {
			w.at(path, func() { w.unserialed = unserialized; v.SetBool(!v.Bool()) })
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if !w.emptiness {
			w.at(path, func() { w.unserialed = unserialized; v.SetInt(v.Int() + 1) })
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if !w.emptiness {
			w.at(path, func() { w.unserialed = unserialized; v.SetUint(v.Uint() + 1) })
		}
	case reflect.Float32, reflect.Float64:
		if !w.emptiness {
			w.at(path, func() { w.unserialed = unserialized; v.SetFloat(v.Float() + 1) })
		}
	case reflect.String:
		if !w.emptiness {
			w.at(path, func() { w.unserialed = unserialized; v.SetString(v.String() + "!") })
		}
	case reflect.Pointer:
		if v.IsNil() {
			return
		}
		if !w.emptiness {
			w.at(path+" (nil)", func() { w.unserialed = unserialized; v.Set(reflect.Zero(t)) })
		}
		if w.hit {
			return
		}
		w.walk(path+"->", v.Elem(), unserialized)
	case reflect.Slice:
		if v.Len() == 0 {
			return
		}
		collection(
			func() { v.Set(reflect.MakeSlice(t, 0, 0)) },
			func() { v.Set(reflect.Zero(t)) })
		if w.hit {
			return
		}
		w.walk(path+"[0]", v.Index(0), unserialized)
	case reflect.Array:
		for i := range v.Len() {
			w.walk(fmt.Sprintf("%s[%d]", path, i), v.Index(i), unserialized)
		}
	case reflect.Map:
		if v.Len() == 0 {
			return
		}
		collection(
			func() { v.Set(reflect.MakeMap(t)) },
			func() { v.Set(reflect.Zero(t)) })
		if w.hit {
			return
		}
		key := v.MapKeys()[0]
		element := reflect.New(t.Elem()).Elem()
		element.Set(v.MapIndex(key))
		w.walk(path+"[k]", element, unserialized)
		if w.hit {
			v.SetMapIndex(key, element)
		}
	case reflect.Struct:
		for i := range t.NumField() {
			field := t.Field(i)
			if !field.IsExported() {
				continue
			}
			skipped := unserialized
			if field.Tag.Get("json") == "-" {
				if !metadataGuardComparedUnserialized[field.Name] {
					continue
				}
				skipped = true
			}
			w.walk(path+"."+field.Name, v.Field(i), skipped)
		}
	case reflect.Interface:
		if v.IsNil() {
			return
		}
		if !w.emptiness {
			w.at(path+" (nil)", func() { w.unserialed = unserialized; v.Set(reflect.Zero(t)) })
		}
		if w.hit {
			return
		}
		dynamic := reflect.New(v.Elem().Type()).Elem()
		dynamic.Set(v.Elem())
		w.walk(path+"."+dynamic.Type().Name(), dynamic, unserialized)
		if w.hit {
			v.Set(dynamic)
		}
	default:
		// Channels, functions and the like hold nothing serialized.
	}
}

func guardJSON(t *testing.T, m *RuntimeMetadata) string {
	t.Helper()
	encoded, err := m.MarshalJSON()
	if err != nil {
		t.Fatalf("the populated metadata does not serialize: %v", err)
	}
	return string(encoded)
}

func guardSites(emptiness bool) int {
	w := guardWalk{target: -1, emptiness: emptiness}
	m := populatedMetadata()
	w.walk("RuntimeMetadata", reflect.ValueOf(m).Elem(), false)
	return w.seen
}

func TestRuntimeMetadataEqualComparesEveryField(t *testing.T) {
	base := populatedMetadata()
	if !base.Equal(populatedMetadata()) {
		t.Fatal("two identically populated metadata values are not equal")
	}
	baseJSON := guardJSON(t, base)
	sites := guardSites(false)
	if sites < 100 {
		t.Fatalf("the walk found only %d sites; it is not reaching the metadata's fields", sites)
	}
	inert := 0
	for target := range sites {
		w := guardWalk{target: target}
		changed := populatedMetadata()
		w.walk("RuntimeMetadata", reflect.ValueOf(changed).Elem(), false)
		if !w.hit {
			t.Fatalf("site %d vanished", target)
		}
		if guardJSON(t, changed) == baseJSON && !w.unserialed {
			inert++
			continue
		}
		if base.Equal(changed) || changed.Equal(base) {
			t.Errorf("changing %s is not seen by Equal", w.site)
		}
	}
	t.Logf("%d sites changed, %d did not alter the serialized form", sites-inert, inert)
	if inert*10 > sites {
		t.Errorf("%d of %d sites did not alter the serialized form", inert, sites)
	}
}

func TestRuntimeMetadataEqualTreatsAbsentAndEmptyAsEqual(t *testing.T) {
	sites := guardSites(true)
	if sites < 10 {
		t.Fatalf("the walk found only %d collections", sites)
	}
	compared := 0
	for target := range sites {
		empty := guardWalk{target: target, emptiness: true}
		absent := guardWalk{target: target, emptiness: true, absent: true}
		a, b := populatedMetadata(), populatedMetadata()
		empty.walk("RuntimeMetadata", reflect.ValueOf(a).Elem(), false)
		absent.walk("RuntimeMetadata", reflect.ValueOf(b).Elem(), false)
		if !empty.hit || !absent.hit {
			t.Fatalf("collection %d vanished", target)
		}
		if empty.unserialed || guardJSON(t, a) != guardJSON(t, b) {
			// A collection nested in a type that writes null for an absent
			// one is not interchangeable with an empty one.
			continue
		}
		compared++
		if !a.Equal(b) || !b.Equal(a) {
			t.Errorf("%s: an absent collection differs from an empty one", empty.site)
		}
	}
	if compared < 10 {
		t.Fatalf("only %d collections were compared", compared)
	}
}
