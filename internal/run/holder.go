package run

import (
	"fmt"
	"os"
	"strings"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// DefaultHolderID derives this process's lease holder identity:
// "skewdeploy-<hostname>-<pid>", normalized to the domain's [a-z0-9-]
// alphabet and 64-byte bound, with a deterministic fallback when the hostname
// yields nothing usable.
//
// The holder is an ownership and diagnostic input, not the fencing token: the
// lease generation does the safety work, so PID reuse after a crash cannot let
// a new process inherit a dead process's writes. Two live processes on one
// host cannot share a PID, and across hosts the hostname differs, so live
// holders are unique wherever a shared state root can be contended.
func DefaultHolderID() string {
	if host, err := os.Hostname(); err == nil {
		if h := sanitizeHolder(host); h != "" {
			return boundHolder(fmt.Sprintf("skewdeploy-%s-%d", h, os.Getpid()))
		}
	}
	return boundHolder(fmt.Sprintf("skewdeploy-%d", os.Getpid()))
}

// sanitizeHolder normalizes a hostname to the lease holder alphabet:
// lowercase [a-z0-9-], with runs of anything else collapsed to one hyphen and
// no leading or trailing hyphen.
func sanitizeHolder(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	b.Grow(len(s))
	lastDash := true // suppress a leading separator and collapse runs
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// boundHolder enforces the domain's holder bound. The alphabet is ASCII by
// construction, so the byte bound is also a rune bound.
func boundHolder(s string) string {
	if len(s) > domain.MaxLeaseHolderLen {
		return strings.TrimRight(s[:domain.MaxLeaseHolderLen], "-")
	}
	return s
}
