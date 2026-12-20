package database

import (
	"context"
	"errors"
	"fmt"
)

// Identity model (ADR 0013): the service fixes three names. They are constants,
// not caller input, because a caller-chosen role name would silently change
// what the privilege verification proves.
const (
	// maintenanceDatabase is the image's default database. Only the bootstrap
	// superuser session connects to it, and only to create the roles and the
	// run database; no caller-provided input reaches it.
	maintenanceDatabase = "postgres"

	// probeTable, probeTableID, and probeNote are the transient privilege
	// probe: created by the migrator, exercised by app_runtime, dropped
	// before Start returns. They never survive a successful start.
	probeTable = "public.skewdeploy_priv_probe"
	probeID    = 1
	probeNote  = "skewdeploy privilege probe"
)

// SQLSTATE deniedByPrivilege is insufficient_privilege: the only outcome that
// proves a denial was the privilege boundary working. Any other error — or a
// success — means either the boundary is broken or something else went
// wrong, and startup must fail rather than ship a guess.
const sqlStateDenied = "42501"

// Statement texts. Credentials reach the two CREATE ROLE statements by
// interpolation, never by bind parameter: DDL password clauses accept only a
// string constant. That is safe by construction — validateCredential proves
// the restricted alphanumeric alphabet, so the value cannot terminate the
// literal — and these statements are never logged or rendered into errors.
const (
	stmtCreateMigratorRole = "CREATE ROLE " + RoleMigrator +
		" LOGIN PASSWORD '%s' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS"
	stmtCreateAppRole = "CREATE ROLE " + RoleAppRuntime +
		" LOGIN PASSWORD '%s' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS"
	stmtCreateDatabase = "CREATE DATABASE " + DatabaseName + " OWNER " + RoleMigrator

	stmtRevokeDBPublic      = "REVOKE ALL ON DATABASE " + DatabaseName + " FROM PUBLIC"
	stmtGrantDBConnect      = "GRANT CONNECT ON DATABASE " + DatabaseName + " TO " + RoleMigrator + ", " + RoleAppRuntime
	stmtRevokeMaintenance   = "REVOKE CONNECT ON DATABASE " + maintenanceDatabase + " FROM PUBLIC"
	stmtRevokePublicCreate  = "REVOKE CREATE ON SCHEMA public FROM PUBLIC"
	stmtGrantMigratorSchema = "GRANT CREATE, USAGE ON SCHEMA public TO " + RoleMigrator
	stmtGrantAppUsage       = "GRANT USAGE ON SCHEMA public TO " + RoleAppRuntime
	stmtDefaultTables       = "ALTER DEFAULT PRIVILEGES IN SCHEMA public " +
		"GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO " + RoleAppRuntime
	stmtDefaultSequences = "ALTER DEFAULT PRIVILEGES IN SCHEMA public " +
		"GRANT USAGE, SELECT ON SEQUENCES TO " + RoleAppRuntime

	stmtCatalogCheck = "SELECT rolname, rolsuper, rolcreatedb, rolcreaterole, rolbypassrls, rolcanlogin " +
		"FROM pg_catalog.pg_roles WHERE rolname IN ($1, $2) ORDER BY rolname"
	stmtProbeCreate   = "CREATE TABLE " + probeTable + " (id integer PRIMARY KEY, note text NOT NULL)"
	stmtProbeInsert   = "INSERT INTO " + probeTable + " (id, note) VALUES ($1, $2)"
	stmtProbeCount    = "SELECT count(*) FROM " + probeTable
	stmtProbeDrop     = "DROP TABLE " + probeTable
	stmtForbiddenTab  = "CREATE TABLE public.skewdeploy_forbidden (id integer)"
	stmtForbiddenRole = "CREATE ROLE skewdeploy_forbidden"
)

// roleSetupErr classifies a failed identity or database setup statement. The
// statement is never included: CREATE ROLE text can carry a credential.
func roleSetupErr(detail string, cause error) *Error {
	return newError(FailureKindRoleSetupFailed, opRoles, detail, cause)
}

// mismatchErr classifies a semantic disagreement with the identity model.
func mismatchErr(detail string, cause error) *Error {
	return newError(FailureKindPrivilegeMismatch, opVerify, detail, cause)
}

// bootstrapIdentities creates the two roles and the run database over the
// maintenance (superuser) session, and locks app_runtime out of the
// maintenance database. The migrator must exist before CREATE DATABASE can
// name it as owner.
func bootstrapIdentities(ctx context.Context, s Session, migrator, app Credential) error {
	// Defense in depth: the CREATE ROLE statements below interpolate the
	// credentials directly (DDL password clauses accept only a string
	// constant), so the restricted alphabet is re-proved at the DDL site
	// instead of being trusted from the generator. A credential that fails
	// here never reaches the wire.
	if err := validateCredential(migrator); err != nil {
		return newError(FailureKindInvalidRequest, opRoles, "the migrator credential does not have the service shape", err)
	}
	if err := validateCredential(app); err != nil {
		return newError(FailureKindInvalidRequest, opRoles, "the application credential does not have the service shape", err)
	}
	for _, st := range []struct {
		statement string
		detail    string
	}{
		{fmt.Sprintf(stmtCreateMigratorRole, migrator.Reveal()), "creating the migrator role failed"},
		{fmt.Sprintf(stmtCreateAppRole, app.Reveal()), "creating the application role failed"},
		{stmtCreateDatabase, "creating the run database failed"},
		{stmtRevokeMaintenance, "locking the maintenance database failed"},
	} {
		if err := s.Exec(ctx, st.statement); err != nil {
			return roleSetupErr(st.detail, err)
		}
	}
	return nil
}

// grantPrivileges constrains the migrator session's view of its own database:
// no PUBLIC access anywhere, schema CREATE only for the migrator, and DML for
// app_runtime on objects the migrator creates later (default privileges).
func grantPrivileges(ctx context.Context, s Session) error {
	for _, st := range []struct {
		statement string
		detail    string
	}{
		{stmtRevokeDBPublic, "revoking public access to the run database failed"},
		{stmtGrantDBConnect, "granting database connect failed"},
		{stmtRevokePublicCreate, "revoking public schema creation failed"},
		{stmtGrantMigratorSchema, "granting the migrator schema access failed"},
		{stmtGrantAppUsage, "granting the application schema usage failed"},
		{stmtDefaultTables, "granting default table privileges failed"},
		{stmtDefaultSequences, "granting default sequence privileges failed"},
	} {
		if err := s.Exec(ctx, st.statement); err != nil {
			return roleSetupErr(st.detail, err)
		}
	}
	return nil
}

// roleFlags is one row of the catalog check.
type roleFlags struct {
	Name       string
	Superuser  bool
	CreateDB   bool
	CreateRole bool
	BypassRLS  bool
	CanLogin   bool
}

// verifyCatalog proves both identities exist with exactly the intended flags.
// A missing or extra row, or any privilege flag set, is a mismatch: the
// identity model is verified, never assumed.
func verifyCatalog(ctx context.Context, s Session) error {
	rows, err := s.Query(ctx, stmtCatalogCheck, RoleMigrator, RoleAppRuntime)
	if err != nil {
		return mismatchErr("reading the role catalog failed", err)
	}
	defer func() { _ = rows.Close() }()

	found := make(map[string]roleFlags, 2)
	for rows.Next() {
		var f roleFlags
		if err := rows.Scan(&f.Name, &f.Superuser, &f.CreateDB, &f.CreateRole, &f.BypassRLS, &f.CanLogin); err != nil {
			return mismatchErr("scanning the role catalog failed", err)
		}
		found[f.Name] = f
	}
	if err := rows.Err(); err != nil {
		return mismatchErr("reading the role catalog failed", err)
	}
	for _, want := range []string{RoleMigrator, RoleAppRuntime} {
		f, ok := found[want]
		if !ok {
			return mismatchErr("a required role is missing from the catalog", nil)
		}
		if f.Superuser || f.CreateDB || f.CreateRole || f.BypassRLS || !f.CanLogin {
			return mismatchErr("a role's privilege flags disagree with the identity model", nil)
		}
	}
	if len(found) != 2 {
		return mismatchErr("the role catalog returned unexpected roles", nil)
	}
	return nil
}

// verifyPrivilegeProbe proves the boundary through the returned identities:
// the migrator owns DDL, app_runtime does DML only, and every operation that
// must be denied is denied with SQLSTATE 42501. A successful denial via any
// other error (or a silent pass) is a startup failure. On success the probe
// table is dropped; on failure the run's close path destroys the database.
func verifyPrivilegeProbe(ctx context.Context, migrator, app Session) error {
	// Migrator DDL must work.
	if err := migrator.Exec(ctx, stmtProbeCreate); err != nil {
		return mismatchErr("the migrator could not create the probe table", err)
	}
	if err := migrator.Exec(ctx, stmtProbeInsert, probeID, probeNote); err != nil {
		return mismatchErr("the migrator could not insert into the probe table", err)
	}

	// App DML must work; the read must also observe the migrator's row, so a
	// silently empty read (wrong schema, wrong role) is still a mismatch. count
	// itself carries no information beyond that.
	countRows, err := app.Query(ctx, stmtProbeCount)
	if err != nil {
		return mismatchErr("the application role could not read the probe table", err)
	}
	var count int
	if err := scanSingleRow(countRows, &count); err != nil {
		return mismatchErr("the application role could not read the probe table", err)
	}
	if count < 1 {
		return mismatchErr("the application role read an empty probe table", nil)
	}
	if err := app.Exec(ctx, stmtProbeInsert, probeID+1, probeNote); err != nil {
		return mismatchErr("the application role could not insert into the probe table", err)
	}

	// App DDL and ownership must be denied, by privilege alone.
	for _, denial := range []struct {
		statement string
		name      string
	}{
		{stmtForbiddenTab, "table creation"},
		{stmtForbiddenRole, "role creation"},
		{stmtProbeDrop, "table drop"},
	} {
		err := app.Exec(ctx, denial.statement)
		switch {
		case err == nil:
			return mismatchErr("the application role "+denial.name+" statement succeeded; it must be denied", nil)
		case sqlState(err) != sqlStateDenied:
			return roleSetupErr("the application role "+denial.name+" statement failed unexpectedly", err)
		}
	}

	if err := migrator.Exec(ctx, stmtProbeDrop); err != nil {
		return mismatchErr("dropping the probe table failed", err)
	}
	return nil
}

// ScanRow is a tiny local adapter seam for single-column single-row probes.
// Query returns Rows; this helper scans the first row, first column.
func scanSingleRow(rows Rows, dest any) error {
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return errors.New("no rows")
	}
	if err := rows.Scan(dest); err != nil {
		return err
	}
	return rows.Err()
}
