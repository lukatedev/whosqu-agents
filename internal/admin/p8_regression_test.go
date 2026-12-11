package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/internal/ledger"
	"github.com/lukatedev/whosqu-agents/internal/rag"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type p8Engine struct {
	EngineAPI
	kb        *rag.DB
	profile   core.Profile
	removeErr error
}

func (e p8Engine) KnowledgeBase(context.Context, core.TenantID) (*rag.DB, []core.Profile, func(), error) {
	return e.kb, []core.Profile{e.profile}, func() {}, nil
}

func (e p8Engine) RemoveAgent(ctx context.Context, id core.TenantID, cleanup ...func() error) error {
	if e.removeErr != nil {
		return e.removeErr
	}
	return e.EngineAPI.RemoveAgent(ctx, id, cleanup...)
}

func p8Request(t *testing.T, s *Server, token, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(method, "http://localhost"+path, bytes.NewReader(raw))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func p8Token(t *testing.T, s *Server) string {
	t.Helper()
	_, token, err := CreateToken(t.Context(), s.engineDB, "fixture", RoleStudio)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

type p8Brain struct {
	rag.Brain
	content []byte
	evals   int
}

func (b *p8Brain) Parse(_ context.Context, request brainclient.ParseRequest) (brainclient.ParseResponse, error) {
	b.content = request.Data
	return brainclient.ParseResponse{Title: request.Path, Markdown: "Synthetic document"}, nil
}

func (*p8Brain) Setup(context.Context, brainclient.SetupRequest) (brainclient.SetupResponse, error) {
	return brainclient.SetupResponse{Strategy: "heading", Chunks: []brainclient.Chunk{{Ordinal: 0, Text: "Synthetic document"}}}, nil
}

func (b *p8Brain) Eval(context.Context, brainclient.EvalRequest) (brainclient.EvalResponse, error) {
	b.evals++
	return brainclient.EvalResponse{Passed: false}, nil
}

func TestP8KnowledgeUploadKeepsFailedEvaluationDraftAndUsesInbox(t *testing.T) {
	home, eng, srv := setupTwoTenantEngine(t)
	dir, err := home.TenantDir("tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	db, release, err := eng.Store().Tenant(t.Context(), "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	profile := core.Profile{TenantID: "tenant-a", ID: "owner", Kind: core.ProfileOwner, Collections: []string{"catalog"}}
	brain := new(p8Brain)
	kb, err := rag.New(rag.Config{
		DB: db, Tenant: "tenant-a", Dir: dir, Profiles: map[core.ProfileID]core.Profile{"owner": profile}, Brain: brain,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := kb.SyncACL(t.Context()); err != nil {
		t.Fatal(err)
	}
	srv.opts.Engine = p8Engine{EngineAPI: eng, kb: kb, profile: profile}
	token := p8Token(t, srv)
	const path = "/v1/agents/tenant-a/kb"
	data := []byte{0x50, 0x4b, 0xff, 0x00}
	upload := func(collection, name string, content []byte) *httptest.ResponseRecorder {
		return p8Request(t, srv, token, http.MethodPost, path+"/upload",
			map[string]any{"collection": collection, "file_name": name, "content": content})
	}
	if w := upload("foreign", "data.docx", data); w.Code != http.StatusBadRequest {
		t.Fatalf("unconfigured collection: %d %s", w.Code, w.Body)
	}
	if w := upload("catalog", "data.exe", data); w.Code != http.StatusBadRequest {
		t.Fatalf("unapproved extension: %d %s", w.Code, w.Body)
	}
	if w := upload("catalog", "large.pdf", make([]byte, maxKBUploadBytes+1)); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized upload: %d %s", w.Code, w.Body)
	}
	w := upload("catalog", "data.docx", data)
	var doc rag.Document
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &doc) != nil || doc.Status != rag.StatusDraft || doc.ID == "" {
		t.Fatalf("upload = %d %s", w.Code, w.Body)
	}
	if !bytes.Equal(data, brain.content) {
		t.Fatalf("binary content changed: %x", brain.content)
	}
	stored, err := os.ReadFile(filepath.Join(dir, "inbox", "kb", "catalog", "data.docx"))
	if err != nil || !bytes.Equal(stored, data) {
		t.Fatalf("inbox bytes = %x, %v", stored, err)
	}
	if err := os.Symlink("data.docx", filepath.Join(dir, "inbox", "kb", "catalog", "link.docx")); err != nil {
		t.Fatal(err)
	}
	if w := upload("catalog", "link.docx", data); w.Code != http.StatusConflict {
		t.Fatalf("symlink upload = %d %s", w.Code, w.Body)
	}
	if w := p8Request(t, srv, token, http.MethodPost, path+"/ingest", nil); w.Code != http.StatusOK || brain.evals != 2 {
		t.Fatalf("inbox was not re-evaluated: %d %s evals=%d", w.Code, w.Body, brain.evals)
	}
	w = p8Request(t, srv, token, http.MethodGet, path, nil)
	var list struct {
		Documents []rag.Document `json:"documents"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &list) != nil ||
		len(list.Documents) != 1 || list.Documents[0].Status != rag.StatusDraft {
		t.Fatalf("list = %d %s", w.Code, w.Body)
	}
	if w := p8Request(t, srv, token, http.MethodDelete, path+"/"+list.Documents[0].ID, nil); w.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	if w := p8Request(t, srv, token, http.MethodGet, path, nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"documents":[]`) {
		t.Fatalf("deleted document still listed: %d %s", w.Code, w.Body)
	}
}

type p8Transport func(*http.Request) (*http.Response, error)

func (f p8Transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestP8KeyVerificationFailsClosedAndProbesReadOnly(t *testing.T) {
	_, _, s := setupTwoTenantEngine(t)
	token := p8Token(t, s)
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		path := "/v1/agents/tenant-a/keys/gemini"
		if method == http.MethodPost {
			path += "/verify"
		}
		if w := p8Request(t, s, token, method, path, map[string]string{"key": "fixture-secret"}); w.Code != http.StatusNotImplemented {
			t.Fatalf("%s without verifier: %d %s", method, w.Code, w.Body)
		}
	}
	verify := providerKeyVerifier(&http.Client{Transport: p8Transport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Hostname() != "generativelanguage.googleapis.com" ||
			r.Header.Get("X-Goog-Api-Key") != "fixture-secret" || !strings.HasSuffix(r.URL.Path, "/models") {
			t.Fatalf("unexpected probe %s %s", r.Method, r.URL)
		}
		return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader("fixture-secret"))}, nil
	})})
	if err := verify(t.Context(), "Gemini", "fixture-secret"); err == nil || strings.Contains(err.Error(), "fixture-secret") {
		t.Fatalf("probe result = %v", err)
	}
}

func TestP8DeleteAgentStopsOnBusyAndClearsTenantRowsAndHandle(t *testing.T) {
	home, eng, s := setupTwoTenantEngine(t)
	token := p8Token(t, s)
	path := "/v1/agents/tenant-a"
	dir, _ := home.TenantDir("tenant-a")
	s.opts.Engine = p8Engine{EngineAPI: eng, removeErr: engine.ErrLifecycleBusy}
	if w := p8Request(t, s, token, http.MethodDelete, path, nil); w.Code != http.StatusConflict {
		t.Fatalf("busy removal = %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE future_usage (tenant_id TEXT, marker TEXT)`,
		`INSERT INTO future_usage VALUES ('tenant-a','remove'), ('tenant-b','keep')`,
		`INSERT INTO usage_rollup (tenant_id, day, model) VALUES ('tenant-a', '2000-01-01','fake')`,
	} {
		if _, err := s.engineDB.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	_, scoped, err := CreateScopedToken(t.Context(), s.engineDB, "scoped", RoleStudio, "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	db, release, err := eng.Store().Tenant(t.Context(), "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	release()
	s.opts.Engine = eng
	if w := p8Request(t, s, token, http.MethodDelete, path, nil); w.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	if err := db.PingContext(t.Context()); err == nil {
		t.Fatal("tenant DB handle was retained")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory residue: %v", err)
	}
	for _, table := range []string{"usage_rollup", "admin_tokens", "future_usage", "support_requests"} {
		var n int
		if err := s.engineDB.QueryRowContext(t.Context(), fmt.Sprintf("SELECT count(*) FROM %s WHERE tenant_id = 'tenant-a'", table)).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s residue: %d %v", table, n, err)
		}
	}
	if w := p8Request(t, s, scoped, http.MethodGet, "/v1/status", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("deleted token still works: %d %s", w.Code, w.Body)
	}
}

func TestP8AdminRecordsAuditAfterClientCancellation(t *testing.T) {
	_, _, s := setupTwoTenantEngine(t)
	token := p8Token(t, s)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.handle("POST /v1/test-outcome", "studio-unscoped", func(*http.Request) (any, error) {
		cancel()
		return nil, errors.New("synthetic backend error")
	})
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/v1/test-outcome", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	var target string
	if err := s.engineDB.QueryRowContext(t.Context(), `SELECT target_redacted FROM admin_audit WHERE action = ?`, "POST /v1/test-outcome").Scan(&target); err != nil ||
		w.Code != http.StatusInternalServerError || !strings.Contains(target, "result=error status=500") {
		t.Fatalf("audit outcome = %q, %v, HTTP %d", target, err, w.Code)
	}
	if strings.Contains(w.Body.String(), "synthetic backend error") {
		t.Fatal("backend error leaked to client")
	}
}

// Regression for Finding #12: PATCH /v1/agents/{agent}/contacts/{contact} writes
// ledger.OptOut and ledger.OptIn entries to privacy-ledger.jsonl.
func TestAdminPatchContactRecordsOptOutAndOptInInPrivacyLedger(t *testing.T) {
	home, eng, s := setupTwoTenantEngine(t)
	token := p8Token(t, s)
	ctx := t.Context()

	db, rel, err := eng.Store().Tenant(ctx, "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO contacts (id, display_name, trust, created_at) VALUES ('c-patch', 'Synthetic User', 'customer', 1);
		INSERT INTO contact_identities (platform, kind, value, contact_id) VALUES ('whatsapp', 'phone', '573000000055', 'c-patch');
	`); err != nil {
		rel()
		t.Fatal(err)
	}
	rel()

	tTrue, tFalse := true, false
	if w := p8Request(t, s, token, http.MethodPatch, "/v1/agents/tenant-a/contacts/c-patch", map[string]any{"opt_out": &tTrue}); w.Code != http.StatusOK {
		t.Fatalf("patch opt_out=true: %d %s", w.Code, w.Body.String())
	}
	if w := p8Request(t, s, token, http.MethodPatch, "/v1/agents/tenant-a/contacts/c-patch", map[string]any{"opt_out": &tFalse}); w.Code != http.StatusOK {
		t.Fatalf("patch opt_out=false: %d %s", w.Code, w.Body.String())
	}

	entries, err := ledger.Read(ledger.Path(home))
	if err != nil {
		t.Fatalf("ledger.Read: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 ledger entries (opt_out + opt_in), got %d: %+v", len(entries), entries)
	}
	ids := []ledger.Identity{{Platform: "whatsapp", Kind: "phone", Value: "573000000055"}}
	if entries[0].Kind != ledger.OptOut || entries[0].Tenant != "tenant-a" || !entries[0].Matches("c-patch", ids) {
		t.Errorf("first ledger entry unexpected: %+v", entries[0])
	}
	if entries[1].Kind != ledger.OptIn || entries[1].Tenant != "tenant-a" || !entries[1].Matches("c-patch", ids) {
		t.Errorf("second ledger entry unexpected: %+v", entries[1])
	}
}

func TestAdminDeleteAgent_RetriesStagedDirectoryWhenTenantDirIsGone(t *testing.T) {
	home, _, s := setupTwoTenantEngine(t)
	token := p8Token(t, s)
	dir, _ := home.TenantDir("tenant-a")
	staged := filepath.Join(filepath.Dir(dir), ".deleting-tenant-a")
	if err := os.Rename(dir, staged); err != nil {
		t.Fatal(err)
	}
	if w := p8Request(t, s, token, http.MethodGet, "/v1/agents/tenant-a", nil); w.Code != http.StatusNotFound {
		t.Fatalf("GET with only staged dir = %d, want 404", w.Code)
	}
	if w := p8Request(t, s, token, http.MethodDelete, "/v1/agents/never-existed", nil); w.Code != http.StatusNotFound {
		t.Fatalf("unknown agent delete = %d, want 404", w.Code)
	}
	if w := p8Request(t, s, token, http.MethodDelete, "/v1/agents/tenant-a", nil); w.Code != http.StatusOK {
		t.Fatalf("retry delete = %d %s", w.Code, w.Body)
	}
	if _, err := os.Lstat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged directory residue: %v", err)
	}
}
