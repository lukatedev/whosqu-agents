package admin

import (
	"net/http"

	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// handleSetContactVIP flags or unflags a contact as VIP. Studio and client
// tokens may call it (a client token only on its own agent): the flag only
// raises the priority of notifications and escalations, never trust or tools.
func (s *Server) handleSetContactVIP(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	var body struct {
		VIP *bool `json:"vip"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	if body.VIP == nil {
		return nil, errStatus(http.StatusBadRequest, "vip (true or false) is required")
	}
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	principal, err := resolveContact(r.Context(), db, r.PathValue("contact"), r.URL.Query().Get("platform"), r.URL.Query().Get("kind"))
	if err != nil {
		return nil, err
	}
	v := 0
	if *body.VIP {
		v = 1
	}
	res, err := db.ExecContext(r.Context(), `UPDATE contacts SET vip = ? WHERE id = ?`, v, string(principal))
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return nil, assemble.ErrSubjectNotFound
	}
	return map[string]any{"contact": string(principal), "vip": *body.VIP}, nil
}
