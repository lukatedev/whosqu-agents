package cloudapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// OptIn is the single check point of business-initiated messages: a template
// goes out only when it reports a recorded opt-in of the recipient. db is the
// borrowed agent database. Without an OptIn every template is refused.
type OptIn interface {
	TemplateOptIn(ctx context.Context, db *sql.DB, q OptInQuery) (bool, error)
}

// OptInQuery identifies the business number and the recipient.
type OptInQuery struct {
	Tenant        core.TenantID
	Account       string
	PhoneNumberID string
	ChatID        string
}

const (
	maxTemplateParams = 100
	maxParamRunes     = 1024
)

var (
	templateName = regexp.MustCompile(`^[a-z0-9_]{1,512}$`)
	templateLang = regexp.MustCompile(`^[a-z]{2,3}(_[A-Z]{2})?$`)
	// ErrInvalidTemplate is a template request the API would refuse.
	ErrInvalidTemplate = errors.New("cloudapi: invalid template")
)

// CheckTemplate validates a template request the way Send does, without any I/O,
// so that callers (admin API, CLI) can refuse an invalid template before they
// enqueue it. The error wraps ErrInvalidTemplate.
func CheckTemplate(t core.Template) error { return checkTemplate(t) }

func checkTemplate(t core.Template) error {
	if !templateName.MatchString(t.Name) {
		return fmt.Errorf("%w: the name must be lowercase letters, digits and underscores", ErrInvalidTemplate)
	}
	if !templateLang.MatchString(t.Language) {
		return fmt.Errorf("%w: the language must be a locale code such as es_CO", ErrInvalidTemplate)
	}
	if len(t.Parameters) > maxTemplateParams {
		return fmt.Errorf("%w: at most %d body parameters", ErrInvalidTemplate, maxTemplateParams)
	}
	for _, v := range t.Parameters {
		// Meta refuses parameters with new lines, tabs or more than 4 spaces in a row.
		if strings.TrimSpace(v) == "" || utf8.RuneCountInString(v) > maxParamRunes ||
			strings.ContainsAny(v, "\n\t") || strings.Contains(v, "     ") {
			return fmt.Errorf("%w: a body parameter must have 1 to %d characters, no new lines, tabs or 5 spaces in a row",
				ErrInvalidTemplate, maxParamRunes)
		}
	}
	return nil
}

func (c *Channel) sendTemplate(ctx context.Context, msg core.OutboundMessage) (string, error) {
	t := *msg.Template
	if msg.Text != "" || len(msg.Attachments) > 0 {
		return "", errors.Join(channels.ErrPermanent, errors.New("cloudapi: a template carries no text or attachments"))
	}
	if err := checkTemplate(t); err != nil {
		return "", errors.Join(channels.ErrPermanent, err)
	}
	if err := c.checkOptIn(ctx, msg.ChatID); err != nil {
		return "", err
	}
	tmpl := map[string]any{"name": t.Name, "language": map[string]string{"code": t.Language}}
	if len(t.Parameters) > 0 {
		params := make([]map[string]string, len(t.Parameters))
		for i, v := range t.Parameters {
			params[i] = map[string]string{"type": "text", "text": v}
		}
		tmpl["components"] = []map[string]any{{"type": "body", "parameters": params}}
	}
	payload := c.baseOutbound(msg.ChatID)
	payload["type"] = "template"
	payload["template"] = tmpl
	return c.postMessage(ctx, msg.ChatID, payload, kindTemplate)
}

// checkOptIn fails closed: no hook, an error or no opt-in refuses the template.
func (c *Channel) checkOptIn(ctx context.Context, chatID string) error {
	reason := "template refused: no opt-in check is wired (see cloudapi.OptIn)"
	if c.optIn != nil {
		db, release, err := c.openAgentDB(ctx)
		ok := false
		if err == nil {
			ok, err = c.optIn.TemplateOptIn(ctx, db, OptInQuery{Tenant: c.tenant, Account: c.account,
				PhoneNumberID: c.phoneNumberID, ChatID: chatID})
			release()
		}
		switch {
		case err != nil:
			reason = "template refused: the opt-in check failed"
		case ok:
			c.audit(ctx, "cloudapi_template", "allow", "template allowed: recorded opt-in")
			return nil
		default:
			reason = "template refused: the recipient has no recorded opt-in"
		}
	}
	c.audit(ctx, "cloudapi_template", "deny", reason)
	return errors.Join(channels.ErrPermanent, errors.New("cloudapi: "+reason))
}
