package domain

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func executionIntPtr(v int) *int { return &v }

const (
	testEscapeRunID       = "../escape"
	testFailureKindCreate = "CREATE_FAILED"
)

// TestResolveOutcomePrecedence pins the ADR-6 precedence pairwise, not
// just one signal at a time: every conflict row fails if the two rules
// it compares are swapped or one is deleted. The zero-signal row is the
// fail-closed guarantee — nothing observed and nothing failed still
// resolves to infrastructure error, never to a success-shaped outcome.
func TestResolveOutcomePrecedence(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   OutcomeSignals
		want ExecutionOutcome
	}{
		{"nothing observed, nothing failed", OutcomeSignals{}, ExecutionOutcomeInfrastructureError},
		{"exit zero only", OutcomeSignals{ExitCode: executionIntPtr(0)}, ExecutionOutcomeCompleted},
		{"exit one only", OutcomeSignals{ExitCode: executionIntPtr(1)}, ExecutionOutcomeNonzeroExit},
		{"exit 137 only", OutcomeSignals{ExitCode: executionIntPtr(137)}, ExecutionOutcomeNonzeroExit},
		{"infra only", OutcomeSignals{InfrastructureFailed: true}, ExecutionOutcomeInfrastructureError},
		{"exit zero plus infra", OutcomeSignals{ExitCode: executionIntPtr(0), InfrastructureFailed: true}, ExecutionOutcomeInfrastructureError},
		{"nonzero plus infra", OutcomeSignals{ExitCode: executionIntPtr(1), InfrastructureFailed: true}, ExecutionOutcomeNonzeroExit},
		{"exit zero plus timeout", OutcomeSignals{ExitCode: executionIntPtr(0), TimedOut: true}, ExecutionOutcomeTimedOut},
		{"nonzero plus timeout", OutcomeSignals{ExitCode: executionIntPtr(2), TimedOut: true}, ExecutionOutcomeTimedOut},
		{"timeout plus infra", OutcomeSignals{TimedOut: true, InfrastructureFailed: true}, ExecutionOutcomeTimedOut},
		{"timeout plus infra plus exit zero", OutcomeSignals{TimedOut: true, InfrastructureFailed: true, ExitCode: executionIntPtr(0)}, ExecutionOutcomeTimedOut},
		{"nonzero plus cancelled", OutcomeSignals{ExitCode: executionIntPtr(1), Cancelled: true}, ExecutionOutcomeCancelled},
		{"cancelled plus timeout", OutcomeSignals{Cancelled: true, TimedOut: true}, ExecutionOutcomeCancelled},
		{"cancelled plus infra", OutcomeSignals{Cancelled: true, InfrastructureFailed: true}, ExecutionOutcomeCancelled},
		{"nonzero plus lease lost", OutcomeSignals{ExitCode: executionIntPtr(1), LeaseLost: true}, ExecutionOutcomeHeartbeatLost},
		{"lease lost plus everything", OutcomeSignals{LeaseLost: true, Cancelled: true, TimedOut: true, InfrastructureFailed: true, ExitCode: executionIntPtr(0)}, ExecutionOutcomeHeartbeatLost},
	}

	for _, tc := range cases {
		if got := ResolveOutcome(tc.in); got != tc.want {
			t.Fatalf("%s: ResolveOutcome(%+v) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestExecutionOutcomeIsValid(t *testing.T) {
	t.Parallel()

	for _, outcome := range []ExecutionOutcome{
		ExecutionOutcomeHeartbeatLost, ExecutionOutcomeCancelled, ExecutionOutcomeTimedOut,
		ExecutionOutcomeNonzeroExit, ExecutionOutcomeInfrastructureError, ExecutionOutcomeCompleted,
	} {
		if !outcome.IsValid() {
			t.Fatalf("outcome %q = invalid, want valid", outcome)
		}
	}
	for _, outcome := range []ExecutionOutcome{"", "PASS", "FAIL", "SUCCEEDED", "UNKNOWN"} {
		if outcome.IsValid() {
			t.Fatalf("outcome %q = valid, want invalid", outcome)
		}
	}
}

func validEvidence() ExecutionEvidence {
	return ExecutionEvidence{
		SchemaVersion:  ExecutionSchemaVersion,
		RunID:          "run-0001-abcd",
		ContainerName:  "cell-0",
		Image:          "docker.io/library/alpine@sha256:" + strings.Repeat("a", 64),
		Outcome:        ExecutionOutcomeCompleted,
		ExitCode:       executionIntPtr(0),
		StartedAt:      time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC),
		DurationMillis: 42,
	}
}

// TestExecutionEvidenceValidateMutations derives each refusal from the
// valid baseline by breaking exactly one rule, so deleting a rule from
// Validate fails its row.
func TestExecutionEvidenceValidateMutations(t *testing.T) {
	t.Parallel()

	if err := validEvidence().Validate(); err != nil {
		t.Fatalf("valid evidence = %v, want nil", err)
	}

	mutations := map[string]func(*ExecutionEvidence){
		"wrong schema":    func(e *ExecutionEvidence) { e.SchemaVersion = "skewdeploy.execution.v0" },
		"empty schema":    func(e *ExecutionEvidence) { e.SchemaVersion = "" },
		"invalid run id":  func(e *ExecutionEvidence) { e.RunID = testEscapeRunID },
		"empty name":      func(e *ExecutionEvidence) { e.ContainerName = "" },
		"blank name":      func(e *ExecutionEvidence) { e.ContainerName = "  " },
		"overlong name":   func(e *ExecutionEvidence) { e.ContainerName = strings.Repeat("a", MaxExecutionContainerNameLen+1) },
		"control in name": func(e *ExecutionEvidence) { e.ContainerName = "cell\n0" },
		"unpinned image":  func(e *ExecutionEvidence) { e.Image = "alpine:latest" },
		"empty image":     func(e *ExecutionEvidence) { e.Image = "" },
		"tagged digest image": func(e *ExecutionEvidence) {
			e.Image = "docker.io/library/alpine:latest@sha256:" + strings.Repeat("a", 64)
		},
		"short digest image": func(e *ExecutionEvidence) {
			e.Image = "docker.io/library/alpine@sha256:abc"
		},
		"uppercase hex digest": func(e *ExecutionEvidence) {
			e.Image = "docker.io/library/alpine@sha256:" + strings.Repeat("A", 64)
		},
		"uppercase repository": func(e *ExecutionEvidence) {
			e.Image = "docker.io/library/Alpine@sha256:" + strings.Repeat("a", 64)
		},
		"non-canonical docker.io": func(e *ExecutionEvidence) {
			e.Image = "docker.io/alpine@sha256:" + strings.Repeat("a", 64)
		},
		"unnormalized short name": func(e *ExecutionEvidence) {
			e.Image = "alpine@sha256:" + strings.Repeat("a", 64)
		},
		"trailing newline image": func(e *ExecutionEvidence) {
			e.Image = "docker.io/library/alpine@sha256:" + strings.Repeat("a", 64) + "\n"
		},
		"sha512 digest image": func(e *ExecutionEvidence) {
			e.Image = "docker.io/library/alpine@sha512:" + strings.Repeat("a", 128)
		},
		"unknown outcome":   func(e *ExecutionEvidence) { e.Outcome = "UNKNOWN" },
		"zero startedAt":    func(e *ExecutionEvidence) { e.StartedAt = time.Time{} },
		"negative duration": func(e *ExecutionEvidence) { e.DurationMillis = -1 },
		"completed without exit": func(e *ExecutionEvidence) {
			e.ExitCode = nil
		},
		"completed with nonzero exit": func(e *ExecutionEvidence) {
			e.ExitCode = executionIntPtr(1)
		},
		"nonzero outcome with zero exit": func(e *ExecutionEvidence) {
			e.Outcome = ExecutionOutcomeNonzeroExit
		},
		"nonzero outcome without exit": func(e *ExecutionEvidence) {
			e.Outcome = ExecutionOutcomeNonzeroExit
			e.ExitCode = nil
		},
		"infra outcome without failure": func(e *ExecutionEvidence) {
			e.Outcome = ExecutionOutcomeInfrastructureError
			e.ExitCode = nil
		},
		"failure with empty kind": func(e *ExecutionEvidence) {
			e.Failure = &ReportError{Kind: "", Message: "boom"}
		},
		"failure with empty message": func(e *ExecutionEvidence) {
			e.Failure = &ReportError{Kind: testFailureKindCreate, Message: ""}
		},
		"failure message over bounds": func(e *ExecutionEvidence) {
			e.Failure = &ReportError{Kind: testFailureKindCreate, Message: strings.Repeat("x", MaxEventDetailLen+1)}
		},
	}
	for name, mutate := range mutations {
		evidence := validEvidence()
		mutate(&evidence)
		if err := evidence.Validate(); err == nil {
			t.Fatalf("%s: Validate = nil, want a classified refusal", name)
		}
	}

	// Controls: the outcomes the executor legitimately produces with a
	// failure attached or an exit code captured after a stop must pass.
	controls := map[string]func(*ExecutionEvidence){
		"infra with failure": func(e *ExecutionEvidence) {
			e.Outcome = ExecutionOutcomeInfrastructureError
			e.ExitCode = nil
			e.Failure = &ReportError{Kind: testFailureKindCreate, Message: "daemon refused"}
		},
		"nonzero with failure": func(e *ExecutionEvidence) {
			e.Outcome = ExecutionOutcomeNonzeroExit
			e.ExitCode = executionIntPtr(137)
			e.Failure = &ReportError{Kind: "OOM_KILLED", Message: "killed"}
		},
		"timed out with captured exit": func(e *ExecutionEvidence) {
			e.Outcome = ExecutionOutcomeTimedOut
			e.ExitCode = executionIntPtr(0)
		},
		"heartbeat lost without exit": func(e *ExecutionEvidence) {
			e.Outcome = ExecutionOutcomeHeartbeatLost
			e.ExitCode = nil
		},
	}
	for name, mutate := range controls {
		evidence := validEvidence()
		mutate(&evidence)
		if err := evidence.Validate(); err != nil {
			t.Fatalf("%s: Validate = %v, want nil", name, err)
		}
	}
}

// TestExecutionEvidenceImagePinningParity pins the domain-side mirror of the
// canonical image rule (the stdlib-pure counterpart of internal/oci's
// IsPinnedImageReference): the accepted and refused shapes match the oci
// table, so evidence can never carry an image a runtime refused.
func TestExecutionEvidenceImagePinningParity(t *testing.T) {
	t.Parallel()
	hex64 := strings.Repeat("a", 64)
	valid := map[string]bool{
		"docker.io/library/alpine@sha256:" + hex64:       true,
		"localhost/alpine@sha256:" + hex64:               true,
		"localhost:5000/team/app@sha256:" + hex64:        true,
		"registry.example.com/a.b/c_d-e@sha256:" + hex64: true,
	}
	invalid := []string{
		"",
		"alpine@sha256:" + hex64,           // no registry component
		"library/alpine@sha256:" + hex64,   // no registry component
		"docker.io/alpine@sha256:" + hex64, // normalizes to library/alpine
		"index.docker.io/library/alpine@sha256:" + hex64, // normalizes to docker.io
		"docker.io/library/alpine:latest@sha256:" + hex64,
		"docker.io/library/alpine@sha256:" + strings.Repeat("A", 64), // uppercase hex
		"docker.io/library/alpine@sha512:" + strings.Repeat("a", 128),
		"docker.io/library/alpine@sha256:" + hex64 + "\n",
		"docker.io/library/alpine@@sha256:" + hex64,
		"docker.io/library/Alpine@sha256:" + hex64,
		"host:99999/app@sha256:" + hex64,
		"a..b/c@sha256:" + hex64,
		"prefix docker.io/library/alpine@sha256:" + hex64,
	}
	for image := range valid {
		evidence := validEvidence()
		evidence.Image = image
		if err := evidence.Validate(); err != nil {
			t.Errorf("image %q: Validate = %v, want nil", image, err)
		}
	}
	for _, image := range invalid {
		evidence := validEvidence()
		evidence.Image = image
		if err := evidence.Validate(); err == nil {
			t.Errorf("image %q: Validate = nil, want a refusal", image)
		}
	}
}

// TestExecutionEvidenceNeverContainsVerdictSurface is the structural
// falsification for ADR-6: the marshaled record carries no verdict
// vocabulary, and no field of the contract types names a verdict
// concept. A Failure kind such as STOP_FAILED stays inside its quoted
// JSON string and never matches the quoted-fragment scan.
func TestExecutionEvidenceNeverContainsVerdictSurface(t *testing.T) {
	t.Parallel()

	evidence := validEvidence()
	evidence.Outcome = ExecutionOutcomeInfrastructureError
	evidence.ExitCode = nil
	evidence.Failure = &ReportError{Kind: "STOP_FAILED", Message: "container daemon stop failed"}

	encoded, err := json.Marshal(evidence)
	if err != nil {
		t.Fatalf("marshal evidence: %v", err)
	}
	text := string(encoded)
	for _, forbidden := range forbiddenReportJSON {
		if strings.Contains(text, forbidden) {
			t.Fatalf("execution evidence contains forbidden field/value %q: %s", forbidden, text)
		}
	}

	for _, sample := range []any{ExecutionEvidence{}, OutcomeSignals{}} {
		rt := reflect.TypeOf(sample)
		for i := 0; i < rt.NumField(); i++ {
			name := strings.ToLower(rt.Field(i).Name)
			for _, forbidden := range []string{"verdict", "pass", "skew", "compatible"} {
				if strings.Contains(name, forbidden) {
					t.Fatalf("field %s.%s names a verdict concept", rt.Name(), rt.Field(i).Name)
				}
			}
		}
	}
}
