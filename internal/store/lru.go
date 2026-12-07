package store

import (
	"container/list"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// ErrClosed is returned by a closed store.
var ErrClosed = errors.New("store: closed")

// ErrTenantBusy means the tenant DB is in use or reserved for deletion.
var ErrTenantBusy = errors.New("store: tenant busy")

// DefaultMaxOpen is the number of tenant databases kept open.
const DefaultMaxOpen = 16

// SuggestedMaxOpen sizes the engine's idle cache for available CPU and file descriptors.
// A WAL database normally holds three file descriptors. Allow room for extra
// connections, transports and files. Active borrows can exceed the idle limit.
func SuggestedMaxOpen() int {
	n := min(128, max(DefaultMaxOpen, 32*runtime.GOMAXPROCS(0)))
	var limit syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit) == nil {
		n = int(min(uint64(n), max(1, limit.Cur/16)))
	}
	return n
}

// LRU is the ext.Store over $WHOSQU_HOME. Handles in use are never closed, so the limit may
// be exceeded while more tenants than that are active.
type LRU struct {
	home   config.Home
	engine *sql.DB
	max    int

	mu      sync.Mutex
	tenants map[core.TenantID]*handle
	blocked map[core.TenantID]bool
	idle    *list.List // unreferenced handles, most recently used first
	closed  bool
}

type handle struct {
	id    core.TenantID
	refs  int
	elem  *list.Element // set while idle
	ready chan struct{} // closed when db or err is set
	db    *sql.DB
	err   error
}

var _ ext.Store = (*LRU)(nil)

// NewLRU opens engine.db, creating the home directory. maxOpen <= 0 means DefaultMaxOpen.
func NewLRU(ctx context.Context, home config.Home, maxOpen int) (*LRU, error) {
	if maxOpen <= 0 {
		maxOpen = DefaultMaxOpen
	}
	if err := home.Init(); err != nil {
		return nil, err
	}
	engine, err := Open(ctx, home.EngineDB(), migrations.KindEngine)
	if err != nil {
		return nil, err
	}
	return &LRU{home: home, engine: engine, max: maxOpen,
		tenants: map[core.TenantID]*handle{}, blocked: map[core.TenantID]bool{}, idle: list.New()}, nil
}

// Engine returns engine.db.
func (l *LRU) Engine() *sql.DB { return l.engine }

// Tenant returns agent.db of a tenant whose directory exists. The caller must call release.
func (l *LRU) Tenant(ctx context.Context, id core.TenantID) (*sql.DB, func(), error) {
	dir, err := l.home.TenantDB(id)
	if err != nil {
		return nil, nil, err
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, nil, ErrClosed
	}
	if l.blocked[id] {
		l.mu.Unlock()
		return nil, nil, ErrTenantBusy
	}
	h := l.tenants[id]
	opener := h == nil
	if opener {
		h = &handle{id: id, ready: make(chan struct{})}
		l.tenants[id] = h
	}
	h.refs++
	if h.elem != nil {
		l.idle.Remove(h.elem)
		h.elem = nil
	}
	l.mu.Unlock()

	if opener {
		l.open(ctx, h, dir)
	}
	select {
	case <-h.ready:
	case <-ctx.Done():
		l.release(h)
		return nil, nil, ctx.Err()
	}
	if h.err != nil {
		l.release(h)
		return nil, nil, h.err
	}
	var once sync.Once
	return h.db, func() { once.Do(func() { l.release(h) }) }, nil
}

func (l *LRU) open(ctx context.Context, h *handle, path string) {
	var db *sql.DB
	// The tenant directory must be a real directory under the home, never a symlink.
	// Known limitation: the driver opens the database by path, so a tenant directory swapped
	// for a symlink between this check and Open is not caught here. The home is owned by the
	// engine user (0700) and tenant files are opened with O_NOFOLLOW in preparePrivateFile.
	root, err := l.home.OpenTenantRoot(h.id)
	if err == nil {
		root.Close()
		// Other callers may be waiting: one cancelled caller must not fail them.
		db, err = Open(context.WithoutCancel(ctx), path, migrations.KindAgent)
		if err != nil {
			err = fmt.Errorf("store: tenant %s: %w", h.id, err)
		}
	}
	l.mu.Lock()
	var evicted []evictedDB
	if err != nil {
		delete(l.tenants, h.id)
		if h.elem != nil { // every caller gave up while it was opening
			l.idle.Remove(h.elem)
			h.elem = nil
		}
	} else if l.closed {
		db.Close()
		db, err = nil, ErrClosed
	} else if h.refs == 0 && h.elem == nil {
		// Every caller gave up and release() skipped this handle while it was opening:
		// requeue it as idle so it can be evicted later instead of leaking.
		h.elem = l.idle.PushFront(h)
		evicted = l.evictLocked()
	}
	h.db, h.err = db, err
	close(h.ready)
	l.mu.Unlock()
	closeEvicted(evicted)
}

type evictedDB struct {
	id core.TenantID
	db *sql.DB
}

// evictLocked removes idle handles beyond the limit. l.mu must be held.
func (l *LRU) evictLocked() []evictedDB {
	var evicted []evictedDB
	for len(l.tenants) > l.max && l.idle.Len() > 0 {
		old := l.idle.Remove(l.idle.Back()).(*handle)
		old.elem = nil
		// An idle handle may still be opening if every caller gave up; open() requeues it.
		select {
		case <-old.ready:
			delete(l.tenants, old.id)
			evicted = append(evicted, evictedDB{old.id, old.db})
		default:
		}
	}
	return evicted
}

func closeEvicted(evicted []evictedDB) {
	for _, e := range evicted {
		if e.db == nil {
			continue
		}
		if err := e.db.Close(); err != nil {
			slog.Error("store: close evicted tenant database", "tenant", string(e.id), "err", err)
		}
	}
}

func (l *LRU) release(h *handle) {
	l.mu.Lock()
	h.refs--
	var evicted []evictedDB
	if h.refs == 0 && l.tenants[h.id] == h && !l.closed {
		h.elem = l.idle.PushFront(h)
		evicted = l.evictLocked()
	}
	l.mu.Unlock()
	closeEvicted(evicted)
}

// ReserveTenantRemoval evicts the tenant handle and blocks any new borrows
// until release. A referenced or still-opening database is left untouched.
func (l *LRU) ReserveTenantRemoval(id core.TenantID) (func(), error) {
	l.mu.Lock()
	if l.closed || l.blocked[id] {
		l.mu.Unlock()
		return nil, ErrTenantBusy
	}
	h := l.tenants[id]
	if h != nil {
		select {
		case <-h.ready:
		default:
			l.mu.Unlock()
			return nil, ErrTenantBusy
		}
		if h.refs != 0 || h.elem == nil {
			l.mu.Unlock()
			return nil, ErrTenantBusy
		}
	}
	l.blocked[id] = true
	if h != nil {
		l.idle.Remove(h.elem)
		delete(l.tenants, id)
	}
	l.mu.Unlock()
	release := func() {
		l.mu.Lock()
		delete(l.blocked, id)
		l.mu.Unlock()
	}
	if h != nil {
		if err := h.db.Close(); err != nil {
			release()
			return nil, err
		}
	}
	return release, nil
}

// SyncTenant records a tenant in the engine.db registry.
func (l *LRU) SyncTenant(ctx context.Context, t core.Tenant) error {
	return syncTenant(ctx, l.engine, t)
}

// SyncTenants records startup registrations in a single transaction.
func (l *LRU) SyncTenants(ctx context.Context, tenants []core.Tenant) error {
	if len(tenants) == 0 {
		return nil
	}
	tx, err := l.engine.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, tenant := range tenants {
		if err := syncTenant(ctx, tx, tenant); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func syncTenant(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, t core.Tenant) error {
	if !core.ValidTenantID(t.ID) {
		return core.ErrInvalidTenantID
	}
	tz := t.Timezone
	if tz == "" {
		tz = "UTC"
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return fmt.Errorf("store: sync tenant: invalid timezone %q", tz)
	}
	_, err := db.ExecContext(ctx, `INSERT INTO tenants (id, name, paused, plan, timezone, lead, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET name = excluded.name, paused = excluded.paused,
		  plan = excluded.plan, timezone = excluded.timezone, lead = excluded.lead`,
		string(t.ID), t.Name, b2i(t.Paused), t.Plan, tz, b2i(t.Lead), time.Now().UnixMilli())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return fmt.Errorf("store: sync tenant: %w: %v", core.ErrConflict, err)
		}
		return fmt.Errorf("store: sync tenant: %w", err)
	}
	return nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Close closes every handle, including those still referenced.
func (l *LRU) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	errs := []error{l.engine.Close()}
	for _, h := range l.tenants {
		select {
		case <-h.ready:
			if h.db != nil {
				errs = append(errs, h.db.Close())
			}
		default: // open() closes it
		}
	}
	l.tenants = map[core.TenantID]*handle{}
	l.idle.Init()
	return errors.Join(errs...)
}
