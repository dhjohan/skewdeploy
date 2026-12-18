package arch_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const modulePrefix = "github.com/dhjohan/skewdeploy/"

// Package paths referenced by more than one guard.
const (
	pkgSource    = "internal/source"
	pkgDomain    = "internal/domain"
	pkgRunstore  = "internal/runstore"
	pkgRedact    = "internal/redact"
	pkgOCI       = "internal/oci"
	pkgRun       = "internal/run"
	pkgSandbox   = "internal/sandbox"
	pkgExecution = "internal/execution"
	pkgDatabase  = "internal/database"
)

// Environment-prerequisite skip reasons are constants so repeated allowlist
// entries cannot drift into alternate spellings.
const (
	skipDockerDaemon  = "a reachable Docker daemon is required for this integration fixture"
	skipGitExecutable = "git executable is required for this integration fixture"
)

// hooksPattern is the attribute pattern the executed-files guard requires,
// and the table labels the canonical tables by these names.
const (
	hooksPattern = "/.githooks/*"
	closedTable  = "closed-store"
	fencingTable = "fencing"
	classTable   = "classification"
)

// sourceFile is one parsed Go file below internal/.
type sourceFile struct {
	path string // repository-relative, slash separated
	pkg  string // package directory, slash separated
	ast  *ast.File
}

// loadSources parses every Go file below internal/. It fails when nothing was
// inspected, because a guard that observes an empty tree would otherwise pass
// vacuously.
func loadSources(t *testing.T) []sourceFile {
	t.Helper()

	var files []sourceFile
	fset := token.NewFileSet()
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// Skip hidden and vendored directories, but never the walk root
			// itself: its name is "..", which also starts with a dot.
			if d.Name() == "vendor" || (strings.HasPrefix(d.Name(), ".") && d.Name() != "." && d.Name() != "..") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		rel, rerr := filepath.Rel("..", path)
		if rerr != nil {
			return rerr
		}
		repoPath := filepath.ToSlash(filepath.Join("internal", rel))
		parsed, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", repoPath, perr)
		}
		files = append(files, sourceFile{
			path: repoPath,
			pkg:  filepath.ToSlash(filepath.Dir(repoPath)),
			ast:  parsed,
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal sources: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("no Go files were inspected under internal/; the guard is not observing the repository")
	}
	return files
}

// forEachCall invokes fn for every call expression in f.
func forEachCall(f sourceFile, fn func(call *ast.CallExpr)) {
	ast.Inspect(f.ast, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			fn(call)
		}
		return true
	})
}

// selectorCall reports whether fun is pkg.Name(...), as in time.Sleep(...).
func selectorCall(fun ast.Expr, pkg, name string) bool {
	sel, ok := fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	ident, ok := sel.X.(*ast.Ident)
	return ok && ident.Name == pkg && sel.Sel.Name == name
}

// firstStringArg returns the first argument when it is a string literal.
func firstStringArg(call *ast.CallExpr) string {
	if len(call.Args) == 0 {
		return ""
	}
	lit, ok := call.Args[0].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return ""
	}
	s, err := strconv.Unquote(lit.Value)
	if err != nil {
		return ""
	}
	return s
}

// TestNoProcessExecutionOutsideSource pins the Git/process boundary: only
// internal/source may execute processes, and only through source.RunGit. The
// one permitted exception is an integration fixture that builds a repository
// to read, which is allowlisted here with its justification.
func TestNoProcessExecutionOutsideSource(t *testing.T) {
	t.Parallel()

	files := loadSources(t)
	found := 0
	for _, f := range files {
		for _, imp := range f.ast.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("unquote import in %s: %v", f.path, err)
			}
			if p != "os/exec" {
				continue
			}
			found++
			if f.pkg == pkgSource || f.path == "internal/snapshot/snapshot_integration_test.go" {
				continue
			}
			t.Fatalf("%s imports os/exec; only internal/source may execute processes (allowlist a fixture here with a written justification)", f.path)
		}
	}
	if found == 0 {
		t.Fatal("no os/exec imports observed; the guard is not observing the process boundary")
	}
}

// TestLayeringDirection enforces the M1 dependency direction as a closed
// allowlist: cmd -> cli -> run -> {domain, runstore, redact}. A package that is
// not listed may not import any other internal package at all, which keeps
// domain, redact, and version pure by default. External tests may additionally
// compose the real manager with the executor and the sandbox policy layer;
// those edges live in a separate test-only table and never apply to production
// files.
func TestLayeringDirection(t *testing.T) {
	t.Parallel()

	allowed := map[string]map[string]bool{
		"cmd/skewdeploy": {"internal/cli": true},
		"internal/cli": {
			"internal/diffgate": true,
			pkgDomain:           true,
			"internal/snapshot": true,
			pkgSource:           true,
			// The M1 manager is the CLI's run-state dependency. runstore is
			// deliberately absent: the CLI must not skip the manager.
			pkgRun: true,
			// The CLI composes the close verifier from the runtime boundary
			// (ADR 0010) and injects it into the manager; it never speaks
			// to the daemon itself.
			pkgOCI: true,
		},
		"internal/diffgate": {pkgDomain: true, pkgSource: true},
		"internal/snapshot": {pkgDomain: true, pkgSource: true, pkgRedact: true},
		pkgSource:           {pkgDomain: true, pkgRedact: true},
		pkgRunstore:         {pkgDomain: true, pkgRedact: true},
		// run also imports oci: the close verifier is the run→runtime
		// boundary (ADR 0010). It may not skip oci to the store or daemon.
		pkgRun: {pkgDomain: true, pkgRunstore: true, pkgRedact: true, pkgOCI: true},
		// The OCI runtime boundary (ADR 0010): it sanitizes daemon text
		// through redact and nothing else internal. It may not reach domain
		// or the store; the adapter speaks daemon API only.
		pkgOCI: {pkgRedact: true},
		// The sandbox policy layer (ADR 0011): it compiles untrusted
		// workload specs into oci.ContainerSpec. It may speak to the
		// runtime contract and domain vocabulary only — never the store,
		// the daemon SDK, or processes.
		pkgSandbox: {pkgDomain: true, pkgOCI: true},
		// Controlled execution (ADR 0012): it supervises compiled sandbox
		// workloads through the runtime contract and records them through
		// the injected Recorder seam. It may not import run: heartbeat
		// and lease composition belong to callers, not the executor.
		pkgExecution: {pkgDomain: true, pkgOCI: true, pkgRedact: true, pkgSandbox: true},
		// The trusted per-run database service (ADR 0013): it composes the
		// runtime contract, the run vocabulary, and redaction, and records
		// through an injected Recorder. It may not import run or runstore:
		// lease composition and verified removal stay with callers.
		pkgDatabase: {pkgDomain: true, pkgOCI: true, pkgRedact: true},
	}

	// testOnly holds composition edges that external tests need and
	// production files must never have. They are applied only to
	// *_test.go files, so production execution still cannot import run.
	testOnly := map[string]map[string]bool{
		// internal/run's external tests compose the real manager with the
		// executor and the sandbox policy layer exactly as a future caller
		// will; the manager itself must not import either.
		pkgRun: {
			pkgExecution: true,
			pkgSandbox:   true,
		},
		// internal/execution's real-Docker integration test drives the
		// public manager API as its caller. Production execution code
		// stays forbidden from importing run.
		pkgExecution: {pkgRun: true},
		// internal/database's real-Docker integration test drives the public
		// manager API as its caller (verified close over the runtime
		// verifier). Production database code stays forbidden from importing
		// run or runstore: lease composition and verified removal stay with
		// callers.
		pkgDatabase: {pkgRun: true},
	}

	files := loadSources(t)
	edges := 0
	for _, f := range files {
		for _, imp := range f.ast.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("unquote import in %s: %v", f.path, err)
			}
			if !strings.HasPrefix(p, modulePrefix) {
				continue
			}
			target := strings.TrimPrefix(p, modulePrefix)
			if target == f.pkg {
				continue // an external test package imports the package it tests
			}
			edges++
			if allowed[f.pkg][target] {
				continue
			}
			if strings.HasSuffix(f.path, "_test.go") && testOnly[f.pkg][target] {
				continue
			}
			t.Fatalf("%s imports %s, which the layering forbids; record a new allowed edge in this test only with a written justification", f.path, p)
		}
	}
	if edges == 0 {
		t.Fatal("no internal import edges observed; the guard is not observing the layering")
	}
}

// TestNoSleepsInTests pins the no-sleep rule with the AST, so the many
// comments that legitimately mention "no sleeps" cannot trip it.
func TestNoSleepsInTests(t *testing.T) {
	t.Parallel()

	files := loadSources(t)
	testFiles := 0
	for _, f := range files {
		if !strings.HasSuffix(f.path, "_test.go") {
			continue
		}
		testFiles++
		forEachCall(f, func(call *ast.CallExpr) {
			if selectorCall(call.Fun, "time", "Sleep") {
				t.Fatalf("%s calls time.Sleep; inject clocks and synchronize on channels instead of sleeping", f.path)
			}
		})
	}
	if testFiles == 0 {
		t.Fatal("no test files were inspected")
	}
}

// TestSkipsAreJustified permits only environment-prerequisite skips, each
// allowlisted with the justification it must state. A skip that hides a
// deterministic failure cannot be added without editing this list.
func TestSkipsAreJustified(t *testing.T) {
	t.Parallel()

	allowed := map[string][]string{
		"internal/runstore/store_test.go": {
			"symlink creation on Windows requires privileges not guaranteed in CI",
			"POSIX permission bits are not enforced on Windows",
		},
		"internal/snapshot/snapshot_integration_test.go": {
			skipGitExecutable,
		},
		"internal/source/git_integration_test.go": {
			skipGitExecutable,
		},
		"internal/diffgate/git_integration_test.go": {
			skipGitExecutable,
		},
		"internal/oci/docker_integration_test.go": {
			skipDockerDaemon,
		},
		"internal/sandbox/integration_test.go": {
			skipDockerDaemon,
		},
		"internal/execution/integration_test.go": {
			skipDockerDaemon,
		},
		"internal/database/integration_test.go": {
			skipDockerDaemon,
		},
	}

	files := loadSources(t)
	found := 0
	for _, f := range files {
		forEachCall(f, func(call *ast.CallExpr) {
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return
			}
			switch sel.Sel.Name {
			case "Skip", "Skipf", "SkipNow":
			default:
				return
			}
			found++
			reason := firstStringArg(call)
			for _, want := range allowed[f.path] {
				if strings.Contains(reason, want) {
					return
				}
			}
			t.Fatalf("%s skips without an allowlisted justification (%q): only environment prerequisites may be skipped, and a new skip must be justified here", f.path, reason)
		})
	}
	if found < 5 {
		t.Fatalf("observed %d skips, want at least the 5 known environment gates; the guard is not observing skip calls", found)
	}
}

// TestNoPanicsInProductCode keeps recoverable failures on the classified
// error path instead of a panic, which the CLI and future MCP surfaces must
// be able to render as bounded failures.
func TestNoPanicsInProductCode(t *testing.T) {
	t.Parallel()

	files := loadSources(t)
	for _, f := range files {
		if strings.HasSuffix(f.path, "_test.go") {
			continue
		}
		forEachCall(f, func(call *ast.CallExpr) {
			if ident, ok := call.Fun.(*ast.Ident); ok && ident.Name == "panic" {
				t.Fatalf("%s calls panic; recoverable failures must return a classified error", f.path)
			}
		})
	}
}

// TestRunstoreUsesInjectedClock pins the lease determinism introduced with
// fencing: no wall-clock reads inside runstore, only the default installed by
// Open. The single permitted reference is asserted, so the guard also proves
// it is reading real sources.
func TestRunstoreUsesInjectedClock(t *testing.T) {
	t.Parallel()

	files := loadSources(t)
	defaults := 0
	for _, f := range files {
		if f.pkg != pkgRunstore || strings.HasSuffix(f.path, "_test.go") {
			continue
		}
		ast.Inspect(f.ast, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if ok && ident.Name == "time" && sel.Sel.Name == "Now" {
				defaults++
			}
			return true
		})
		forEachCall(f, func(call *ast.CallExpr) {
			if selectorCall(call.Fun, "time", "Now") {
				t.Fatalf("%s calls time.Now; runstore time must come from the store's injected clock (s.now) so lease behaviour stays deterministic", f.path)
			}
		})
	}
	if defaults != 1 {
		t.Fatalf("time.Now references in runstore product code = %d, want exactly 1 (the default clock installed by Open)", defaults)
	}
}

// gitAttributeLine is one .gitattributes line: a path pattern plus the
// attribute tokens applied to it.
type gitAttributeLine struct {
	pattern string
	attrs   string
}

// matches reports whether the pattern covers one repository-relative file.
// The semantics are deliberately narrow: a leading slash anchors the pattern
// at the .gitattributes location and is stripped before matching, an exact
// pattern matches itself, and an anchored pattern ending in * matches the
// entries directly inside the pinned directory. The wildcard does not cross a
// slash, so a nested file is NOT covered by a star pattern — claiming
// otherwise would turn an unpinned nested hook into a silent pass. A full
// gitattributes matcher would be a guess at rules this guard has no need of.
func (l gitAttributeLine) matches(file string) bool {
	pattern := strings.TrimPrefix(l.pattern, "/")
	if pattern == file {
		return true
	}
	if strings.HasSuffix(pattern, "/*") {
		prefix := strings.TrimSuffix(pattern, "*")
		if !strings.HasPrefix(file, prefix) {
			return false
		}
		// The remainder is one path segment: a slash in it means a nested
		// file the pattern does not cover.
		return !strings.Contains(strings.TrimPrefix(file, prefix), "/")
	}
	return false
}

// pinsLineFeed reports whether the attributes include eol=lf.
func (l gitAttributeLine) pinsLineFeed() bool {
	for _, field := range strings.Fields(l.attrs) {
		if field == "eol=lf" {
			return true
		}
	}
	return false
}

// repoRoot is the repository root, resolved as the parent of internal/ (the
// existing guards walk ".." because everything they inspect lives under
// internal/). Paths passed to filepath.WalkDir use this so a guard that
// reads repository-level files cannot quietly read the wrong tree.
func repoRootPath(repoRelPath string) string {
	return filepath.Join("..", "..", filepath.FromSlash(repoRelPath))
}

// gitAttributeLines parses one repository-level attributes file. It fails
// when the file is missing, because a missing file pins nothing and the
// guard must not pass vacuously.
func gitAttributeLines(t *testing.T, repoRelPath string) []gitAttributeLine {
	t.Helper()

	data, err := os.ReadFile(repoRootPath(repoRelPath))
	if err != nil {
		t.Fatalf("read %s: %v", repoRelPath, err)
	}
	var lines []gitAttributeLine
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		lines = append(lines, gitAttributeLine{
			pattern: fields[0],
			attrs:   strings.Join(fields[1:], " "),
		})
	}
	return lines
}

// TestGitAttributeLineMatches pins the narrow pattern semantics the executed-
// files guard relies on. A gitattributes pattern ending in * matches only the
// entries directly inside the pinned directory: the wildcard does not cross a
// slash. The guard's matcher must not claim coverage of a nested file the
// attribute line does not actually cover, because that would turn a real
// breakage (a CRLF hook in a subdirectory) into a silent pass.
func TestGitAttributeLineMatches(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		pattern string
		file    string
		want    bool
	}{
		{"anchored direct child", hooksPattern, ".githooks/pre-commit", true},
		{"nested file is not covered by a star pattern", hooksPattern, ".githooks/nested/pre-push", false},
		{"exact pattern", "/.gitignore", ".gitignore", true},
		{"exact pattern does not cover a sibling", "/.gitignore", ".gitattributes", false},
		{"unanchored direct child", ".githooks/*", ".githooks/pre-commit", true},
		{"different directory is never a prefix match", hooksPattern, ".githooksx/pre-commit", false},
	}
	for _, tc := range cases {
		got := gitAttributeLine{pattern: tc.pattern}.matches(tc.file)
		if got != tc.want {
			t.Fatalf("%s: matches(%q, %q) = %v, want %v", tc.name, tc.pattern, tc.file, got, tc.want)
		}
	}
}

// publicStoreMethods returns the exported method names of runstore.Store,
// parsed from the package's product files. A guard that could observe an empty
// list would pass vacuously, so a zero count fails.
func publicStoreMethods(t *testing.T) []string {
	t.Helper()

	var methods []string
	fset := token.NewFileSet()
	err := filepath.WalkDir("../runstore", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		parsed, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", path, perr)
		}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.IsExported() == false {
				continue
			}
			if fn.Recv == nil || len(fn.Recv.List) != 1 {
				continue
			}
			star, ok := fn.Recv.List[0].Type.(*ast.StarExpr)
			if !ok {
				continue
			}
			ident, ok := star.X.(*ast.Ident)
			if !ok || ident.Name != "Store" {
				continue
			}
			methods = append(methods, fn.Name.Name)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal/runstore: %v", err)
	}
	if len(methods) == 0 {
		t.Fatal("no public Store methods found; the guard must not pass vacuously")
	}
	return methods
}

// fileMentions reports whether one string appears in a repository file.
// The canonical tables exercise each method by calling it on the store, so the
// guard looks for the call form (s.Method() rather than the bare name: a name
// mentioned in a comment, or in another call site that happens to share the
// file, is not a table entry.
func fileMentions(t *testing.T, repoRelPath, needle string) bool {
	t.Helper()

	data, err := os.ReadFile(repoRootPath(repoRelPath))
	if err != nil {
		t.Fatalf("read %s: %v", repoRelPath, err)
	}
	return strings.Contains(string(data), needle)
}

// TestEveryPublicStoreMethodHasCanonicalTableCoverage is the guard for the
// guard tables. Each of the canonical tables is a hand-written list, so a
// public method that is added without extending them is not a failure of the
// table: it simply passes nothing about the new method. This guard makes the
// registration itself an architectural rule.
//
// The contract, measured from the current tables:
//   - every public Store method is called in the closed-store table (a closed
//     store must never reach durable state) and in the classified-errors table
//     (every failure is classified and carries the caller's operation);
//   - every public Store method is also called in the fencing table, except the
//     listed exemptions, which are methods whose contract is the opposite of
//     "refuse a stale holder" or which are not run-state access.
func TestEveryPublicStoreMethodHasCanonicalTableCoverage(t *testing.T) {
	t.Parallel()

	methods := publicStoreMethods(t)

	// An exemption needs a written reason, and a stale reason is a failure:
	// the name must still be a real public method.
	// Close exempts the closed-store and classification tables because their
	// premises start from a closed store and a classified failure: calling
	// Close again is the idempotence contract, asserted by the close tests
	// themselves, not a rejection.
	tableExempt := map[string]map[string]string{
		"Close": {
			closedTable:  "calling Close on a closed store is the idempotence contract, asserted by TestCloseIsIdempotentUnderConcurrency",
			classTable:   "Close's failures are asserted in close_test.go itself, not through the generic classified-failure path",
			fencingTable: "store lifecycle rather than run-state access",
		},
		"CreateRun": {
			fencingTable: "creates the record before any lease can exist, so there is no lease to fence against",
		},
		"ReclaimLease": {
			fencingTable: "installs the next generation on a lapsed lease by design; its own tests pin that behaviour, which is the opposite of the fencing table's assertion",
		},
		"WithLock": {
			fencingTable: "the lock primitive the fence composes with, not a run-state mutation",
		},
		"ListRuns": {
			fencingTable: "read-only enumeration: it takes no lease and mutates nothing, so there is no stale holder to fence; the closed-store and classification tables still cover it",
		},
	}
	known := make(map[string]bool, len(methods))
	for _, m := range methods {
		known[m] = true
	}
	for name, reasons := range tableExempt {
		if !known[name] {
			t.Fatalf("exemption %q is not a public Store method; a stale exemption hides a real coverage gap (reasons: %v)", name, reasons)
		}
	}

	closedStore := "internal/runstore/close_test.go"
	fencingFile := "internal/runstore/lease_test.go"
	classFile := "internal/runstore/classification_test.go"
	tables := map[string]string{
		closedStore: closedTable,
		fencingFile: fencingTable,
		classFile:   classTable,
	}
	for _, m := range methods {
		for path, label := range tables {
			if _, exempt := tableExempt[m][label]; exempt {
				continue
			}
			if !fileMentions(t, path, "s."+m+"(") {
				t.Fatalf("%s is public but not exercised in the %s table (%s): extend that table's test, or record a written exemption with a reason in TestEveryPublicStoreMethodHasCanonicalTableCoverage",
					m, label, path)
			}
		}
	}
}

// endings of the files git executes. .gitattributes pins LF for Go sources,
// module files, docs, and config so a Windows worktree cannot reintroduce
// CRLF into anything the toolchain reads; the files under .githooks/ are
// stronger still, because git runs them. A CRLF hook script fails on any
// shell that is not MSYS-tolerant ("bad interpreter: /bin/sh^M"), and
// core.autocrlf=true converts LF blobs to CRLF on checkout for every path
// the attributes do not pin. A new hook file must therefore be covered by an
// eol=lf line, and the guard fails naming the line to add.
func TestGitAttributesPinExecutedFiles(t *testing.T) {
	t.Parallel()

	lines := gitAttributeLines(t, ".gitattributes")
	var hooks []string
	err := filepath.WalkDir(repoRootPath(".githooks"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel("../..", path)
		if rerr != nil {
			return rerr
		}
		hooks = append(hooks, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("walk .githooks: %v", err)
	}
	if len(hooks) == 0 {
		t.Fatal("no hook files found; a guard that observes nothing passes vacuously")
	}
	for _, hook := range hooks {
		pinned := false
		for _, line := range lines {
			if line.matches(hook) && line.pinsLineFeed() {
				pinned = true
				break
			}
		}
		if !pinned {
			t.Fatalf("%s is executed by git but no .gitattributes line pins it to eol=lf; add \"/.githooks/*  text eol=lf\"", hook)
		}
	}
}
