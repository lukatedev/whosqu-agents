package admin

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/ledger"
	"github.com/lukatedev/whosqu-agents/internal/memory"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func (s *Server) subjectRegistry() *assemble.SubjectRegistry {
	if s.opts.Engine != nil && s.opts.Engine.Subjects() != nil {
		return s.opts.Engine.Subjects()
	}
	return assemble.NewSubjectRegistry(s.opts.Home, s.engineDB, nil)
}

// resolveContact resolves a contact path parameter either as an exact contact
// primary key OR via strictly platform-qualified (platform, kind, value) lookup
// when ?platform= is provided, preventing cross-platform ID collisions (A16).
func resolveContact(ctx context.Context, db *sql.DB, raw, platform, kind string) (core.PrincipalID, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", assemble.ErrSubjectNotFound
	}
	if platform != "" {
		return assemble.FindSubject(ctx, db, platform, kind, raw)
	}
	var id string
	err := db.QueryRowContext(ctx, `SELECT id FROM contacts WHERE id = ?`, raw).Scan(&id)
	if err != nil {
		return "", assemble.ErrSubjectNotFound
	}
	return core.PrincipalID(id), nil
}

func (s *Server) handleListContacts(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	rows, err := db.QueryContext(r.Context(), `SELECT id, display_name, trust, consent_at, opt_out_at, created_at, vip
		FROM contacts ORDER BY created_at DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type contactRow struct {
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
		Trust       string `json:"trust"`
		ConsentAt   *int64 `json:"consent_at,omitempty"`
		OptOutAt    *int64 `json:"opt_out_at,omitempty"`
		CreatedAt   int64  `json:"created_at"`
		VIP         bool   `json:"vip"`
	}
	out := []contactRow{}
	for rows.Next() {
		var c contactRow
		var consent, optOut sql.NullInt64
		if err := rows.Scan(&c.ID, &c.DisplayName, &c.Trust, &consent, &optOut, &c.CreatedAt, &c.VIP); err != nil {
			return nil, err
		}
		if consent.Valid {
			v := consent.Int64
			c.ConsentAt = &v
		}
		if optOut.Valid {
			v := optOut.Int64
			c.OptOutAt = &v
		}
		out = append(out, c)
	}
	return map[string]any{"contacts": out}, rows.Err()
}

func (s *Server) handleExportContact(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	principal, err := resolveContact(r.Context(), db, r.PathValue("contact"), r.URL.Query().Get("platform"), r.URL.Query().Get("kind"))
	if err != nil {
		return nil, err
	}
	export, err := s.subjectRegistry().Export(r.Context(), tid, db, principal)
	if err != nil {
		return nil, err
	}
	if items, ok := export.Sections["memory"].([]memory.Item); ok {
		var view []memoryItemJSON
		if items != nil {
			view = make([]memoryItemJSON, len(items))
			for i, item := range items {
				view[i] = memoryItemJSON(item)
			}
		}
		export.Sections["memory"] = view
	}
	return export, nil
}

func (s *Server) handlePatchContact(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	var body struct {
		Name   string `json:"name"`
		OptOut *bool  `json:"opt_out"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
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
	rt, err := router.New(db, &router.Config{Tenant: tid})
	if err != nil {
		return nil, err
	}
	if body.Name != "" {
		if err := rt.Rename(r.Context(), principal, body.Name); err != nil {
			return nil, err
		}
	}
	if body.OptOut != nil {
		if s.opts.Home != "" {
			kind := ledger.OptIn
			if *body.OptOut {
				kind = ledger.OptOut
			}
			if err := ledger.Record(r.Context(), s.opts.Home, db, tid, principal, kind); err != nil {
				return nil, err
			}
		}
		if err := rt.SetOptOut(r.Context(), principal, *body.OptOut); err != nil {
			return nil, err
		}
	}
	return map[string]any{"contact": string(principal), "updated": true}, nil
}

func (s *Server) handleDeleteContact(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	principal, err := resolveContact(r.Context(), db, r.PathValue("contact"), r.URL.Query().Get("platform"), r.URL.Query().Get("kind"))
	if err != nil {
		return nil, err
	}
	if err := s.subjectRegistry().Erase(r.Context(), tid, db, principal); err != nil {
		return nil, err
	}
	return map[string]any{"contact": string(principal), "erased": true}, nil
}
