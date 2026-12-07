package httpx

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

func post(t *testing.T, handler http.HandlerFunc, allowLoopback bool) (map[string]any, error) {
	t.Helper()
	server := httptest.NewServer(handler)
	defer server.Close()
	client := Client{Provider: "fixture", BaseURL: server.URL, HTTP: &http.Client{Transport: Transport(allowLoopback)}}
	var out map[string]any
	return out, client.Post(t.Context(), "/x", map[string]string{"k": "v"}, &out)
}

func TestValidateBaseURL_RequiresHTTPSExceptLoopback(t *testing.T) {
	for raw, valid := range map[string]bool{
		"https://api.example.com/v1": true, "http://127.0.0.1:11434/v1": true, "http://localhost:8080": true,
		"http://[::1]:8080": true, "http://api.example.com/v1": false, "http://10.0.0.5/v1": false,
		"https://user@api.example.com": false, "https://api.example.com?k=v": false, "ftp://x": false,
	} {
		if err := ValidateBaseURL(raw); (err == nil) != valid {
			t.Errorf("%s: valid=%v, err=%v", raw, valid, err)
		}
	}
}

func TestPost_BlocksLoopbackUnlessOperatorOptsIn(t *testing.T) {
	var hit int
	handler := func(w http.ResponseWriter, _ *http.Request) { hit++; _, _ = io.WriteString(w, "{}") }
	_, err := post(t, handler, false)
	var pe *ext.ProviderError
	d, _ := DetailOf(err)
	if !errors.As(err, &pe) || !pe.NeverSent || pe.Retryable || d == nil || d.Label != "blocked" || hit != 0 {
		t.Fatalf("loopback dial was not blocked: %v (hits %d)", err, hit)
	}
	if _, err := post(t, handler, true); err != nil || hit != 1 {
		t.Fatalf("opt-in loopback: %v (hits %d)", err, hit)
	}
}

func TestPost_ClassifiesProviderErrorsWithoutEchoingBodies(t *testing.T) {
	secret := "sk-body-secret-do-not-echo"
	_, err := post(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"insufficient_quota","message":"`+secret+`"}}`)
	}, true)
	var pe *ext.ProviderError
	d, _ := DetailOf(err)
	if !errors.As(err, &pe) || pe.Status != 429 || pe.Retryable || d == nil || d.Code != "insufficient_quota" || d.RetryAfter != 7*time.Second {
		t.Fatalf("billing 429: %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatal("provider body leaked into the error")
	}
	_, err = post(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"rate_limit_exceeded"}}`)
	}, true)
	if !errors.As(err, &pe) || !pe.Retryable {
		t.Fatalf("plain rate limit must stay retryable: %v", err)
	}
	_, err = post(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"has spaces and <html>","type":"context_length_exceeded"}}`)
	}, true)
	if d, _ := DetailOf(err); d == nil || d.Code != "context_length_exceeded" {
		t.Fatalf("unsafe code must be dropped in favor of a safe type: %v", err)
	}
}

func TestPost_DecodeFailureIsNotRetryableAndTransportErrorsAreLabelled(t *testing.T) {
	_, err := post(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "not json") }, true)
	var pe *ext.ProviderError
	d, _ := DetailOf(err)
	if !errors.As(err, &pe) || pe.Retryable || d == nil || !strings.HasPrefix(d.Label, "decode") {
		t.Fatalf("decode failure: %v", err)
	}
	server := httptest.NewServer(http.NotFoundHandler())
	url := server.URL
	server.Close()
	client := Client{Provider: "fixture", BaseURL: url, HTTP: &http.Client{Transport: Transport(true)}}
	var out map[string]any
	err = client.Post(t.Context(), "/x", map[string]string{}, &out)
	d, _ = DetailOf(err)
	if !errors.As(err, &pe) || !pe.NeverSent || !pe.Retryable || d == nil || d.Label != "refused" || d.Cause() == nil {
		t.Fatalf("connection refused: %v", err)
	}
}

func TestPost_GeminiRetryDelayInBodyBecomesRetryAfter(t *testing.T) {
	_, err := post(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"34s"}]}}`)
	}, true)
	var pe *ext.ProviderError
	d, _ := DetailOf(err)
	if !errors.As(err, &pe) || !pe.Retryable || d == nil || d.RetryAfter != 34*time.Second {
		t.Fatalf("retryDelay not read from the body: %v", err)
	}
}
