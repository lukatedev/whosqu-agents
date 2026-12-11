package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/admin"
	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/devices"
	"github.com/lukatedev/whosqu-agents/internal/push"
	"github.com/lukatedev/whosqu-agents/internal/secrets"
)

// pushMasterRef names the operator-vault entry holding the webhook master key.
const pushMasterRef = "WHOSQU_PUSH_WEBHOOK_MASTER"

// pushMaster lazily creates and caches the 32-byte master key that derives
// per-device webhook secrets. It lives only in the operator vault and memory.
type pushMaster struct {
	vaults *secrets.Vaults

	mu  sync.Mutex
	key []byte
}

func (m *pushMaster) get(ctx context.Context) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.key == nil {
		if m.vaults == nil {
			return nil, errors.New("push: operator vault unavailable")
		}
		val, err := m.vaults.EnsureOperatorSecret(ctx, pushMasterRef, func() (string, error) {
			b := make([]byte, 32)
			if _, err := rand.Read(b); err != nil {
				return "", err
			}
			return hex.EncodeToString(b), nil
		})
		if err != nil {
			return nil, errors.New("push: master key unavailable")
		}
		key, err := hex.DecodeString(val)
		if err != nil || len(key) != 32 {
			return nil, errors.New("push: stored master key is malformed")
		}
		m.key = key
	}
	return slices.Clone(m.key), nil
}

// masterFailureLog reports a master-key failure at Error, at most once per
// interval: with the key gone every webhook device fails on every event.
type masterFailureLog struct{ last atomic.Int64 }

const masterLogEvery = time.Minute

func (m *masterFailureLog) log(l *slog.Logger, device, kind, agent string, err error) {
	if l == nil {
		return
	}
	now := time.Now().UnixNano()
	last := m.last.Load()
	if last != 0 && now-last < int64(masterLogEvery) || !m.last.CompareAndSwap(last, now) {
		return
	}
	// The error text is fixed by pushMaster.get and holds no secret, but only a
	// class is logged anyway.
	l.Error("push webhook master key unavailable", "device", device, "kind", kind, "agent", agent, "class", push.ErrorClass(err))
}

// newPushDispatcher wires the dispatcher's target lookup and device removal to
// the device registry.
// hidden (optional) reports events a role must not be pushed for one agent.
func newPushDispatcher(devs *devices.Store, master *pushMaster, reg push.Registry, log *slog.Logger, hidden func(agent, role, kind string) bool) *push.Dispatcher {
	masterLog := &masterFailureLog{}
	return push.New(push.Options{
		Registry: reg,
		Log:      log,
		Gone: func(ctx context.Context, id string) {
			if err := devs.DeletePush(ctx, id); err != nil && log != nil {
				// The device keeps being targeted until this succeeds, so say so.
				log.Warn("push registration removal failed", "device", id, "class", push.ErrorClass(err))
			}
		},
		Targets: func(ctx context.Context, ev push.Event) ([]push.Target, error) {
			rows, err := devs.ListPushTargets(ctx, ev.Agent)
			if err != nil {
				return nil, err
			}
			var out []push.Target
			for _, row := range rows {
				// Same kind filter as the event stream: push never reveals an
				// event the device could not read there.
				if !slices.Contains(row.Scopes, devices.ScopePush) || !admin.EventKindVisible(string(row.Role), ev.Kind) ||
					(hidden != nil && hidden(ev.Agent, string(row.Role), ev.Kind)) {
					continue
				}
				t := push.Target{DeviceID: row.DeviceID, Kind: string(row.Kind), Endpoint: row.Endpoint}
				if row.Kind == devices.PushWebhook {
					key, err := master.get(ctx)
					if err != nil {
						masterLog.log(log, row.DeviceID, string(row.Kind), ev.Agent, err)
						continue
					}
					t.Secret = push.DeriveSecret(key, row.DeviceID, row.Salt)
				}
				out = append(out, t)
			}
			return out, nil
		},
	})
}

// subscribePush feeds the dispatcher from the engine bus with content-free
// events. Enqueue never blocks, so a slow push server cannot stall the engine.
func subscribePush(ev *bus.Events, d *push.Dispatcher) {
	ev.Subscribe(func(e bus.Event) {
		if e.Identity.Tenant == "" {
			return
		}
		d.Enqueue(push.Event{ID: rand.Text(), Kind: e.Kind, Agent: string(e.Identity.Tenant), At: time.Now().UTC()})
	})
}
