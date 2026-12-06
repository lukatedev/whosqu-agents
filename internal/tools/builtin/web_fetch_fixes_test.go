package builtin_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/tools/builtin"
)

// Review sfh #11: a cancelled caller is not reported as a failed request.
func TestFetcher_CancelledCallerSeesTheContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := builtin.NewFetcher().Fetch(ctx, "https://example.com/"); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled caller must see context.Canceled, got %v", err)
	}
}
