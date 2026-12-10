package safehttp

import (
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// Errors returned by Allowlist.Check.
var (
	ErrHostNotAllowed = errors.New("safehttp: host is not in the allowlist")
	ErrPortNotAllowed = errors.New("safehttp: port is not in the allowlist")
	ErrPrivateAddress = errors.New("safehttp: literal private, loopback, link-local or metadata address")
)

// Allowlist restricts URLs to exact hosts or "*.suffix" hosts and to a set of ports.
// An empty Hosts list allows no host; an empty Ports list allows only 443.
type Allowlist struct {
	Hosts []string
	Ports []int
}

var specialUse = mustPrefixes(
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/4", "240.0.0.0/4",
	"::/128", "::1/128", "fc00::/7", "fe80::/10", "ff00::/8",
)

func mustPrefixes(s ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(s))
	for i, p := range s {
		out[i] = netip.MustParsePrefix(p)
	}
	return out
}

// IsSpecialUseIP reports whether a is private, loopback, link-local, metadata (169.254.0.0/16),
// carrier-grade NAT, unique-local, multicast or otherwise unroutable. IPv4-mapped IPv6 is unmapped.
func IsSpecialUseIP(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	for _, p := range specialUse {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// Port returns the explicit or scheme-default port of u.
func Port(u *url.URL) int {
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			return -1
		}
		return n
	}
	if u.Scheme == "http" {
		return 80
	}
	return 443
}

// Check validates u against the allowlist. Literal special-use IPs are always refused,
// even when listed.
func (a Allowlist) Check(u *url.URL) error {
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return ErrHostNotAllowed
	}
	if addr, err := netip.ParseAddr(host); err == nil && IsSpecialUseIP(addr) {
		return ErrPrivateAddress
	}
	if !a.hostAllowed(host) {
		return ErrHostNotAllowed
	}
	ports := a.Ports
	if len(ports) == 0 {
		ports = []int{443}
	}
	p := Port(u)
	for _, ok := range ports {
		if ok == p {
			return nil
		}
	}
	return ErrPortNotAllowed
}

func (a Allowlist) hostAllowed(host string) bool {
	for _, h := range a.Hosts {
		h = strings.ToLower(h)
		if suffix, ok := strings.CutPrefix(h, "*."); ok {
			if suffix != "" && strings.HasSuffix(host, "."+suffix) {
				return true
			}
			continue
		}
		if h == host {
			return true
		}
	}
	return false
}

func checkRedirect(allow *Allowlist, inner func(*http.Request, []*http.Request) error) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if err := inner(req, via); err != nil {
			return err
		}
		if allow != nil {
			return allow.Check(req.URL)
		}
		return nil
	}
}
