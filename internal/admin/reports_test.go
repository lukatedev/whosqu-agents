package admin

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/analyst"
)

func TestSalesAnalyst_ReportRouteRolesAndIsolation(t *testing.T) {
	e := setupPayments(t)
	path := "/v1/agents/tenant-a/reports/sales"
	_, leadTok, err := CreateToken(t.Context(), e.eng.Store().Engine(), "lead", RoleLead)
	if err != nil {
		t.Fatal(err)
	}
	if w := e.do(leadTok, http.MethodGet, path, ""); w.Code != http.StatusForbidden {
		t.Fatalf("lead: %d, want 403", w.Code)
	}
	if w := e.do(e.clientA, http.MethodGet, path, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"report":null`) {
		t.Fatalf("no report yet: %d %s", w.Code, w.Body.String())
	}
	db, rel, err := e.eng.Store().Tenant(t.Context(), "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	if _, err := analyst.Save(t.Context(), db, analyst.Metrics{Day: "2026-12-14", Conversations: 6, Drafts: 2, Confirmed: 1, ConversionPercent: 50,
		TopProducts: []analyst.Product{{SKU: "PIZZA", Qty: 4}}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	for name, tok := range map[string]string{"studio": e.studio, "scoped studio": e.scopedA, "client": e.clientA} {
		w := e.do(tok, http.MethodGet, path, "")
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"day":"2026-12-14"`) || !strings.Contains(w.Body.String(), `"conversion_percent":50`) {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	missing := e.do(e.studio, http.MethodGet, "/v1/agents/missing/reports/sales", "")
	for name, tok := range map[string]string{"client of b": e.clientB, "studio scoped to b": e.scopedB} {
		w := e.do(tok, http.MethodGet, path, "")
		if w.Code != http.StatusNotFound || w.Body.String() != missing.Body.String() {
			t.Errorf("%s: %d %q", name, w.Code, w.Body.String())
		}
	}
}
