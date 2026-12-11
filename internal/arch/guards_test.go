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
	pkgSource   = "internal/source"
	pkgDomain   = "internal/domain"
	pkgRunstore = "internal/runstore"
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
// domain, redact, and version pure by default.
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
			"internal/run": true,
		},
		"internal/diffgate": {pkgDomain: true, pkgSource: true},
		"internal/snapshot": {pkgDomain: true, pkgSource: true},
		pkgSource:           {pkgDomain: true},
		pkgRunstore:         {pkgDomain: true, "internal/redact": true},
		"internal/run":      {pkgDomain: true, pkgRunstore: true, "internal/redact": true},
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
			"git executable is required for this integration fixture",
		},
		"internal/source/git_integration_test.go": {
			"git executable is required for this integration fixture",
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
// entries directly inside the pinned directory. A full gitattributes matcher
// would be a guess at rules this guard has no need of.
func (l gitAttributeLine) matches(file string) bool {
	pattern := strings.TrimPrefix(l.pattern, "/")
	if pattern == file {
		return true
	}
	if strings.HasSuffix(pattern, "/*") {
		return strings.HasPrefix(file, strings.TrimSuffix(pattern, "*"))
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

// TestGitAttributesPinExecutedFiles is the falsification case for the line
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
