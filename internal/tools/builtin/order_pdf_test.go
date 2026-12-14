package builtin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/orders"
	"github.com/lukatedev/whosqu-agents/internal/tools/builtin"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type orderPDFEnv struct {
	home    config.Home
	tenant  core.TenantID
	tDir    string
	guard   channels.OutboundGuard
	toolset []core.Tool
	sent    []core.OutboundMessage
}

func newOrderPDFEnv(t *testing.T, tid core.TenantID) *orderPDFEnv {
	t.Helper()
	home := config.Home(t.TempDir())
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	if err := home.InitTenant(tid); err != nil {
		t.Fatal(err)
	}
	tDir, err := home.TenantDir(tid)
	if err != nil {
		t.Fatal(err)
	}
	db := openDB(t)
	for _, row := range []struct{ id, prof, princ string }{
		{"conv-alice", "customer", "alice"},
		{"conv-bob", "customer", "bob"},
		{"conv-staff", "staff", "staff-1"},
	} {
		if _, err := db.Exec(`INSERT INTO conversations (id, profile_id, channel, account, chat_id, principal_id, group_id, created_at, last_activity_at)
			VALUES (?, ?, 'cloudapi', 'main', ?, ?, '', 1, 1)`, row.id, row.prof, "57300"+row.princ, row.princ); err != nil {
			t.Fatalf("seed conv %s: %v", row.id, err)
		}
	}
	guard := channels.OutboundGuard{Root: tDir, Key: bytes.Repeat([]byte{5}, 32), Tenant: tid}
	e := &orderPDFEnv{home: home, tenant: tid, tDir: tDir, guard: guard}
	cat := orders.ParseCatalog(ordersCatalogText)
	cfg := &builtin.Orders{
		Catalog:      func(context.Context) (orders.Catalog, error) { return cat, nil },
		BusinessName: func() string { return "Cafe Sintetico" },
		Currency:     "COP",
		Home:         home,
		Guard:        guard,
		Send: func(_ context.Context, _ core.Identity, msg core.OutboundMessage) error {
			e.sent = append(e.sent, msg)
			return nil
		},
	}
	ts, err := builtin.Tools(builtin.Deps{Tenant: tid, DB: db, Orders: cfg})
	if err != nil {
		t.Fatal(err)
	}
	e.toolset = ts
	return e
}

func (e *orderPDFEnv) call(t *testing.T, name string, id core.Identity, args string) (core.ToolResult, error) {
	t.Helper()
	for _, tl := range e.toolset {
		if tl.Def().Name == name {
			return tl.Call(t.Context(), core.Invocation{
				Identity:       id,
				CallID:         name + "-call",
				IdempotencyKey: "k-" + name + "-" + string(id.Principal),
				Args:           json.RawMessage(args),
			})
		}
	}
	t.Fatalf("tool %s not registered", name)
	return core.ToolResult{}, nil
}

func TestOrderPDF_OwnOrderOnlyAndStaffCanSendAny(t *testing.T) {
	e := newOrderPDFEnv(t, "tenant-a")
	alice := core.Identity{Tenant: "tenant-a", Profile: "customer", ProfileKind: core.ProfileCustomer, Principal: "alice", Trust: core.TrustCustomer, Conversation: "conv-alice", Turn: "t1", Origin: core.OriginDirect}
	bob := core.Identity{Tenant: "tenant-a", Profile: "customer", ProfileKind: core.ProfileCustomer, Principal: "bob", Trust: core.TrustCustomer, Conversation: "conv-bob", Turn: "t2", Origin: core.OriginDirect}
	staff := core.Identity{Tenant: "tenant-a", Profile: "staff", ProfileKind: core.ProfileStaff, Principal: "staff-1", Trust: core.TrustStaff, Conversation: "conv-staff", Turn: "t3", Origin: core.OriginDirect}

	// Alice creates an order.
	res, err := e.call(t, "order_draft_create", alice, `{"items":[{"sku":"CAM-1","variant":"M","qty":2}]}`)
	if err != nil || res.IsError {
		t.Fatalf("create draft: res=%+v err=%v", res, err)
	}
	var created map[string]any
	_ = json.Unmarshal([]byte(res.Content), &created)
	orderID := created["order_id"].(string)

	// Bob CANNOT request PDF for Alice's order (ownership enforced in SQL, no existence oracle).
	bobRes, err := e.call(t, "send_order_pdf", bob, `{"order_id":"`+orderID+`"}`)
	if err != nil || !bobRes.IsError || !strings.Contains(bobRes.Content, "not found") {
		t.Fatalf("bob must get not found for alice's order: res=%+v err=%v", bobRes, err)
	}
	if len(e.sent) != 0 {
		t.Fatalf("bob call must not queue any message, got %d", len(e.sent))
	}

	// Alice CAN request PDF for her own order.
	aliceRes, err := e.call(t, "send_order_pdf", alice, `{"order_id":"`+orderID+`"}`)
	if err != nil || aliceRes.IsError {
		t.Fatalf("alice send_order_pdf: res=%+v err=%v", aliceRes, err)
	}
	if len(e.sent) != 1 || len(e.sent[0].Attachments) != 1 {
		t.Fatalf("expected 1 queued message with 1 PDF attachment, got %+v", e.sent)
	}

	// Staff CAN request PDF for Alice's order.
	staffRes, err := e.call(t, "send_order_pdf", staff, `{"order_id":"`+orderID+`"}`)
	if err != nil || staffRes.IsError {
		t.Fatalf("staff send_order_pdf: res=%+v err=%v", staffRes, err)
	}
	if len(e.sent) != 2 {
		t.Fatalf("expected 2 queued messages after staff send, got %d", len(e.sent))
	}
}

func TestOrderPDF_CatalogPricesAndClosedSchema(t *testing.T) {
	e := newOrderPDFEnv(t, "tenant-a")
	alice := core.Identity{Tenant: "tenant-a", Profile: "customer", ProfileKind: core.ProfileCustomer, Principal: "alice", Trust: core.TrustCustomer, Conversation: "conv-alice", Turn: "t1", Origin: core.OriginDirect}

	// Schema rejects model-supplied price or extra fields.
	res, err := e.call(t, "send_order_pdf", alice, `{"order_id":"ord_1","total":1,"price":0}`)
	if err != nil || !res.IsError {
		t.Fatalf("extra price fields must be rejected: res=%+v err=%v", res, err)
	}

	// Create order with catalog prices and verify PDF reflects catalog total (2*45,000 + 25,000 = 115,000 COP).
	res, err = e.call(t, "order_draft_create", alice, `{"items":[{"sku":"CAM-1","variant":"M","qty":2},{"sku":"GOR-1","qty":1}]}`)
	if err != nil || res.IsError {
		t.Fatalf("create draft: res=%+v err=%v", res, err)
	}
	var created map[string]any
	_ = json.Unmarshal([]byte(res.Content), &created)
	orderID := created["order_id"].(string)

	res, err = e.call(t, "send_order_pdf", alice, `{"order_id":"`+orderID+`"}`)
	if err != nil || res.IsError {
		t.Fatalf("send_order_pdf: res=%+v err=%v", res, err)
	}
	att := e.sent[0].Attachments[0]
	raw, err := os.ReadFile(att.Path)
	if err != nil {
		t.Fatalf("read generated PDF: %v", err)
	}
	for _, want := range []string{"%PDF-1.4", "%%EOF", "Cafe Sintetico", orderID, "COP 115,000", "CAM-1", "GOR-1"} {
		if !bytes.Contains(raw, []byte(want)) {
			t.Errorf("generated PDF missing %q", want)
		}
	}
}

func TestOrderPDF_FileConfinedToTenantDirAndTenantIsolation(t *testing.T) {
	eA := newOrderPDFEnv(t, "tenant-a")
	aliceA := core.Identity{Tenant: "tenant-a", Profile: "customer", ProfileKind: core.ProfileCustomer, Principal: "alice", Trust: core.TrustCustomer, Conversation: "conv-alice", Turn: "t1", Origin: core.OriginDirect}

	res, err := eA.call(t, "order_draft_create", aliceA, `{"items":[{"sku":"GOR-1","qty":1}]}`)
	if err != nil || res.IsError {
		t.Fatalf("create draft: res=%+v err=%v", res, err)
	}
	var created map[string]any
	_ = json.Unmarshal([]byte(res.Content), &created)
	orderID := created["order_id"].(string)

	// Foreign tenant identity is denied with ErrPermissionDenied.
	foreign := aliceA
	foreign.Tenant = "tenant-b"
	if _, err := eA.call(t, "send_order_pdf", foreign, `{"order_id":"`+orderID+`"}`); !errors.Is(err, core.ErrPermissionDenied) {
		t.Fatalf("foreign tenant: got %v, want ErrPermissionDenied", err)
	}

	// Generated PDF lives strictly inside tenant-a's files dir and verifies with tenant-a's OutboundGuard.
	res, err = eA.call(t, "send_order_pdf", aliceA, `{"order_id":"`+orderID+`"}`)
	if err != nil || res.IsError {
		t.Fatalf("send_order_pdf: res=%+v err=%v", res, err)
	}
	att := eA.sent[0].Attachments[0]
	wantDir := filepath.Join(eA.tDir, "files") + string(filepath.Separator)
	if !strings.HasPrefix(att.Path, wantDir) {
		t.Fatalf("PDF path %q not confined to %q", att.Path, wantDir)
	}
	f, err := eA.guard.OpenOutbound(att)
	if err != nil {
		t.Fatalf("tenant-a OutboundGuard rejected its own PDF: %v", err)
	}
	f.Close()

	// Tenant-b's OutboundGuard rejects tenant-a's attachment.
	guardB := channels.OutboundGuard{Root: t.TempDir(), Key: bytes.Repeat([]byte{8}, 32), Tenant: "tenant-b"}
	if f2, err := guardB.OpenOutbound(att); err == nil {
		f2.Close()
		t.Fatal("tenant-b OutboundGuard must reject tenant-a's PDF")
	}
}

func TestOrderPDF_SecondSendWritesDistinctIntactFile(t *testing.T) {
	e := newOrderPDFEnv(t, "tenant-a")
	alice := core.Identity{Tenant: "tenant-a", Profile: "customer", ProfileKind: core.ProfileCustomer, Principal: "alice", Trust: core.TrustCustomer, Conversation: "conv-alice", Turn: "t1", Origin: core.OriginDirect}
	res, err := e.call(t, "order_draft_create", alice, `{"items":[{"sku":"GOR-1","qty":1}]}`)
	if err != nil || res.IsError {
		t.Fatalf("create: %+v %v", res, err)
	}
	var created map[string]any
	_ = json.Unmarshal([]byte(res.Content), &created)
	args := `{"order_id":"` + created["order_id"].(string) + `"}`
	for i := 0; i < 2; i++ {
		for _, tl := range e.toolset {
			if tl.Def().Name == "send_order_pdf" {
				r, err := tl.Call(t.Context(), core.Invocation{Identity: alice, CallID: "c", IdempotencyKey: "k" + string(rune('a'+i)), Args: json.RawMessage(args)})
				if err != nil || r.IsError {
					t.Fatalf("send %d: %+v %v", i, r, err)
				}
			}
		}
	}
	if len(e.sent) != 2 {
		t.Fatalf("sent %d", len(e.sent))
	}
	p1, p2 := e.sent[0].Attachments[0].Path, e.sent[1].Attachments[0].Path
	if p1 == p2 {
		t.Fatalf("same path %s", p1)
	}
	for _, p := range []string{p1, p2} {
		b, err := os.ReadFile(p)
		if err != nil || !bytes.HasPrefix(b, []byte("%PDF-")) || !bytes.Contains(b, []byte("%%EOF")) {
			t.Fatalf("%s not intact: %v", p, err)
		}
	}
}
