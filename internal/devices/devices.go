// Package devices is the pairing core for mobile/desktop apps: one-time pairing
// codes, Ed25519 proof of possession, challenge-signed short-lived access tokens
// and push registration rows. It has no HTTP or CLI surface; callers wire it.
//
// Secrets (codes, tokens, nonces, keys, endpoints) never appear in errors.
package devices

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Role of a device. Values match the admin token roles they map to.
type Role string

const (
	RoleStudio Role = "studio"
	RoleClient Role = "client"
)

// Scope is the tenant reach of a device.
type Scope string

const (
	ScopeUnscoped Scope = "unscoped"
	ScopeTenant   Scope = "tenant"
)

// Capability scopes a device may be granted.
const (
	ScopeEvents    = "events"
	ScopeRead      = "read"
	ScopeHandoff   = "handoff"
	ScopeApprovals = "approvals"
	ScopePush      = "push"
	ScopeWrite     = "write"
)

var allowedScopes = []string{ScopeEvents, ScopeRead, ScopeHandoff, ScopeApprovals, ScopePush, ScopeWrite}
var defaultScopes = []string{ScopeEvents, ScopeRead, ScopeHandoff, ScopePush}

// Lifetimes and bounds.
const (
	CodeTTL         = 5 * time.Minute
	ChallengeTTL    = 60 * time.Second
	TokenTTL        = 15 * time.Minute
	MaxLiveTokens   = 5
	TokenPrefix     = "wsd_"
	maxUsedNonces   = 10000
	maxNameLen      = 64
	maxEndpointLen  = 2048
	tokenIDBytes    = 12
	crockford       = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	codeLen         = 10
	pairContext     = "whosqu-device-pair-v1\n"
	tokenContext    = "whosqu-device-token-v1\n"
	challengeMACCtx = "whosqu-device-challenge-v1\n"
)

var (
	// ErrPairing is the only error Pair returns for a bad request (no oracle).
	ErrPairing = errors.New("devices: pairing failed")
	// ErrAuth is the only error Token returns for a bad request (no oracle).
	ErrAuth = errors.New("devices: authentication failed")
	// ErrInvalid reports a malformed CreateCode or push request.
	ErrInvalid = errors.New("devices: invalid request")
	// ErrUnknownTenant reports a missing tenant during pairing code issuance.
	ErrUnknownTenant = errors.New("devices: unknown tenant")
	// ErrNotFound reports an unknown device.
	ErrNotFound = errors.New("devices: not found")
)

// Device is a paired device.
type Device struct {
	ID        string
	Name      string
	Role      Role
	Scope     Scope
	TenantID  string
	Scopes    []string
	PublicKey ed25519.PublicKey
	CreatedAt time.Time
	LastSeen  time.Time // zero when never seen
	RevokedAt time.Time // zero when active
}

// Principal is what a valid access token authenticates.
type Principal struct {
	DeviceID  string
	Role      Role
	Scope     Scope
	TenantID  string
	Scopes    []string
	TokenID   string // non-secret, safe to log and to re-check with AuthenticateByID
	ExpiresAt time.Time
}

// HasScope reports whether the principal was granted a capability scope.
func (p Principal) HasScope(s string) bool { return slices.Contains(p.Scopes, s) }

// Filter selects devices for List. Zero value lists every non-revoked device.
type Filter struct {
	TenantID       string
	Role           Role
	IncludeRevoked bool
}

// Store is the device registry over the engine database.
type Store struct {
	db  *sql.DB
	now func() time.Time
	key []byte // per-process HMAC key for stateless challenges

	mu   sync.Mutex
	used map[string]time.Time // spent challenge nonces by random part -> expiry
}

// Options configure New.
type Options struct {
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// New returns a Store over an engine database that has migration 003 applied.
func New(db *sql.DB, opts Options) (*Store, error) {
	if db == nil {
		return nil, errors.New("devices: nil db")
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Store{db: db, now: now, key: key, used: map[string]time.Time{}}, nil
}

func ms(t time.Time) int64 { return t.UnixMilli() }

func fromMS(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return time.UnixMilli(v.Int64)
}

func hashOf(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

// deviceIDLetters lowercase letters give 21*log2(26) = 98.7 bits of entropy.
const deviceIDLetters = 21

// RandomLetters returns n random lowercase letters (no digits, so the audit redactor's
// digit-run patterns can never mask an id built from it). Rejection sampling keeps it
// free of modulo bias.
func RandomLetters(n int) (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz"
	out := make([]byte, 0, n)
	buf := make([]byte, n+n/2+8)
	for len(out) < n {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			if b < 208 { // 208 = 26*8, the largest multiple of 26 below 256
				out = append(out, alphabet[b%26])
				if len(out) == n {
					break
				}
			}
		}
	}
	return string(out), nil
}

func randBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	_, err := rand.Read(b)
	return b, err
}

// normalizeScopes validates and canonicalizes a scope list.
func normalizeScopes(in []string) ([]string, error) {
	if len(in) == 0 {
		return slices.Clone(defaultScopes), nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !slices.Contains(allowedScopes, s) {
			return nil, ErrInvalid
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out, nil
}

func splitScopes(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

// normalizeCode uppercases, drops separators and applies Crockford aliases.
func normalizeCode(code string) (string, bool) {
	var b strings.Builder
	for _, r := range strings.ToUpper(code) {
		switch {
		case r == '-' || unicode.IsSpace(r):
			continue
		case r == 'O':
			r = '0'
		case r == 'I' || r == 'L':
			r = '1'
		}
		if r > unicode.MaxASCII || !strings.ContainsRune(crockford, r) {
			return "", false
		}
		b.WriteRune(r)
	}
	if b.Len() != codeLen {
		return "", false
	}
	return b.String(), true
}

func (s *Store) tenantExists(ctx context.Context, id string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM tenants WHERE id = ?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// CreateCode mints a one-use pairing code (XXXXX-XXXXX, valid CodeTTL). A client
// code needs an existing tenant; a studio code is unscoped when tenant is empty.
// Empty scopes grant events, read, handoff and push.
func (s *Store) CreateCode(ctx context.Context, role Role, tenant string, scopes []string) (string, error) {
	issued, err := s.CreateCodeDetails(ctx, role, tenant, scopes)
	if errors.Is(err, ErrUnknownTenant) {
		return "", ErrInvalid
	}
	return issued.Code, err
}

// PairingCode is the one-time credential and metadata returned at issuance.
type PairingCode struct {
	Code      string
	ExpiresAt time.Time
	Scopes    []string
}

// CreateCodeDetails mints a pairing code and returns its effective scopes and expiry.
func (s *Store) CreateCodeDetails(ctx context.Context, role Role, tenant string, scopes []string) (PairingCode, error) {
	if role != RoleStudio && role != RoleClient {
		return PairingCode{}, ErrInvalid
	}
	if role == RoleClient && tenant == "" {
		return PairingCode{}, ErrInvalid
	}
	sc, err := normalizeScopes(scopes)
	if err != nil {
		return PairingCode{}, err
	}
	scope, tenantArg := ScopeUnscoped, any(nil)
	if tenant != "" {
		ok, err := s.tenantExists(ctx, tenant)
		if err != nil {
			return PairingCode{}, err
		}
		if !ok {
			return PairingCode{}, ErrUnknownTenant
		}
		scope, tenantArg = ScopeTenant, tenant
	}
	raw, err := randBytes(codeLen)
	if err != nil {
		return PairingCode{}, err
	}
	norm := make([]byte, codeLen)
	for i, b := range raw {
		norm[i] = crockford[b&31] // 256 is a multiple of 32: no modulo bias
	}
	now := s.now()
	expires := now.Add(CodeTTL)
	s.prune(ctx, now)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO device_pair_codes
		(code_hash, role, scope, tenant_id, scopes, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		hashOf(string(norm)), string(role), string(scope), tenantArg, strings.Join(sc, ","), ms(now), ms(expires)); err != nil {
		return PairingCode{}, errors.New("devices: store code")
	}
	return PairingCode{Code: string(norm[:5]) + "-" + string(norm[5:]), ExpiresAt: time.UnixMilli(ms(expires)).UTC(), Scopes: sc}, nil
}

// prune drops expired codes and tokens. Best effort: failures are ignored.
func (s *Store) prune(ctx context.Context, now time.Time) {
	_, _ = s.db.ExecContext(ctx, `DELETE FROM device_tokens WHERE expires_at <= ?`, ms(now))
	_, _ = s.db.ExecContext(ctx, `DELETE FROM device_pair_codes WHERE expires_at <= ?`, ms(now))
}

func pairMessage(normCode string, pub []byte) []byte {
	return []byte(pairContext + normCode + "\n" + base64.RawURLEncoding.EncodeToString(pub))
}

// Pair redeems a code for a new device after the caller proves possession of
// the private key. The code is consumed in the same transaction that inserts
// the device; a bad signature never touches the code. Every failure is ErrPairing.
func (s *Store) Pair(ctx context.Context, code, name string, publicKey, signature []byte) (Device, error) {
	norm, ok := normalizeCode(code)
	name = strings.TrimSpace(name)
	if !ok || !validName(name) || !validPublicKey(publicKey) || len(signature) != ed25519.SignatureSize ||
		!ed25519.Verify(ed25519.PublicKey(publicKey), pairMessage(norm, publicKey), signature) {
		return Device{}, ErrPairing
	}
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Device{}, ErrPairing
	}
	defer func() { _ = tx.Rollback() }()

	var role, scope, scopes string
	var tenant sql.NullString
	err = tx.QueryRowContext(ctx, `UPDATE device_pair_codes SET used_at = ?
		WHERE code_hash = ? AND used_at IS NULL AND expires_at > ?
		RETURNING role, scope, tenant_id, scopes`, ms(now), hashOf(norm), ms(now)).Scan(&role, &scope, &tenant, &scopes)
	if err != nil {
		return Device{}, ErrPairing
	}
	suffix, err := RandomLetters(deviceIDLetters)
	if err != nil {
		return Device{}, ErrPairing
	}
	id := "dev_" + suffix
	if _, err := tx.ExecContext(ctx, `INSERT INTO devices
		(id, name, role, scope, tenant_id, scopes, public_key, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, name, role, scope, tenant, scopes, []byte(publicKey), ms(now)); err != nil {
		return Device{}, ErrPairing // duplicate key, vanished tenant: rolled back, code stays usable
	}
	if err := tx.Commit(); err != nil {
		return Device{}, ErrPairing
	}
	return Device{ID: id, Name: name, Role: Role(role), Scope: Scope(scope), TenantID: tenant.String,
		Scopes: splitScopes(scopes), PublicKey: slices.Clone(ed25519.PublicKey(publicKey)), CreatedAt: time.UnixMilli(ms(now))}, nil
}

func validName(n string) bool {
	if n == "" || len(n) > maxNameLen {
		return false
	}
	for _, r := range n {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// Challenge returns a stateless nonce bound to deviceID, valid for ChallengeTTL.
// It never reads the database, so unknown, revoked and live devices get
// indistinguishable answers and callers cannot grow memory.
func (s *Store) Challenge(deviceID string) (nonce string, expires time.Time) {
	rnd := make([]byte, 16)
	if _, err := rand.Read(rnd); err != nil {
		panic("devices: crypto/rand failed")
	}
	expires = s.now().Add(ChallengeTTL).Truncate(time.Millisecond)
	buf := make([]byte, 0, 16+8+32)
	buf = append(buf, rnd...)
	buf = binary.BigEndian.AppendUint64(buf, uint64(expires.UnixMilli()))
	buf = append(buf, s.challengeMAC(deviceID, buf)...)
	return base64.RawURLEncoding.EncodeToString(buf), expires
}

func (s *Store) challengeMAC(deviceID string, body []byte) []byte {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(challengeMACCtx + deviceID + "\n"))
	m.Write(body)
	return m.Sum(nil)
}

// parseNonce checks MAC (bound to deviceID) and expiry; returns the random part.
func (s *Store) parseNonce(deviceID, nonce string, now time.Time) (string, time.Time, bool) {
	buf, err := base64.RawURLEncoding.DecodeString(nonce)
	if err != nil || len(buf) != 16+8+32 {
		return "", time.Time{}, false
	}
	if !hmac.Equal(buf[24:], s.challengeMAC(deviceID, buf[:24])) {
		return "", time.Time{}, false
	}
	exp := time.UnixMilli(int64(binary.BigEndian.Uint64(buf[16:24])))
	if !now.Before(exp) {
		return "", time.Time{}, false
	}
	return string(buf[:16]), exp, true
}

// spend marks a nonce used; false when already spent or the set is full.
func (s *Store) spend(rnd string, exp, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, e := range s.used {
		if !now.Before(e) {
			delete(s.used, k)
		}
	}
	if _, dup := s.used[rnd]; dup || len(s.used) >= maxUsedNonces {
		return false
	}
	s.used[rnd] = exp
	return true
}

// Token exchanges a signed challenge for a short-lived access token. The nonce
// is single-use and only spent after the signature verified. Every failure is ErrAuth.
func (s *Store) Token(ctx context.Context, deviceID, nonce string, signature []byte) (token string, expires time.Time, err error) {
	now := s.now()
	rnd, nexp, ok := s.parseNonce(deviceID, nonce, now)
	if !ok || len(signature) != ed25519.SignatureSize {
		return "", time.Time{}, ErrAuth
	}
	var pub []byte
	err = s.db.QueryRowContext(ctx, `SELECT d.public_key FROM devices d
		WHERE d.id = ? AND d.revoked_at IS NULL
		AND (d.tenant_id IS NULL OR EXISTS (SELECT 1 FROM tenants t WHERE t.id = d.tenant_id))`, deviceID).Scan(&pub)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return "", time.Time{}, ErrAuth
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), []byte(tokenContext+deviceID+"\n"+nonce), signature) {
		return "", time.Time{}, ErrAuth
	}
	if !s.spend(rnd, nexp, now) {
		return "", time.Time{}, ErrAuth
	}
	raw, err := randBytes(32)
	if err != nil {
		return "", time.Time{}, ErrAuth
	}
	token = TokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
	expires = now.Add(TokenTTL)
	s.prune(ctx, now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", time.Time{}, ErrAuth
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `INSERT INTO device_tokens (hash, device_id, created_at, expires_at)
		SELECT ?, id, ?, ? FROM devices WHERE id = ? AND revoked_at IS NULL`, hashOf(token), ms(now), ms(expires), deviceID)
	if err != nil {
		return "", time.Time{}, ErrAuth
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", time.Time{}, ErrAuth
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM device_tokens WHERE device_id = ? AND hash NOT IN (
		SELECT hash FROM device_tokens WHERE device_id = ? ORDER BY created_at DESC, rowid DESC LIMIT ?)`,
		deviceID, deviceID, MaxLiveTokens); err != nil {
		return "", time.Time{}, ErrAuth
	}
	if _, err := tx.ExecContext(ctx, `UPDATE devices SET last_seen = ? WHERE id = ?`, ms(now), deviceID); err != nil {
		return "", time.Time{}, ErrAuth
	}
	if err := tx.Commit(); err != nil {
		return "", time.Time{}, ErrAuth
	}
	return token, expires, nil
}

// TokenID is the non-secret identifier of a raw token (a prefix of its hash).
func TokenID(raw string) string { return hex.EncodeToString(hashOf(raw)[:tokenIDBytes]) }

const authSelect = `SELECT d.id, d.role, d.scope, d.tenant_id, d.scopes, t.hash, t.expires_at
	FROM device_tokens t JOIN devices d ON d.id = t.device_id
	WHERE %s AND t.expires_at > ? AND d.revoked_at IS NULL
	AND (d.tenant_id IS NULL OR EXISTS (SELECT 1 FROM tenants x WHERE x.id = d.tenant_id))`

func (s *Store) authenticate(ctx context.Context, where string, arg any) (Principal, bool, error) {
	var p Principal
	var role, scope, scopes string
	var tenant sql.NullString
	var hash []byte
	var exp int64
	err := s.db.QueryRowContext(ctx, strings.Replace(authSelect, "%s", where, 1), arg, ms(s.now())).
		Scan(&p.DeviceID, &role, &scope, &tenant, &scopes, &hash, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, false, nil
	}
	if err != nil {
		// A database failure is not a revoked device: callers must tell them apart.
		return Principal{}, false, fmt.Errorf("devices: authenticate: %w", err)
	}
	p.Role, p.Scope, p.TenantID, p.Scopes = Role(role), Scope(scope), tenant.String, splitScopes(scopes)
	p.TokenID, p.ExpiresAt = hex.EncodeToString(hash[:tokenIDBytes]), time.UnixMilli(exp)
	return p, true, nil
}

// Authenticate resolves a raw access token. Revoked, expired or unknown => not
// ok with a nil error; a database failure returns the error.
func (s *Store) Authenticate(ctx context.Context, rawToken string) (Principal, bool, error) {
	if !strings.HasPrefix(rawToken, TokenPrefix) || len(rawToken) > 128 {
		return Principal{}, false, nil
	}
	return s.authenticate(ctx, "t.hash = ?", hashOf(rawToken))
}

// AuthenticateByID re-checks a token by its non-secret id, for long-lived streams.
func (s *Store) AuthenticateByID(ctx context.Context, tokenID string) (Principal, bool, error) {
	id, err := hex.DecodeString(tokenID)
	if err != nil || len(id) != tokenIDBytes {
		return Principal{}, false, nil
	}
	return s.authenticate(ctx, "substr(t.hash, 1, 12) = ?", id)
}

const deviceCols = `id, name, role, scope, tenant_id, scopes, public_key, created_at, last_seen, revoked_at`

type scanner interface{ Scan(...any) error }

func scanDevice(r scanner) (Device, error) {
	var d Device
	var role, scope, scopes string
	var tenant sql.NullString
	var created int64
	var seen, revoked sql.NullInt64
	var pub []byte
	if err := r.Scan(&d.ID, &d.Name, &role, &scope, &tenant, &scopes, &pub, &created, &seen, &revoked); err != nil {
		return Device{}, err
	}
	d.Role, d.Scope, d.TenantID, d.Scopes = Role(role), Scope(scope), tenant.String, splitScopes(scopes)
	d.PublicKey, d.CreatedAt, d.LastSeen, d.RevokedAt = pub, time.UnixMilli(created), fromMS(seen), fromMS(revoked)
	return d, nil
}

// List returns devices, newest first.
func (s *Store) List(ctx context.Context, f Filter) ([]Device, error) {
	q := `SELECT ` + deviceCols + ` FROM devices WHERE 1 = 1`
	var args []any
	if f.TenantID != "" {
		q += ` AND tenant_id = ?`
		args = append(args, f.TenantID)
	}
	if f.Role != "" {
		q += ` AND role = ?`
		args = append(args, string(f.Role))
	}
	if !f.IncludeRevoked {
		q += ` AND revoked_at IS NULL`
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY created_at DESC, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Get returns one device (revoked ones included) or ErrNotFound.
func (s *Store) Get(ctx context.Context, id string) (Device, error) {
	d, err := scanDevice(s.db.QueryRowContext(ctx, `SELECT `+deviceCols+` FROM devices WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Device{}, ErrNotFound
	}
	return d, err
}

// Revoke disables a device and deletes its tokens and push row. Idempotent.
func (s *Store) Revoke(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE devices SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?`, ms(s.now()), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM device_tokens WHERE device_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM device_push WHERE device_id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// PushKind is a push transport.
type PushKind string

const (
	PushUnifiedPush PushKind = "unifiedpush"
	PushNtfy        PushKind = "ntfy"
	PushWebhook     PushKind = "webhook"
)

// Push is a device's push registration. Endpoint is sensitive: never log it.
type Push struct {
	DeviceID  string
	Kind      PushKind
	Endpoint  string
	Salt      []byte
	CreatedAt time.Time
}

// SetPush upserts the push row of an active device with a fresh random salt.
func (s *Store) SetPush(ctx context.Context, deviceID string, kind PushKind, endpoint string) (Push, error) {
	if kind != PushUnifiedPush && kind != PushNtfy && kind != PushWebhook {
		return Push{}, ErrInvalid
	}
	if endpoint == "" || len(endpoint) > maxEndpointLen {
		return Push{}, ErrInvalid
	}
	salt, err := randBytes(16)
	if err != nil {
		return Push{}, err
	}
	now := s.now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO device_push (device_id, kind, endpoint, salt, created_at)
		SELECT id, ?, ?, ?, ? FROM devices WHERE id = ? AND revoked_at IS NULL
		ON CONFLICT(device_id) DO UPDATE SET kind = excluded.kind, endpoint = excluded.endpoint,
			salt = excluded.salt, created_at = excluded.created_at`, string(kind), endpoint, salt, ms(now), deviceID)
	if err != nil {
		return Push{}, errors.New("devices: store push")
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return Push{}, ErrNotFound
	}
	return Push{DeviceID: deviceID, Kind: kind, Endpoint: endpoint, Salt: salt, CreatedAt: time.UnixMilli(ms(now))}, nil
}

// GetPush returns the push row or ErrNotFound.
func (s *Store) GetPush(ctx context.Context, deviceID string) (Push, error) {
	p, err := scanPush(s.db.QueryRowContext(ctx, `SELECT device_id, kind, endpoint, salt, created_at FROM device_push WHERE device_id = ?`, deviceID))
	if errors.Is(err, sql.ErrNoRows) {
		return Push{}, ErrNotFound
	}
	return p, err
}

func scanPush(r scanner) (Push, error) {
	var p Push
	var kind string
	var at int64
	if err := r.Scan(&p.DeviceID, &kind, &p.Endpoint, &p.Salt, &at); err != nil {
		return Push{}, err
	}
	p.Kind, p.CreatedAt = PushKind(kind), time.UnixMilli(at)
	return p, nil
}

// DeletePush removes the push row (no error when absent).
func (s *Store) DeletePush(ctx context.Context, deviceID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM device_push WHERE device_id = ?`, deviceID)
	return err
}

// ListPushForTenant returns push rows of active devices bound to the tenant plus
// those of unscoped studio devices.
func (s *Store) ListPushForTenant(ctx context.Context, tenantID string) ([]Push, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p.device_id, p.kind, p.endpoint, p.salt, p.created_at
		FROM device_push p JOIN devices d ON d.id = p.device_id
		WHERE d.revoked_at IS NULL AND (d.tenant_id = ? OR (d.role = 'studio' AND d.scope = 'unscoped'))
		ORDER BY p.created_at, p.device_id`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Push
	for rows.Next() {
		p, err := scanPush(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
