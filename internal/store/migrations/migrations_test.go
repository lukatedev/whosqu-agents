package migrations_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
)

func openFreshSQLite(t *testing.T, name string) *sql.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), name)
	dsn := "file:" + dbPath + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("sql.Open(%s): %v", name, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)

	var fk int
	if err := db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatalf("PRAGMA foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Fatalf("PRAGMA foreign_keys = %d, want 1", fk)
	}
	return db
}

func applyAll(t *testing.T, db *sql.DB, files []migrations.File) {
	t.Helper()
	if len(files) == 0 {
		t.Fatalf("expected at least 1 migration file")
	}
	for _, f := range files {
		if _, err := db.Exec(f.SQL); err != nil {
			t.Fatalf("apply %s (v%d): %v", f.Name, f.Version, err)
		}
	}
	var integrity string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil {
		t.Fatalf("PRAGMA integrity_check: %v", err)
	}
	if integrity != "ok" {
		t.Fatalf("PRAGMA integrity_check = %q, want ok", integrity)
	}
	rows, err := db.Query("PRAGMA foreign_key_check")
	if err != nil {
		t.Fatalf("PRAGMA foreign_key_check: %v", err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatalf("PRAGMA foreign_key_check reported violations")
	}
}

func TestMigrations_ApplyFreshSQLiteAndEnforceFKRestrict(t *testing.T) {
	// 1. Apply engine.db v1 migrations and verify constraints.
	engineFiles, err := migrations.EngineFiles()
	if err != nil {
		t.Fatalf("EngineFiles(): %v", err)
	}
	engineDB := openFreshSQLite(t, "engine.db")
	applyAll(t, engineDB, engineFiles)

	if _, err := engineDB.Exec(`INSERT INTO tenants (id, name, paused, plan, timezone, lead, created_at) VALUES ('acme', 'Acme Shop', 0, 'starter', 'America/Bogota', 1, 1000)`); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}
	var tz string
	var lead int
	if err := engineDB.QueryRow(`SELECT timezone, lead FROM tenants WHERE id = 'acme'`).Scan(&tz, &lead); err != nil || tz != "America/Bogota" || lead != 1 {
		t.Fatalf("tenant timezone/lead = %q/%d, err %v", tz, lead, err)
	}
	if _, err := engineDB.Exec(`INSERT INTO tenants (id, name, lead, created_at) VALUES ('second', 'Second', 1, 1000)`); err == nil {
		t.Fatalf("expected a second lead tenant to be rejected")
	}
	// admin_tokens scope/role CHECK: scoped studio token requires tenant_id; unscoped forbids it.
	if _, err := engineDB.Exec(`INSERT INTO admin_tokens (id, name, hash, role, scope, tenant_id, created_at) VALUES ('tok-bad', 'bad', X'01', 'studio', 'tenant', NULL, 1000)`); err == nil {
		t.Fatalf("expected CHECK failure for tenant-scoped studio token without tenant_id")
	}
	if _, err := engineDB.Exec(`INSERT INTO admin_tokens (id, name, hash, role, scope, tenant_id, created_at) VALUES ('tok-ok', 'ok', X'02', 'studio', 'tenant', 'acme', 1000)`); err != nil {
		t.Fatalf("insert valid tenant-scoped studio token: %v", err)
	}
	if _, err := engineDB.Exec(`INSERT INTO admin_audit (at, token_id, role, action, target_redacted, decision, prev_hash, row_hash) VALUES (1000, 'tok-ok', 'studio', 'read', '/tenants/acme', 'allow', '00', 'aa')`); err != nil {
		t.Fatalf("insert admin_audit: %v", err)
	}
	if _, err := engineDB.Exec(`INSERT INTO host_budget_day (day, cost_micro_usd) VALUES ('2026-12-05', 5000)`); err != nil {
		t.Fatalf("insert host_budget_day: %v", err)
	}

	// panel_sessions (engine v2): hashes only, role/scope constrained.
	if _, err := engineDB.Exec(`INSERT INTO panel_sessions (session_hash, token_id, role, scope, tenant_id, csrf_hash, created_at, last_seen, expires_at) VALUES (X'AA', 'tok-ok', 'studio', 'tenant', 'acme', X'BB', 1000, 1000, 2000)`); err != nil {
		t.Fatalf("insert panel_sessions: %v", err)
	}
	if _, err := engineDB.Exec(`INSERT INTO panel_sessions (session_hash, token_id, role, scope, csrf_hash, created_at, last_seen, expires_at) VALUES (X'AB', 'tok-ok', 'root', 'tenant', X'BB', 1000, 1000, 2000)`); err == nil {
		t.Fatalf("expected CHECK failure for panel_sessions role")
	}
	if len(engineFiles) != 3 || engineFiles[1].Name != "002_panel_sessions.sql" || engineFiles[2].Name != "003_devices.sql" {
		t.Fatalf("engine migrations: %+v", engineFiles)
	}

	// devices (engine v3): same role/scope/tenant CHECK style as admin_tokens, FK cascade from tenants.
	key := func(b byte) []byte { return append(make([]byte, 31), b) }
	if _, err := engineDB.Exec(`INSERT INTO devices (id, name, role, scope, tenant_id, public_key, created_at) VALUES ('d-bad', 'x', 'client', 'unscoped', NULL, ?, 1)`, key(1)); err == nil {
		t.Fatalf("expected CHECK failure for unscoped client device")
	}
	if _, err := engineDB.Exec(`INSERT INTO devices (id, name, role, scope, tenant_id, public_key, created_at) VALUES ('d-bad', 'x', 'studio', 'tenant', NULL, ?, 1)`, key(1)); err == nil {
		t.Fatalf("expected CHECK failure for tenant-scoped device without tenant")
	}
	if _, err := engineDB.Exec(`INSERT INTO devices (id, name, role, scope, tenant_id, public_key, created_at) VALUES ('d-bad', 'x', 'studio', 'unscoped', 'acme', ?, 1)`, key(1)); err == nil {
		t.Fatalf("expected CHECK failure for unscoped device with tenant")
	}
	if _, err := engineDB.Exec(`INSERT INTO devices (id, name, role, scope, tenant_id, public_key, created_at) VALUES ('d-bad', 'x', 'studio', 'unscoped', NULL, X'01', 1)`); err == nil {
		t.Fatalf("expected CHECK failure for short public key")
	}
	if _, err := engineDB.Exec(`INSERT INTO devices (id, name, role, scope, tenant_id, public_key, created_at) VALUES ('d-ok', 'x', 'client', 'tenant', 'acme', ?, 1)`, key(1)); err != nil {
		t.Fatalf("insert device: %v", err)
	}
	if _, err := engineDB.Exec(`INSERT INTO devices (id, name, role, scope, tenant_id, public_key, created_at) VALUES ('d-dup', 'x', 'studio', 'unscoped', NULL, ?, 1)`, key(1)); err == nil {
		t.Fatalf("expected UNIQUE failure for duplicate public key")
	}
	if _, err := engineDB.Exec(`INSERT INTO device_tokens (hash, device_id, created_at, expires_at) VALUES (X'AA', 'd-ok', 1, 2)`); err != nil {
		t.Fatalf("insert device token: %v", err)
	}
	if _, err := engineDB.Exec(`INSERT INTO device_push (device_id, kind, endpoint, salt, created_at) VALUES ('d-ok', 'carrier-pigeon', 'x', X'01', 1)`); err == nil {
		t.Fatalf("expected CHECK failure for push kind")
	}
	if _, err := engineDB.Exec(`INSERT INTO device_push (device_id, kind, endpoint, salt, created_at) VALUES ('d-ok', 'ntfy', 'x', X'01', 1)`); err != nil {
		t.Fatalf("insert device push: %v", err)
	}
	if _, err := engineDB.Exec(`DELETE FROM tenants WHERE id = 'acme'`); err != nil {
		t.Fatalf("delete tenant: %v", err)
	}
	var left int
	if err := engineDB.QueryRow(`SELECT (SELECT COUNT(*) FROM devices) + (SELECT COUNT(*) FROM device_tokens) + (SELECT COUNT(*) FROM device_push)`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("tenant delete left %d device rows (%v)", left, err)
	}

	// 2. Apply agent.db v1 migrations and prove FK ON DELETE RESTRICT + v1 schema invariants.
	agentFiles, err := migrations.AgentFiles()
	if err != nil {
		t.Fatalf("AgentFiles(): %v", err)
	}
	agentDB := openFreshSQLite(t, "agent.db")
	applyAll(t, agentDB, agentFiles)

	// 5-tier trust CHECK: legacy 'guest' must be rejected; all 5 v1 tiers accepted.
	if _, err := agentDB.Exec(`INSERT INTO contacts (id, display_name, trust, created_at) VALUES ('c-legacy', 'Legacy', 'guest', 1000)`); err == nil {
		t.Fatalf("expected CHECK failure for legacy trust tier 'guest'")
	}
	for i, tier := range []string{"untrusted", "customer", "staff", "owner", "system"} {
		id := "c-" + tier
		if _, err := agentDB.Exec(`INSERT INTO contacts (id, display_name, trust, audit_hmac_salt, created_at) VALUES (?, ?, ?, X'deadbeef', ?)`, id, tier, tier, 1000+i); err != nil {
			t.Fatalf("insert contact tier %q: %v", tier, err)
		}
	}

	// Insert a memory referencing contact 'c-customer' and prove DELETE of that contact is REFUSED (ON DELETE RESTRICT).
	if _, err := agentDB.Exec(`
		INSERT INTO memories (id, scope, owner_profile, contact_id, title, content, provenance, valid_from, created_at, updated_at)
		VALUES ('mem-1', 'private', 'customer', 'c-customer', 'pref', 'prefers email', 'customer', 1000, 1000, 1000)
	`); err != nil {
		t.Fatalf("insert memory: %v", err)
	}
	if _, err := agentDB.Exec(`DELETE FROM contacts WHERE id = 'c-customer'`); err == nil {
		t.Fatalf("expected DELETE FROM contacts referenced by memories to fail due to ON DELETE RESTRICT, but it succeeded")
	}

	// Verify audience cleanup trigger when deleting the memory, then contact deletion succeeds once unreferenced.
	if _, err := agentDB.Exec(`INSERT INTO audience (kind, ref_id, profile_id) VALUES ('memory', 'mem-1', 'staff')`); err != nil {
		t.Fatalf("insert audience: %v", err)
	}
	if _, err := agentDB.Exec(`DELETE FROM memories WHERE id = 'mem-1'`); err != nil {
		t.Fatalf("delete memory: %v", err)
	}
	var audCount int
	if err := agentDB.QueryRow(`SELECT COUNT(*) FROM audience WHERE kind = 'memory' AND ref_id = 'mem-1'`).Scan(&audCount); err != nil {
		t.Fatalf("count audience: %v", err)
	}
	if audCount != 0 {
		t.Fatalf("memories_ad trigger left %d orphaned audience rows", audCount)
	}
	if _, err := agentDB.Exec(`DELETE FROM contacts WHERE id = 'c-customer'`); err != nil {
		t.Fatalf("delete unreferenced contact should succeed: %v", err)
	}

	// Prove episodes.contact_id also enforces ON DELETE RESTRICT.
	if _, err := agentDB.Exec(`
		INSERT INTO episodes (id, scope, owner_profile, contact_id, title, summary, provenance, occurred_at, created_at)
		VALUES ('ep-1', 'private', 'staff', 'c-staff', 'order', 'placed order', 'staff', 1000, 1000)
	`); err != nil {
		t.Fatalf("insert episode: %v", err)
	}
	if _, err := agentDB.Exec(`DELETE FROM contacts WHERE id = 'c-staff'`); err == nil {
		t.Fatalf("expected DELETE FROM contacts referenced by episodes to fail due to ON DELETE RESTRICT")
	}

	// Verify outbox + outbox_progress, 4-class tool_calls.effect, origin-bound approvals, and hash-chained audit_log.
	res, err := agentDB.Exec(`
		INSERT INTO outbox (idempotency_key, channel, account, chat_id, payload_json, created_at)
		VALUES ('idem-1', 'wa-bridge', 'acct-1', 'chat-1', '{"text":"hi"}', 1000)
	`)
	if err != nil {
		t.Fatalf("insert outbox: %v", err)
	}
	outboxID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("outbox LastInsertId: %v", err)
	}
	if _, err := agentDB.Exec(`INSERT INTO outbox_progress (outbox_id, piece_index, platform_id, sent_at) VALUES (?, 0, 'plat-0', 1001)`, outboxID); err != nil {
		t.Fatalf("insert outbox_progress: %v", err)
	}

	if _, err := agentDB.Exec(`INSERT INTO conversations (id, channel, account, chat_id, profile_id, principal_id, created_at, last_activity_at) VALUES ('conv-1', 'fake', 'acct-1', 'chat-1', 'owner', 'c-owner', 1000, 1000)`); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := agentDB.Exec(`INSERT INTO turns (id, conversation_id, state, started_at) VALUES ('turn-1', 'conv-1', 'running', 1000)`); err != nil {
		t.Fatalf("insert turn: %v", err)
	}
	if _, err := agentDB.Exec(`INSERT INTO tool_calls (turn_id, call_id, tool, effect, args_hash, state, started_at) VALUES ('turn-1', 'call-bad', 'send_file', 'write', 'abc', 'started', 1000)`); err == nil {
		t.Fatalf("expected CHECK failure for legacy tool_calls.effect 'write'")
	}
	if _, err := agentDB.Exec(`INSERT INTO tool_calls (turn_id, call_id, tool, effect, args_hash, state, started_at) VALUES ('turn-1', 'call-1', 'send_file', 'write_sensitive', 'abc', 'started', 1000)`); err != nil {
		t.Fatalf("insert tool_calls write_sensitive: %v", err)
	}
	if _, err := agentDB.Exec(`
		INSERT INTO approvals (id, turn_id, call_id, profile_id, principal_id, tool, args_json, args_hash, args_summary_redacted, requested_by, expires_at, created_at)
		VALUES ('apr-1', 'turn-1', 'call-1', 'owner', 'c-owner', 'send_file', '{}', 'abc', 'send catalog', 'c-owner', 2000, 1000)
	`); err != nil {
		t.Fatalf("insert approval with origin columns: %v", err)
	}
	if _, err := agentDB.Exec(`
		INSERT INTO audit_log (at, profile_id, principal_id, principal_hmac, turn_id, stage, tool, decision, prev_hash, row_hash)
		VALUES (1000, 'owner', 'c-owner', 'hmac-1', 'turn-1', 'pre_tool', 'send_file', 'hitl', '00', 'bb')
	`); err != nil {
		t.Fatalf("insert audit_log hash chain: %v", err)
	}
}

// TestAgentMigration003_PolicyToolCalls proves the quota table counts a (turn, call) once.
func TestAgentMigration003_PolicyToolCalls(t *testing.T) {
	files, err := migrations.AgentFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 3 || files[2].Name != "003_policy_tool_calls.sql" {
		t.Fatalf("want migration 003, got %+v", files)
	}
	db := openFreshSQLite(t, "agent.db")
	applyAll(t, db, files)
	ins := `INSERT INTO policy_tool_calls (profile_id, tool, turn_id, call_id, at_ms) VALUES ('owner', 'web_fetch', 't1', ?, 1)`
	if _, err := db.Exec(ins, "c1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ins, "c1"); err == nil {
		t.Fatal("the same (turn, call) was counted twice")
	}
	if _, err := db.Exec(`INSERT INTO policy_tool_calls (profile_id, tool, turn_id, call_id) VALUES ('o', 't', 't', 'c')`); err == nil {
		t.Fatal("at_ms is optional")
	}
}

// TestAgentMigration004_InboundDedup proves the dedup key is (chat, external id).
func TestAgentMigration004_InboundDedup(t *testing.T) {
	files, err := migrations.AgentFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 4 || files[3].Name != "004_inbound_dedup.sql" {
		t.Fatalf("want migration 004, got %+v", files)
	}
	db := openFreshSQLite(t, "agent.db")
	applyAll(t, db, files)
	ins := `INSERT INTO inbound_dedup (normalized_chat_id, external_message_id, channel, content_hash, seen_at) VALUES (?, ?, 'c', '', 1)`
	if _, err := db.Exec(ins, "57300", "m1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ins, "57300", "m1"); err == nil {
		t.Fatal("same (chat, external id) stored twice")
	}
	if _, err := db.Exec(ins, "57301", "m1"); err != nil {
		t.Fatalf("different chat must not collide: %v", err)
	}
}

// TestAgentMigration005_Payments proves a review can only leave 'pending' with a
// decision time, the status and priority sets are closed, and a confirmation
// email is stored once.
func TestAgentMigration005_Payments(t *testing.T) {
	files, err := migrations.AgentFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 5 || files[4].Name != "005_payments.sql" {
		t.Fatalf("want migration 005, got %+v", files)
	}
	db := openFreshSQLite(t, "agent.db")
	applyAll(t, db, files)
	ins := `INSERT INTO payment_reviews (id, conversation_id, profile_id, principal_id, method, amount_minor, currency, paid_at, proof_ref, status, priority, decided_at, created_at)
		VALUES (?, 'c', 'customer', 'p', 'nequi', ?, 'COP', 1, 'ref', ?, ?, ?, 1)`
	if _, err := db.Exec(ins, "r1", 100, "pending", "normal", nil); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]any{
		"zero amount":       {"r2", 0, "pending", "normal", nil},
		"unknown status":    {"r3", 1, "approved", "normal", 1},
		"unknown priority":  {"r4", 1, "pending", "urgent", nil},
		"decided w/o time":  {"r5", 1, "confirmed", "normal", nil},
		"pending with time": {"r6", 1, "pending", "normal", 1},
	} {
		if _, err := db.Exec(ins, args...); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	conf := `INSERT INTO payment_confirmations (id, sender, trusted, received_at, amount_minor, currency, reference, raw_subject_hash, created_at) VALUES (?, 'bank@example.test', 1, 5, 100, 'COP', 'X1', 'h', 1)`
	if _, err := db.Exec(conf, "k1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(conf, "k2"); err == nil {
		t.Fatal("the same confirmation email was stored twice")
	}
}

// TestAgentMigration002_ApprovalExecutionBackfillsLegacyRows proves the
// execution column defaults to 0 and legacy execution tool names are flagged
// only by the one-time backfill.
func TestAgentMigration002_ApprovalExecutionBackfillsLegacyRows(t *testing.T) {
	files, err := migrations.AgentFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 2 || files[1].Name == "" {
		t.Fatalf("want migration 002, got %d files", len(files))
	}
	db := openFreshSQLite(t, "agent.db")
	applyAll(t, db, files[:1])
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO conversations (id, channel, account, chat_id, profile_id, principal_id, created_at, last_activity_at) VALUES ('c1', 'fake', 'a', 'x', 'owner', 'p', 1, 1)`)
	mustExec(`INSERT INTO turns (id, conversation_id, state, started_at) VALUES ('t1', 'c1', 'running', 1)`)
	for i, tool := range []string{"pc_exec", "claude_code_task", "claude_message", "send_file"} {
		mustExec(`INSERT INTO approvals (id, turn_id, call_id, profile_id, principal_id, tool, args_json, args_hash, requested_by, expires_at, created_at) VALUES (?, 't1', ?, 'owner', 'p', ?, '{}', 'h', 'p', 9, 1)`, tool, string(rune('a'+i)), tool)
	}
	applyAll(t, db, files[1:2])
	for tool, want := range map[string]int{"pc_exec": 1, "claude_code_task": 1, "claude_message": 1, "send_file": 0} {
		var got int
		if err := db.QueryRow(`SELECT execution FROM approvals WHERE id = ?`, tool).Scan(&got); err != nil || got != want {
			t.Fatalf("%s execution = %d (%v), want %d", tool, got, err, want)
		}
	}
	if _, err := db.Exec(`UPDATE approvals SET execution = 2 WHERE id = 'send_file'`); err == nil {
		t.Fatal("execution accepts values outside 0/1")
	}
}

// TestAgentMigration006_VIPAndHandoffPriority proves existing rows default to
// non-VIP, normal priority and in-hours, and the value sets are closed.
func TestAgentMigration006_VIPAndHandoffPriority(t *testing.T) {
	files, err := migrations.AgentFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 6 || files[5].Name != "006_vip_priority.sql" {
		t.Fatalf("want migration 006, got %+v", files)
	}
	db := openFreshSQLite(t, "agent.db")
	applyAll(t, db, files[:5])
	if _, err := db.Exec("INSERT INTO contacts (id, created_at) VALUES ('p1', 1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO conversations (id, channel, account, chat_id, profile_id, principal_id, created_at, last_activity_at) VALUES ('c1', 'fake', 'main', 'chat', 'customer', 'p1', 1, 1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO handoffs (conversation_id, cause, started_at) VALUES ('c1', 'escalation', 1)"); err != nil {
		t.Fatal(err)
	}
	applyAll(t, db, files[5:])
	var vip, ooh int
	var prio string
	if err := db.QueryRow("SELECT vip FROM contacts WHERE id = 'p1'").Scan(&vip); err != nil || vip != 0 {
		t.Fatalf("vip default %d %v", vip, err)
	}
	if err := db.QueryRow("SELECT priority, out_of_hours FROM handoffs WHERE conversation_id = 'c1'").Scan(&prio, &ooh); err != nil || prio != "normal" || ooh != 0 {
		t.Fatalf("handoff defaults %q %d %v", prio, ooh, err)
	}
	for name, q := range map[string]string{
		"vip 2":           "UPDATE contacts SET vip = 2",
		"priority urgent": "UPDATE handoffs SET priority = 'urgent'",
		"out_of_hours 2":  "UPDATE handoffs SET out_of_hours = 2",
	} {
		if _, err := db.Exec(q); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

// TestAgentMigration007_OrdersAndAppointments proves the order and appointment
// value sets are closed and an appointment must end after it starts.
func TestAgentMigration007_OrdersAndAppointments(t *testing.T) {
	files, err := migrations.AgentFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 7 || files[6].Name != "007_orders_appointments.sql" {
		t.Fatalf("want migration 007, got %+v", files)
	}
	db := openFreshSQLite(t, "agent.db")
	applyAll(t, db, files[:6])
	applyAll(t, db, files[6:])
	ok := []string{
		"INSERT INTO orders (id, conversation_id, contact_id, items, currency, created_at, updated_at) VALUES ('o1', 'c1', 'p1', '[]', 'COP', 1, 1)",
		"INSERT INTO appointments (id, conversation_id, contact_id, service, starts_at, ends_at, created_at, updated_at) VALUES ('a1', 'c1', 'p1', 'corte', 10, 20, 1, 1)",
	}
	for _, q := range ok {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var status string
	if err := db.QueryRow("SELECT status FROM orders WHERE id = 'o1'").Scan(&status); err != nil || status != "draft" {
		t.Fatalf("order default status %q %v", status, err)
	}
	if err := db.QueryRow("SELECT status FROM appointments WHERE id = 'a1'").Scan(&status); err != nil || status != "requested" {
		t.Fatalf("appointment default status %q %v", status, err)
	}
	for name, q := range map[string]string{
		"order status":      "UPDATE orders SET status = 'refunded'",
		"order items json":  "UPDATE orders SET items = 'not json'",
		"negative total":    "UPDATE orders SET total_minor = -1",
		"currency length":   "UPDATE orders SET currency = 'PESOS'",
		"appt status":       "UPDATE appointments SET status = 'maybe'",
		"appt ends earlier": "UPDATE appointments SET ends_at = 5",
	} {
		if _, err := db.Exec(q); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	for _, idx := range []string{"orders_contact", "orders_status", "appointments_contact", "appointments_slot"} {
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?", idx).Scan(&n); err != nil || n != 1 {
			t.Fatalf("index %s missing", idx)
		}
	}
}

// TestAgentMigration008_ReviewsTagsCampaigns proves the review, tag and campaign
// tables: one review per order or appointment, valid ratings only, and one send
// row per campaign and contact.
func TestAgentMigration008_ReviewsTagsCampaigns(t *testing.T) {
	files, err := migrations.AgentFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 8 || files[7].Name != "008_reviews_campaigns.sql" {
		t.Fatalf("want migration 008, got %+v", files)
	}
	db := openFreshSQLite(t, "agent.db")
	applyAll(t, db, files[:7])
	applyAll(t, db, files[7:])
	for _, q := range []string{
		"INSERT INTO reviews (id, ref, contact_id, conversation_id, created_at) VALUES ('r1', 'order:o1', 'p1', 'c1', 1)",
		"INSERT INTO contact_tags (contact_id, tag) VALUES ('p1', 'mayorista')",
		"INSERT INTO campaigns (id, segment, created_at, updated_at) VALUES ('k1', '{}', 1, 1)",
		"INSERT INTO campaign_sends (campaign_id, contact_id) VALUES ('k1', 'p1')",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var state string
	if err := db.QueryRow("SELECT state FROM reviews WHERE id = 'r1'").Scan(&state); err != nil || state != "pending" {
		t.Fatalf("review default state %q %v", state, err)
	}
	for name, q := range map[string]string{
		"second review of the same order": "INSERT INTO reviews (id, ref, contact_id, conversation_id, created_at) VALUES ('r2', 'order:o1', 'p1', 'c1', 1)",
		"rating 6":                        "UPDATE reviews SET rating = 6",
		"rating 0":                        "UPDATE reviews SET rating = 0",
		"review state":                    "UPDATE reviews SET state = 'sent'",
		"duplicate tag":                   "INSERT INTO contact_tags (contact_id, tag) VALUES ('p1', 'mayorista')",
		"empty tag":                       "INSERT INTO contact_tags (contact_id, tag) VALUES ('p1', '')",
		"segment json":                    "UPDATE campaigns SET segment = 'not json'",
		"campaign status":                 "UPDATE campaigns SET status = 'paused'",
		"duplicate send":                  "INSERT INTO campaign_sends (campaign_id, contact_id) VALUES ('k1', 'p1')",
		"send state":                      "UPDATE campaign_sends SET state = 'sent'",
	} {
		if _, err := db.Exec(q); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

// TestAgentMigration009_AdvisorsAndSalesReports proves the handoff assignment
// column (empty by default, existing rows kept) and the one-report-per-day table.
func TestAgentMigration009_AdvisorsAndSalesReports(t *testing.T) {
	files, err := migrations.AgentFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 9 || files[8].Name != "009_advisors_sales_reports.sql" {
		t.Fatalf("want migration 009, got %+v", files)
	}
	db := openFreshSQLite(t, "agent.db")
	applyAll(t, db, files[:8])
	for _, q := range []string{
		"INSERT INTO conversations (id, channel, account, chat_id, profile_id, created_at, last_activity_at) VALUES ('c1', 'fake', 'a', 'x', 'p', 1, 1)",
		"INSERT INTO handoffs (conversation_id, cause, started_at) VALUES ('c1', 'request', 1)",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	applyAll(t, db, files[8:])
	var assigned string
	if err := db.QueryRow("SELECT assigned_to FROM handoffs WHERE conversation_id = 'c1'").Scan(&assigned); err != nil || assigned != "" {
		t.Fatalf("existing handoff assigned_to = %q, %v", assigned, err)
	}
	if _, err := db.Exec("INSERT INTO sales_reports (day, created_at, metrics) VALUES ('2026-12-13', 1, '{}')"); err != nil {
		t.Fatal(err)
	}
	for name, q := range map[string]string{
		"second report of the day": "INSERT INTO sales_reports (day, created_at, metrics) VALUES ('2026-12-13', 2, '{}')",
		"metrics json":             "UPDATE sales_reports SET metrics = 'not json'",
		"day format":               "INSERT INTO sales_reports (day, created_at, metrics) VALUES ('13-12', 1, '{}')",
	} {
		if _, err := db.Exec(q); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

// TestAgentMigration010_CampaignSendAttempts proves the retry counter of a
// campaign send row: zero for existing rows and never negative.
func TestAgentMigration010_CampaignSendAttempts(t *testing.T) {
	files, err := migrations.AgentFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 10 || files[9].Name != "010_campaign_send_attempts.sql" {
		t.Fatalf("want migration 010, got %+v", files)
	}
	db := openFreshSQLite(t, "agent.db")
	applyAll(t, db, files[:9])
	for _, q := range []string{
		"INSERT INTO campaigns (id, segment, created_at, updated_at) VALUES ('k1', '{}', 1, 1)",
		"INSERT INTO campaign_sends (campaign_id, contact_id) VALUES ('k1', 'p1')",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	applyAll(t, db, files[9:])
	var n int
	if err := db.QueryRow("SELECT attempts FROM campaign_sends WHERE contact_id = 'p1'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("existing send attempts = %d, %v", n, err)
	}
	if _, err := db.Exec("UPDATE campaign_sends SET attempts = -1"); err == nil {
		t.Fatal("negative attempts accepted")
	}
}

// TestAgentMigration011_ReadTakeover proves existing handoffs stay until they
// are released and reads leave with their conversation (Ley 1581 erasure).
func TestAgentMigration011_ReadTakeover(t *testing.T) {
	files, err := migrations.AgentFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 11 || files[10].Name != "011_read_takeover.sql" {
		t.Fatalf("want migration 011, got %+v", files)
	}
	db := openFreshSQLite(t, "agent.db")
	applyAll(t, db, files[:10])
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec("INSERT INTO conversations (id, channel, account, chat_id, profile_id, created_at, last_activity_at) VALUES ('c1', 'wa-bridge', 'ws', 'x', 'customer', 1, 1)")
	exec("INSERT INTO handoffs (conversation_id, cause, started_at) VALUES ('c1', 'operator', 1)")
	applyAll(t, db, files[10:])
	var n int
	if err := db.QueryRow("SELECT auto_resume FROM handoffs").Scan(&n); err != nil || n != 0 {
		t.Fatalf("auto_resume = %d, %v", n, err)
	}
	exec("INSERT INTO chat_reads (conversation_id, read_through) VALUES ('c1', 5)")
	exec("PRAGMA foreign_keys = ON")
	exec("DELETE FROM conversations")
	if err := db.QueryRow("SELECT COUNT(*) FROM chat_reads").Scan(&n); err != nil || n != 0 {
		t.Fatalf("reads left = %d, %v", n, err)
	}
}
