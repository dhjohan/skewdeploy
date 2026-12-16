package database_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/database"
	"github.com/dhjohan/skewdeploy/internal/oci"
)

func validInfo() database.ServiceInfo {
	return database.ServiceInfo{
		SchemaVersion: database.ServiceSchemaVersion,
		RunID:         testRunID,
		ContainerName: "skewdeploy-db-" + testRunID,
		NetworkName:   "skewdeploy-db-net-" + testRunID,
		Image: oci.ResolvedImage{
			Reference: "docker.io/library/postgres@sha256:" + strings.Repeat("a", 64),
			Digest:    "sha256:" + strings.Repeat("a", 64),
			Platform:  oci.Platform{OS: testOSLinux, Arch: testArch},
		},
		Database:         database.DatabaseName,
		ReadyAt:          time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC),
		MemoryLimitBytes: 512 << 20,
		PGDataTmpfsBytes: 256 << 20,
	}
}

func TestServiceInfoAcceptsAValidRecord(t *testing.T) {
	t.Parallel()

	if err := validInfo().Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil", err)
	}
}

func TestServiceInfoRefusals(t *testing.T) {
	t.Parallel()

	cases := map[string]func(*database.ServiceInfo){
		"wrong schema version": func(s *database.ServiceInfo) { s.SchemaVersion = "skewdeploy.database-service.v2" },
		"invalid run id":       func(s *database.ServiceInfo) { s.RunID = "SHORT" },
		"foreign container":    func(s *database.ServiceInfo) { s.ContainerName = "some-other-container" },
		"foreign network":      func(s *database.ServiceInfo) { s.NetworkName = "some-other-network" },
		"missing image digest": func(s *database.ServiceInfo) { s.Image.Digest = "" },
		"missing image platform": func(s *database.ServiceInfo) {
			s.Image.Platform = oci.Platform{}
		},
		"non-linux image":   func(s *database.ServiceInfo) { s.Image.Platform.OS = "windows" },
		"wrong database":    func(s *database.ServiceInfo) { s.Database = testSuperuserRole },
		"missing readyAt":   func(s *database.ServiceInfo) { s.ReadyAt = time.Time{} },
		"zero memory limit": func(s *database.ServiceInfo) { s.MemoryLimitBytes = 0 },
		"tmpfs over limit":  func(s *database.ServiceInfo) { s.PGDataTmpfsBytes = s.MemoryLimitBytes + 1 },
		"zero tmpfs":        func(s *database.ServiceInfo) { s.PGDataTmpfsBytes = 0 },
	}
	for name, mutate := range cases {
		info := validInfo()
		mutate(&info)
		if err := info.Validate(); err == nil {
			t.Fatalf("%s: Validate() = nil, want a classified refusal", name)
		} else {
			requireKind(t, err, database.FailureKindInvalidRequest)
		}
	}
}

// TestPublicContractsCarryNoVerdictOrSecretFields is the structural
// falsification for ADR-6 and ADR-0013: no field of any public contract names a
// compatibility verdict, a secret, or a credential, so a future addition that
// introduces one fails here before it can be serialized.
func TestPublicContractsCarryNoVerdictOrSecretFields(t *testing.T) {
	t.Parallel()

	samples := []any{
		database.ServiceInfo{},
		database.StartRequest{},
		database.MemoryBudget{},
		database.ResourceNames{},
	}
	forbidden := []string{
		"verdict", "pass", "skew", "compatible",
		"password", "credential", "dsn", "secret", "token",
	}
	for _, sample := range samples {
		rt := reflect.TypeOf(sample)
		for i := 0; i < rt.NumField(); i++ {
			field := strings.ToLower(rt.Field(i).Name)
			for _, bad := range forbidden {
				if strings.Contains(field, bad) {
					t.Fatalf("%s.%s names a verdict or secret concept", rt.Name(), rt.Field(i).Name)
				}
			}
		}
	}
}
