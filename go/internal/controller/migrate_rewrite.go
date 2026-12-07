// Port of mj-controller/src/migrate/rewrite.rs.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Replace a session's shared Codex login with a private copy after cutover.
func DetachCodexAuthSymlink(workerRoot string) (bool, error) {
	panic("unported: mj-controller/src/migrate/rewrite.rs detach_codex_auth_symlink")
}

// Inputs captured on the source before its staged configuration is edited.
//
// Rust derives: Debug, Clone, Serialize, Deserialize
type StagedConfigRewriteSpec struct {
	OldConfigRoot   string             `json:"old_config_root"`
	NewConfigRoot   string             `json:"new_config_root"`
	OldHome         string             `json:"old_home"`
	NewHome         string             `json:"new_home"`
	SourceMachineID core.MachineID     `json:"source_machine_id"`
	SourceSSH       core.SshConnection `json:"source_ssh"`
	// Every old template ID and local kind recorded by the store inventory.
	HistoricalLocalTemplates map[string]map[string]struct{} `json:"historical_local_templates"`
}

// Add a machine for the source and equivalent SSH templates while keeping
// this host's local templates available for new sessions.
func RewriteStagedConfigAndFiles(sourceConfigPath string, outputConfigPath string, spec *StagedConfigRewriteSpec) (store.SourceTemplateMap, error) {
	panic("unported: mj-controller/src/migrate/rewrite.rs rewrite_staged_config_and_files")
}

// Nested in `rewrite_staged_config_and_files` in Rust.
func rewriteStagedConfigAndFilesKindAndSuffix(target core.TargetTemplate) (string, string, bool) {
	panic("unported: mj-controller/src/migrate/rewrite.rs rewrite_staged_config_and_files::kind_and_suffix")
}

// Nested in `rewrite_staged_config_and_files` in Rust.
func rewriteStagedConfigAndFilesSSHTemplate(target core.TargetTemplate, ssh *core.SshConnection) core.TargetTemplate {
	panic("unported: mj-controller/src/migrate/rewrite.rs rewrite_staged_config_and_files::ssh_template")
}
