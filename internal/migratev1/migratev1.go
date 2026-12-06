// Package migratev1 is the offline upgrader from the legacy engine (agent.db user_version 10,
// engine.db user_version 4) to the rewrite's v1 schemas. It never modifies the source: the
// source files are copied to a private temp directory first, so a WAL is replayed on the copy.
// The destination is created through store.Open, so it carries the v1 schema, constraints
// (ON DELETE RESTRICT, 5-tier trust) and 0600 modes. Row counts are verified table by table.
package migratev1

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/config"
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

// Report lists the number of rows copied per destination table.
type Report struct {
	Rows map[string]int64
}

// UpgradeAgentDB converts a legacy agent.db at src into a new v1 database at dst. dst must
// not exist.
func UpgradeAgentDB(ctx context.Context, src, dst string) (Report, error) {
	return upgrade(ctx, src, dst, migrations.KindAgent, LegacyAgentVersion)
}

// UpgradeEngineDB converts a legacy engine.db at src into a new v1 database at dst.
func UpgradeEngineDB(ctx context.Context, src, dst string) (Report, error) {
	return upgrade(ctx, src, dst, migrations.KindEngine, LegacyEngineVersion)
}

func upgrade(ctx context.Context, src, dst string, kind migrations.Kind, legacyVersion int) (rep Report, err error) {
	if _, statErr := os.Lstat(dst); statErr == nil {
		return rep, fmt.Errorf("migratev1: destination %s already exists", dst)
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
	out, err := store.Open(ctx, dst, kind)
	if err != nil {
		return rep, err
	}
	defer func() {
		out.Close()
		if err != nil { // never leave a half-converted database behind
			for _, s := range []string{"", "-wal", "-shm"} {
				os.Remove(dst + s)
			}
		}
	}()
	if rep, err = convert(ctx, out, snap, kind); err != nil {
		return rep, err
	}
	return rep, nil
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
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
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

func convert(ctx context.Context, out *sql.DB, snap string, kind migrations.Kind) (Report, error) {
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
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return rep, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	var plans []plan
	if kind == migrations.KindEngine {
		plans = enginePlans()
	}
	tables, err := newTables(ctx, conn)
	if err != nil {
		return rep, err
	}
	for _, name := range tables {
		p := plan{dst: name, src: name}
		for _, o := range plans {
			if o.dst == name {
				p = o
			}
		}
		n, err := copyTable(ctx, conn, p)
		if err != nil {
			return rep, fmt.Errorf("migratev1: table %s: %w", name, err)
		}
		if n >= 0 {
			rep.Rows[name] = n
		}
	}
	if kind == migrations.KindAgent {
		// Contacts get a per-contact salt so audit rows can be pseudonymized and later unlinked.
		if err := fillSalts(ctx, conn); err != nil {
			return rep, err
		}
	}
	if err := redactAdminTargets(ctx, conn, kind); err != nil {
		return rep, err
	}
	rows, err := conn.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return rep, err
	}
	violation := rows.Next()
	rows.Close()
	if violation {
		return rep, errors.New("migratev1: converted database has foreign key violations")
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return rep, err
	}
	committed = true
	_, _ = conn.ExecContext(ctx, "DETACH DATABASE old")
	_, _ = conn.ExecContext(ctx, "PRAGMA foreign_keys = ON")
	_ = conn.Close()
	switch kind {
	case migrations.KindAgent:
		err = audit.RechainAgentLog(ctx, out)
	case migrations.KindEngine:
		err = audit.RechainAdminLog(ctx, out)
	}
	if err != nil {
		return rep, fmt.Errorf("migratev1: rechain audit: %w", err)
	}
	return rep, nil
}

// plan maps one destination table to a source table with column expressions.
type plan struct {
	dst, src string
	// expr maps a destination column to a SQL expression over the source table; columns
	// not listed are copied from the same-named source column when it exists.
	expr map[string]string
}

func enginePlans() []plan {
	return []plan{
		{dst: "tenants", src: "agents", expr: map[string]string{"plan": "''", "timezone": "'UTC'", "lead": "0"}},
		{dst: "usage_rollup", src: "usage_rollup", expr: map[string]string{"tenant_id": "agent_id"}},
		{dst: "support_requests", src: "support_requests", expr: map[string]string{"tenant_id": "agent_id"}},
		{dst: "admin_tokens", src: "admin_tokens", expr: map[string]string{
			"tenant_id": "agent_id",
			"scope":     "CASE WHEN agent_id IS NULL THEN 'unscoped' ELSE 'tenant' END",
		}},
		{dst: "admin_audit", src: "admin_audit", expr: map[string]string{"target_redacted": "target"}},
	}
}

type column struct {
	name    string
	notNull bool
	hasDef  bool
	typ     string
}

func newTables(ctx context.Context, conn *sql.Conn) ([]string, error) {
	rows, err := conn.QueryContext(ctx, "SELECT name, sql FROM main.sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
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

func columns(ctx context.Context, conn *sql.Conn, schema, table string) ([]column, error) {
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
		cols = append(cols, column{name: name, notNull: notnull == 1, hasDef: dflt.Valid, typ: strings.ToUpper(typ)})
	}
	return cols, rows.Err()
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

var trustColumns = map[string]bool{"trust": true, "provenance": true}

// copyTable copies rows of p.src (database "old") into p.dst (database "main") and verifies
// that every source row arrived. It returns -1 when the source has no such table.
func copyTable(ctx context.Context, conn *sql.Conn, p plan) (int64, error) {
	srcCols, err := columns(ctx, conn, "old", p.src)
	if err != nil {
		return 0, err
	}
	if len(srcCols) == 0 {
		return -1, nil
	}
	dstCols, err := columns(ctx, conn, "main", p.dst)
	if err != nil {
		return 0, err
	}
	have := map[string]bool{}
	for _, c := range srcCols {
		have[c.name] = true
	}
	var names, exprs []string
	for _, c := range dstCols {
		var e string
		switch {
		case p.expr[c.name] != "":
			e = p.expr[c.name]
		case have[c.name] && trustColumns[c.name]:
			// The legacy 4-tier model had 'guest'; it maps to 'customer'.
			e = fmt.Sprintf("CASE WHEN %[1]s = 'guest' THEN 'customer' ELSE %[1]s END", quoteIdent(c.name))
		case have[c.name]:
			e = quoteIdent(c.name)
		case c.notNull && !c.hasDef:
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
	q := fmt.Sprintf("INSERT INTO main.%s (%s) SELECT %s FROM old.%s", quoteIdent(p.dst), strings.Join(names, ", "), strings.Join(exprs, ", "), quoteIdent(p.src))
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

func fillSalts(ctx context.Context, conn *sql.Conn) error {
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

// UpgradeHome converts a whole legacy home into a new, empty home: engine.db, every
// agents/<id>/agent.db, and the remaining regular files of each agent directory (symlinks
// and sqlite sidecar or backup files are skipped).
func UpgradeHome(ctx context.Context, srcHome, dstHome config.Home) (map[string]Report, error) {
	reports := map[string]Report{}
	if entries, err := os.ReadDir(string(dstHome)); err == nil && len(entries) > 0 {
		return reports, fmt.Errorf("migratev1: destination home %s is not empty", dstHome)
	}
	if err := os.MkdirAll(string(dstHome), 0o700); err != nil {
		return reports, err
	}
	if err := dstHome.Init(); err != nil {
		return reports, err
	}
	var errs []error
	if _, err := os.Stat(string(srcHome) + "/engine.db"); err == nil {
		rep, err := UpgradeEngineDB(ctx, srcHome.EngineDB(), dstHome.EngineDB())
		reports["engine"] = rep
		if err != nil {
			errs = append(errs, fmt.Errorf("engine.db: %w", err))
		}
	}
	entries, err := os.ReadDir(string(srcHome) + "/agents")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return reports, err
	}
	for _, e := range entries {
		id := core.TenantID(e.Name())
		if !e.IsDir() || !core.ValidTenantID(id) {
			continue
		}
		srcDir, _ := srcHome.TenantDir(id)
		dstDir, _ := dstHome.TenantDir(id)
		if err := os.MkdirAll(dstDir, 0o700); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := copyTree(srcDir, dstDir); err != nil {
			errs = append(errs, fmt.Errorf("tenant %s files: %w", id, err))
			continue
		}
		rep, err := UpgradeAgentDB(ctx, filepath.Join(srcDir, "agent.db"), filepath.Join(dstDir, "agent.db"))
		reports[string(id)] = rep
		if err != nil {
			errs = append(errs, fmt.Errorf("tenant %s: %w", id, err))
		}
	}
	return reports, errors.Join(errs...)
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil || rel == "." {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil // never follow or recreate symlinks
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		name := d.Name()
		if !d.Type().IsRegular() || name == "agent.db" || strings.HasPrefix(name, "agent.db-") || strings.Contains(name, ".bak") || strings.HasSuffix(name, ".tmp") {
			return nil
		}
		return copyFile(path, target)
	})
}

// redactAdminTargets runs the audit redactor over migrated admin_audit targets: the legacy
// column was not redacted.
func redactAdminTargets(ctx context.Context, conn *sql.Conn, kind migrations.Kind) error {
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
