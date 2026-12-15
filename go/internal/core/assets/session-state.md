## Keeping your work across suspend and move

When this session is suspended or moved, Mjolnir keeps only its Git state:
branches, tags, stashes, commits, staged and unstaged changes to tracked
files, and linked worktrees inside the checkout. Untracked files are lost
unless you `git add` them first. Git-ignored files are never kept.

Live checkpoints mirror Git state to the daemon, but exclude `$MJ_KEEP_DIR`
(`.mj/keep/<session-id>/`). Put scratch, evidence and receipts there; Move
transfers it, while Suspend discards it with consent. On EC2 Spot and opted-in
EC2 targets it also syncs to S3 and restores on Resume after host loss. Never
put build outputs or other rebuildable files there.
