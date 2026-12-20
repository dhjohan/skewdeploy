package database

import (
	"time"

	"github.com/dhjohan/skewdeploy/internal/oci"
)

// ServiceInfo is the non-secret public record of one started database service.
// It carries identities, the resolved image, the database name, the readiness
// instant, and the applied bounds — never a credential, a DSN, or a
// compatibility verdict.
//
// The frozen v1 JSON mixes camelCase field names with the PascalCase keys of
// the embedded oci.ResolvedImage / oci.Platform, which carry no JSON tags. That
// casing is part of the frozen skewdeploy.database-service.v1 schema: changing
// it requires a schema bump, so the nested image keys stay PascalCase even
// though their camelCase siblings do not.
type ServiceInfo struct {
	SchemaVersion    string            `json:"schemaVersion"`
	RunID            string            `json:"runId"`
	ContainerName    string            `json:"containerName"`
	NetworkName      string            `json:"networkName"`
	Image            oci.ResolvedImage `json:"image"`
	Database         string            `json:"database"`
	ReadyAt          time.Time         `json:"readyAt"`
	MemoryLimitBytes int64             `json:"memoryLimitBytes"`
	PGDataTmpfsBytes int64             `json:"pgDataTmpfsBytes"`
}

// Validate classifies a service record read back from memory or reconstructed
// by a caller. A record that fails validation is not a usable service.
func (s ServiceInfo) Validate() error {
	if s.SchemaVersion != ServiceSchemaVersion {
		return newError(FailureKindInvalidRequest, opValidate, "unexpected service schema version", nil)
	}
	names, err := NamesForRun(s.RunID)
	if err != nil {
		return err
	}
	if s.ContainerName != names.Container || s.NetworkName != names.Network {
		return newError(FailureKindInvalidRequest, opValidate, "service identities do not match the run", nil)
	}
	if err := s.Image.Validate(); err != nil {
		return newError(FailureKindInvalidRequest, opValidate, "service image identity is malformed", err)
	}
	if s.Image.Platform.OS != "linux" {
		return newError(FailureKindInvalidRequest, opValidate, "service image platform is not linux", nil)
	}
	if s.Database != DatabaseName {
		return newError(FailureKindInvalidRequest, opValidate, "service database name is not the contract name", nil)
	}
	if s.ReadyAt.IsZero() {
		return newError(FailureKindInvalidRequest, opValidate, "service readiness time is required", nil)
	}
	if s.MemoryLimitBytes <= 0 || s.MemoryLimitBytes > MaxMemoryBoundBytes {
		return newError(FailureKindInvalidRequest, opValidate, "service memory limit is out of bounds", nil)
	}
	if s.PGDataTmpfsBytes <= 0 || s.PGDataTmpfsBytes > s.MemoryLimitBytes {
		return newError(FailureKindInvalidRequest, opValidate, "service PGDATA tmpfs bound is out of bounds", nil)
	}
	return nil
}
