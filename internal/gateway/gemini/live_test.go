//go:build live

package gemini

import (
	"flag"
	"testing"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

var liveBase = flag.String("gemini-live-base", "", "Gemini v1beta endpoint through an authenticated relay")
var liveModel = flag.String("gemini-live-model", "gemini-2.5-flash", "Gemini live generation model")

func TestGeminiHTTP_Live(t *testing.T) {
	// P2 live Gemini variant. The relay supplies authentication, so the
	// test process never needs a key or access to local credential files.
	if *liveBase == "" {
		t.Skip("authenticated Gemini relay was not supplied")
	}
	client := New(*liveBase, "", nil)
	res, err := client.Generate(t.Context(), ext.ModelRequest{
		Models: []string{*liveModel}, MaxOutputTokens: 128, Thinking: "off",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Text: "Reply with the word hello."}}}},
	})
	if err != nil || res.Truncated || len(res.Message.Parts) == 0 {
		t.Fatalf("Gemini live generation: parts %d, truncated %v, error %v", len(res.Message.Parts), res.Truncated, err)
	}
	embedded, err := client.Embed(t.Context(), ext.EmbedRequest{
		Model: "gemini-embedding-001", Query: true, Texts: []string{"synthetic retrieval sample"},
	})
	if err != nil || embedded.Dim == 0 || len(embedded.Vectors) != 1 {
		t.Fatalf("Gemini live embedding: dimension %d, error %v", embedded.Dim, err)
	}
}
