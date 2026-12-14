package builtin

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/lukatedev/whosqu-agents/internal/outbound"
	"github.com/lukatedev/whosqu-agents/internal/tools"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// Account is a connected channel account the agent may write through.
type Account struct{ Channel, Account string }

// Outbound enables send_message and send_file.
type Outbound struct {
	// Send runs the outbound hooks and queues a message.
	Send func(ctx context.Context, id core.Identity, msg core.OutboundMessage) error
	// Accounts are the channels send_message may use.
	Accounts []Account
	// Files declares where send_file reads from; nil or empty disables it.
	Files *outbound.Files
	// PerHour caps send_message in a rolling hour.
	PerHour int
	Audit   func(context.Context, core.Identity, core.Decision, string) error
	// Approval retrieves the sealed receipt for an approved invocation.
	Approval ext.ApprovalGate
	// CTADomains lists the HTTPS domains allowed in send_options CTA URL buttons.
	// Empty fails closed (no CTA URLs allowed).
	CTADomains []string
	Now        func() time.Time // default time.Now
}

var errOutbound = errors.New("not sent")

const maxProactiveText = 2000

func outboundTools(d Deps) []core.Tool {
	cloned := *d.Outbound
	cloned.Accounts = append([]Account(nil), cloned.Accounts...)
	cloned.CTADomains = append([]string(nil), cloned.CTADomains...)
	d.Outbound = &cloned
	o := d.Outbound
	if o.Now == nil {
		o.Now = time.Now
	}
	var out []core.Tool
	if d.DB != nil && o.Send != nil && o.Approval != nil && len(o.Accounts) > 0 && o.PerHour > 0 {
		out = append(out, sendMessageTool(d))
	}
	if o.Files.Enabled() {
		out = append(out, sendFileTool(d))
	}
	if d.DB != nil && o.Send != nil {
		out = append(out, sendOptionsTool(d))
	}
	return out
}

type sendMessageArgs struct {
	Chat    string `json:"chat"`
	Text    string `json:"text"`
	Channel string `json:"channel"`
	Account string `json:"account"`
}

// sendMessageTool writes to a person who never wrote to the agent. It is for
// admins, always needs a human approval of these exact arguments (recorded in
// the approvals table), is limited per hour and leaves a row and an audit event.
func sendMessageTool(d Deps) core.Tool {
	o := d.Outbound
	t := tool{def: core.ToolDef{
		Name: "send_message", Permission: "send_message", Effect: core.EffectExternal, MinTrust: core.TrustOwner, AlwaysApprove: true,
		Description: "Send a message to a person who has not written to this agent, for example a supplier. Only an admin can use it, " +
			"and a person must approve each message before it is sent. Use it only when the admin asked for it.",
		Schema: object([]string{"chat", "text"}, map[string]any{
			"chat":    str("Recipient: a phone number with country code, or the platform chat id"),
			"text":    str("The message, at most 2000 characters"),
			"channel": str("Channel type when the agent has several"),
			"account": str("Channel account when the agent has several"),
		}),
	}}
	t.run = func(ctx context.Context, inv core.Invocation) (answer, error) {
		var a sendMessageArgs
		if err := decode(inv.Args, &a); err != nil {
			return answer{}, err
		}
		id := inv.Identity
		if id.Origin != core.OriginDirect || !inv.Approved {
			return answer{}, core.ErrPermissionDenied
		}
		text := strings.TrimSpace(a.Text)
		if text == "" || len(text) > maxProactiveText {
			return answer{}, fmt.Errorf("%w: the text must have 1 to %d bytes", errOutbound, maxProactiveText)
		}
		acct, err := pickAccount(o.Accounts, a.Channel, a.Account)
		if err != nil {
			return answer{}, err
		}
		chat, err := recipient(acct.Channel, a.Chat)
		if err != nil {
			return answer{}, err
		}
		if inv.IdempotencyKey == "" {
			return answer{}, core.ErrInvalidArgs
		}
		key := inv.IdempotencyKey
		receipt, err := o.Approval.Require(ctx, inv, "send_message: approved direct message")
		if err != nil {
			return answer{}, err
		}
		if receipt.Profile() != id.Profile || receipt.Principal() != id.Principal || receipt.Turn() != id.Turn {
			return answer{}, core.ErrInvalidApproval
		}
		argsHash := sha256.Sum256(inv.Args)
		msg := core.SealApproved(core.OutboundMessage{
			TenantID: id.Tenant, IdempotencyKey: "send_message:" + key,
			Channel: acct.Channel, Account: acct.Account, ChatID: chat, Text: text,
		}, receipt, inv.CallID, hex.EncodeToString(argsHash[:]))
		if !msg.IsApproved() {
			return answer{}, core.ErrInvalidApproval
		}
		sum := sha256.Sum256([]byte(text))
		now := o.Now()
		hexSum := hex.EncodeToString(sum[:])
		// The count and the insert are one statement, so that two calls at the
		// same time cannot both take the last slot.
		res, err := d.DB.ExecContext(ctx, `INSERT INTO proactive_sends (id, created_at, profile_id, principal_id, channel, account, chat_id, text_sha)
			SELECT ?, ?, ?, ?, ?, ?, ?, ? WHERE (SELECT COUNT(*) FROM proactive_sends WHERE created_at >= ? AND state = 'queued') < ?
			ON CONFLICT (id) DO NOTHING`, key, now.UnixMilli(), string(id.Profile), string(id.Principal), acct.Channel, acct.Account, chat,
			hexSum, now.Add(-time.Hour).UnixMilli(), o.PerHour)
		if err != nil {
			return answer{}, fmt.Errorf("builtin: send_message: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return answer{}, fmt.Errorf("builtin: send_message: %w", err)
		}
		if n == 0 {
			var state, oldChat, oldSha string
			err := d.DB.QueryRowContext(ctx, "SELECT state, chat_id, text_sha FROM proactive_sends WHERE id = ?", key).Scan(&state, &oldChat, &oldSha)
			if errors.Is(err, sql.ErrNoRows) {
				o.record(ctx, id, core.Deny, "rate limit")
				return answer{}, fmt.Errorf("%w: the limit of %d messages per hour to new recipients is used up", errOutbound, o.PerHour)
			}
			if err != nil {
				return answer{}, fmt.Errorf("builtin: send_message: %w", err)
			}
			if oldChat != chat || oldSha != hexSum {
				return answer{}, fmt.Errorf("%w: this call id was already used for a different message", errOutbound)
			}
			var queued int
			if err := d.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM outbox WHERE idempotency_key = ?", "send_message:"+key).Scan(&queued); err != nil {
				return answer{}, fmt.Errorf("builtin: send_message: %w", err)
			}
			if state == "queued" && queued > 0 {
				return ok("this message was already queued")
			}
			// A refused row, or a row whose message never reached the outbox (the
			// process stopped between the two), is retried. A refused row takes a
			// slot again, under the same limit as a new message.
			if state != "queued" {
				res, err := d.DB.ExecContext(ctx, `UPDATE proactive_sends SET state = 'queued', created_at = ? WHERE id = ? AND state = 'refused'
					AND (SELECT COUNT(*) FROM proactive_sends WHERE created_at >= ? AND state = 'queued') < ?`,
					now.UnixMilli(), key, now.Add(-time.Hour).UnixMilli(), o.PerHour)
				if err != nil {
					return answer{}, fmt.Errorf("builtin: send_message: %w", err)
				}
				n, err := res.RowsAffected()
				if err != nil {
					return answer{}, fmt.Errorf("builtin: send_message: %w", err)
				}
				if n == 0 {
					o.record(ctx, id, core.Deny, "rate limit")
					return answer{}, fmt.Errorf("%w: the limit of %d messages per hour to new recipients is used up", errOutbound, o.PerHour)
				}
			}
		}
		err = o.Send(ctx, id, msg)
		if err != nil {
			if _, uerr := d.DB.ExecContext(context.WithoutCancel(ctx), "UPDATE proactive_sends SET state = 'refused' WHERE id = ?", key); uerr != nil {
				slog.Error("send_message: could not release the rate-limit slot of a refused message", "tenant", id.Tenant, "key", key, "err", uerr)
			}
			o.record(ctx, id, core.Deny, "refused by outbound policy")
			return answer{}, fmt.Errorf("%w: %w", errOutbound, err)
		}
		o.record(ctx, id, core.Allow, "approved message queued")
		return ok("queued")
	}
	return t
}

func (o *Outbound) record(ctx context.Context, id core.Identity, d core.Decision, reason string) {
	if o.Audit != nil {
		if err := o.Audit(context.WithoutCancel(ctx), id, d, reason); err != nil {
			slog.Error("send_message: audit write failed", "tenant", id.Tenant, "decision", d, "reason", reason, "err", err)
		}
	}
}

func pickAccount(accounts []Account, channel, account string) (Account, error) {
	var found []Account
	for _, a := range accounts {
		if (channel == "" || a.Channel == channel) && (account == "" || a.Account == account) {
			found = append(found, a)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return Account{}, fmt.Errorf("%w: no such channel account", errOutbound)
	}
	return Account{}, fmt.Errorf("%w: several channel accounts match; name the channel and the account", errOutbound)
}

// recipient normalises the chat of a new recipient. A bare phone number becomes
// a WhatsApp JID; anything with spaces or control characters is refused.
func recipient(channel, chat string) (string, error) {
	chat = strings.TrimPrefix(strings.TrimSpace(chat), "+")
	// Groups, broadcast lists, the status feed and channels are not people: this
	// tool is for one new recipient at a time.
	if lower := strings.ToLower(chat); strings.Contains(lower, "@g.us") || strings.Contains(lower, "@broadcast") || strings.Contains(lower, "@newsletter") ||
		strings.HasPrefix(lower, "status@") || strings.HasPrefix(lower, "-") {
		return "", fmt.Errorf("%w: groups, broadcast lists and status are not valid recipients", errOutbound)
	}
	if chat == "" || len(chat) > 100 || strings.ContainsFunc(chat, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return "", fmt.Errorf("%w: invalid recipient", errOutbound)
	}
	if strings.Trim(chat, "0123456789") == "" {
		if len(chat) < 7 || len(chat) > 15 {
			return "", fmt.Errorf("%w: invalid phone number", errOutbound)
		}
		if channel == "whatsmeow" {
			chat += "@s.whatsapp.net"
		}
	}
	return chat, nil
}

// sendFileTool sends a file the agent made to the chat of the turn, or, in a
// scheduled turn, to the targets of the job.
func sendFileTool(d Deps) core.Tool {
	o := d.Outbound
	t := tool{def: core.ToolDef{
		Name: "send_file", Permission: "send_file", Effect: core.EffectWriteSensitive, MinTrust: core.TrustCustomer, AllowInJob: true,
		Description: "Send a PDF or image file from the agent's output folder to the person in this conversation. " +
			"In a scheduled task the file goes to the recipients of the task together with the final text.",
		Schema: object([]string{"path"}, map[string]any{
			"path":    str("File name or path inside the output folder"),
			"caption": str("Optional text sent before the file"),
		}),
	}}
	t.run = func(ctx context.Context, inv core.Invocation) (answer, error) {
		var a struct {
			Path    string `json:"path"`
			Caption string `json:"caption"`
		}
		if err := decode(inv.Args, &a); err != nil {
			return answer{}, err
		}
		var att core.Attachment
		var err error
		id := inv.Identity
		switch {
		case id.Origin == core.OriginJob:
			att, err = o.Files.ResolveJob(tools.AllowedDirs(ctx), a.Path)
		case id.EffectiveTrust() < core.TrustOwner:
			att, err = o.Files.ResolveIn(core.SenderDir(id.Tenant, id.Profile, id.Principal), a.Path)
		default:
			att, err = o.Files.Resolve(a.Path)
		}
		if err != nil {
			return answer{}, err
		}
		if id.Origin == core.OriginJob {
			c := outbound.CollectorFrom(ctx)
			if c == nil {
				return answer{}, core.ErrPermissionDenied
			}
			att.Caption = strings.TrimSpace(a.Caption)
			if err := c.Add(att); err != nil {
				return answer{}, err
			}
			return ok("the file will be delivered with the result")
		}
		key := inv.IdempotencyKey
		if key == "" {
			key = rand.Text()
		}
		msg := core.OutboundMessage{IdempotencyKey: "send_file:" + key, Text: strings.TrimSpace(a.Caption), Attachments: []core.Attachment{att}}
		if err := queueToConversation(ctx, d, id, &msg, o.Send); err != nil {
			return answer{}, err
		}
		return ok("queued")
	}
	return t
}

func decode(raw []byte, v any) error {
	if len(raw) == 0 {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("%w: invalid arguments", errInput)
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: extra data after arguments", errInput)
	}
	return nil
}
