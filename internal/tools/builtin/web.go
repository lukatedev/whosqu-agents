package builtin

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"code.dny.dev/ssrf"
	"github.com/lukatedev/whosqu-agents/internal/tools/safehttp"
	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

const (
	maxBody      = 2 << 20
	maxText      = 24_000
	maxRedirects = 5
	maxURL       = 2000
)

// errWeb marks failures the model can react to.
var errWeb = errors.New("web_fetch")

// Fetcher downloads public web pages without reaching private networks.
type Fetcher struct{ client *http.Client }

// NewFetcher returns a fetcher. Every connection, including those after a
// redirect, is checked against the address actually being dialled, so a name
// that resolves to a private, loopback, link-local or metadata address is refused
// and cannot be rebound afterwards. Only ports 80 and 443 are allowed.
func NewFetcher() *Fetcher { return &Fetcher{client: safehttp.NewClient(20 * time.Second)} }

// Page is a downloaded document as text. Its content is untrusted.
type Page struct {
	URL       string `json:"url"`
	Title     string `json:"title,omitempty"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitempty"`
}

// Fetch downloads one page.
func (f *Fetcher) Fetch(ctx context.Context, address string) (Page, error) {
	u, err := safehttp.ValidateURL(strings.TrimSpace(address))
	if err != nil || len(address) > maxURL {
		return Page{}, fmt.Errorf("%w: not a valid public address", errWeb)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Page{}, fmt.Errorf("%w: not a valid address", errWeb)
	}
	req.Header.Set("User-Agent", "whosqu-agent")
	req.Header.Set("Accept", "text/html, text/plain, application/json;q=0.9")
	res, err := f.client.Do(req)
	if err != nil {
		if errors.Is(err, ssrf.ErrProhibitedIP) || errors.Is(err, ssrf.ErrProhibitedPort) || errors.Is(err, ssrf.ErrProhibitedNetwork) {
			return Page{}, fmt.Errorf("%w: that destination is blocked", errWeb)
		}
		if ctx.Err() != nil {
			return Page{}, ctx.Err()
		}
		class := fetchClass(err)
		slog.Warn("web_fetch: request failed", "host", u.Hostname(), "class", class, "err", errors.Unwrap(err))
		return Page{}, fmt.Errorf("%w: the request failed (%s)", errWeb, class)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return Page{}, fmt.Errorf("%w: the server answered %d", errWeb, res.StatusCode)
	}
	kind, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	textual := strings.HasPrefix(kind, "text/") || kind == "application/json" || kind == "application/xhtml+xml" ||
		kind == "application/xml" || strings.HasSuffix(kind, "+json") || strings.HasSuffix(kind, "+xml")
	if !textual {
		return Page{}, fmt.Errorf("%w: only text content can be read", errWeb)
	}
	r, err := charset.NewReader(io.LimitReader(res.Body, maxBody), res.Header.Get("Content-Type"))
	if err != nil {
		return Page{}, fmt.Errorf("%w: unreadable content", errWeb)
	}
	body, err := io.ReadAll(io.LimitReader(r, maxBody+1))
	if err != nil {
		if ctx.Err() != nil {
			return Page{}, ctx.Err()
		}
		class := fetchClass(err)
		slog.Warn("web_fetch: download failed", "host", u.Hostname(), "class", class, "err", err)
		return Page{}, fmt.Errorf("%w: the download failed (%s)", errWeb, class)
	}
	p := Page{URL: res.Request.URL.String(), Truncated: len(body) >= maxBody, Text: strings.ToValidUTF8(string(body), "")}
	if kind == "text/html" || kind == "application/xhtml+xml" {
		p.Title, p.Text = htmlText(p.Text)
	}
	if len(p.Text) > maxText {
		n := maxText
		for n > 0 && !utf8.RuneStart(p.Text[n]) {
			n--
		}
		p.Text, p.Truncated = p.Text[:n], true
	}
	return p, nil
}

// fetchClass gives the model and the logs a coarse cause, never the URL.
func fetchClass(err error) string {
	var dns *net.DNSError
	var op *net.OpError
	var tlsErr *tls.CertificateVerificationError
	switch {
	case errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err):
		return "timeout"
	case errors.As(err, &dns):
		return "dns"
	case errors.As(err, &tlsErr):
		return "tls"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "reset"
	case errors.As(err, &op):
		return "network"
	default:
		return "unknown"
	}
}

// htmlText returns the title and the visible text of a page.
func htmlText(s string) (title, text string) {
	z := html.NewTokenizer(strings.NewReader(s))
	var b strings.Builder
	hidden, inTitle := 0, false
	for {
		switch kind := z.Next(); kind {
		case html.ErrorToken:
			var lines []string
			for _, l := range strings.Split(b.String(), "\n") {
				if l = strings.Join(strings.Fields(l), " "); l != "" {
					lines = append(lines, l)
				}
			}
			return strings.TrimSpace(title), strings.Join(lines, "\n")
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			name, _ := z.TagName()
			switch string(name) {
			case "script", "style", "noscript", "template", "svg":
				if kind == html.StartTagToken {
					hidden++
				} else if kind == html.EndTagToken && hidden > 0 {
					hidden--
				}
			case "title":
				inTitle = kind == html.StartTagToken
			case "p", "br", "div", "h1", "h2", "h3", "h4", "li", "tr", "section", "article":
				b.WriteByte('\n')
			default:
				b.WriteByte(' ')
			}
		case html.TextToken:
			switch {
			case inTitle:
				title += string(z.Text())
			case hidden == 0:
				b.Write(z.Text())
			}
		}
	}
}
