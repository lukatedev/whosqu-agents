package safehttp

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"code.dny.dev/ssrf"
)

const maxURLBytes = 4096

// ValidateURL accepts only credential-free HTTP(S) URLs.
func ValidateURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || len(raw) > maxURLBytes || u.Hostname() == "" || u.User != nil ||
		(u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" {
		return nil, errors.New("only HTTP and HTTPS URLs without credentials are allowed")
	}
	return u, nil
}

// NewClient connects directly and validates each resolved address at the socket
// before connecting. Redirects are bounded and use the same guarded transport.
func NewClient(timeout time.Duration) *http.Client { return NewClientWithAllowlist(timeout, nil) }

// NewClientWithAllowlist is NewClient plus, when allow is non-nil, a host and port check on
// every redirect hop. The post-DNS dial guard still applies to every connection.
func NewClientWithAllowlist(timeout time.Duration, allow *Allowlist) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: ssrf.New().Safe}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:            dialer.DialContext,
			TLSHandshakeTimeout:    10 * time.Second,
			ResponseHeaderTimeout:  15 * time.Second,
			IdleConnTimeout:        30 * time.Second,
			MaxIdleConns:           16,
			MaxResponseHeaderBytes: 64 << 10,
		},
		CheckRedirect: checkRedirect(allow, func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			req.Header.Del("Referer")
			_, err := ValidateURL(req.URL.String())
			return err
		}),
	}
}
