package database

import (
	"strings"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/oci"
)

// ServiceSchemaVersion is the frozen public schema for the non-secret service
// information returned by Start. It is versioned independently of the run
// record and the execution evidence so a later tier can evolve one without
// migrating the others.
const ServiceSchemaVersion = "skewdeploy.database-service.v1"

// Fixed identities and names (ADR 0013). These are constants, not caller
// input: the identity model is part of the contract, and a caller-chosen role
// name would silently change what the privilege verification proves.
const (
	// RoleMigrator owns DDL in the run database.
	RoleMigrator = "db_migrator"
	// RoleAppRuntime is the DML-only identity later tiers hand to an
	// application workload.
	RoleAppRuntime = "app_runtime"
	// DatabaseName is the initial database, owned by RoleMigrator.
	DatabaseName = "db_seed_stage"
	// PostgresPort is the fixed server port inside the per-run network.
	PostgresPort = 5432
)

// Bounds on caller input and generated names. Every bound is fixed: there is
// no demonstrated caller need for a knob, and an unbounded value would reach
// the daemon or a ledger key.
const (
	// MaxImageRefLen bounds one image reference string.
	MaxImageRefLen = 512
	// MaxPlatformPartLen bounds an OS, architecture, or variant token.
	MaxPlatformPartLen = 32
	// MaxStartupTimeout bounds Start's deadline for the whole startup.
	MaxStartupTimeout = 5 * time.Minute
	// MaxMemoryBoundBytes bounds any single memory or storage term.
	MaxMemoryBoundBytes = 1 << 40 // 1 TiB
	// namePrefixNetwork and namePrefixContainer make every runtime identity
	// recognisably owned by this service.
	namePrefixNetwork   = "skewdeploy-db-net-"
	namePrefixContainer = "skewdeploy-db-"
	// ledgerKindNetwork and ledgerKindContainer are the ledger kinds the
	// run close verifier owns (ADR 0005, ADR 0010).
	ledgerKindNetwork   = "network"
	ledgerKindContainer = "container"
)

// MemoryBudget is the explicit storage and memory model of one service. Docker
// counts tmpfs pages against the container's memory limit, so the budget is a
// formula rather than a guess (ADR 0013):
//
//	server overhead + shared buffers + peak clone memory + WAL slack
//	    + PGDATA tmpfs
//	    <= container limit
//
// For M5 PeakCloneBytes is zero; M6b supplies measured clone sizes and
// ADR 0015 records the final numbers. Every term is explicit — no field has a
// hidden default — and the PGDATA tmpfs term shares the formula's budget:
// required plus tmpfs must fit the container limit, not each term alone.
type MemoryBudget struct {
	// ContainerLimitBytes is the container's memory limit.
	ContainerLimitBytes int64
	// ServerOverheadBytes is PostgreSQL's non-shared-buffer footprint.
	ServerOverheadBytes int64
	// SharedBuffersBytes is the configured shared_buffers size.
	SharedBuffersBytes int64
	// PeakCloneBytes is the memory of live template clones. Zero in M5.
	PeakCloneBytes int64
	// WALSlackBytes is headroom for WAL and checkpoint spikes.
	WALSlackBytes int64
	// PGDataTmpfsBytes is the bounded tmpfs size for PGDATA.
	PGDataTmpfsBytes int64
}

// RequiredBytes returns the memory the formula must fit inside the container
// limit. It fails closed on a negative term or an overflowing sum, so a
// malformed budget can never be compared as a smaller number.
func (m MemoryBudget) RequiredBytes() (int64, error) {
	terms := []int64{
		m.ServerOverheadBytes,
		m.SharedBuffersBytes,
		m.PeakCloneBytes,
		m.WALSlackBytes,
	}
	var sum int64
	for _, term := range terms {
		if term < 0 {
			return 0, newError(FailureKindInvalidRequest, opValidate, "memory budget has a negative term", nil)
		}
		if term > MaxMemoryBoundBytes-sum {
			return 0, newError(FailureKindInvalidRequest, opValidate, "memory budget overflows its bound", nil)
		}
		sum += term
	}
	return sum, nil
}

// Validate classifies a malformed or under-provisioned budget. A budget that
// fails here is refused before any daemon contact. The formula terms and the
// PGDATA tmpfs must together fit the container limit, because Docker counts
// tmpfs pages against it: required + tmpfs <= limit, not each term alone.
func (m MemoryBudget) Validate() error {
	if m.ContainerLimitBytes <= 0 || m.ContainerLimitBytes > MaxMemoryBoundBytes {
		return newError(FailureKindInvalidRequest, opValidate, "container memory limit is out of bounds", nil)
	}
	required, err := m.RequiredBytes()
	if err != nil {
		return err
	}
	if m.PGDataTmpfsBytes <= 0 || m.PGDataTmpfsBytes > MaxMemoryBoundBytes {
		return newError(FailureKindInvalidRequest, opValidate, "PGDATA tmpfs bound is out of bounds", nil)
	}
	// tmpfs pages count against the container limit, so the formula and the
	// tmpfs share one budget. Both terms are already bounded by
	// MaxMemoryBoundBytes, so the subtraction below cannot overflow, and the
	// comparison fails closed: a budget whose terms each fit the limit alone
	// but not together is a configuration defect and is refused.
	if required > m.ContainerLimitBytes-m.PGDataTmpfsBytes {
		return newError(FailureKindInvalidRequest, opValidate, "memory budget exceeds the container limit", nil)
	}
	return nil
}

// ResourceNames are the deterministic runtime and ledger identities of one
// run's database service. Both names derive from a validated run id, so a
// process that only knows the run id can re-inspect them after a crash.
type ResourceNames struct {
	Network      string
	Container    string
	NetworkKey   string
	ContainerKey string
}

// NamesForRun derives the runtime and ledger identities for one run id.
func NamesForRun(runID string) (ResourceNames, error) {
	normalized, err := domain.NormalizeRunID(runID)
	if err != nil {
		return ResourceNames{}, newError(FailureKindInvalidRequest, opValidate, "run id is invalid", err)
	}
	network := namePrefixNetwork + normalized
	container := namePrefixContainer + normalized
	return ResourceNames{
		Network:      network,
		Container:    container,
		NetworkKey:   ledgerKindNetwork + ":" + network,
		ContainerKey: ledgerKindContainer + ":" + container,
	}, nil
}

// StartRequest is the complete input to Start. Every field is required: the
// service has no hidden image, platform, deadline, or memory default, because
// each of them changes what the gate proves.
type StartRequest struct {
	// RunID is the server-generated run identifier the service belongs to.
	RunID string
	// Image is the caller's tag reference, resolved by the runtime.
	Image string
	// Platform is the explicit target platform. It must be Linux: the
	// direct host-to-container transport is a Linux-host property.
	Platform oci.Platform
	// Timeout bounds the whole startup, from image pull to readiness.
	Timeout time.Duration
	// Memory is the explicit storage and memory model.
	Memory MemoryBudget
}

// Validate classifies a request that cannot be started safely. The whole
// request is checked before any daemon contact.
func (r StartRequest) Validate() error {
	if _, err := NamesForRun(r.RunID); err != nil {
		return err
	}
	if err := validateImageRef(r.Image); err != nil {
		return err
	}
	if err := validatePlatform(r.Platform); err != nil {
		return err
	}
	if r.Timeout <= 0 || r.Timeout > MaxStartupTimeout {
		return newError(FailureKindInvalidRequest, opValidate, "startup timeout is out of bounds", nil)
	}
	return r.Memory.Validate()
}

// Names returns the request's runtime identities.
func (r StartRequest) Names() (ResourceNames, error) {
	return NamesForRun(r.RunID)
}

// validateImageRef bounds one image reference before the runtime sees it. The
// full reference grammar is the runtime's job; this only refuses text that is
// obviously not a reference (empty, oversized, whitespace, or a control
// character) so a caller bug is classified here instead of at the daemon.
func validateImageRef(ref string) error {
	if strings.TrimSpace(ref) == "" || len(ref) > MaxImageRefLen {
		return newError(FailureKindInvalidRequest, opValidate, "image reference is missing or out of bounds", nil)
	}
	for _, ch := range ref {
		switch {
		case ch >= 'a' && ch <= 'z',
			ch >= 'A' && ch <= 'Z',
			ch >= '0' && ch <= '9',
			ch == '.', ch == '_', ch == '-', ch == '/', ch == ':', ch == '@':
		default:
			return newError(FailureKindInvalidRequest, opValidate, "image reference contains an unsupported character", nil)
		}
	}
	return nil
}

// validatePlatform requires an explicit Linux target. The container address is
// dialled directly from a Linux host, so any other OS would be a transport the
// service does not implement.
func validatePlatform(p oci.Platform) error {
	if p.OS != "linux" {
		return newError(FailureKindInvalidRequest, opValidate, "target platform must be linux", nil)
	}
	if !isPlatformToken(p.Arch) || (p.Variant != "" && !isPlatformToken(p.Variant)) {
		return newError(FailureKindInvalidRequest, opValidate, "target platform identity is malformed", nil)
	}
	return nil
}

func isPlatformToken(s string) bool {
	if s == "" || len(s) > MaxPlatformPartLen {
		return false
	}
	for _, ch := range s {
		switch {
		case ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9':
		default:
			return false
		}
	}
	return true
}
