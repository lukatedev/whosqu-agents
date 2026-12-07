package ext_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

func TestVerdictZeroValueFailsClosed(t *testing.T) {
	var v ext.Verdict
	if v.Decision != core.Deny || v.Decision.Allowed() {
		t.Fatalf("zero Verdict = %+v, want Decision=Deny", v)
	}
}

func TestEventCloneIsolatesMutableFields(t *testing.T) {
	orig := ext.Event{
		Stage:   ext.StagePreTool,
		Profile: core.Profile{ID: "p1", TenantID: "t1", Kind: core.ProfileOwner, Tools: []string{"a"}},
		Inbound: &core.InboundMessage{
			SenderAliases: []string{"alias1"},
			Attachments:   []core.Attachment{{Ref: "r1"}},
			Vote:          &core.PollVote{PollMessageID: "pm1", Selected: []string{"opt1"}},
		},
		ModelReq: &ext.ModelRequest{
			Models: []string{"gemini/flash"},
			Tools:  []core.ToolDef{{Name: "t1", Schema: json.RawMessage(`{"type":"object"}`)}},
			Messages: []core.Message{
				{
					Role: core.RoleAssistant,
					Parts: []core.Part{
						{
							ToolCall:  &core.ToolCall{ID: "c1", Name: "t1", Args: json.RawMessage(`{"k":"v"}`)},
							Signature: []byte("gemini:sig"),
						},
					},
				},
			},
		},
		ModelRes: &ext.ModelResponse{
			Sources: []ext.Source{{URL: "https://example.test"}},
		},
		ToolCall: &core.ToolCall{ID: "c1", Name: "t1", Args: json.RawMessage(`{"x":1}`)},
		Outbound: &core.OutboundMessage{
			Attachments: []core.Attachment{{Ref: "a1"}},
			Poll:        &core.Poll{Question: "q", Options: []string{"yes"}},
			Template:    &core.Template{Name: "tpl", Parameters: []string{"p1"}},
		},
	}

	cloned := orig.Clone()
	cloned.Profile.Tools[0] = "mutated"
	cloned.Inbound.SenderAliases[0] = "mutated"
	cloned.Inbound.Vote.Selected[0] = "mutated"
	cloned.ModelReq.Models[0] = "mutated"
	cloned.ModelReq.Tools[0].Schema[0] = '['
	cloned.ModelReq.Messages[0].Parts[0].ToolCall.Args[0] = '['
	cloned.ModelReq.Messages[0].Parts[0].Signature[0] = 'X'
	cloned.ModelRes.Sources[0].URL = "https://mutated.test"
	cloned.ToolCall.Args[0] = '['
	cloned.Outbound.Poll.Options[0] = "no"
	cloned.Outbound.Template.Parameters[0] = "mutated"

	if orig.Profile.Tools[0] != "a" {
		t.Fatalf("Profile.Tools mutated")
	}
	if orig.Inbound.SenderAliases[0] != "alias1" || orig.Inbound.Vote.Selected[0] != "opt1" {
		t.Fatalf("Inbound mutated")
	}
	if orig.ModelReq.Models[0] != "gemini/flash" || string(orig.ModelReq.Tools[0].Schema) != `{"type":"object"}` {
		t.Fatalf("ModelReq mutated")
	}
	if string(orig.ModelReq.Messages[0].Parts[0].ToolCall.Args) != `{"k":"v"}` || string(orig.ModelReq.Messages[0].Parts[0].Signature) != "gemini:sig" {
		t.Fatalf("ModelReq.Messages mutated")
	}
	if orig.ModelRes.Sources[0].URL != "https://example.test" {
		t.Fatalf("ModelRes.Sources mutated")
	}
	if string(orig.ToolCall.Args) != `{"x":1}` {
		t.Fatalf("ToolCall.Args mutated")
	}
	if orig.Outbound.Poll.Options[0] != "yes" || orig.Outbound.Template.Parameters[0] != "p1" {
		t.Fatalf("Outbound mutated")
	}
}

func TestProviderErrorUnwrap(t *testing.T) {
	sentinel := errors.New("dial tcp: refused")
	pe := &ext.ProviderError{
		Provider:  "gemini",
		Retryable: true,
		NeverSent: true,
		Err:       sentinel,
	}
	if !errors.Is(pe, sentinel) {
		t.Fatalf("ProviderError should unwrap underlying error")
	}
	if pe.Error() == "" {
		t.Fatalf("ProviderError.Error() must be non-empty")
	}
}

type richBrandStub struct{}

func (richBrandStub) BrandName() string           { return "stub" }
func (richBrandStub) DefaultNotice(string) string { return "notice" }
func (richBrandStub) PanelTheme() ext.Theme       { return ext.Theme{AccentColor: "#4338ca"} }
func (richBrandStub) RichPanelTheme() ext.RichTheme {
	return ext.RichTheme{AccentColor: "#4338ca", SecondaryAccentColor: "#fbbf24", LogoSVG: "<svg></svg>"}
}

func TestRichBrandingProviderOptional(t *testing.T) {
	var b ext.BrandingProvider = richBrandStub{}
	rb, ok := b.(ext.RichBrandingProvider)
	if !ok {
		t.Fatal("expected richBrandStub to satisfy ext.RichBrandingProvider")
	}
	rt := rb.RichPanelTheme()
	if rt.AccentColor != "#4338ca" || rt.SecondaryAccentColor != "#fbbf24" || rt.LogoSVG == "" {
		t.Fatalf("unexpected RichPanelTheme: %+v", rt)
	}
}
