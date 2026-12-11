package worker

import "github.com/BrokkAi/mjolnir/go/internal/checkpoint"

// cleanupGit records whether the Git probe itself failed, independently of
// path decoding or filesystem removal errors returned by the checkpoint code.
type cleanupGit struct{ failed bool }

func (g *cleanupGit) Run(repository string, command *checkpoint.GitCommand) (checkpoint.GitOutput, error) {
	output, err := (checkpoint.SystemGit{}).Run(repository, command)
	g.failed = err != nil || output.Status != 0
	return output, err
}

// RemoveRawLaunchRecord removes one attached checkout's launch baseline.
// Like the POSIX cleanup, a failed Git probe (including a missing checkout or
// a non-repository) is a no-op; removal and path-decoding errors are reported.
func RemoveRawLaunchRecord(checkout, sessionID string) error {
	git := &cleanupGit{}
	err := checkpoint.RemoveLaunchRecord(git, checkout, sessionID)
	if git.failed {
		return nil
	}
	return err
}
