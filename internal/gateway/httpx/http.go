// Package httpx handles common JSON transport and wire normalization.
package httpx

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

var directTransport = &http.Transport{
	DialContext:       (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	ForceAttemptHTTP2: true, MaxIdleConns: 64, MaxIdleConnsPerHost: 8,
	IdleConnTimeout: 60 * time.Second, TLSHandshakeTimeout: 15 * time.Second,
}

type Client struct {
	Provider string
	BaseURL  string
	Headers  http.Header
	HTTP     *http.Client // Optional transport for integration tests or operator wiring.
}

func ValidateBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return errors.New("invalid provider base URL")
	}
	return nil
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
		cause := errors.New("HTTP transport failed")
		if errors.Is(err, context.Canceled) {
			cause = context.Canceled
		} else if errors.Is(err, context.DeadlineExceeded) {
			cause = context.DeadlineExceeded
		}
		return &ext.ProviderError{Provider: c.Provider, Retryable: !errors.Is(cause, context.Canceled),
			NeverSent: tracedTransport && !connected.Load(), Err: cause}
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return &ext.ProviderError{Provider: c.Provider, Status: res.StatusCode,
			Retryable: res.StatusCode == 408 || res.StatusCode == 429 || res.StatusCode >= 500,
			Err:       errors.New("provider rejected HTTP request")}
	}
	const maxBody = 32 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil || len(data) > maxBody || json.Unmarshal(data, response) != nil {
		return &ext.ProviderError{Provider: c.Provider, Status: res.StatusCode, Retryable: true, Err: errors.New("invalid provider response")}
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
