// Package httpx handles common JSON transport and wire normalization.
package httpx

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"code.dny.dev/ssrf"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// ResponseHeaderTimeout bounds how long a provider may accept a connection
// and then stall before sending headers. Non-streaming reasoning calls can be
// slow, so it is generous; the per-call context timeout still applies.
const ResponseHeaderTimeout = 2 * time.Minute

var loopbackPrefixes4 = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
var loopbackPrefixes6 = []netip.Prefix{netip.MustParsePrefix("::1/128")}

func newTransport(g *ssrf.Guardian) *http.Transport {
	return &http.Transport{
		DialContext:       (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second, Control: g.Safe}).DialContext,
		ForceAttemptHTTP2: true, MaxIdleConns: 64, MaxIdleConnsPerHost: 8,
		IdleConnTimeout: 60 * time.Second, TLSHandshakeTimeout: 15 * time.Second,
		ResponseHeaderTimeout: ResponseHeaderTimeout,
	}
}

// directTransport refuses loopback, private and metadata addresses at dial
// time, after DNS resolution, so a tenant-supplied base URL cannot probe them.
var directTransport = newTransport(ssrf.New(ssrf.WithAnyPort()))

// loopbackTransport additionally permits loopback destinations for operator
// opt-in local endpoints (for example Ollama) and for tests.
var loopbackTransport = newTransport(ssrf.New(ssrf.WithAnyPort(),
	ssrf.WithAllowedV4Prefixes(loopbackPrefixes4...), ssrf.WithAllowedV6Prefixes(loopbackPrefixes6...)))

// Transport returns the shared SSRF-guarded transport. allowLoopback is an
// explicit operator opt-out that only lifts the loopback restriction.
func Transport(allowLoopback bool) *http.Transport {
	if allowLoopback {
		return loopbackTransport
	}
	return directTransport
}

type Client struct {
	Provider string
	BaseURL  string
	Headers  http.Header
	HTTP     *http.Client // Optional transport for integration tests or operator wiring.
}

// Detail is the sanitized, length-capped context of a provider failure. Its
// message never contains a response body, URL or credential.
type Detail struct {
	Code       string        // provider error code or type from the JSON body
	Label      string        // short class for transport failures
	RetryAfter time.Duration // capped Retry-After, zero when absent
	msg        string
	cause      error
}

func (d *Detail) Error() string {
	if d.Code != "" {
		return d.msg + " (" + d.Code + ")"
	}
	if d.Label != "" {
		return d.msg + " (" + d.Label + ")"
	}
	return d.msg
}

// Cause returns the original transport error for logs only. It is not
// reachable through Unwrap so it cannot leak through error chains to clients.
func (d *Detail) Cause() error { return d.cause }

// DetailOf extracts the failure detail from a provider error chain.
func DetailOf(err error) (*Detail, bool) {
	var d *Detail
	return d, errors.As(err, &d)
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// ValidateBaseURL requires https, except plain http to a loopback host.
func ValidateBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") ||
		(u.Scheme == "http" && !isLoopbackHost(u.Hostname())) ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return errors.New("invalid provider base URL")
	}
	return nil
}

func classifyTransport(err error) (label string, blocked bool) {
	var dns *net.DNSError
	var unknownAuthority x509.UnknownAuthorityError
	var invalidCert x509.CertificateInvalidError
	var hostname x509.HostnameError
	var tlsHeader tls.RecordHeaderError
	var netErr net.Error
	switch {
	case errors.Is(err, ssrf.ErrProhibitedIP) || errors.Is(err, ssrf.ErrProhibitedNetwork) ||
		errors.Is(err, ssrf.ErrProhibitedPort) || errors.Is(err, ssrf.ErrInvalidHostPort):
		return "blocked", true
	case errors.As(err, &dns):
		return "dns", false
	case errors.As(err, &unknownAuthority) || errors.As(err, &invalidCert) || errors.As(err, &hostname) || errors.As(err, &tlsHeader):
		return "tls", false
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused", false
	case errors.Is(err, syscall.ECONNRESET) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		return "reset", false
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timeout", false
	}
	return "network", false
}

var safeCode = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)

// errorCode extracts a short provider error code or type from a JSON error
// body. Anything that is not a short identifier is dropped; the body itself is
// never kept.
func errorCode(body []byte) string {
	var wire struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &wire) != nil || len(wire.Error) == 0 {
		return ""
	}
	var fields struct {
		Code   json.RawMessage `json:"code"`
		Type   string          `json:"type"`
		Status string          `json:"status"`
	}
	if json.Unmarshal(wire.Error, &fields) != nil {
		return ""
	}
	var code string
	_ = json.Unmarshal(fields.Code, &code)
	for _, candidate := range []string{code, fields.Type, fields.Status} {
		if safeCode.MatchString(candidate) {
			return candidate
		}
	}
	return ""
}

func retryAfter(h http.Header) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	var d time.Duration
	if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
		d = time.Duration(min(n, 3600)) * time.Second
	} else if at, err := http.ParseTime(v); err == nil {
		d = min(max(time.Until(at), 0), time.Hour)
	}
	return d
}

// retryAfterOf prefers the Retry-After header and falls back to the
// google.rpc.RetryInfo retryDelay ("34s") that Gemini puts in the error body.
func retryAfterOf(h http.Header, body []byte) time.Duration {
	if d := retryAfter(h); d > 0 {
		return d
	}
	var env struct {
		Error struct {
			Details []struct {
				RetryDelay string `json:"retryDelay"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) != nil {
		return 0
	}
	for _, d := range env.Error.Details {
		if v, err := time.ParseDuration(d.RetryDelay); err == nil && v > 0 {
			return min(v, time.Hour)
		}
	}
	return 0
}

// billingCodes mark rate-limit-shaped failures that will not clear by waiting.
var billingCodes = map[string]bool{"insufficient_quota": true, "billing_not_active": true,
	"billing_hard_limit_reached": true, "credit_balance_too_low": true}

// ModelUnavailableCode reports provider codes that mean the model itself is
// retired or unknown, so another model in the chain may still work.
func ModelUnavailableCode(code string) bool {
	switch strings.ToLower(code) {
	case "model_not_found", "not_found", "not_found_error", "model_not_available":
		return true
	}
	return false
}

func (c Client) Post(ctx context.Context, path string, request, response any) error {
	payload, err := json.Marshal(request)
	if err != nil {
		return &ext.ProviderError{Provider: c.Provider, NeverSent: true, Err: errors.New("invalid provider request JSON")}
	}
	if err := ValidateBaseURL(c.BaseURL); err != nil {
		return &ext.ProviderError{Provider: c.Provider, NeverSent: true, Err: err}
	}
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+path, bytes.NewReader(payload))
	if err != nil {
		return &ext.ProviderError{Provider: c.Provider, NeverSent: true, Err: errors.New("invalid provider request URL")}
	}
	for name, values := range c.Headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	client := http.Client{Transport: directTransport}
	if c.HTTP != nil {
		client = *c.HTTP
		if client.Transport == nil {
			client.Transport = directTransport
		}
	}
	// Credentials stay on the selected endpoint, including on redirects that
	// would otherwise inherit provider-specific API-key headers.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Do(req)
	if err != nil {
		_, tracedTransport := client.Transport.(*http.Transport)
		var cause error
		retryable := true
		switch {
		case errors.Is(err, context.Canceled):
			cause, retryable = context.Canceled, false
		case errors.Is(err, context.DeadlineExceeded):
			cause = context.DeadlineExceeded
		default:
			label, blocked := classifyTransport(err)
			cause = &Detail{Label: label, msg: "HTTP transport failed", cause: err}
			retryable = !blocked
		}
		return &ext.ProviderError{Provider: c.Provider, Retryable: retryable,
			NeverSent: tracedTransport && !connected.Load(), Err: cause}
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		d := &Detail{Code: errorCode(body), RetryAfter: retryAfterOf(res.Header, body), msg: "provider rejected HTTP request"}
		retryable := res.StatusCode == 408 || res.StatusCode == 429 || res.StatusCode >= 500
		if billingCodes[strings.ToLower(d.Code)] {
			retryable = false
		}
		return &ext.ProviderError{Provider: c.Provider, Status: res.StatusCode, Retryable: retryable, Err: d}
	}
	const maxBody = 32 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		// A read failure or timeout mid-body may succeed on retry.
		return &ext.ProviderError{Provider: c.Provider, Status: res.StatusCode, Retryable: true,
			Err: &Detail{Label: "read", msg: "invalid provider response", cause: err}}
	}
	if len(data) > maxBody {
		return &ext.ProviderError{Provider: c.Provider, Status: res.StatusCode,
			Err: &Detail{Label: "oversize", msg: "invalid provider response"}}
	}
	if err := json.Unmarshal(data, response); err != nil {
		// A deterministic format mismatch must not be retried and billed again.
		return &ext.ProviderError{Provider: c.Provider, Status: res.StatusCode,
			Err: &Detail{Label: "decode:" + strings.TrimPrefix(fmt.Sprintf("%T", err), "*json."), msg: "invalid provider response", cause: err}}
	}
	return nil
}

func Timeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		d = 3 * time.Minute
	}
	return context.WithTimeout(ctx, d)
}

func Bearer(key string) http.Header {
	h := make(http.Header)
	if key != "" {
		h.Set("Authorization", "Bearer "+key)
	}
	return h
}

func Model(models []string, provider string) (string, error) {
	if len(models) == 1 {
		model := strings.TrimPrefix(models[0], provider+"/")
		if model != "" {
			return model, nil
		}
	}
	return "", &ext.ProviderError{Provider: provider, NeverSent: true, Err: errors.New("exactly one model is required")}
}

func System(req ext.ModelRequest) string {
	if req.SystemStatic == "" || req.SystemDynamic == "" {
		return req.SystemStatic + req.SystemDynamic
	}
	return req.SystemStatic + "\n\n" + req.SystemDynamic
}

func SortedTools(tools []core.ToolDef) []core.ToolDef {
	ordered := slices.Clone(tools)
	slices.SortFunc(ordered, func(a, b core.ToolDef) int { return strings.Compare(a.Name, b.Name) })
	return ordered
}

func Schema(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return raw
}

// Args keeps even malformed or partial arguments JSON-serializable. The
// caller marks the response truncated so the loop will reject execution.
func Args(raw string) (json.RawMessage, bool) {
	if json.Valid([]byte(raw)) {
		return json.RawMessage(raw), true
	}
	wrapped, _ := json.Marshal(map[string]string{"invalid_arguments": raw})
	return wrapped, false
}

var wirePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,63}$`)

type Names struct {
	toWire, fromWire map[string]string
}

// ToolNames builds a deterministic one-to-one mapping for definitions and
// replayed calls. Reserving valid names first also handles hash collisions.
func ToolNames(req ext.ModelRequest) Names {
	names := make(map[string]bool)
	for _, tool := range req.Tools {
		names[tool.Name] = true
	}
	for _, msg := range req.Messages {
		for _, p := range msg.Parts {
			if p.ToolCall != nil {
				names[p.ToolCall.Name] = true
			}
			if p.ToolResult != nil {
				names[p.ToolResult.Name] = true
			}
		}
	}
	n := Names{toWire: make(map[string]string), fromWire: make(map[string]string)}
	var encoded []string
	for name := range names {
		if wirePattern.MatchString(name) {
			n.add(name, name)
		} else {
			encoded = append(encoded, name)
		}
	}
	slices.Sort(encoded)
	for _, name := range encoded {
		for attempt := 0; ; attempt++ {
			hash := sha256.Sum256(fmt.Appendf(nil, "%d:%s", attempt, name))
			wire := fmt.Sprintf("t_%x", hash[:31])
			if _, exists := n.fromWire[wire]; !exists {
				n.add(name, wire)
				break
			}
		}
	}
	return n
}

func (n Names) add(original, wire string) {
	n.toWire[original] = wire
	n.fromWire[wire] = original
}

func (n Names) Wire(name string) string { return n.toWire[name] }

func (n Names) Original(wire string) (string, bool) {
	name, ok := n.fromWire[wire]
	if !ok {
		return wire, false
	}
	return name, true
}

func Signature(provider, value string) []byte { return []byte(provider + ":" + value) }

func ReadSignature(provider string, part core.Part) (string, bool) {
	value, ok := strings.CutPrefix(string(part.Signature), provider+":")
	if !ok || value == "" {
		return "", false
	}
	return value, true
}

func Usage(input, cached, output, thinking int) core.Usage {
	return core.Usage{InputTokens: input, CachedTokens: cached, OutputTokens: output, ThinkingTokens: thinking}
}
