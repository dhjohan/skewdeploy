package snapshot

import (
	"path"
	"strings"
)

// isCredentialPath conservatively excludes credential-like paths before any
// content is read or materialized. Matching is case-insensitive at any depth.
func isCredentialPath(repoPath string) bool {
	lower := strings.ToLower(repoPath)
	base := path.Base(lower)
	if base == ".env" || strings.HasPrefix(base, ".env.") {
		return true
	}
	switch base {
	case "id_rsa", "id_ed25519":
		return true
	}
	switch path.Ext(lower) {
	case ".pem", ".key", ".p12", ".pfx", ".jks":
		return true
	}
	return false
}
