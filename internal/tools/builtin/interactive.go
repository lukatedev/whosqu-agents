package builtin

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/internal/tools/safehttp"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type sendOptionsArgs struct {
	Kind       string                    `json:"kind"`
	Header     string                    `json:"header"`
	Body       string                    `json:"body"`
	Footer     string                    `json:"footer"`
	Buttons    []core.InteractiveButton  `json:"buttons"`
	ButtonText string                    `json:"button_text"`
	Sections   []core.InteractiveSection `json:"sections"`
	URL        string                    `json:"url"`
}

// sendOptionsTool lets the model offer interactive choices (reply buttons,
// list menus, or an allowlisted HTTPS CTA URL button) to the current conversation.
// Channels without native support fall back to plain numbered text.
func sendOptionsTool(d Deps) core.Tool {
	o := d.Outbound
	ctaAllow := safehttp.Allowlist{Hosts: append([]string(nil), o.CTADomains...)}
	t := tool{def: core.ToolDef{
		Name: "send_options", Permission: "send_options", Effect: core.EffectWriteSensitive, MinTrust: core.TrustCustomer,
		Description: "Send interactive choices to the person in this conversation: reply buttons (up to 3, title at most 20 characters), " +
			"a list menu (up to 10 rows across sections), or an HTTPS CTA URL button (only domains in the agent allowlist). " +
			"Channels without native buttons receive a numbered text list.",
		Schema: object([]string{"kind", "body"}, map[string]any{
			"kind":        str("Interactive type: buttons, list, or cta_url", channels.InteractiveButtons, channels.InteractiveList, channels.InteractiveCTAURL),
			"header":      str("Optional short header (at most 60 characters)"),
			"body":        str("Message body explaining the choices (at most 1024 characters)"),
			"footer":      str("Optional short footer (at most 60 characters)"),
			"button_text": str("Label for the list trigger button or CTA button (at most 20 characters)"),
			"url":         str("HTTPS URL for cta_url (must be in the agent's configured CTA domain allowlist)"),
			"buttons": map[string]any{
				"type":        "array",
				"description": "Reply buttons (1 to 3) when kind is buttons",
				"minItems":    1,
				"maxItems":    channels.MaxInteractiveButtons,
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"id", "title"},
					"properties": map[string]any{
						"id":    str("Stable option identifier returned when tapped"),
						"title": str("Button label, at most 20 characters"),
					},
				},
			},
			"sections": map[string]any{
				"type":        "array",
				"description": "List sections (total 1 to 10 rows) when kind is list",
				"minItems":    1,
				"maxItems":    channels.MaxInteractiveListSections,
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"rows"},
					"properties": map[string]any{
						"title": str("Section title (at most 24 characters)"),
						"rows": map[string]any{
							"type":     "array",
							"minItems": 1,
							"maxItems": channels.MaxInteractiveListRows,
							"items": map[string]any{
								"type":                 "object",
								"additionalProperties": false,
								"required":             []string{"id", "title"},
								"properties": map[string]any{
									"id":          str("Stable row identifier returned when selected"),
									"title":       str("Row title, at most 24 characters"),
									"description": str("Optional row description, at most 72 characters"),
								},
							},
						},
					},
				},
			},
		}),
	}}
	t.run = func(ctx context.Context, inv core.Invocation) (answer, error) {
		var a sendOptionsArgs
		if err := decode(inv.Args, &a); err != nil {
			return answer{}, err
		}
		iv := &core.Interactive{
			Kind:       strings.TrimSpace(a.Kind),
			Header:     strings.TrimSpace(a.Header),
			Body:       strings.TrimSpace(a.Body),
			Footer:     strings.TrimSpace(a.Footer),
			Buttons:    a.Buttons,
			ButtonText: strings.TrimSpace(a.ButtonText),
			Sections:   a.Sections,
			URL:        strings.TrimSpace(a.URL),
		}
		if err := channels.ValidateInteractive(iv); err != nil {
			return answer{}, fmt.Errorf("%w: %v", errInput, err)
		}
		if iv.Kind == channels.InteractiveCTAURL {
			if len(ctaAllow.Hosts) == 0 {
				return answer{}, fmt.Errorf("%w: CTA URLs are disabled (no allowlisted domains configured)", errInput)
			}
			u, err := channels.ParseCTAURL(iv.URL)
			if err != nil {
				return answer{}, fmt.Errorf("%w: %v", errInput, err)
			}
			if p := u.Port(); p != "" && p != "443" {
				return answer{}, fmt.Errorf("%w: CTA URL port is not allowed", errInput)
			}
			if err := ctaAllow.Check(u); err != nil {
				return answer{}, fmt.Errorf("%w: CTA URL host is not in the configured allowlist", errInput)
			}
		}
		if DryRun(ctx) {
			return ok("Dry run: interactive options would be sent to the customer.")
		}
		key := inv.IdempotencyKey
		if key == "" {
			key = rand.Text()
		}
		msg := core.OutboundMessage{
			IdempotencyKey: "send_options:" + key,
			Interactive:    iv,
		}
		if err := queueToConversation(ctx, d, inv.Identity, &msg, o.Send); err != nil {
			return answer{}, err
		}
		return ok("queued")
	}
	return t
}
