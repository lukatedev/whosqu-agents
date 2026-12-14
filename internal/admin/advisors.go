package admin

import (
	"errors"
	"net/http"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/handoff"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// handleAssignHandoff gives an active handoff to a staff contact. Only studio
// tokens may call it (the same role as the other handoff routes). The principal
// must be a staff contact of the path agent; anyone else is a 400 and nothing
// changes. It publishes handoff.assigned with ids only.
func (s *Server) handleAssignHandoff(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	conv := core.ConversationID(r.PathValue("conversation"))
	var body struct {
		Principal string `json:"principal"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	principal := strings.TrimSpace(body.Principal)
	if principal == "" {
		return nil, errStatus(http.StatusBadRequest, "principal is required")
	}
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	al, err := audit.New(db, tid, audit.Redact)
	if err != nil {
		return nil, err
	}
	hd, err := handoff.New(db, tid, al)
	if err != nil {
		return nil, err
	}
	p := principalFrom(r)
	id := core.Identity{Tenant: tid, Profile: "admin", ProfileKind: core.ProfileOwner, Principal: core.PrincipalID("admin:" + p.TokenID), Trust: core.TrustOwner, Origin: core.OriginAdmin}
	if err := hd.Assign(r.Context(), id, conv, core.PrincipalID(principal)); err != nil {
		switch {
		case errors.Is(err, handoff.ErrNotStaff):
			return nil, errStatus(http.StatusBadRequest, "principal must be a staff contact of this agent")
		case errors.Is(err, handoff.ErrNotActive):
			return nil, errStatus(http.StatusBadRequest, "the conversation is not with a person")
		}
		return nil, err
	}
	if src, ok := s.opts.Engine.(interface{ Events() *bus.Events }); ok && src.Events() != nil {
		src.Events().Publish(bus.Event{Kind: bus.HandoffAssigned, Identity: id, Conversation: string(conv), Reason: "manual", Ref: principal})
	}
	return map[string]any{"assigned": true, "conversation": string(conv), "principal": principal}, nil
}
