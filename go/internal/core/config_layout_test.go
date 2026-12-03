// Port of the tests in mj-core/src/config/layout.rs.

package core

import "testing"

func TestAttachmentAndLegacyEntriesKeepTheirMigrationSemantics(t *testing.T) {
	for _, entry := range []struct {
		path     string
		expected Classification
	}{
		{"sessions/id/attachments.lock", knownClassification(MigrateActionSkip)},
		{"sessions/id/attachments.deleted", knownClassification(MigrateActionCopy)},
		{"backups/old", knownClassification(MigrateActionCopyOptional)},
		{"moves/old", knownClassification(MigrateActionCopyOptional)},
		{"git-brokers/x", knownClassification(MigrateActionSkip)},
		{"git-seeds/x", knownClassification(MigrateActionSkip)},
		{"update-check.json", knownClassification(MigrateActionSkip)},
		{"node.log", knownClassification(MigrateActionSkip)},
		{".mj-migrate-stage/raw/data/mj.sqlite3", knownClassification(MigrateActionSkip)},
		{"sessions/id/user-file", Classification{Kind: ClassificationUnknown}},
		{"user-file", Classification{Kind: ClassificationUnknown}},
	} {
		if got := ClassifyDataEntry(entry.path); got != entry.expected {
			t.Fatalf("%s: %+v, want %+v", entry.path, got, entry.expected)
		}
	}
}
