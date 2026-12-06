package ext

import (
	"context"
	"database/sql"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Store manages the engine SQLite database and per-tenant SQLite database handles.
type Store interface {
	Engine() *sql.DB
	Tenant(ctx context.Context, id core.TenantID) (db *sql.DB, release func(), err error)
	SyncTenant(ctx context.Context, t core.Tenant) error
	Close() error
}

// SecretPurpose classifies why a secret is being resolved so operator keys cannot leak
// to custom provider base URLs, channels, or MCP servers.
type SecretPurpose string

const (
	PurposeProviderBuiltin SecretPurpose = "provider_builtin"
	PurposeProviderCustom  SecretPurpose = "provider_custom"
	PurposeChannel         SecretPurpose = "channel"
	PurposeMCP             SecretPurpose = "mcp"
)

// Valid reports whether p is a defined SecretPurpose.
func (p SecretPurpose) Valid() bool {
	switch p {
	case PurposeProviderBuiltin, PurposeProviderCustom, PurposeChannel, PurposeMCP:
		return true
	default:
		return false
	}
}

// TenantSecretResolver resolves secret references scoped strictly to a tenant and purpose.
// Operator secrets are allowed ONLY for PurposeProviderBuiltin; custom base_url, channels,
// and MCP servers MUST resolve from the tenant's isolated vault.
type TenantSecretResolver interface {
	SecretFor(ctx context.Context, tenant core.TenantID, purpose SecretPurpose, ref string) (string, error)
}

// SubjectHandler participates in unified data-subject export, erasure, and contact merge
// (e.g. Ley 1581 / DSR operations).
type SubjectHandler interface {
	Name() string
	Export(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) (any, error)
	Erase(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) error
	Merge(ctx context.Context, tenant core.TenantID, db *sql.DB, from, to core.PrincipalID) error
}
