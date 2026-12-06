// Package router maps an inbound message to a tenant profile, a 5-tier trust
// level clamped to the profile ceiling, and a unified contact principal.
package router

import (
	"context"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// MatchKind selects what an explicit route compares against an inbound message.
type MatchKind string

const (
	MatchChat    MatchKind = "chat"
	MatchGroup   MatchKind = "group"
	MatchSender  MatchKind = "sender"
	MatchChannel MatchKind = "channel"
	MatchDefault MatchKind = "default"
)

// ContactRef identifies a configured contact on a platform (e.g. "whatsapp").
type ContactRef struct {
	Platform string
	ID       string
}

// Route maps a matching inbound message to a configured profile.
type Route struct {
	Kind    MatchKind
	Channel string
	Account string
	Value   string
	Profile core.ProfileID
}

// Config is the routing configuration of a single tenant.
type Config struct {
	Tenant    core.TenantID
	Profiles  map[core.ProfileID]core.Profile
	Routes    []Route
	Owners    []ContactRef
	Staff     []ContactRef
	Customers []ContactRef
	Approvers []ContactRef
}

// Match is a routing result with effective trust already clamped to the target
// profile's ProfileKind ceiling.
type Match struct {
	Tenant      core.TenantID
	Profile     core.ProfileID
	ProfileKind core.ProfileKind
	Trust       core.Trust
	RawTrust    core.Trust
	Principal   core.PrincipalID
	Origin      core.TurnOrigin
}

// Identity constructs a validated core.Identity from m for the given conversation and turn.
func (m Match) Identity(p core.Profile, conv core.ConversationID, turn core.TurnID) (core.Identity, error) {
	return core.NewIdentity(m.Tenant, p, m.Principal, m.Trust, m.Origin, conv, turn)
}

// Router resolves routes with precedence chat > group > sender > channel > default.
// ok is false for senders that must be dropped.
type Router interface {
	Resolve(msg core.InboundMessage) (m Match, ok bool)
	Route(ctx context.Context, msg core.InboundMessage) (Match, error)
}
