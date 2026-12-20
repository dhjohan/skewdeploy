package database

import (
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"strconv"
	"strings"
)

// Credential shape. The alphabet is alphanumeric only, so a credential never
// needs percent-encoding in a DSN and never contains a character that changes
// SQL or URL parsing. Thirty-two symbols give roughly 190 bits of entropy.
const (
	// CredentialLength is the fixed length of every generated credential.
	CredentialLength = 32
	// placeholderRedacted is the only rendering a secret ever produces.
	placeholderRedacted = "[REDACTED]"
	// credentialAlphabet is the restricted generation alphabet.
	credentialAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	// credentialCeiling is the largest byte that maps without modulo bias
	// for a 62-symbol alphabet (256 - 256%62).
	credentialCeiling = 256 - 256%len(credentialAlphabet)
	// maxCredentialReads bounds the generation loop so a reader that never
	// makes progress fails instead of spinning.
	maxCredentialReads = 4096
	// superuserRole is the official image's bootstrap superuser. It is
	// internal to the service: its credential is never returned.
	superuserRole = "postgres"
)

// Credential is one generated secret. Every formatting and serialization path
// renders a fixed placeholder; reading the plaintext requires an explicit
// Reveal, so an accidental leak is a visible call in review.
type Credential struct {
	value string
}

// GenerateCredential returns a fresh credential from crypto/rand.
func GenerateCredential() (Credential, error) {
	return NewCredentialFrom(rand.Reader)
}

// NewCredentialFrom returns a credential read from r. Production uses
// crypto/rand; tests inject a deterministic reader.
func NewCredentialFrom(r io.Reader) (Credential, error) {
	if r == nil {
		return Credential{}, newError(FailureKindCredentialFailed, opCredential, "credential source is missing", nil)
	}
	out := make([]byte, 0, CredentialLength)
	var one [1]byte
	for reads := 0; len(out) < CredentialLength; reads++ {
		if reads >= maxCredentialReads {
			return Credential{}, newError(FailureKindCredentialFailed, opCredential, "credential source made no progress", nil)
		}
		// One bounded Read per attempt: io.ReadFull would spin forever on a
		// reader that returns (0, nil), and this loop must fail instead.
		n, err := r.Read(one[:])
		if n == 0 {
			if err != nil {
				return Credential{}, newError(FailureKindCredentialFailed, opCredential, "credential source failed", err)
			}
			continue
		}
		if int(one[0]) >= credentialCeiling {
			continue // reject the biased tail instead of folding it
		}
		out = append(out, credentialAlphabet[int(one[0])%len(credentialAlphabet)])
	}
	return Credential{value: string(out)}, nil
}

// Reveal returns the plaintext. Every call site is a deliberate exposure.
func (c Credential) Reveal() string { return c.value }

// String renders the fixed placeholder, never the secret.
func (c Credential) String() string { return placeholderRedacted }

// GoString renders the fixed placeholder for %#v, never the secret.
func (c Credential) GoString() string { return placeholderRedacted }

// MarshalJSON renders the fixed placeholder, so a serialized struct that
// carries a credential cannot leak it.
func (c Credential) MarshalJSON() ([]byte, error) {
	return json.Marshal(placeholderRedacted)
}

// DSN is one in-memory connection string. It exists only to be revealed at the
// moment a connection is opened; every rendering path is redacted.
type DSN struct {
	value string
}

// Reveal returns the plaintext DSN. Every call site is a deliberate exposure.
func (d DSN) Reveal() string { return d.value }

// String renders the fixed placeholder, never the DSN.
func (d DSN) String() string { return placeholderRedacted }

// GoString renders the fixed placeholder for %#v, never the DSN.
func (d DSN) GoString() string { return placeholderRedacted }

// MarshalJSON renders the fixed placeholder, so a serialized struct that
// carries a DSN cannot leak it.
func (d DSN) MarshalJSON() ([]byte, error) {
	return json.Marshal(placeholderRedacted)
}

// BuildDSN composes one connection string for a role, a generated credential, a
// container address, and a fixed database. Every component is validated first;
// the credential is never interpolated as free text.
//
// TLS is disabled deliberately (ADR 0013): the peer is a per-run container on
// an internal bridge with no certificate authority and no shared medium.
func BuildDSN(role string, password Credential, host, database string) (DSN, error) {
	if err := validateRole(role); err != nil {
		return DSN{}, err
	}
	if err := validateCredential(password); err != nil {
		return DSN{}, err
	}
	if err := validateDatabase(database); err != nil {
		return DSN{}, err
	}
	return composeDSN(role, password, host, database)
}

// composeDSN builds the wire form without the public database restriction. The
// bootstrap session needs the maintenance database, which the public contract
// never exposes; its callers pass only constant database names, and the result
// never leaves the package.
func composeDSN(role string, password Credential, host, database string) (DSN, error) {
	if err := validateDatabaseShape(database); err != nil {
		return DSN{}, err
	}
	if net.ParseIP(host) == nil {
		return DSN{}, newError(FailureKindInvalidRequest, opDSN, "database host is not an IP address", nil)
	}
	address := host
	if strings.Contains(host, ":") {
		// An IPv6 literal — including an IPv4-mapped form such as
		// ::ffff:172.18.0.2, whose To4() is non-nil — must be bracketed
		// inside a URL authority: its colons would otherwise be parsed as
		// the port separator and the DSN would be rejected.
		address = "[" + host + "]"
	}
	var b strings.Builder
	b.Grow(len("postgres://") + len(role) + 1 + CredentialLength + 1 + len(address) + 6 + len(database) + len("?sslmode=disable"))
	b.WriteString("postgres://")
	b.WriteString(role)
	b.WriteByte(':')
	b.WriteString(password.Reveal())
	b.WriteByte('@')
	b.WriteString(address)
	b.WriteByte(':')
	b.WriteString(strconv.Itoa(PostgresPort))
	b.WriteByte('/')
	b.WriteString(database)
	b.WriteString("?sslmode=disable")
	return DSN{value: b.String()}, nil
}

func validateRole(role string) error {
	switch role {
	case RoleMigrator, RoleAppRuntime, superuserRole:
		return nil
	default:
		return newError(FailureKindInvalidRequest, opDSN, "database role is not a service identity", nil)
	}
}

func validateDatabase(database string) error {
	if database != DatabaseName {
		return newError(FailureKindInvalidRequest, opDSN, "database name is not the service database", nil)
	}
	return nil
}

// validateDatabaseShape bounds one database name entering the internal wire
// form: a short identifier that cannot smuggle URL structure.
func validateDatabaseShape(database string) error {
	if database == "" || len(database) > 64 {
		return newError(FailureKindInvalidRequest, opDSN, "database name is out of bounds", nil)
	}
	for _, ch := range database {
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9', ch == '_':
		default:
			return newError(FailureKindInvalidRequest, opDSN, "database name is malformed", nil)
		}
	}
	return nil
}

func validateCredential(c Credential) error {
	if len(c.value) != CredentialLength {
		return newError(FailureKindInvalidRequest, opDSN, "credential does not have the service shape", nil)
	}
	for _, ch := range c.value {
		if !strings.ContainsRune(credentialAlphabet, ch) {
			return newError(FailureKindInvalidRequest, opDSN, "credential contains an unsupported character", nil)
		}
	}
	return nil
}
