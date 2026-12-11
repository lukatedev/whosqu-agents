package push

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/tools/safehttp"
)

func TestWebhookSignatureAuthenticatesBodyAndTimestamp(t *testing.T) {
	now := time.Unix(1800000000, 0)
	secret := DeriveSecret([]byte("test master"), "device", []byte("salt"))
	body := []byte(`{"id":"event"}`)
	header := signature(secret, now, body)
	if !Verify(secret, header, body, now, time.Minute) {
		t.Fatal("valid signature rejected")
	}
	for _, tc := range []struct {
		header string
		body   []byte
		now    time.Time
	}{
		{header, []byte("{}"), now},
		{strings.Replace(header, "1800000000", "1800000001", 1), body, now},
		{header, body, now.Add(2 * time.Minute)},
		{header, body, now.Add(-2 * time.Minute)},
	} {
		if Verify(secret, tc.header, tc.body, tc.now, time.Minute) {
			t.Fatal("tampered or stale signature accepted")
		}
	}
}

func TestEndpointValidation(t *testing.T) {
	for _, tc := range []struct {
		kind, endpoint string
		valid          bool
	}{
		{KindUnifiedPush, "https://push.example/path/token?key=opaque", true},
		{KindNtfy, "https://push.example/topic", true},
		{KindNtfy, "https://push.example/", false},
		{KindNtfy, "https://push.example/a/b", false},
		{KindNtfy, "https://push.example/a%2Fb", false},
		{KindNtfy, "https://push.example/..", false},
		{KindWebhook, "http://push.example/token", false},
		{KindWebhook, "https://user:pass@example.invalid/token", false},
		{KindWebhook, "https://push.example/token#", false},
		{KindWebhook, "https://push.example/" + strings.Repeat("x", 4096), false},
	} {
		if err := ValidateEndpoint(tc.kind, tc.endpoint); (err == nil) != tc.valid {
			t.Errorf("kind %s endpoint length %d: got %v, want valid=%v", tc.kind, len(tc.endpoint), err, tc.valid)
		}
	}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDeliveryErrorsExcludeEndpointAndResponseBody(t *testing.T) {
	const endpoint = "https://push.example/capability?key=private"
	for _, network := range []bool{false, true} {
		client := newClient()
		client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
			if network {
				return nil, errors.New(endpoint)
			}
			return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader(endpoint))}, nil
		})
		err := (UnifiedPush{client: client}).Notify(t.Context(), Target{Endpoint: endpoint}, Event{})
		if err == nil || !strings.Contains(err.Error(), "push.example") || strings.Contains(err.Error(), "capability") || strings.Contains(err.Error(), "private") {
			t.Fatalf("unexpected delivery error: %v", err)
		}
	}
}

func TestPushGuardRefusesLoopbackAndMetadata(t *testing.T) {
	client := newClient()
	client.Transport = transportFunc(func(*http.Request) (*http.Response, error) {
		t.Error("special-use endpoint reached the transport")
		return nil, nil
	})
	for _, host := range []string{"127.0.0.1", "169.254.169.254", "[::ffff:127.0.0.1]"} {
		err := (UnifiedPush{client: client}).Notify(t.Context(), Target{Endpoint: "https://" + host + "/capability"}, Event{})
		if !errors.Is(err, safehttp.ErrPrivateAddress) {
			t.Fatalf("expected SSRF rejection for %s, got %v", host, err)
		}
	}
}

func TestPushDoesNotFollowRedirects(t *testing.T) {
	client := newClient()
	calls := 0
	client.Transport = transportFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{
			StatusCode: 307,
			Header:     http.Header{"Location": {"https://other.example/redirect"}},
			Body:       http.NoBody,
		}, nil
	})
	err := (UnifiedPush{client: client}).Notify(t.Context(), Target{Endpoint: "https://push.example/capability"}, Event{})
	var status *HTTPError
	if calls != 1 || !errors.As(err, &status) || status.Status != 307 {
		t.Fatalf("expected one request and HTTP 307, got %d requests and %v", calls, err)
	}
}

type notifierFunc func(context.Context, Target, Event) error

func (f notifierFunc) Notify(ctx context.Context, target Target, event Event) error {
	return f(ctx, target, event)
}

func TestDispatcherRetriesTransientFailuresAndRetiresGoneDevices(t *testing.T) {
	for _, tc := range []struct {
		err      error
		attempts int
		gone     bool
	}{
		{&HTTPError{Status: 410}, 1, true},
		{&HTTPError{Status: 404}, 1, true},
		{&HTTPError{Status: 400}, 1, false},
		{&HTTPError{Status: 503}, 4, false},
		{&HTTPError{Status: 429, RetryAfter: 30 * time.Second}, 4, false},
		{&networkError{host: "push.example"}, 4, false},
	} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			calls := make(chan struct{}, 4)
			gone := make(chan string, 1)
			d := New(Options{
				Targets: func(context.Context, Event) ([]Target, error) {
					return []Target{{DeviceID: "device", Kind: "test"}}, nil
				},
				Registry: Registry{"test": notifierFunc(func(context.Context, Target, Event) error { calls <- struct{}{}; return tc.err })},
				Gone:     func(_ context.Context, id string) { gone <- id },
			})
			d.Enqueue(Event{Kind: "approval.pending"})
			done := make(chan struct{})
			go func() { d.Run(ctx); close(done) }()
			time.Sleep(2 * time.Minute)
			synctest.Wait()
			cancel()
			<-done
			if len(calls) != tc.attempts || (len(gone) > 0) != tc.gone {
				t.Fatalf("%v: calls=%d, gone=%d", tc.err, len(calls), len(gone))
			}
			if tc.gone && <-gone != "device" {
				t.Fatal("wrong device retired")
			}
		})
	}
}

func TestStormCoalescesByDeviceKindAndAgentForTenSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		calls := make(chan struct{}, 256)
		d := New(Options{
			Targets: func(context.Context, Event) ([]Target, error) {
				return []Target{{DeviceID: "one", Kind: "test"}, {DeviceID: "two", Kind: "test"}}, nil
			},
			Registry: Registry{"test": notifierFunc(func(context.Context, Target, Event) error { calls <- struct{}{}; return nil })},
		})
		done := make(chan struct{})
		go func() { d.Run(ctx); close(done) }()
		for range 100 {
			d.Enqueue(Event{Kind: "handoff.message", Agent: "agent"})
		}
		d.Enqueue(Event{Kind: "handoff.message", Agent: "other"})
		d.Enqueue(Event{Kind: "budget.warning", Agent: "agent"})
		d.Enqueue(Event{Kind: "ignored", Agent: "agent"})
		synctest.Wait()
		if len(calls) != 6 {
			t.Errorf("got %d sends during storm, want 6", len(calls))
		}
		time.Sleep(10 * time.Second)
		d.Enqueue(Event{Kind: "handoff.message", Agent: "agent"})
		synctest.Wait()
		cancel()
		<-done
		if len(calls) != 8 {
			t.Errorf("got %d sends after window, want 8", len(calls))
		}
	})
}

func TestEnqueueDropsWithoutBlockingAndRunWaitsForWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		d := New(Options{
			Queue: 1, Workers: 1,
			Targets: func(context.Context, Event) ([]Target, error) {
				return []Target{{DeviceID: "device", Kind: "test"}}, nil
			},
			Registry: Registry{"test": notifierFunc(func(ctx context.Context, _ Target, _ Event) error {
				close(started)
				<-ctx.Done()
				<-release
				return ctx.Err()
			})},
		})
		go func() { d.Run(ctx); close(done) }()
		event := Event{Kind: "channel.degraded"}
		d.Enqueue(event)
		<-started
		d.Enqueue(event)
		d.Enqueue(event)
		if d.Dropped() != 1 {
			t.Errorf("got %d drops, want 1", d.Dropped())
		}
		cancel()
		synctest.Wait()
		select {
		case <-done:
			t.Error("Run returned while notifier was active")
		default:
		}
		close(release)
		<-done
	})
}

func TestAdaptersSendOnlyTheExpectedPayloadAndHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		event := Event{ID: "event", Kind: "approval.pending", Agent: "agent", At: now.UTC()}
		secret := []byte("test webhook secret")
		const jsonBody = `{"id":"event","kind":"approval.pending","agent":"agent","at":"2000-01-01T00:00:00Z"}`
		for _, kind := range []string{KindUnifiedPush, KindNtfy, KindWebhook} {
			client := newClient()
			client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				r.Body.Close()
				if r.Method != http.MethodPost || r.URL.Path != "/topic" {
					t.Error("unexpected method or path")
				}
				switch kind {
				case KindNtfy:
					if r.Header.Get("Title") != "Whosqu" || r.Header.Get("Priority") != "4" ||
						string(body) != "Open Whosqu to view an update." {
						t.Error("unexpected ntfy headers or body")
					}
				default:
					if r.Header.Get("Content-Type") != "application/json" || string(body) != jsonBody {
						t.Errorf("unexpected JSON request: %s", body)
					}
				}
				if kind == KindWebhook && !Verify(secret, r.Header.Get("X-Whosqu-Signature"), body, now, 0) {
					t.Error("invalid webhook signature on wire")
				}
				return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
			})
			registry := Registry{KindUnifiedPush: UnifiedPush{client}, KindNtfy: Ntfy{client}, KindWebhook: Webhook{client}}
			if err := registry.Notify(t.Context(), Target{Kind: kind, Endpoint: "https://push.example/topic", Secret: secret}, event); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestRetryAfterIsCappedForSecondsAndDates(t *testing.T) {
	now := time.Unix(1800000000, 0)
	for value, want := range map[string]time.Duration{
		"5":                              5 * time.Second,
		"100":                            30 * time.Second,
		"999999999999999999999999999999": 30 * time.Second,
		now.Add(time.Minute).UTC().Format(http.TimeFormat):  30 * time.Second,
		now.Add(-time.Minute).UTC().Format(http.TimeFormat): 0,
		"invalid": 0,
	} {
		if got := parseRetryAfter(value, now); got != want {
			t.Errorf("Retry-After %q gives %v, want %v", value, got, want)
		}
	}
}

func TestDispatcherReleasesClaimWhenDeliveryFinallyFailsAndLogsWithoutSecrets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var logs bytes.Buffer
		calls := make(chan struct{}, 16)
		fail := true
		d := New(Options{
			Log: slog.New(slog.NewTextHandler(&logs, nil)),
			Targets: func(context.Context, Event) ([]Target, error) {
				return []Target{{DeviceID: "dev1", Kind: "test", Endpoint: "https://secret.example/token"}}, nil
			},
			Registry: Registry{"test": notifierFunc(func(context.Context, Target, Event) error {
				calls <- struct{}{}
				if fail {
					return &HTTPError{Status: 400}
				}
				return nil
			})},
		})
		done := make(chan struct{})
		go func() { d.Run(ctx); close(done) }()
		d.Enqueue(Event{Kind: "handoff.message", Agent: "agent"})
		synctest.Wait()
		fail = false
		d.Enqueue(Event{Kind: "handoff.message", Agent: "agent"}) // same window: must not be coalesced away
		synctest.Wait()
		cancel()
		<-done
		if len(calls) != 2 {
			t.Fatalf("got %d deliveries, want 2 (failed claim released)", len(calls))
		}
		out := logs.String()
		for _, want := range []string{"push delivery failed", "device=dev1", "kind=handoff.message", "agent=agent", "class=http_4xx"} {
			if !strings.Contains(out, want) {
				t.Errorf("log missing %q: %s", want, out)
			}
		}
		if strings.Contains(out, "secret.example") {
			t.Errorf("log leaks the endpoint: %s", out)
		}
	})
}

func TestDispatcherLogsLookupFailureAndRateLimitsDropLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var logs bytes.Buffer
		d := New(Options{
			Queue: 1, Workers: 1, Log: slog.New(slog.NewTextHandler(&logs, nil)),
			Targets: func(context.Context, Event) ([]Target, error) {
				return nil, errors.New("db failure with https://secret.example/x")
			},
		})
		for range 50 { // no worker yet: everything past the first is dropped
			d.Enqueue(Event{Kind: "channel.degraded", Agent: "agent"})
		}
		if n := strings.Count(logs.String(), "push events dropped"); n != 1 {
			t.Fatalf("drop log lines = %d, want 1 (rate limited)", n)
		}
		time.Sleep(dropLogEvery)
		d.Enqueue(Event{Kind: "channel.degraded"})
		if n := strings.Count(logs.String(), "push events dropped"); n != 2 {
			t.Fatalf("drop log lines after the window = %d, want 2", n)
		}
		done := make(chan struct{})
		go func() { d.Run(ctx); close(done) }()
		synctest.Wait()
		cancel()
		<-done
		out := logs.String()
		if !strings.Contains(out, "push target lookup failed") || !strings.Contains(out, "class=other") || strings.Contains(out, "secret.example") {
			t.Errorf("lookup failure log wrong: %s", out)
		}
	})
}
