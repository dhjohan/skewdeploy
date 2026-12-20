package database_test

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/database"
	"github.com/dhjohan/skewdeploy/internal/oci"
)

const (
	testRunID   = "0123456789abcdef"
	testImage   = "docker.io/library/postgres:17"
	testHost    = "172.18.0.2"
	testOSLinux = "linux"
	testArch    = "amd64"
	testTimeout = 90 * time.Second
)

// validBudget is a budget whose formula terms (320 MiB) and PGDATA tmpfs
// (128 MiB) together fit the container limit (512 MiB): Docker counts tmpfs
// pages against the limit, so the fixture must satisfy the summed rule.
func validBudget() database.MemoryBudget {
	return database.MemoryBudget{
		ContainerLimitBytes: 512 << 20,
		ServerOverheadBytes: 128 << 20,
		SharedBuffersBytes:  128 << 20,
		PeakCloneBytes:      0,
		WALSlackBytes:       64 << 20,
		PGDataTmpfsBytes:    128 << 20,
	}
}

func validRequest() database.StartRequest {
	return database.StartRequest{
		RunID:    testRunID,
		Image:    testImage,
		Platform: oci.Platform{OS: testOSLinux, Arch: testArch},
		Timeout:  testTimeout,
		Memory:   validBudget(),
	}
}

func requireKind(t *testing.T, err error, want database.FailureKind) {
	t.Helper()
	var dbErr *database.Error
	if !errors.As(err, &dbErr) {
		t.Fatalf("error %v is not a *database.Error", err)
	}
	if dbErr.Kind != want {
		t.Fatalf("kind = %q, want %q (%v)", dbErr.Kind, want, err)
	}
}

func TestNamesForRunIsDeterministicAndBounded(t *testing.T) {
	t.Parallel()

	first, err := database.NamesForRun(testRunID)
	if err != nil {
		t.Fatalf("NamesForRun(%q) = %v, want nil", testRunID, err)
	}
	second, err := database.NamesForRun(testRunID)
	if err != nil {
		t.Fatalf("NamesForRun(%q) second call = %v, want nil", testRunID, err)
	}
	if first != second {
		t.Fatalf("names are not deterministic: %+v vs %+v", first, second)
	}
	if first.Network != "skewdeploy-db-net-"+testRunID {
		t.Fatalf("network = %q, want the prefixed run id", first.Network)
	}
	if first.Container != "skewdeploy-db-"+testRunID {
		t.Fatalf("container = %q, want the prefixed run id", first.Container)
	}
	if first.NetworkKey != "network:"+first.Network {
		t.Fatalf("network key = %q, want the ledger identity", first.NetworkKey)
	}
	if first.ContainerKey != "container:"+first.Container {
		t.Fatalf("container key = %q, want the ledger identity", first.ContainerKey)
	}

	// The longest legal run id must still fit the ledger key bound.
	longest := strings.Repeat("a", 64)
	names, err := database.NamesForRun(longest)
	if err != nil {
		t.Fatalf("NamesForRun(longest) = %v, want nil", err)
	}
	for _, key := range []string{names.NetworkKey, names.ContainerKey} {
		if len(key) > 128 {
			t.Fatalf("ledger key %q has length %d, want <= 128", key, len(key))
		}
	}
}

func TestNamesForRunRefusesInvalidRunIDs(t *testing.T) {
	t.Parallel()

	for _, runID := range []string{"", "short", "UPPERCASE-ID", "-leading", "trailing-", "with_underscore", strings.Repeat("a", 65)} {
		if _, err := database.NamesForRun(runID); err == nil {
			t.Fatalf("NamesForRun(%q) = nil error, want a classified refusal", runID)
		} else {
			requireKind(t, err, database.FailureKindInvalidRequest)
		}
	}
}

func TestMemoryBudgetFormulaIsExact(t *testing.T) {
	t.Parallel()

	budget := validBudget()
	required, err := budget.RequiredBytes()
	if err != nil {
		t.Fatalf("RequiredBytes() = %v, want nil", err)
	}
	if want := int64(320 << 20); required != want {
		t.Fatalf("RequiredBytes() = %d, want %d", required, want)
	}
	if err := budget.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil", err)
	}
}

func TestMemoryBudgetRefusals(t *testing.T) {
	t.Parallel()

	cases := map[string]func(*database.MemoryBudget){
		"negative overhead":       func(b *database.MemoryBudget) { b.ServerOverheadBytes = -1 },
		"negative shared buffers": func(b *database.MemoryBudget) { b.SharedBuffersBytes = -1 },
		"negative clone memory":   func(b *database.MemoryBudget) { b.PeakCloneBytes = -1 },
		"negative WAL slack":      func(b *database.MemoryBudget) { b.WALSlackBytes = -1 },
		"zero container limit":    func(b *database.MemoryBudget) { b.ContainerLimitBytes = 0 },
		"oversized limit":         func(b *database.MemoryBudget) { b.ContainerLimitBytes = database.MaxMemoryBoundBytes + 1 },
		"sum exceeds limit": func(b *database.MemoryBudget) {
			b.ContainerLimitBytes = 256 << 20
		},
		"zero tmpfs":       func(b *database.MemoryBudget) { b.PGDataTmpfsBytes = 0 },
		"tmpfs over limit": func(b *database.MemoryBudget) { b.PGDataTmpfsBytes = b.ContainerLimitBytes + 1 },
		// Each term fits the limit alone (320 and 128 are both <= 384), but
		// their sum does not: the summed rule must refuse this budget.
		"formula plus tmpfs exceeds limit": func(b *database.MemoryBudget) {
			b.ContainerLimitBytes = 384 << 20
		},
		"overflowing sum":    func(b *database.MemoryBudget) { b.ServerOverheadBytes = math.MaxInt64 },
		"overflowing shared": func(b *database.MemoryBudget) { b.SharedBuffersBytes = math.MaxInt64 },
	}
	for name, mutate := range cases {
		budget := validBudget()
		mutate(&budget)
		if err := budget.Validate(); err == nil {
			t.Fatalf("%s: Validate() = nil, want a classified refusal", name)
		} else {
			requireKind(t, err, database.FailureKindInvalidRequest)
		}
	}
}

// TestMemoryBudgetCountsTmpfsAgainstTheLimit falsifies the corrected
// arithmetic: required <= limit and tmpfs <= limit individually are not
// enough, because Docker counts tmpfs pages against the limit. The fixture
// below satisfies each comparison alone but not their sum, and the old
// independent checks accepted it.
func TestMemoryBudgetCountsTmpfsAgainstTheLimit(t *testing.T) {
	t.Parallel()

	budget := database.MemoryBudget{
		ContainerLimitBytes: 512 << 20,
		ServerOverheadBytes: 128 << 20,
		SharedBuffersBytes:  128 << 20,
		PeakCloneBytes:      0,
		WALSlackBytes:       64 << 20,
		PGDataTmpfsBytes:    256 << 20,
	}
	required, err := budget.RequiredBytes()
	if err != nil {
		t.Fatalf("RequiredBytes() = %v, want nil", err)
	}
	// Preconditions: each term fits the limit alone.
	if required > budget.ContainerLimitBytes {
		t.Fatalf("fixture broken: required %d exceeds limit %d", required, budget.ContainerLimitBytes)
	}
	if budget.PGDataTmpfsBytes > budget.ContainerLimitBytes {
		t.Fatalf("fixture broken: tmpfs %d exceeds limit %d", budget.PGDataTmpfsBytes, budget.ContainerLimitBytes)
	}
	if err := budget.Validate(); err == nil {
		t.Fatal("Validate() = nil, want refusal: required + tmpfs exceeds the limit")
	} else {
		requireKind(t, err, database.FailureKindInvalidRequest)
	}

	// The same budget validates once the tmpfs term is brought inside the
	// remaining headroom; equality with the limit is accepted.
	budget.PGDataTmpfsBytes = budget.ContainerLimitBytes - required
	if err := budget.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil once required + tmpfs fits", err)
	}
}

func TestStartRequestAcceptsAValidRequest(t *testing.T) {
	t.Parallel()

	req := validRequest()
	if err := req.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil", err)
	}
	names, err := req.Names()
	if err != nil {
		t.Fatalf("Names() = %v, want nil", err)
	}
	if names.Container != "skewdeploy-db-"+testRunID {
		t.Fatalf("Names().Container = %q, want the run identity", names.Container)
	}
}

func TestStartRequestRefusals(t *testing.T) {
	t.Parallel()

	cases := map[string]func(*database.StartRequest){
		"empty run id":       func(r *database.StartRequest) { r.RunID = "" },
		"invalid run id":     func(r *database.StartRequest) { r.RunID = "../escape" },
		"empty image":        func(r *database.StartRequest) { r.Image = "" },
		"blank image":        func(r *database.StartRequest) { r.Image = "   " },
		"oversized image":    func(r *database.StartRequest) { r.Image = strings.Repeat("a", database.MaxImageRefLen+1) },
		"image with control": func(r *database.StartRequest) { r.Image = "postgres:17\nlatest" },
		"image with space":   func(r *database.StartRequest) { r.Image = "postgres 17" },
		"empty platform":     func(r *database.StartRequest) { r.Platform = oci.Platform{} },
		"darwin platform":    func(r *database.StartRequest) { r.Platform = oci.Platform{OS: "darwin", Arch: testArch} },
		"windows platform":   func(r *database.StartRequest) { r.Platform = oci.Platform{OS: "windows", Arch: testArch} },
		"missing arch":       func(r *database.StartRequest) { r.Platform = oci.Platform{OS: testOSLinux} },
		"uppercase arch":     func(r *database.StartRequest) { r.Platform = oci.Platform{OS: testOSLinux, Arch: "AMD64"} },
		"oversized variant": func(r *database.StartRequest) {
			r.Platform = oci.Platform{OS: testOSLinux, Arch: "arm64", Variant: strings.Repeat("v", database.MaxPlatformPartLen+1)}
		},
		"zero timeout":         func(r *database.StartRequest) { r.Timeout = 0 },
		"negative timeout":     func(r *database.StartRequest) { r.Timeout = -time.Second },
		"overlong timeout":     func(r *database.StartRequest) { r.Timeout = database.MaxStartupTimeout + time.Second },
		"invalid memory model": func(r *database.StartRequest) { r.Memory.ContainerLimitBytes = 0 },
	}
	for name, mutate := range cases {
		req := validRequest()
		mutate(&req)
		if err := req.Validate(); err == nil {
			t.Fatalf("%s: Validate() = nil, want a classified refusal", name)
		} else {
			requireKind(t, err, database.FailureKindInvalidRequest)
		}
	}
}

func TestFailureKindIsClosed(t *testing.T) {
	t.Parallel()

	cases := map[string]func() error{
		"run id": func() error {
			_, err := database.NamesForRun("")
			return err
		},
		"credential": func() error {
			_, err := database.NewCredentialFrom(nil)
			return err
		},
		"dsn": func() error {
			_, err := database.BuildDSN("", database.Credential{}, "172.18.0.2", database.DatabaseName)
			return err
		},
	}
	for name, call := range cases {
		err := call()
		var dbErr *database.Error
		if !errors.As(err, &dbErr) {
			t.Fatalf("%s: error %v is not a *database.Error", name, err)
		}
		if !dbErr.Kind.IsValid() {
			t.Fatalf("%s: kind %q is not one of the frozen kinds", name, dbErr.Kind)
		}
		if dbErr.Error() == "" {
			t.Fatalf("%s: kind %q renders an empty message", name, dbErr.Kind)
		}
		if database.KindOf(err) != dbErr.Kind {
			t.Fatalf("%s: KindOf(err) = %q, want %q", name, database.KindOf(err), dbErr.Kind)
		}
	}
	if database.KindOf(errors.New("plain")) != "" {
		t.Fatal("KindOf(plain error) must be empty: an unclassified failure is not a database kind")
	}
}
