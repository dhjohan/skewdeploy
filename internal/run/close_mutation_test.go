package run

import (
	"errors"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// Ledger fixture keys and stamps shared by the postcondition tables. sweptKey
// is the key a close acts on; siblingKey is a second entry the whole-set tables
// need so an added or dropped key is a real set change.
const (
	sweptKey    = "volume:swept"
	siblingKey  = "volume:sibling"
	extraneous  = "volume:extraneous"
	volumeKind  = "volume"
	networkKind = "network"
	dependentOn = "volume:dependent"
)

var (
	mutationNow     = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	mutationRemoved = mutationNow.Add(time.Minute)
)

// sweptEntry is a preflight entry that has not been closed.
func sweptEntry() domain.LedgerResource {
	return domain.LedgerResource{Key: sweptKey, Kind: volumeKind, CreatedAt: mutationNow}
}

// siblingEntry is the untouched preflight entry that shares the set.
func siblingEntry() domain.LedgerResource {
	return domain.LedgerResource{Key: siblingKey, Kind: volumeKind, CreatedAt: mutationNow}
}

// extraneousEntry is the key that appears in a set as drift.
func extraneousEntry() domain.LedgerResource {
	return domain.LedgerResource{Key: extraneous, Kind: volumeKind, CreatedAt: mutationNow}
}

// removedEntry is the exact state a sweep's RemoveResource produces.
func removedEntry() domain.LedgerResource {
	res := sweptEntry()
	res.RemovedAt = &mutationRemoved
	res.VerifiedRemoved = true
	return res
}

// failedEntry is the exact state a sweep's recordCloseFailure produces.
func failedEntry(cause *domain.ReportError) domain.LedgerResource {
	res := sweptEntry()
	res.CloseError = cause
	return res
}

// retweak applies one field edit to an entry, so each rejection case names the
// drift it stands for instead of repeating a struct literal.
func retweak(res domain.LedgerResource, edit func(*domain.LedgerResource)) domain.LedgerResource {
	edit(&res)
	return res
}

var recordedCause = &domain.ReportError{Kind: domain.ErrorKindCommandFailed, Message: "verifier boom"}

// TestMatchesCloseMutation pins the per-entry postconditions the final close
// transaction enforces. Each case names the outcome it stands for, so a
// widening of the accepted transition fails here instead of silently eroding
// the close contract.
func TestMatchesCloseMutation(t *testing.T) {
	cases := []struct {
		name     string
		before   domain.LedgerResource
		after    domain.LedgerResource
		mutation closeMutation
		want     bool
	}{
		{
			name:     "managed removal accepted",
			before:   sweptEntry(),
			after:    removedEntry(),
			mutation: closeMutation{removed: true},
			want:     true,
		},
		{
			name:   "managed removal rejected when the kind changed",
			before: sweptEntry(),
			after: retweak(removedEntry(), func(r *domain.LedgerResource) {
				r.Kind = networkKind
			}),
			mutation: closeMutation{removed: true},
			want:     false,
		},
		{
			name:   "managed removal rejected when a close error survived",
			before: sweptEntry(),
			after: retweak(removedEntry(), func(r *domain.LedgerResource) {
				r.CloseError = recordedCause
			}),
			mutation: closeMutation{removed: true},
			want:     false,
		},
		{
			name:   "managed removal rejected when removal is unverified",
			before: sweptEntry(),
			after: retweak(removedEntry(), func(r *domain.LedgerResource) {
				r.VerifiedRemoved = false
			}),
			mutation: closeMutation{removed: true},
			want:     false,
		},
		{
			name:     "managed failure accepted with the recorded error",
			before:   sweptEntry(),
			after:    failedEntry(recordedCause),
			mutation: closeMutation{closeError: recordedCause},
			want:     true,
		},
		{
			name:     "managed failure rejected when the entry was removed elsewhere",
			before:   sweptEntry(),
			after:    retweak(removedEntry(), func(r *domain.LedgerResource) { r.CloseError = recordedCause }),
			mutation: closeMutation{closeError: recordedCause},
			want:     false,
		},
		{
			name:   "managed failure rejected when the error text drifted",
			before: sweptEntry(),
			after: failedEntry(&domain.ReportError{
				Kind:    domain.ErrorKindCommandFailed,
				Message: "verifier boom, rewritten",
			}),
			mutation: closeMutation{closeError: recordedCause},
			want:     false,
		},
		{
			name:   "managed failure rejected when the error kind drifted",
			before: sweptEntry(),
			after: failedEntry(&domain.ReportError{
				Kind:    domain.ErrorKindTimeout,
				Message: recordedCause.Message,
			}),
			mutation: closeMutation{closeError: recordedCause},
			want:     false,
		},
		{
			name:     "managed failure rejected when the dependency edges changed",
			before:   sweptEntry(),
			after:    retweak(failedEntry(recordedCause), func(r *domain.LedgerResource) { r.DependsOn = []string{dependentOn} }),
			mutation: closeMutation{closeError: recordedCause},
			want:     false,
		},
		{
			name:     "managed failure rejected when the creation time changed",
			before:   sweptEntry(),
			after:    retweak(failedEntry(recordedCause), func(r *domain.LedgerResource) { r.CreatedAt = mutationNow.Add(time.Hour) }),
			mutation: closeMutation{closeError: recordedCause},
			want:     false,
		},
		{
			name:     "a sweep with no recorded outcome accepts nothing",
			before:   sweptEntry(),
			after:    failedEntry(recordedCause),
			mutation: closeMutation{},
			want:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchesCloseMutation(tc.before, tc.after, tc.mutation); got != tc.want {
				t.Fatalf("matchesCloseMutation = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestValidateCloseSetFinal pins the whole-set postcondition: a set that is not
// exactly the preflight set with the sweep's allowed per-entry transitions is
// refused. Every case here is a way the durable set could differ from what the
// sweep planned, and none of them may reach a terminal write.
func TestValidateCloseSetFinal(t *testing.T) {
	original := []domain.LedgerResource{sweptEntry(), siblingEntry()}
	originalRemoved := []domain.LedgerResource{removedEntry(), siblingEntry()}
	originalFailed := []domain.LedgerResource{failedEntry(recordedCause), siblingEntry()}

	cases := []struct {
		name     string
		original []domain.LedgerResource
		current  []domain.LedgerResource
		managed  map[string]closeMutation
		wantErr  bool
	}{
		{
			name:     "unchanged set passes",
			original: original,
			current:  original,
		},
		{
			name:     "a key added during the sweep is refused",
			original: original,
			current:  append(append([]domain.LedgerResource{}, original...), extraneousEntry()),
			wantErr:  true,
		},
		{
			name:     "a preflight key dropped is refused",
			original: original,
			current:  []domain.LedgerResource{sweptEntry()},
			wantErr:  true,
		},
		{
			name:     "an unmanaged field change is refused",
			original: original,
			current: []domain.LedgerResource{
				sweptEntry(),
				retweak(siblingEntry(), func(r *domain.LedgerResource) { r.Kind = networkKind }),
			},
			wantErr: true,
		},
		{
			name:     "an unmanaged removal is refused",
			original: original,
			current:  originalRemoved,
			wantErr:  true,
		},
		{
			name:     "a managed removal passes",
			original: original,
			current:  originalRemoved,
			managed:  map[string]closeMutation{sweptKey: {removed: true}},
		},
		{
			name:     "a managed failure passes",
			original: original,
			current:  originalFailed,
			managed:  map[string]closeMutation{sweptKey: {closeError: recordedCause}},
		},
		{
			name:     "a managed key edited outside the sweep is refused",
			original: original,
			current: []domain.LedgerResource{
				retweak(removedEntry(), func(r *domain.LedgerResource) { r.DependsOn = []string{dependentOn} }),
				siblingEntry(),
			},
			managed: map[string]closeMutation{sweptKey: {removed: true}},
			wantErr: true,
		},
		{
			name:     "a managed removal that lost verification is refused",
			original: original,
			current:  originalFailed,
			managed:  map[string]closeMutation{sweptKey: {removed: true}},
			wantErr:  true,
		},
		{
			name:     "a managed key missing from the final set is refused",
			original: original,
			current:  []domain.LedgerResource{sweptEntry()},
			managed:  map[string]closeMutation{sweptKey: {removed: true}},
			wantErr:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateCloseSetFinal(tc.original, tc.current, tc.managed)
			if tc.wantErr {
				if err == nil {
					t.Fatal("validateCloseSetFinal = nil, want a classified resource-set error")
				}
				var runErr *domain.RunError
				if !errors.As(err, &runErr) {
					t.Fatalf("error type = %T, want *domain.RunError", err)
				}
				if runErr.Kind != domain.ErrorKindInvalidRecord {
					t.Fatalf("kind = %q, want %q", runErr.Kind, domain.ErrorKindInvalidRecord)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateCloseSetFinal = %v, want nil", err)
			}
		})
	}
}
