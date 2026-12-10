package safehttp

import (
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"
)

func TestEgress_RedirectToUnlistedHostRefused(t *testing.T) {
	allow := &Allowlist{Hosts: []string{"api.example.com", "*.cdn.example.com"}}
	c := NewClientWithAllowlist(time.Second, allow)
	defer c.CloseIdleConnections()
	mk := func(raw string) *http.Request {
		u, _ := url.Parse(raw)
		return &http.Request{URL: u, Header: http.Header{}}
	}
	via := []*http.Request{mk("https://api.example.com/start")}
	cases := []struct {
		url  string
		want error
	}{
		{"https://api.example.com/next", nil},
		{"https://img.cdn.example.com/x", nil},
		{"https://evil.example.org/x", ErrHostNotAllowed},
		{"https://cdn.example.com/x", ErrHostNotAllowed}, // wildcard needs a subdomain
		{"https://api.example.com:8443/x", ErrPortNotAllowed},
		{"https://169.254.169.254/latest", ErrPrivateAddress},
	}
	for _, tc := range cases {
		err := c.CheckRedirect(mk(tc.url), via)
		if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
			t.Errorf("%s: got %v want %v", tc.url, err, tc.want)
		}
	}
	if NewClient(time.Second).CheckRedirect(mk("https://evil.example.org/x"), via) != nil {
		t.Error("plain client must keep unrestricted redirects")
	}
}
