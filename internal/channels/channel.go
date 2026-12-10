// Package channels defines the adapter helpers shared by the platform channels.
// Adapters only translate between a platform and core types; routing, policy
// and persistence live elsewhere. The contracts themselves are in pkg/ext.
package channels

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// ErrPermanent marks a send that must not be retried.
var ErrPermanent = errors.New("channels: permanent send failure")

// Aliases of the pkg/ext contracts so adapters read naturally.
type (
	Handler  = ext.Handler
	Channel  = ext.Channel
	Typer    = ext.Typer
	Reporter = ext.Reporter
	Pairer   = ext.Pairer
)

// Deps are the engine services a channel factory is wired with. Every field is
// an interface or a function so that other packages stay swappable (fakes in
// pkg/ext/extfake until the engine assembly wires the real ones).
type Deps struct {
	// Secrets resolves secret references of a tenant. Operator secrets and host
	// environment variables are never used by channels.
	Secrets ext.TenantSecretResolver
	// Progress stores per-piece send progress durably.
	Progress ext.OutboxProgress
	// Outbound verifies and opens outbound attachment files.
	Outbound OutboundGuard
	// Dir is the directory for adapter state files of the tenant.
	Dir string
	// OpenAgentDB borrows the tenant database. The caller must release it.
	OpenAgentDB func(context.Context) (*sql.DB, func(), error)
	// Audit records a decision of an adapter into the hash-chained audit log
	// (owned by internal/audit). Nil falls back to the structured log.
	Audit func(ctx context.Context, stage, decision, reason string)
	// Allow lists the chats the operator lets the agent write to before they
	// wrote first. Reply-only adapters treat only these as exceptions.
	Allow []string
	// Observer receives echoes and degraded-state reports from in-tree
	// adapters; nil drops them.
	Observer Observer
	Log      *slog.Logger
}

// NewFactory builds an ext.ChannelFactory of the given kind from a constructor
// and the services it is wired with.
func NewFactory(kind string, deps Deps, fn func(context.Context, ext.ChannelConfig, Deps) (ext.Channel, error)) ext.ChannelFactory {
	return factory{kind: kind, deps: deps, fn: fn}
}

type factory struct {
	kind string
	deps Deps
	fn   func(context.Context, ext.ChannelConfig, Deps) (ext.Channel, error)
}

func (f factory) Kind() string { return f.kind }

func (f factory) New(ctx context.Context, cfg ext.ChannelConfig) (ext.Channel, error) {
	if !core.ValidTenantID(cfg.Tenant) {
		return nil, core.ErrInvalidTenantID
	}
	return f.fn(ctx, cfg, f.deps)
}

// Logger returns Log or the default logger.
func (d Deps) Logger() *slog.Logger {
	if d.Log != nil {
		return d.Log
	}
	return slog.Default()
}

// RecordAudit forwards to Audit, or logs when none is wired.
func (d Deps) RecordAudit(ctx context.Context, stage, decision, reason string) {
	if d.Audit != nil {
		d.Audit(ctx, stage, decision, reason)
		return
	}
	d.Logger().Info("channels: audit", "stage", stage, "decision", decision, "reason", reason)
}

// CheckTenant refuses a message that names another tenant than the channel's,
// or none at all: the engine always stamps the tenant.
func CheckTenant(channelTenant core.TenantID, msgTenant core.TenantID) error {
	if msgTenant == "" || msgTenant != channelTenant {
		return errors.Join(ErrPermanent, errors.New("channels: message belongs to another tenant"))
	}
	return nil
}
