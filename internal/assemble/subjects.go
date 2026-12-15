package assemble

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/ledger"
	"github.com/lukatedev/whosqu-agents/internal/media"
	"github.com/lukatedev/whosqu-agents/internal/memory"
	"github.com/lukatedev/whosqu-agents/internal/orders"
	"github.com/lukatedev/whosqu-agents/internal/payments"
	"github.com/lukatedev/whosqu-agents/internal/reviews"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// ErrSubjectNotFound means no unique contact matches the requested platform,
// kind, and value.
var ErrSubjectNotFound = errors.New("assemble: data subject not found")

// SubjectExport is the complete Ley 1581 data-subject export across core and
// registered extension handlers.
type SubjectExport struct {
	Tenant    core.TenantID    `json:"tenant"`
	Principal core.PrincipalID `json:"principal"`
	Sections  map[string]any   `json:"sections"`
}

// SubjectRegistry orchestrates platform-qualified subject lookup, export,
// complete erasure, and merge across core tables, files, engine.db, channels,
// and private extensions.
type SubjectRegistry struct {
	home     config.Home
	engineDB *sql.DB

	mu          sync.Mutex
	extra       []ext.SubjectHandler
	tenantExtra map[core.TenantID]map[string]ext.SubjectHandler
	locks       map[string]*sync.Mutex // per-(tenant, principal) erasure lock
	locksMu     sync.Mutex
	outDirs     func(core.TenantID) ([]string, []core.ProfileID)
	mergedKey   string
}

// NewSubjectRegistry constructs the unified Ley 1581 SubjectRegistry.
// outDirs optionally returns (outboundDirs, profileIDs) for a tenant so
// <outbound>/<SenderDir> files are also removed on erasure.
func NewSubjectRegistry(home config.Home, engineDB *sql.DB, outDirs func(core.TenantID) ([]string, []core.ProfileID), extra ...ext.SubjectHandler) *SubjectRegistry {
	return &SubjectRegistry{
		home:        home,
		engineDB:    engineDB,
		extra:       slices.Clone(extra),
		tenantExtra: map[core.TenantID]map[string]ext.SubjectHandler{},
		locks:       map[string]*sync.Mutex{},
		outDirs:     outDirs,
		mergedKey:   "merged-from:",
	}
}

// Register adds an additional ext.SubjectHandler (e.g. wa-bridge or private extension).
func (r *SubjectRegistry) Register(h ext.SubjectHandler) {
	if h == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.extra = append(r.extra, h)
}

// SetTenantHandlers atomically replaces the channel handlers for one tenant.
func (r *SubjectRegistry) SetTenantHandlers(tenant core.TenantID, handlers ...ext.SubjectHandler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(handlers) == 0 {
		delete(r.tenantExtra, tenant)
		return
	}
	byName := make(map[string]ext.SubjectHandler, len(handlers))
	for _, h := range handlers {
		byName[h.Name()] = h
	}
	r.tenantExtra[tenant] = byName
}

func (r *SubjectRegistry) lockContact(tenant core.TenantID, p core.PrincipalID) func() {
	key := string(tenant) + "\x00" + string(p)
	r.locksMu.Lock()
	m := r.locks[key]
	if m == nil {
		m = &sync.Mutex{}
		r.locks[key] = m
	}
	r.locksMu.Unlock()
	m.Lock()
	return m.Unlock
}

// FindSubject looks up a contact strictly by (platform, kind, value) so two
// people sharing the same raw identifier on different platforms never collide.
// If kind is empty, it still requires platform to match and fails if ambiguous.
func FindSubject(ctx context.Context, db *sql.DB, platform, kind, value string) (core.PrincipalID, error) {
	platform = strings.ToLower(strings.TrimSpace(platform))
	kind = strings.ToLower(strings.TrimSpace(kind))
	value = strings.TrimSpace(value)
	if platform == "" || value == "" {
		return "", ErrSubjectNotFound
	}
	// Normalize common whatsapp aliases.
	if platform == "wa-bridge" || platform == "cloudapi" || platform == "whatsmeow" {
		platform = "whatsapp"
	}
	var rows *sql.Rows
	var err error
	if kind != "" {
		rows, err = db.QueryContext(ctx, `SELECT DISTINCT contact_id FROM contact_identities
			WHERE platform = ? AND kind = ? AND value = ?`, platform, kind, value)
	} else {
		rows, err = db.QueryContext(ctx, `SELECT DISTINCT contact_id FROM contact_identities
			WHERE platform = ? AND value = ?`, platform, value)
	}
	if err != nil {
		return "", fmt.Errorf("assemble: find subject: %w", err)
	}
	defer rows.Close()
	var found []string
	for rows.Next() {
		var cid string
		if err := rows.Scan(&cid); err != nil {
			return "", err
		}
		found = append(found, cid)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(found) != 1 {
		return "", ErrSubjectNotFound
	}
	return core.PrincipalID(found[0]), nil
}

// RecordMergedAlias records that oldPrincipal was merged into keepPrincipal so
// both files/in/<old> and files/in/<keep> are cleaned on erasure and files are
// migrated immediately on merge.
func (r *SubjectRegistry) RecordMergedAlias(ctx context.Context, tenant core.TenantID, db *sql.DB, from, to core.PrincipalID) error {
	if from == "" || to == "" || from == to {
		return nil
	}
	// Record mapping in agent_state so erasure can find any leftover alias dir.
	key := r.mergedKey + string(to) + ":" + string(from)
	if _, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO agent_state (key, value) VALUES (?, ?)`, key, string(from)); err != nil {
		return err
	}
	// Migrate inbound files from old contact dir into keep contact dir safely.
	r.migrateInboundFiles(tenant, from, to)
	// Notify handlers.
	for _, h := range r.handlers(tenant) {
		if err := h.Merge(ctx, tenant, db, from, to); err != nil {
			return fmt.Errorf("assemble: merge %s: %w", h.Name(), err)
		}
	}
	return nil
}

func (r *SubjectRegistry) migrateInboundFiles(tenant core.TenantID, from, to core.PrincipalID) {
	if r.home == "" {
		return
	}
	root, err := r.home.OpenTenantRoot(tenant)
	if err != nil {
		return
	}
	defer root.Close()
	srcRel := media.ContactDir(from)
	dstRel := media.ContactDir(to)
	srcDir, err := root.OpenRoot(srcRel)
	if err != nil {
		return
	}
	defer srcDir.Close()
	_ = root.Mkdir("files", 0o700)
	_ = root.Mkdir(filepath.Join("files", "in"), 0o700)
	_ = root.Mkdir(dstRel, 0o700)
	entries, err := fs.ReadDir(srcDir.FS(), ".")
	if err != nil {
		return
	}
	for _, en := range entries {
		if en.IsDir() {
			continue
		}
		_ = root.Rename(filepath.Join(srcRel, en.Name()), filepath.Join(dstRel, en.Name()))
	}
	_ = root.Remove(srcRel)
}

func (r *SubjectRegistry) handlers(tenant core.TenantID) []ext.SubjectHandler {
	r.mu.Lock()
	extra := slices.Clone(r.extra)
	for _, handler := range r.tenantExtra[tenant] {
		extra = append(extra, handler)
	}
	r.mu.Unlock()

	// Order matters:
	// 1) Extra handlers (including wa-bridge) run FIRST while contact_identities still exists.
	// 2) Core satellite tables (jobs, proactive_sends, plan_sender_counters, support_requests).
	// 3) Memory (must delete memories/episodes BEFORE contacts due to ON DELETE RESTRICT).
	// 4) Conversations/messages/turns/inbox/outbox/handoffs.
	// 5) Files (files/in/<contact> + merged alias dirs + <outbound>/<SenderDir>).
	// 6) Contacts (router.DB.Delete deletes contact, identities, audit_hmac_salt, approvals).
	out := make([]ext.SubjectHandler, 0, len(extra)+6)
	out = append(out, extra...)
	out = append(out,
		&coreTablesHandler{engineDB: r.engineDB},
		&paymentsSubjectHandler{},
		&ordersSubjectHandler{home: r.home},
		&reviewsSubjectHandler{},
		&memorySubjectHandler{},
		&conversationsSubjectHandler{},
		&filesSubjectHandler{home: r.home, outDirs: r.outDirs, mergedKey: r.mergedKey},
		&contactsSubjectHandler{},
	)
	return out
}

// Export gathers all data held for principal p across all handlers.
func (r *SubjectRegistry) Export(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) (SubjectExport, error) {
	if !core.ValidTenantID(tenant) || db == nil || p == "" {
		return SubjectExport{}, ErrSubjectNotFound
	}
	unlock := r.lockContact(tenant, p)
	defer unlock()

	// Verify contact exists first.
	var exists int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM contacts WHERE id = ?`, string(p)).Scan(&exists); err != nil {
		return SubjectExport{}, err
	}
	if exists == 0 {
		return SubjectExport{}, ErrSubjectNotFound
	}
	exp := SubjectExport{Tenant: tenant, Principal: p, Sections: map[string]any{}}
	for _, h := range r.handlers(tenant) {
		data, err := h.Export(ctx, tenant, db, p)
		if err != nil {
			return SubjectExport{}, fmt.Errorf("assemble: export %s: %w", h.Name(), err)
		}
		if data != nil {
			exp.Sections[h.Name()] = data
		}
	}
	return exp, nil
}

// Erase performs complete Ley 1581 erasure for principal p across all handlers,
// records a pseudonymized entry in the privacy ledger, and runs incremental_vacuum.
func (r *SubjectRegistry) Erase(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) error {
	return r.erase(ctx, tenant, db, p, true)
}

// EraseResidual is Erase for a principal that may have no contacts row (for
// example a customer who wrote before any contact was stored): it still erases
// whatever the handlers hold for p and records the ledger entry, and succeeds
// when nothing is left to erase.
func (r *SubjectRegistry) EraseResidual(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) error {
	return r.erase(ctx, tenant, db, p, false)
}

func (r *SubjectRegistry) erase(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID, requireContact bool) error {
	if !core.ValidTenantID(tenant) || db == nil || p == "" {
		return ErrSubjectNotFound
	}
	unlock := r.lockContact(tenant, p)
	defer unlock()

	// Verify contact exists and record ledger entry before contact_identities are deleted.
	var exists int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM contacts WHERE id = ?`, string(p)).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 && requireContact {
		return ErrSubjectNotFound
	}
	if r.home != "" {
		if err := ledger.Record(ctx, r.home, db, tenant, p, ledger.Erase); err != nil {
			return fmt.Errorf("assemble: privacy ledger: %w", err)
		}
	}

	for _, h := range r.handlers(tenant) {
		if err := h.Erase(ctx, tenant, db, p); err != nil {
			return fmt.Errorf("assemble: erase %s: %w", h.Name(), err)
		}
	}

	// Clean merged-from tracking entries for this principal.
	_, _ = db.ExecContext(ctx, `DELETE FROM agent_state WHERE key LIKE ?`, r.mergedKey+string(p)+":%")
	// Reclaim freed pages without locking indefinitely.
	_, _ = db.ExecContext(ctx, `PRAGMA incremental_vacuum`)
	return nil
}

// coreTablesHandler covers jobs, proactive_sends, plan_sender_counters,
// memory_proposals.decided_by, and engine.db support_requests.
type coreTablesHandler struct {
	engineDB *sql.DB
}

func (h *coreTablesHandler) Name() string { return "core_tables" }

func (h *coreTablesHandler) Export(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) (any, error) {
	out := map[string]any{}
	if rows, err := queryMaps(ctx, db, `SELECT id, kind, profile_id, payload_json, cron, timezone, state, created_at FROM jobs WHERE contact_id = ?`, string(p)); err == nil {
		out["jobs"] = rows
	} else {
		return nil, err
	}
	if rows, err := queryMaps(ctx, db, `SELECT id, created_at, profile_id, channel, account, chat_id, state FROM proactive_sends WHERE principal_id = ?`, string(p)); err == nil {
		out["proactive_sends"] = rows
	} else {
		return nil, err
	}
	if rows, err := queryMaps(ctx, db, `SELECT day, kind, count FROM plan_sender_counters WHERE principal = ?`, string(p)); err == nil {
		out["plan_sender_counters"] = rows
	} else {
		return nil, err
	}
	if h.engineDB != nil {
		if rows, err := queryMaps(ctx, h.engineDB, `SELECT id, profile_id, kind, text, status, created_at, done_at FROM support_requests WHERE tenant_id = ? AND principal_id = ?`, string(tenant), string(p)); err == nil {
			out["support_requests"] = rows
		} else {
			return nil, err
		}
	}
	return out, nil
}

func (h *coreTablesHandler) Erase(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) error {
	stmts := []struct {
		q    string
		args []any
	}{
		{`DELETE FROM jobs WHERE contact_id = ?`, []any{string(p)}},
		{`DELETE FROM proactive_sends WHERE principal_id = ?`, []any{string(p)}},
		{`DELETE FROM plan_sender_counters WHERE principal = ?`, []any{string(p)}},
		{`UPDATE memory_proposals SET decided_by = NULL WHERE decided_by = ?`, []any{string(p)}},
		{`DELETE FROM memory_proposals WHERE proposer_contact = ?`, []any{string(p)}},
	}
	for _, s := range stmts {
		if _, err := db.ExecContext(ctx, s.q, s.args...); err != nil {
			return err
		}
	}
	if h.engineDB != nil {
		if _, err := h.engineDB.ExecContext(ctx, `DELETE FROM support_requests WHERE tenant_id = ? AND principal_id = ?`, string(tenant), string(p)); err != nil {
			return err
		}
	}
	return nil
}

func (h *coreTablesHandler) Merge(ctx context.Context, tenant core.TenantID, db *sql.DB, from, to core.PrincipalID) error {
	if h.engineDB != nil {
		if _, err := h.engineDB.ExecContext(ctx, `UPDATE support_requests SET principal_id = ? WHERE tenant_id = ? AND principal_id = ?`, string(to), string(tenant), string(from)); err != nil {
			return err
		}
	}
	_, err := db.ExecContext(ctx, `UPDATE memory_proposals SET decided_by = ? WHERE decided_by = ?`, string(to), string(from))
	return err
}

// paymentsSubjectHandler exports and erases the payment reviews of the subject
// (and the bank confirmations matched to them). Erasure is recorded in the
// privacy ledger by SubjectRegistry.Erase like every other table.
type paymentsSubjectHandler struct{}

func (paymentsSubjectHandler) Name() string { return "payments" }

func (paymentsSubjectHandler) Export(ctx context.Context, _ core.TenantID, db *sql.DB, p core.PrincipalID) (any, error) {
	rows, err := payments.SubjectRows(ctx, db, p)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil // no section: agents without payments export what they always did
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		m := map[string]any{
			"id": r.ID, "conversation_id": r.Conversation, "profile_id": r.Profile, "method": r.Method,
			"amount": payments.FormatAmount(r.AmountMinor), "currency": r.Currency, "reference": r.Reference,
			"paid_at": r.PaidAt.UnixMilli(), "proof_ref": r.ProofRef, "proof_name": r.ProofName, "proof_mime": r.ProofMIME,
			"status": r.Status, "priority": r.Priority, "created_at": r.CreatedAt.UnixMilli(),
			"decided_by": r.DecidedBy, "note": r.Note,
		}
		if r.DecidedAt != nil {
			m["decided_at"] = r.DecidedAt.UnixMilli()
		}
		out = append(out, m)
	}
	return out, nil
}

func (paymentsSubjectHandler) Erase(ctx context.Context, _ core.TenantID, db *sql.DB, p core.PrincipalID) error {
	return payments.EraseSubject(ctx, db, p)
}

func (paymentsSubjectHandler) Merge(ctx context.Context, _ core.TenantID, db *sql.DB, from, to core.PrincipalID) error {
	return payments.MergeSubject(ctx, db, from, to)
}

// ordersSubjectHandler exports and erases the orders and appointments of the
// subject. Erasure is recorded in the privacy ledger by SubjectRegistry.Erase.
type ordersSubjectHandler struct{ home config.Home }

func (ordersSubjectHandler) Name() string { return "orders" }

func (ordersSubjectHandler) Export(ctx context.Context, _ core.TenantID, db *sql.DB, p core.PrincipalID) (any, error) {
	os, as, err := orders.SubjectData(ctx, db, p)
	if err != nil {
		return nil, err
	}
	if len(os) == 0 && len(as) == 0 {
		return nil, nil // no section: agents without orders export what they always did
	}
	outO := make([]map[string]any, 0, len(os))
	for _, o := range os {
		outO = append(outO, map[string]any{
			"id": o.ID, "conversation_id": o.Conversation, "status": o.Status, "items": o.Items,
			"total": payments.FormatAmount(o.Total), "currency": o.Currency, "notes": o.Notes,
			"created_at": o.CreatedAt.UnixMilli(), "updated_at": o.UpdatedAt.UnixMilli(),
		})
	}
	outA := make([]map[string]any, 0, len(as))
	for _, a := range as {
		outA = append(outA, map[string]any{
			"id": a.ID, "conversation_id": a.Conversation, "service": a.Service, "starts_at": a.StartsAt.UnixMilli(),
			"ends_at": a.EndsAt.UnixMilli(), "status": a.Status, "notes": a.Notes,
			"created_at": a.CreatedAt.UnixMilli(), "updated_at": a.UpdatedAt.UnixMilli(),
		})
	}
	return map[string]any{"orders": outO, "appointments": outA}, nil
}

// Erase removes the PDFs sent for the subject's orders first: they are found
// through the order rows that EraseSubject deletes.
func (h ordersSubjectHandler) Erase(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) error {
	if h.home != "" {
		root, err := h.home.OpenTenantRoot(tenant)
		if err == nil {
			err = orders.EraseSubjectPDFs(ctx, db, root, p)
			root.Close()
		} else if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		if err != nil {
			return err
		}
	}
	return orders.EraseSubject(ctx, db, p)
}

func (ordersSubjectHandler) Merge(ctx context.Context, _ core.TenantID, db *sql.DB, from, to core.PrincipalID) error {
	return orders.MergeSubject(ctx, db, from, to)
}

// reviewsSubjectHandler exports and erases the review requests and answers, the
// campaign send rows and the segment tags of the subject.
type reviewsSubjectHandler struct{}

func (reviewsSubjectHandler) Name() string { return "reviews" }

func (reviewsSubjectHandler) Export(ctx context.Context, _ core.TenantID, db *sql.DB, p core.PrincipalID) (any, error) {
	rs, err := reviews.SubjectData(ctx, db, p)
	if err != nil {
		return nil, err
	}
	sends, err := queryMaps(ctx, db, `SELECT campaign_id, state, reason FROM campaign_sends WHERE contact_id = ? ORDER BY campaign_id`, string(p))
	if err != nil {
		return nil, err
	}
	tags, err := queryMaps(ctx, db, `SELECT tag FROM contact_tags WHERE contact_id = ? ORDER BY tag`, string(p))
	if err != nil {
		return nil, err
	}
	if len(rs) == 0 && len(sends) == 0 && len(tags) == 0 {
		return nil, nil // no section: agents without these features export what they always did
	}
	out := make([]map[string]any, 0, len(rs))
	for _, r := range rs {
		row := map[string]any{"id": r.ID, "ref": r.Ref, "conversation_id": r.Conversation, "state": r.State, "comment": r.Comment,
			"skip_reason": r.SkipReason, "created_at": r.CreatedAt.UnixMilli()}
		if r.Rating > 0 {
			row["rating"] = r.Rating
		}
		out = append(out, row)
	}
	return map[string]any{"reviews": out, "campaign_sends": sends, "tags": tags}, nil
}

func (reviewsSubjectHandler) Erase(ctx context.Context, _ core.TenantID, db *sql.DB, p core.PrincipalID) error {
	return reviews.EraseSubject(ctx, db, p)
}

func (reviewsSubjectHandler) Merge(ctx context.Context, _ core.TenantID, db *sql.DB, from, to core.PrincipalID) error {
	return reviews.MergeSubject(ctx, db, from, to)
}

// memorySubjectHandler exports and erases semantic & episodic memories via memory.DB.
type memorySubjectHandler struct{}

func (memorySubjectHandler) Name() string { return "memory" }

func (memorySubjectHandler) Export(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) (any, error) {
	// Export directly via memory.DB when available, or SQL fallback if profiles aren't passed.
	m, err := memory.New(memory.Config{
		DB:     db,
		Tenant: tenant,
		Profiles: map[core.ProfileID]core.Profile{
			"export": {ID: "export", TenantID: tenant, Kind: core.ProfileOwner},
		},
	})
	if err != nil {
		return nil, err
	}
	return m.Export(ctx, p)
}

func (memorySubjectHandler) Erase(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) error {
	m, err := memory.New(memory.Config{
		DB:     db,
		Tenant: tenant,
		Profiles: map[core.ProfileID]core.Profile{
			"erase": {ID: "erase", TenantID: tenant, Kind: core.ProfileOwner},
		},
	})
	if err != nil {
		return err
	}
	return m.Forget(ctx, p)
}

func (memorySubjectHandler) Merge(context.Context, core.TenantID, *sql.DB, core.PrincipalID, core.PrincipalID) error {
	return nil
}

// conversationsSubjectHandler exports and deletes direct conversations, messages,
// turns, handoffs, inbox, and outbox rows belonging to the data subject.
type conversationsSubjectHandler struct{}

func (conversationsSubjectHandler) Name() string { return "conversations" }

func (conversationsSubjectHandler) Export(ctx context.Context, _ core.TenantID, db *sql.DB, p core.PrincipalID) (any, error) {
	convs, err := queryMaps(ctx, db, `SELECT id, channel, account, chat_id, group_id, profile_id, created_at, last_activity_at
		FROM conversations WHERE principal_id = ?`, string(p))
	if err != nil {
		return nil, err
	}
	msgs, err := queryMaps(ctx, db, `SELECT id, conversation_id, role, parts_json, created_at FROM messages
		WHERE contact_id = ? OR conversation_id IN (SELECT id FROM conversations WHERE principal_id = ? AND group_id = '')`,
		string(p), string(p))
	if err != nil {
		return nil, err
	}
	return map[string]any{"conversations": convs, "messages": msgs}, nil
}

func (conversationsSubjectHandler) Erase(ctx context.Context, _ core.TenantID, db *sql.DB, p core.PrincipalID) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Collect direct chat ids + known identity values to purge inbox/outbox rows.
	type chatPair struct{ channel, account, chatID string }
	var chats []chatPair
	rows, err := tx.QueryContext(ctx, `SELECT channel, account, chat_id FROM conversations WHERE principal_id = ? AND group_id = ''`, string(p))
	if err != nil {
		return err
	}
	for rows.Next() {
		var cp chatPair
		if err := rows.Scan(&cp.channel, &cp.account, &cp.chatID); err != nil {
			rows.Close()
			return err
		}
		chats = append(chats, cp)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	// Collect identity values for inbox/outbox cleanup.
	var idVals []string
	idRows, err := tx.QueryContext(ctx, `SELECT value FROM contact_identities WHERE contact_id = ?`, string(p))
	if err != nil {
		return err
	}
	for idRows.Next() {
		var v string
		if err := idRows.Scan(&v); err != nil {
			idRows.Close()
			return err
		}
		idVals = append(idVals, v)
	}
	if err := idRows.Err(); err != nil {
		idRows.Close()
		return err
	}
	if err := idRows.Close(); err != nil {
		return err
	}

	// Delete direct conversations (cascades messages, compactions, turns, tool_calls, handoffs, approvals).
	if _, err := tx.ExecContext(ctx, `DELETE FROM conversations WHERE principal_id = ? AND group_id = ''`, string(p)); err != nil {
		return err
	}
	// Delete remaining messages authored by this contact (e.g. inside group chats).
	if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE contact_id = ?`, string(p)); err != nil {
		return err
	}
	// Delete outbox & inbox rows matching direct chats.
	for _, cp := range chats {
		if _, err := tx.ExecContext(ctx, `DELETE FROM outbox WHERE channel = ? AND account = ? AND chat_id = ?`, cp.channel, cp.account, cp.chatID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM inbox WHERE channel = ? AND account = ? AND json_extract(payload_json, '$.ChatID') = ?`, cp.channel, cp.account, cp.chatID); err != nil {
			return err
		}
	}
	for _, v := range idVals {
		if _, err := tx.ExecContext(ctx, `DELETE FROM outbox WHERE chat_id = ?`, v); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM inbox WHERE json_extract(payload_json, '$.SenderID') = ? OR json_extract(payload_json, '$.ChatID') = ?`, v, v); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (conversationsSubjectHandler) Merge(context.Context, core.TenantID, *sql.DB, core.PrincipalID, core.PrincipalID) error {
	return nil
}

// filesSubjectHandler removes inbound files (including merged alias dirs) and
// <outbound>/<SenderDir> folders for the contact.
type filesSubjectHandler struct {
	home      config.Home
	outDirs   func(core.TenantID) ([]string, []core.ProfileID)
	mergedKey string
}

func (filesSubjectHandler) Name() string { return "files" }

func (h *filesSubjectHandler) Export(_ context.Context, tenant core.TenantID, _ *sql.DB, p core.PrincipalID) (any, error) {
	if h.home == "" {
		return nil, nil
	}
	var names []string
	if root, err := h.home.TenantSubRoot(tenant, media.ContactDir(p)); err == nil {
		defer root.Close()
		if entries, err := fs.ReadDir(root.FS(), "."); err == nil {
			for _, en := range entries {
				names = append(names, en.Name())
			}
		}
	}
	return map[string]any{"inbound_files": names}, nil
}

func (h *filesSubjectHandler) Erase(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) error {
	if h.home == "" {
		return nil
	}
	principals := []core.PrincipalID{p}
	if rows, err := db.QueryContext(ctx, `SELECT value FROM agent_state WHERE key LIKE ?`, h.mergedKey+string(p)+":%"); err != nil {
		return err
	} else {
		for rows.Next() {
			var old string
			if rows.Scan(&old) == nil && old != "" {
				principals = append(principals, core.PrincipalID(old))
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}

	root, err := h.home.OpenTenantRoot(tenant)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer root.Close()

	// Remove media.ContactDir(pp) (tenant-relative "files/in/<dir>") for p and all merged aliases.
	for _, pp := range principals {
		rel := media.ContactDir(pp)
		if clean, err := config.CleanRel(rel); err == nil {
			_ = removeTreeInRoot(root, clean)
		}
		if raw := string(pp); raw != "" && !strings.Contains(raw, "/") && !strings.Contains(raw, "..") {
			_ = removeTreeInRoot(root, filepath.Join("files", "in", raw))
		}
	}

	// Remove <outboundDir>/<SenderDir(tenant, profile, p)> for every outbound dir & profile.
	var dirs []string
	var profiles []core.ProfileID
	if h.outDirs != nil {
		dirs, profiles = h.outDirs(tenant)
	}
	if len(profiles) == 0 {
		if a, err := h.home.LoadAgent(tenant); err == nil {
			for _, pr := range a.Profiles {
				profiles = append(profiles, pr.ID)
			}
		}
	}
	for _, dir := range dirs {
		clean, err := config.CleanRel(dir)
		if err != nil {
			continue
		}
		for _, pr := range profiles {
			for _, pp := range principals {
				sdir := core.SenderDir(tenant, pr, pp)
				_ = removeTreeInRoot(root, filepath.Join(clean, sdir))
			}
		}
	}
	return nil
}

func (filesSubjectHandler) Merge(context.Context, core.TenantID, *sql.DB, core.PrincipalID, core.PrincipalID) error {
	return nil
}

// removeTreeInRoot deletes a regular file or directory tree strictly inside root.
func removeTreeInRoot(root *os.Root, rel string) error {
	info, err := root.Lstat(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return root.Remove(rel)
	}
	sub, err := root.OpenRoot(rel)
	if err != nil {
		return err
	}
	entries, err := fs.ReadDir(sub.FS(), ".")
	if err == nil {
		for _, en := range entries {
			_ = removeTreeInRoot(sub, en.Name())
		}
	}
	sub.Close()
	return root.Remove(rel)
}

// contactsSubjectHandler wraps router.DB.Export and router.DB.Delete.
type contactsSubjectHandler struct{}

func (contactsSubjectHandler) Name() string { return "contact" }

func (contactsSubjectHandler) Export(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) (any, error) {
	rt, err := router.New(db, &router.Config{Tenant: tenant})
	if err != nil {
		return nil, err
	}
	return rt.Export(ctx, p)
}

func (contactsSubjectHandler) Erase(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) error {
	rt, err := router.New(db, &router.Config{Tenant: tenant})
	if err != nil {
		return err
	}
	// A missing contact (residual erasure) leaves nothing to delete here.
	if err := rt.Delete(ctx, p); err != nil && !errors.Is(err, router.ErrUnknownContact) {
		return err
	}
	return nil
}

func (contactsSubjectHandler) Merge(context.Context, core.TenantID, *sql.DB, core.PrincipalID, core.PrincipalID) error {
	return nil
}

func queryMaps(ctx context.Context, db *sql.DB, q string, args ...any) ([]map[string]any, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		m := make(map[string]any, len(cols))
		for i, c := range cols {
			if b, ok := vals[i].([]byte); ok {
				m[c] = string(b)
			} else {
				m[c] = vals[i]
			}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
