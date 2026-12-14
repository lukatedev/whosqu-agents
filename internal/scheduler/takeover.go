package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/rag"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// MaxTakeoverDrafts caps the number of knowledge draft proposals created from
// a single released handoff window.
const MaxTakeoverDrafts = 3

const takeoverAuditStage = "takeover_learning"

// TakeoverLearningPayload identifies the conversation and time window of a
// released human handoff.
type TakeoverLearningPayload struct {
	Conversation core.ConversationID `json:"conversation"`
	StartedAt    int64               `json:"started_at"`
	ReleasedAt   int64               `json:"released_at"`
}

// TakeoverLearningConfig configures the KindTakeoverLearning scheduler handler.
type TakeoverLearningConfig struct {
	DB     *sql.DB
	Tenant core.TenantID
	Audit  audit.Logger // optional; records ids-only audit rows when set
	Events *bus.Events  // optional; publishes bus.KnowledgeProposal (ids only) when set
	Now    func() time.Time
}

// EnqueueTakeoverLearningTx inserts a tainted, one-shot KindTakeoverLearning
// job inside tx. It is idempotent per (conversation, startedAt).
func EnqueueTakeoverLearningTx(ctx context.Context, tx *sql.Tx, conv core.ConversationID, profile core.ProfileID, startedAt, releasedAt int64) error {
	if tx == nil || conv == "" || startedAt <= 0 || releasedAt < startedAt {
		return fmt.Errorf("%w: takeover learning enqueue", ErrInvalid)
	}
	data, err := json.Marshal(TakeoverLearningPayload{
		Conversation: conv,
		StartedAt:    startedAt,
		ReleasedAt:   releasedAt,
	})
	if err != nil {
		return fmt.Errorf("scheduler: takeover payload: %w", err)
	}
	env, err := json.Marshal(payload{
		Trust:        core.TrustUntrusted,
		ProfileKind:  "",
		Conversation: conv,
		Tainted:      true,
		Data:         data,
	})
	if err != nil {
		return fmt.Errorf("scheduler: takeover envelope: %w", err)
	}
	jobID := fmt.Sprintf("takeover:%s:%d", conv, startedAt)
	_, err = tx.ExecContext(ctx, `INSERT INTO jobs (id, kind, profile_id, contact_id, payload_json, cron, timezone, next_run_at, created_at)
		VALUES (?, ?, ?, NULL, ?, '', 'UTC', ?, ?)
		ON CONFLICT (id) DO NOTHING`,
		jobID, KindTakeoverLearning, string(profile), string(env), releasedAt, releasedAt)
	if err != nil {
		return fmt.Errorf("scheduler: enqueue takeover learning: %w", err)
	}
	return nil
}

// TakeoverLearningHandler returns a scheduler Handler for KindTakeoverLearning.
// It deterministically pairs customer messages with human operator replies from
// the handoff window, strips PII, and stores at most MaxTakeoverDrafts untrusted
// knowledge drafts (never published automatically).
func TakeoverLearningHandler(cfg TakeoverLearningConfig) (Handler, error) {
	if cfg.DB == nil || !core.ValidTenantID(cfg.Tenant) {
		return nil, errors.New("scheduler: takeover_learning requires database and valid tenant")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return func(ctx context.Context, id core.Identity, job Job) error {
		if id.Tenant != cfg.Tenant {
			return fmt.Errorf("%w: tenant mismatch", core.ErrInvalidIdentity)
		}
		var p TakeoverLearningPayload
		if err := json.Unmarshal(job.Payload, &p); err != nil || p.Conversation == "" || p.StartedAt <= 0 || p.ReleasedAt < p.StartedAt {
			return fmt.Errorf("%w: invalid takeover learning payload", ErrPermanent)
		}

		var profileID string
		var resetSeq int64
		err := cfg.DB.QueryRowContext(ctx, `SELECT profile_id, reset_seq FROM conversations WHERE id = ?`, string(p.Conversation)).
			Scan(&profileID, &resetSeq)
		if errors.Is(err, sql.ErrNoRows) {
			// Conversation was deleted or erased (e.g. Ley 1581): nothing to learn.
			return nil
		}
		if err != nil {
			return fmt.Errorf("scheduler: takeover conversation: %w", err)
		}

		pairs, err := extractTakeoverPairs(ctx, cfg.DB, p.Conversation, resetSeq, p.StartedAt, p.ReleasedAt)
		if err != nil {
			return err
		}

		for i, pair := range pairs {
			docID, created, err := rag.CreateTakeoverDraft(ctx, cfg.DB, cfg.Now, rag.TakeoverDraft{
				Question:       pair.question,
				Answer:         pair.answer,
				ConversationID: p.Conversation,
				ProfileID:      core.ProfileID(profileID),
				HandoffStarted: p.StartedAt,
			}, i+1)
			if err != nil {
				return fmt.Errorf("scheduler: takeover draft: %w", err)
			}
			if !created {
				continue
			}
			if cfg.Events != nil {
				cfg.Events.Publish(bus.Event{
					Kind:         bus.KnowledgeProposal,
					Identity:     core.Identity{Tenant: cfg.Tenant, Profile: core.ProfileID(profileID)},
					Conversation: string(p.Conversation),
					Reason:       rag.SourceTakeover,
					Ref:          docID,
				})
			}
			if cfg.Audit != nil {
				_ = cfg.Audit.Record(ctx, audit.Event{
					Identity: core.Identity{
						Tenant:       cfg.Tenant,
						Profile:      core.ProfileID(profileID),
						Principal:    id.Principal,
						Trust:        core.TrustUntrusted,
						Origin:       core.OriginJob,
						Conversation: p.Conversation,
						Turn:         id.Turn,
					},
					Stage:    takeoverAuditStage,
					Decision: core.Allow,
					Reason:   "knowledge draft proposal created: " + docID,
				})
			}
		}
		return nil
	}, nil
}

type qaPair struct {
	question string
	answer   string
}

func extractTakeoverPairs(ctx context.Context, db *sql.DB, conv core.ConversationID, resetSeq, startedAt, releasedAt int64) ([]qaPair, error) {
	// Seed pendingQuestion with the latest message immediately before the handoff
	// window ONLY if it was an unanswered user message (e.g. the question that
	// triggered an escalation or manual operator takeover).
	var pendingQuestion string
	var prevRole, prevParts string
	err := db.QueryRowContext(ctx, `SELECT role, parts_json FROM messages
		WHERE conversation_id = ? AND seq > ? AND created_at < ?
		ORDER BY seq DESC LIMIT 1`, string(conv), resetSeq, startedAt).Scan(&prevRole, &prevParts)
	if err == nil && prevRole == string(core.RoleUser) {
		pendingQuestion = extractMessageText(prevParts)
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("scheduler: takeover prev message: %w", err)
	}

	rows, err := db.QueryContext(ctx, `SELECT m.id, m.role, m.parts_json, IFNULL(t.error, '')
		FROM messages m
		LEFT JOIN turns t ON t.id = m.turn_id
		WHERE m.conversation_id = ? AND m.seq > ? AND m.created_at >= ? AND m.created_at <= ?
		ORDER BY m.seq ASC`, string(conv), resetSeq, startedAt, releasedAt)
	if err != nil {
		return nil, fmt.Errorf("scheduler: takeover messages: %w", err)
	}
	defer rows.Close()

	var pairs []qaPair
	for rows.Next() {
		var msgID, role, partsJSON, turnErr string
		if err := rows.Scan(&msgID, &role, &partsJSON, &turnErr); err != nil {
			return nil, fmt.Errorf("scheduler: takeover scan: %w", err)
		}
		text := extractMessageText(partsJSON)
		if text == "" {
			continue
		}
		switch {
		case role == string(core.RoleUser):
			pendingQuestion = text
		case isOperatorReply(msgID, role, turnErr):
			if pendingQuestion == "" {
				continue
			}
			q := RedactTakeoverPII(pendingQuestion)
			a := RedactTakeoverPII(text)
			pendingQuestion = ""
			if q == "" || a == "" {
				continue
			}
			pairs = append(pairs, qaPair{question: q, answer: a})
			if len(pairs) >= MaxTakeoverDrafts {
				return pairs, nil
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("scheduler: takeover rows: %w", err)
	}
	return pairs, nil
}

// isOperatorReply reports whether a transcript row is a human operator reply
// recorded during a handoff (via handoff.Reply or handoff.RecordHumanMessage),
// excluding bot-generated assistant replies.
func isOperatorReply(msgID, role, turnErr string) bool {
	if role != string(core.RoleAssistant) || turnErr != "handoff" {
		return false
	}
	return strings.HasPrefix(msgID, "handoff:") || strings.HasPrefix(msgID, "echo:")
}

func extractMessageText(partsJSON string) string {
	var parts []core.Part
	if err := json.Unmarshal([]byte(partsJSON), &parts); err != nil {
		return ""
	}
	var out []string
	for _, p := range parts {
		if t := strings.TrimSpace(p.Text); t != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, "\n")
}

var (
	takeoverDocIDPattern = regexp.MustCompile(`(?i)\b(?:c\.?\s*c\.?|t\.?\s*i\.?|c\.?\s*e\.?|nit|dni|rut|ruc|curp|rfc|ssn|c[eé]dula(?:\s+de\s+ciudadan[ií]a)?|documento(?:\s+de\s+identidad)?|pasaporte|passport|identificaci[oó]n)\s*(?:no\.?|n[úu]m(?:ero)?\.?|#|:)?\s*[A-Z0-9][A-Z0-9.\-]{4,20}\b`)
	takeoverLocalPhone   = regexp.MustCompile(`(?:\(\d{2,4}\)\s*|\b\d{3}[\s.-])\d{3}[\s.-]\d{4}\b`)
	takeoverAmount       = regexp.MustCompile(`(?:(?:US|CO|MX|AR|PE|CL)?\$\s*\d[\d.,]*(?:\s*(?:COP|USD|EUR|MXN|ARS|PEN|CLP|pesos|d[oó]lares|euros))?|\b(?:COP|USD|EUR|MXN|ARS|PEN|CLP)\s*\d[\d.,]*|\b\d[\d.,]+\s*(?:COP|USD|EUR|MXN|ARS|PEN|CLP|pesos|d[oó]lares|euros)\b)`)
	takeoverPersonCue    = regexp.MustCompile(`(?i)\b(?:mi|mis|tu|tus|su|sus|usted|ustedes|cliente|sr\.?|sra\.?|se[ñn]or(?:a)?|don|do[ñn]a|my|your|his|her|their|saldo|deuda|factura|pago|pag[oó]|pagaste|pagaron|debe|debes|reembolso|abono|transferencia|cobro|cobramos|pedido|orden|cuenta|balance|owe|owed|paid|invoice|refund|transfer|order)\b`)
	takeoverCard         = regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`)
	takeoverMobile       = regexp.MustCompile(`\b3\d{9}\b`)
	takeoverNIT          = regexp.MustCompile(`\b(?:\d{6,10}|\d{1,3}(?:\.\d{3}){2,3})-\d\b`)
	takeoverBareID       = regexp.MustCompile(`\$?\s*\b\d{6,10}\b(?:\s*(?:COP|USD|EUR|MXN|ARS|PEN|CLP|pesos|d[oó]lares|euros)\b)?`)
	takeoverClauseSplit  = regexp.MustCompile(`([.!?;]\s+|\n+)`)
)

// RedactTakeoverPII strips secrets, emails, phone numbers (including bare
// 10-digit mobiles), card numbers, document IDs (cue-prefixed or bare 6-10
// digit runs, NITs with check digit), and amounts linked to a person from
// takeover draft text, reusing audit.Redact. General prices without a person
// cue are kept on purpose: they are business knowledge.
func RedactTakeoverPII(s string) string {
	s = strings.ToValidUTF8(s, "?")
	s = takeoverDocIDPattern.ReplaceAllString(s, "[DOC_ID]")
	s = takeoverCard.ReplaceAllString(s, "[CARD]")
	s = takeoverNIT.ReplaceAllString(s, "[DOC_ID]")
	s = takeoverMobile.ReplaceAllString(s, "[NUMBER]")
	// A bare 6-10 digit run is treated as a cedula or NIT unless it is clearly
	// a price (leading $ or trailing currency word); prices stay for the
	// person-cue rule below.
	s = takeoverBareID.ReplaceAllStringFunc(s, func(m string) string {
		if strings.Contains(m, "$") || strings.ContainsAny(m, "abcdefghijklmnopqrstuvwxyzóABCDEFGHIJKLMNOPQRSTUVWXYZ") {
			return m
		}
		return "[DOC_ID]"
	})
	s = redactPersonAmounts(s)
	s = takeoverLocalPhone.ReplaceAllString(s, "[NUMBER]")
	s = audit.Redact(s)
	return strings.TrimSpace(s)
}

func redactPersonAmounts(s string) string {
	idxs := takeoverClauseSplit.FindAllStringIndex(s, -1)
	if len(idxs) == 0 {
		if takeoverPersonCue.MatchString(s) {
			return takeoverAmount.ReplaceAllString(s, "[AMOUNT]")
		}
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	start := 0
	for _, span := range idxs {
		clause := s[start:span[0]]
		if takeoverPersonCue.MatchString(clause) {
			clause = takeoverAmount.ReplaceAllString(clause, "[AMOUNT]")
		}
		b.WriteString(clause)
		b.WriteString(s[span[0]:span[1]])
		start = span[1]
	}
	tail := s[start:]
	if takeoverPersonCue.MatchString(tail) {
		tail = takeoverAmount.ReplaceAllString(tail, "[AMOUNT]")
	}
	b.WriteString(tail)
	return b.String()
}
