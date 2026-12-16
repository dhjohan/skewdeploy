package database_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/database"
)

// failingReader returns an error before producing a byte.
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("reader unavailable") }

// stalledReader never makes progress, which a generation loop must refuse
// instead of spinning.
type stalledReader struct{}

func (stalledReader) Read([]byte) (int, error) { return 0, nil }

func TestGenerateCredentialHasTheServiceShape(t *testing.T) {
	t.Parallel()

	first, err := database.GenerateCredential()
	if err != nil {
		t.Fatalf("GenerateCredential() = %v, want nil", err)
	}
	second, err := database.GenerateCredential()
	if err != nil {
		t.Fatalf("GenerateCredential() second call = %v, want nil", err)
	}
	if first.Reveal() == second.Reveal() {
		t.Fatal("two generated credentials are identical; generation is not random")
	}
	for _, cred := range []database.Credential{first, second} {
		secret := cred.Reveal()
		if len(secret) != database.CredentialLength {
			t.Fatalf("credential length = %d, want %d", len(secret), database.CredentialLength)
		}
		for _, ch := range secret {
			switch {
			case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9':
			default:
				t.Fatalf("credential contains %q; the alphabet must stay DSN-safe", ch)
			}
		}
	}
}

func TestNewCredentialFromIsDeterministic(t *testing.T) {
	t.Parallel()

	// 0x00 maps to the first alphabet symbol, 0x01 to the second, and so on.
	source := make([]byte, database.CredentialLength)
	for i := range source {
		source[i] = byte(i)
	}
	cred, err := database.NewCredentialFrom(bytes.NewReader(source))
	if err != nil {
		t.Fatalf("NewCredentialFrom(fixture) = %v, want nil", err)
	}
	if got, want := cred.Reveal(), "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdef"; got != want {
		t.Fatalf("credential = %q, want %q", got, want)
	}
}

func TestNewCredentialFromRejectsTheBiasedTail(t *testing.T) {
	t.Parallel()

	// 248 is the first byte that would introduce modulo bias, so it must be
	// rejected rather than folded into symbol 0.
	source := append([]byte{248}, bytes.Repeat([]byte{0x01}, database.CredentialLength)...)
	cred, err := database.NewCredentialFrom(bytes.NewReader(source))
	if err != nil {
		t.Fatalf("NewCredentialFrom(fixture) = %v, want nil", err)
	}
	if got, want := cred.Reveal(), strings.Repeat("B", database.CredentialLength); got != want {
		t.Fatalf("credential = %q, want %q (the biased byte must be skipped)", got, want)
	}
}

func TestNewCredentialFromFailuresAreClassified(t *testing.T) {
	t.Parallel()

	cases := map[string]interface{ Read([]byte) (int, error) }{
		"nil source":     nil,
		"failing":        failingReader{},
		"stalled source": stalledReader{},
	}
	for name, source := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var err error
			if source == nil {
				_, err = database.NewCredentialFrom(nil)
			} else {
				_, err = database.NewCredentialFrom(source)
			}
			requireKind(t, err, database.FailureKindCredentialFailed)
		})
	}
}

func TestCredentialRenderingIsAlwaysRedacted(t *testing.T) {
	t.Parallel()

	cred, err := database.NewCredentialFrom(bytes.NewReader(bytes.Repeat([]byte{0x07}, database.CredentialLength)))
	if err != nil {
		t.Fatalf("NewCredentialFrom(fixture) = %v, want nil", err)
	}
	secret := cred.Reveal()
	rendered := make([]string, 0, 8)
	rendered = append(rendered,
		fmt.Sprintf("%v", cred),
		cred.String(),
		fmt.Sprintf("%q", cred),
		fmt.Sprintf("%#v", cred),
		fmt.Sprintf("%x", cred),
		fmt.Sprintf("%v", &cred),
		fmt.Sprintf("%+v", struct{ C database.Credential }{cred}),
	)
	encoded, marshalErr := json.Marshal(cred)
	if marshalErr != nil {
		t.Fatalf("json.Marshal(cred) = %v, want nil", marshalErr)
	}
	rendered = append(rendered, string(encoded))
	for _, text := range rendered {
		if strings.Contains(text, secret) {
			t.Fatalf("rendered credential %q contains the plaintext secret", text)
		}
	}
	if rendered[0] != "[REDACTED]" || rendered[3] != "[REDACTED]" {
		t.Fatalf("credential renders %q / %q, want the fixed placeholder", rendered[0], rendered[3])
	}
}

func TestBuildDSNCarriesTheIntendedIdentity(t *testing.T) {
	t.Parallel()

	cred, err := database.NewCredentialFrom(bytes.NewReader(bytes.Repeat([]byte{0x00}, database.CredentialLength)))
	if err != nil {
		t.Fatalf("NewCredentialFrom(fixture) = %v, want nil", err)
	}
	cases := []struct {
		role    string
		host    string
		address string
	}{
		{database.RoleMigrator, testHost, testHost},
		{database.RoleAppRuntime, "172.18.0.9", "172.18.0.9"},
		{database.RoleMigrator, "fd00::2", "[fd00::2]"},
	}
	for _, tc := range cases {
		dsn, buildErr := database.BuildDSN(tc.role, cred, tc.host, database.DatabaseName)
		if buildErr != nil {
			t.Fatalf("BuildDSN(%q) = %v, want nil", tc.role, buildErr)
		}
		value := dsn.Reveal()
		if !strings.HasPrefix(value, "postgres://"+tc.role+":"+cred.Reveal()+"@") {
			t.Fatalf("DSN does not start with the role and credential: %q", value)
		}
		if !strings.Contains(value, "@"+tc.address+":5432/"+database.DatabaseName) {
			t.Fatalf("DSN does not address %s:5432/%s: %q", tc.address, database.DatabaseName, value)
		}
		if !strings.HasSuffix(value, "?sslmode=disable") {
			t.Fatalf("DSN does not pin the transport decision: %q", value)
		}
	}
}

func TestDSNRenderingIsAlwaysRedacted(t *testing.T) {
	t.Parallel()

	cred, err := database.NewCredentialFrom(bytes.NewReader(bytes.Repeat([]byte{0x03}, database.CredentialLength)))
	if err != nil {
		t.Fatalf("NewCredentialFrom(fixture) = %v, want nil", err)
	}
	dsn, err := database.BuildDSN(database.RoleMigrator, cred, testHost, database.DatabaseName)
	if err != nil {
		t.Fatalf("BuildDSN() = %v, want nil", err)
	}
	secret := dsn.Reveal()
	rendered := make([]string, 0, 6)
	rendered = append(rendered,
		fmt.Sprintf("%v", dsn),
		dsn.String(),
		fmt.Sprintf("%q", dsn),
		fmt.Sprintf("%#v", dsn),
		fmt.Sprintf("%v", &dsn),
	)
	encoded, marshalErr := json.Marshal(dsn)
	if marshalErr != nil {
		t.Fatalf("json.Marshal(dsn) = %v, want nil", marshalErr)
	}
	rendered = append(rendered, string(encoded))
	for _, text := range rendered {
		if strings.Contains(text, secret) || strings.Contains(text, cred.Reveal()) {
			t.Fatalf("rendered DSN %q contains plaintext", text)
		}
	}
}

func TestBuildDSNRefusals(t *testing.T) {
	t.Parallel()

	cred, err := database.NewCredentialFrom(bytes.NewReader(bytes.Repeat([]byte{0x00}, database.CredentialLength)))
	if err != nil {
		t.Fatalf("NewCredentialFrom(fixture) = %v, want nil", err)
	}
	cases := map[string]struct {
		role     string
		password database.Credential
		host     string
		database string
	}{
		"empty role":       {"", cred, testHost, database.DatabaseName},
		"unknown role":     {"db_owner", cred, testHost, database.DatabaseName},
		"role with quote":  {"db_migrator'--", cred, testHost, database.DatabaseName},
		"zero credential":  {database.RoleMigrator, database.Credential{}, testHost, database.DatabaseName},
		"hostname not IP":  {database.RoleMigrator, cred, "db.example.invalid", database.DatabaseName},
		"empty host":       {database.RoleMigrator, cred, "", database.DatabaseName},
		"host with spaces": {database.RoleMigrator, cred, " 172.18.0.2 ", database.DatabaseName},
		"wrong database":   {database.RoleMigrator, cred, testHost, testSuperuserRole},
		"empty database":   {database.RoleMigrator, cred, testHost, ""},
	}
	for name, tc := range cases {
		dsn, buildErr := database.BuildDSN(tc.role, tc.password, tc.host, tc.database)
		if buildErr == nil {
			t.Fatalf("%s: BuildDSN() = %q, want a classified refusal", name, dsn.Reveal())
		}
		requireKind(t, buildErr, database.FailureKindInvalidRequest)
	}
}

func TestCredentialNeverAppearsInFailures(t *testing.T) {
	t.Parallel()

	cred, err := database.NewCredentialFrom(bytes.NewReader(bytes.Repeat([]byte{0x05}, database.CredentialLength)))
	if err != nil {
		t.Fatalf("NewCredentialFrom(fixture) = %v, want nil", err)
	}
	_, buildErr := database.BuildDSN(database.RoleMigrator, cred, "not-an-address", database.DatabaseName)
	if buildErr == nil {
		t.Fatal("BuildDSN(bad host) = nil, want a classified refusal")
	}
	if strings.Contains(buildErr.Error(), cred.Reveal()) {
		t.Fatalf("failure message %q leaks the credential", buildErr.Error())
	}
}
