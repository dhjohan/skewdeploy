package database_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/database"
	"github.com/dhjohan/skewdeploy/internal/oci"
)

// TestContainerSpecShape pins the exact trusted-service spec: pinned image,
// the three env entries (bootstrap password visible to the test only), two
// tmpfs mounts, labels, the internal bridge, and the sandbox posture
// deliberately not weakened â€” plus no binds and no ports anywhere.
func TestContainerSpecShape(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	svc, err := h.starter.Start(h.background(), validRequest())
	if err != nil {
		t.Fatalf("Start = %v, want nil; chain: %s", err, errChain(err))
	}
	_ = svc

	spec, ok := h.rt.CreatedSpec("skewdeploy-db-" + testRunID)
	if !ok {
		t.Fatalf("CreatedSpec = false, want the created database container; calls: %v", h.rt.Calls)
	}
	resolved := h.rt.Resolved
	if spec.Image != resolved.Reference {
		t.Fatalf("spec image = %q, want the digest-pinned reference %q", spec.Image, resolved.Reference)
	}
	if spec.Image == testImage {
		t.Fatal("spec image is the mutable tag, want the pinned reference")
	}

	wantEnvNames := []string{"POSTGRES_USER", "POSTGRES_PASSWORD", "PGDATA"}
	if len(spec.Env) != len(wantEnvNames) {
		t.Fatalf("env = %v, want exactly %v", spec.Env, wantEnvNames)
	}
	for i, want := range wantEnvNames {
		name, value, _ := strings.Cut(spec.Env[i], "=")
		if name != want {
			t.Fatalf("env[%d] name = %q, want %q", i, name, want)
		}
		if i == 1 && (len(value) != database.CredentialLength || value == "") {
			t.Fatalf("env password value has length %d, want %d characters", len(value), database.CredentialLength)
		}
	}
	if _, v, _ := strings.Cut(spec.Env[0], "="); v != testSuperuserRole {
		t.Fatalf("POSTGRES_USER = %q, want postgres", v)
	}
	if _, v, _ := strings.Cut(spec.Env[2], "="); v != "/var/lib/postgresql/data" {
		t.Fatalf("PGDATA = %q, want /var/lib/postgresql/data", v)
	}

	if len(spec.Tmpfs) != 2 {
		t.Fatalf("tmpfs mounts = %d, want PGDATA and the socket directory", len(spec.Tmpfs))
	}
	pgdata, socket := spec.Tmpfs[0], spec.Tmpfs[1]
	if pgdata.Path != "/var/lib/postgresql/data" || pgdata.SizeBytes != validBudget().PGDataTmpfsBytes || pgdata.Mode != "0700" {
		t.Fatalf("PGDATA tmpfs = %+v, want the request bound at 0700", pgdata)
	}
	if socket.Path != "/var/run/postgresql" || socket.SizeBytes <= 0 || socket.Mode != "0770" {
		t.Fatalf("socket tmpfs = %+v, want a bounded 0770 mount", socket)
	}
	for _, m := range spec.Tmpfs {
		if m.UID != 0 || m.GID != 0 {
			t.Fatalf("tmpfs %s owner = %d:%d, want root-owned (the entrypoint chowns)", m.Path, m.UID, m.GID)
		}
	}

	if spec.MemoryLimitBytes != validBudget().ContainerLimitBytes {
		t.Fatalf("memory limit = %d, want the request budget %d", spec.MemoryLimitBytes, validBudget().ContainerLimitBytes)
	}
	if spec.Network != oci.NetworkBridge || spec.NetworkAttachment != "skewdeploy-db-net-"+testRunID {
		t.Fatalf("network = %q/%q, want bridge %q", spec.Network, spec.NetworkAttachment, "skewdeploy-db-net-"+testRunID)
	}
	if spec.Labels["skewdeploy.run"] != testRunID || spec.Labels["skewdeploy.role"] != "database" {
		t.Fatalf("labels = %v, want run and role identification", spec.Labels)
	}
	if !spec.ReadonlyRootfs || !spec.NoNewPrivileges {
		t.Fatal("read-only rootfs / no-new-privileges must be set")
	}
	if len(spec.Binds) != 0 {
		t.Fatalf("binds = %v, want none (PGDATA must not be a host mount)", spec.Binds)
	}
	if spec.UID != "" {
		t.Fatalf("uid = %q, want image default (the trusted entrypoint drops privileges itself)", spec.UID)
	}
	if len(spec.CapDrop) != 0 {
		t.Fatalf("cap drop = %v, want the daemon default set (the entrypoint needs CHOWN/SETUID/SETGID)", spec.CapDrop)
	}
}

// TestLedgerEntriesShape pins the durable identities: network first, then
// the container depending on it, both validated as new entries.
func TestLedgerEntriesShape(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	if _, err := h.starter.Start(h.background(), validRequest()); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}
	entries := h.rec.recorded()
	if len(entries) != 2 {
		t.Fatalf("recorded %d entries, want network then container", len(entries))
	}
	netEntry, containerEntry := entries[0], entries[1]
	if netEntry.Key != "network:skewdeploy-db-net-"+testRunID || netEntry.Kind != "network" {
		t.Fatalf("network entry = %+v", netEntry)
	}
	if containerEntry.Key != "container:skewdeploy-db-"+testRunID || containerEntry.Kind != "container" {
		t.Fatalf("container entry = %+v", containerEntry)
	}
	if !slices.Equal(containerEntry.DependsOn, []string{netEntry.Key}) {
		t.Fatalf("container depends on %v, want [%s]", containerEntry.DependsOn, netEntry.Key)
	}
	if !netEntry.CreatedAt.Equal(testNow) || !containerEntry.CreatedAt.Equal(testNow) {
		t.Fatalf("created-at = %v / %v, want the injected clock %v", netEntry.CreatedAt, containerEntry.CreatedAt, testNow)
	}
}
