package memory

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/memory/hybrid"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Config configures the memory of one agent.
type Config struct {
	DB     *sql.DB // agent.db of this agent
	Tenant core.TenantID
	// Profiles decide visibility; an identity of an unknown profile is refused.
	Profiles map[core.ProfileID]core.Profile
	// Embedder may be nil: search then needs every word of the query.
	Embedder  hybrid.Embedder
	Threshold float64 // zero means the default of the model
	// Judge may be nil; when it fails, search keeps what it found.
	Judge Judge
	// Quota, when set, is asked before a write that can grow the memory (the plan
	// of the agent).
	Quota Quota
	Now   func() time.Time
}

// Quota refuses writes once the memory is full.
type Quota interface {
	// CheckMemoryIn runs inside the transaction of every write that can add or replace memory.
	CheckMemoryIn(ctx context.Context, q *sql.Tx, id core.Identity) error
}

// DB is the Store of one agent.
type DB struct {
	cfg Config
	mu  sync.RWMutex // guards cfg.Embedder
}

var _ Store = (*DB)(nil)

const defaultSearchLimit = 8

// TurnSearchLimit is the number of memory items automatic turn retrieval requests.
const TurnSearchLimit = 6

// New returns the memory store of an agent.
func New(c Config) (*DB, error) {
	if c.DB == nil || !core.ValidTenantID(c.Tenant) || len(c.Profiles) == 0 {
		return nil, errors.New("memory: database, agent and profiles are required")
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	c.Profiles = maps.Clone(c.Profiles)
	for key, p := range c.Profiles {
		if key == "" || key != p.ID || p.TenantID != c.Tenant || !p.Kind.Valid() {
			return nil, ErrInvalid
		}
	}
	return &DB{cfg: c}, nil
}

func (s *DB) embedder() hybrid.Embedder {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.Embedder
}

func (s *DB) check(id core.Identity) error {
	if p, ok := s.cfg.Profiles[id.Profile]; !ok || !id.Valid() || p.Kind != id.ProfileKind || id.Tenant != s.cfg.Tenant || p.TenantID != s.cfg.Tenant {
		return fmt.Errorf("%w: unknown identity", ErrForbidden)
	}
	return nil
}

func owner(id core.Identity) bool { return id.Trust >= core.TrustOwner }

// table is the SQL shape of one layer.
type table struct {
	layer      Layer
	kind       string // vectors, audience and changes kind
	name, body string
}

var tables = []table{
	{Semantic, "memory", "memories", "content"},
	{Episodic, "episode", "episodes", "summary"},
}

// visible is the filter of the rows of t that id may read: own profile, public,
// team (for non-public profiles) or shared with the profile; and, below owner
// trust, only rows about nobody or about the caller.
func (s *DB) visible(id core.Identity, t table) (string, []any) {
	return `(t.owner_profile = ? OR t.scope = 'public' OR (t.scope = 'team' AND ?)
		OR (t.scope = 'shared' AND EXISTS (SELECT 1 FROM audience a WHERE a.kind = ? AND a.ref_id = t.id AND a.profile_id = ?)))
		AND (? OR (t.contact_id IS NULL AND t.provenance IN ('owner', 'system')) OR t.contact_id = ?)`,
		[]any{string(id.Profile), id.ProfileKind != core.ProfilePublic, t.kind, string(id.Profile), owner(id), string(id.Principal)}
}

// Search implements Store.
func (s *DB) Search(ctx context.Context, id core.Identity, q Query) ([]Item, error) {
	if err := s.check(id); err != nil {
		return nil, err
	}
	if q.Limit <= 0 {
		q.Limit = defaultSearchLimit
	}
	q.Limit = min(q.Limit, 50)
	if q.At.IsZero() {
		q.At = s.cfg.Now()
	}
	e := s.embedder()
	model := ""
	if e != nil {
		model = e.Model()
	}
	var sources []hybrid.Source
	found := false
	for _, t := range tables {
		if len(q.Layers) > 0 && !slices.Contains(q.Layers, t.layer) {
			continue
		}
		where, args := s.visible(id, t)
		if t.layer == Semantic {
			where += " AND t.valid_from <= ? AND (t.valid_to IS NULL OR t.valid_to > ?)"
			args = append(args, q.At.UnixMilli(), q.At.UnixMilli())
		} else {
			where += " AND t.occurred_at <= ?"
			args = append(args, q.At.UnixMilli())
		}
		src := hybrid.Source{Kind: t.kind, FTS: t.name + "_fts", From: t.name + " t", Where: where, Args: args}
		if !found {
			var err error
			if found, err = hybrid.KeywordHit(ctx, s.cfg.DB, src, q.Text); err != nil {
				return nil, fmt.Errorf("memory: search: %w", err)
			}
		}
		sources = append(sources, src)
	}
	// Embedding the query costs a model call, so it waits until keywords fail.
	var vector []float32
	if !found {
		vector = hybrid.QueryVector(ctx, e, id, q.Text)
	}
	var out []Item
	for _, src := range sources {
		hits, err := hybrid.Search(ctx, s.cfg.DB, src,
			hybrid.Query{Text: q.Text, Model: model, Vector: vector, Threshold: s.cfg.Threshold, Limit: q.Limit})
		if err != nil {
			return nil, fmt.Errorf("memory: search: %w", err)
		}
		for _, h := range hits {
			it, err := s.Get(ctx, id, h.ID)
			if errors.Is(err, ErrNotFound) {
				continue // changed since it was ranked
			}
			if err != nil {
				return nil, err
			}
			it.Score = h.Score
			out = append(out, it)
		}
	}
	slices.SortStableFunc(out, func(a, b Item) int { return cmp.Compare(b.Score, a.Score) })
	out = out[:min(len(out), q.Limit)]
	if s.cfg.Judge != nil && len(out) > 0 {
		if ok, err := s.cfg.Judge.Answerable(ctx, id, q.Text, out); err == nil && !ok {
			return nil, nil
		}
	}
	return out, nil
}

// Get implements Store.
func (s *DB) Get(ctx context.Context, id core.Identity, itemID string) (Item, error) {
	if err := s.check(id); err != nil {
		return Item{}, err
	}
	r, err := s.load(ctx, s.cfg.DB, id, itemID)
	if err != nil {
		return Item{}, err
	}
	return r.item(), nil
}

// Pinned implements Store. It estimates three characters per token.
func (s *DB) Pinned(ctx context.Context, id core.Identity, maxTokens int) ([]Item, error) {
	if err := s.check(id); err != nil {
		return nil, err
	}
	where, args := s.visible(id, tables[0])
	now := s.cfg.Now().UnixMilli()
	ids, err := column(ctx, s.cfg.DB, "SELECT t.id FROM memories t WHERE t.pinned = 1 AND "+where+
		" AND t.valid_from <= ? AND (t.valid_to IS NULL OR t.valid_to > ?) ORDER BY t.updated_at DESC, t.seq DESC LIMIT 100",
		append(args, now, now)...)
	if err != nil {
		return nil, err
	}
	var out []Item
	for _, i := range ids {
		it, err := s.Get(ctx, id, i)
		if err != nil {
			return nil, err
		}
		if cost := (len(it.Title) + len(it.Content) + 2) / 3; cost <= maxTokens {
			maxTokens -= cost
			out = append(out, it)
		}
	}
	return out, nil
}

// Pin marks a memory of the caller's profile as pinned or not. Owners only.
func (s *DB) Pin(ctx context.Context, id core.Identity, itemID string, pinned bool) error {
	if err := s.check(id); err != nil {
		return err
	}
	if !owner(id) {
		return ErrNeedsApproval
	}
	res, err := s.cfg.DB.ExecContext(ctx, "UPDATE memories SET pinned = ? WHERE id = ? AND owner_profile = ?",
		pinned, itemID, string(id.Profile))
	if err != nil {
		return fmt.Errorf("memory: pin: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func column(ctx context.Context, q querier, stmt string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, fmt.Errorf("memory: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("memory: %w", err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("memory: %w", err)
	}
	return out, nil
}

// load reads a row the caller may see, from whichever layer holds it.
func (s *DB) load(ctx context.Context, q querier, id core.Identity, itemID string) (record, error) {
	for _, t := range tables {
		where, args := s.visible(id, t)
		r, err := read(ctx, q, t, where, append(args, itemID))
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		return r, err
	}
	return record{}, ErrNotFound
}

// read loads one row of t matching where and the id given as last argument.
func read(ctx context.Context, q querier, t table, where string, args []any) (record, error) {
	r := record{Layer: t.layer}
	cols := "t.id, t.scope, t.owner_profile, t.contact_id, t.title, t." + t.body + ", t.tags, t.provenance, t.source_ref, t.created_at"
	dst := []any{&r.ID, &r.Scope, &r.Owner, &r.Contact, &r.Title, &r.Content, &r.Tags, &r.Provenance, &r.SourceRef, &r.CreatedAt}
	if t.layer == Semantic {
		cols += ", t.pinned, t.supersedes_id, t.valid_from, t.valid_to, t.updated_at"
		dst = append(dst, &r.Pinned, &r.Supersedes, &r.ValidFrom, &r.ValidTo, &r.UpdatedAt)
	} else {
		cols += ", t.conversation_id, t.occurred_at"
		dst = append(dst, &r.Conversation, &r.ValidFrom)
	}
	err := q.QueryRowContext(ctx, "SELECT "+cols+" FROM "+t.name+" t WHERE "+where+" AND t.id = ?", args...).Scan(dst...)
	if errors.Is(err, sql.ErrNoRows) {
		return r, err
	}
	if err != nil {
		return r, fmt.Errorf("memory: read: %w", err)
	}
	if t.layer == Episodic {
		r.UpdatedAt = r.CreatedAt
	}
	r.Audience, err = column(ctx, q, "SELECT profile_id FROM audience WHERE kind = ? AND ref_id = ? ORDER BY profile_id", t.kind, r.ID)
	return r, err
}

// record is a full row, also the snapshot kept in the change log and the trash.
type record struct {
	Layer        Layer    `json:"layer"`
	ID           string   `json:"id"`
	Scope        string   `json:"scope"`
	Owner        string   `json:"owner"`
	Contact      *string  `json:"contact,omitempty"`
	Title        string   `json:"title"`
	Content      string   `json:"content"`
	Tags         string   `json:"tags"`
	Pinned       bool     `json:"pinned,omitempty"`
	Provenance   string   `json:"provenance"`
	SourceRef    string   `json:"source_ref,omitempty"`
	Supersedes   *string  `json:"supersedes,omitempty"`
	Conversation *string  `json:"conversation,omitempty"`
	ValidFrom    int64    `json:"valid_from"` // occurred_at for episodes
	ValidTo      *int64   `json:"valid_to,omitempty"`
	CreatedAt    int64    `json:"created_at"`
	UpdatedAt    int64    `json:"updated_at"`
	Audience     []string `json:"audience,omitempty"`
}

func (r record) table() table {
	if r.Layer == Episodic {
		return tables[1]
	}
	return tables[0]
}

func parseTrust(s string) core.Trust {
	trust, _ := core.ParseTrust(s)
	return trust
}

func splitTags(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

func (r record) item() Item {
	it := Item{ID: r.ID, Layer: r.Layer, Title: r.Title, Content: r.Content, Tags: splitTags(r.Tags),
		Scope: brainclient.Scope(r.Scope), Owner: core.ProfileID(r.Owner), Provenance: parseTrust(r.Provenance),
		ValidFrom: time.UnixMilli(r.ValidFrom)}
	if r.ValidTo != nil {
		it.ValidTo = time.UnixMilli(*r.ValidTo)
	}
	return it
}
