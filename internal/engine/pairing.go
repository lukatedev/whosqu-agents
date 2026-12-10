package engine

import (
	"context"
	"database/sql"
	"fmt"
	"maps"

	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/internal/channels/wabridge"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// ChannelPairer builds an unattached wa-bridge channel for a configured,
// enabled account of the tenant and returns its ext.Pairer. Unknown tenant,
// account, disabled channel or a channel kind without pairing yield
// core.ErrNotFound, so callers cannot probe existence.
func (e *Engine) ChannelPairer(ctx context.Context, tid core.TenantID, account string) (ext.Pairer, error) {
	if e.opts.Offline {
		return nil, core.ErrNotFound
	}
	_, rtCfg, ok := e.TenantSnapshot(tid)
	if !ok {
		return nil, core.ErrNotFound
	}
	var spec *ChannelSpec
	for i := range rtCfg.Channels {
		c := &rtCfg.Channels[i]
		if c.Type == wabridge.Kind && c.Account == account && !c.Disabled {
			spec = c
			break
		}
	}
	if spec == nil {
		return nil, core.ErrNotFound
	}
	dir, err := e.opts.Home.TenantDir(tid)
	if err != nil {
		return nil, core.ErrNotFound
	}
	openDB := func(ctx context.Context) (*sql.DB, func(), error) { return e.store.Tenant(ctx, tid) }
	deps := assemble.ChannelDeps(
		tid, dir, e.opts.Secrets,
		&lazyOutboxProgress{store: e.store},
		channels.OutboundGuard{Root: dir, Key: e.handleKey, Tenant: tid},
		openDB,
		&lazyAuditLogger{store: e.store, tenant: tid, redact: e.tenantRedactor(tid)},
		nil,
		e.opts.Log.With("tenant", string(tid), "channel", spec.Type),
	)
	fac := e.channelFactories(deps, assemble.ConsentOptIn{Tenant: tid})[spec.Type]
	if fac == nil {
		return nil, core.ErrNotFound
	}
	ch, err := fac.New(ctx, ext.ChannelConfig{Name: spec.Type, Account: spec.Account, Tenant: tid, Options: maps.Clone(spec.Options)})
	if err != nil {
		return nil, fmt.Errorf("engine: pairing channel: %s", e.redact(err))
	}
	p, ok := ch.(ext.Pairer)
	if !ok {
		return nil, core.ErrNotFound
	}
	return p, nil
}
