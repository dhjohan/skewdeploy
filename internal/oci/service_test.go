package oci_test

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/dhjohan/skewdeploy/internal/oci"
)

// serviceEnvCanary is a credential-shaped value planted in environment tests.
// No rendering, error, or recorded call may contain it.
const serviceEnvCanary = "canary-credential-value"

const (
	testCapDropAll = "ALL"
	testLabelKey   = "skewdeploy.role"
	testLabelRole  = "database"
	testLabelPlain = "value"
	testBridgeAddr = "172.18.0.2"
)

// serviceSpec is a valid trusted-service spec: the fields the database
// service will use, with the hardening the sandbox already requires.
func serviceSpec() oci.ContainerSpec {
	return oci.ContainerSpec{
		Image:             "docker.io/library/postgres@" + testDigestA,
		Name:              "skewdeploy-db-run",
		UID:               "999:999",
		ReadonlyRootfs:    true,
		CapDrop:           []string{testCapDropAll},
		NoNewPrivileges:   true,
		Network:           oci.NetworkBridge,
		NetworkAttachment: testBridgeName,
		MemoryLimitBytes:  512 << 20,
		CPULimit:          1,
		PidsLimit:         128,
		Env: []string{
			"POSTGRES_USER=postgres",
			"POSTGRES_PASSWORD=" + serviceEnvCanary,
			"PGDATA=/var/lib/postgresql/data",
		},
		Tmpfs: []oci.TmpfsMount{{
			Path:      "/var/lib/postgresql/data",
			SizeBytes: 256 << 20,
			Mode:      "0700",
			UID:       999,
			GID:       999,
		}},
		Labels: map[string]string{testLabelKey: testLabelRole},
	}
}

// TestDockerCreateMapsServiceFields pins the exact daemon request for the
// trusted-service additions, and that they do not weaken the existing posture:
// read-only rootfs, dropped capabilities, no binds, and no published ports.
func TestDockerCreateMapsServiceFields(t *testing.T) {
	t.Parallel()

	fake := &fakeDockerClient{createID: "svc-1"}
	r := oci.NewDockerRuntime(fake)
	spec := serviceSpec()

	if _, err := r.Create(testBackground, spec); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	opts := fake.createOpts
	if opts.Config == nil || opts.HostConfig == nil {
		t.Fatalf("create options = %+v, want config and host config", opts)
	}
	if !slices.Equal(opts.Config.Env, spec.Env) {
		t.Fatalf("config env = %v, want the spec order and values", opts.Config.Env)
	}
	if got := opts.Config.Labels[testLabelKey]; got != testLabelRole {
		t.Fatalf("container label = %q, want database", got)
	}
	wantTmpfs := map[string]string{
		"/var/lib/postgresql/data": "rw,nosuid,nodev,noexec,size=268435456,mode=0700,uid=999,gid=999",
	}
	if len(opts.HostConfig.Tmpfs) != len(wantTmpfs) {
		t.Fatalf("tmpfs = %v, want exactly the spec mount", opts.HostConfig.Tmpfs)
	}
	for mountPath, want := range wantTmpfs {
		if got := opts.HostConfig.Tmpfs[mountPath]; got != want {
			t.Fatalf("tmpfs[%q] = %q, want %q", mountPath, got, want)
		}
	}
	if opts.Config.User != "999:999" {
		t.Fatalf("config user = %q, want the numeric service identity", opts.Config.User)
	}
	if !opts.HostConfig.ReadonlyRootfs {
		t.Fatal("read-only rootfs = false, want the service posture preserved")
	}
	if !slices.Contains(opts.HostConfig.CapDrop, testCapDropAll) {
		t.Fatalf("cap drop = %v, want ALL", opts.HostConfig.CapDrop)
	}
	if !slices.Contains(opts.HostConfig.SecurityOpt, "no-new-privileges:true") {
		t.Fatalf("security opt = %v, want no-new-privileges", opts.HostConfig.SecurityOpt)
	}
	if len(opts.HostConfig.Binds) != 0 {
		t.Fatalf("binds = %v, want none (PGDATA is tmpfs)", opts.HostConfig.Binds)
	}
	if string(opts.HostConfig.NetworkMode) != testBridgeName {
		t.Fatalf("network mode = %q, want the per-run bridge", opts.HostConfig.NetworkMode)
	}
	if len(opts.Config.ExposedPorts) != 0 || len(opts.HostConfig.PortBindings) != 0 {
		t.Fatalf("ports = exposed %v / bindings %v, want none (no published ports)", opts.Config.ExposedPorts, opts.HostConfig.PortBindings)
	}
}

// TestDockerCreateRejectsMalformedServiceFields: every malformed environment,
// tmpfs, or label field is refused INVALID_SPEC before daemon contact.
func TestDockerCreateRejectsMalformedServiceFields(t *testing.T) {
	t.Parallel()

	tooManyEnv := make([]string, 0, 40)
	for i := 0; i < 40; i++ {
		tooManyEnv = append(tooManyEnv, fmt.Sprintf("VAR_%02d=value", i))
	}
	tooManyLabels := make(map[string]string, 40)
	for i := 0; i < 40; i++ {
		tooManyLabels[fmt.Sprintf("key-%02d", i)] = testLabelPlain
	}
	oversizedTotal := make([]string, 0, 8)
	for i := 0; i < 8; i++ {
		oversizedTotal = append(oversizedTotal, fmt.Sprintf("VAR_%02d=%s", i, strings.Repeat("v", 3000)))
	}

	cases := map[string]func(*oci.ContainerSpec){
		"env without equals":   func(s *oci.ContainerSpec) { s.Env = []string{"NOEQUALS"} },
		"env empty name":       func(s *oci.ContainerSpec) { s.Env = []string{"=value"} },
		"env numeric name":     func(s *oci.ContainerSpec) { s.Env = []string{"1NAME=value"} },
		"env hyphen name":      func(s *oci.ContainerSpec) { s.Env = []string{"BAD-NAME=value"} },
		"env duplicate":        func(s *oci.ContainerSpec) { s.Env = []string{"A=1", "A=2"} },
		"env newline value":    func(s *oci.ContainerSpec) { s.Env = []string{"A=line\nbreak"} },
		"env NUL value":        func(s *oci.ContainerSpec) { s.Env = []string{"A=x\x00y"} },
		"env too many":         func(s *oci.ContainerSpec) { s.Env = tooManyEnv },
		"env value too long":   func(s *oci.ContainerSpec) { s.Env = []string{"A=" + strings.Repeat("v", 8192)} },
		"env total too large":  func(s *oci.ContainerSpec) { s.Env = oversizedTotal },
		"tmpfs relative path":  func(s *oci.ContainerSpec) { s.Tmpfs[0].Path = "var/lib/data" },
		"tmpfs unclean path":   func(s *oci.ContainerSpec) { s.Tmpfs[0].Path = "/var/lib/../data" },
		"tmpfs root path":      func(s *oci.ContainerSpec) { s.Tmpfs[0].Path = "/" },
		"tmpfs trailing slash": func(s *oci.ContainerSpec) { s.Tmpfs[0].Path = "/data/" },
		"tmpfs zero size":      func(s *oci.ContainerSpec) { s.Tmpfs[0].SizeBytes = 0 },
		"tmpfs negative size":  func(s *oci.ContainerSpec) { s.Tmpfs[0].SizeBytes = -1 },
		"tmpfs non-octal mode": func(s *oci.ContainerSpec) { s.Tmpfs[0].Mode = "0999" },
		"tmpfs empty mode":     func(s *oci.ContainerSpec) { s.Tmpfs[0].Mode = "" },
		"tmpfs duplicate path": func(s *oci.ContainerSpec) { s.Tmpfs = append(s.Tmpfs, s.Tmpfs[0]) },
		"tmpfs overlapping path": func(s *oci.ContainerSpec) {
			s.Tmpfs = append(s.Tmpfs, oci.TmpfsMount{Path: "/var/lib", SizeBytes: 1 << 20, Mode: "0700"})
		},
		"too many tmpfs mounts": func(s *oci.ContainerSpec) {
			s.Tmpfs = nil
			for i := 0; i < 9; i++ {
				s.Tmpfs = append(s.Tmpfs, oci.TmpfsMount{Path: fmt.Sprintf("/mnt/%d", i), SizeBytes: 1 << 20, Mode: "0700"})
			}
		},
		"label uppercase key":   func(s *oci.ContainerSpec) { s.Labels = map[string]string{"BadKey": testLabelPlain} },
		"label slash key":       func(s *oci.ContainerSpec) { s.Labels = map[string]string{"a/b": testLabelPlain} },
		"label oversized value": func(s *oci.ContainerSpec) { s.Labels = map[string]string{"key": strings.Repeat("v", 1024)} },
		"label control value":   func(s *oci.ContainerSpec) { s.Labels = map[string]string{"key": "line\nbreak"} },
		"too many labels":       func(s *oci.ContainerSpec) { s.Labels = tooManyLabels },
	}
	for name, mutate := range cases {
		spec := serviceSpec()
		mutate(&spec)
		fake := &fakeDockerClient{}
		r := oci.NewDockerRuntime(fake)
		if _, err := r.Create(testBackground, spec); oci.KindOf(err) != oci.FailureKindInvalidSpec {
			t.Fatalf("%s: kind = %q (%v), want INVALID_SPEC", name, oci.KindOf(err), err)
		}
		if len(fake.calls) != 0 {
			t.Fatalf("%s: calls = %v, want none (validation precedes daemon contact)", name, fake.calls)
		}
	}
}

// TestDockerCreateErrorHidesEnvironmentValues: a daemon failure never renders
// an environment value, which can be a credential.
func TestDockerCreateErrorHidesEnvironmentValues(t *testing.T) {
	t.Parallel()

	fake := &fakeDockerClient{createErr: errdefs.ErrUnavailable}
	r := oci.NewDockerRuntime(fake)
	_, err := r.Create(testBackground, serviceSpec())
	if err == nil {
		t.Fatal("Create = nil error, want a classified daemon failure")
	}
	if oci.KindOf(err) != oci.FailureKindDaemonUnavailable {
		t.Fatalf("kind = %q (%v), want DAEMON_UNAVAILABLE", oci.KindOf(err), err)
	}
	if strings.Contains(err.Error(), serviceEnvCanary) {
		t.Fatalf("failure message %q leaks an environment value", err.Error())
	}
}

// TestDockerInspectReportsOnlyASingleAttachmentAddress: an address is
// attributable only when the container has exactly one network.
func TestDockerInspectReportsOnlyASingleAttachmentAddress(t *testing.T) {
	t.Parallel()

	address := netip.MustParseAddr(testBridgeAddr)
	cases := map[string]struct {
		settings *container.NetworkSettings
		want     string
	}{
		"single attachment": {
			settings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{
				testBridgeName: {IPAddress: address},
			}},
			want: testBridgeAddr,
		},
		"no attachment": {
			settings: &container.NetworkSettings{},
			want:     "",
		},
		"missing address": {
			settings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{
				testBridgeName: {},
			}},
			want: "",
		},
		"two attachments": {
			settings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{
				testBridgeName: {IPAddress: address},
				"another":      {IPAddress: netip.MustParseAddr("172.19.0.2")},
			}},
			want: "",
		},
		"nil settings": {settings: nil, want: ""},
	}
	for name, tc := range cases {
		fake := &fakeDockerClient{}
		fake.inspectOut = client.ContainerInspectResult{Container: container.InspectResponse{
			State:           &container.State{Status: "running", Running: true},
			NetworkSettings: tc.settings,
		}}
		r := oci.NewDockerRuntime(fake)
		state, err := r.Inspect(testBackground, "svc-1")
		if err != nil {
			t.Fatalf("%s: Inspect = %v, want nil", name, err)
		}
		if state.NetworkAddress != tc.want {
			t.Fatalf("%s: address = %q, want %q", name, state.NetworkAddress, tc.want)
		}
	}
}

// TestDockerNetworkLabelsReachTheDaemon: identification labels map through
// network creation; malformed labels are refused before contact.
func TestDockerNetworkLabelsReachTheDaemon(t *testing.T) {
	t.Parallel()

	fake := &fakeDockerClient{networkCreateID: testNetworkID}
	r := oci.NewDockerRuntime(fake)
	labels := map[string]string{"skewdeploy.run": "0123456789abcdef"}
	if _, err := r.CreateNetwork(testBackground, testBridgeName, oci.NetworkOptions{Internal: true, Labels: labels}); err != nil {
		t.Fatalf("CreateNetwork = %v, want nil", err)
	}
	if got := fake.networkCreateOpt.Labels["skewdeploy.run"]; got != "0123456789abcdef" {
		t.Fatalf("network label = %q, want the run identity", got)
	}
	if !fake.networkCreateOpt.Internal {
		t.Fatal("network Internal = false, want the no-egress bridge")
	}

	bad := &fakeDockerClient{}
	badRuntime := oci.NewDockerRuntime(bad)
	if _, err := badRuntime.CreateNetwork(testBackground, testBridgeName, oci.NetworkOptions{
		Labels: map[string]string{"Not A Key": testLabelPlain},
	}); oci.KindOf(err) != oci.FailureKindInvalidSpec {
		t.Fatalf("kind = %q (%v), want INVALID_SPEC", oci.KindOf(err), err)
	}
	if len(bad.calls) != 0 {
		t.Fatalf("calls = %v, want none (validation precedes daemon contact)", bad.calls)
	}
}

// TestFakeRuntimeRetainsServiceSpec: the fake stores the exact spec so a
// consumer test can assert environment, tmpfs, and labels without a daemon,
// and its call log never carries an environment value.
func TestFakeRuntimeRetainsServiceSpec(t *testing.T) {
	t.Parallel()

	f := oci.NewFakeRuntime()
	spec := serviceSpec()
	if _, err := f.Create(testBackground, spec); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	got, ok := f.CreatedSpec(spec.Name)
	if !ok {
		t.Fatalf("CreatedSpec(%q) = false, want the created spec", spec.Name)
	}
	if !slices.Equal(got.Env, spec.Env) {
		t.Fatalf("env = %v, want the spec values", got.Env)
	}
	if !slices.Equal(got.Tmpfs, spec.Tmpfs) {
		t.Fatalf("tmpfs = %+v, want the spec mounts", got.Tmpfs)
	}
	if got.Labels[testLabelKey] != testLabelRole {
		t.Fatalf("labels = %v, want the service label", got.Labels)
	}
	if _, ok := f.CreatedSpec("not-created"); ok {
		t.Fatal("CreatedSpec(unknown) = true, want false")
	}
	for _, call := range f.Calls {
		if strings.Contains(call, serviceEnvCanary) {
			t.Fatalf("fake call log %q leaks an environment value", call)
		}
	}
}

// TestFakeRuntimeScriptsNetworkAddress: the fake reports the scripted address
// for a running container unless its state already carries one.
func TestFakeRuntimeScriptsNetworkAddress(t *testing.T) {
	t.Parallel()

	f := oci.NewFakeRuntime()
	f.NetworkAddress = testBridgeAddr
	c, err := f.Create(testBackground, serviceSpec())
	if err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if err := f.Start(testBackground, c.ID); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}
	state, err := f.Inspect(testBackground, c.ID)
	if err != nil {
		t.Fatalf("Inspect = %v, want nil", err)
	}
	if state.NetworkAddress != testBridgeAddr {
		t.Fatalf("address = %q, want the scripted address", state.NetworkAddress)
	}

	f.SetState(c.ID, oci.State{Running: true, NetworkAddress: "172.18.0.9"})
	state, err = f.Inspect(testBackground, c.ID)
	if err != nil {
		t.Fatalf("Inspect after SetState = %v, want nil", err)
	}
	if state.NetworkAddress != "172.18.0.9" {
		t.Fatalf("address = %q, want the explicit state address to win", state.NetworkAddress)
	}

	f.SetState(c.ID, oci.State{Exited: true, ExitCode: 1})
	state, err = f.Inspect(testBackground, c.ID)
	if err != nil {
		t.Fatalf("Inspect after exit = %v, want nil", err)
	}
	if state.NetworkAddress != "" || state.Running {
		t.Fatalf("state = %+v, want an exited container with no address", state)
	}
}
