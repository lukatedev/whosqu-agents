package catmedia_test

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/lukatedev/whosqu-agents/internal/budget"
	"github.com/lukatedev/whosqu-agents/internal/catmedia"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/gateway"
	"github.com/lukatedev/whosqu-agents/internal/media"
	"github.com/lukatedev/whosqu-agents/internal/plan"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

type tagStore struct {
	engine  *sql.DB
	tenants map[core.TenantID]*sql.DB
}

func (s tagStore) Engine() *sql.DB { return s.engine }
func (s tagStore) Tenant(_ context.Context, id core.TenantID) (*sql.DB, func(), error) {
	if db := s.tenants[id]; db != nil {
		return db, func() {}, nil
	}
	return nil, nil, core.ErrNotFound
}
func (tagStore) SyncTenant(context.Context, core.Tenant) error { return core.ErrPermissionDenied }
func (tagStore) Close() error                                  { return nil }

func tagDB(t *testing.T, kind migrations.Kind) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	files, err := migrations.Files(kind)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if _, err := db.ExecContext(t.Context(), f.SQL); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestCatalogAutotag_ChargesBudget(t *testing.T) {
	home := config.Home(t.TempDir())
	p := core.Profile{ID: "owner", TenantID: "catalog-test", Kind: core.ProfileOwner}
	if err := home.InitTenant(p.TenantID, p.ID); err != nil {
		t.Fatal(err)
	}
	id, err := core.NewIdentity(p.TenantID, p, "job:tag", core.TrustOwner, core.OriginJob, "", "turn")
	if err != nil {
		t.Fatal(err)
	}
	base, _ := home.TenantDir(p.TenantID)
	if err := os.Mkdir(filepath.Join(base, catmedia.Dir), 0o700); err != nil {
		t.Fatal(err)
	}
	png := append([]byte("\x89PNG\r\n\x1a\n"), []byte("synthetic-image-bytes")...)
	if err := os.WriteFile(filepath.Join(base, catmedia.Dir, "bag.png"), png, 0o600); err != nil {
		t.Fatal(err)
	}
	index := "items:\n- id: bag-image\n  product: Demo bag\n  kind: image\n  file: bag.png\n"
	if err := os.WriteFile(filepath.Join(base, catmedia.Dir, catmedia.IndexFile), []byte(index), 0o600); err != nil {
		t.Fatal(err)
	}
	var sawImage bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		sawImage = strings.Contains(string(raw), "data:image/png;base64,")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"blue, bag"}}],"usage":{"prompt_tokens":1000,"completion_tokens":20}}`)
	}))
	defer server.Close()
	store := tagStore{engine: tagDB(t, migrations.KindEngine), tenants: map[core.TenantID]*sql.DB{id.Tenant: tagDB(t, migrations.KindAgent)}}
	tenant := core.Tenant{ID: id.Tenant, Timezone: "UTC", Plan: "fixture"}
	b, err := budget.New(store, tenant, budget.Config{HostDailyMicroUSD: 1_000_000})
	if err != nil {
		t.Fatal(err)
	}
	pl, err := plan.New(store, extfake.NewPlanCatalog(ext.PlanSpec{Name: "fixture"}), tenant, plan.Config{})
	if err != nil {
		t.Fatal(err)
	}
	profile := core.Profile{ID: id.Profile, TenantID: id.Tenant, Kind: core.ProfileOwner, Models: []string{"openai/tagger"}}
	resolver := extfake.NewTenantSecretResolver()
	resolver.SetTenantSecret(id.Tenant, "fixture", "synthetic-key")
	gw, err := gateway.New(gateway.Config{
		Tenants: map[core.TenantID]gateway.TenantConfig{id.Tenant: {Budget: b, Plan: pl, Profiles: []core.Profile{profile},
			Providers: map[string]gateway.ProviderSpec{"openai": {Kind: "openai", SecretRef: "fixture", BaseURL: server.URL}}}},
		Secrets: resolver, Prices: map[string]gateway.Price{"openai/tagger": {Date: "2026-11-27", Input: 1_000_000, Output: 1_000_000}},
		AllowLoopbackEndpoints: true, Attachments: media.Reader(home),
	})
	if err != nil {
		t.Fatal(err)
	}
	tg := catmedia.Tagger{Home: home, Tenant: id.Tenant, Gateway: gw, Identity: id, Models: []string{"openai/tagger"},
		Priced: func(m string) bool { return m == "openai/tagger" }}
	rep, err := tg.Run(t.Context())
	if err != nil || rep.Tagged != 1 || rep.Failed != 0 {
		t.Fatalf("run: %+v %v", rep, err)
	}
	if !sawImage {
		t.Fatal("the provider did not receive the catalog image")
	}
	var state string
	var spent int64
	if err := store.tenants[id.Tenant].QueryRow("SELECT state FROM budget_reservations").Scan(&state); err != nil || state != "settled" {
		t.Fatalf("reservation: %q %v", state, err)
	}
	if err := store.Engine().QueryRow("SELECT cost_micro_usd FROM host_budget_day").Scan(&spent); err != nil || spent <= 0 {
		t.Fatalf("host spend = %d, %v", spent, err)
	}
	lib, _ := catmedia.Open(home, id.Tenant)
	if it, _ := lib.Get("bag-image"); strings.Join(it.Tags, "|") != "blue|bag" {
		t.Fatalf("tags = %q", it.Tags)
	}
}
