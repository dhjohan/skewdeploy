package run

import (
	"errors"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// TestHeartbeatIntervalResolution pins the interval arithmetic the loop's
// timing rests on. A default at or near the TTL would let the lease lapse
// before the renewal that was meant to save it, and a caller-supplied value
// that stretches past the TTL is refused rather than silently slowed down.
func TestHeartbeatIntervalResolution(t *testing.T) {
	cases := []struct {
		name      string
		ttl       time.Duration
		interval  time.Duration
		want      time.Duration
		wantError bool
	}{
		{name: "zero means a third of the ttl", ttl: time.Hour, want: time.Hour / 3},
		{name: "negative means a third of the ttl", ttl: time.Hour, interval: -time.Second, want: time.Hour / 3},
		{name: "just below the ttl is kept", ttl: time.Hour, interval: 59 * time.Minute, want: 59 * time.Minute},
		{name: "a third of a short ttl is used", ttl: 3 * time.Second, want: time.Second},
		{name: "a ttl too short to divide is refused", ttl: 2 * time.Nanosecond, wantError: true},
		{name: "equal to the ttl is refused", ttl: time.Hour, interval: time.Hour, wantError: true},
		{name: "above the ttl is refused", ttl: time.Minute, interval: time.Hour, wantError: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The interval field is what NewManager resolves Options into, so
			// the manager is built here rather than constructing it by hand.
			m := &Manager{
				now:      time.Now,
				ttl:      tc.ttl,
				interval: tc.interval,
			}
			got, err := m.heartbeatInterval()
			if tc.wantError {
				if err == nil {
					t.Fatalf("heartbeatInterval() = %v, want a classified refusal", got)
				}
				var runErr *domain.RunError
				if !errors.As(err, &runErr) {
					t.Fatalf("error type = %T, want *domain.RunError", err)
				}
				if runErr.Kind != domain.ErrorKindInvalidLease {
					t.Fatalf("kind = %q, want %q", runErr.Kind, domain.ErrorKindInvalidLease)
				}
				return
			}
			if err != nil {
				t.Fatalf("heartbeatInterval() = %v, want %v", err, tc.want)
			}
			if got != tc.want {
				t.Fatalf("interval = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestValidateRunRequest pins the loop's preflight: a terminal run has no
// lease left to renew, an unleased run never had one, and a live run is the
// only case the loop is allowed to start for.
func TestValidateRunRequest(t *testing.T) {
	live := domain.RunRecord{
		RunID:  "run-0001-abcd",
		Status: domain.RunStatusRunning,
		Lease: &domain.Lease{
			Holder:          "holder-1",
			Generation:      1,
			AcquiredAt:      mutationNow,
			LastHeartbeatAt: mutationNow,
			ExpiresAt:       mutationNow.Add(time.Hour),
		},
	}
	terminal := live
	terminal.Status = domain.RunStatusCompleted
	terminal.Lease = nil
	unleased := live
	unleased.Lease = nil

	cases := []struct {
		name      string
		record    domain.RunRecord
		wantKind  domain.ErrorKind
		wantError bool
	}{
		{name: "a live run starts", record: live},
		{name: "a terminal run is refused", record: terminal, wantError: true, wantKind: domain.ErrorKindTerminalImmutable},
		{name: "an unleased run is refused", record: unleased, wantError: true, wantKind: domain.ErrorKindLeaseNotOwned},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateRunRequest(tc.record, opRunHeartbeat)
			if !tc.wantError {
				if err != nil {
					t.Fatalf("validateRunRequest = %v, want nil", err)
				}
				return
			}
			var runErr *domain.RunError
			if !errors.As(err, &runErr) {
				t.Fatalf("error type = %T, want *domain.RunError", err)
			}
			if runErr.Kind != tc.wantKind {
				t.Fatalf("kind = %q, want %q", runErr.Kind, tc.wantKind)
			}
			if runErr.Op != opRunHeartbeat {
				t.Fatalf("op = %q, want %q (a failure must be labelled with what the caller invoked)", runErr.Op, opRunHeartbeat)
			}
		})
	}
}
