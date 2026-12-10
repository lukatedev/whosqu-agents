package admin

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/gateway"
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
		req, err := gateway.NewProviderKeyProbe(ctx, strings.ToLower(strings.TrimSpace(provider)), key)
		if err != nil {
			return err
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
