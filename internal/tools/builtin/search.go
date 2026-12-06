package builtin

import (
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
	"unicode/utf8"
)

const (
	searchTimeout    = 5 * time.Second
	maxSearchBody    = 1 << 20
	maxSearchItems   = 5
	maxSearchTitle   = 300
	maxSearchURL     = 2000
	maxSearchSnippet = 1000
)

// SearXNG queries a trusted, operator-configured search service.
type SearXNG struct {
	endpoint *url.URL
	client   *http.Client
}

// NewSearXNG validates the base URL. An empty base disables private search.
func NewSearXNG(base string) (*SearXNG, error) {
	if base == "" {
		return nil, nil
	}
	u, err := url.Parse(base)
	invalid := errors.New("WHOSQU_SEARCH_URL must be an http or https base URL without credentials, query or fragment")
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(base, "#") || strings.HasSuffix(u.Host, ":") {
		return nil, invalid
	}
	if strings.HasPrefix(u.Host, "[") {
		if ip, err := netip.ParseAddr(u.Hostname()); err != nil || !ip.Is6() {
			return nil, invalid
		}
	} else if strings.ContainsAny(u.Hostname(), ":[]") {
		return nil, invalid
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return nil, invalid
		}
	}
	return &SearXNG{endpoint: u.JoinPath("search"), client: &http.Client{
		Timeout:   searchTimeout,
		Transport: &http.Transport{IdleConnTimeout: 30 * time.Second},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Host != u.Host || req.URL.Scheme != u.Scheme || req.URL.User != nil || len(via) >= maxRedirects {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}}, nil
}

type searchItem struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Content string `json:"content"`
}

func (s *SearXNG) search(ctx context.Context, query string) ([]searchItem, error) {
	endpoint := *s.endpoint
	endpoint.RawQuery = url.Values{"q": {query}, "format": {"json"}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, err
	}
	res, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("searxng request failed: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("searxng answered status %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxSearchBody+1))
	if err != nil {
		return nil, fmt.Errorf("searxng body read failed: %w", err)
	}
	if len(body) > maxSearchBody {
		return nil, errors.New("searxng answer is too large")
	}
	var payload struct {
		Results []searchItem `json:"results"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("searxng answer is not valid JSON: %w", err)
	}
	items := make([]searchItem, 0, maxSearchItems)
	for _, item := range payload.Results {
		if strings.TrimSpace(item.URL) == "" || len(item.URL) > maxSearchURL {
			continue
		}
		item.Title = searchPrefix(item.Title, maxSearchTitle)
		item.Content = searchPrefix(item.Content, maxSearchSnippet)
		items = append(items, item)
		if len(items) == maxSearchItems {
			break
		}
	}
	return items, nil
}

func searchPrefix(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
