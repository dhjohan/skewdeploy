package domain

// SnapshotSchemaVersion is the frozen report schema for M0B snapshots.
const SnapshotSchemaVersion = "skewdeploy.snapshot.v1"

// Additional stable infrastructure error kinds for snapshot capture.
const (
	ErrorKindInvalidBase                ErrorKind = "INVALID_BASE"
	ErrorKindBaseNotFound               ErrorKind = "BASE_NOT_FOUND"
	ErrorKindEmptyRepository            ErrorKind = "EMPTY_REPOSITORY"
	ErrorKindUnsupportedFileType        ErrorKind = "UNSUPPORTED_FILE_TYPE"
	ErrorKindPathEscape                 ErrorKind = "PATH_ESCAPE"
	ErrorKindCaptureLimit               ErrorKind = "CAPTURE_LIMIT"
	ErrorKindSourceChangedDuringCapture ErrorKind = "SOURCE_CHANGED_DURING_CAPTURE"
	ErrorKindObjectCaptureFailed        ErrorKind = "OBJECT_CAPTURE_FAILED"
	ErrorKindManifestWriteFailed        ErrorKind = "MANIFEST_WRITE_FAILED"
	ErrorKindCleanupFailed              ErrorKind = "CLEANUP_FAILED"
)

// SnapshotReport is the public M0B capture metadata. It contains no host
// paths, secrets, absolute temporary directories, or compatibility verdict.
type SnapshotReport struct {
	SchemaVersion   string       `json:"schemaVersion"`
	SnapshotID      string       `json:"snapshotId"`
	BaseRef         string       `json:"baseRef"`
	BaseCommit      string       `json:"baseCommit"`
	HeadCommit      string       `json:"headCommit"`
	MergeBaseCommit string       `json:"mergeBaseCommit"`
	HeadTree        string       `json:"headTree"`
	BaseFiles       int          `json:"baseFiles"`
	HeadFiles       int          `json:"headFiles"`
	ExcludedFiles   int          `json:"excludedFiles"`
	Error           *ReportError `json:"error,omitempty"`
}
