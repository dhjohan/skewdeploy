package database

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
)

// SQLFactory opens one short-lived session for a DSN. Production is OpenPGX;
// tests fake it, so no database test needs a server.
type SQLFactory func(ctx context.Context, dsn DSN) (Session, error)

// Session is the small SQL surface the service needs: the readiness probe,
// statement execution, and catalog queries. Errors are the driver's, verbatim;
// the service classifies them and never renders statement text, which can
// carry credentials.
type Session interface {
	// Probe proves the server answers SQL (`SELECT 1`) over this session.
	Probe(ctx context.Context) error
	// Exec runs one statement without a result set.
	Exec(ctx context.Context, statement string, args ...any) error
	// Query runs one statement returning rows.
	Query(ctx context.Context, statement string, args ...any) (Rows, error)
	// Close releases the session. It is idempotent-safe to call once.
	Close() error
}

// Rows is the result-set surface the catalog checks need.
type Rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close() error
}

// OpenPGX is the production SQLFactory. The signature matches SQLFactory by
// contract; the ctx is carried for interface compatibility only, because
// sql.Open performs no I/O: the session dials lazily on the first Probe or
// Exec, and every operation thereafter is bounded by the caller's context.
func OpenPGX(_ context.Context, dsn DSN) (Session, error) {
	db, err := sql.Open("pgx", dsn.Reveal())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return &pgxSession{db: db}, nil
}

type pgxSession struct{ db *sql.DB }

func (s *pgxSession) Probe(ctx context.Context) error {
	var one int
	err := s.db.QueryRowContext(ctx, "SELECT 1").Scan(&one)
	if err != nil {
		return err
	}
	if one != 1 {
		return errUnexpectedProbe
	}
	return nil
}

func (s *pgxSession) Exec(ctx context.Context, statement string, args ...any) error {
	_, err := s.db.ExecContext(ctx, statement, args...)
	return err
}

func (s *pgxSession) Query(ctx context.Context, statement string, args ...any) (Rows, error) {
	rows, err := s.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (s *pgxSession) Close() error { return s.db.Close() }

// errUnexpectedProbe reports a SELECT 1 that answered but did not return 1:
// the peer is not the server we think it is. It is a driver-level cause, never
// rendered with statement text.
var errUnexpectedProbe = errors.New("readiness probe returned an unexpected value")

// sqlState extracts the five-character SQLSTATE carried by err, if the driver
// provided one.
func sqlState(err error) string {
	if err == nil {
		return ""
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// sqlStateFatalProbe reports whether a failed probe can never heal by retrying:
// a wrong password, an authorization refusal, or a missing database is a defect
// in this service's own credentials, not a server still starting.
func sqlStateFatalProbe(code string) bool {
	switch code {
	case "28P01", // invalid_password
		"28000", // invalid_authorization_specification
		"3D000": // invalid_catalog_name
		return true
	default:
		return false
	}
}
