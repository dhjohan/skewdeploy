package domain

import "strings"

// This file pins the domain-layer mirror of the canonical digest-pinned
// image rule enforced at the I/O boundary by internal/oci (see
// IsPinnedImageReference there). The domain package is deliberately
// stdlib-pure (enforced by the arch allowlist), so the rule is
// re-implemented here instead of imported. It is a strict subset of the
// OCI grammar: every reference this accepts is canonical, plus a few
// corners are deliberately tightened (documented in isCanonicalRepository).
// The mutation tables in both packages are kept in lockstep.
//
// The rule: <repository>@sha256:<64 lowercase hex>, where the repository is
// its canonical normalized form — lowercase, no tag, with an explicit
// registry or "localhost" as the first path component — and the reference
// carries no tag, pins exactly one sha256 digest, and contains no
// whitespace or control characters.
const (
	maxPinnedImageReferenceLen = 512
	maxRepositoryLen           = 255
	sha256HexLen               = 64
)

// isPinnedImageReference reports whether s is a canonical digest-pinned
// reference. It accepts exactly what internal/oci accepts for the shapes a
// well-formed image reference can take; anything else is refused.
func isPinnedImageReference(s string) bool {
	if s == "" || len(s) > maxPinnedImageReferenceLen {
		return false
	}
	at := strings.IndexByte(s, '@')
	if at <= 0 || at != strings.LastIndexByte(s, '@') {
		return false
	}
	repo, digest := s[:at], s[at+1:]
	if !isSHA256DigestString(digest) {
		return false
	}
	return isCanonicalRepository(repo)
}

func isSHA256DigestString(d string) bool {
	const prefix = "sha256:"
	if len(d) != len(prefix)+sha256HexLen || !strings.HasPrefix(d, prefix) {
		return false
	}
	for i := len(prefix); i < len(d); i++ {
		c := d[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// isCanonicalRepository accepts only normalized repository names:
//   - at least two slash-separated components;
//   - the first component is an explicit registry: a dotted lowercase
//     domain (optionally with a numeric port) or "localhost" (optionally
//     with a numeric port);
//   - every remaining component matches the OCI path-component grammar:
//     lowercase alphanumerics joined by '.', single '_', '__', or runs of '-';
//   - "docker.io/<single-segment>" and any "index.docker.io/..." prefix are
//     refused: both normalize to docker.io/library/... and are not canonical.
//
// This validator is deliberately stricter than the OCI reference parser in
// three corners (all documented here): domain labels must be lowercase
// (the parser also accepts mixed case), ports are capped at 65535, and
// bracketed IPv6 literals are refused. It is never looser.
func isCanonicalRepository(repo string) bool {
	if repo == "" || len(repo) > maxRepositoryLen {
		return false
	}
	segments := strings.Split(repo, "/")
	if len(segments) < 2 {
		return false
	}
	first, _, hasPort := strings.Cut(segments[0], ":")
	if hasPort {
		port := segments[0][len(first)+1:]
		if port == "" || len(port) > 5 {
			return false
		}
		portNum := 0
		for i := 0; i < len(port); i++ {
			c := port[i]
			if c < '0' || c > '9' {
				return false
			}
			portNum = portNum*10 + int(c-'0')
		}
		if portNum > 65535 {
			return false
		}
	} else if strings.Contains(first, ":") {
		return false // unreachable after Cut; defensive
	}
	if !isDomainName(first) {
		return false
	}
	if first != "localhost" && !strings.Contains(first, ".") {
		// A bare single label is never a canonical registry reference:
		// normalization would rewrite it to docker.io/library/<name>.
		return false
	}
	if first == "index.docker.io" {
		// Normalizes to docker.io; the pinned form must use docker.io.
		return false
	}
	if first == "docker.io" && len(segments) == 2 {
		// docker.io/<name> normalizes to docker.io/library/<name>.
		return false
	}
	for _, seg := range segments[1:] {
		if !isPathComponent(seg) {
			return false
		}
	}
	return true
}

func isDomainName(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			alnum := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z')
			if !alnum && c != '-' {
				return false
			}
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
	}
	return true
}

// isPathComponent reports whether seg matches the OCI path-component
// grammar: [a-z0-9]+ (('.' | '_' | '__' | '-'+) [a-z0-9]+)*.
func isPathComponent(seg string) bool {
	i := 0
	for {
		j := i
		for j < len(seg) && isLowerAlnumByte(seg[j]) {
			j++
		}
		if j == i {
			return false
		}
		i = j
		if i == len(seg) {
			return true
		}
		switch c := seg[i]; c {
		case '.', '_':
			if c == '_' && i+1 < len(seg) && seg[i+1] == '_' {
				i += 2 // "__" is the doubled-underscore separator
			} else {
				i++
			}
		case '-':
			for i < len(seg) && seg[i] == '-' {
				i++
			}
		default:
			return false
		}
	}
}

func isLowerAlnumByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z')
}
