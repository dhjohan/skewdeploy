// Package domain contains the pure compatibility contracts shared by every
// skewdeploy execution layer.
//
// Domain types must not import Git, Docker, database, CLI, or I/O packages.
// Evidence and verdicts are separate concepts: a gate report never carries a
// compatibility verdict.
package domain

import (
	"errors"
	"fmt"
	"path"
	"strings"
)

// GateSchemaVersion is the frozen report schema for the Tier 0 diff gate.
const GateSchemaVersion = "skewdeploy.diff-gate.v1"

// MaxRepoPathLen bounds a single repository-relative path in public reports.
const MaxRepoPathLen = 4096

// GateStatus is the stable Tier 0 evaluation status.
type GateStatus string

const (
	// GateStatusRunRequired means a schema-touching path changed and a later
	// pipeline tier is required. It is not a compatibility verdict.
	GateStatusRunRequired GateStatus = "RUN_REQUIRED"
	// GateStatusSkippedNoSchemaTouch means the evaluation completed and no
	// configured schema path changed. It is not a compatibility verdict.
	GateStatusSkippedNoSchemaTouch GateStatus = "SKIPPED_NO_SCHEMA_TOUCH"
	// GateStatusError means evaluation could not be completed safely.
	GateStatusError GateStatus = "ERROR"
	// GateStatusCancelled means evaluation was interrupted.
	GateStatusCancelled GateStatus = "CANCELLED"
)

// ErrorKind is the stable infrastructure classification for evaluation
// failures. It is deliberately separate from any future skew verdict enum.
type ErrorKind string

const (
	ErrorKindNotRepository         ErrorKind = "NOT_GIT_REPOSITORY"
	ErrorKindUnsupportedRepository ErrorKind = "UNSUPPORTED_REPOSITORY"
	ErrorKindUnresolvedConflict    ErrorKind = "UNRESOLVED_CONFLICT"
	ErrorKindGitUnavailable        ErrorKind = "GIT_UNAVAILABLE"
	ErrorKindTimeout               ErrorKind = "TIMEOUT"
	ErrorKindCancelled             ErrorKind = "CANCELLED"
	ErrorKindOutputLimit           ErrorKind = "OUTPUT_LIMIT"
	ErrorKindMalformedOutput       ErrorKind = "MALFORMED_OUTPUT"
	ErrorKindCommandFailed         ErrorKind = "COMMAND_FAILED"
)

// ReportError is the bounded, render-safe error payload in a gate report.
type ReportError struct {
	Kind    ErrorKind `json:"kind"`
	Message string    `json:"message"`
}

// GateReport is the versioned Tier 0 report. It never contains PASS or a skew
// verdict field.
type GateReport struct {
	SchemaVersion      string       `json:"schemaVersion"`
	Status             GateStatus   `json:"status"`
	ChangedSchemaPaths []string     `json:"changedSchemaPaths"`
	Truncated          bool         `json:"truncated"`
	Error              *ReportError `json:"error,omitempty"`
}

// NewRunRequiredReport returns a report for a completed evaluation that found
// at least one schema-touching path.
func NewRunRequiredReport(paths []string, truncated bool) GateReport {
	return GateReport{
		SchemaVersion:      GateSchemaVersion,
		Status:             GateStatusRunRequired,
		ChangedSchemaPaths: paths,
		Truncated:          truncated,
	}
}

// NewSkippedReport returns a completed evaluation with no schema paths.
func NewSkippedReport() GateReport {
	return GateReport{
		SchemaVersion:      GateSchemaVersion,
		Status:             GateStatusSkippedNoSchemaTouch,
		ChangedSchemaPaths: []string{},
		Truncated:          false,
	}
}

// NewErrorReport returns a non-evaluated infrastructure failure. A report in
// ERROR status must never be interpreted as compatibility success.
func NewErrorReport(kind ErrorKind, message string) GateReport {
	return GateReport{
		SchemaVersion:      GateSchemaVersion,
		Status:             GateStatusError,
		ChangedSchemaPaths: []string{},
		Truncated:          false,
		Error:              &ReportError{Kind: kind, Message: message},
	}
}

// NewCancelledReport returns a cancelled evaluation report.
func NewCancelledReport() GateReport {
	return GateReport{
		SchemaVersion:      GateSchemaVersion,
		Status:             GateStatusCancelled,
		ChangedSchemaPaths: []string{},
		Truncated:          false,
		Error:              &ReportError{Kind: ErrorKindCancelled, Message: "evaluation cancelled"},
	}
}

// NormalizeRepoPath validates and canonicalizes a Git repository-relative
// path. Git paths use forward slashes and cannot be absolute or contain `..`.
func NormalizeRepoPath(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("empty repository path")
	}
	if len(raw) > MaxRepoPathLen {
		return "", fmt.Errorf("repository path exceeds %d bytes", MaxRepoPathLen)
	}
	if path.IsAbs(raw) || strings.HasPrefix(raw, `\`) {
		return "", errors.New("repository path must be relative")
	}
	if len(raw) >= 2 && raw[1] == ':' && (raw[0] >= 'A' && raw[0] <= 'Z' || raw[0] >= 'a' && raw[0] <= 'z') {
		return "", errors.New("repository path must be relative")
	}
	if strings.ContainsRune(raw, '\\') {
		return "", errors.New("repository path must use forward slashes")
	}
	if strings.ContainsRune(raw, 0) {
		return "", errors.New("repository path contains NUL")
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("repository path contains control characters")
		}
	}
	if path.Clean(raw) != raw {
		return "", errors.New("repository path is not canonical")
	}
	for _, part := range strings.Split(raw, "/") {
		if part == "" || part == "." || part == ".." {
			return "", errors.New("repository path contains an invalid segment")
		}
	}
	return raw, nil
}
