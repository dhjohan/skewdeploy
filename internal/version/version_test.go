package version

import (
	"testing"
)

func TestVersionIsDevelopmentPlaceholder(t *testing.T) {
	t.Parallel()

	if Version != "0.0.0-dev" {
		t.Fatalf("Version = %q, want %q", Version, "0.0.0-dev")
	}
}
