package database_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/dhjohan/skewdeploy/internal/database"
	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/oci"
)

// Shared fixtures (testRunID, testImage, testHost, testTimeout, validBudget,
// validRequest) live in request_test.go; this file adds the service fakes,
// their clock/gate, and the statement prefixes the suites assert on.
const (
	testCatalogPrefix    = "SELECT rolname"
	testProbeCountPrefix = "SELECT count"
	testForbiddenTable   = "CREATE TABLE public.skewdeploy_forbidden"
	testForbiddenRole    = "CREATE ROLE skewdeploy_forbidden"
	testDropProbe        = "DROP TABLE public.skewdeploy_priv_probe"
	testCreateMigrator   = "CREATE ROLE db_migrator"
	testSuperuserRole    = "postgres"
)

var testNow = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

func fixedClock() time.Time { return testNow }

func immediateGate(context.Context) error { return nil }

// fakeRecorder records ledger entries in order and can fail on the Nth call.
type fakeRecorder struct {
	mu       sync.Mutex
	entries  []domain.LedgerResource
	FailAt   int // 1-based call index to fail; 0 = never
	Err      error
	OnRecord func()
	Events   *[]string
}

func (r *fakeRecorder) record(_ context.Context, _ string, res domain.LedgerResource) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.OnRecord != nil {
		r.OnRecord()
	}
	r.entries = append(r.entries, res)
	if r.Events != nil {
		*r.Events = append(*r.Events, "record:"+res.Key)
	}
	if r.FailAt > 0 && len(r.entries) == r.FailAt {
		return r.Err
	}
	return nil
}

func (r *fakeRecorder) recorded() []domain.LedgerResource {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]domain.LedgerResource(nil), r.entries...)
}

// fakeSession is a scripted SQL session. Statements are recorded in order;
// probe results are consumed from a queue; exec errors and query rows are
// matched by statement prefix; query errors are injected with queryErr.
type fakeSession struct {
	mu         sync.Mutex
	statements []string
	probes     int
	probeQueue []error // consumed first, one per Probe
	probeErr   error   // returned once the queue is drained
	execErr    map[string]error
	queryErr   map[string]error
	rows       map[string][][]any
	closed     bool
	Events     *[]string
}

func (s *fakeSession) Probe(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.probes++
	if len(s.probeQueue) > 0 {
		err := s.probeQueue[0]
		s.probeQueue = s.probeQueue[1:]
		return err
	}
	return s.probeErr
}

func (s *fakeSession) Exec(_ context.Context, statement string, _ ...any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statements = append(s.statements, statement)
	if s.Events != nil {
		*s.Events = append(*s.Events, "exec:"+firstWord(statement))
	}
	for prefix, err := range s.execErr {
		if strings.HasPrefix(statement, prefix) {
			return err
		}
	}
	return nil
}

func (s *fakeSession) Query(_ context.Context, statement string, _ ...any) (database.Rows, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statements = append(s.statements, statement)
	if s.Events != nil {
		*s.Events = append(*s.Events, "query:"+firstWord(statement))
	}
	for prefix, err := range s.queryErr {
		if strings.HasPrefix(statement, prefix) {
			return nil, err
		}
	}
	for prefix, rows := range s.rows {
		if strings.HasPrefix(statement, prefix) {
			return &fakeRows{rows: rows}, nil
		}
	}
	return &fakeRows{}, nil
}

func (s *fakeSession) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

func (s *fakeSession) recordedStatements() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.statements...)
}

func (s *fakeSession) probeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.probes
}

func (s *fakeSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func firstWord(statement string) string {
	word, _, _ := strings.Cut(statement, " ")
	return word
}

// fakeRows serves scripted rows to Scan.
type fakeRows struct {
	rows [][]any
	pos  int
}

func (r *fakeRows) Next() bool {
	if r.pos >= len(r.rows) {
		return false
	}
	r.pos++
	return true
}

func (r *fakeRows) Scan(dest ...any) error {
	row := r.rows[r.pos-1]
	for i, d := range dest {
		if i >= len(row) {
			return errScanShape
		}
		switch target := d.(type) {
		case *string:
			target0, ok := row[i].(string)
			if !ok {
				return errScanShape
			}
			*target = target0
		case *bool:
			target0, ok := row[i].(bool)
			if !ok {
				return errScanShape
			}
			*target = target0
		case *int:
			switch v := row[i].(type) {
			case int:
				*target = v
			case int64:
				*target = int(v)
			default:
				return errScanShape
			}
		default:
			return errScanShape
		}
	}
	return nil
}

func (r *fakeRows) Err() error   { return nil }
func (r *fakeRows) Close() error { return nil }

var errScanShape = errString("fakeRows: scripted row does not fit the scan destination")

type errString string

func (e errString) Error() string { return string(e) }

// fakeFactory hands out one session per identity (role/database), scripted by
// the test before Start runs.
type fakeFactory struct {
	mu      sync.Mutex
	byKey   map[string]*fakeSession
	openErr error
	Events  *[]string
	opened  []string
}

func newFakeFactory() *fakeFactory {
	f := &fakeFactory{byKey: map[string]*fakeSession{}}
	f.sessionFor(testSuperuserRole, testSuperuserRole)
	f.sessionFor(database.RoleMigrator, database.DatabaseName)
	f.sessionFor(database.RoleAppRuntime, database.DatabaseName)
	// The catalog check: both roles present, every privilege flag false,
	// both may log in (ORDER BY rolname: app_runtime < db_migrator).
	f.byKey[database.RoleMigrator+"/"+database.DatabaseName].rows = map[string][][]any{
		testCatalogPrefix: {
			{database.RoleAppRuntime, false, false, false, false, true},
			{database.RoleMigrator, false, false, false, false, true},
		},
	}
	f.byKey[database.RoleAppRuntime+"/"+database.DatabaseName].rows = map[string][][]any{
		testProbeCountPrefix: {{int64(1)}},
	}
	// The happy-path denials: each forbidden app statement fails with
	// insufficient_privilege, exactly as the real boundary must.
	f.byKey[database.RoleAppRuntime+"/"+database.DatabaseName].execErr = map[string]error{
		testForbiddenTable: pgError("42501", "permission denied for schema public"),
		testForbiddenRole:  pgError("42501", "permission denied"),
		testDropProbe:      pgError("42501", "must be owner of table skewdeploy_priv_probe"),
	}
	return f
}

func (f *fakeFactory) sessionFor(role, db string) *fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := role + "/" + db
	s, ok := f.byKey[key]
	if !ok {
		s = &fakeSession{execErr: map[string]error{}, rows: map[string][][]any{}, Events: f.Events}
		f.byKey[key] = s
	}
	return s
}

func (f *fakeFactory) open(_ context.Context, dsn database.DSN) (database.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.openErr != nil {
		return nil, f.openErr
	}
	key := dsnKey(dsn.Reveal())
	f.opened = append(f.opened, key)
	if f.Events != nil {
		*f.Events = append(*f.Events, "open:"+key)
	}
	s, ok := f.byKey[key]
	if !ok {
		s = &fakeSession{execErr: map[string]error{}, rows: map[string][][]any{}, Events: f.Events}
		f.byKey[key] = s
	}
	return s, nil
}

func (f *fakeFactory) openedKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.opened...)
}

// dsnKey extracts "<role>/<database>" from a DSN the test deliberately
// reveals, to script sessions by identity.
func dsnKey(dsn string) string {
	rest := strings.TrimPrefix(dsn, "postgres://")
	role, _, _ := strings.Cut(rest, ":")
	db := rest[strings.Index(rest, "/")+1:]
	db, _, _ = strings.Cut(db, "?")
	return role + "/" + db
}

// harness bundles a Starter with its fakes for one test.
type harness struct {
	rt      *oci.FakeRuntime
	factory *fakeFactory
	rec     *fakeRecorder
	starter *database.Starter
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	rt := oci.NewFakeRuntime()
	rt.NetworkAddress = testHost
	factory := newFakeFactory()
	rec := &fakeRecorder{}
	starter, err := database.NewStarter(rt, rec.record, factory.open, database.Options{
		Now:  fixedClock,
		Wait: immediateGate,
	})
	if err != nil {
		t.Fatalf("NewStarter = %v, want nil", err)
	}
	return &harness{rt: rt, factory: factory, rec: rec, starter: starter}
}

func (h *harness) maintenance() *fakeSession {
	return h.factory.sessionFor(testSuperuserRole, testSuperuserRole)
}
func (h *harness) migrator() *fakeSession {
	return h.factory.sessionFor(database.RoleMigrator, database.DatabaseName)
}
func (h *harness) appRuntime() *fakeSession {
	return h.factory.sessionFor(database.RoleAppRuntime, database.DatabaseName)
}
func (h *harness) background() context.Context { return context.Background() }

// errChain renders the wrapped cause chain (bounded) for failure messages,
// including errors joined by errors.Join.
func errChain(err error) string {
	if err == nil {
		return ""
	}
	var parts []string
	var walk func(error)
	walk = func(e error) {
		if e == nil {
			return
		}
		msg := e.Error()
		if len(msg) > 300 {
			msg = msg[:300] + "â€¦"
		}
		parts = append(parts, msg)
		if multi, ok := e.(interface{ Unwrap() []error }); ok {
			for _, sub := range multi.Unwrap() {
				walk(sub)
			}
			return
		}
		if single, ok := e.(interface{ Unwrap() error }); ok {
			walk(single.Unwrap())
		}
	}
	walk(err)
	return strings.Join(parts, " <- ")
}

// pgError builds a driver error carrying one SQLSTATE, as pgx would.
func pgError(code, msg string) error {
	return &pgconn.PgError{Code: code, Message: msg}
}
