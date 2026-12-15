package run_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/run"
	"github.com/dhjohan/skewdeploy/internal/runstore"
)

// testHeartbeatOp is the operation name the heartbeat loop and store attach
// to their classified exits; the table only distinguishes kinds.
const testHeartbeatOp = "run heartbeat"

// TestIsLeaseLoss pins the gate between Manager.Run's classified exits and
// the executor's lease-loss channel. Only ownership loss may pass: a caller
// cancellation or deadline forwarded as lease loss would be classified
// HEARTBEAT_LOST, which outranks CANCELLED and TIMED_OUT in evidence.
func TestIsLeaseLoss(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil is not lease loss"},
		{
			name: "domain lease expired",
			err:  &domain.RunError{Kind: domain.ErrorKindLeaseExpired, Op: testHeartbeatOp},
			want: true,
		},
		{
			name: "domain stale lease",
			err:  &domain.RunError{Kind: domain.ErrorKindStaleLease, Op: testHeartbeatOp},
			want: true,
		},
		{
			name: "store lease expired",
			err:  &runstore.Error{Kind: domain.ErrorKindLeaseExpired, Op: testHeartbeatOp},
			want: true,
		},
		{
			name: "store stale lease",
			err:  &runstore.Error{Kind: domain.ErrorKindStaleLease, Op: testHeartbeatOp},
			want: true,
		},
		{
			name: "wrapped store stale lease",
			err: fmt.Errorf("heartbeat loop: %w",
				&runstore.Error{Kind: domain.ErrorKindStaleLease, Op: testHeartbeatOp}),
			want: true,
		},
		{
			name: "wrapped domain expiry",
			err: fmt.Errorf("heartbeat loop: %w",
				&domain.RunError{Kind: domain.ErrorKindLeaseExpired, Op: testHeartbeatOp}),
			want: true,
		},
		{
			name: "cancelled is not lease loss",
			err:  &domain.RunError{Kind: domain.ErrorKindCancelled, Op: testHeartbeatOp},
		},
		{
			name: "timeout is not lease loss",
			err:  &domain.RunError{Kind: domain.ErrorKindTimeout, Op: testHeartbeatOp},
		},
		{
			name: "store timeout is not lease loss",
			err:  &runstore.Error{Kind: domain.ErrorKindTimeout, Op: testHeartbeatOp},
		},
		{
			name: "store closed is not lease loss",
			err:  &runstore.Error{Kind: domain.ErrorKindStoreClosed, Op: testHeartbeatOp},
		},
		{
			name: "terminal run is not lease loss",
			err:  &domain.RunError{Kind: domain.ErrorKindTerminalImmutable, Op: testHeartbeatOp},
		},
		{
			name: "preflight lease-not-owned is not lease loss",
			err:  &domain.RunError{Kind: domain.ErrorKindLeaseNotOwned, Op: testHeartbeatOp},
		},
		{
			name: "context cancellation is not lease loss",
			err:  context.Canceled,
		},
		{
			name: "context deadline is not lease loss",
			err:  context.DeadlineExceeded,
		},
		{
			name: "unclassified error is not lease loss",
			err:  errors.New("daemon dial failed"),
		},
		{
			name: "message text is not a classification",
			err:  errors.New("lease expired: reclaimed by another holder"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := run.IsLeaseLoss(tc.err); got != tc.want {
				t.Fatalf("IsLeaseLoss(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
