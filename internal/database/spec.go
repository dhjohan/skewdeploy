package database

import (
	"fmt"
	"strings"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/oci"
)

// Container shape. PGDATA and the socket directory are the only writable
// paths, both tmpfs: the root filesystem stays read-only and the run's data
// is ephemeral by construction (ADR 0013). Both are root-owned; the official
// image's entrypoint chowns them to its own postgres user before dropping
// privileges, so no image-variant uid is assumed here.
const (
	pgdataPath    = "/var/lib/postgresql/data"
	socketDirPath = "/var/run/postgresql"
	// socketDirBytes bounds the socket-directory tmpfs. PostgreSQL holds a
	// lock file and a socket there; a mebibyte is orders of magnitude more
	// than needed and stays far below any container memory limit.
	socketDirBytes int64 = 1 << 20

	// Mount modes are explicit octal strings, as the OCI validator requires.
	tmpfsMode0700 = "0700"
	tmpfsMode0770 = "0770"

	// Label keys are identification only; nothing consumes them for control
	// flow. They make daemon-side inspection self-describing after a crash.
	labelKeyRun  = "skewdeploy.run"
	labelKeyRole = "skewdeploy.role"
	labelRoleDB  = "database"
)

// labelsFor returns the deterministic identification labels carried by both
// per-run resources.
func labelsFor(runID string) map[string]string {
	return map[string]string{
		labelKeyRun:  runID,
		labelKeyRole: labelRoleDB,
	}
}

// containerSpecFor builds the trusted-service container spec from a validated
// request and the pinned image resolution. Every posture field is set
// explicitly: the image's entrypoint runs as its own user after the root-owned
// tmpfs mounts are chowned, so UID is empty (image default) and the daemon's
// default capability set — which the entrypoint's chown and privilege drop
// require — is left intact. No binds, no published ports: the host reaches the
// server only by dialing its bridge address.
func containerSpecFor(req StartRequest, names ResourceNames, runID string, resolved oci.ResolvedImage, bootstrap Credential) oci.ContainerSpec {
	return oci.ContainerSpec{
		Image: resolved.Reference,
		Name:  names.Container,
		Env: []string{
			"POSTGRES_USER=" + superuserRole,
			"POSTGRES_PASSWORD=" + bootstrap.Reveal(),
			"PGDATA=" + pgdataPath,
		},
		Tmpfs: []oci.TmpfsMount{
			{Path: pgdataPath, SizeBytes: req.Memory.PGDataTmpfsBytes, Mode: tmpfsMode0700},
			{Path: socketDirPath, SizeBytes: socketDirBytes, Mode: tmpfsMode0770},
		},
		Labels:            labelsFor(runID),
		Network:           oci.NetworkBridge,
		NetworkAttachment: names.Network,
		ReadonlyRootfs:    true,
		NoNewPrivileges:   true,
		MemoryLimitBytes:  req.Memory.ContainerLimitBytes,
	}
}

// ledgerEntries returns the durable record-before-create entries for the two
// resources, in creation order: the network first, then the container, which
// depends on it (ADR 0005). Both are validated before recording.
func ledgerEntries(names ResourceNames, at time.Time) (network, container domain.LedgerResource) {
	network = domain.LedgerResource{
		Key:       names.NetworkKey,
		Kind:      ledgerKindNetwork,
		CreatedAt: at.UTC(),
	}
	container = domain.LedgerResource{
		Key:       names.ContainerKey,
		Kind:      ledgerKindContainer,
		CreatedAt: at.UTC(),
		DependsOn: []string{names.NetworkKey},
	}
	return network, container
}

// validEnvShape reports whether the built environment carries exactly the
// three entries the entrypoint needs, in order, with the intended names. It
// is the spec builder's own sanity gate: a value is a credential, so only
// names are ever compared or rendered.
func validEnvShape(env []string) error {
	want := []string{"POSTGRES_USER", "POSTGRES_PASSWORD", "PGDATA"}
	if len(env) != len(want) {
		return newError(FailureKindInternal, opContainer, "container environment has an unexpected shape", nil)
	}
	for i, name := range want {
		got, _, ok := strings.Cut(env[i], "=")
		if !ok || got != name {
			return newError(FailureKindInternal, opContainer,
				fmt.Sprintf("container environment entry %d is not %s", i, name), nil)
		}
	}
	return nil
}
