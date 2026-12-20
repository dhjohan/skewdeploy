// In-package test file: bootstrapIdentities must be proven against
// malformed credentials, and Credential's plaintext field is unexported
// while NewCredentialFrom only produces alphabet-shaped values. The
// malformed inputs are therefore built directly, which requires package
// database. Everything else in this directory tests through the public
// surface (package database_test).
package database

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// recordingSession is a minimal Session for the DDL-site test: it records
// every statement and fails nothing, so a test can prove whether
// bootstrapIdentities reached the wire at all.
type recordingSession struct {
	statements []string
}

func (s *recordingSession) Probe(context.Context) error { return nil }

func (s *recordingSession) Exec(_ context.Context, statement string, _ ...any) error {
	s.statements = append(s.statements, statement)
	return nil
}

func (s *recordingSession) Query(context.Context, string, ...any) (Rows, error) {
	return nil, nil
}

func (s *recordingSession) Close() error { return nil }

// TestBootstrapIdentitiesRefuseMalformedCredentials falsifies the DDL-site
// alphabet proof: a credential that did not come from the restricted
// generator must be refused before any CREATE ROLE statement is built or
// executed, because those statements interpolate the credential directly.
func TestBootstrapIdentitiesRefuseMalformedCredentials(t *testing.T) {
	t.Parallel()

	valid := Credential{value: strings.Repeat("A", CredentialLength)}
	cases := map[string]struct{ migrator, app Credential }{
		"zero migrator":  {},
		"zero app":       {migrator: valid},
		"short migrator": {migrator: Credential{value: strings.Repeat("A", CredentialLength-1)}, app: valid},
		// 32 characters, but the last one leaves the alphabet: the length
		// check alone must not pass it.
		"bad character": {migrator: valid, app: Credential{value: strings.Repeat("A", CredentialLength-1) + "'"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &recordingSession{}
			err := bootstrapIdentities(context.Background(), s, tc.migrator, tc.app)
			if err == nil {
				t.Fatal("bootstrapIdentities = nil, want a classified refusal")
			}
			var dbErr *Error
			if !errors.As(err, &dbErr) {
				t.Fatalf("error %v is not a *Error", err)
			}
			if dbErr.Kind != FailureKindInvalidRequest {
				t.Fatalf("kind = %q, want INVALID_REQUEST", dbErr.Kind)
			}
			if len(s.statements) != 0 {
				t.Fatalf("statements = %v, want none: a malformed credential must never reach the wire", s.statements)
			}
			for _, cred := range []Credential{tc.migrator, tc.app} {
				if cred.value != "" && strings.Contains(err.Error(), cred.value) {
					t.Fatalf("failure message %q leaks the credential", err.Error())
				}
			}
		})
	}

	// Positive control: two valid credentials reach the wire as the four
	// bootstrap statements, so the refusal cases above are not passing for
	// the wrong reason.
	s := &recordingSession{}
	if err := bootstrapIdentities(context.Background(), s, valid, valid); err != nil {
		t.Fatalf("bootstrapIdentities(valid credentials) = %v, want nil", err)
	}
	if len(s.statements) != 4 {
		t.Fatalf("statements = %d, want the 4 bootstrap statements", len(s.statements))
	}
}
