// Port of mj-controller/src/migrate/mod.rs.

// Controller host migration support.

package controller

import (
	"errors"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sqlitedb"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Capture legacy identities from the final fenced source snapshot.
func CaptureFencedPinnedMemoryKeys(sourceDbPath string, expectedFence *store.StoreFenceRecord, config *core.Config) (map[string]string, error) {
	connection, err := sqlitedb.OpenReadOnly(sourceDbPath)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(sqlitedb.TransactionDeferred)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	fence, err := store.ReadStoreFence(tx)
	if err != nil {
		return nil, err
	}
	if fence == nil {
		return nil, errors.New("source store is not fenced")
	}
	if !fence.MatchesSnapshot(expectedFence) {
		return nil, errors.New("source store fence does not match migration source")
	}
	root, ok := core.HostPathParent(sourceDbPath)
	if !ok {
		return nil, errors.New("source database has no parent directory")
	}
	state, err := store.LoadStateWith(tx, core.DataLayoutAt(root).SessionsDir())
	if err != nil {
		return nil, err
	}
	keys := map[string]string{}
	for session := range state.Sessions.Values() {
		if session.Project != nil {
			continue
		}
		owner := state.ProjectIdentitySession(session)
		pinned, err := store.ReadPinnedMemoryKeyWith(tx, session.ID)
		if err != nil {
			return nil, err
		}
		if pinned == nil && owner.ID != session.ID {
			if pinned, err = store.ReadPinnedMemoryKeyWith(tx, owner.ID); err != nil {
				return nil, err
			}
		}
		if pinned != nil {
			keys[session.ID] = *pinned
			continue
		}
		checkout := owner.RecordCheckout()
		var bundle *core.ProjectBundle
		_, hasProjectDirectory := checkout.ProjectDirectory()
		if !hasProjectDirectory {
			bundle = owner.ProjectBundle(config)
		}
		_, managed := checkout.Effective().(core.CheckoutManagedWorktree)
		hasWorktree := managed || owner.ManagedWorktree != nil
		if !hasWorktree && bundle == nil && !hasProjectDirectory {
			continue
		}
		identity, err := core.ProjectMemoryIdentityForLegacySession(session, checkout, bundle, owner.ManagedWorktree)
		if err != nil {
			return nil, err
		}
		key, err := core.ProjectMemoryIdentityKey(identity)
		if err != nil {
			return nil, err
		}
		keys[session.ID] = key
	}
	return keys, nil
}
