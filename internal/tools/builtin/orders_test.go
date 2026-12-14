package builtin_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/orders"
	"github.com/lukatedev/whosqu-agents/internal/tools"
	"github.com/lukatedev/whosqu-agents/internal/tools/builtin"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const ordersCatalogText = `| Código | Producto | Precio | Variante | Categoría | Etiquetas |
|---|---|---|---|---|---|
| CAM-1 | Camiseta demo | $45.000 | S, M | ropa | verano |
| GOR-1 | Gorra demo | 25000 | | ropa | verano |
`

type ordersEnv struct {
	toolset []core.Tool
	events  []string
}

func newOrdersEnv(t *testing.T, hours *config.WeekHours) (*ordersEnv, *testing.T) {
	t.Helper()
	db := openDB(t)
	e := &ordersEnv{}
	cat := orders.ParseCatalog(ordersCatalogText)
	cfg := &builtin.Orders{
		Catalog: func(context.Context) (orders.Catalog, error) { return cat, nil },
		Publish: func(_ context.Context, _ core.Identity, kind, ref, reason string) {
			e.events = append(e.events, kind+":"+reason)
		},
	}
	if hours != nil {
		cfg.Hours = func() (config.WeekHours, bool) { return *hours, true }
	}
	ts, err := builtin.Tools(builtin.Deps{Tenant: tenant, DB: db, Orders: cfg})
	if err != nil {
		t.Fatal(err)
	}
	e.toolset = ts
	return e, t
}

func (e *ordersEnv) call(t *testing.T, name string, id core.Identity, args string, approved bool) (core.ToolResult, error) {
	t.Helper()
	for _, tl := range e.toolset {
		if tl.Def().Name == name {
			return tl.Call(t.Context(), core.Invocation{Identity: id, CallID: name, Args: json.RawMessage(args), Approved: approved})
		}
	}
	t.Fatalf("tool %s not registered", name)
	return core.ToolResult{}, nil
}

func (e *ordersEnv) ok(t *testing.T, name string, id core.Identity, args string) map[string]any {
	t.Helper()
	res, err := e.call(t, name, id, args, false)
	if err != nil || res.IsError {
		t.Fatalf("%s: %+v %v", name, res, err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(res.Content), &m); err != nil {
		t.Fatalf("%s: %q", name, res.Content)
	}
	return m
}

func ordProfile(kind core.ProfileKind) core.Profile {
	return core.Profile{ID: core.ProfileID(string(kind)), TenantID: tenant, Kind: kind}
}

func TestOrders_ToolContracts(t *testing.T) {
	e, _ := newOrdersEnv(t, nil)
	want := map[string]struct {
		effect core.Effect
		trust  core.Trust
	}{
		"order_draft_create":  {core.EffectWriteInternal, core.TrustCustomer},
		"order_draft_update":  {core.EffectWriteInternal, core.TrustCustomer},
		"order_status":        {core.EffectRead, core.TrustCustomer},
		"order_confirm":       {core.EffectWriteSensitive, core.TrustStaff},
		"appointment_request": {core.EffectWriteInternal, core.TrustCustomer},
		"appointment_confirm": {core.EffectWriteSensitive, core.TrustStaff},
		"appointment_cancel":  {core.EffectWriteSensitive, core.TrustStaff},
		"suggest_related":     {core.EffectRead, core.TrustCustomer},
	}
	seen := 0
	for _, tl := range e.toolset {
		def := tl.Def()
		w, ok := want[def.Name]
		if !ok {
			continue
		}
		seen++
		if def.Effect != w.effect || def.MinTrust != w.trust || def.AllowInJob || def.AllowInSubagent || def.Permission != def.Name {
			t.Errorf("%s contract: %+v", def.Name, def)
		}
		var schema map[string]any
		if err := json.Unmarshal(def.Schema, &schema); err != nil || schema["additionalProperties"] != false {
			t.Errorf("%s schema is not closed: %s", def.Name, def.Schema)
		}
	}
	if seen != len(want) {
		t.Fatalf("registered %d of %d order tools", seen, len(want))
	}
}

func TestOrders_PricesFromCatalogAndModelCannotSetThem(t *testing.T) {
	e, _ := newOrdersEnv(t, nil)
	alice := identity(t, ordProfile(core.ProfileCustomer), "alice", "c-alice", "t1", core.TrustCustomer)
	m := e.ok(t, "order_draft_create", alice, `{"items":[{"sku":"CAM-1","variant":"M","qty":2},{"sku":"GOR-1","qty":1}],"notes":"entregar en la tarde"}`)
	if m["total"] != "115000.00" || m["status"] != "draft" || m["priced"] != true {
		t.Fatalf("order: %v", m)
	}
	// A price, a status or an owner in the arguments is refused by the closed schema.
	for _, args := range []string{
		`{"items":[{"sku":"GOR-1","qty":1,"unit_price":1}]}`,
		`{"items":[{"sku":"GOR-1","qty":1}],"total":1}`,
		`{"items":[{"sku":"GOR-1","qty":1}],"contact":"bob"}`,
		`{"items":[{"sku":"GOR-1","qty":1}],"status":"confirmed"}`,
	} {
		if res, err := e.call(t, "order_draft_create", alice, args, false); err != nil || !res.IsError {
			t.Errorf("%s accepted: %+v %v", args, res, err)
		}
	}
	// Unknown sku or variant, and a missing variant, are refused with a message that names the options.
	for _, c := range []struct{ args, want string }{
		{`{"items":[{"sku":"NOPE","qty":1}]}`, "unknown sku"},
		{`{"items":[{"sku":"CAM-1","variant":"XXL","qty":1}]}`, "unknown variant"},
		{`{"items":[{"sku":"CAM-1","qty":1}]}`, "S, M"},
	} {
		res, err := e.call(t, "order_draft_create", alice, c.args, false)
		if err != nil || !res.IsError || !strings.Contains(res.Content, c.want) {
			t.Errorf("%s: %+v %v", c.args, res, err)
		}
	}
	// Updating the items reprices from the catalog.
	id := m["order_id"].(string)
	u := e.ok(t, "order_draft_update", alice, `{"order_id":"`+id+`","items":[{"sku":"GOR-1","qty":4}]}`)
	if u["total"] != "100000.00" {
		t.Fatalf("update: %v", u)
	}
	if len(e.events) != 1 || e.events[0] != "order.created:draft" {
		t.Fatalf("events: %v", e.events)
	}
}

func TestOrders_CustomerSeesOnlyOwnOrders(t *testing.T) {
	e, _ := newOrdersEnv(t, nil)
	p := ordProfile(core.ProfileCustomer)
	alice := identity(t, p, "alice", "c-alice", "t1", core.TrustCustomer)
	bob := identity(t, p, "bob", "c-bob", "t2", core.TrustCustomer)
	aliceOrder := e.ok(t, "order_draft_create", alice, `{"items":[{"sku":"GOR-1","qty":1}],"notes":"nota secreta de alice"}`)["order_id"].(string)

	missing, err := e.call(t, "order_status", bob, `{"order_id":"ord_doesnotexist"}`, false)
	if err != nil || !missing.IsError {
		t.Fatalf("unknown id: %+v %v", missing, err)
	}
	// Another customer's id answers exactly like an unknown one: no existence oracle.
	for _, c := range []struct{ tool, args string }{
		{"order_status", `{"order_id":"` + aliceOrder + `"}`},
		{"order_draft_update", `{"order_id":"` + aliceOrder + `","notes":"hackeado"}`},
		{"order_draft_update", `{"order_id":"` + aliceOrder + `","cancel":true}`},
	} {
		res, err := e.call(t, c.tool, bob, c.args, false)
		if err != nil || !res.IsError || res.Content != missing.Content {
			t.Errorf("bob %s on alice's order: %+v %v (unknown id says %q)", c.tool, res, err, missing.Content)
		}
	}
	if list := e.ok(t, "order_status", bob, `{}`)["orders"].([]any); len(list) != 0 {
		t.Fatalf("bob lists %d orders", len(list))
	}
	own := e.ok(t, "order_status", alice, `{"order_id":"`+aliceOrder+`"}`)
	if own["status"] != "draft" || own["notes"] != nil {
		t.Fatalf("alice own order: %v", own)
	}
	// Staff see any order, notes included, and that taints the turn.
	staff := identity(t, ordProfile(core.ProfileStaff), "staff-1", "c-staff", "t3", core.TrustStaff)
	res, err := e.call(t, "order_status", staff, `{"order_id":"`+aliceOrder+`"}`, false)
	if err != nil || res.IsError || !strings.Contains(res.Content, "nota secreta") || res.Trust > core.TrustCustomer {
		t.Fatalf("staff view: %+v %v", res, err)
	}
	// The cancel by the owner works and bob's earlier attempt did not.
	if m := e.ok(t, "order_draft_update", alice, `{"order_id":"`+aliceOrder+`","cancel":true}`); m["status"] != "cancelled" {
		t.Fatalf("cancel: %v", m)
	}
}

func TestOrders_ConfirmIsStaffOnlyAndTaintedNeedsApproval(t *testing.T) {
	e, _ := newOrdersEnv(t, nil)
	alice := identity(t, ordProfile(core.ProfileCustomer), "alice", "c-alice", "t1", core.TrustCustomer)
	staff := identity(t, ordProfile(core.ProfileStaff), "staff-1", "c-staff", "t3", core.TrustStaff)
	id := e.ok(t, "order_draft_create", alice, `{"items":[{"sku":"GOR-1","qty":1}]}`)["order_id"].(string)
	args := `{"order_id":"` + id + `"}`
	if _, err := e.call(t, "order_confirm", alice, args, false); !errors.Is(err, core.ErrPermissionDenied) {
		t.Fatalf("customer confirm: %v", err)
	}
	// A turn with untrusted content in context needs human approval first.
	tainted := tools.WithTaint(t.Context(), true)
	for _, tl := range e.toolset {
		if tl.Def().Name != "order_confirm" {
			continue
		}
		if _, err := tl.Call(tainted, core.Invocation{Identity: staff, CallID: "c", Args: json.RawMessage(args)}); !errors.Is(err, core.ErrApprovalRequired) {
			t.Fatalf("tainted confirm: %v", err)
		}
	}
	m := e.ok(t, "order_confirm", staff, args)
	if m["status"] != "confirmed" {
		t.Fatalf("confirm: %v", m)
	}
	// The state machine still applies: confirming twice fails.
	if res, err := e.call(t, "order_confirm", staff, args, false); err != nil || !res.IsError {
		t.Fatalf("second confirm: %+v %v", res, err)
	}
	// The customer cannot edit it anymore.
	if res, err := e.call(t, "order_draft_update", alice, `{"order_id":"`+id+`","notes":"x"}`, false); err != nil || !res.IsError {
		t.Fatalf("edit after confirm: %+v %v", res, err)
	}
	if got := strings.Join(e.events, ","); got != "order.created:draft,order.status:confirmed" {
		t.Fatalf("events: %s", got)
	}
}

func TestOrders_ToolRefusesOtherTenantIdentity(t *testing.T) {
	e, _ := newOrdersEnv(t, nil)
	other := core.Profile{ID: "customer", TenantID: "other-tenant", Kind: core.ProfileCustomer}
	id, err := core.NewIdentity("other-tenant", other, "alice", core.TrustCustomer, core.OriginDirect, "c1", "t1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.call(t, "order_draft_create", id, `{"items":[{"sku":"GOR-1","qty":1}]}`, false); !errors.Is(err, core.ErrPermissionDenied) {
		t.Fatalf("foreign tenant: %v", err)
	}
}

func TestOrders_SuggestRelatedMaxThreeFromCatalog(t *testing.T) {
	e, _ := newOrdersEnv(t, nil)
	alice := identity(t, ordProfile(core.ProfileCustomer), "alice", "c-alice", "t1", core.TrustCustomer)
	m := e.ok(t, "suggest_related", alice, `{"sku":"CAM-1"}`)
	rel := m["related"].([]any)
	if len(rel) != 1 || rel[0].(map[string]any)["sku"] != "GOR-1" || rel[0].(map[string]any)["price"] != "25000.00" {
		t.Fatalf("related: %v", m)
	}
	if m := e.ok(t, "suggest_related", alice, `{"sku":"UNKNOWN"}`); len(m["related"].([]any)) != 0 {
		t.Fatalf("unknown sku: %v", m)
	}
}

func TestAppointments_ToolChecksHoursOverlapAndStaffConfirms(t *testing.T) {
	hours := config.WeekHours{
		Monday: config.DayHours{Open: "09:00", Close: "17:00"}, Tuesday: config.DayHours{Open: "09:00", Close: "17:00"},
		Wednesday: config.DayHours{Open: "09:00", Close: "17:00"}, Thursday: config.DayHours{Open: "09:00", Close: "17:00"},
		Friday: config.DayHours{Open: "09:00", Close: "17:00"}, Saturday: config.DayHours{Closed: true}, Sunday: config.DayHours{Closed: true},
	}
	e, _ := newOrdersEnv(t, &hours)
	p := ordProfile(core.ProfileCustomer)
	alice := identity(t, p, "alice", "c-alice", "t1", core.TrustCustomer)
	bob := identity(t, p, "bob", "c-bob", "t2", core.TrustCustomer)
	day := time.Now().UTC().AddDate(0, 0, 1)
	for day.Weekday() != time.Monday {
		day = day.AddDate(0, 0, 1)
	}
	at := func(h string) string { return day.Format("2006-01-02") + " " + h }
	m := e.ok(t, "appointment_request", alice, `{"service":"Corte","starts_at":"`+at("10:00")+`","duration_minutes":60}`)
	if m["status"] != "requested" {
		t.Fatalf("request: %v", m)
	}
	for name, args := range map[string]string{
		"overlap":     `{"service":"Corte","starts_at":"` + at("10:30") + `"}`,
		"closed":      `{"service":"Corte","starts_at":"` + at("20:00") + `"}`,
		"bad time":    `{"service":"Corte","starts_at":"mañana"}`,
		"extra field": `{"service":"Corte","starts_at":"` + at("12:00") + `","status":"confirmed"}`,
	} {
		if res, err := e.call(t, "appointment_request", bob, args, false); err != nil || !res.IsError {
			t.Errorf("%s accepted: %+v %v", name, res, err)
		}
	}
	id := m["appointment_id"].(string)
	if _, err := e.call(t, "appointment_confirm", bob, `{"appointment_id":"`+id+`"}`, false); !errors.Is(err, core.ErrPermissionDenied) {
		t.Fatalf("customer confirm: %v", err)
	}
	staff := identity(t, ordProfile(core.ProfileStaff), "staff-1", "c-staff", "t3", core.TrustStaff)
	if c := e.ok(t, "appointment_confirm", staff, `{"appointment_id":"`+id+`"}`); c["status"] != "confirmed" {
		t.Fatalf("confirm: %v", c)
	}
	if c := e.ok(t, "appointment_cancel", staff, `{"appointment_id":"`+id+`"}`); c["status"] != "cancelled" {
		t.Fatalf("cancel: %v", c)
	}
	if got := strings.Join(e.events, ","); got != "appointment.requested:requested" {
		t.Fatalf("events: %s", got)
	}
}

// A below-staff call without a contact identity must fail closed, never list everything.
func TestOrders_EmptyPrincipalBelowStaffFailsClosed(t *testing.T) {
	e, _ := newOrdersEnv(t, nil)
	p := ordProfile(core.ProfileCustomer)
	alice := identity(t, p, "alice", "c-alice", "t1", core.TrustCustomer)
	e.ok(t, "order_draft_create", alice, `{"items":[{"sku":"GOR-1","qty":1}]}`)
	anon := alice
	anon.Principal = ""
	for _, c := range []struct{ tool, args string }{
		{"order_status", `{}`},
		{"order_draft_update", `{"order_id":"ord_x","cancel":true}`},
	} {
		res, err := e.call(t, c.tool, anon, c.args, false)
		if err == nil && !res.IsError {
			t.Fatalf("%s with empty principal succeeded: %+v", c.tool, res)
		}
		if strings.Contains(res.Content, "GOR-1") {
			t.Fatalf("%s leaked an order: %s", c.tool, res.Content)
		}
	}
}
