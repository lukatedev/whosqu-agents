package admin

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/devices"
	"github.com/lukatedev/whosqu-agents/internal/events"
)

type devEnv struct {
	*evEnv
	ds  *devices.Store
	now atomic.Int64
}

func (e *devEnv) advance(d time.Duration) { e.now.Add(d.Milliseconds()) }

// newDevEnv is an event env whose device store runs on a fake clock and whose
// tenants "own" and "foreign" exist in the registry.
func newDevEnv(t *testing.T) *devEnv {
	t.Helper()
	return newDevEnvWith(t, events.Options{}, 20*time.Millisecond, nil)
}

func newDevEnvWith(t *testing.T, hubOpts events.Options, beat time.Duration, tune func(*Options)) *devEnv {
	t.Helper()
	d := newInProcessDevEnv(t, hubOpts, beat, tune)
	ts := httptest.NewServer(d.s)
	t.Cleanup(ts.Close)
	d.url = ts.URL
	return d
}

func newInProcessDevEnv(t *testing.T, hubOpts events.Options, beat time.Duration, tune func(*Options)) *devEnv {
	t.Helper()
	d := &devEnv{}
	d.now.Store(time.Now().UnixMilli())
	d.evEnv = newInProcessEvEnv(t, hubOpts, beat, func(o *Options, db *sql.DB) {
		for _, id := range []string{"own", "foreign"} {
			if _, err := db.Exec(`INSERT OR IGNORE INTO tenants (id, name, created_at) VALUES (?, ?, 1)`, id, id); err != nil {
				t.Fatal(err)
			}
		}
		ds, err := devices.New(db, devices.Options{Now: func() time.Time { return time.UnixMilli(d.now.Load()) }})
		if err != nil {
			t.Fatal(err)
		}
		d.ds, o.Devices = ds, ds
		if tune != nil {
			tune(o)
		}
	})
	return d
}

type testDevice struct {
	ID   string
	priv ed25519.PrivateKey
	tok  string
}

func pairSig(priv ed25519.PrivateKey, code string) []byte {
	norm := strings.ReplaceAll(strings.ToUpper(code), "-", "")
	pub := priv.Public().(ed25519.PublicKey)
	return ed25519.Sign(priv, []byte("whosqu-device-pair-v1\n"+norm+"\n"+base64.RawURLEncoding.EncodeToString(pub)))
}

func tokenSig(priv ed25519.PrivateKey, id, nonce string) []byte {
	return ed25519.Sign(priv, []byte("whosqu-device-token-v1\n"+id+"\n"+nonce))
}

func (e *devEnv) newCodeAndKey(t *testing.T, role devices.Role, tenant string, scopes ...string) (string, ed25519.PrivateKey) {
	t.Helper()
	code, err := e.ds.CreateCode(t.Context(), role, tenant, scopes)
	if err != nil {
		t.Fatal(err)
	}
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	return code, priv
}

// device pairs and logs in directly through the store (the HTTP flow has its own test).
func (e *devEnv) device(t *testing.T, role devices.Role, tenant string, scopes ...string) *testDevice {
	t.Helper()
	code, priv := e.newCodeAndKey(t, role, tenant, scopes...)
	d, err := e.ds.Pair(t.Context(), code, "phone", priv.Public().(ed25519.PublicKey), pairSig(priv, code))
	if err != nil {
		t.Fatal(err)
	}
	td := &testDevice{ID: d.ID, priv: priv}
	td.tok = e.login(t, td)
	return td
}

func (e *devEnv) login(t *testing.T, d *testDevice) string {
	t.Helper()
	nonce, _ := e.ds.Challenge(d.ID)
	tok, _, err := e.ds.Token(t.Context(), d.ID, nonce, tokenSig(d.priv, d.ID, nonce))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// call serves one request in-process; tok may be a device or admin token.
func (e *devEnv) call(method, path, tok string, body any) *httpRec {
	return e.callFrom("192.0.2.7:4000", method, path, tok, body)
}

type httpRec = httptest.ResponseRecorder

func expandPattern(pattern, agent string) (string, string) {
	method, path, _ := strings.Cut(pattern, " ")
	return method, strings.NewReplacer("{agent}", agent, "{profile}", "customer", "{number}", "1", "{type}", "fake",
		"{account}", "main", "{key}", "template:k1", "{approval}", "a1", "{document}", "d1", "{contact}", "c1",
		"{conversation}", "conv1", "{provider}", "gemini", "{request}", "req1", "{id}", "dev_missing").Replace(path)
}

func (e *devEnv) callFrom(remote, method, path, tok string, body any) *httpRec {
	var rd *bytes.Reader
	switch b := body.(type) {
	case nil:
		rd = bytes.NewReader(nil)
	case string:
		rd = bytes.NewReader([]byte(b))
	default:
		raw, _ := json.Marshal(b)
		rd = bytes.NewReader(raw)
	}
	r := httptest.NewRequest(method, "http://localhost"+path, rd)
	r.RemoteAddr = remote
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	w := httptest.NewRecorder()
	e.s.ServeHTTP(w, r)
	return w
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func jsonBody[T any](t *testing.T, w *httpRec) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return v
}

func wantCode(t *testing.T, w *httpRec, code int) {
	t.Helper()
	if w.Code != code {
		t.Fatalf("status %d (%s), want %d", w.Code, strings.TrimSpace(w.Body.String()), code)
	}
}
