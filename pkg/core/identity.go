package core

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
)

// Strongly typed engine identifiers.
type (
	TenantID       string // validated ^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$
	ProfileID      string
	PrincipalID    string // non-empty for every turn; jobs use "job:<name>"
	ConversationID string
	TurnID         string
)

// ValidTenantID reports whether id matches ^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$.
func ValidTenantID(id TenantID) bool {
	n := len(id)
	if n < 1 || n > 64 {
		return false
	}
	for i := 0; i < n; i++ {
		c := id[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		isHyphen := c == '-'
		if i == 0 || i == n-1 {
			if !isLower && !isDigit {
				return false
			}
			continue
		}
		if !isLower && !isDigit && !isHyphen {
			return false
		}
	}
	return true
}

// Tenant describes a single isolated agent tenant.
type Tenant struct {
	ID       TenantID
	Name     string
	Timezone string // IANA
	Paused   bool
	Lead     bool // at most one per engine
	Plan     string
}

// Profile defines the security boundary, allowlisted tools, and model chain for a tenant role.
type Profile struct {
	ID                  ProfileID
	TenantID            TenantID
	Kind                ProfileKind // replaces bool Public
	Tools               []string    // exact names; MCP uses "mcp:<server>:<tool>"
	Collections         []string
	Channels            []string
	Models              []string // "provider/model" fallback chain
	Approvers           []PrincipalID
	OwnerReservePercent int // default 25; protects owner/staff headroom
	Grounding           bool
	Thinking            string // off|low|medium|high
	UnattendedSearch    bool   // forbidden by doctor if profile holds private memory/sensitive tools
}

// Identity is engine-owned turn identity. Construct with NewIdentity so Trust is
// always clamped to the profile's ProfileKind ceiling.
type Identity struct {
	Tenant       TenantID
	Profile      ProfileID
	ProfileKind  ProfileKind
	Principal    PrincipalID
	Trust        Trust
	Origin       TurnOrigin
	Conversation ConversationID
	Turn         TurnID
}

// NewIdentity builds a validated Identity whose Trust is clamped to ProfileMaxTrust(p.Kind).
func NewIdentity(t TenantID, p Profile, principal PrincipalID, rawTrust Trust, origin TurnOrigin, conv ConversationID, turn TurnID) (Identity, error) {
	if !ValidTenantID(t) || p.ID == "" || p.TenantID != t || principal == "" {
		return Identity{}, ErrInvalidIdentity
	}
	if origin != "" && !origin.Valid() {
		return Identity{}, ErrInvalidIdentity
	}
	clamped := min(rawTrust, ProfileMaxTrust(p.Kind))
	return Identity{
		Tenant:       t,
		Profile:      p.ID,
		ProfileKind:  p.Kind,
		Principal:    principal,
		Trust:        clamped,
		Origin:       origin,
		Conversation: conv,
		Turn:         turn,
	}, nil
}

// EffectiveTrust returns id.Trust clamped to ProfileMaxTrust(id.ProfileKind) as defense-in-depth.
func (id Identity) EffectiveTrust() Trust {
	return min(id.Trust, ProfileMaxTrust(id.ProfileKind))
}

// Valid reports whether id has required tenant, profile, principal, and non-escalated trust.
func (id Identity) Valid() bool {
	if !ValidTenantID(id.Tenant) || id.Profile == "" || id.Principal == "" {
		return false
	}
	if id.Origin != "" && !id.Origin.Valid() {
		return false
	}
	return id.Trust <= ProfileMaxTrust(id.ProfileKind)
}

// Taints reports whether content with contentTrust taints a turn running as id (relative taint rule).
func (id Identity) Taints(contentTrust Trust) bool {
	return contentTrust < id.EffectiveTrust() || contentTrust <= TrustCustomer
}

// SenderDir returns a stable, collision-resistant directory name bound to Tenant + Profile + Principal.
func SenderDir(t TenantID, p ProfileID, principal PrincipalID) string {
	h := sha256.New()
	writeLenPrefixed(h, string(t))
	writeLenPrefixed(h, string(p))
	writeLenPrefixed(h, string(principal))
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:16])
}

func writeLenPrefixed(h hash.Hash, s string) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(len(s)))
	_, _ = h.Write(buf[:])
	_, _ = h.Write([]byte(s))
}
