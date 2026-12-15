package admin

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// campaignEnv is setupPayments with a consent notice configured and alice
// (consenting, fake channel) in the segment tag "mayorista".
func campaignEnv(t *testing.T) *payEnv {
	t.Helper()
	e := setupPayments(t)
	dir, err := e.eng.Home().TenantDir("tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "runtime.yaml"), []byte("consent:\n  enabled: true\n  version: v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.eng.Reload(t.Context(), "tenant-a"); err != nil {
		t.Fatal(err)
	}
	db, rel, err := e.eng.Store().Tenant(t.Context(), "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	if _, err := db.Exec("UPDATE contacts SET consent_at = 1, consent_version = 'v1' WHERE id = 'alice'"); err != nil {
		t.Fatal(err)
	}
	if w := e.do(e.studio, http.MethodPut, "/v1/agents/tenant-a/contacts/alice/tags", `{"tags":["mayorista"]}`); w.Code != http.StatusOK {
		t.Fatalf("tags: %d %s", w.Code, w.Body.String())
	}
	return e
}

const campaignBodyOK = `{"segment":{"tag":"mayorista"},"text":"Hola, hay descuentos","dry_run":true}`

func TestCampaigns_ClientAndLeadTokensAreForbidden(t *testing.T) {
	e := campaignEnv(t)
	_, leadTok, err := CreateToken(t.Context(), e.eng.Store().Engine(), "lead", RoleLead)
	if err != nil {
		t.Fatal(err)
	}
	for name, tok := range map[string]string{"client": e.clientA, "lead": leadTok} {
		for _, rq := range []struct{ method, path, body string }{
			{http.MethodPost, "/v1/agents/tenant-a/campaigns", campaignBodyOK},
			{http.MethodGet, "/v1/agents/tenant-a/campaigns/cmp_x", ""},
			{http.MethodPut, "/v1/agents/tenant-a/contacts/alice/tags", `{"tags":["x"]}`},
		} {
			if w := e.do(tok, rq.method, rq.path, rq.body); w.Code != http.StatusForbidden {
				t.Errorf("%s %s %s: %d, want 403", name, rq.method, rq.path, w.Code)
			}
		}
	}
	if w := e.do(e.studio, http.MethodPost, "/v1/agents/tenant-a/campaigns", campaignBodyOK); w.Code != http.StatusOK {
		t.Fatalf("studio: %d %s", w.Code, w.Body.String())
	}
}

func TestCampaigns_TenantIsolation(t *testing.T) {
	e := campaignEnv(t)
	missing := e.do(e.studio, http.MethodPost, "/v1/agents/missing/campaigns", campaignBodyOK)
	for name, tok := range map[string]string{"studio scoped to b": e.scopedB, "client of b": e.clientB} {
		w := e.do(tok, http.MethodPost, "/v1/agents/tenant-a/campaigns", campaignBodyOK)
		if name == "client of b" {
			if w.Code != http.StatusForbidden && w.Code != http.StatusNotFound {
				t.Errorf("%s: %d", name, w.Code)
			}
			continue
		}
		if w.Code != http.StatusNotFound || w.Body.String() != missing.Body.String() {
			t.Errorf("%s: %d %q", name, w.Code, w.Body.String())
		}
	}
	// A campaign of tenant-a is invisible through tenant-b's path.
	w := e.do(e.studio, http.MethodPost, "/v1/agents/tenant-a/campaigns", `{"key":"solo-a","segment":{"tag":"mayorista"},"text":"Hola","confirm":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("send: %d %s", w.Code, w.Body.String())
	}
	if w := e.do(e.studio, http.MethodGet, "/v1/agents/tenant-b/campaigns/cmp_solo-a", ""); w.Code != http.StatusNotFound {
		t.Fatalf("foreign campaign status: %d", w.Code)
	}
	if w := e.do(e.studio, http.MethodGet, "/v1/agents/tenant-a/campaigns/cmp_solo-a", ""); w.Code != http.StatusOK {
		t.Fatalf("own campaign status: %d", w.Code)
	}
}

func TestCampaigns_DryRunReturnsTheCountOnly(t *testing.T) {
	e := campaignEnv(t)
	w := e.do(e.studio, http.MethodPost, "/v1/agents/tenant-a/campaigns", campaignBodyOK)
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["dry_run"] != true || got["recipients"] != float64(1) || len(got) != 2 {
		t.Fatalf("dry run body: %v", got)
	}
	if strings.Contains(w.Body.String(), "alice") {
		t.Fatalf("dry run names a contact: %s", w.Body.String())
	}
}

func TestCampaigns_BadRequestsAreRefused(t *testing.T) {
	e := campaignEnv(t)
	for name, body := range map[string]string{
		"no confirm":        `{"segment":{"tag":"mayorista"},"text":"Hola"}`,
		"empty segment":     `{"segment":{},"text":"Hola","confirm":true}`,
		"unknown field":     `{"segment":{"tag":"mayorista"},"text":"Hola","confirm":true,"tenant":"tenant-b"}`,
		"unknown filter":    `{"segment":{"name":"Alice"},"text":"Hola","confirm":true}`,
		"bad status filter": `{"segment":{"order_status":"refunded"},"text":"Hola","confirm":true}`,
		"no text":           `{"segment":{"tag":"mayorista"},"confirm":true}`,
	} {
		if w := e.do(e.studio, http.MethodPost, "/v1/agents/tenant-a/campaigns", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, w.Code, w.Body.String())
		}
	}
	if w := e.do(e.studio, http.MethodPut, "/v1/agents/tenant-a/contacts/alice/tags", `{"tags":["Con Espacios"]}`); w.Code != http.StatusBadRequest {
		t.Errorf("bad tag: %d", w.Code)
	}
	if w := e.do(e.studio, http.MethodPut, "/v1/agents/tenant-a/contacts/nobody/tags", `{"tags":[]}`); w.Code != http.StatusNotFound {
		t.Errorf("unknown contact: %d", w.Code)
	}
}

func TestCampaigns_ConfirmIsIdempotentAndAuditedWithCountsOnly(t *testing.T) {
	e := campaignEnv(t)
	body := `{"key":"navidad","segment":{"tag":"mayorista"},"text":"TEXTO-DE-CAMPANA-SECRETO","confirm":true}`
	var first, second string
	for i, dst := range []*string{&first, &second} {
		w := e.do(e.studio, http.MethodPost, "/v1/agents/tenant-a/campaigns", body)
		if w.Code != http.StatusOK {
			t.Fatalf("send %d: %d %s", i, w.Code, w.Body.String())
		}
		*dst = w.Body.String()
	}
	if first != second {
		t.Fatalf("a repeated confirmation changed the result:\n%s\n%s", first, second)
	}
	// The fake channel is not a trusted outreach channel, so the contact is
	// skipped, never queued; the status says so with counts only.
	// Campaigns send in the background (engine tests cover the sender and its
	// skip reasons); this offline engine never runs it, so the campaign stays
	// pending and the status still carries counts only.
	w := e.do(e.studio, http.MethodGet, "/v1/agents/tenant-a/campaigns/cmp_navidad", "")
	var st struct {
		Total, Queued, Skipped, Pending int
		Status                          string
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &st) != nil || st.Total != 1 || st.Queued != 0 || st.Pending != 1 || st.Status != "sending" {
		t.Fatalf("status: %d %s", w.Code, w.Body.String())
	}
	var rows string
	if err := e.srv.engineDB.QueryRow(`SELECT group_concat(action || ' ' || target_redacted, char(10)) FROM admin_audit WHERE action LIKE 'campaigns.%' OR target_redacted LIKE '%campaigns%'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rows, "recipients=1") || strings.Contains(rows, "SECRETO") || strings.Contains(rows, "alice") {
		t.Fatalf("audit rows: %s", rows)
	}
}
