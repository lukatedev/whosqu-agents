package admin

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/memory"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/events"
)

func TestAPIDoc_CoversEveryRoute(t *testing.T) {
	server := newInProcessDevEnv(t, events.Options{}, 0, nil).s
	roles, scopes := server.RouteRoles(), server.RouteScopes()
	doc, err := os.ReadFile("../../docs/api-v0.0.2.md")
	if err != nil {
		t.Fatal(err)
	}

	const header = "| Method | Path | Roles | Device scope |"
	seen := make(map[string]bool)
	inRoutes := false
	for i, line := range strings.Split(string(doc), "\n") {
		line = strings.TrimSpace(line)
		if line == header {
			inRoutes = true
			continue
		}
		if !strings.HasPrefix(line, "|") {
			inRoutes = false
		}
		if !inRoutes || line == "| --- | --- | --- | --- |" {
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) != 6 || cells[5] != "" {
			t.Errorf("line %d: malformed route row %q", i+1, line)
			continue
		}
		pattern := strings.TrimSpace(cells[1]) + " " + strings.TrimSpace(cells[2])
		if seen[pattern] {
			t.Errorf("line %d: duplicate route %s", i+1, pattern)
		}
		seen[pattern] = true
		role, registered := roles[pattern]
		if !registered {
			t.Errorf("line %d: unregistered route %s", i+1, pattern)
			continue
		}
		scope, scoped := scopes[pattern]
		if !scoped && role == "public" {
			scope = "-"
		}
		if got := strings.TrimSpace(cells[3]); got != role {
			t.Errorf("%s: documented roles %q, registered roles %q", pattern, got, role)
		}
		if got := strings.TrimSpace(cells[4]); got != scope || scope == "" {
			t.Errorf("%s: documented device scope %q, registered scope %q", pattern, got, scope)
		}
	}
	for pattern := range roles {
		if !seen[pattern] {
			t.Errorf("missing route %s", pattern)
		}
	}
}

func requireAPIError(t *testing.T, w *httpRec, code int, message string) {
	t.Helper()
	wantCode(t, w, code)
	if got := jsonBody[map[string]string](t, w); !reflect.DeepEqual(got, map[string]string{"error": message}) {
		t.Fatalf("error = %v, want %q", got, message)
	}
}

func TestAPIContract_UnknownAgent(t *testing.T) {
	e := newInProcessDevEnv(t, events.Options{}, 0, nil)
	for pattern := range e.s.RouteRoles() {
		if !strings.Contains(pattern, "{agent}") {
			continue
		}
		t.Run(pattern, func(t *testing.T) {
			method, path := expandPattern(pattern, "missing")
			requireAPIError(t, e.call(method, path, e.toks["studio"], nil), 404, "not found")
		})
	}
	for _, agent := range []string{"own", "missing"} {
		requireAPIError(t, e.call("GET", "/v1/agents/"+agent+"/usage", e.toks["client-foreign"], nil), 404, "not found")
	}
}

func TestAPIContract_RouterAndBodyErrors(t *testing.T) {
	e := newInProcessDevEnv(t, events.Options{}, 0, nil)
	for _, remote := range []bool{false, true} {
		for _, token := range []string{"", e.toks["studio"]} {
			for _, tc := range []struct {
				path, allow, message string
				code                 int
			}{
				{"/v1/absent", "", "not found", 404},
				{"/v1/status", "GET, HEAD", "method not allowed", 405},
			} {
				host := "localhost"
				if remote {
					host = "admin.example.invalid"
				}
				r := httptest.NewRequest("POST", "http://"+host+tc.path, nil)
				r.Header.Set("Authorization", "Bearer "+token)
				w := httptest.NewRecorder()
				if remote {
					e.s.RemoteHandler(func(h string) bool { return h == host }, false).ServeHTTP(w, r)
				} else {
					e.s.ServeHTTP(w, r)
				}
				requireAPIError(t, w, tc.code, tc.message)
				if got := w.Header().Get("Allow"); got != tc.allow {
					t.Errorf("Allow = %q, want %q", got, tc.allow)
				}
			}
		}
	}
	body := "{}" + strings.Repeat(" ", maxBodyBytes)
	for _, tc := range []struct{ method, path string }{
		{"POST", "/v1/pause"},
		{"GET", "/v1/events"},
		{"PUT", "/v1/agents/own/keys/gemini"},
		{"POST", "/v1/devices/codes"},
		{"POST", "/v1/devices/dev_missing/push"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, "http://localhost"+tc.path, strings.NewReader(body))
			r.ContentLength = -1
			r.Header.Set("Authorization", "Bearer "+e.toks["studio"])
			w := httptest.NewRecorder()
			e.s.ServeHTTP(w, r)
			requireAPIError(t, w, 413, "request body too large")
		})
	}
	requireAPIError(t, e.call("POST", "/v1/pause", "", body), 401, "unauthorized")
	requireAPIError(t, e.call("POST", "/v1/pause", e.toks["studio"], body), 413, "request body too large")
	for _, path := range []string{"/v1/devices/pair", "/v1/devices/token"} {
		requireAPIError(t, e.call("POST", path, "", body), 401, "unauthorized")
	}
}

func TestAPIContract_PauseAndMissingSubresources(t *testing.T) {
	_, eng, s := setupTwoTenantEngine(t)
	token := p8Token(t, s)
	base := "/v1/agents/tenant-a"
	if err := eng.SetTenantPause(t.Context(), "tenant-a", RoleStudio, true); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/agents", base, "/v1/status"} {
		w := p8Request(t, s, token, "GET", path, nil)
		wantCode(t, w, 200)
		row := jsonBody[map[string]any](t, w)
		switch path {
		case "/v1/agents":
			row = row["agents"].([]any)[0].(map[string]any)
		case "/v1/status":
			row = row["tenants"].(map[string]any)["tenant-a"].(map[string]any)
		}
		if row["paused"] != true {
			t.Errorf("%s paused = %#v", path, row["paused"])
		}
		if path != "/v1/agents" && !reflect.DeepEqual(row["pause"], map[string]any{"global": false, "config": false, "studio": true, "client": false}) {
			t.Errorf("%s pause = %#v", path, row["pause"])
		}
	}
	if err := eng.SetTenantPause(t.Context(), "tenant-a", RoleStudio, false); err != nil {
		t.Fatal(err)
	}
	requireAPIError(t, p8Request(t, s, token, "POST", base+"/ask", map[string]string{"profile": "unknown", "message": "hello"}), 404, "not found")
	for _, tc := range []struct{ method, suffix string }{{"POST", ""}, {"POST", "/messages"}, {"DELETE", ""}} {
		requireAPIError(t, p8Request(t, s, token, tc.method, base+"/handoffs/missing"+tc.suffix, map[string]string{"text": "hello", "key": "sample"}), 404, "not found")
	}
}

func TestAPIContract_LeadGapKeepsCount(t *testing.T) {
	p := Principal{Role: RoleLead}
	gap := string(encodeEvent(p, events.Event{Kind: events.StreamGap, Ref: "6"}))
	if !strings.Contains(gap, `"ref":"6"`) {
		t.Errorf("gap = %s", gap)
	}
	real := string(encodeEvent(p, events.Event{Kind: bus.AgentStatus, ID: "event-1", Ref: "private", Conversation: "private"}))
	if strings.Contains(real, "private") {
		t.Errorf("real event = %s", real)
	}
}

func TestAPIContract_DTOKeysAndValues(t *testing.T) {
	attachment := core.Attachment{Ref: "sample", Name: "file.txt", MIME: "text/plain", Path: "sample.txt", Caption: "caption", Size: 10, Seconds: 1, Width: 2, Height: 3, HandleToken: "fixture"}
	item := memory.Item{ID: "sample", Layer: "semantic", Title: "title", Content: "content", Tags: []string{"tag"}, Scope: "private", Owner: "customer", Provenance: core.TrustOwner, Score: 0.25}
	for _, tc := range []struct{ source, dto any }{
		{attachment, attachmentJSON(attachment)},
		{item, memoryItemJSON(item)},
	} {
		sourceType := reflect.TypeOf(tc.source)
		raw, err := json.Marshal(tc.dto)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		boundary := regexp.MustCompile("([a-z0-9])([A-Z])")
		if len(got) != sourceType.NumField() {
			t.Errorf("%v keys = %s", sourceType, raw)
		}
		for i := range sourceType.NumField() {
			key := strings.ToLower(boundary.ReplaceAllString(sourceType.Field(i).Name, "${1}_${2}"))
			want, err := json.Marshal(reflect.ValueOf(tc.source).Field(i).Interface())
			if err != nil {
				t.Fatal(err)
			}
			if string(got[key]) != string(want) {
				t.Errorf("%v.%s = %s, want %s", sourceType, key, got[key], want)
			}
		}
	}
}

func TestAPIContract_AttachmentAndSubjectExportViews(t *testing.T) {
	_, eng, s := setupTwoTenantEngine(t)
	db, release, err := eng.Store().Tenant(t.Context(), "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO contacts (id, display_name, trust, created_at)
			VALUES ('sample', '', 'customer', 1);
		INSERT INTO memories (id, scope, owner_profile, contact_id, title, content, provenance, valid_from, created_at, updated_at)
			VALUES ('mem-sample', 'private', 'customer', 'sample', 'note', 'personal data', 'customer', 1, 1, 1);
		INSERT INTO conversations (id, channel, account, chat_id, group_id, profile_id, principal_id, created_at, last_activity_at)
			VALUES ('conv-sample', 'fake', 'main', 'sample', '', 'customer', 'sample', 1, 1);
		INSERT INTO messages (id, conversation_id, contact_id, role, parts_json, created_at)
			VALUES ('msg-sample', 'conv-sample', 'sample', 'user',
				'[{"text":"caption","attachment":{"Ref":"sample","Name":"sample.txt","MIME":"text/plain","Path":"","Caption":"","Size":4,"Seconds":0,"Width":0,"Height":0,"HandleToken":"handle"},"trust":"customer","future_field":{"sample":1}}]', 1);
	`)
	if err != nil {
		t.Fatal(err)
	}
	token := p8Token(t, s)
	base := "/v1/agents/tenant-a"
	messages := p8Request(t, s, token, "GET", base+"/conversations/conv-sample/messages", nil)
	wantCode(t, messages, 200)
	var messageView struct {
		Messages []struct {
			Parts []map[string]any `json:"parts"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(messages.Body.Bytes(), &messageView); err != nil {
		t.Fatal(err)
	}
	wantPart := map[string]any{
		"text": "caption", "trust": "customer", "future_field": map[string]any{"sample": float64(1)},
		"attachment": map[string]any{"ref": "sample", "name": "sample.txt", "mime": "text/plain", "path": "", "caption": "", "size": float64(4), "seconds": float64(0), "width": float64(0), "height": float64(0), "handle_token": "handle"},
	}
	if len(messageView.Messages) != 1 || !reflect.DeepEqual(messageView.Messages[0].Parts, []map[string]any{wantPart}) {
		t.Fatalf("messages = %s", messages.Body)
	}

	export := p8Request(t, s, token, "GET", base+"/contacts/sample/export", nil)
	wantCode(t, export, 200)
	original, err := s.subjectRegistry().Export(t.Context(), "tenant-a", db, "sample")
	if err != nil {
		t.Fatal(err)
	}
	items := original.Sections["memory"].([]memory.Item)
	if len(items) != 1 {
		t.Fatalf("expected one exported memory, got %d", len(items))
	}
	original.Sections["memory"] = []memoryItemJSON{memoryItemJSON(items[0])}
	expected, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var want any
	if err := json.Unmarshal(expected, &want); err != nil {
		t.Fatal(err)
	}
	if got := jsonBody[any](t, export); !reflect.DeepEqual(got, want) {
		t.Fatalf("export = %s, want %s", export.Body, expected)
	}
}
