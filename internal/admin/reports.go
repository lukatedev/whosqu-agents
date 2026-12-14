package admin

import (
	"net/http"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/analyst"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// registerReportRoutes serves the stored daily sales report (studio and client).
func (s *Server) registerReportRoutes() {
	s.handle("GET /v1/agents/{agent}/reports/sales", "studio,client", s.handleSalesReport)
}

// handleSalesReport returns the latest stored sales report of the path agent:
// counts, product codes and a rating average only, never customer text.
func (s *Server) handleSalesReport(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	rep, found, err := analyst.Latest(r.Context(), db)
	if err != nil {
		return nil, err
	}
	if !found {
		return map[string]any{"report": nil}, nil
	}
	return map[string]any{"report": map[string]any{
		"day":        rep.Day,
		"created_at": rep.CreatedAt.Format(time.RFC3339),
		"metrics":    rep.Metrics,
	}}, nil
}
