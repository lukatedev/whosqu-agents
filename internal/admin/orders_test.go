package admin

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/orders"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type ordersAdminEnv struct {
	*payEnv
	order string
	appt  string
}

func setupOrdersAdmin(t *testing.T) *ordersAdminEnv {
	t.Helper()
	e := &ordersAdminEnv{payEnv: setupPayments(t)}
	db, rel, err := e.eng.Store().Tenant(t.Context(), "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	p := core.Profile{ID: "customer", TenantID: "tenant-a", Kind: core.ProfileCustomer}
	id, err := core.NewIdentity("tenant-a", p, "alice", core.TrustCustomer, core.OriginDirect, "c1", "t1")
	if err != nil {
		t.Fatal(err)
	}
	st := orders.New(db)
	o, err := st.CreateDraft(t.Context(), id, []orders.Item{{SKU: "DEMO-1", Name: "Demo", Qty: 2, UnitPrice: 1000}}, 2000, "COP", "nota")
	if err != nil {
		t.Fatal(err)
	}
	e.order = o.ID
	start := time.Now().UTC().Add(72 * time.Hour).Truncate(time.Hour)
	a, err := st.RequestAppointment(t.Context(), orders.AppointmentRequest{Identity: id, Service: "Servicio demo", Start: start, End: start.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	e.appt = a.ID
	return e
}

func (e *ordersAdminEnv) json(t *testing.T, tok, method, path, body string, want int) map[string]any {
	t.Helper()
	w := e.do(tok, method, path, body)
	if w.Code != want {
		t.Fatalf("%s %s: %d, want %d: %s", method, path, w.Code, want, w.Body.String())
	}
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	return m
}

func TestOrders_AdminListScopesAndRedactsForClient(t *testing.T) {
	e := setupOrdersAdmin(t)
	studio := e.json(t, e.studio, http.MethodGet, "/v1/agents/tenant-a/orders", "", 200)["orders"].([]any)
	if len(studio) != 1 {
		t.Fatalf("studio list: %v", studio)
	}
	row := studio[0].(map[string]any)
	if row["id"] != e.order || row["status"] != "draft" || row["total"] != "20.00" || row["contact_id"] != "alice" {
		t.Fatalf("studio row: %v", row)
	}
	client := e.json(t, e.clientA, http.MethodGet, "/v1/agents/tenant-a/orders?status=draft", "", 200)["orders"].([]any)[0].(map[string]any)
	if _, leaked := client["contact_id"]; leaked || client["id"] != e.order {
		t.Fatalf("client row: %v", client)
	}
	if got := e.json(t, e.studio, http.MethodGet, "/v1/agents/tenant-a/orders?status=paid", "", 200)["orders"].([]any); len(got) != 0 {
		t.Fatalf("status filter: %v", got)
	}
	e.json(t, e.studio, http.MethodGet, "/v1/agents/tenant-a/orders?status=bogus", "", 400)
	appts := e.json(t, e.clientA, http.MethodGet, "/v1/agents/tenant-a/appointments", "", 200)["appointments"].([]any)
	if len(appts) != 1 || appts[0].(map[string]any)["service"] != "Servicio demo" {
		t.Fatalf("appointments: %v", appts)
	}
	e.json(t, e.studio, http.MethodGet, "/v1/agents/tenant-a/appointments?status=bogus", "", 400)
}

func TestOrders_AdminTenantIsolation(t *testing.T) {
	e := setupOrdersAdmin(t)
	// Another agent's client and scoped studio token cannot list or move tenant-a's orders.
	for _, tok := range []string{e.clientB, e.scopedB} {
		if w := e.do(tok, http.MethodGet, "/v1/agents/tenant-a/orders", ""); w.Code != http.StatusForbidden && w.Code != http.StatusNotFound {
			t.Fatalf("cross-tenant list: %d", w.Code)
		}
		if w := e.do(tok, http.MethodPut, "/v1/agents/tenant-a/orders/"+e.order+"/status", `{"status":"confirmed"}`); w.Code != http.StatusForbidden && w.Code != http.StatusNotFound {
			t.Fatalf("cross-tenant transition: %d", w.Code)
		}
	}
	// The order of tenant-a does not exist for tenant-b.
	e.json(t, e.studio, http.MethodPut, "/v1/agents/tenant-b/orders/"+e.order+"/status", `{"status":"confirmed"}`, 404)
	if got := e.json(t, e.studio, http.MethodGet, "/v1/agents/tenant-b/orders", "", 200)["orders"].([]any); len(got) != 0 {
		t.Fatalf("tenant-b sees %v", got)
	}
	if m := e.json(t, e.studio, http.MethodGet, "/v1/agents/tenant-a/orders", "", 200); m["orders"].([]any)[0].(map[string]any)["status"] != "draft" {
		t.Fatalf("order changed: %v", m)
	}
}

func TestOrders_AdminStateMachineAndEvents(t *testing.T) {
	e := setupOrdersAdmin(t)
	put := func(tok, status string, want int) map[string]any {
		return e.json(t, tok, http.MethodPut, "/v1/agents/tenant-a/orders/"+e.order+"/status", `{"status":"`+status+`"}`, want)
	}
	put(e.studio, "shipped", 400) // draft cannot ship
	put(e.studio, "bogus", 400)   // unknown status
	put(e.studio, "confirmed", 200)
	put(e.studio, "paid", 200)
	put(e.studio, "draft", 400)
	put(e.studio, "shipped", 200)
	put(e.studio, "cancelled", 400)
	m := put(e.studio, "delivered", 200)
	if m["status"] != "delivered" {
		t.Fatalf("final: %v", m)
	}
	put(e.studio, "confirmed", 400)
	e.json(t, e.studio, http.MethodPut, "/v1/agents/tenant-a/orders/ord_nope/status", `{"status":"confirmed"}`, 404)
	// Unknown fields are refused.
	e.json(t, e.studio, http.MethodPut, "/v1/agents/tenant-a/orders/"+e.order+"/status", `{"status":"confirmed","contact":"bob"}`, 400)
	want := "order.status:confirmed,order.status:paid,order.status:shipped,order.status:delivered"
	if got := strings.Join(e.kinds(), ","); got != want {
		t.Fatalf("events %q, want %q", got, want)
	}
}

func TestAppointments_AdminStateMachine(t *testing.T) {
	e := setupOrdersAdmin(t)
	put := func(status string, want int) {
		e.json(t, e.studio, http.MethodPut, "/v1/agents/tenant-a/appointments/"+e.appt+"/status", `{"status":"`+status+`"}`, want)
	}
	put("done", 400)
	put("confirmed", 200)
	put("done", 200)
	put("cancelled", 400)
	e.json(t, e.studio, http.MethodPut, "/v1/agents/tenant-b/appointments/"+e.appt+"/status", `{"status":"confirmed"}`, 404)
	e.json(t, e.clientB, http.MethodPut, "/v1/agents/tenant-a/appointments/"+e.appt+"/status", `{"status":"cancelled"}`, 404)
}

// TestOrders_ClientCannotRunStaffTransitions: a client token may only cancel;
// every other transition needs studio. Cancelling stays within its own tenant.
func TestOrders_ClientCannotRunStaffTransitions(t *testing.T) {
	e := setupOrdersAdmin(t)
	op := "/v1/agents/tenant-a/orders/" + e.order + "/status"
	ap := "/v1/agents/tenant-a/appointments/" + e.appt + "/status"
	for _, st := range []string{"confirmed", "paid", "shipped", "delivered", "draft", "bogus"} {
		e.json(t, e.clientA, http.MethodPut, op, `{"status":"`+st+`"}`, 403)
	}
	for _, st := range []string{"confirmed", "done", "requested", "bogus"} {
		e.json(t, e.clientA, http.MethodPut, ap, `{"status":"`+st+`"}`, 403)
	}
	if m := e.json(t, e.studio, http.MethodGet, "/v1/agents/tenant-a/orders", "", 200); m["orders"].([]any)[0].(map[string]any)["status"] != "draft" {
		t.Fatalf("a refused client move changed the order: %v", m)
	}
	e.json(t, e.clientB, http.MethodPut, op, `{"status":"cancelled"}`, 404)
	if m := e.json(t, e.clientA, http.MethodPut, op, `{"status":"cancelled"}`, 200); m["status"] != "cancelled" {
		t.Fatalf("client cancel: %v", m)
	}
	if m := e.json(t, e.clientA, http.MethodPut, ap, `{"status":"cancelled"}`, 200); m["status"] != "cancelled" {
		t.Fatalf("client cancel appointment: %v", m)
	}
}
