package contextmgr

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// ErrConversation means the conversation does not exist or does not belong to
// the caller's profile and principal.
var ErrConversation = errors.New("contextmgr: unknown or forbidden conversation")

// Block labels for retrieved content and summaries.
const (
	LabelMemory    = "MEMORY"
	LabelDoc       = "DOC"
	LabelUntrusted = "UNTRUSTED"
	labelSummary   = "SUMMARY"
)

var markers = regexp.MustCompile(`(?i)\[\s*(/?)\s*(MEMORY|DOC|UNTRUSTED|SUMMARY)\s*\]`)

// EscapeMarkers defuses [MEMORY], [DOC], [UNTRUSTED], and [SUMMARY] tags (and
// their closing forms) inside arbitrary text so neither retrieved blocks nor
// raw transcript messages can close a block or forge a trusted block.
func EscapeMarkers(text string) string {
	return markers.ReplaceAllString(text, "($1$2)")
}

// Label wraps text in a labelled block with any embedded markers defused.
func Label(label, text string) string {
	return "[" + label + "]\n" + EscapeMarkers(text) + "\n[/" + label + "]"
}

// Skill is the index entry of a skill; the body is loaded on demand.
type Skill struct{ Name, Description string }

// Static is the operator-written, cacheable part of the system prompt.
type Static struct {
	GlobalRules  string
	AgentRules   string
	Persona      string
	ProfileRules string
	Tone         string
	Skills       []Skill
	OutputRule   string
}

// Block is a piece of memory or retrieved content. Any block whose Trust taints
// the active identity is labelled UNTRUSTED regardless of Label.
type Block struct {
	Label string // LabelMemory or LabelDoc
	Text  string
	Trust core.Trust
}

// Source provides non-transcript prompt content filtered by the visibility of id.
type Source interface {
	Static(ctx context.Context, id core.Identity) (Static, error)
	Pinned(ctx context.Context, id core.Identity) ([]Block, error)
	Retrieve(ctx context.Context, id core.Identity, query string) ([]Block, error)
}

// Summarizer condenses previous summary and older messages into a new summary.
type Summarizer func(ctx context.Context, id core.Identity, previous string, msgs []core.Message, tainted bool) (summary, model string, err error)

// Quotas are token caps per block kind.
type Quotas struct {
	Pinned, Memory, Doc, Untrusted int
}

// Config configures the context manager of one tenant.
type Config struct {
	DB         *sql.DB
	Tenant     core.TenantID
	Source     Source
	Summarize  Summarizer
	OutputRule string
	Location   *time.Location
	IdleReset  time.Duration
	DailyReset bool
	ResetHour  int
	KeepTurns  int
	Quotas     Quotas
	Now        func() time.Time
	// Closed returns a one-line notice when the business is closed at now, or
	// "" when it is open. It is added to the per-turn system context.
	Closed func(now time.Time) string
	// Hint returns an optional one-line notice for this identity (for example
	// that a draft order is open), or "". It is engine-written text, never
	// customer content. Errors are not fatal: no hint is added.
	Hint func(ctx context.Context, id core.Identity) string
	// Language is the agent's BCP-47 reply language; empty keeps the default
	// behaviour. ReplyInCustomerLanguage makes the agent follow the customer.
	// Both come from validated agent.yaml.
	Language                string
	ReplyInCustomerLanguage bool
}

// LanguageInstruction returns the one system-prompt line for a language
// policy, or "" when none is configured. The tag is validated at config load.
func LanguageInstruction(tag string, followCustomer bool) string {
	switch {
	case followCustomer && tag != "":
		return "Reply in the customer's language; use " + tag + " when it is unclear."
	case followCustomer:
		return "Reply in the customer's language."
	case tag != "":
		return "Always reply in language " + tag + " (BCP-47)."
	}
	return ""
}

type manager struct {
	cfg      Config
	mu       sync.Mutex
	recalled map[string][]Block
	order    []string
}

const maxRecalled = 64

// EstimateTokens provides a conservative character-based token estimate for msg.
func EstimateTokens(m core.Message) int {
	chars := 4
	for _, p := range m.Parts {
		chars += len(p.Text)
		if p.ToolCall != nil {
			chars += len(p.ToolCall.Name) + len(p.ToolCall.Args) + 8
		}
		if p.ToolResult != nil {
			chars += len(p.ToolResult.Name) + len(p.ToolResult.Content) + 8
		}
		if p.Attachment != nil {
			chars += len(p.Attachment.Name) + len(p.Attachment.MIME) + 64
		}
	}
	return (chars + 2) / 3
}

func estimateStringTokens(s string) int {
	if s == "" {
		return 0
	}
	return (len(s) + 2) / 3
}

// New returns a Manager over the messages and compactions tables of tenant.
func New(c Config) (Manager, error) {
	if c.DB == nil || !core.ValidTenantID(c.Tenant) {
		return nil, fmt.Errorf("contextmgr: database and valid tenant are required: %w", core.ErrInvalidIdentity)
	}
	if c.Location == nil {
		c.Location = time.UTC
	}
	if c.KeepTurns <= 0 {
		c.KeepTurns = 4
	}
	def := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&c.Quotas.Pinned, 1000)
	def(&c.Quotas.Memory, 1500)
	def(&c.Quotas.Doc, 3000)
	def(&c.Quotas.Untrusted, 1500)
	if c.Now == nil {
		c.Now = time.Now
	}
	return &manager{cfg: c, recalled: map[string][]Block{}}, nil
}

func (m *manager) validateIdentity(id core.Identity) error {
	if !id.Valid() || id.Tenant != m.cfg.Tenant {
		return core.ErrInvalidIdentity
	}
	if id.Conversation == "" {
		return ErrConversation
	}
	return nil
}

// conversation verifies that id.Conversation belongs to id.Profile and, for
// direct chats with a recorded principal_id, to id.Principal.
func (m *manager) conversation(ctx context.Context, id core.Identity) (resetSeq int64, err error) {
	if err := m.validateIdentity(id); err != nil {
		return 0, err
	}
	var profile, principal, groupID string
	err = m.cfg.DB.QueryRowContext(ctx,
		"SELECT profile_id, principal_id, group_id, reset_seq FROM conversations WHERE id = ?",
		string(id.Conversation)).Scan(&profile, &principal, &groupID, &resetSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrConversation
	}
	if err != nil {
		return 0, fmt.Errorf("contextmgr: conversation: %w", err)
	}
	if profile != string(id.Profile) {
		return 0, ErrConversation
	}
	if groupID == "" && principal != "" && principal != string(id.Principal) {
		return 0, ErrConversation
	}
	return resetSeq, nil
}

// recall returns retrieved blocks for query in this turn, memoized by full
// identity including effective trust tier so a trust change never reuses cached
// retrieval results.
func (m *manager) recall(ctx context.Context, id core.Identity, query string) ([]Block, error) {
	if Trivial(query) {
		return nil, nil
	}
	key := strings.Join([]string{
		string(id.Tenant),
		string(id.Conversation),
		string(id.Turn),
		string(id.Profile),
		string(id.Principal),
		id.EffectiveTrust().String(),
		query,
	}, "\x00")
	m.mu.Lock()
	blocks, ok := m.recalled[key]
	m.mu.Unlock()
	if ok {
		return blocks, nil
	}
	blocks, err := m.cfg.Source.Retrieve(ctx, id, query)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.order) >= maxRecalled {
		delete(m.recalled, m.order[0])
		m.order = m.order[1:]
	}
	m.recalled[key] = blocks
	m.order = append(m.order, key)
	return blocks, nil
}

// Append implements Manager.
func (m *manager) Append(ctx context.Context, id core.Identity, msg core.Message, tainted bool) error {
	if id.Turn == "" {
		return errors.New("contextmgr: turn is required")
	}
	if _, err := m.conversation(ctx, id); err != nil {
		return err
	}
	if !msg.Role.Valid() {
		return errors.New("contextmgr: invalid message role")
	}
	parts, err := json.Marshal(msg.Parts)
	if err != nil {
		return fmt.Errorf("contextmgr: encode: %w", err)
	}
	isTainted := tainted || id.EffectiveTrust() == core.TrustUntrusted || taintsMessage(id, msg)
	_, err = m.cfg.DB.ExecContext(ctx, `
		INSERT INTO messages (id, conversation_id, turn_id, contact_id, role, parts_json, tainted, tokens, created_at)
		VALUES (?, ?, ?, (SELECT id FROM contacts WHERE id = ?), ?, ?, ?, ?, ?)`,
		rand.Text(), string(id.Conversation), string(id.Turn), string(id.Principal), string(msg.Role),
		string(parts), isTainted, EstimateTokens(msg), m.cfg.Now().UnixMilli())
	if err != nil {
		return fmt.Errorf("contextmgr: append: %w", err)
	}
	return nil
}

// TurnMessages implements Manager.
func (m *manager) TurnMessages(ctx context.Context, id core.Identity) ([]core.Message, error) {
	if _, err := m.conversation(ctx, id); err != nil {
		return nil, err
	}
	rows, err := m.rows(ctx, `conversation_id = ? AND turn_id = ?`, string(id.Conversation), string(id.Turn))
	if err != nil {
		return nil, err
	}
	out := make([]core.Message, len(rows))
	for i, r := range rows {
		out[i] = r.msg
	}
	return out, nil
}

type row struct {
	seq     int64
	turn    string
	msg     core.Message
	tainted bool
	at      time.Time
}

func (m *manager) rows(ctx context.Context, where string, args ...any) ([]row, error) {
	rs, err := m.cfg.DB.QueryContext(ctx,
		"SELECT seq, COALESCE(turn_id, ''), role, parts_json, tainted, created_at FROM messages WHERE "+where+" ORDER BY seq", args...)
	if err != nil {
		return nil, fmt.Errorf("contextmgr: messages: %w", err)
	}
	defer rs.Close()
	var out []row
	for rs.Next() {
		var r row
		var role, parts string
		var at int64
		if err := rs.Scan(&r.seq, &r.turn, &role, &parts, &r.tainted, &at); err != nil {
			return nil, fmt.Errorf("contextmgr: messages: %w", err)
		}
		r.msg.Role, r.at = core.Role(role), time.UnixMilli(at)
		if err := json.Unmarshal([]byte(parts), &r.msg.Parts); err != nil {
			return nil, fmt.Errorf("contextmgr: message %d: %w", r.seq, err)
		}
		out = append(out, r)
	}
	return out, rs.Err()
}

type summary struct {
	version int
	toSeq   int64
	text    string
	tainted bool
}

type turn struct {
	id      string
	rows    []row
	current bool
}

func (m *manager) history(ctx context.Context, id core.Identity) (summary, []turn, error) {
	var s summary
	resetSeq, err := m.conversation(ctx, id)
	if err != nil {
		return s, nil, err
	}
	err = m.cfg.DB.QueryRowContext(ctx, `SELECT version, to_seq, summary, tainted FROM compactions
		WHERE conversation_id = ? ORDER BY version DESC LIMIT 1`, string(id.Conversation)).
		Scan(&s.version, &s.toSeq, &s.text, &s.tainted)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return s, nil, fmt.Errorf("contextmgr: compaction: %w", err)
	}
	if s.toSeq <= resetSeq {
		s.text, s.tainted = "", false
	}
	rows, err := m.rows(ctx, "conversation_id = ? AND seq > ? AND (seq >= ? OR turn_id = ?)",
		string(id.Conversation), resetSeq, s.toSeq, string(id.Turn))
	if err != nil {
		return s, nil, err
	}

	var turns []turn
	index := map[string]int{}
	currentStart := int64(-1)
	for _, r := range rows {
		i, ok := index[r.turn]
		if !ok {
			i = len(turns)
			index[r.turn] = i
			current := r.turn == string(id.Turn) && r.turn != ""
			if current {
				currentStart = r.seq
			}
			turns = append(turns, turn{id: r.turn, current: current})
		}
		turns[i].rows = append(turns[i].rows, r)
	}
	if currentStart >= 0 {
		turns = turns[:index[string(id.Turn)]+1]
	}

	start := 0
	for i := 1; i < len(turns); i++ {
		prev := turns[i-1].rows[len(turns[i-1].rows)-1].at
		if m.resets(prev, turns[i].rows[0].at) {
			start = i
		}
	}
	if currentStart < 0 && len(turns) > 0 {
		last := turns[len(turns)-1].rows
		if m.resets(last[len(last)-1].at, m.cfg.Now()) {
			start = len(turns)
		}
	}
	turns = turns[start:]
	if start > 0 && (len(turns) == 0 || turns[0].rows[0].seq > s.toSeq) {
		s.text, s.tainted = "", false
	}
	var kept []turn
	for _, t := range turns {
		if t.current || t.rows[len(t.rows)-1].seq > s.toSeq {
			kept = append(kept, t)
		}
	}
	return s, kept, nil
}

func (m *manager) resets(prev, next time.Time) bool {
	if m.cfg.IdleReset > 0 && next.Sub(prev) >= m.cfg.IdleReset {
		return true
	}
	if !m.cfg.DailyReset {
		return false
	}
	day := func(t time.Time) string {
		l := t.In(m.cfg.Location)
		if l.Hour() < m.cfg.ResetHour {
			l = l.AddDate(0, 0, -1)
		}
		return l.Format(time.DateOnly)
	}
	return day(prev) != day(next)
}

// pairs returns the messages of a turn with every tool call followed by exactly
// one result per call, and with raw transcript markers escaped so user/tool
// messages cannot forge [MEMORY], [DOC], [UNTRUSTED], or [SUMMARY] blocks.
func pairs(id core.Identity, t turn) []core.Message {
	results := map[string]core.Part{}
	for _, r := range t.rows {
		for _, p := range r.msg.Parts {
			if p.ToolResult != nil {
				results[p.ToolResult.CallID] = p
			}
		}
	}
	var out []core.Message
	for _, r := range t.rows {
		if r.msg.Role == core.RoleTool {
			continue
		}
		out = append(out, escapeMessage(id, r.msg))
		answer := core.Message{Role: core.RoleTool}
		for _, p := range r.msg.Parts {
			if p.ToolCall == nil {
				continue
			}
			res, ok := results[p.ToolCall.ID]
			if !ok {
				res = core.Part{Trust: core.TrustSystem, ToolResult: &core.ToolResult{
					CallID: p.ToolCall.ID, Name: p.ToolCall.Name, IsError: true,
					Content: "no result recorded for this call", Trust: core.TrustSystem,
				}}
			}
			answer.Parts = append(answer.Parts, escapePart(id, res))
		}
		if len(answer.Parts) > 0 {
			out = append(out, answer)
		}
	}
	return out
}

func escapeMessage(id core.Identity, msg core.Message) core.Message {
	cp := core.Message{Role: msg.Role}
	if len(msg.Parts) > 0 {
		cp.Parts = make([]core.Part, len(msg.Parts))
		for i, p := range msg.Parts {
			cp.Parts[i] = escapePart(id, p)
		}
	}
	return cp
}

func escapePart(id core.Identity, p core.Part) core.Part {
	cp := p
	if p.Text != "" {
		cp.Text = EscapeMarkers(p.Text)
	}
	if p.ToolResult != nil {
		tr := *p.ToolResult
		content := tr.Content
		const openTag = "[" + LabelUntrusted + "]\n"
		const closeTag = "\n[/" + LabelUntrusted + "]"
		if strings.HasPrefix(content, openTag) && strings.HasSuffix(content, closeTag) && len(content) >= len(openTag)+len(closeTag) {
			inner := content[len(openTag) : len(content)-len(closeTag)]
			tr.Content = Label(LabelUntrusted, inner)
		} else if id.Taints(tr.Trust) {
			tr.Content = Label(LabelUntrusted, content)
		} else {
			tr.Content = EscapeMarkers(content)
		}
		cp.ToolResult = &tr
	}
	return cp
}

// taintsMessage reports whether any part in msg taints a turn running as id
// under the relative taint rule (id.Taints).
func taintsMessage(id core.Identity, m core.Message) bool {
	for _, p := range m.Parts {
		if id.Taints(p.Trust) || (p.ToolResult != nil && id.Taints(p.ToolResult.Trust)) {
			return true
		}
	}
	return false
}

func taintedTurn(id core.Identity, t turn) bool {
	for _, r := range t.rows {
		if r.tainted || taintsMessage(id, r.msg) {
			return true
		}
	}
	return false
}

func tokens(msgs []core.Message) (n int) {
	for _, m := range msgs {
		n += EstimateTokens(m)
	}
	return n
}

func textPart(text string, trust core.Trust) core.Part { return core.Part{Text: text, Trust: trust} }

func buildSystemStatic(s Static, fallbackOutputRule, languageLine string) string {
	var b []string
	for _, v := range []string{s.GlobalRules, s.AgentRules, s.Persona, s.ProfileRules, s.Tone} {
		if v = strings.TrimSpace(v); v != "" {
			b = append(b, v)
		}
	}
	if len(s.Skills) > 0 {
		lines := []string{"## Skills (load the body with load_skill)"}
		for _, sk := range s.Skills {
			lines = append(lines, "- "+sk.Name+": "+strings.Join(strings.Fields(sk.Description), " "))
		}
		b = append(b, strings.Join(lines, "\n"))
	}
	rule := strings.TrimSpace(s.OutputRule)
	if rule == "" {
		rule = strings.TrimSpace(fallbackOutputRule)
	}
	if rule != "" {
		b = append(b, rule)
	}
	if languageLine != "" {
		b = append(b, languageLine)
	}
	return strings.Join(b, "\n\n")
}

// Build implements Manager.
//
// Relative taint invariant:
//   - An identity at TrustUntrusted (e.g., an unknown stranger on ProfilePublic)
//     ALWAYS yields Prompt.Tainted == true.
//   - Any message, summary, pinned memory, or retrieved block whose trust taints
//     id (id.Taints(trust) == true) marks Prompt.Tainted == true.
//   - Raw transcript messages have [MEMORY]/[DOC]/[UNTRUSTED]/[SUMMARY] escaped.
func (m *manager) Build(ctx context.Context, id core.Identity, maxTokens int) (Prompt, error) {
	var p Prompt
	sum, turns, err := m.history(ctx, id)
	if err != nil {
		return p, err
	}

	// Unknown strangers (TrustUntrusted) are ALWAYS tainted from turn 1.
	p.Tainted = id.EffectiveTrust() == core.TrustUntrusted

	var current []core.Message
	query := ""
	if n := len(turns); n > 0 && turns[n-1].current {
		current = pairs(id, turns[n-1])
		p.Tainted = p.Tainted || taintedTurn(id, turns[n-1])
		turns = turns[:n-1]
		var q []string
		for _, msg := range current {
			if msg.Role != core.RoleUser {
				continue
			}
			for _, part := range msg.Parts {
				if part.Text != "" {
					q = append(q, part.Text)
				}
			}
		}
		query = strings.Join(q, "\n")
	}

	stable := core.Message{Role: core.RoleUser}
	dynamicParts := []string{
		"Current time: " + m.cfg.Now().In(m.cfg.Location).Format("Monday 2006-01-02 15:04 MST"),
	}
	if m.cfg.Closed != nil {
		if line := strings.TrimSpace(m.cfg.Closed(m.cfg.Now())); line != "" {
			dynamicParts = append(dynamicParts, line)
		}
	}
	if m.cfg.Hint != nil {
		if line := strings.TrimSpace(m.cfg.Hint(ctx, id)); line != "" {
			dynamicParts = append(dynamicParts, line)
		}
	}
	language := LanguageInstruction(m.cfg.Language, m.cfg.ReplyInCustomerLanguage)
	p.SystemStatic = buildSystemStatic(Static{}, m.cfg.OutputRule, language)
	if m.cfg.Source != nil {
		st, err := m.cfg.Source.Static(ctx, id)
		if err != nil {
			return p, fmt.Errorf("contextmgr: static prompt: %w", err)
		}
		p.SystemStatic = buildSystemStatic(st, m.cfg.OutputRule, language)

		pinned, err := m.cfg.Source.Pinned(ctx, id)
		if err != nil {
			return p, fmt.Errorf("contextmgr: pinned memory: %w", err)
		}
		var retrieved []Block
		if query != "" {
			if retrieved, err = m.recall(ctx, id, query); err != nil {
				return p, fmt.Errorf("contextmgr: retrieval: %w", err)
			}
		}
		q := m.cfg.Quotas
		left := map[string]int{"pinned": q.Pinned, LabelMemory: q.Memory, LabelDoc: q.Doc, LabelUntrusted: q.Untrusted}
		addBlock := func(b Block, quota string, toStable bool) {
			label := LabelMemory
			if b.Label == LabelDoc {
				label = LabelDoc
			}
			taints := id.Taints(b.Trust)
			if taints {
				label = LabelUntrusted
			}
			if quota == "" || label == LabelUntrusted {
				quota = label
			}
			labelled := Label(label, b.Text)
			cost := estimateStringTokens(labelled)
			if cost > left[quota] {
				return
			}
			left[quota] -= cost
			if toStable {
				stable.Parts = append(stable.Parts, textPart(labelled, b.Trust))
			} else {
				dynamicParts = append(dynamicParts, labelled)
			}
			p.Tainted = p.Tainted || taints
		}
		for _, b := range pinned {
			addBlock(b, "pinned", true)
		}
		for _, b := range retrieved {
			addBlock(b, "", false)
		}
	}
	p.SystemDynamic = strings.Join(dynamicParts, "\n\n")

	if maxTokens <= 0 {
		maxTokens = int(^uint(0) >> 1)
	}
	used := estimateStringTokens(p.SystemStatic) + estimateStringTokens(p.SystemDynamic) + tokens([]core.Message{stable}) + tokens(current)

	var head []core.Message
	if sum.text != "" {
		trust := core.TrustSystem
		label := labelSummary
		if sum.tainted {
			trust = core.TrustUntrusted
			label = LabelUntrusted
		}
		msg := core.Message{Role: core.RoleUser, Parts: []core.Part{textPart(Label(label, sum.text), trust)}}
		if c := EstimateTokens(msg); used+c <= maxTokens {
			used += c
			head = []core.Message{msg}
			p.Tainted = p.Tainted || sum.tainted
		} else {
			p.Overflow = true
		}
	}

	var recent [][]core.Message
	for i := len(turns) - 1; i >= 0; i-- {
		msgs := pairs(id, turns[i])
		c := tokens(msgs)
		if used+c > maxTokens {
			p.Overflow = true
			break
		}
		used += c
		recent = append(recent, msgs)
		p.Tainted = p.Tainted || taintedTurn(id, turns[i])
	}

	if len(stable.Parts) > 0 {
		p.Messages = append(p.Messages, stable)
	}
	p.Messages = append(p.Messages, head...)
	for i := len(recent) - 1; i >= 0; i-- {
		p.Messages = append(p.Messages, recent[i]...)
	}
	p.Messages = append(p.Messages, current...)
	return p, nil
}
