package devices

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
)

type env struct {
	db  *sql.DB
	s   *Store
	now atomic.Int64 // Unix ms
}

func newEnv(t *testing.T) *env {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "engine.db"), migrations.KindEngine)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	e := &env{db: db}
	e.now.Store(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).UnixMilli())
	e.s, err = New(db, Options{Now: func() time.Time { return time.UnixMilli(e.now.Load()) }})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"acme", "beta"} {
		if _, err := db.Exec(`INSERT INTO tenants (id, name, created_at) VALUES (?, ?, 1)`, id, id); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func (e *env) advance(d time.Duration) { e.now.Add(d.Milliseconds()) }

func signPair(priv ed25519.PrivateKey, code string) []byte {
	norm, _ := normalizeCode(code)
	return ed25519.Sign(priv, pairMessage(norm, priv.Public().(ed25519.PublicKey)))
}

func newKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

// pairDevice pairs a fresh key and returns the device and its private key.
func (e *env) pairDevice(t *testing.T, role Role, tenant string, scopes ...string) (Device, ed25519.PrivateKey) {
	t.Helper()
	code, err := e.s.CreateCode(t.Context(), role, tenant, scopes)
	if err != nil {
		t.Fatal(err)
	}
	pub, priv := newKey(t)
	d, err := e.s.Pair(t.Context(), code, "phone", pub, signPair(priv, code))
	if err != nil {
		t.Fatalf("pair: %v", err)
	}
	return d, priv
}

func signToken(priv ed25519.PrivateKey, id, nonce string) []byte {
	return ed25519.Sign(priv, []byte(tokenContext+id+"\n"+nonce))
}

func (e *env) login(t *testing.T, d Device, priv ed25519.PrivateKey) string {
	t.Helper()
	nonce, _ := e.s.Challenge(d.ID)
	tok, _, err := e.s.Token(t.Context(), d.ID, nonce, signToken(priv, d.ID, nonce))
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	return tok
}

func TestCreateCode_FormatAndOnlyHashStored(t *testing.T) {
	e := newEnv(t)
	code, err := e.s.CreateCode(t.Context(), RoleClient, "acme", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{5}-[0-9A-HJKMNP-TV-Z]{5}$`).MatchString(code) {
		t.Fatalf("bad code shape %q", code)
	}
	norm, _ := normalizeCode(code)
	var n int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM device_pair_codes WHERE code_hash = ? AND scopes = 'events,read,handoff,push'`, hashOf(norm)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("hash row n=%d err=%v", n, err)
	}
	var plain int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM device_pair_codes WHERE CAST(code_hash AS TEXT) = ? OR CAST(code_hash AS TEXT) = ?`, norm, code).Scan(&plain)
	if plain != 0 {
		t.Fatal("raw code stored")
	}
}

func TestCreateCode_RoleTenantAndScopeRules(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	for name, c := range map[string]struct {
		role   Role
		tenant string
		scopes []string
	}{
		"client without tenant": {RoleClient, "", nil},
		"client unknown tenant": {RoleClient, "ghost", nil},
		"studio unknown tenant": {RoleStudio, "ghost", nil},
		"unknown scope":         {RoleStudio, "", []string{"events", "root"}},
		"unknown role":          {Role("lead"), "", nil},
	} {
		if _, err := e.s.CreateCode(ctx, c.role, c.tenant, c.scopes); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	if _, err := e.s.CreateCode(ctx, RoleStudio, "", []string{"write", "approvals"}); err != nil {
		t.Fatalf("unscoped studio: %v", err)
	}
	if _, err := e.s.CreateCode(ctx, RoleStudio, "acme", nil); err != nil {
		t.Fatalf("tenant-bound studio: %v", err)
	}
}

func TestPair_ProofOfPossessionCreatesDeviceAndConsumesCode(t *testing.T) {
	e := newEnv(t)
	d, _ := e.pairDevice(t, RoleClient, "acme", "read", "events", "read")
	if d.Role != RoleClient || d.Scope != ScopeTenant || d.TenantID != "acme" || strings.Join(d.Scopes, ",") != "events,read" {
		t.Fatalf("device = %+v", d)
	}
	got, err := e.s.Get(t.Context(), d.ID)
	if err != nil || got.Name != "phone" || !got.RevokedAt.IsZero() {
		t.Fatalf("get = %+v, %v", got, err)
	}
}

func TestPair_CodeIsSingleUse(t *testing.T) {
	e := newEnv(t)
	code, _ := e.s.CreateCode(t.Context(), RoleStudio, "", nil)
	pub, priv := newKey(t)
	if _, err := e.s.Pair(t.Context(), code, "a", pub, signPair(priv, code)); err != nil {
		t.Fatal(err)
	}
	pub2, priv2 := newKey(t)
	if _, err := e.s.Pair(t.Context(), code, "b", pub2, signPair(priv2, code)); !errors.Is(err, ErrPairing) {
		t.Fatalf("second redeem err = %v", err)
	}
}

func TestPair_BadSignatureDoesNotConsumeCode(t *testing.T) {
	e := newEnv(t)
	code, _ := e.s.CreateCode(t.Context(), RoleStudio, "", nil)
	pub, priv := newKey(t)
	_, otherPriv := newKey(t)
	for name, sig := range map[string][]byte{
		"wrong key": signPair(otherPriv, code),
		"empty":     nil,
		"short":     make([]byte, 10),
		"zeros":     make([]byte, 64),
	} {
		if _, err := e.s.Pair(t.Context(), code, "a", pub, sig); !errors.Is(err, ErrPairing) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
	// A signature over a different code or a different key is also refused.
	if _, err := e.s.Pair(t.Context(), code, "a", pub, ed25519.Sign(priv, []byte("whosqu-device-pair-v1\nAAAAAAAAAA\n"+base64.RawURLEncoding.EncodeToString(pub)))); !errors.Is(err, ErrPairing) {
		t.Fatalf("wrong code in message: %v", err)
	}
	if _, err := e.s.Pair(t.Context(), code, "a", pub, signPair(priv, code)); err != nil {
		t.Fatalf("code was consumed by failed attempts: %v", err)
	}
}

func TestPair_ExpiredAndUnknownCodesGetGenericError(t *testing.T) {
	e := newEnv(t)
	code, _ := e.s.CreateCode(t.Context(), RoleStudio, "", nil)
	pub, priv := newKey(t)
	e.advance(CodeTTL)
	errExpired := func() error { _, err := e.s.Pair(t.Context(), code, "a", pub, signPair(priv, code)); return err }()
	unknown := "ZZZZZ-ZZZZZ"
	_, errUnknown := e.s.Pair(t.Context(), unknown, "a", pub, signPair(priv, unknown))
	if errExpired != ErrPairing || errUnknown != ErrPairing {
		t.Fatalf("errors = %v / %v, want the identical ErrPairing", errExpired, errUnknown)
	}
}

func TestPair_RejectsLowOrderZeroAndWrongSizeKeys(t *testing.T) {
	e := newEnv(t)
	identity := make([]byte, 32)
	identity[0] = 1
	order8 := []byte{0xc7, 0x17, 0x6a, 0x70, 0x3d, 0x4d, 0xd8, 0x4f, 0xba, 0x3c, 0x0b, 0x76, 0x0d, 0x10, 0x67, 0x0f,
		0x2a, 0x20, 0x53, 0xfa, 0x2c, 0x39, 0xcc, 0xc6, 0x4e, 0xc7, 0xfd, 0x77, 0x92, 0xac, 0x03, 0x7a}
	minusOne := append([]byte{0xec}, make([]byte, 31)...)
	for i := 1; i < 31; i++ {
		minusOne[i] = 0xff
	}
	minusOne[31] = 0x7f
	for name, key := range map[string][]byte{
		"all zero": make([]byte, 32), "identity": identity, "order 8": order8, "order 2": minusOne,
		"short": make([]byte, 31), "long": make([]byte, 33), "nil": nil,
	} {
		if validPublicKey(key) {
			t.Errorf("%s accepted by validPublicKey", name)
		}
		code, _ := e.s.CreateCode(t.Context(), RoleStudio, "", nil)
		// Even a signature that verifies (small-order keys can) must not pair.
		sig := make([]byte, 64)
		if _, err := e.s.Pair(t.Context(), code, "a", key, sig); !errors.Is(err, ErrPairing) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	pub, _ := newKey(t)
	if !validPublicKey(pub) {
		t.Fatal("a normal key was rejected")
	}
}

func TestPair_ConcurrentRedeemsExactlyOneWins(t *testing.T) {
	e := newEnv(t)
	code, _ := e.s.CreateCode(t.Context(), RoleStudio, "", nil)
	const n = 8
	var wins, fails atomic.Int32
	var wg sync.WaitGroup
	for range n {
		pub, priv := newKey(t)
		sig := signPair(priv, code)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.s.Pair(context.Background(), code, "a", pub, sig); err == nil {
				wins.Add(1)
			} else if errors.Is(err, ErrPairing) {
				fails.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 || fails.Load() != n-1 {
		t.Fatalf("wins=%d fails=%d", wins.Load(), fails.Load())
	}
	var devices int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM devices`).Scan(&devices)
	if devices != 1 {
		t.Fatalf("%d devices created", devices)
	}
}

func TestPair_DuplicatePublicKeyFailsAndKeepsCode(t *testing.T) {
	e := newEnv(t)
	_, _ = e.pairDevice(t, RoleStudio, "")
	// Re-pair the same key with a new code: refused, and that code stays usable.
	var pubBytes []byte
	_ = e.db.QueryRow(`SELECT public_key FROM devices`).Scan(&pubBytes)
	code, _ := e.s.CreateCode(t.Context(), RoleStudio, "", nil)
	_, err := e.s.Pair(t.Context(), code, "x", pubBytes, make([]byte, 64))
	if !errors.Is(err, ErrPairing) {
		t.Fatalf("err = %v", err)
	}
	pub, priv := newKey(t)
	if _, err := e.s.Pair(t.Context(), code, "x", pub, signPair(priv, code)); err != nil {
		t.Fatalf("code unusable after refused attempt: %v", err)
	}
}

func TestPair_NormalizesCodeAliases(t *testing.T) {
	e := newEnv(t)
	code, _ := e.s.CreateCode(t.Context(), RoleStudio, "", nil)
	pub, priv := newKey(t)
	messy := strings.ToLower(strings.ReplaceAll(code, "-", " "))
	norm, _ := normalizeCode(messy)
	sig := ed25519.Sign(priv, pairMessage(norm, pub))
	if _, err := e.s.Pair(t.Context(), messy, "a", pub, sig); err != nil {
		t.Fatalf("lowercase/space code refused: %v", err)
	}
}

func TestToken_ChallengeSignatureYieldsAuthenticatedPrincipal(t *testing.T) {
	e := newEnv(t)
	d, priv := e.pairDevice(t, RoleClient, "acme", "events", "approvals")
	tok := e.login(t, d, priv)
	if !strings.HasPrefix(tok, "wsd_") {
		t.Fatalf("token %q", tok[:4])
	}
	p, ok, _ := e.s.Authenticate(t.Context(), tok)
	if !ok || p.DeviceID != d.ID || p.Role != RoleClient || p.Scope != ScopeTenant || p.TenantID != "acme" ||
		!p.HasScope("approvals") || p.HasScope("write") || p.TokenID != TokenID(tok) || !p.ExpiresAt.Equal(time.UnixMilli(e.now.Load()).Add(TokenTTL)) {
		t.Fatalf("principal = %+v ok=%v", p, ok)
	}
	if strings.Contains(p.TokenID, tok[4:]) {
		t.Fatal("token id leaks the token")
	}
	q, ok, _ := e.s.AuthenticateByID(t.Context(), p.TokenID)
	if !ok || q.DeviceID != d.ID || q.TokenID != p.TokenID {
		t.Fatalf("by id = %+v ok=%v", q, ok)
	}
	var stored int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM device_tokens WHERE CAST(hash AS TEXT) = ?`, tok).Scan(&stored)
	if stored != 0 {
		t.Fatal("raw token stored")
	}
	got, _ := e.s.Get(t.Context(), d.ID)
	if got.LastSeen.IsZero() {
		t.Fatal("last_seen not updated")
	}
}

func TestToken_NonceIsSingleUse(t *testing.T) {
	e := newEnv(t)
	d, priv := e.pairDevice(t, RoleStudio, "")
	nonce, _ := e.s.Challenge(d.ID)
	sig := signToken(priv, d.ID, nonce)
	if _, _, err := e.s.Token(t.Context(), d.ID, nonce, sig); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.s.Token(t.Context(), d.ID, nonce, sig); err != ErrAuth {
		t.Fatalf("replay err = %v", err)
	}
}

func TestToken_BadSignatureDoesNotSpendNonce(t *testing.T) {
	e := newEnv(t)
	d, priv := e.pairDevice(t, RoleStudio, "")
	_, other := newKey(t)
	nonce, _ := e.s.Challenge(d.ID)
	if _, _, err := e.s.Token(t.Context(), d.ID, nonce, signToken(other, d.ID, nonce)); err != ErrAuth {
		t.Fatalf("err = %v", err)
	}
	if len(e.s.used) != 0 {
		t.Fatal("used-set filled by an invalid signature")
	}
	if _, _, err := e.s.Token(t.Context(), d.ID, nonce, signToken(priv, d.ID, nonce)); err != nil {
		t.Fatalf("nonce burnt by a bad attempt: %v", err)
	}
}

func TestToken_NonceBoundToDevice(t *testing.T) {
	e := newEnv(t)
	a, privA := e.pairDevice(t, RoleStudio, "")
	b, privB := e.pairDevice(t, RoleStudio, "")
	nonce, _ := e.s.Challenge(a.ID)
	// B signs A's nonce under B's own id, and A's id with B's key.
	if _, _, err := e.s.Token(t.Context(), b.ID, nonce, signToken(privB, b.ID, nonce)); err != ErrAuth {
		t.Fatalf("cross-device nonce accepted: %v", err)
	}
	if _, _, err := e.s.Token(t.Context(), a.ID, nonce, signToken(privB, a.ID, nonce)); err != ErrAuth {
		t.Fatalf("wrong key accepted: %v", err)
	}
	if _, _, err := e.s.Token(t.Context(), a.ID, nonce, signToken(privA, a.ID, nonce)); err != nil {
		t.Fatalf("legit: %v", err)
	}
}

func TestToken_ForgedAndExpiredNoncesAreRefused(t *testing.T) {
	e := newEnv(t)
	d, priv := e.pairDevice(t, RoleStudio, "")
	nonce, exp := e.s.Challenge(d.ID)
	if !exp.Equal(time.UnixMilli(e.now.Load()).Add(ChallengeTTL)) {
		t.Fatalf("expiry %v", exp)
	}
	forged := nonce[:len(nonce)-2] + "AA"
	if forged == nonce {
		forged = nonce[:len(nonce)-2] + "BB"
	}
	for name, n := range map[string]string{"forged mac": forged, "garbage": "not-a-nonce", "empty": ""} {
		if _, _, err := e.s.Token(t.Context(), d.ID, n, signToken(priv, d.ID, n)); err != ErrAuth {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A nonce minted by another process (other HMAC key) is refused.
	other, _ := New(e.db, Options{})
	foreign, _ := other.Challenge(d.ID)
	if _, _, err := e.s.Token(t.Context(), d.ID, foreign, signToken(priv, d.ID, foreign)); err != ErrAuth {
		t.Errorf("foreign nonce: %v", err)
	}
	e.advance(ChallengeTTL)
	if _, _, err := e.s.Token(t.Context(), d.ID, nonce, signToken(priv, d.ID, nonce)); err != ErrAuth {
		t.Fatalf("expired nonce: %v", err)
	}
}

func TestChallenge_IsStatelessAndIndistinguishableForUnknownDevices(t *testing.T) {
	e := newEnv(t)
	d, _ := e.pairDevice(t, RoleStudio, "")
	_ = e.s.Revoke(t.Context(), d.ID)
	known, ke := e.s.Challenge(d.ID)
	unknown, ue := e.s.Challenge("dev_doesnotexist")
	if len(known) != len(unknown) || !ke.Equal(ue) {
		t.Fatal("challenge shape differs for unknown/revoked devices")
	}
	for range 1000 {
		e.s.Challenge("dev_x")
	}
	if len(e.s.used) != 0 {
		t.Fatal("Challenge grew server state")
	}
}

func TestToken_UnknownRevokedAndDeletedTenantDevicesGetErrAuth(t *testing.T) {
	e := newEnv(t)
	d, priv := e.pairDevice(t, RoleClient, "acme")
	n, _ := e.s.Challenge("dev_ghost")
	_, _, errUnknown := e.s.Token(t.Context(), "dev_ghost", n, signToken(priv, "dev_ghost", n))
	if errUnknown != ErrAuth {
		t.Fatal(errUnknown)
	}
	tok := e.login(t, d, priv)
	if _, err := e.db.Exec(`DELETE FROM tenants WHERE id = 'acme'`); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := e.s.Authenticate(t.Context(), tok); ok {
		t.Fatal("token of a deleted tenant still authenticates")
	}
	if _, err := e.s.Get(t.Context(), d.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("device survived tenant deletion: %v", err)
	}
	n2, _ := e.s.Challenge(d.ID)
	if _, _, err := e.s.Token(t.Context(), d.ID, n2, signToken(priv, d.ID, n2)); err != ErrAuth {
		t.Fatalf("login after tenant deletion: %v", err)
	}
}

func TestAuthenticate_DeletedTenantWithoutCascadeStillDenied(t *testing.T) {
	e := newEnv(t)
	d, priv := e.pairDevice(t, RoleClient, "acme")
	tok := e.login(t, d, priv)
	// Simulate a deployment where FK enforcement is off: the join must still deny.
	conn, err := e.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(t.Context(), `PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), `DELETE FROM tenants WHERE id = 'acme'`); err != nil {
		t.Fatal(err)
	}
	_, _ = conn.ExecContext(t.Context(), `PRAGMA foreign_keys = ON`)
	if _, ok, _ := e.s.Authenticate(t.Context(), tok); ok {
		t.Fatal("orphaned device authenticates")
	}
}

func TestAuthenticate_ExpiryRevokeAndGarbage(t *testing.T) {
	e := newEnv(t)
	d, priv := e.pairDevice(t, RoleStudio, "")
	tok := e.login(t, d, priv)
	p, _, _ := e.s.Authenticate(t.Context(), tok)
	for _, bad := range []string{"", "wsd_", "wsd_nope", strings.Repeat("x", 500), tok + "x"} {
		if _, ok, _ := e.s.Authenticate(t.Context(), bad); ok {
			t.Errorf("garbage %q accepted", bad)
		}
	}
	for _, bad := range []string{"", "zz", "00", strings.Repeat("0", 24)} {
		if _, ok, _ := e.s.AuthenticateByID(t.Context(), bad); ok {
			t.Errorf("garbage id %q accepted", bad)
		}
	}
	e.advance(TokenTTL - time.Millisecond)
	if _, ok, _ := e.s.Authenticate(t.Context(), tok); !ok {
		t.Fatal("token expired early")
	}
	e.advance(time.Millisecond)
	if _, ok, _ := e.s.Authenticate(t.Context(), tok); ok {
		t.Fatal("expired token accepted")
	}
	if _, ok, _ := e.s.AuthenticateByID(t.Context(), p.TokenID); ok {
		t.Fatal("expired token id accepted")
	}
}

func TestRevoke_KillsTokensPushAndLogin(t *testing.T) {
	e := newEnv(t)
	d, priv := e.pairDevice(t, RoleClient, "acme")
	tok := e.login(t, d, priv)
	p, _, _ := e.s.Authenticate(t.Context(), tok)
	if _, err := e.s.SetPush(t.Context(), d.ID, PushNtfy, "https://ntfy.example/topic"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.Revoke(t.Context(), d.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := e.s.Authenticate(t.Context(), tok); ok {
		t.Fatal("revoked token accepted")
	}
	if _, ok, _ := e.s.AuthenticateByID(t.Context(), p.TokenID); ok {
		t.Fatal("revoked token id accepted")
	}
	if _, err := e.s.GetPush(t.Context(), d.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("push row survived: %v", err)
	}
	var n int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM device_tokens`).Scan(&n)
	if n != 0 {
		t.Fatal("tokens survived")
	}
	nonce, _ := e.s.Challenge(d.ID)
	if _, _, err := e.s.Token(t.Context(), d.ID, nonce, signToken(priv, d.ID, nonce)); err != ErrAuth {
		t.Fatalf("revoked device logged in: %v", err)
	}
	if _, err := e.s.SetPush(t.Context(), d.ID, PushNtfy, "https://x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("push on revoked device: %v", err)
	}
	if err := e.s.Revoke(t.Context(), d.ID); err != nil {
		t.Fatalf("revoke not idempotent: %v", err)
	}
	if err := e.s.Revoke(t.Context(), "dev_ghost"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown revoke: %v", err)
	}
}

func TestToken_AtMostFiveLiveTokensOldestDropped(t *testing.T) {
	e := newEnv(t)
	d, priv := e.pairDevice(t, RoleStudio, "")
	var toks []string
	for range MaxLiveTokens + 2 {
		e.advance(time.Second)
		toks = append(toks, e.login(t, d, priv))
	}
	for i, tok := range toks {
		_, ok, _ := e.s.Authenticate(t.Context(), tok)
		if want := i >= 2; ok != want {
			t.Errorf("token %d live=%v want %v", i, ok, want)
		}
	}
}

func TestPrune_RemovesExpiredTokensAndCodes(t *testing.T) {
	e := newEnv(t)
	d, priv := e.pairDevice(t, RoleStudio, "")
	_ = e.login(t, d, priv)
	_, _ = e.s.CreateCode(t.Context(), RoleStudio, "", nil)
	e.advance(TokenTTL + time.Second)
	_, _ = e.s.CreateCode(t.Context(), RoleStudio, "", nil) // triggers prune
	var tokens, codes int
	_ = e.db.QueryRow(`SELECT (SELECT COUNT(*) FROM device_tokens), (SELECT COUNT(*) FROM device_pair_codes)`).Scan(&tokens, &codes)
	if tokens != 0 || codes != 1 {
		t.Fatalf("tokens=%d codes=%d", tokens, codes)
	}
}

func TestList_FiltersByTenantRoleAndRevoked(t *testing.T) {
	e := newEnv(t)
	a, _ := e.pairDevice(t, RoleClient, "acme")
	_, _ = e.pairDevice(t, RoleClient, "beta")
	s, _ := e.pairDevice(t, RoleStudio, "")
	_ = e.s.Revoke(t.Context(), s.ID)
	count := func(f Filter) int {
		l, err := e.s.List(t.Context(), f)
		if err != nil {
			t.Fatal(err)
		}
		return len(l)
	}
	if count(Filter{}) != 2 || count(Filter{IncludeRevoked: true}) != 3 || count(Filter{TenantID: "acme"}) != 1 || count(Filter{Role: RoleStudio}) != 0 {
		t.Fatal("filter results wrong")
	}
	l, _ := e.s.List(t.Context(), Filter{TenantID: "acme"})
	if l[0].ID != a.ID {
		t.Fatal("wrong device")
	}
	if _, err := e.s.Get(t.Context(), "dev_ghost"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestPush_SetGetDeleteAndListForTenant(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	acme, _ := e.pairDevice(t, RoleClient, "acme")
	beta, _ := e.pairDevice(t, RoleClient, "beta")
	studio, _ := e.pairDevice(t, RoleStudio, "")
	bound, _ := e.pairDevice(t, RoleStudio, "beta")
	for _, d := range []Device{acme, beta, studio, bound} {
		if _, err := e.s.SetPush(ctx, d.ID, PushUnifiedPush, "https://push.example/"+d.ID); err != nil {
			t.Fatal(err)
		}
	}
	got, err := e.s.ListPushForTenant(ctx, "acme")
	if err != nil || len(got) != 2 {
		t.Fatalf("acme push = %d, %v", len(got), err)
	}
	ids := map[string]bool{got[0].DeviceID: true, got[1].DeviceID: true}
	if !ids[acme.ID] || !ids[studio.ID] {
		t.Fatalf("want tenant device + unscoped studio, got %v", ids)
	}
	first, _ := e.s.GetPush(ctx, acme.ID)
	again, _ := e.s.SetPush(ctx, acme.ID, PushWebhook, "https://hook.example")
	if again.Kind != PushWebhook || string(again.Salt) == string(first.Salt) || len(again.Salt) != 16 {
		t.Fatalf("upsert = %+v", again)
	}
	if err := e.s.DeletePush(ctx, acme.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.GetPush(ctx, acme.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := e.s.SetPush(ctx, studio.ID, "pigeon", "x"); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := e.s.SetPush(ctx, studio.ID, PushNtfy, ""); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

func TestErrors_NeverCarrySecrets(t *testing.T) {
	e := newEnv(t)
	code, _ := e.s.CreateCode(t.Context(), RoleStudio, "", nil)
	pub, _ := newKey(t)
	_, err := e.s.Pair(t.Context(), code, "a", pub, make([]byte, 64))
	norm, _ := normalizeCode(code)
	if err == nil || strings.Contains(err.Error(), norm) || strings.Contains(err.Error(), code) {
		t.Fatalf("err = %v", err)
	}
	n, _ := e.s.Challenge("dev_x")
	_, _, err = e.s.Token(t.Context(), "dev_x", n, make([]byte, 64))
	if err == nil || strings.Contains(err.Error(), n) {
		t.Fatalf("err = %v", err)
	}
}

func TestAuthenticate_DatabaseErrorIsReturnedNotTreatedAsRevoked(t *testing.T) {
	e := newEnv(t)
	d, priv := e.pairDevice(t, RoleClient, "acme")
	tok := e.login(t, d, priv)
	p, ok, err := e.s.Authenticate(t.Context(), tok)
	if err != nil || !ok {
		t.Fatalf("healthy lookup: ok=%v err=%v", ok, err)
	}
	_ = e.db.Close()
	if _, ok, err := e.s.Authenticate(t.Context(), tok); ok || err == nil {
		t.Fatalf("closed db: ok=%v err=%v, want an error", ok, err)
	}
	if _, ok, err := e.s.AuthenticateByID(t.Context(), p.TokenID); ok || err == nil {
		t.Fatalf("closed db by id: ok=%v err=%v, want an error", ok, err)
	}
}
