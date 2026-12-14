package assemble

import (
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/orders"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// TestOrders_SubjectExportAndErasureCoverOrdersAndAppointments proves Ley 1581
// export includes the subject's orders and appointments and complete erasure
// removes them (and only theirs).
func TestOrders_SubjectExportAndErasureCoverOrdersAndAppointments(t *testing.T) {
	f := newLey1581Fixture(t)
	ctx := t.Context()
	alice, bob := core.PrincipalID("c-ord-alice"), core.PrincipalID("c-ord-bob")
	f.seedContact(t, alice, "Cliente Sintetico Uno", "573001110001")
	f.seedContact(t, bob, "Cliente Sintetico Dos", "573001110002")
	st := orders.New(f.agentDB)
	ida, idb := f.directIdentity(t, alice), f.directIdentity(t, bob)
	ida.Conversation, idb.Conversation = "conv-ord-a", "conv-ord-b"
	if _, err := st.CreateDraft(ctx, ida, []orders.Item{{SKU: "DEMO-1", Qty: 2, UnitPrice: 1000}}, 2000, "COP", "nota sintetica"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateDraft(ctx, idb, []orders.Item{{SKU: "DEMO-2", Qty: 1}}, 0, "COP", ""); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Hour)
	if _, err := st.RequestAppointment(ctx, orders.AppointmentRequest{Identity: ida, Service: "Servicio demo", Start: start, End: start.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}

	exp, err := f.subjects.Export(ctx, f.tenant, f.agentDB, alice)
	if err != nil {
		t.Fatal(err)
	}
	sec, ok := exp.Sections["orders"].(map[string]any)
	if !ok {
		t.Fatalf("export has no orders section: %v", exp.Sections)
	}
	if len(sec["orders"].([]map[string]any)) != 1 || len(sec["appointments"].([]map[string]any)) != 1 {
		t.Fatalf("orders section: %v", sec)
	}
	if expB, err := f.subjects.Export(ctx, f.tenant, f.agentDB, bob); err != nil {
		t.Fatal(err)
	} else if got := expB.Sections["orders"].(map[string]any)["appointments"].([]map[string]any); len(got) != 0 {
		t.Fatalf("bob's export holds alice's appointment: %v", got)
	}

	if err := f.subjects.Erase(ctx, f.tenant, f.agentDB, alice); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"SELECT COUNT(*) FROM orders WHERE contact_id = 'c-ord-alice'",
		"SELECT COUNT(*) FROM appointments WHERE contact_id = 'c-ord-alice'",
	} {
		var n int
		if err := f.agentDB.QueryRowContext(ctx, q).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s = %d %v, want 0", q, n, err)
		}
	}
	var n int
	if err := f.agentDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM orders WHERE contact_id = 'c-ord-bob'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("bob's order after alice's erasure: %d %v", n, err)
	}
}
