// Package arch holds the repository's architectural guard tests and no
// product code.
//
// The guards here exist because each of these rules was learned from a real
// defect in this repository: process execution escaping the Git boundary,
// sleeps and unjustified skips hiding failures in tests, panics where a
// classified error belongs, a hidden wall clock undermining deterministic
// leases, and layering that exists only as prose in AGENTS.md. They parse the
// real sources with go/ast rather than matching text, so a rule cannot be
// satisfied by a comment, and each one asserts what it observed so a guard
// that inspects nothing cannot pass.
package arch
