//go:build unix

package core

import (
	"slices"
	"testing"
)

func TestRefProcessPathRequiresLiveParents(t *testing.T) {
	// The launcher, Git and its hook each have their own process group.
	tree := refProcessTree{group: 10, live: map[uint32]refProcess{
		10: {parent: 1, group: 10, start: 1},
		20: {parent: 10, group: 20, start: 2},
		30: {parent: 20, group: 30, start: 2},
	}}
	if path := tree.path(30); !slices.Equal(path, []uint32{30, 20, 10}) {
		t.Fatalf("missing hook ancestry: %v", path)
	}
	for name, parent := range map[string]refProcess{
		"missing link":   {parent: 11, group: 20, start: 2},
		"younger parent": {parent: 10, group: 20, start: 3},
		"cycle":          {parent: 30, group: 20, start: 2},
	} {
		tree.live[20] = parent
		if path := tree.path(30); path != nil {
			t.Errorf("%s admitted hook via %v", name, path)
		}
	}
}
