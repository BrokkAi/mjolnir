// Port of mj-store/src/database.rs.

// Normalized controller state and composer history stored in SQLite.
//
// Rust's database module root also re-exports its submodules; in Go they are
// the database_*.go files of this package.

package store

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

// TestSession is a fully populated stopped session record for tests.
func TestSession(id, bundle string) core.SessionRecord {
	nativeSessionID := "native-1"
	acpSessionTitle := "Agent title"
	lastCheckpointError := "temporary recovery failure"
	return core.SessionRecord{
		WorkspaceID:        core.DefaultWorkspaceID,
		ID:                 id,
		Title:              "test session",
		HarnessKind:        core.HarnessKindCodex,
		LastProfile:        "codex",
		BundleID:           bundle,
		TargetTemplateID:   "local",
		ResourceAllocation: core.SessionResourceAllocationContainer{Cpus: 8, MemoryBytes: 32 * 1024 * 1024 * 1024},
		AdditionalMounts: []core.AdditionalMount{{
			Source:      "/host/cache",
			Destination: "/mnt/cache",
			Access:      core.MountAccessCow,
		}},
		State: core.SessionStateStopped,
		Target: core.TargetLocatorLocalPodman{
			ContainerID:      "container-1",
			WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
		},
		NativeSessionID:           &nativeSessionID,
		ACPSessionTitle:           &acpSessionTitle,
		CreatedAt:                 "2026-08-12T00:00:00Z",
		UpdatedAt:                 "2026-08-12T01:00:00Z",
		ViewedThroughEventOrdinal: 7,
		LastCheckpointError:       &lastCheckpointError,
		Checkpoint: &core.CheckpointMetadata{
			ArchivePath:   filepath.Join(os.TempDir(), "fixture", "sessions", "test.hel.zip"),
			Sha256:        strings.Repeat("a", 64),
			CreatedAt:     "2026-08-12T01:00:00Z",
			EventFrontier: 6,
		},
	}
}

// IsBusyError reports whether a failure is PostgreSQL giving up on a lock or
// an ordering that another transaction holds, which a later trigger simply
// retries.
func IsBusyError(err error) bool {
	// lock_not_available, deadlock_detected, serialization_failure.
	return postgresErrorIs(err, "55P03", "40P01", "40001")
}

// databaseMarshalJSON is serde_json::to_vec: core.SerdeJSON, so stored JSON
// also gets serde's nil-collection normalization and minimal string escaping
// (no HTML escapes, no \u2028/\u2029), matching what Rust writes byte for byte.
func databaseMarshalJSON(v any) ([]byte, error) {
	return core.SerdeJSON(v)
}

// databaseCheckFields is the part of serde's derived decoding that
// encoding/json lacks: a missing required member is an error and, with deny
// (serde's deny_unknown_fields), so is a member that is not in known.
func databaseCheckFields(data []byte, deny bool, known, required []string) error {
	members, isObject, err := serdejson.ReadObject(data, func(name string) error {
		if deny && !slices.Contains(known, name) {
			return serdejson.Unknown(name, known)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !isObject {
		_, err := serdejson.Check(data, nil, serdejson.Options{Required: required})
		return err
	}
	return serdejson.CheckMembers(members, nil, serdejson.Options{Required: required})
}
