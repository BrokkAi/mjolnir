// Port of mj-controller/src/controller/resume/mirror_canonical.rs.

// Construct a restore seed from the durable projection and a mirror cut.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type MirrorCanonical struct {
	Canonical              core.CanonicalSessionSnapshot
	SettledInterruptedTurn bool
	EvidenceDowngraded     bool
	SeedMailbox            core.CanonicalMailbox
	DroppedMailboxKeys     []string
}

func restoreQueue(queuedPrompts *[]core.CanonicalQueuedPrompt, wakePrompts map[string][]any) map[string]struct{} {
	panic("unported: mj-controller/src/controller/resume/mirror_canonical.rs restore_queue")
}

func readMirrorWorkerFields(sessionDir string, manifest *checkpoint.Manifest) (core.SyncWorkerFields, error) {
	panic("unported: mj-controller/src/controller/resume/mirror_canonical.rs read_mirror_worker_fields")
}

func prepareMirrorCanonicalWithFields(sessionID string, fields core.SyncWorkerFields) (MirrorCanonical, error) {
	panic("unported: mj-controller/src/controller/resume/mirror_canonical.rs prepare_mirror_canonical_with_fields")
}
