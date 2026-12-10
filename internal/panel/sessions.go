package panel

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"
)

// adminCred is how the panel authenticates one call to the Admin handler.
// Persistent sessions carry only tokenID (the in-process principal); the raw
// bearer token exists only for the login probe and in the memory-only mode
// used without an engine database.
type adminCred struct {
	token   string
	tokenID string
}

func (se *sessionEntry) cred() adminCred {
	return adminCred{token: se.token, tokenID: se.tokenID}
}

func sha256Sum(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

// csrfFor derives the per-session CSRF token from the session id, so only the
// cookie holder can compute it and only its hash is stored.
func csrfFor(sid string) string {
	return hex.EncodeToString(sha256Sum("whosqu-panel-csrf\x00" + sid))
}

const sessionDBTimeout = 5 * time.Second

func (s *Server) createSessionDB(ctx context.Context, tokenID, role, scope, tenant string) (*sessionEntry, error) {
	sid, err := randomHex(32)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, sessionDBTimeout)
	defer cancel()
	now := s.now()
	csrf := csrfFor(sid)
	var tid any
	if tenant != "" {
		tid = tenant
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM panel_sessions WHERE expires_at <= ? OR last_seen <= ?`,
		now.UnixMilli(), now.Add(-idleTTL).UnixMilli()); err != nil {
		return nil, err
	}
	// Hard capacity bound: drop the least recently used rows.
	if _, err := tx.ExecContext(ctx, `DELETE FROM panel_sessions WHERE session_hash IN (
		SELECT session_hash FROM panel_sessions ORDER BY last_seen ASC
		LIMIT MAX(0, (SELECT count(*) FROM panel_sessions) - ? + 1))`, s.maxSess); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO panel_sessions
		(session_hash, token_id, role, scope, tenant_id, csrf_hash, created_at, last_seen, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sha256Sum(sid), tokenID, role, scope, tid, sha256Sum(csrf),
		now.UnixMilli(), now.UnixMilli(), now.Add(maxSessionTTL).UnixMilli()); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &sessionEntry{id: sid, tokenID: tokenID, csrf: csrf, role: role, scope: scope,
		tenant: tenant, createdAt: now, lastSeen: now}, nil
}

// getSessionDB returns nil for a missing, expired or unreadable session
// (fail closed: any database error means no session).
func (s *Server) getSessionDB(ctx context.Context, sid string) *sessionEntry {
	ctx, cancel := context.WithTimeout(ctx, sessionDBTimeout)
	defer cancel()
	now := s.now()
	h := sha256Sum(sid)
	var (
		se                        = &sessionEntry{id: sid}
		tid                       sql.NullString
		csrfHash                  []byte
		created, lastSeen, expiry int64
	)
	err := s.db.QueryRowContext(ctx, `SELECT token_id, role, scope, tenant_id, csrf_hash, created_at, last_seen, expires_at
		FROM panel_sessions WHERE session_hash = ?`, h).
		Scan(&se.tokenID, &se.role, &se.scope, &tid, &csrfHash, &created, &lastSeen, &expiry)
	if err != nil {
		return nil
	}
	se.csrf = csrfFor(sid)
	if subtle.ConstantTimeCompare(csrfHash, sha256Sum(se.csrf)) != 1 {
		return nil
	}
	se.tenant = tid.String
	se.createdAt = time.UnixMilli(created)
	se.lastSeen = time.UnixMilli(lastSeen)
	if now.UnixMilli() >= expiry || now.Sub(se.lastSeen) > idleTTL || now.Sub(se.createdAt) > maxSessionTTL {
		s.deleteSessionDB(ctx, sid)
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE panel_sessions SET last_seen = ? WHERE session_hash = ?`,
		now.UnixMilli(), h); err != nil {
		return nil
	}
	se.lastSeen = now
	return se
}

func (s *Server) updateSessionRoleDB(ctx context.Context, se *sessionEntry, role, scope string) {
	ctx, cancel := context.WithTimeout(ctx, sessionDBTimeout)
	defer cancel()
	_, _ = s.db.ExecContext(ctx, `UPDATE panel_sessions SET role = ?, scope = ? WHERE session_hash = ?`,
		role, scope, sha256Sum(se.id))
}

func (s *Server) deleteSessionDB(ctx context.Context, sid string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionDBTimeout)
	defer cancel()
	_, _ = s.db.ExecContext(ctx, `DELETE FROM panel_sessions WHERE session_hash = ?`, sha256Sum(sid))
}

func (s *Server) countSessionsDB() int {
	ctx, cancel := context.WithTimeout(context.Background(), sessionDBTimeout)
	defer cancel()
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM panel_sessions WHERE expires_at > ?`,
		s.now().UnixMilli()).Scan(&n); err != nil {
		return 0
	}
	return n
}

var errNoSessionStore = errors.New("panel: session store unavailable")
