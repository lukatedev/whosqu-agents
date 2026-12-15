// Package migratev1 is the offline upgrader from the legacy engine (agent.db user_version 10,
// engine.db user_version 4) to the rewrite's v1 schemas. It never modifies the source: the
// source files are copied to a private temp directory first, so a WAL is replayed on the copy.
// The destination is created through store.Open, so it carries the v1 schema, constraints
// (ON DELETE RESTRICT, 5-tier trust) and 0600 modes. Row counts are verified table by table.
package migratev1

import (
	"bufio"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/ledger"
	"github.com/lukatedev/whosqu-agents/internal/secrets"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Legacy schema versions this package upgrades.
const (
	LegacyAgentVersion  = 10
	LegacyEngineVersion = 4
)

// ErrUnsupported means the source database is not at the expected legacy version.
var ErrUnsupported = errors.New("migratev1: unsupported source database version")

// Report describes what one upgrade did.
type Report struct {
	// Rows is the number of rows copied per destination table.
	Rows map[string]int64
	// Skipped lists legacy data that was deliberately not carried over (files, symlinks,
	// allowlisted legacy tables). Nothing is skipped silently.
	Skipped []string
	// Converted lists the configuration and vault conversions that were applied, and the
	// decisions in them that deserve a review.
	Converted []string
	// Defaulted lists "table.column" pairs that are NOT NULL in the new schema, have no
	// source column and received a fabricated default (0 or the empty string).
	Defaulted []string
}

// newInV1 lists destination tables that did not exist in the legacy schemas, so a missing
// source table is expected for them. Any other missing source table is an error.
var newInV1 = map[string]bool{"outbox_progress": true, "host_budget_day": true, "panel_sessions": true, "policy_tool_calls": true, "inbound_dedup": true,
	"devices": true, "device_pair_codes": true, "device_tokens": true, "device_push": true,
	"payment_reviews": true, "payment_confirmations": true, "orders": true, "appointments": true,
	"reviews": true, "contact_tags": true, "campaigns": true, "campaign_sends": true, "sales_reports": true, "chat_reads": true}

// legacyDropped lists legacy tables that are deliberately not carried over. A legacy table
// that is neither mapped nor listed here fails the upgrade instead of being dropped silently.
var legacyDropped = map[string]bool{}

// UpgradeAgentDB converts a legacy agent.db at src into a new v1 database at dst. dst must
// not exist.
func UpgradeAgentDB(ctx context.Context, src, dst string) (Report, error) {
	return upgrade(ctx, src, dst, migrations.KindAgent, LegacyAgentVersion, "")
}

// UpgradeEngineDB converts a legacy engine.db at src into a new v1 database at dst.
func UpgradeEngineDB(ctx context.Context, src, dst string) (Report, error) {
	return upgrade(ctx, src, dst, migrations.KindEngine, LegacyEngineVersion, "")
}

func upgrade(ctx context.Context, src, dst string, kind migrations.Kind, legacyVersion int, tenant core.TenantID) (rep Report, err error) {
	if _, statErr := os.Lstat(dst); statErr == nil {
		return rep, fmt.Errorf("migratev1: destination %s already exists", dst)
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return rep, fmt.Errorf("migratev1: stat destination: %w", statErr)
	}
	tmp, err := os.MkdirTemp("", "whosqu-migratev1-*")
	if err != nil {
		return rep, err
	}
	defer os.RemoveAll(tmp)
	snap := filepath.Join(tmp, "legacy.db")
	if err := snapshot(src, snap); err != nil {
		return rep, err
	}
	if err := checkVersion(ctx, snap, legacyVersion); err != nil {
		return rep, err
	}
	// Create the destination exclusively, so a file or symlink that appears after the check
	// above is never adopted; store.Open then treats the empty file as a new database.
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return rep, fmt.Errorf("migratev1: create destination: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(dst)
		return rep, fmt.Errorf("migratev1: create destination: %w", err)
	}
	var out *sql.DB
	defer func() {
		if out != nil {
			out.Close()
		}
		if err != nil { // never leave a half-converted database behind
			for _, s := range []string{"", "-wal", "-shm"} {
				os.Remove(dst + s)
			}
		}
	}()
	if out, err = store.Open(ctx, dst, kind); err != nil {
		return rep, err
	}
	return convert(ctx, out, snap, kind, tenant)
}

// snapshot copies a database and its WAL (if any) into a private location.
func snapshot(src, dst string) error {
	if info, err := os.Lstat(src); err != nil {
		return fmt.Errorf("migratev1: %w", err)
	} else if !info.Mode().IsRegular() {
		return fmt.Errorf("migratev1: %s is not a regular file", src)
	}
	for _, suffix := range []string{"", "-wal"} {
		if err := copyFile(src+suffix, dst+suffix); err != nil {
			if suffix == "-wal" && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return fmt.Errorf("migratev1: %w", err)
		}
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s: not a regular file", src)
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Sync(), out.Close())
}

func checkVersion(ctx context.Context, path string, want int) error {
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		return err
	}
	defer db.Close()
	var got int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&got); err != nil {
		return fmt.Errorf("migratev1: %w", err)
	}
	if got != want {
		return fmt.Errorf("%w: user_version %d, want %d", ErrUnsupported, got, want)
	}
	return nil
}

// dbx is what the copy helpers need; both *sql.Conn and *sql.Tx satisfy it.
type dbx interface {
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
}

func convert(ctx context.Context, out *sql.DB, snap string, kind migrations.Kind, tenant core.TenantID) (Report, error) {
	rep := Report{Rows: map[string]int64{}}
	conn, err := out.Conn(ctx)
	if err != nil {
		return rep, err
	}
	defer conn.Close()
	// Foreign keys stay off while rows arrive in table order; foreign_key_check runs at the end.
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return rep, err
	}
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS old", snap); err != nil {
		return rep, fmt.Errorf("migratev1: attach: %w", err)
	}
	if err := checkSourceIntegrity(ctx, conn); err != nil {
		return rep, err
	}
	// The pool's DSN uses _txlock=immediate, so this is BEGIN IMMEDIATE. The copy, the audit
	// rechain and every check below run in this one transaction: it commits as a whole or not at all.
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return rep, err
	}
	defer tx.Rollback()
	var plans []plan
	if kind == migrations.KindEngine {
		plans = enginePlans()
	}
	tables, err := tablesIn(ctx, tx, "main")
	if err != nil {
		return rep, err
	}
	legacy, err := tablesIn(ctx, tx, "old")
	if err != nil {
		return rep, err
	}
	mapped := map[string]bool{}
	for _, name := range tables {
		p := plan{dst: name, src: name}
		for _, o := range plans {
			if o.dst == name {
				p = o
			}
		}
		mapped[p.src] = true
		n, err := copyTable(ctx, tx, p, &rep)
		if err != nil {
			return rep, fmt.Errorf("migratev1: table %s: %w", name, err)
		}
		if n >= 0 {
			rep.Rows[name] = n
		}
	}
	var unmapped []string
	for _, name := range legacy {
		if mapped[name] {
			continue
		}
		if legacyDropped[name] {
			rep.Skipped = append(rep.Skipped, "table:"+name)
			continue
		}
		unmapped = append(unmapped, name)
	}
	if len(unmapped) > 0 {
		return rep, fmt.Errorf("migratev1: legacy tables with no destination (would be dropped): %s", strings.Join(unmapped, ", "))
	}
	if kind == migrations.KindAgent {
		// Rewrite legacy whatsmeow channel names and backfill missing outbox TenantID
		// inside non-terminal queue payloads.
		if err := rewriteQueuePayloads(ctx, tx, tenant); err != nil {
			return rep, err
		}
		// Backfill conversations.principal_id for migrated direct chats.
		if err := backfillConversationPrincipals(ctx, tx); err != nil {
			return rep, err
		}
		// Contacts get a per-contact salt so audit rows can be pseudonymized and later unlinked.
		if err := fillSalts(ctx, tx); err != nil {
			return rep, err
		}
		// Legacy audit text was not passed through the redactor.
		if err := sanitizeAgentAudit(ctx, tx); err != nil {
			return rep, err
		}
		// Legacy messages stored core.Trust as numeric 0..4 inside parts_json; v1 requires strings.
		if err := normalizeMessagePartsTrust(ctx, tx); err != nil {
			return rep, err
		}
		// Legacy approvals have no execution flag; the legacy host-execution tools keep
		// their owner-only decision rule (names matter only in this one-time backfill).
		if _, err := tx.ExecContext(ctx, `UPDATE main.approvals SET execution = 1
			WHERE tool IN ('pc_exec', 'claude_code_task', 'claude_message')`); err != nil {
			return rep, fmt.Errorf("migratev1: backfill approvals.execution: %w", err)
		}
	}
	if err := redactAdminTargets(ctx, tx, kind); err != nil {
		return rep, err
	}
	switch kind {
	case migrations.KindAgent:
		err = audit.RechainAgentLogTx(ctx, tx)
	case migrations.KindEngine:
		err = audit.RechainAdminLogTx(ctx, tx)
	}
	if err != nil {
		return rep, fmt.Errorf("migratev1: rechain audit: %w", err)
	}
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return rep, err
	}
	violation := rows.Next()
	rows.Close()
	if violation {
		return rep, errors.New("migratev1: converted database has foreign key violations")
	}
	if err := tx.Commit(); err != nil {
		return rep, err
	}
	_, _ = conn.ExecContext(ctx, "DETACH DATABASE old")
	_, _ = conn.ExecContext(ctx, "PRAGMA foreign_keys = ON")
	return rep, nil
}

// checkSourceIntegrity runs integrity_check on the attached legacy snapshot and reports
// every problem row.
func checkSourceIntegrity(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, "PRAGMA old.integrity_check")
	if err != nil {
		return fmt.Errorf("migratev1: source integrity_check: %w", err)
	}
	defer rows.Close()
	var problems []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return err
		}
		if s != "ok" {
			problems = append(problems, s)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(problems) > 0 {
		if len(problems) > 5 {
			problems = problems[:5]
		}
		return fmt.Errorf("migratev1: source database failed integrity_check: %s", strings.Join(problems, "; "))
	}
	return nil
}

// plan maps one destination table to a source table with column expressions.
type plan struct {
	dst, src string
	// expr maps a destination column to a SQL expression over the source table; columns
	// not listed are copied from the same-named source column when it exists.
	expr map[string]string
	// uses lists source columns consumed by expr so copyTable can verify no legacy
	// source column is silently dropped.
	uses []string
}

func enginePlans() []plan {
	return []plan{
		{dst: "tenants", src: "agents", expr: map[string]string{"plan": "''", "timezone": "'UTC'", "lead": "0"}},
		{dst: "usage_rollup", src: "usage_rollup", expr: map[string]string{"tenant_id": "agent_id"}, uses: []string{"agent_id"}},
		{dst: "support_requests", src: "support_requests", expr: map[string]string{"tenant_id": "agent_id"}, uses: []string{"agent_id"}},
		{dst: "admin_tokens", src: "admin_tokens", expr: map[string]string{
			"tenant_id": "agent_id",
			"scope":     "CASE WHEN agent_id IS NULL THEN 'unscoped' ELSE 'tenant' END",
		}, uses: []string{"agent_id"}},
		{dst: "admin_audit", src: "admin_audit", expr: map[string]string{"target_redacted": "target"}, uses: []string{"target"}},
	}
}

type column struct {
	name    string
	notNull bool
	hasDef  bool
	typ     string
	pk      bool
}

// tablesIn lists the ordinary tables of a schema ("main" or "old"), without virtual (FTS)
// tables and their shadow tables.
func tablesIn(ctx context.Context, conn dbx, schema string) ([]string, error) {
	rows, err := conn.QueryContext(ctx, "SELECT name, sql FROM "+schema+".sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type tbl struct{ name, sql string }
	var all []tbl
	for rows.Next() {
		var t tbl
		var s sql.NullString
		if err := rows.Scan(&t.name, &s); err != nil {
			return nil, err
		}
		t.sql = s.String
		all = append(all, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var virtual []string
	for _, t := range all {
		if strings.HasPrefix(strings.ToUpper(t.sql), "CREATE VIRTUAL") {
			virtual = append(virtual, t.name)
		}
	}
	var names []string
outer:
	for _, t := range all {
		for _, v := range virtual {
			if t.name == v || strings.HasPrefix(t.name, v+"_") { // fts tables and their shadow tables
				continue outer
			}
		}
		names = append(names, t.name)
	}
	sort.Strings(names)
	return names, nil
}

func columns(ctx context.Context, conn dbx, schema, table string) ([]column, error) {
	rows, err := conn.QueryContext(ctx, fmt.Sprintf("PRAGMA %s.table_info(%s)", schema, quoteIdent(table)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []column
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols = append(cols, column{name: name, notNull: notnull == 1, hasDef: dflt.Valid, typ: strings.ToUpper(typ), pk: pk > 0})
	}
	return cols, rows.Err()
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// legacyValues maps legacy enum values to their v1 equivalents, per column name (PLAN.md 6.2/6.3):
// the 4-tier trust model had 'guest' (now 'customer'), tool_calls.effect had a single
// 'write' (now 'write_sensitive', the conservative choice), and legacy whatsmeow channels
// map to wa-bridge.
var legacyValues = map[string]map[string]string{
	"trust":      {"guest": "customer"},
	"provenance": {"guest": "customer"},
	"effect":     {"write": "write_sensitive"},
	"channel":    {"whatsmeow": "wa-bridge"},
}

// mapExpr builds a CASE expression applying the legacy value mapping of a column.
func mapExpr(col string, m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("CASE")
	for _, k := range keys {
		fmt.Fprintf(&b, " WHEN %s = '%s' THEN '%s'", quoteIdent(col), k, m[k])
	}
	fmt.Fprintf(&b, " ELSE %s END", quoteIdent(col))
	return b.String()
}

// copyTable copies rows of p.src (database "old") into p.dst (database "main") and verifies
// that every source row arrived. It returns -1 when the source has no such table and the
// destination table is new in v1; any other missing source table is an error.
func copyTable(ctx context.Context, conn dbx, p plan, rep *Report) (int64, error) {
	srcCols, err := columns(ctx, conn, "old", p.src)
	if err != nil {
		return 0, err
	}
	if len(srcCols) == 0 {
		if newInV1[p.dst] {
			return -1, nil
		}
		return 0, fmt.Errorf("legacy table %q is missing", p.src)
	}
	dstCols, err := columns(ctx, conn, "main", p.dst)
	if err != nil {
		return 0, err
	}
	have := map[string]bool{}
	srcType := map[string]string{}
	for _, c := range srcCols {
		have[c.name] = true
		srcType[c.name] = c.typ
	}
	consumed := map[string]bool{}
	for _, u := range p.uses {
		consumed[u] = true
	}
	ordered := false
	var names, exprs []string
	for _, c := range dstCols {
		var e string
		switch {
		case p.expr[c.name] != "":
			e = p.expr[c.name]
			if have[c.name] {
				consumed[c.name] = true
			}
		case have[c.name] && c.pk && c.typ == "INTEGER" && !strings.Contains(srcType[c.name], "INT"):
			// The legacy key was text (e.g. outbox.id); an INTEGER PRIMARY KEY cannot hold it.
			// Rows get fresh autoincrement ids in legacy rowid order, and nothing references them.
			rep.Skipped = append(rep.Skipped, fmt.Sprintf("column:%s.%s: legacy %s ids replaced by new integer ids", p.dst, c.name, srcType[c.name]))
			consumed[c.name] = true
			ordered = true
			continue
		case have[c.name] && legacyValues[c.name] != nil:
			e = mapExpr(c.name, legacyValues[c.name])
			consumed[c.name] = true
		case have[c.name]:
			e = quoteIdent(c.name)
			consumed[c.name] = true
		case c.notNull && !c.hasDef:
			rep.Defaulted = append(rep.Defaulted, p.dst+"."+c.name)
			if strings.Contains(c.typ, "INT") {
				e = "0"
			} else {
				e = "''"
			}
		default:
			continue // nullable or defaulted new column
		}
		names = append(names, quoteIdent(c.name))
		exprs = append(exprs, e)
	}
	var unmappedCols []string
	for _, sc := range srcCols {
		if !consumed[sc.name] {
			unmappedCols = append(unmappedCols, sc.name)
		}
	}
	if len(unmappedCols) > 0 {
		sort.Strings(unmappedCols)
		return 0, fmt.Errorf("legacy columns with no destination (would be dropped): %s", strings.Join(unmappedCols, ", "))
	}
	q := fmt.Sprintf("INSERT INTO main.%s (%s) SELECT %s FROM old.%s", quoteIdent(p.dst), strings.Join(names, ", "), strings.Join(exprs, ", "), quoteIdent(p.src))
	if ordered {
		q += " ORDER BY rowid"
	}
	res, err := conn.ExecContext(ctx, q)
	if err != nil {
		return 0, err
	}
	copied, _ := res.RowsAffected()
	var want int64
	if err := conn.QueryRowContext(ctx, fmt.Sprintf("SELECT count(*) FROM old.%s", quoteIdent(p.src))).Scan(&want); err != nil {
		return 0, err
	}
	var got int64
	if err := conn.QueryRowContext(ctx, fmt.Sprintf("SELECT count(*) FROM main.%s", quoteIdent(p.dst))).Scan(&got); err != nil {
		return 0, err
	}
	if got != want || copied != want {
		return 0, fmt.Errorf("copied %d of %d rows (destination holds %d)", copied, want, got)
	}
	return got, nil
}

func fillSalts(ctx context.Context, conn dbx) error {
	rows, err := conn.QueryContext(ctx, "SELECT id FROM contacts WHERE audit_hmac_salt IS NULL")
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, id := range ids {
		salt := make([]byte, 16)
		if _, err := rand.Read(salt); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "UPDATE contacts SET audit_hmac_salt = ? WHERE id = ?", salt, id); err != nil {
			return err
		}
	}
	return nil
}

// HomeOptions tunes UpgradeHome.
type HomeOptions struct {
	// AllowMissing lets a legacy home without engine.db or without an agents directory be
	// upgraded. Without it, either one missing is an error, so a wrong source path cannot
	// produce an empty "successful" upgrade.
	AllowMissing bool
	// DryRun converts the legacy data into a throwaway home (database conversion only, no
	// customer files) and removes it, so the report shows what a real run would do and fails
	// the same way. dstHome is not touched.
	DryRun bool
	// MasterKey encrypts the v1 tenant vaults that receive the legacy customer keys. It is
	// required only when a tenant has a legacy customer-keys.age.
	MasterKey *secrets.MasterKey
	// LegacyIdentity is the legacy age identity file that decrypts customer-keys.age; it
	// defaults to <legacy home>/customer-keys.identity.
	LegacyIdentity string
	// Plans overrides the v1 plan name for specific tenants (--plan <tenant>=<plan>).
	// Any migrated tenant with neither a --plan override nor a legacy plan defaults to "development".
	Plans map[core.TenantID]string
	// DropProfiles removes the named profiles (and routes/jobs targeting them) from the
	// converted config of each tenant while keeping all database rows intact (--drop-profile <tenant>/<profile>).
	DropProfiles map[core.TenantID][]string
	// EnableConsent sets consent.enabled to true in the converted runtime.yaml for each
	// named tenant when its legacy agent.yaml defines both consent.version and consent.notice
	// (--enable-consent <tenant>). Fails if either consent.version or consent.notice is absent.
	EnableConsent map[core.TenantID]bool
	// ReplaceProviders rewrites, for every tenant, the provider block and each profile model
	// reference of an old provider to a new one (--replace-provider <old>=<new>); the new
	// provider uses its built-in operator key and its legacy default chat model.
	ReplaceProviders map[string]string
}

// ParseReplaceProviderFlag parses a --replace-provider "<old>=<new>" flag value.
func ParseReplaceProviderFlag(spec string) (string, string, error) {
	oldP, newP, ok := strings.Cut(spec, "=")
	if !ok || oldP == "" || newP == "" || oldP == newP {
		return "", "", fmt.Errorf("migratev1: --replace-provider %q must have format <old>=<new> with different names", spec)
	}
	if !config.ValidID(oldP) || !config.ValidID(newP) {
		return "", "", fmt.Errorf("migratev1: --replace-provider %q: invalid provider name", spec)
	}
	if _, ok := providerDefaultModels[newP]; !ok {
		return "", "", fmt.Errorf("migratev1: --replace-provider %q: no default model known for %q (supported: gemini)", spec, newP)
	}
	return oldP, newP, nil
}

// ParsePlanFlag parses a --plan "<tenant>=<plan>" flag value.
func ParsePlanFlag(spec string) (core.TenantID, string, error) {
	tenant, plan, ok := strings.Cut(spec, "=")
	if !ok || tenant == "" || plan == "" {
		return "", "", fmt.Errorf("migratev1: --plan %q must have format <tenant>=<plan>", spec)
	}
	tid := core.TenantID(tenant)
	if !core.ValidTenantID(tid) {
		return "", "", fmt.Errorf("migratev1: --plan %q: invalid tenant id %q", spec, tenant)
	}
	if !config.ValidID(plan) {
		return "", "", fmt.Errorf("migratev1: --plan %q: invalid plan name %q", spec, plan)
	}
	return tid, plan, nil
}

// ParseDropProfileFlag parses a --drop-profile "<tenant>/<profile>" flag value.
func ParseDropProfileFlag(spec string) (core.TenantID, string, error) {
	tenant, profile, ok := strings.Cut(spec, "/")
	if !ok || tenant == "" || profile == "" || strings.Contains(profile, "/") {
		return "", "", fmt.Errorf("migratev1: --drop-profile %q must have format <tenant>/<profile>", spec)
	}
	tid := core.TenantID(tenant)
	if !core.ValidTenantID(tid) {
		return "", "", fmt.Errorf("migratev1: --drop-profile %q: invalid tenant id %q", spec, tenant)
	}
	if !config.ValidID(profile) {
		return "", "", fmt.Errorf("migratev1: --drop-profile %q: invalid profile id %q", spec, profile)
	}
	return tid, profile, nil
}

// ParseEnableConsentFlag parses an --enable-consent "<tenant>" flag value.
func ParseEnableConsentFlag(spec string) (core.TenantID, error) {
	if spec == "" {
		return "", fmt.Errorf("migratev1: --enable-consent %q must be a tenant id", spec)
	}
	tid := core.TenantID(spec)
	if !core.ValidTenantID(tid) {
		return "", fmt.Errorf("migratev1: --enable-consent %q: invalid tenant id %q", spec, spec)
	}
	return tid, nil
}

func validateHomeOptions(opts HomeOptions) error {
	for tid, plan := range opts.Plans {
		if !core.ValidTenantID(tid) {
			return fmt.Errorf("migratev1: invalid tenant id %q in Plans", tid)
		}
		if !config.ValidID(plan) {
			return fmt.Errorf("migratev1: invalid plan name %q for tenant %s", plan, tid)
		}
	}
	for tid, profs := range opts.DropProfiles {
		if !core.ValidTenantID(tid) {
			return fmt.Errorf("migratev1: invalid tenant id %q in DropProfiles", tid)
		}
		for _, p := range profs {
			if !config.ValidID(p) {
				return fmt.Errorf("migratev1: invalid profile id %q for tenant %s", p, tid)
			}
		}
	}
	for o, n := range opts.ReplaceProviders {
		if _, _, err := ParseReplaceProviderFlag(o + "=" + n); err != nil {
			return err
		}
	}
	for tid := range opts.EnableConsent {
		if !core.ValidTenantID(tid) {
			return fmt.Errorf("migratev1: invalid tenant id %q in EnableConsent", tid)
		}
	}
	return nil
}

// HomeSkipKey is the key under which UpgradeHome reports entries of the legacy home that
// were not carried over. It is not a valid tenant id.
const HomeSkipKey = "(home)"

// UpgradeHome converts a whole legacy home into a new, empty home: engine.db, every
// agents/<id>/agent.db, and the remaining regular files of each agent directory. Symlinks and
// the sqlite sidecar, backup and temp files of the tenant directory itself are skipped and
// listed in the per-tenant Report.Skipped; any other non-regular file is an error. The legacy
// home must have engine.db and an agents directory (see UpgradeHomeOpts).
func UpgradeHome(ctx context.Context, srcHome, dstHome config.Home) (map[string]Report, error) {
	return UpgradeHomeOpts(ctx, srcHome, dstHome, HomeOptions{})
}

// UpgradeHomeOpts is UpgradeHome with options.
func UpgradeHomeOpts(ctx context.Context, srcHome, dstHome config.Home, opts HomeOptions) (map[string]Report, error) {
	reports := map[string]Report{}
	if err := validateHomeOptions(opts); err != nil {
		return reports, err
	}
	if opts.LegacyIdentity == "" {
		opts.LegacyIdentity = filepath.Join(string(srcHome), "customer-keys.identity")
	}
	var dstAbs string
	if !opts.DryRun {
		if strings.TrimSpace(string(dstHome)) == "" {
			return reports, errors.New("migratev1: destination home is required")
		}
		var err error
		dstAbs, err = filepath.Abs(string(dstHome))
		if err != nil {
			return reports, fmt.Errorf("migratev1: resolve destination home: %w", err)
		}
		if strings.TrimSpace(string(srcHome)) != "" {
			srcAbs, err := filepath.Abs(string(srcHome))
			if err != nil {
				return reports, fmt.Errorf("migratev1: resolve source home: %w", err)
			}
			if pathEqualOrUnder(srcAbs, dstAbs) || pathEqualOrUnder(resolveExistingPrefix(srcAbs), resolveExistingPrefix(dstAbs)) {
				return reports, fmt.Errorf("migratev1: destination home %s must not be equal to or inside source home %s", dstHome, srcHome)
			}
		}
		if info, err := os.Lstat(dstAbs); err == nil {
			if !info.IsDir() {
				return reports, fmt.Errorf("migratev1: destination home %s is not a directory", dstHome)
			}
			if existing, rerr := os.ReadDir(dstAbs); rerr != nil {
				return reports, fmt.Errorf("migratev1: read destination home: %w", rerr)
			} else if len(existing) > 0 {
				return reports, fmt.Errorf("migratev1: destination home %s is not empty", dstHome)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return reports, fmt.Errorf("migratev1: stat destination home: %w", err)
		}
	}
	// Check the source before anything is created.
	_, engineErr := os.Stat(srcHome.EngineDB())
	if engineErr != nil && !(opts.AllowMissing && errors.Is(engineErr, fs.ErrNotExist)) {
		return reports, fmt.Errorf("migratev1: legacy engine.db: %w", engineErr)
	}
	entries, err := os.ReadDir(filepath.Join(string(srcHome), "agents"))
	if err != nil && !(opts.AllowMissing && errors.Is(err, fs.ErrNotExist)) {
		return reports, fmt.Errorf("migratev1: legacy agents directory: %w", err)
	}
	// Validate --plan, --drop-profile and --enable-consent tenant IDs against agents/ before creating any output.
	knownTenants := map[core.TenantID]bool{}
	for _, e := range entries {
		id := core.TenantID(e.Name())
		if e.IsDir() && core.ValidTenantID(id) {
			knownTenants[id] = true
		}
	}
	var optErrs []error
	for _, tid := range sortedTenantKeys(opts.Plans) {
		if !knownTenants[tid] {
			optErrs = append(optErrs, fmt.Errorf("migratev1: --plan references unknown tenant %q", tid))
		}
	}
	for _, tid := range sortedTenantKeys(opts.DropProfiles) {
		if !knownTenants[tid] {
			optErrs = append(optErrs, fmt.Errorf("migratev1: --drop-profile references unknown tenant %q", tid))
		}
	}
	for _, tid := range sortedTenantKeys(opts.EnableConsent) {
		if !opts.EnableConsent[tid] {
			continue
		}
		if !knownTenants[tid] {
			optErrs = append(optErrs, fmt.Errorf("migratev1: --enable-consent references unknown tenant %q", tid))
		}
	}
	if len(optErrs) > 0 {
		return reports, errors.Join(optErrs...)
	}

	// Stage into a private sibling directory (or throwaway temp dir on DryRun) and
	// atomically rename into dstAbs only after every step succeeds.
	var workHome config.Home
	if opts.DryRun {
		tmp, err := os.MkdirTemp("", "whosqu-migratev1-dry-*")
		if err != nil {
			return reports, err
		}
		defer os.RemoveAll(tmp)
		workHome = config.Home(filepath.Join(tmp, "home"))
		if err := os.MkdirAll(string(workHome), 0o700); err != nil {
			return reports, err
		}
	} else {
		parent := filepath.Dir(dstAbs)
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return reports, err
		}
		stageDir, err := os.MkdirTemp(parent, ".whosqu-migratev1-stage-*")
		if err != nil {
			return reports, err
		}
		defer os.RemoveAll(stageDir)
		workHome = config.Home(stageDir)
	}
	if err := workHome.Init(); err != nil {
		return reports, err
	}

	var errs []error
	engineOK := false
	if engineErr == nil {
		rep, err := UpgradeEngineDB(ctx, srcHome.EngineDB(), workHome.EngineDB())
		reports["engine"] = rep
		if err != nil {
			errs = append(errs, fmt.Errorf("engine.db: %w", err))
		} else {
			engineOK = true
		}
	}

	var homeRep Report
	if herr := migrateHomeFiles(srcHome, workHome, &homeRep); herr != nil {
		errs = append(errs, herr)
	}

	var syncedTenants []core.Tenant
	for _, e := range entries {
		id := core.TenantID(e.Name())
		if !e.IsDir() || !core.ValidTenantID(id) {
			homeRep.Skipped = append(homeRep.Skipped, "agents/"+e.Name()+": not a valid tenant directory")
			continue
		}
		srcDir, _ := srcHome.TenantDir(id)
		dstDir, _ := workHome.TenantDir(id)
		if err := os.MkdirAll(dstDir, 0o700); err != nil {
			errs = append(errs, err)
			continue
		}
		skipped, err := copyTree(srcDir, dstDir, opts.DryRun)
		if err != nil {
			errs = append(errs, fmt.Errorf("tenant %s files: %w", id, err))
			reports[string(id)] = Report{Skipped: skipped}
			continue
		}
		rep, err := upgrade(ctx, filepath.Join(srcDir, "agent.db"), filepath.Join(dstDir, "agent.db"), migrations.KindAgent, LegacyAgentVersion, id)
		rep.Skipped = append(skipped, rep.Skipped...)
		if err != nil {
			errs = append(errs, fmt.Errorf("tenant %s: %w", id, err))
		} else if tenant, cerr := convertTenantFiles(ctx, srcDir, workHome, id, opts, &rep); cerr != nil {
			errs = append(errs, fmt.Errorf("tenant %s config: %w", id, cerr))
		} else {
			syncedTenants = append(syncedTenants, tenant)
		}
		reports[string(id)] = rep
	}
	if engineOK && len(errs) == 0 && len(syncedTenants) > 0 {
		if serr := syncEngineTenants(ctx, workHome.EngineDB(), syncedTenants); serr != nil {
			errs = append(errs, fmt.Errorf("engine.db tenant sync: %w", serr))
		} else {
			for _, t := range syncedTenants {
				r := reports[string(t.ID)]
				r.Converted = append(r.Converted, fmt.Sprintf("engine.db tenants row synced (plan=%s, timezone=%s)", t.Plan, t.Timezone))
				reports[string(t.ID)] = r
			}
		}
	}
	if len(homeRep.Skipped) > 0 || len(homeRep.Converted) > 0 {
		reports[HomeSkipKey] = homeRep
	}
	if len(errs) > 0 {
		return reports, errors.Join(errs...)
	}
	if !opts.DryRun {
		if err := os.Rename(string(workHome), dstAbs); err != nil {
			return reports, fmt.Errorf("migratev1: publish destination home: %w", err)
		}
	}
	return reports, nil
}

func pathEqualOrUnder(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func resolveExistingPrefix(abs string) string {
	cur := abs
	var tail []string
	for {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, real)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func sortedTenantKeys[V any](m map[core.TenantID]V) []core.TenantID {
	keys := make([]core.TenantID, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	return keys
}

// migrateHomeFiles carries over home-level files (privacy-ledger.jsonl remapped from
// "agent" to "tenant", global/rules.md, plans.yaml, and .restore-pending) and reports
// any other top-level entries in homeRep.Skipped so nothing in a real home is silently dropped.
func migrateHomeFiles(srcHome, dstHome config.Home, homeRep *Report) error {
	entries, err := os.ReadDir(string(srcHome))
	if err != nil {
		return fmt.Errorf("migratev1: read source home: %w", err)
	}
	var errs []error
	for _, e := range entries {
		name := e.Name()
		srcPath := filepath.Join(string(srcHome), name)
		switch name {
		case "engine.db", "agents":
			continue
		case "engine.db-wal", "engine.db-shm", "engine.db-journal":
			homeRep.Skipped = append(homeRep.Skipped, name+": engine.db sidecar file")
		case ledger.Name:
			if e.Type()&fs.ModeSymlink != 0 {
				errs = append(errs, fmt.Errorf("%s: symlink is not allowed", name))
				continue
			}
			n, lerr := migratePrivacyLedger(srcPath, dstHome)
			if lerr != nil {
				errs = append(errs, fmt.Errorf("%s: %w", name, lerr))
				continue
			}
			homeRep.Converted = append(homeRep.Converted, fmt.Sprintf("%s: migrated %d entries (agent -> tenant)", name, n))
		case "plans.yaml":
			if e.Type()&fs.ModeSymlink != 0 {
				homeRep.Skipped = append(homeRep.Skipped, name+": symlink")
				continue
			}
			if !e.Type().IsRegular() {
				errs = append(errs, fmt.Errorf("%s: unexpected file type %s", name, e.Type()))
				continue
			}
			if cerr := copyFile(srcPath, dstHome.PlansFile()); cerr != nil {
				errs = append(errs, fmt.Errorf("%s: %w", name, cerr))
				continue
			}
			homeRep.Converted = append(homeRep.Converted, "plans.yaml: copied")
		case ledger.Pending:
			if e.Type()&fs.ModeSymlink != 0 {
				errs = append(errs, fmt.Errorf("%s: symlink is not allowed", name))
				continue
			}
			if !e.Type().IsRegular() {
				errs = append(errs, fmt.Errorf("%s: unexpected file type %s", name, e.Type()))
				continue
			}
			if cerr := copyFile(srcPath, filepath.Join(string(dstHome), ledger.Pending)); cerr != nil {
				errs = append(errs, fmt.Errorf("%s: %w", name, cerr))
				continue
			}
			homeRep.Converted = append(homeRep.Converted, ledger.Pending+": copied (run 'whosqu privacy apply' before serving)")
		case "global":
			if e.Type()&fs.ModeSymlink != 0 {
				homeRep.Skipped = append(homeRep.Skipped, "global: symlink")
				continue
			}
			if !e.IsDir() {
				homeRep.Skipped = append(homeRep.Skipped, "global: not a directory")
				continue
			}
			gEntries, gerr := os.ReadDir(srcPath)
			if gerr != nil {
				errs = append(errs, fmt.Errorf("global: %w", gerr))
				continue
			}
			for _, ge := range gEntries {
				gName := ge.Name()
				if gName == "rules.md" {
					if ge.Type()&fs.ModeSymlink != 0 {
						homeRep.Skipped = append(homeRep.Skipped, "global/rules.md: symlink")
						continue
					}
					if !ge.Type().IsRegular() {
						errs = append(errs, fmt.Errorf("global/rules.md: unexpected file type %s", ge.Type()))
						continue
					}
					if cerr := copyFile(filepath.Join(srcPath, gName), filepath.Join(string(dstHome), "global", "rules.md")); cerr != nil {
						errs = append(errs, fmt.Errorf("global/rules.md: %w", cerr))
						continue
					}
					homeRep.Converted = append(homeRep.Converted, "global/rules.md: copied")
				} else {
					homeRep.Skipped = append(homeRep.Skipped, "global/"+gName+": not carried over")
				}
			}
		case "vault.age":
			homeRep.Skipped = append(homeRep.Skipped, "vault.age: legacy operator vault not migrated (re-create operator-secrets.age with whosqu secret set)")
		case "customer-keys.identity":
			homeRep.Skipped = append(homeRep.Skipped, "customer-keys.identity: legacy decryption identity not copied to v1 home")
		case "run":
			homeRep.Skipped = append(homeRep.Skipped, "run: runtime directory not carried over")
		default:
			homeRep.Skipped = append(homeRep.Skipped, name+": not carried over")
		}
	}
	return errors.Join(errs...)
}

// migratePrivacyLedger converts a legacy privacy-ledger.jsonl (field "agent") into the v1
// format (field "tenant"), merges it into dstHome with mode 0600, and verifies it via ledger.Read.
func migratePrivacyLedger(srcPath string, dstHome config.Home) (int, error) {
	f, err := os.OpenFile(srcPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, errors.New("not a regular file")
	}
	type legacyLedgerEntry struct {
		Version    int           `json:"v"`
		At         int64         `json:"at"`
		Kind       ledger.Kind   `json:"kind"`
		Agent      core.TenantID `json:"agent"`
		Tenant     core.TenantID `json:"tenant"`
		Salt       string        `json:"salt"`
		Contact    string        `json:"contact"`
		Identities []string      `json:"identities,omitempty"`
	}
	var entries []ledger.Entry
	rd := bufio.NewReaderSize(f, 1<<20)
	for lineNo := 1; ; lineNo++ {
		line, rerr := rd.ReadBytes('\n')
		complete := rerr == nil
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return 0, rerr
		}
		if strings.TrimSpace(string(line)) != "" {
			var raw legacyLedgerEntry
			if err := json.Unmarshal(line, &raw); err != nil {
				return 0, fmt.Errorf("line %d: %w", lineNo, err)
			}
			tid := raw.Tenant
			if tid == "" {
				tid = raw.Agent
			}
			entries = append(entries, ledger.Entry{
				Version:    raw.Version,
				At:         raw.At,
				Kind:       raw.Kind,
				Tenant:     tid,
				Salt:       raw.Salt,
				Contact:    raw.Contact,
				Identities: raw.Identities,
			})
		}
		if !complete {
			break
		}
	}
	if len(entries) == 0 {
		return 0, nil
	}
	merged, err := ledger.Merge(dstHome, entries)
	if err != nil {
		return 0, err
	}
	verified, err := ledger.Read(ledger.Path(dstHome))
	if err != nil {
		return 0, fmt.Errorf("verify migrated ledger: %w", err)
	}
	if len(verified) != len(merged) {
		return 0, fmt.Errorf("verify migrated ledger: read %d entries, want %d", len(verified), len(merged))
	}
	return len(verified), nil
}

func syncEngineTenants(ctx context.Context, engineDBPath string, tenants []core.Tenant) error {
	db, err := store.Open(ctx, engineDBPath, migrations.KindEngine)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	for _, t := range tenants {
		tz := t.Timezone
		if tz == "" {
			tz = "UTC"
		}
		lead := 0
		if t.Lead {
			lead = 1
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO tenants (id, name, paused, plan, timezone, lead, created_at)
			VALUES (?, ?, 0, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET plan = excluded.plan, timezone = excluded.timezone, lead = excluded.lead`,
			string(t.ID), t.Name, t.Plan, tz, lead, now); err != nil {
			return fmt.Errorf("tenant %s: %w", t.ID, err)
		}
	}
	return tx.Commit()
}

// copyTree copies (or, when dryRun is true, validates without copying bytes) the files of a
// tenant directory. The skip rules for the database, its sidecars, backups and temp files
// apply to direct children of the tenant directory only, so customer files such as
// files/report.bak.pdf or files/agent.db are copied. Symlinks are never followed or
// recreated; they and every skipped file are returned. A file that is neither regular, a
// directory nor a symlink (socket, device, fifo) is an error.
func copyTree(src, dst string, dryRun bool) ([]string, error) {
	var skipped []string
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil || rel == "." {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			skipped = append(skipped, rel+": symlink")
			return nil // never follow or recreate symlinks
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			if dryRun {
				return nil
			}
			return os.MkdirAll(target, 0o700)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s: unexpected file type %s", rel, d.Type())
		}
		if filepath.Dir(rel) == "." {
			name := d.Name()
			if convertedFiles[name] {
				return nil // converted by convertTenantFiles
			}
			if name == "agent.db" || strings.HasPrefix(name, "agent.db-") || strings.Contains(name, ".bak") || strings.HasSuffix(name, ".tmp") {
				skipped = append(skipped, rel+": database file, sidecar, backup or temp file")
				return nil
			}
		}
		if dryRun {
			f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
			if err != nil {
				return err
			}
			info, serr := f.Stat()
			cerr := f.Close()
			if serr != nil {
				return serr
			}
			if cerr != nil {
				return cerr
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("%s: not a regular file", rel)
			}
			return nil
		}
		return copyFile(path, target)
	})
	return skipped, err
}

// rewriteQueuePayloads rewrites legacy "whatsmeow" channel references inside
// non-terminal inbox and outbox payload_json blobs so pending sends deliver on wa-bridge,
// and backfills missing TenantID on non-terminal outbox payloads so outbox.Claim does not
// dead-letter in-flight legacy rows.
func rewriteQueuePayloads(ctx context.Context, conn dbx, tenant core.TenantID) error {
	for _, tbl := range []string{"inbox", "outbox"} {
		rows, err := conn.QueryContext(ctx, fmt.Sprintf("SELECT id, payload_json FROM %s WHERE state IN ('pending', 'claimed')", tbl))
		if err != nil {
			return fmt.Errorf("migratev1: %s payload scan: %w", tbl, err)
		}
		type item struct {
			id      any
			payload string
		}
		var pending []item
		for rows.Next() {
			var it item
			if err := rows.Scan(&it.id, &it.payload); err != nil {
				rows.Close()
				return fmt.Errorf("migratev1: %s payload scan: %w", tbl, err)
			}
			pending = append(pending, it)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("migratev1: %s payload scan: %w", tbl, err)
		}
		for _, it := range pending {
			var doc map[string]any
			if err := json.Unmarshal([]byte(it.payload), &doc); err != nil || doc == nil {
				continue
			}
			changed := false
			for _, key := range []string{"Channel", "channel"} {
				if v, ok := doc[key].(string); ok && v == "whatsmeow" {
					doc[key] = "wa-bridge"
					changed = true
				}
			}
			if tbl == "outbox" && tenant != "" && setMissingTenantID(doc, tenant) {
				changed = true
			}
			if !changed {
				continue
			}
			updated, err := json.Marshal(doc)
			if err != nil {
				return fmt.Errorf("migratev1: %s payload encode: %w", tbl, err)
			}
			if _, err := conn.ExecContext(ctx, fmt.Sprintf("UPDATE %s SET payload_json = ? WHERE id = ?", tbl), string(updated), it.id); err != nil {
				return fmt.Errorf("migratev1: %s payload update: %w", tbl, err)
			}
		}
	}
	return nil
}

func setMissingTenantID(doc map[string]any, tenant core.TenantID) bool {
	hasTenant := false
	for k, v := range doc {
		if !strings.EqualFold(k, "TenantID") {
			continue
		}
		if v == nil {
			delete(doc, k)
			continue
		}
		if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
			delete(doc, k)
			continue
		}
		hasTenant = true
	}
	if hasTenant {
		return false
	}
	doc["TenantID"] = string(tenant)
	return true
}

// backfillConversationPrincipals populates conversations.principal_id (new in v1) for
// migrated direct chats using messages.contact_id first and contact_identities as fallback.
func backfillConversationPrincipals(ctx context.Context, conn dbx) error {
	rows, err := conn.QueryContext(ctx, "SELECT id, channel, chat_id FROM conversations WHERE group_id = '' AND principal_id = ''")
	if err != nil {
		return fmt.Errorf("migratev1: conversations scan: %w", err)
	}
	type convRow struct {
		id, channel, chatID string
	}
	var convs []convRow
	for rows.Next() {
		var c convRow
		if err := rows.Scan(&c.id, &c.channel, &c.chatID); err != nil {
			rows.Close()
			return fmt.Errorf("migratev1: conversations scan: %w", err)
		}
		convs = append(convs, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("migratev1: conversations scan: %w", err)
	}
	for _, c := range convs {
		var principal string
		err := conn.QueryRowContext(ctx, `SELECT contact_id FROM messages
			WHERE conversation_id = ? AND role = 'user' AND contact_id IS NOT NULL AND contact_id != ''
			ORDER BY seq DESC LIMIT 1`, c.id).Scan(&principal)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("migratev1: backfill principal from messages: %w", err)
		}
		if principal == "" {
			principal, err = lookupPrincipalByChatID(ctx, conn, c.channel, c.chatID)
			if err != nil {
				return fmt.Errorf("migratev1: backfill principal from identities: %w", err)
			}
		}
		if principal != "" {
			if _, err := conn.ExecContext(ctx, "UPDATE conversations SET principal_id = ? WHERE id = ?", principal, c.id); err != nil {
				return fmt.Errorf("migratev1: update conversation principal: %w", err)
			}
		}
	}
	return nil
}

func lookupPrincipalByChatID(ctx context.Context, conn dbx, channel, chatID string) (string, error) {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return "", nil
	}
	platform := channel
	switch channel {
	case "wa-bridge", "whatsmeow", "whatsapp", "cloudapi":
		platform = "whatsapp"
	}
	candidates := []string{chatID}
	if platform == "whatsapp" {
		user, server, ok := strings.Cut(chatID, "@")
		if ok {
			user, _, _ = strings.Cut(user, ":")
			server = strings.ToLower(server)
			if server == "c.us" {
				server = "s.whatsapp.net"
			}
			stripped := user + "@" + server
			if stripped != chatID {
				candidates = append(candidates, stripped)
			}
			if server == "s.whatsapp.net" && user != "" {
				candidates = append(candidates, user)
			}
		} else {
			digits := strings.Map(func(r rune) rune {
				if r >= '0' && r <= '9' {
					return r
				}
				return -1
			}, chatID)
			if digits != "" && digits != chatID {
				candidates = append(candidates, digits)
			}
		}
	}
	placeholders := make([]string, len(candidates))
	args := make([]any, 0, 1+len(candidates))
	args = append(args, platform)
	for i, v := range candidates {
		placeholders[i] = "?"
		args = append(args, v)
	}
	q := "SELECT DISTINCT contact_id FROM contact_identities WHERE platform = ? AND value IN (" + strings.Join(placeholders, ",") + ")"
	rows, err := conn.QueryContext(ctx, q, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var matched []string
	for rows.Next() {
		var cid string
		if err := rows.Scan(&cid); err != nil {
			return "", err
		}
		matched = append(matched, cid)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(matched) == 1 {
		return matched[0], nil
	}
	return "", nil
}

// sanitizeAgentAudit runs the audit redactor over the free-text columns of migrated audit_log
// rows: the legacy rows were written before the mandatory redactor existed.
func sanitizeAgentAudit(ctx context.Context, conn dbx) error {
	rows, err := conn.QueryContext(ctx, "SELECT id, model, tool, reason, error FROM audit_log")
	if err != nil {
		return err
	}
	type row struct {
		id                       int64
		model, tool, reason, err sql.NullString
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.model, &r.tool, &r.reason, &r.err); err != nil {
			rows.Close()
			return err
		}
		all = append(all, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	clean := func(s sql.NullString) sql.NullString {
		if !s.Valid {
			return s
		}
		return sql.NullString{String: audit.Sanitize(s.String), Valid: true}
	}
	for _, r := range all {
		m, tl, re, er := clean(r.model), clean(r.tool), clean(r.reason), clean(r.err)
		if m == r.model && tl == r.tool && re == r.reason && er == r.err {
			continue
		}
		if _, err := conn.ExecContext(ctx, "UPDATE audit_log SET model = ?, tool = ?, reason = ?, error = ? WHERE id = ?", m, tl, re, er, r.id); err != nil {
			return err
		}
	}
	return nil
}

// redactAdminTargets runs the audit redactor over migrated admin_audit targets: the legacy
// column was not redacted.
func redactAdminTargets(ctx context.Context, conn dbx, kind migrations.Kind) error {
	if kind != migrations.KindEngine {
		return nil
	}
	rows, err := conn.QueryContext(ctx, "SELECT id, target_redacted FROM admin_audit")
	if err != nil {
		return err
	}
	type row struct {
		id int64
		t  string
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.t); err != nil {
			rows.Close()
			return err
		}
		all = append(all, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, r := range all {
		if _, err := conn.ExecContext(ctx, "UPDATE admin_audit SET target_redacted = ? WHERE id = ?", audit.Sanitize(r.t), r.id); err != nil {
			return err
		}
	}
	return nil
}

// normalizeMessagePartsTrust converts legacy integer trust tiers (0..4) inside
// messages.parts_json (both top-level parts and nested tool_result.trust) into
// their canonical v1 string names so contextmgr can unmarshal []core.Part.
func normalizeMessagePartsTrust(ctx context.Context, conn dbx) error {
	rows, err := conn.QueryContext(ctx, `SELECT id, parts_json FROM messages WHERE parts_json LIKE '%"trust"%'`)
	if err != nil {
		return err
	}
	type msgRow struct {
		id  string
		raw string
	}
	var all []msgRow
	for rows.Next() {
		var r msgRow
		if err := rows.Scan(&r.id, &r.raw); err != nil {
			rows.Close()
			return err
		}
		all = append(all, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, r := range all {
		dec := json.NewDecoder(strings.NewReader(r.raw))
		dec.UseNumber()
		var parts []map[string]any
		if err := dec.Decode(&parts); err != nil {
			continue
		}
		if !normalizeTrustInSlice(parts) {
			continue
		}
		encoded, err := json.Marshal(parts)
		if err != nil {
			return fmt.Errorf("migratev1: encode normalized message %q: %w", r.id, err)
		}
		if _, err := conn.ExecContext(ctx, "UPDATE messages SET parts_json = ? WHERE id = ?", string(encoded), r.id); err != nil {
			return fmt.Errorf("migratev1: update normalized message %q: %w", r.id, err)
		}
	}
	return nil
}

func normalizeTrustInSlice(parts []map[string]any) bool {
	changed := false
	for _, p := range parts {
		if normalizeTrustField(p) {
			changed = true
		}
		if tr, ok := p["tool_result"].(map[string]any); ok {
			if normalizeTrustField(tr) {
				changed = true
			}
		}
	}
	return changed
}

func normalizeTrustField(m map[string]any) bool {
	raw, ok := m["trust"]
	if !ok {
		return false
	}
	num, ok := raw.(json.Number)
	if !ok {
		return false
	}
	n, err := num.Int64()
	if err != nil || n < 0 || n > int64(core.TrustSystem) {
		m["trust"] = core.TrustUntrusted.String()
		return true
	}
	m["trust"] = core.Trust(n).String()
	return true
}
