package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Mode says when conversations are consolidated.
type Mode string

const (
	ModeIdle     Mode = "idle"     // some minutes after the last message
	ModeSchedule Mode = "schedule" // at fixed times
	ModeOff      Mode = "off"
)

// IdleDelay is the silence after which an idle-mode conversation is consolidated.
const IdleDelay = 5 * time.Minute

const (
	defaultTokenCap = 100_000
	maxMessages     = 200
	maxInput        = 40_000 // characters sent in one batch
	maxExisting     = 20
	maxOps          = 20
)

// ErrTokenCap means the daily consolidation budget is used up; the messages stay
// pending.
var ErrTokenCap = errors.New("memory: daily consolidation token cap reached")

// ErrQuotaFull means the plan's memory quota is full: new memory was extracted but
// cannot be stored. Consolidation backs off instead of repeating the paid
// extraction on every trigger; the messages stay pending.
var ErrQuotaFull = errors.New("memory: plan memory quota reached")

// quotaBackoff is how long consolidation waits after the quota refused a write.
const quotaBackoff = time.Hour

// Extractor is the part of the brain that suggests memory operations.
type Extractor interface {
	Extract(ctx context.Context, req brainclient.ExtractRequest) (brainclient.ExtractResponse, error)
}

// ConsolidatorConfig configures consolidation of one agent.
type ConsolidatorConfig struct {
	Store     *DB
	Extractor Extractor
	Mode      Mode  // empty means ModeIdle
	TokenCap  int64 // per day; zero means 100000, negative unlimited
	Location  *time.Location
}

// Batch implements Consolidator.
type Batch struct {
	cfg         ConsolidatorConfig
	mu          sync.Mutex
	deferredDay string
	quotaUntil  time.Time // no extraction before this instant after a quota refusal
}

var _ Consolidator = (*Batch)(nil)

// NewConsolidator returns the consolidator of an agent.
func NewConsolidator(c ConsolidatorConfig) (*Batch, error) {
	if c.Store == nil || c.Extractor == nil {
		return nil, errors.New("memory: store and extractor are required")
	}
	switch c.Mode {
	case "":
		c.Mode = ModeIdle
	case ModeIdle, ModeSchedule, ModeOff:
	default:
		return nil, errors.New("memory: unknown consolidation mode")
	}
	if c.TokenCap == 0 {
		c.TokenCap = defaultTokenCap
	}
	if c.Location == nil {
		c.Location = time.UTC
	}
	return &Batch{cfg: c}, nil
}

// Mode returns the configured mode.
func (b *Batch) Mode() Mode { return b.cfg.Mode }

type slice struct {
	messages []core.Message
	trust    core.Trust // lowest of what is sent
	contacts map[string]bool
	from, to int64 // sequence consumed
	chars    int
}

// pending collects the trusted text after the cursor, stopping at a turn that is
// still running.
func (b *Batch) pending(ctx context.Context, id core.Identity) (slice, error) {
	db := b.cfg.Store.cfg.DB
	out := slice{trust: core.TrustSystem, contacts: map[string]bool{}}
	err := db.QueryRowContext(ctx, `SELECT consolidated_seq FROM conversations
		WHERE id = ? AND profile_id = ? AND (group_id <> '' OR principal_id = ? OR ?)`,
		id.Conversation, id.Profile, id.Principal, owner(id)).Scan(&out.from)
	if errors.Is(err, sql.ErrNoRows) {
		return out, ErrNotFound
	}
	if err != nil {
		return out, fmt.Errorf("memory: consolidate: %w", err)
	}
	out.to = out.from
	rows, err := db.QueryContext(ctx, `SELECT m.seq, m.role, m.parts_json, m.tainted, IFNULL(m.contact_id, ''),
			IFNULL(t.state IN ('running', 'waiting_approval'), 0)
		FROM messages m LEFT JOIN turns t ON t.id = m.turn_id
		WHERE m.conversation_id = ? AND m.seq > ? ORDER BY m.seq LIMIT ?`, string(id.Conversation), out.from, maxMessages)
	if err != nil {
		return out, fmt.Errorf("memory: consolidate: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var seq int64
		var role core.Role
		var parts, contact string
		var tainted, open bool
		if err := rows.Scan(&seq, &role, &parts, &tainted, &contact, &open); err != nil {
			return out, fmt.Errorf("memory: consolidate: %w", err)
		}
		if open || out.chars >= maxInput {
			break
		}
		out.to = seq
		// Tool results and anything derived from untrusted content are left out.
		if role == core.RoleTool || tainted {
			continue
		}
		var all []core.Part
		if err := json.Unmarshal([]byte(parts), &all); err != nil {
			return out, fmt.Errorf("memory: consolidate: %w", err)
		}
		m := core.Message{Role: role}
		for _, p := range all {
			if p.Text == "" || p.Trust == core.TrustUntrusted {
				continue
			}
			text := truncate(p.Text, min(maxInput-out.chars, maxInput/4))
			if text == "" {
				break
			}
			p.Trust = min(p.Trust, core.ProfileMaxTrust(id.ProfileKind))
			m.Parts = append(m.Parts, core.Part{Text: text, Trust: p.Trust})
			out.chars += len(text)
			out.trust = min(out.trust, p.Trust)
			if role == core.RoleUser {
				out.contacts[contact] = true
			}
		}
		if len(m.Parts) > 0 {
			out.messages = append(out.messages, m)
		}
	}
	return out, rows.Err()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}

// Consolidate implements Consolidator. Below owner trust the results are about
// the one contact who spoke, private, and visible to nobody else; guests of a
// public group are not consolidated at all.
func (b *Batch) Consolidate(ctx context.Context, id core.Identity) error {
	s := b.cfg.Store
	if b.cfg.Mode == ModeOff {
		return nil
	}
	if err := s.check(id); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for {
		batch, err := b.pending(ctx, id)
		if err != nil || batch.to == batch.from {
			return err
		}
		if err := b.consolidateBatch(ctx, id, batch); err != nil {
			return err
		}
	}
}

func (b *Batch) consolidateBatch(ctx context.Context, id core.Identity, batch slice) error {
	s := b.cfg.Store
	advance := func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "UPDATE conversations SET consolidated_seq = ? WHERE id = ? AND consolidated_seq = ?",
			batch.to, string(id.Conversation), batch.from)
		if err != nil {
			return fmt.Errorf("memory: consolidate: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("%w: consolidated by another run", ErrConflict)
		}
		return nil
	}
	skip := func() error {
		return s.tx(ctx, id, func(tx *sql.Tx) ([]record, error) { return nil, advance(tx) })
	}
	if len(batch.contacts) == 0 { // nothing a person said
		return skip()
	}
	actor := id
	actor.Trust, actor.Turn = min(batch.trust, id.EffectiveTrust()), ""
	if actor.Trust == core.TrustUntrusted {
		return skip()
	}
	from := origin{owner: id.Profile, provenance: actor.Trust}
	if actor.Trust < core.TrustOwner {
		single := ""
		if len(batch.contacts) == 1 {
			for c := range batch.contacts {
				single = c
			}
		}
		if single == "" {
			return skip()
		}
		from.contact, actor.Principal = core.PrincipalID(single), core.PrincipalID(single)
	}
	if s.cfg.Now().Before(b.quotaUntil) {
		return ErrQuotaFull
	}
	if b.cfg.TokenCap > 0 {
		day := s.cfg.Now().In(b.cfg.Location).Format(time.DateOnly)
		if b.deferredDay == day {
			return ErrTokenCap
		}
		var used int64
		err := s.cfg.DB.QueryRowContext(ctx, `SELECT IFNULL(SUM(input_tokens + output_tokens + thinking_tokens), 0) FROM usage
			WHERE purpose = 'consolidation' AND day = ?`, day).Scan(&used)
		if err != nil {
			return fmt.Errorf("memory: consolidate: %w", err)
		}
		if used+int64(batch.chars/3)+1000 > b.cfg.TokenCap {
			b.deferredDay = day
			return ErrTokenCap
		}
	}
	existing, err := b.existing(ctx, id.Profile, from.contact)
	if err != nil {
		return err
	}
	resp, err := b.cfg.Extractor.Extract(ctx, brainclient.ExtractRequest{
		Call: brainclient.Call{Identity: actor}, Messages: batch.messages, Existing: existing,
	})
	if err != nil {
		return fmt.Errorf("memory: extract: %w", err)
	}
	known := map[string]bool{}
	for _, e := range existing {
		known[e.TargetID] = true
	}
	err = s.tx(ctx, id, func(tx *sql.Tx) ([]record, error) {
		var changed []record
		// The brain output is untrusted input: scope, owner and provenance are
		// fixed here and only the offered targets can change.
		for _, op := range resp.Ops[:min(len(resp.Ops), maxOps)] {
			op = brainclient.MemoryOp{Action: op.Action, TargetID: op.TargetID, Title: op.Title, Content: op.Content,
				Tags: op.Tags, Scope: brainclient.ScopePrivate, SourceRef: "conversation:" + string(id.Conversation)}
			var target *record
			if op.Action != brainclient.MemoryAdd {
				if !known[op.TargetID] {
					continue
				}
				r, err := s.own(ctx, tx, actor, op.TargetID)
				if errors.Is(err, ErrNotFound) {
					continue
				}
				if err != nil {
					return nil, err
				}
				if r.Layer != Semantic || r.ValidTo != nil || r.Contact == nil && from.contact != "" ||
					r.Contact != nil && *r.Contact != string(from.contact) {
					continue
				}
				// A change keeps the scope the item already had.
				target, op.Scope = &r, ""
			} else {
				op.TargetID = ""
			}
			_, r, err := s.apply(ctx, tx, actor, from, op, target, "consolidation")
			if errors.Is(err, ErrInvalid) {
				continue
			}
			if err != nil {
				return nil, err
			}
			changed = append(changed, r)
		}
		if text := strings.TrimSpace(resp.Episode); text != "" {
			_, r, err := s.episode(ctx, tx, actor, from,
				Episode{Summary: truncate(text, maxContent/2), SourceRef: "conversation:" + string(id.Conversation)}, "consolidation")
			if err != nil {
				return nil, err
			}
			changed = append(changed, r)
		}
		return changed, advance(tx)
	})
	if errors.Is(err, core.ErrQuotaExceeded) {
		// The transaction rolled back and the cursor did not move: do not pay for
		// the same extraction again until the quota may have changed.
		b.quotaUntil = s.cfg.Now().Add(quotaBackoff)
		return fmt.Errorf("%w: %w", ErrQuotaFull, err)
	}
	return err
}

// existing offers the memories a batch may update: current, trusted, owned by the
// profile and about the same contact (or about nobody, for an owner).
func (b *Batch) existing(ctx context.Context, profile core.ProfileID, contact core.PrincipalID) ([]brainclient.MemoryOp, error) {
	s := b.cfg.Store
	ids, err := column(ctx, s.cfg.DB, `SELECT id FROM memories WHERE owner_profile = ? AND IFNULL(contact_id, '') = ?
		AND valid_to IS NULL AND provenance != 'untrusted' ORDER BY updated_at DESC, seq DESC LIMIT ?`,
		string(profile), string(contact), maxExisting)
	if err != nil {
		return nil, err
	}
	out := []brainclient.MemoryOp{}
	for _, i := range ids {
		r, err := read(ctx, s.cfg.DB, tables[0], "t.owner_profile = ? AND IFNULL(t.contact_id, '') = ? AND t.valid_to IS NULL AND t.provenance != 'untrusted'", []any{profile, contact, i})
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, brainclient.MemoryOp{Action: brainclient.MemoryAdd, TargetID: r.ID, Title: r.Title, Content: r.Content,
			Tags: splitTags(r.Tags), Scope: brainclient.Scope(r.Scope), Provenance: parseTrust(r.Provenance)})
	}
	return out, nil
}

// ConsolidatePending consolidates every conversation with new messages; it is the
// job of schedule mode.
func (b *Batch) ConsolidatePending(ctx context.Context) error {
	if b.cfg.Mode == ModeOff {
		return nil
	}
	s := b.cfg.Store
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT c.id, c.profile_id, c.principal_id FROM conversations c
		WHERE EXISTS (SELECT 1 FROM messages m WHERE m.conversation_id = c.id AND m.seq > c.consolidated_seq)
		ORDER BY c.last_activity_at`)
	if err != nil {
		return fmt.Errorf("memory: consolidate: %w", err)
	}
	defer rows.Close()
	var ids []core.Identity
	for rows.Next() {
		var conversation core.ConversationID
		var profile core.ProfileID
		var principal core.PrincipalID
		if err := rows.Scan(&conversation, &profile, &principal); err != nil {
			rows.Close()
			return fmt.Errorf("memory: consolidate: %w", err)
		}
		p, ok := s.cfg.Profiles[profile]
		if !ok {
			continue
		}
		if principal == "" {
			principal = "job:consolidation"
		}
		id, err := core.NewIdentity(s.cfg.Tenant, p, principal, core.ProfileMaxTrust(p.Kind), core.OriginJob, conversation, "")
		if err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("memory: consolidate: %w", err)
	}
	var failed []error
	for _, id := range ids {
		if s.check(id) != nil {
			continue // the profile was removed
		}
		err := b.Consolidate(ctx, id)
		if errors.Is(err, ErrTokenCap) || errors.Is(err, ErrQuotaFull) {
			return err
		}
		failed = append(failed, err)
	}
	return errors.Join(failed...)
}
