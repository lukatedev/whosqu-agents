package push

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/tools/safehttp"
)

const (
	maxResponseBytes = 4 << 10
	maxRetryAfter    = 30 * time.Second
)

func ValidateEndpoint(kind, endpoint string) error {
	_, err := parseEndpoint(kind, endpoint)
	return err
}

func parseEndpoint(kind, endpoint string) (*url.URL, error) {
	u, err := safehttp.ValidateURL(endpoint)
	if err != nil || u.Scheme != "https" || strings.Contains(endpoint, "#") || strings.TrimSpace(endpoint) != endpoint {
		return nil, errors.New("invalid push endpoint")
	}
	if addr, err := netip.ParseAddr(strings.TrimSuffix(u.Hostname(), ".")); err == nil && safehttp.IsSpecialUseIP(addr) {
		return nil, safehttp.ErrPrivateAddress
	}
	if kind == KindNtfy {
		topic := strings.TrimPrefix(u.Path, "/")
		if topic == "" || topic == "." || topic == ".." || strings.Contains(topic, "/") {
			return nil, errors.New("invalid ntfy topic path")
		}
	}
	return u, nil
}

func newClient() *http.Client {
	client := safehttp.NewClient(10 * time.Second)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}

var guardedClient = newClient()

type UnifiedPush struct{ client *http.Client }
type Ntfy struct{ client *http.Client }
type Webhook struct{ client *http.Client }

func (u UnifiedPush) Notify(ctx context.Context, target Target, event Event) error {
	body, err := encodeEvent(event)
	if err != nil {
		return err
	}
	return post(ctx, u.client, KindUnifiedPush, target.Endpoint, body, http.Header{"Content-Type": {"application/json"}})
}

func (n Ntfy) Notify(ctx context.Context, target Target, event Event) error {
	priority := "3"
	switch event.Kind {
	case "approval.pending", "channel.degraded", "payment.review":
		priority = "4"
	case "payment.priority", "customer.priority":
		priority = "5"
	case "budget.warning":
		priority = "2"
	}
	headers := http.Header{
		"Content-Type": {"text/plain; charset=utf-8"},
		"Title":        {"Whosqu"},
		"Priority":     {priority},
	}
	return post(ctx, n.client, KindNtfy, target.Endpoint, []byte("Open Whosqu to view an update."), headers)
}

func (w Webhook) Notify(ctx context.Context, target Target, event Event) error {
	if len(target.Secret) == 0 {
		return errors.New("missing push webhook secret")
	}
	body, err := encodeEvent(event)
	if err != nil {
		return err
	}
	headers := http.Header{"Content-Type": {"application/json"}}
	headers.Set("X-Whosqu-Signature", signature(target.Secret, time.Now(), body))
	return post(ctx, w.client, KindWebhook, target.Endpoint, body, headers)
}

func encodeEvent(event Event) ([]byte, error) {
	body, err := json.Marshal(event)
	if err != nil {
		return nil, errors.New("invalid push event")
	}
	return body, nil
}

type HTTPError struct {
	Host       string
	Status     int
	RetryAfter time.Duration
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("push delivery to %s returned HTTP %d", e.Host, e.Status)
}

type networkError struct{ host string }

func (e *networkError) Error() string { return "push network failure for " + e.host }

func post(ctx context.Context, client *http.Client, kind, endpoint string, body []byte, headers http.Header) error {
	u, err := parseEndpoint(kind, endpoint)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid push endpoint")
	}
	req.Header = headers
	if client == nil {
		client = guardedClient
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Transport errors may contain the full capability URL.
		return &networkError{host: u.Hostname()}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return &HTTPError{
		Host:       u.Hostname(),
		Status:     resp.StatusCode,
		RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
	}
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		return time.Duration(min(seconds, uint64(maxRetryAfter/time.Second))) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return min(max(at.Sub(now), 0), maxRetryAfter)
	}
	return 0
}
