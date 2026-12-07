package admin

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// A provider that is rate limited or down is a temporary condition (429/503),
// not a 500 "internal error"; other failures stay 500 and never echo details.
func TestClassifyError_ProviderLimitsAreTemporaryNotInternal(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want int
	}{
		"rate limit":   {fmt.Errorf("loop: model: %w", &ext.ProviderError{Provider: "g", Status: 429, Retryable: true, Err: errors.New("x")}), http.StatusTooManyRequests},
		"joined chain": {errors.Join(errors.New("a"), &ext.ProviderError{Provider: "g", Status: 503, Retryable: true, Err: errors.New("x")}), http.StatusServiceUnavailable},
		"never sent":   {&ext.ProviderError{Provider: "g", NeverSent: true, Err: errors.New("x")}, http.StatusServiceUnavailable},
		"hard failure": {&ext.ProviderError{Provider: "g", Status: 400, Err: errors.New("secret detail")}, http.StatusInternalServerError},
		"plain":        {errors.New("boom"), http.StatusInternalServerError},
	} {
		code, msg := classifyError(tc.err)
		if code != tc.want {
			t.Errorf("%s: status %d, want %d", name, code, tc.want)
		}
		if code == http.StatusInternalServerError && msg != "internal error" {
			t.Errorf("%s: message %q leaks detail", name, msg)
		}
	}
}
