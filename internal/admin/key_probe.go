package admin

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/gateway/anthropic"
	"github.com/lukatedev/whosqu-agents/internal/gateway/gemini"
	"github.com/lukatedev/whosqu-agents/internal/gateway/openai"
	"github.com/lukatedev/whosqu-agents/internal/gateway/opencodego"
	"github.com/lukatedev/whosqu-agents/internal/tools/safehttp"
)

// ProviderKeyVerifier uses a read-only probe against fixed provider endpoints.
// It never forwards credentials to a redirect target or returns a response body.
func ProviderKeyVerifier() KeyVerifier {
	client := safehttp.NewClient(10 * time.Second)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return providerKeyVerifier(client)
}

func providerKeyVerifier(client *http.Client) KeyVerifier {
	return func(ctx context.Context, provider, key string) error {
		var endpoint, header string
		switch strings.ToLower(strings.TrimSpace(provider)) {
		case "gemini":
			endpoint, header = gemini.BaseURL, "X-Goog-Api-Key"
		case "anthropic":
			endpoint, header = anthropic.BaseURL, "X-Api-Key"
		case "openai":
			endpoint, header = openai.BaseURL, "Authorization"
		case "opencode-go":
			endpoint, header = opencodego.BaseURL, "Authorization"
		default:
			return fmt.Errorf("unsupported provider")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/models", nil)
		if err != nil {
			return err
		}
		if header == "Authorization" {
			key = "Bearer " + key
		}
		req.Header.Set(header, key)
		if header == "X-Api-Key" {
			req.Header.Set("Anthropic-Version", "2023-06-01")
		}
		res, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("provider probe request failed")
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return fmt.Errorf("provider probe returned HTTP %d", res.StatusCode)
		}
		return nil
	}
}
