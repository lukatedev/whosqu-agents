package assemble

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/ledger"
	"github.com/lukatedev/whosqu-agents/internal/memory"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// ErrDataRightsNoHome means the engine home is not configured, so the privacy
// ledger cannot record opt-outs and erasures; the feature stays off.
var ErrDataRightsNoHome = errors.New("assemble: ley1581 data rights need the engine home for the privacy ledger")

const (
	ley1581AuditStage       = "ley1581"
	ley1581DeleteKeyPrefix  = "ley1581:delete_confirm:"
	ley1581DeleteDonePrefix = "ley1581:delete_done:"
	defaultDeleteConfirmTTL = 10 * time.Minute
)

// DataRightsConfig configures deterministic Ley 1581 chat command handling.
type DataRightsConfig struct {
	Home           config.Home
	EngineDB       *sql.DB
	Subjects       *SubjectRegistry
	Audit          audit.Logger
	NotifyOperator func(ctx context.Context, note string) error
	Now            func() time.Time
	ConfirmWindow  time.Duration
}

// DataRightsResult is the outcome of attempting to handle an inbound message
// as a Ley 1581 data-rights command.
type DataRightsResult struct {
	Handled          bool
	Kind             router.DataRightKind
	Reply            string
	OperatorNotified bool
	SupportRequestID string
}

// DataRightsHandler executes deterministic Ley 1581 opt-out, access, and
// two-step deletion commands from direct chats without calling any model.
type DataRightsHandler struct {
	home           config.Home
	engineDB       *sql.DB
	subjects       *SubjectRegistry
	audit          audit.Logger
	notifyOperator func(ctx context.Context, note string) error
	now            func() time.Time
	confirmWindow  time.Duration
}

// NewDataRightsHandler constructs a fail-closed DataRightsHandler.
// An audit logger is mandatory.
func NewDataRightsHandler(cfg DataRightsConfig) (*DataRightsHandler, error) {
	if cfg.Audit == nil {
		return nil, audit.ErrNoRedactor
	}
	if cfg.Home == "" {
		return nil, ErrDataRightsNoHome
	}
	subjects := cfg.Subjects
	if subjects == nil {
		subjects = NewSubjectRegistry(cfg.Home, cfg.EngineDB, nil)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	window := cfg.ConfirmWindow
	if window <= 0 {
		window = defaultDeleteConfirmTTL
	}
	return &DataRightsHandler{
		home:           cfg.Home,
		engineDB:       cfg.EngineDB,
		subjects:       subjects,
		audit:          cfg.Audit,
		notifyOperator: cfg.NotifyOperator,
		now:            now,
		confirmWindow:  window,
	}, nil
}

type deletePending struct {
	Tenant    core.TenantID    `json:"tenant"`
	Principal core.PrincipalID `json:"principal"`
	Channel   string           `json:"channel"`
	Account   string           `json:"account"`
	ChatID    string           `json:"chat_id"`
	ExpiresAt int64            `json:"expires_at"`
}

func deleteConfirmKey(p core.PrincipalID) string {
	return ley1581DeleteKeyPrefix + string(p)
}

// deleteDoneKey identifies a completed erasure by chat, not by principal: the
// erased contact is gone, so a retry of the confirmation resolves to a new
// principal. The chat is hashed so no phone number outlives the erasure.
func deleteDoneKey(tenant core.TenantID, msg core.InboundMessage) string {
	sum := sha256.Sum256([]byte(string(tenant) + "\x00" + msg.Channel + "\x00" + msg.Account + "\x00" + msg.ChatID))
	return ley1581DeleteDonePrefix + hex.EncodeToString(sum[:16])
}

// matchesDeleteBinding verifies that the confirmation came from the exact same
// tenant, principal, channel, account, and chat that requested deletion.
func matchesDeleteBinding(pending deletePending, id core.Identity, msg core.InboundMessage) bool {
	return pending.Tenant == id.Tenant &&
		pending.Principal == id.Principal &&
		pending.Channel == msg.Channel &&
		pending.Account == msg.Account &&
		pending.ChatID == msg.ChatID
}

// Handle checks whether msg is a direct-chat Ley 1581 command and executes it
// deterministically using id.Principal from the invocation (never from text).
func (h *DataRightsHandler) Handle(ctx context.Context, db *sql.DB, id core.Identity, msg core.InboundMessage) (DataRightsResult, error) {
	// Direct chats only, never groups.
	if msg.GroupID != "" || id.Origin != core.OriginDirect {
		return DataRightsResult{}, nil
	}
	kind := router.DetectDataRight(msg)
	if kind == router.DataRightNone {
		return DataRightsResult{}, nil
	}
	if db == nil || !core.ValidTenantID(id.Tenant) || id.Principal == "" || id.Profile == "" {
		return DataRightsResult{}, core.ErrInvalidIdentity
	}

	switch kind {
	case router.DataRightOptOut:
		return h.handleOptOut(ctx, db, id)
	case router.DataRightAccess:
		return h.handleAccess(ctx, db, id)
	case router.DataRightDelete:
		return h.handleDeleteRequest(ctx, db, id, msg)
	case router.DataRightDeleteConfirm:
		return h.handleDeleteConfirm(ctx, db, id, msg)
	default:
		return DataRightsResult{}, nil
	}
}

func (h *DataRightsHandler) recordAudit(ctx context.Context, id core.Identity, dec core.Decision, reason string) error {
	return h.audit.Record(ctx, audit.Event{
		At:       h.now(),
		Identity: id,
		Stage:    ley1581AuditStage,
		Decision: dec,
		Reason:   reason,
	})
}

func (h *DataRightsHandler) handleOptOut(ctx context.Context, db *sql.DB, id core.Identity) (DataRightsResult, error) {
	if err := ledger.Record(ctx, h.home, db, id.Tenant, id.Principal, ledger.OptOut); err != nil {
		return DataRightsResult{}, fmt.Errorf("assemble: ley1581 opt_out ledger: %w", err)
	}
	rt, err := router.New(db, &router.Config{Tenant: id.Tenant})
	if err != nil {
		return DataRightsResult{}, fmt.Errorf("assemble: ley1581 opt_out router: %w", err)
	}
	if err := rt.SetOptOut(ctx, id.Principal, true); err != nil {
		return DataRightsResult{}, fmt.Errorf("assemble: ley1581 opt_out: %w", err)
	}
	if err := h.recordAudit(ctx, id, core.Allow, "whatsapp opt_out"); err != nil {
		return DataRightsResult{}, err
	}
	return DataRightsResult{
		Handled: true,
		Kind:    router.DataRightOptOut,
		Reply:   router.ReplyLey1581OptOut,
	}, nil
}

type dataCounts struct {
	Identities    int
	Conversations int
	Messages      int
	Memories      int
	Files         int
	Payments      int
	Tasks         int
	Records       int
}

func summarizeExport(exp SubjectExport) dataCounts {
	var c dataCounts
	if sec, ok := exp.Sections["contact"].(map[string][]map[string]any); ok {
		c.Identities = len(sec["identities"])
		c.Records = len(sec["approvals"]) + len(sec["decisions"])
	}
	if sec, ok := exp.Sections["conversations"].(map[string]any); ok {
		if convs, ok := sec["conversations"].([]map[string]any); ok {
			c.Conversations = len(convs)
		}
		if msgs, ok := sec["messages"].([]map[string]any); ok {
			c.Messages = len(msgs)
		}
	}
	if items, ok := exp.Sections["memory"].([]memory.Item); ok {
		c.Memories = len(items)
	}
	if sec, ok := exp.Sections["files"].(map[string]any); ok {
		if files, ok := sec["inbound_files"].([]string); ok {
			c.Files = len(files)
		}
	}
	if pays, ok := exp.Sections["payments"].([]map[string]any); ok {
		c.Payments = len(pays)
	}
	if sec, ok := exp.Sections["core_tables"].(map[string]any); ok {
		for _, k := range []string{"jobs", "proactive_sends", "support_requests"} {
			if rows, ok := sec[k].([]map[string]any); ok {
				c.Tasks += len(rows)
			}
		}
	}
	return c
}

func formatAccessReply(c dataCounts) string {
	return fmt.Sprintf(
		"Resumen de los datos registrados para esta cuenta (solo categorías y cantidades):\n"+
			"- Identidades vinculadas: %d\n"+
			"- Conversaciones: %d\n"+
			"- Mensajes: %d\n"+
			"- Memorias: %d\n"+
			"- Archivos recibidos: %d\n"+
			"- Pagos registrados: %d\n"+
			"- Solicitudes y tareas: %d\n"+
			"- Aprobaciones y registros: %d\n\n"+
			"La exportación completa la entrega directamente el negocio. Se registró la solicitud para el equipo operador.",
		c.Identities, c.Conversations, c.Messages, c.Memories, c.Files, c.Payments, c.Tasks, c.Records,
	)
}

func (h *DataRightsHandler) createSupportRequest(ctx context.Context, tenant core.TenantID, profile core.ProfileID, principal core.PrincipalID, text string) (string, error) {
	if h.engineDB == nil {
		return "", nil
	}
	reqID := rand.Text()
	_, err := h.engineDB.ExecContext(ctx, `INSERT INTO support_requests
		(id, tenant_id, profile_id, principal_id, kind, text, status, created_at)
		VALUES (?, ?, ?, ?, 'other', ?, 'open', ?)`,
		reqID, string(tenant), string(profile), string(principal), text, h.now().UTC().UnixMilli())
	if err != nil {
		return "", fmt.Errorf("assemble: ley1581 support request: %w", err)
	}
	return reqID, nil
}

func (h *DataRightsHandler) handleAccess(ctx context.Context, db *sql.DB, id core.Identity) (DataRightsResult, error) {
	exp, err := h.subjects.Export(ctx, id.Tenant, db, id.Principal)
	if err != nil {
		return DataRightsResult{}, fmt.Errorf("assemble: ley1581 access export: %w", err)
	}
	reply := formatAccessReply(summarizeExport(exp))
	const operatorNote = "Solicitud Ley 1581: acceso y exportación completa de datos solicitada por WhatsApp."
	reqID, err := h.createSupportRequest(ctx, id.Tenant, id.Profile, id.Principal, operatorNote)
	if err != nil {
		return DataRightsResult{}, err
	}
	notified := reqID != ""
	if h.notifyOperator != nil {
		if err := h.notifyOperator(ctx, operatorNote); err != nil {
			return DataRightsResult{}, fmt.Errorf("assemble: ley1581 notify operator: %w", err)
		}
		notified = true
	}
	if err := h.recordAudit(ctx, id, core.Allow, "whatsapp access"); err != nil {
		return DataRightsResult{}, err
	}
	return DataRightsResult{
		Handled:          true,
		Kind:             router.DataRightAccess,
		Reply:            reply,
		OperatorNotified: notified,
		SupportRequestID: reqID,
	}, nil
}

func (h *DataRightsHandler) handleDeleteRequest(ctx context.Context, db *sql.DB, id core.Identity, msg core.InboundMessage) (DataRightsResult, error) {
	pending := deletePending{
		Tenant:    id.Tenant,
		Principal: id.Principal,
		Channel:   msg.Channel,
		Account:   msg.Account,
		ChatID:    msg.ChatID,
		ExpiresAt: h.now().Add(h.confirmWindow).UnixMilli(),
	}
	raw, err := json.Marshal(pending)
	if err != nil {
		return DataRightsResult{}, fmt.Errorf("assemble: ley1581 marshal pending: %w", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO agent_state (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, deleteConfirmKey(id.Principal), string(raw)); err != nil {
		return DataRightsResult{}, fmt.Errorf("assemble: ley1581 store pending: %w", err)
	}
	if err := h.recordAudit(ctx, id, core.Allow, "whatsapp delete_requested"); err != nil {
		return DataRightsResult{}, err
	}
	return DataRightsResult{
		Handled: true,
		Kind:    router.DataRightDelete,
		Reply:   router.ReplyLey1581DeletePrompt,
	}, nil
}

// replayDeleteDone answers a confirmation that arrives after its erasure
// already completed from the same chat, within the confirmation window.
func (h *DataRightsHandler) replayDeleteDone(ctx context.Context, db *sql.DB, id core.Identity, msg core.InboundMessage) (DataRightsResult, error) {
	nowMs := h.now().UnixMilli()
	_, _ = db.ExecContext(ctx, `DELETE FROM agent_state WHERE key LIKE ? AND CAST(value AS INTEGER) <= ?`,
		ley1581DeleteDonePrefix+"%", nowMs)
	var raw string
	err := db.QueryRowContext(ctx, `SELECT value FROM agent_state WHERE key = ?`, deleteDoneKey(id.Tenant, msg)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		// No pending deletion for this principal: do not hijack normal chat.
		return DataRightsResult{}, nil
	}
	if err != nil {
		return DataRightsResult{}, fmt.Errorf("assemble: ley1581 load done marker: %w", err)
	}
	if exp, perr := strconv.ParseInt(raw, 10, 64); perr != nil || exp <= nowMs {
		return DataRightsResult{}, nil
	}
	if err := h.recordAudit(ctx, id, core.Allow, "whatsapp delete_done_replayed"); err != nil {
		return DataRightsResult{}, err
	}
	return DataRightsResult{Handled: true, Kind: router.DataRightDeleteConfirm, Reply: router.ReplyLey1581DeleteDone}, nil
}

func (h *DataRightsHandler) handleDeleteConfirm(ctx context.Context, db *sql.DB, id core.Identity, msg core.InboundMessage) (DataRightsResult, error) {
	key := deleteConfirmKey(id.Principal)
	var raw string
	err := db.QueryRowContext(ctx, `SELECT value FROM agent_state WHERE key = ?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		// A retry after a completed erasure (the reply send failed) must get the
		// done reply again instead of reaching the model as plain text.
		return h.replayDeleteDone(ctx, db, id, msg)
	}
	if err != nil {
		return DataRightsResult{}, fmt.Errorf("assemble: ley1581 load pending: %w", err)
	}
	var pending deletePending
	if err := json.Unmarshal([]byte(raw), &pending); err != nil {
		_, _ = db.ExecContext(ctx, `DELETE FROM agent_state WHERE key = ?`, key)
		return DataRightsResult{}, fmt.Errorf("assemble: ley1581 decode pending: %w", err)
	}

	if h.now().UnixMilli() >= pending.ExpiresAt {
		_, _ = db.ExecContext(ctx, `DELETE FROM agent_state WHERE key = ?`, key)
		if err := h.recordAudit(ctx, id, core.Deny, "whatsapp delete_confirm expired"); err != nil {
			return DataRightsResult{}, err
		}
		return DataRightsResult{
			Handled: true,
			Kind:    router.DataRightDeleteConfirm,
			Reply:   router.ReplyLey1581DeleteExpired,
		}, nil
	}

	if !matchesDeleteBinding(pending, id, msg) {
		if err := h.recordAudit(ctx, id, core.Deny, "whatsapp delete_confirm origin_mismatch"); err != nil {
			return DataRightsResult{}, err
		}
		return DataRightsResult{
			Handled: true,
			Kind:    router.DataRightDeleteConfirm,
			Reply:   router.ReplyLey1581DeleteWrongChat,
		}, nil
	}

	// Check active handoffs and pending payments before erasure so the operator
	// can be notified without blocking erasure or retaining personal data.
	var activeHandoffs, pendingPayments int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM handoffs h
		JOIN conversations c ON c.id = h.conversation_id
		WHERE c.principal_id = ?`, string(id.Principal)).Scan(&activeHandoffs); err != nil {
		return DataRightsResult{}, fmt.Errorf("assemble: ley1581 check handoffs: %w", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM payment_reviews
		WHERE principal_id = ? AND status = 'pending'`, string(id.Principal)).Scan(&pendingPayments); err != nil {
		return DataRightsResult{}, fmt.Errorf("assemble: ley1581 check payments: %w", err)
	}

	// Record audit BEFORE Erase so audit.Log pseudonymizes the principal with its
	// audit_hmac_salt, which Erase then deletes to unlink the row cleanly.
	if err := h.recordAudit(ctx, id, core.Allow, "whatsapp delete_confirmed"); err != nil {
		return DataRightsResult{}, err
	}

	err = h.subjects.Erase(ctx, id.Tenant, db, id.Principal)
	if errors.Is(err, ErrSubjectNotFound) {
		// No contacts row: nothing may be left, but erase what exists and ledger it.
		err = h.subjects.EraseResidual(ctx, id.Tenant, db, id.Principal)
	}
	if err != nil {
		_ = h.recordAudit(ctx, id, core.Deny, "whatsapp delete_failed")
		return DataRightsResult{}, fmt.Errorf("assemble: ley1581 erase: %w", err)
	}
	_, _ = db.ExecContext(ctx, `DELETE FROM agent_state WHERE key = ?`, key)
	if _, err := db.ExecContext(ctx, `INSERT INTO agent_state (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		deleteDoneKey(id.Tenant, msg), strconv.FormatInt(h.now().Add(h.confirmWindow).UnixMilli(), 10)); err != nil {
		return DataRightsResult{}, fmt.Errorf("assemble: ley1581 store done marker: %w", err)
	}

	var notified bool
	var reqID string
	if activeHandoffs > 0 || pendingPayments > 0 {
		var details []string
		if activeHandoffs > 0 {
			details = append(details, fmt.Sprintf("atención humana activa (%d)", activeHandoffs))
		}
		if pendingPayments > 0 {
			details = append(details, fmt.Sprintf("pagos pendientes (%d)", pendingPayments))
		}
		note := fmt.Sprintf("Eliminación Ley 1581 completada por WhatsApp para un contacto con %s.", strings.Join(details, " y "))
		// Empty principal_id so no personal identifier of the erased contact is retained.
		if reqID, err = h.createSupportRequest(ctx, id.Tenant, id.Profile, "", note); err != nil {
			return DataRightsResult{}, err
		}
		notified = reqID != ""
		if h.notifyOperator != nil {
			if err := h.notifyOperator(ctx, note); err != nil {
				return DataRightsResult{}, fmt.Errorf("assemble: ley1581 notify operator after erase: %w", err)
			}
			notified = true
		}
	}

	return DataRightsResult{
		Handled:          true,
		Kind:             router.DataRightDeleteConfirm,
		Reply:            router.ReplyLey1581DeleteDone,
		OperatorNotified: notified,
		SupportRequestID: reqID,
	}, nil
}
