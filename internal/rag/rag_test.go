package rag

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type testBrain struct {
	Brain // Unused methods fail the test if unexpectedly invoked.
	calls int
}

func (b *testBrain) Parse(_ context.Context, req brainclient.ParseRequest) (brainclient.ParseResponse, error) {
	b.calls++
	return brainclient.ParseResponse{Title: "Synthetic manual", Markdown: string(req.Data)}, nil
}

func (b *testBrain) Chunk(_ context.Context, req brainclient.ChunkRequest) ([]brainclient.Chunk, error) {
	b.calls++
	return []brainclient.Chunk{{Text: req.Markdown}}, nil
}

func (b *testBrain) ChatImport(_ context.Context, req brainclient.ChatImportRequest) (brainclient.ChatImportResponse, error) {
	b.calls++
	out := brainclient.ChatImportResponse{SHA256: req.Cursor.SHA256, Cursor: *req.Cursor, TotalLines: 1}
	if out.Cursor.Line == 0 {
		out.Cursor.Line = 1
		out.Messages = []brainclient.ChatMessage{{Line: 1, Sender: "Sample", Text: string(req.Data)}}
	}
	return out, nil
}

func TestRAGOperatorAndChatImport_EnforcesProfileAndOwnerTrust(t *testing.T) {
	const tenant core.TenantID = "synthetic"
	ctx := t.Context()
	root := t.TempDir()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(root, "agent.db")+
		"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	files, err := migrations.AgentFiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if _, err := db.ExecContext(ctx, file.SQL); err != nil {
			t.Fatal(err)
		}
	}
	profiles := map[core.ProfileID]core.Profile{
		"owner":  {ID: "owner", TenantID: tenant, Kind: core.ProfileOwner, Collections: []string{"private", "catalog"}},
		"other":  {ID: "other", TenantID: tenant, Kind: core.ProfileOwner},
		"public": {ID: "public", TenantID: tenant, Kind: core.ProfilePublic, Collections: []string{"catalog"}},
	}
	brain := &testBrain{}
	rag, err := New(Config{DB: db, Tenant: tenant, Profiles: profiles, Brain: brain, Dir: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := rag.SyncACL(ctx); err != nil {
		t.Fatal(err)
	}
	makeID := func(profile core.ProfileID, trust core.Trust) core.Identity {
		t.Helper()
		id, err := core.NewIdentity(tenant, profiles[profile], "synthetic-principal", trust, core.OriginDirect, "", "")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	write := func(rel, data string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("inbox/manual.md", "Synthetic ceramic manual")
	write("inbox/chats/owner/export.txt", "Synthetic chat")
	owner := makeID("owner", core.TrustOwner)
	request := IngestRequest{Collection: "private", Path: "manual.md", MIME: "text/markdown"}
	doc, err := rag.Ingest(ctx, owner, request)
	if err != nil || doc.Status != StatusReady {
		t.Fatalf("owner ingest = %+v, err = %v", doc, err)
	}
	catalogRequest := request
	catalogRequest.Collection = "catalog"
	catalog, err := rag.Ingest(ctx, owner, catalogRequest)
	if err != nil {
		t.Fatal(err)
	}
	page, err := rag.ReadChat(ctx, owner, "export.txt", 1)
	if err != nil || page.NextLine != 1 || len(page.Messages) != 1 {
		t.Fatalf("owner read = %+v, err = %v", page, err)
	}
	calls := brain.calls
	assertForbidden := func(action string, err error) {
		t.Helper()
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s returned %v, want ErrForbidden", action, err)
		}
	}
	public := makeID("public", core.TrustOwner)
	for _, denied := range []core.Identity{public, makeID("other", core.TrustOwner)} {
		_, err := rag.Ingest(ctx, denied, request)
		assertForbidden("private ingest", err)
		assertForbidden("private delete", rag.Delete(ctx, denied, doc.ID))
	}
	_, err = rag.Ingest(ctx, public, catalogRequest)
	assertForbidden("public-profile ingest with ACL", err)
	assertForbidden("public-profile delete with ACL", rag.Delete(ctx, public, catalog.ID))
	for _, denied := range []core.Identity{public, makeID("owner", core.TrustStaff), makeID("owner", core.TrustCustomer)} {
		_, err := rag.ReadChat(ctx, denied, "export.txt", 1)
		assertForbidden("chat_import_read", err)
		assertForbidden("chat_import_mark", rag.MarkChat(ctx, denied, "export.txt", page.SHA256, page.NextLine))
	}
	if brain.calls != calls {
		t.Fatalf("denied operations invoked the brain %d times", brain.calls-calls)
	}
	var cursors, docs int
	if err := db.QueryRow("SELECT count(*) FROM import_cursors").Scan(&cursors); err != nil || cursors != 0 {
		t.Fatalf("cursors after denials = %d, err = %v", cursors, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM kb_documents").Scan(&docs); err != nil || docs != 2 {
		t.Fatalf("documents after denials = %d, err = %v", docs, err)
	}
	if err := rag.MarkChat(ctx, owner, "export.txt", page.SHA256, page.NextLine); err != nil {
		t.Fatal(err)
	}
	page, err = rag.ReadChat(ctx, owner, "export.txt", 1)
	if err != nil || page.ImportedLine != 1 || len(page.Messages) != 0 {
		t.Fatalf("owner cursor did not advance: %+v, err = %v", page, err)
	}
}

func TestRAGUploadLimitMatchesBrain(t *testing.T) {
	const name = "synthetic-upload.md"
	root := t.TempDir()
	f, err := os.Create(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(brainclient.MaxBytes); err != nil {
		t.Fatal(err)
	}
	if bytes, _, err := file(root, name); err != nil || len(bytes) != brainclient.MaxBytes {
		t.Fatalf("upload at the limit returned %d bytes, err = %v", len(bytes), err)
	}
	if err := f.Truncate(brainclient.MaxBytes + 1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := file(root, name); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized upload returned %v", err)
	}
}
