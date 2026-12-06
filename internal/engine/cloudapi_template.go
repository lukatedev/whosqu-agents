package engine

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels/cloudapi"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// TemplateKeyPrefix prefixes every Cloud API template outbox idempotency key
// so GET /v1/agents/{agent}/cloudapi/templates/{key} cannot read arbitrary outbox rows.
const TemplateKeyPrefix = "template:"

// TemplateStatus reports the outbox delivery state of a queued Cloud API template.
type TemplateStatus struct {
	Key        string `json:"key"`
	State      string `json:"state"`
	PlatformID string `json:"platform_id,omitempty"`
	Error      string `json:"error,omitempty"`
	Attempts   int    `json:"attempts"`
	CreatedAt  int64  `json:"created_at"`
	SentAt     int64  `json:"sent_at,omitempty"`
}

// EnqueueTemplate pre-validates a Cloud API template using cloudapi.CheckTemplate,
// prefixes the idempotency key with TemplateKeyPrefix, and queues it through
// PreOutbound.
func (e *Engine) EnqueueTemplate(ctx context.Context, tenant core.TenantID, account, chatID, key string, tpl core.Template) (string, error) {
	if err := cloudapi.CheckTemplate(tpl); err != nil {
		return "", err
	}
	if strings.TrimSpace(account) == "" || strings.TrimSpace(chatID) == "" {
		return "", errors.New("engine: account and chat id are required")
	}
	if key == "" {
		key = TemplateKeyPrefix + rand.Text()
	} else if !strings.HasPrefix(key, TemplateKeyPrefix) {
		key = TemplateKeyPrefix + key
	}
	rt, release, err := e.acquireRuntime(ctx, tenant)
	if err != nil {
		return "", err
	}
	defer release()
	msg := core.OutboundMessage{
		TenantID:       tenant,
		IdempotencyKey: key,
		Channel:        cloudapi.Kind,
		Account:        account,
		ChatID:         chatID,
		Template:       &tpl,
	}
	if err := rt.send(ctx, rt.systemIdentity(), msg); err != nil {
		return "", err
	}
	return key, nil
}

// TemplateState returns the delivery state of a queued template. Keys without
// TemplateKeyPrefix are rejected so callers cannot probe arbitrary outbox rows.
func TemplateState(ctx context.Context, db *sql.DB, key string) (TemplateStatus, error) {
	if !strings.HasPrefix(key, TemplateKeyPrefix) {
		return TemplateStatus{}, fmt.Errorf("%w: template key must start with %q", core.ErrInvalidArgs, TemplateKeyPrefix)
	}
	var st TemplateStatus
	var plat, errStr sql.NullString
	var sentAt sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT idempotency_key, state, platform_id, error, attempts, created_at, sent_at
		FROM outbox WHERE idempotency_key = ?`, key).
		Scan(&st.Key, &st.State, &plat, &errStr, &st.Attempts, &st.CreatedAt, &sentAt)
	if errors.Is(err, sql.ErrNoRows) {
		return TemplateStatus{}, core.ErrNotFound
	}
	if err != nil {
		return TemplateStatus{}, err
	}
	st.PlatformID = plat.String
	st.Error = errStr.String
	if sentAt.Valid {
		st.SentAt = sentAt.Int64
	}
	return st, nil
}

// WaitTemplate polls TemplateState until it reaches sent/dead or ctx ends.
func WaitTemplate(ctx context.Context, db *sql.DB, key string) (TemplateStatus, error) {
	for {
		st, err := TemplateState(ctx, db, key)
		if err != nil {
			return st, err
		}
		if st.State == "sent" || st.State == "dead" {
			return st, nil
		}
		select {
		case <-ctx.Done():
			return st, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}
