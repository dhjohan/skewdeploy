package snapshot

// Stable operation names keep rendered errors and lint output consistent.
const (
	opSnapshot            = "snapshot"
	opSnapshotRead        = "snapshot read"
	opSnapshotWrite       = "snapshot write"
	opSnapshotMaterialize = "snapshot materialize"
	opSnapshotCapture     = "snapshot capture"
	opGitLsTree           = "git ls-tree"
	opGitLsFiles          = "git ls-files"
	opGitRevParse         = "git rev-parse"
	opGitHashObject       = "git hash-object"
	opGitCountObjects     = "git count-objects"
	opGitMergeBase        = "git merge-base"
	opGitUpdateIndex      = "git update-index"
	opGitWriteTree        = "git write-tree"
	opGitCatFile          = "git cat-file"
)
