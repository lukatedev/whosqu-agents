package builtin_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/analyst"
	"github.com/lukatedev/whosqu-agents/internal/tools/builtin"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestSalesAnalyst_OwnerToolReturnsLatestReportOwnerOnly(t *testing.T) {
	db := openDB(t)
	r := ownerRegistry(t, tenant, db)
	owner := ownerID(t, tenant, core.TrustOwner)

	res, err := callOwner(t, r, owner, tenant, "owner_sales_report", "{}")
	if err != nil || res.IsError || !strings.Contains(res.Content, "no sales report yet") {
		t.Fatalf("empty: %v %+v", err, res)
	}
	now := time.Now()
	for i, day := range []string{"2026-12-13", "2026-12-14"} {
		if _, err := analyst.Save(t.Context(), db, analyst.Metrics{Day: day, Conversations: 10 + i, TopProducts: []analyst.Product{{SKU: "PIZZA", Qty: 3}}}, now); err != nil {
			t.Fatal(err)
		}
	}
	res, err = callOwner(t, r, owner, tenant, "owner_sales_report", "{}")
	if err != nil || res.IsError {
		t.Fatalf("latest: %v %+v", err, res)
	}
	var out struct {
		Report analyst.Metrics `json:"report"`
	}
	if err := json.Unmarshal([]byte(res.Content), &out); err != nil || out.Report.Day != "2026-12-14" || out.Report.Conversations != 11 {
		t.Fatalf("latest = %s %v", res.Content, err)
	}
	for _, trust := range []core.Trust{core.TrustUntrusted, core.TrustCustomer, core.TrustStaff} {
		id := ownerID(t, tenant, trust)
		if tl, ok := r.Get(id, ownerProfile(tenant), "owner_sales_report"); ok {
			if _, err := tl.Call(t.Context(), core.Invocation{Identity: id, CallID: "c", Args: json.RawMessage("{}")}); !errors.Is(err, core.ErrPermissionDenied) {
				t.Errorf("trust %v: %v", trust, err)
			}
		}
	}
	def, _ := r.Def("owner_sales_report")
	if def.Effect != core.EffectRead || def.MinTrust != core.TrustOwner || def.AllowInJob || def.AllowInSubagent || def.AlwaysApprove {
		t.Errorf("contract: %+v", def)
	}
}

func briefing(t *testing.T, db *sql.DB, now time.Time) (string, error) {
	t.Helper()
	return builtin.OwnerBriefing(t.Context(), db, now)
}

func TestSalesAnalyst_BriefingGetsOneLineOnlyWhenReportIsFresh(t *testing.T) {
	db := openDB(t)
	now := time.Now()
	text, err := briefing(t, db, now)
	if err != nil || strings.Contains(text, "Ventas (informe") {
		t.Fatalf("no report: %q %v", text, err)
	}
	if _, err := analyst.Save(t.Context(), db, analyst.Metrics{Day: "2026-12-14", Conversations: 7}, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	text, err = briefing(t, db, now)
	if err != nil || strings.Count(text, "Ventas (informe 2026-12-14)") != 1 {
		t.Fatalf("fresh report: %q %v", text, err)
	}
	text, _ = briefing(t, db, now.Add(48*time.Hour))
	if strings.Contains(text, "Ventas (informe") {
		t.Fatalf("stale report quoted: %q", text)
	}
}
