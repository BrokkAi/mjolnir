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
		{"staging/123", knownClassification(MigrateActionSkip)},
		{"private-staging/p123-456-789", knownClassification(MigrateActionSkip)},
		{"node.log", knownClassification(MigrateActionSkip)},
		{".mj-migrate-stage/raw/data/mj.sqlite3", knownClassification(MigrateActionSkip)},
		{"sessions/id/user-file", Classification{Kind: ClassificationUnknown}},
		{"user-file", Classification{Kind: ClassificationUnknown}},
	} {
		if got := ClassifyDataEntry(entry.path); got != entry.expected {
			t.Fatalf("%s: %+v, want %+v", entry.path, got, entry.expected)
		}
	}
	// Not in the Rust test: classify_config_entry reads the first two names
	// through leading_names, so a second component that is not a normal
	// UTF-8 name makes a known entry Unknown (review of batch 34).
	for _, entry := range []struct {
		path     string
		expected Classification
	}{
		{"config.toml", knownClassification(MigrateActionCopy)},
		{"config.toml/..", Classification{Kind: ClassificationUnknown}},
		{"config.toml/\xff", Classification{Kind: ClassificationUnknown}},
		{"ec2", knownClassification(MigrateActionCopy)},
		{"ec2/x/key", knownClassification(MigrateActionCopy)},
		{"ec2/" + Ec2OwnerFile, knownClassification(MigrateActionSkip)},
		{"ec2/" + Ec2OwnerLockFile, knownClassification(MigrateActionSkip)},
	} {
		if got := ClassifyConfigEntry(entry.path); got != entry.expected {
			t.Fatalf("%q: %+v, want %+v", entry.path, got, entry.expected)
		}
	}
}
