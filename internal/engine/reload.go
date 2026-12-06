package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/internal/channels/wabridge"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

type runtimeContextKey struct{}

// ErrLifecycleBusy indicates that another reload/lifecycle operation is running.
var ErrLifecycleBusy = errors.New("engine: lifecycle operation in progress")

// liveChannel tracks a running channel together with its spec and cancellation
// func so atomic reload can preserve unchanged wa-bridge connections without
// dropping them.
type liveChannel struct {
	spec           ChannelSpec
	outboundChats  []string
	consentEnabled bool
	consentVersion string
	ch             ext.Channel
	cancel         context.CancelFunc
	done           chan struct{}
}

func (e *Engine) buildTenantChannels(ctx context.Context, tid core.TenantID, rtCfg RuntimeConfig, preserve map[channelKey]*liveChannel) (map[channelKey]*liveChannel, map[channelKey]string, error) {
	built := map[channelKey]*liveChannel{}
	failed := map[channelKey]string{}
	if e.opts.Offline {
		return built, failed, nil
	}
	dir, err := e.opts.Home.TenantDir(tid)
	if err != nil {
		return nil, nil, err
	}
	openDB := func(ctx context.Context) (*sql.DB, func(), error) {
		return e.store.Tenant(ctx, tid)
	}
	// Prepare durable OutboxProgress & audit logger wrapper for channels.
	progress := &lazyOutboxProgress{store: e.store}
	chanAudit := &lazyAuditLogger{store: e.store, tenant: tid, redact: e.tenantRedactor(tid)}
	outGuard := channels.OutboundGuard{
		Root:   dir,
		Key:    e.handleKey,
		Tenant: tid,
	}

	for _, spec := range rtCfg.Channels {
		if spec.Disabled {
			continue
		}
		key := channelKey{tenant: tid, kind: spec.Type, account: spec.Account}
		// Preserve unchanged live wa-bridge channels across atomic reload so the
		// WhatsApp bridge connection is NEVER dropped on config reload!
		chats := rtCfg.OutboundChats(spec)
		slices.Sort(chats)
		if prev, ok := preserve[key]; ok && spec.Type == wabridge.Kind && channelSpecEqual(prev.spec, spec) &&
			prev.consentEnabled == rtCfg.Consent.Enabled && prev.consentVersion == rtCfg.Consent.Version && slices.Equal(prev.outboundChats, chats) {
			built[key] = prev
			continue
		}
		deps := assemble.ChannelDeps(
			tid,
			dir,
			e.opts.Secrets,
			progress,
			outGuard,
			openDB,
			chanAudit,
			chats,
			e.opts.Log.With("tenant", string(tid), "channel", spec.Type),
		)
		optInVersion := ""
		if rtCfg.Consent.Enabled {
			optInVersion = rtCfg.Consent.Version
		}
		optIn := assemble.ConsentOptIn{Tenant: tid, Version: optInVersion}
		factories := e.channelFactories(deps, optIn)
		fac := factories[spec.Type]
		var ch ext.Channel
		var ferr error
		if fac == nil {
			ferr = fmt.Errorf("no channel factory for %q", spec.Type)
		} else {
			ch, ferr = fac.New(ctx, ext.ChannelConfig{
				Name:    spec.Type,
				Account: spec.Account,
				Tenant:  tid,
				Options: maps.Clone(spec.Options),
			})
		}
		if ferr != nil {
			failed[key] = e.redact(ferr)
			e.opts.Log.Error("channel unavailable", "tenant", string(tid), "channel", spec.Type, "error", failed[key])
			continue
		}
		built[key] = &liveChannel{spec: spec, ch: ch, outboundChats: chats, consentEnabled: rtCfg.Consent.Enabled, consentVersion: rtCfg.Consent.Version}
	}
	return built, failed, nil
}

func (e *Engine) registerBridgeSubjects(tid core.TenantID, channels map[channelKey]*liveChannel) {
	var handlers []ext.SubjectHandler
	for _, live := range channels {
		if wb, ok := live.ch.(*wabridge.Channel); ok {
			handlers = append(handlers, wb.Subject())
		}
	}
	e.subjects.SetTenantHandlers(tid, handlers...)
}

func (e *Engine) channelFactories(deps channels.Deps, optIn assemble.ConsentOptIn) map[string]ext.ChannelFactory {
	out := map[string]ext.ChannelFactory{}
	for _, f := range assemble.BuiltinChannelFactories(deps, optIn) {
		out[f.Kind()] = f
	}
	for _, f := range e.opts.ChannelFactories {
		if f != nil && f.Kind() != "" {
			out[f.Kind()] = f
		}
	}
	return out
}

// Reload atomically reloads one tenant's agent.yaml, instructions, and
// runtime.yaml without interrupting other tenants and without dropping unchanged
// wa-bridge connections.
func (e *Engine) Reload(ctx context.Context, id core.TenantID) error {
	if ctx.Value(runtimeContextKey{}) == e {
		return errors.New("engine: reload cannot run inside an engine turn")
	}
	if !core.ValidTenantID(id) {
		return core.ErrInvalidTenantID
	}
	if !e.lifecycle.TryLock() {
		return ErrLifecycleBusy
	}
	defer e.lifecycle.Unlock()
	if e.isStopped() {
		return ErrStopped
	}

	snap, loadErr := e.loader.Reload(ctx)
	tCfg, ok := snap.Tenants[id]
	if !ok {
		if loadErr != nil {
			return loadErr
		}
		return core.ErrNotFound
	}
	if tCfg.Stale {
		return fmt.Errorf("engine: reload %s rejected: %s", id, tCfg.LoadErr)
	}
	rtCfg, err := LoadRuntime(e.opts.Home, id)
	if err != nil {
		return err
	}
	if tCfg.Tenant.Lead {
		e.mapsMu.RLock()
		var conflict core.TenantID
		for other, s := range e.agents {
			if other != id && s.tCfg.Tenant.Lead {
				conflict = other
				break
			}
		}
		e.mapsMu.RUnlock()
		if conflict != "" {
			return fmt.Errorf("engine: only one tenant may have lead=true (already %s)", conflict)
		}
	}

	// Collect existing channels of this tenant to preserve unchanged wa-bridge channels.
	e.mapsMu.RLock()
	existing := map[channelKey]*liveChannel{}
	for k, lc := range e.chans {
		if k.tenant == id {
			existing[k] = lc
		}
	}
	oldSlot := e.agents[id]
	e.mapsMu.RUnlock()

	built, failed, err := e.buildTenantChannels(ctx, id, rtCfg, existing)
	if err != nil {
		return err
	}
	if len(failed) > 0 {
		closeNewChannels(built, existing)
		return fmt.Errorf("engine: %d channel(s) failed to build on reload", len(failed))
	}
	if err := e.store.SyncTenant(ctx, tCfg.Tenant); err != nil {
		closeNewChannels(built, existing)
		return err
	}

	newS := newSlot(tCfg, rtCfg)

	// Stop old channels that are NOT preserved, and drain the old runtime.
	for k, lc := range existing {
		if built[k] == lc {
			continue // preserved wa-bridge connection!
		}
		stopLiveChannel(lc)
	}
	if oldSlot != nil {
		oldSlot.drainRuntime(e.opts.Grace)
	}

	// Atomically swap slot & channel table.
	e.mapsMu.Lock()
	for k := range e.chans {
		if k.tenant == id {
			delete(e.chans, k)
		}
	}
	for k := range e.failed {
		if k.tenant == id {
			delete(e.failed, k)
		}
	}
	for k, lc := range built {
		e.chans[k] = lc
	}
	for k, why := range failed {
		e.failed[k] = why
	}
	e.agents[id] = newS
	e.mapsMu.Unlock()
	e.registerBridgeSubjects(id, built)
	e.statusMu.Lock()
	for k, ch := range existing {
		if built[k] != ch {
			delete(e.chanErr, k)
		}
	}
	e.statusMu.Unlock()

	// Start receivers for newly built channels if engine is running.
	if e.isRunning() {
		for k, lc := range built {
			if existing[k] == lc {
				continue // already running!
			}
			e.startChannelReceiver(e.runCtx, id, lc)
		}
		// Warm up the new runtime so any pending inbox items re-run with updated config/hooks.
		if rt, rel, err := e.acquireRuntime(e.runCtx, id); err == nil {
			wake(rt.wakeIn)
			wake(rt.wakeOut)
			rel()
		} else {
			e.opts.Log.Error("tenant reload warm-up failed", "tenant", string(id), "error", e.redact(err))
			return err
		}
	}
	return nil
}

// ReloadAll reloads all tenants found in $WHOSQU_HOME.
func (e *Engine) ReloadAll(ctx context.Context) error {
	ids, err := TenantIDs(e.opts.Home)
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		if err := e.Reload(ctx, id); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// RemoveAgent stops and unloads a tenant from the running engine (used by admin DELETE /agents/{agent}).
func (e *Engine) RemoveAgent(ctx context.Context, id core.TenantID, cleanup ...func() error) error {
	if !e.lifecycle.TryLock() {
		return ErrLifecycleBusy
	}
	defer e.lifecycle.Unlock()

	e.mapsMu.RLock()
	oldSlot := e.agents[id]
	oldChans := map[channelKey]*liveChannel{}
	for k, lc := range e.chans {
		if k.tenant == id {
			oldChans[k] = lc
		}
	}
	e.mapsMu.RUnlock()

	if oldSlot != nil {
		oldSlot.drainRuntime(e.opts.Grace)
	}
	for _, lc := range oldChans {
		stopLiveChannel(lc)
	}
	for _, lc := range oldChans {
		if wb, ok := lc.ch.(*wabridge.Channel); ok {
			db, release, err := e.store.Tenant(ctx, id)
			if err != nil {
				return err
			}
			err = wb.ForgetTenant(ctx, id, db)
			release()
			if err != nil {
				return fmt.Errorf("engine: forget bridge identities: %w", err)
			}
		}
	}
	e.mapsMu.Lock()
	delete(e.agents, id)
	for k := range oldChans {
		delete(e.chans, k)
	}
	for k := range e.failed {
		if k.tenant == id {
			delete(e.failed, k)
		}
	}
	e.mapsMu.Unlock()
	e.statusMu.Lock()
	for k := range e.chanErr {
		if k.tenant == id {
			delete(e.chanErr, k)
		}
	}
	e.statusMu.Unlock()
	e.subjects.SetTenantHandlers(id)
	for _, fn := range cleanup {
		if err := fn(); err != nil {
			return err
		}
	}
	return nil
}

func stopLiveChannel(lc *liveChannel) {
	if lc == nil {
		return
	}
	if lc.cancel != nil {
		lc.cancel()
	}
	if lc.done != nil {
		<-lc.done
	}
	if c, ok := lc.ch.(io.Closer); ok {
		_ = c.Close()
	}
}

func closeNewChannels(built, preserved map[channelKey]*liveChannel) {
	for k, lc := range built {
		if preserved[k] == lc {
			continue
		}
		if c, ok := lc.ch.(io.Closer); ok {
			_ = c.Close()
		}
	}
}

// lazyOutboxProgress implements ext.OutboxProgress by borrowing the tenant DB
// from store.Store per call so channels outlive runtime reloads.
type lazyOutboxProgress struct {
	store ext.Store
}

func (p *lazyOutboxProgress) Done(ctx context.Context, tenant core.TenantID, outboxID int64, piece int) (string, bool, error) {
	db, rel, err := p.store.Tenant(ctx, tenant)
	if err != nil {
		return "", false, err
	}
	defer rel()
	ob, err := outbox.New(db, tenant)
	if err != nil {
		return "", false, err
	}
	return ob.Done(ctx, tenant, outboxID, piece)
}

func (p *lazyOutboxProgress) Mark(ctx context.Context, tenant core.TenantID, outboxID int64, piece int, platformID string) error {
	db, rel, err := p.store.Tenant(ctx, tenant)
	if err != nil {
		return err
	}
	defer rel()
	ob, err := outbox.New(db, tenant)
	if err != nil {
		return err
	}
	return ob.Mark(ctx, tenant, outboxID, piece, platformID)
}

// lazyAuditLogger implements audit.Logger for long-lived channel adapters.
type lazyAuditLogger struct {
	store  ext.Store
	tenant core.TenantID
	redact func(string) string
}

var _ audit.Logger = (*lazyAuditLogger)(nil)

func (l *lazyAuditLogger) Record(ctx context.Context, ev audit.Event) error {
	db, rel, err := l.store.Tenant(ctx, l.tenant)
	if err != nil {
		return err
	}
	defer rel()
	al, err := audit.New(db, l.tenant, l.redact)
	if err != nil {
		return err
	}
	return al.Record(ctx, ev)
}

func (l *lazyAuditLogger) Purge(ctx context.Context, cutoff time.Time) (int64, error) {
	db, rel, err := l.store.Tenant(ctx, l.tenant)
	if err != nil {
		return 0, err
	}
	defer rel()
	al, err := audit.New(db, l.tenant, l.redact)
	if err != nil {
		return 0, err
	}
	return al.Purge(ctx, cutoff)
}

// TenantIDs lists valid tenant directories under <home>/agents sorted alphabetically.
func TenantIDs(home config.Home) ([]core.TenantID, error) {
	if home == "" {
		return nil, nil
	}
	root, err := os.OpenRoot(string(home))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), "agents")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []core.TenantID
	for _, entry := range entries {
		id := core.TenantID(entry.Name())
		if entry.IsDir() && core.ValidTenantID(id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}
