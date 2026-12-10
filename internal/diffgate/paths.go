// Package diffgate turns read-only repository paths into a Tier 0 execution
// decision. It never reads file contents and never emits a compatibility
// verdict.
package diffgate

import (
	"path"
	"strings"
)

// schemaDirs is the deliberate M0A raw-SQL detector scope. ORM-specific
// detection is intentionally out of scope until adapters exist.
var schemaDirs = []string{
	"migrations",
	"db/migrations",
	"database/migrations",
	"schema",
	"sql/migrations",
}

// IsSchemaPath reports whether a canonical repository-relative path is in a
// configured raw-SQL schema directory. Matching is case-sensitive because Git
// paths are case-sensitive on Linux.
func IsSchemaPath(repoPath string) bool {
	if path.Clean(repoPath) != repoPath {
		return false
	}
	if !strings.HasSuffix(repoPath, ".sql") {
		return false
	}
	for _, dir := range schemaDirs {
		if strings.HasPrefix(repoPath, dir+"/") {
			return true
		}
	}
	return false
}
