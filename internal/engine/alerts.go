package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// SendAlert enqueues an operator alert to every configured alert destination of
// the tenant, always passing through StagePreOutbound.
func (rt *runtime) SendAlert(ctx context.Context, keySuffix, text string) error {
	return rt.sendAlert(ctx, keySuffix, text, nil)
}

func (rt *runtime) sendAlert(ctx context.Context, keySuffix, text string, iv *core.Interactive) error {
	if rt.rtCfg.Alerts == nil || len(rt.rtCfg.Alerts.Destinations) == 0 {
		return nil
	}
	id := rt.systemIdentity()
	var failures []error
	for i, d := range rt.rtCfg.Alerts.Destinations {
		key := fmt.Sprintf("%s%s:%d", outbox.AlertPrefix, keySuffix, i)
		msg := core.OutboundMessage{
			TenantID:       rt.tenant,
			IdempotencyKey: key,
			Channel:        d.Channel,
			Account:        d.Account,
			ChatID:         d.Chat,
			Text:           text,
			Interactive:    iv,
		}
		if err := rt.send(ctx, id, msg); err != nil {
			rt.log.Warn("owner alert enqueue failed", "outbox_key", key, "error", rt.e.redact(err))
			failures = append(failures, fmt.Errorf("alert destination %d: %w", i, err))
		}
	}
	return errors.Join(failures...)
}

// AlertTest queues a synthetic owner alert for operational verification.
func (e *Engine) AlertTest(ctx context.Context, tenant core.TenantID, kind string) error {
	if kind == "" {
		kind = "test"
	}
	rt, release, err := e.acquireRuntime(ctx, tenant)
	if err != nil {
		return err
	}
	defer release()
	if rt.rtCfg.Alerts == nil || len(rt.rtCfg.Alerts.Destinations) == 0 {
		return fmt.Errorf("engine: tenant %s has no alert destinations configured", tenant)
	}
	key := fmt.Sprintf("test:%s:%d", kind, time.Now().UnixMilli())
	return rt.SendAlert(ctx, key, fmt.Sprintf("[whosqu alert test] tenant=%s kind=%s", tenant, kind))
}
