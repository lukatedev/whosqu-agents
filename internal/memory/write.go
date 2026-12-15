package memory

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lukatedev/whosqu-agents/internal/memory/hybrid"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	maxTitle   = 200
	maxContent = 8000
	maxTags    = 20
	// TrashRetention is how long a deleted item can be restored.
	TrashRetention = 30 * 24 * time.Hour
)

func newID(prefix string) string { return prefix + "_" + strings.ToLower(rand.Text()) }

// tx runs f in one immediate transaction and indexes the rows it returns.
func (s *DB) tx(ctx context.Context, id core.Identity, f func(*sql.Tx) (index []record, err error)) error {
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	defer tx.Rollback()
	changed, err := f(tx)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	// The write stands even if embedding fails: keyword search still finds it
	// and Backfill adds the vector later.
	_ = s.index(ctx, id, changed)
	return nil
}

// checkQuota asks the plan inside the transaction of the write, which holds the
// write lock, so that writes at the same time cannot all pass the limit.
func (s *DB) checkQuota(ctx context.Context, tx *sql.Tx, id core.Identity) error {
	if s.cfg.Quota == nil {
		return nil
	}
	return s.cfg.Quota.CheckMemoryIn(ctx, tx, id)
}

func embedText(r record) string {
	return strings.TrimSpace(r.Title + "\n" + strings.ReplaceAll(r.Tags, ",", ", ") + "\n" + r.Content)
}

func (s *DB) index(ctx context.Context, id core.Identity, records []record) error {
	e := s.embedder()
	if e == nil || len(records) == 0 {
		return nil
	}
	docs := make([]hybrid.Doc, len(records))
	for i, r := range records {
		docs[i] = hybrid.Doc{Ref: r.ID, Text: embedText(r)}
	}
	vectors, err := hybrid.Vectors(ctx, e, id, docs)
	if err != nil {
		return err
	}
	for i, r := range records {
		if err := put(ctx, s.cfg.DB, e.Model(), r, vectors[i]); err != nil {
			return err
		}
	}
	return nil
}

func put(ctx context.Context, x hybrid.Execer, model string, r record, v []float32) error {
	t := r.table()
	return hybrid.Put(ctx, x, t.kind, r.ID, model, v,
		"SELECT 1 FROM "+t.name+" WHERE id = ? AND title = ? AND "+t.body+" = ? AND tags = ?", r.ID, r.Title, r.Content, r.Tags)
}

// all returns the rows matching a condition on the alias t, from both layers.
func (s *DB) all(ctx context.Context, q querier, where string, args ...any) ([]record, error) {
	var out []record
	for _, t := range tables {
		whereForRow := strings.ReplaceAll(where, "{kind}", "'"+t.kind+"'")
		ids, err := column(ctx, q, "SELECT t.id FROM "+t.name+" t WHERE "+whereForRow+" ORDER BY t.seq", args...)
		if err != nil {
			return nil, err
		}
		for _, i := range ids {
			r, err := read(ctx, q, t, whereForRow, append(slices.Clone(args), i))
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
			out = append(out, r)
		}
	}
	return out, nil
}

// Backfill embeds rows that have no vector of the current model. It returns how
// many were pending. The embedder is shared by the whole agent database, so this
// is an operator action over the rows of every profile, not only the caller's.
func (s *DB) Backfill(ctx context.Context, id core.Identity) (int, error) {
	if err := s.writer(id, "backfill"); err != nil {
		return 0, err
	}
	e := s.embedder()
	if e == nil {
		return 0, nil
	}
	missing, err := s.all(ctx, s.cfg.DB, "NOT EXISTS (SELECT 1 FROM vectors v WHERE v.kind = {kind} AND v.ref_id = t.id AND v.model = ? AND v.dim = ?)", e.Model(), e.Dim())
	if err != nil {
		return 0, err
	}
	// Stored in small groups, so a failure keeps what was already paid for.
	done := 0
	for group := range slices.Chunk(missing, 32) {
		if err := s.index(ctx, id, group); err != nil {
			return done, fmt.Errorf("memory: backfill: %w", err)
		}
		done += len(group)
	}
	return done, nil
}

// Reindex re-embeds every memory and episode with another model and switches the
// store to it. Nothing changes if any embedding fails. The embedder is shared by
// every profile of the agent database, so this is an operator action (the caller
// must be an owner) over the rows of all profiles: otherwise the rows of other
// profiles would have no vector for the new model and silently fall back to
// keyword-only search. Old model vectors remain available.
func (s *DB) Reindex(ctx context.Context, id core.Identity, e hybrid.Embedder) error {
	if s.writer(id, "reindex") != nil || e == nil {
		return ErrForbidden
	}
	records, err := s.all(ctx, s.cfg.DB, "1 = 1")
	if err != nil {
		return err
	}
	docs := make([]hybrid.Doc, len(records))
	for i, r := range records {
		docs[i] = hybrid.Doc{Ref: r.ID, Text: embedText(r)}
	}
	vectors, err := hybrid.Vectors(ctx, e, id, docs)
	if err != nil {
		return err
	}
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("memory: reindex: %w", err)
	}
	defer tx.Rollback()
	for i, r := range records {
		if err := put(ctx, tx, e.Model(), r, vectors[i]); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("memory: reindex: %w", err)
	}
	s.mu.Lock()
	s.cfg.Embedder = e
	s.mu.Unlock()
	// Rows written while the others were embedded.
	_, err = s.Backfill(ctx, id)
	return err
}

func clean(title, content string, tags []string) (string, string, string, error) {
	title, content = strings.TrimSpace(title), strings.TrimSpace(content)
	if content == "" || !utf8.ValidString(title) || !utf8.ValidString(content) || utf8.RuneCountInString(title) > maxTitle ||
		utf8.RuneCountInString(content) > maxContent || len(tags) > maxTags {
		return "", "", "", fmt.Errorf("%w: title up to %d and content 1 to %d characters, up to %d tags", ErrInvalid, maxTitle, maxContent, maxTags)
	}
	var out []string
	for _, t := range tags {
		if !utf8.ValidString(t) || utf8.RuneCountInString(t) > maxTitle {
			return "", "", "", ErrInvalid
		}
		if t = strings.TrimSpace(strings.ReplaceAll(t, ",", " ")); t != "" {
			out = append(out, t)
		}
	}
	return title, content, strings.Join(out, ","), nil
}

func (s *DB) scope(scope brainclient.Scope, audience []core.ProfileID) (string, []string, error) {
	switch scope {
	case "":
		scope = brainclient.ScopePrivate
	case brainclient.ScopePrivate, brainclient.ScopeShared, brainclient.ScopeTeam, brainclient.ScopePublic:
	default:
		return "", nil, fmt.Errorf("%w: unknown scope", ErrInvalid)
	}
	if scope != brainclient.ScopeShared {
		return string(scope), nil, nil
	}
	var out []string
	for _, p := range audience {
		if _, ok := s.cfg.Profiles[p]; !ok {
			return "", nil, fmt.Errorf("%w: unknown profile in audience", ErrInvalid)
		}
		out = append(out, string(p))
	}
	if len(out) == 0 {
		return "", nil, fmt.Errorf("%w: shared needs an audience", ErrInvalid)
	}
	slices.Sort(out)
	return string(scope), slices.Compact(out), nil
}

// save inserts or replaces a row and its audience.
func save(ctx context.Context, tx *sql.Tx, r record) error {
	var stmt string
	var args []any
	common := []any{r.ID, r.Scope, r.Owner, r.Contact, r.Title, r.Content, r.Tags, r.Provenance, r.SourceRef, r.CreatedAt}
	// An upsert, not REPLACE, so that the full-text triggers fire.
	if r.Layer == Episodic {
		stmt = `INSERT INTO episodes (id, scope, owner_profile, contact_id, title, summary, tags, provenance, source_ref, created_at, conversation_id, occurred_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, (SELECT id FROM conversations WHERE id = ?), ?)
			ON CONFLICT (id) DO UPDATE SET scope = excluded.scope, title = excluded.title, summary = excluded.summary,
				tags = excluded.tags, provenance = excluded.provenance`
		args = append(common, r.Conversation, r.ValidFrom)
	} else {
		stmt = `INSERT INTO memories (id, scope, owner_profile, contact_id, title, content, tags, provenance, source_ref, created_at,
				pinned, supersedes_id, valid_from, valid_to, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET scope = excluded.scope, title = excluded.title, content = excluded.content,
				tags = excluded.tags, provenance = excluded.provenance, source_ref = excluded.source_ref, pinned = excluded.pinned,
				valid_from = excluded.valid_from, valid_to = excluded.valid_to, updated_at = excluded.updated_at`
		args = append(common, r.Pinned, r.Supersedes, r.ValidFrom, r.ValidTo, r.UpdatedAt)
	}
	if _, err := tx.ExecContext(ctx, stmt, args...); err != nil {
		return fmt.Errorf("memory: save: %w", err)
	}
	kind := r.table().kind
	if _, err := tx.ExecContext(ctx, "DELETE FROM audience WHERE kind = ? AND ref_id = ?", kind, r.ID); err != nil {
		return fmt.Errorf("memory: save: %w", err)
	}
	for _, p := range r.Audience {
		if _, err := tx.ExecContext(ctx, "INSERT INTO audience (kind, ref_id, profile_id) VALUES (?, ?, ?)", kind, r.ID, p); err != nil {
			return fmt.Errorf("memory: save: %w", err)
		}
	}
	return nil
}

func remove(ctx context.Context, tx *sql.Tx, r record) error {
	t := r.table()
	if _, err := tx.ExecContext(ctx, "DELETE FROM audience WHERE kind = ? AND ref_id = ?", t.kind, r.ID); err != nil {
		return fmt.Errorf("memory: remove: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+t.name+" WHERE id = ?", r.ID); err != nil {
		return fmt.Errorf("memory: remove: %w", err)
	}
	return nil
}

// log writes the change log row that Undo reads.
func (s *DB) log(ctx context.Context, tx *sql.Tx, actor core.Identity, action string, before, after *record, why, undoes string) (string, error) {
	var entity *record
	for _, r := range []*record{before, after} {
		if r != nil {
			entity = r
		}
	}
	snapshot := func(r *record) any {
		if r == nil {
			return nil
		}
		b, _ := json.Marshal(r) // plain strings and numbers
		return string(b)
	}
	var undone any
	if undoes != "" {
		undone = undoes
	}
	change := newID("chg")
	_, err := tx.ExecContext(ctx, `INSERT INTO changes (id, entity, entity_id, action, before_json, after_json, reason,
		actor_profile, actor_contact, undoes_id, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?)`,
		change, entity.table().kind, entity.ID, action, snapshot(before), snapshot(after), why,
		string(actor.Profile), string(actor.Principal), undone, s.cfg.Now().UnixMilli())
	if err != nil {
		return "", fmt.Errorf("memory: change log: %w", err)
	}
	return change, nil
}

// origin says whose a new row is.
type origin struct {
	owner      core.ProfileID
	contact    core.PrincipalID // empty: about nobody in particular
	provenance core.Trust
}

// semantic validates the same prospective row at proposal and write time.
func (s *DB) semantic(op brainclient.MemoryOp, target *record) (record, error) {
	var r record
	if target != nil {
		if target.Layer != Semantic || target.ValidTo != nil {
			return r, ErrInvalid
		}
		if op.ValidFrom != nil && op.ValidFrom.UnixMilli() < target.ValidFrom {
			return r, fmt.Errorf("%w: invalid validity interval", ErrInvalid)
		}
	}
	title, content, tags, scope, audience := op.Title, op.Content, op.Tags, op.Scope, op.Audience
	if target != nil {
		if title == "" {
			title = target.Title
		}
		if content == "" {
			content = target.Content
		}
		if tags == nil {
			tags = splitTags(target.Tags)
		}
		if scope == "" {
			scope = brainclient.Scope(target.Scope)
		}
		if audience == nil {
			for _, p := range target.Audience {
				audience = append(audience, core.ProfileID(p))
			}
		}
	}
	var err error
	if r.Title, r.Content, r.Tags, err = clean(title, content, tags); err != nil {
		return r, err
	}
	r.Scope, r.Audience, err = s.scope(scope, audience)
	return r, err
}

// apply performs a semantic operation against an already authorized target.
func (s *DB) apply(ctx context.Context, tx *sql.Tx, actor core.Identity, o origin, op brainclient.MemoryOp, target *record, why string) (string, record, error) {
	var none record
	r, err := s.semantic(op, target)
	if err != nil {
		return "", none, err
	}
	if err := s.checkQuota(ctx, tx, actor); err != nil {
		return "", none, err
	}
	now := s.cfg.Now().UnixMilli()
	from := now
	if op.ValidFrom != nil {
		from = op.ValidFrom.UnixMilli()
	}
	r.Layer, r.ID, r.Owner, r.Provenance = Semantic, newID("mem"), string(o.owner), o.provenance.String()
	r.SourceRef, r.ValidFrom, r.CreatedAt, r.UpdatedAt = op.SourceRef, from, now, now
	if o.contact != "" {
		c := string(o.contact)
		r.Contact = &c
	}
	switch op.Action {
	case brainclient.MemoryAdd:
		if target != nil || op.TargetID != "" {
			return "", none, fmt.Errorf("%w: ADD takes no target", ErrInvalid)
		}
		if err := save(ctx, tx, r); err != nil {
			return "", none, err
		}
		c, err := s.log(ctx, tx, actor, "add", nil, &r, why, "")
		return c, r, err
	case brainclient.MemoryUpdate, brainclient.MemorySupersede:
		if target == nil || target.Layer != Semantic || target.ValidTo != nil {
			return "", none, fmt.Errorf("%w: the target must be a current memory", ErrInvalid)
		}
		before := *target
		now = max(now, before.UpdatedAt+1)
		r.UpdatedAt = now
		if op.Action == brainclient.MemorySupersede && from < before.ValidFrom {
			return "", none, fmt.Errorf("%w: invalid validity interval", ErrInvalid)
		}
		if op.Action == brainclient.MemoryUpdate {
			r.ID, r.Owner, r.Contact, r.CreatedAt = before.ID, before.Owner, before.Contact, before.CreatedAt
			r.Pinned, r.Supersedes = before.Pinned, before.Supersedes
			if op.ValidFrom == nil {
				r.ValidFrom = before.ValidFrom
			}
			if r.SourceRef == "" {
				r.SourceRef = before.SourceRef
			}
			if err := save(ctx, tx, r); err != nil {
				return "", none, err
			}
			c, err := s.log(ctx, tx, actor, "update", &before, &r, why, "")
			return c, r, err
		}
		r.Owner, r.Contact, r.Pinned, r.Supersedes = before.Owner, before.Contact, before.Pinned, &before.ID
		// Only validity changes, so the old fact keeps its vector.
		if _, err := tx.ExecContext(ctx, "UPDATE memories SET valid_to = ?, updated_at = ? WHERE id = ?", from, now, before.ID); err != nil {
			return "", none, fmt.Errorf("memory: supersede: %w", err)
		}
		if err := save(ctx, tx, r); err != nil {
			return "", none, err
		}
		c, err := s.log(ctx, tx, actor, "supersede", &before, &r, why, "")
		return c, r, err
	}
	return "", none, fmt.Errorf("%w: unknown action", ErrInvalid)
}

// own loads a row the caller may change: visible and owned by its profile.
func (s *DB) own(ctx context.Context, tx *sql.Tx, id core.Identity, itemID string) (record, error) {
	for _, t := range tables {
		where, args := s.visible(id, t)
		r, err := read(ctx, tx, t, "t.owner_profile = ? AND ("+where+")", append(append([]any{id.Profile}, args...), itemID))
		if !errors.Is(err, sql.ErrNoRows) {
			return r, err
		}
	}
	return record{}, ErrNotFound
}

func (s *DB) writer(id core.Identity, why string) error {
	if err := s.check(id); err != nil {
		return err
	}
	if !owner(id) {
		return ErrNeedsApproval
	}
	if strings.TrimSpace(why) == "" {
		return fmt.Errorf("%w: a reason is required", ErrInvalid)
	}
	return nil
}

// Apply implements Store. The stored provenance never exceeds the trust of the
// caller, and an operation that declares none is stored as untrusted.
func (s *DB) Apply(ctx context.Context, id core.Identity, op brainclient.MemoryOp, why string) (change string, err error) {
	if err := s.writer(id, why); err != nil {
		return "", err
	}
	err = s.tx(ctx, id, func(tx *sql.Tx) ([]record, error) {
		var target *record
		if op.Action != brainclient.MemoryAdd {
			r, err := s.own(ctx, tx, id, op.TargetID)
			if err != nil {
				return nil, err
			}
			target = &r
		}
		var r record
		change, r, err = s.apply(ctx, tx, id, origin{owner: id.Profile, provenance: min(op.Provenance, id.Trust)}, op, target, why)
		return []record{r}, err
	})
	return change, err
}

func (s *DB) episode(ctx context.Context, tx *sql.Tx, actor core.Identity, o origin, e Episode, why string) (string, record, error) {
	if err := s.checkQuota(ctx, tx, actor); err != nil {
		return "", record{}, err
	}
	now := s.cfg.Now()
	if e.OccurredAt.IsZero() {
		e.OccurredAt = now
	}
	r := record{Layer: Episodic, ID: newID("ep"), Owner: string(o.owner), Provenance: o.provenance.String(),
		SourceRef: e.SourceRef, ValidFrom: e.OccurredAt.UnixMilli(), CreatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli()}
	if o.contact != "" {
		c := string(o.contact)
		r.Contact = &c
	}
	if actor.Conversation != "" {
		c := string(actor.Conversation)
		r.Conversation = &c
	}
	var err error
	if r.Title, r.Content, r.Tags, err = clean(e.Title, e.Summary, e.Tags); err != nil {
		return "", r, err
	}
	if r.Scope, r.Audience, err = s.scope(e.Scope, e.Audience); err != nil {
		return "", r, err
	}
	if err := save(ctx, tx, r); err != nil {
		return "", r, err
	}
	c, err := s.log(ctx, tx, actor, "add", nil, &r, why, "")
	return c, r, err
}

// AddEpisode implements Store.
func (s *DB) AddEpisode(ctx context.Context, id core.Identity, e Episode, why string) (change string, err error) {
	if err := s.writer(id, why); err != nil {
		return "", err
	}
	err = s.tx(ctx, id, func(tx *sql.Tx) ([]record, error) {
		var r record
		change, r, err = s.episode(ctx, tx, id, origin{owner: id.Profile, provenance: min(e.Provenance, id.Trust)}, e, why)
		return []record{r}, err
	})
	return change, err
}

func (s *DB) trash(ctx context.Context, tx *sql.Tx, actor core.Identity, r record, why string) (string, error) {
	if err := remove(ctx, tx, r); err != nil {
		return "", err
	}
	change, err := s.log(ctx, tx, actor, "delete", &r, nil, why, "")
	if err != nil {
		return "", err
	}
	data, _ := json.Marshal(r)
	now := s.cfg.Now()
	_, err = tx.ExecContext(ctx, "INSERT INTO trash (change_id, entity, entity_id, data_json, deleted_at, purge_after) VALUES (?, ?, ?, ?, ?, ?)",
		change, r.table().kind, r.ID, string(data), now.UnixMilli(), now.Add(TrashRetention).UnixMilli())
	if err != nil {
		return "", fmt.Errorf("memory: trash: %w", err)
	}
	return change, nil
}

// Delete implements Store.
func (s *DB) Delete(ctx context.Context, id core.Identity, itemID, why string) (change string, err error) {
	if err := s.writer(id, why); err != nil {
		return "", err
	}
	err = s.tx(ctx, id, func(tx *sql.Tx) ([]record, error) {
		r, err := s.own(ctx, tx, id, itemID)
		if err != nil {
			return nil, err
		}
		change, err = s.trash(ctx, tx, id, r, why)
		return nil, err
	})
	return change, err
}

// Undo implements Store. Only the latest change still applied to an item can be
// undone, and an undo cannot be undone.
func (s *DB) Undo(ctx context.Context, id core.Identity, changeID string) error {
	if err := s.writer(id, "undo"); err != nil {
		return err
	}
	return s.tx(ctx, id, func(tx *sql.Tx) ([]record, error) {
		var seq int64
		var action string
		var beforeJSON, afterJSON sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT seq, action, before_json, after_json FROM changes WHERE id = ? AND entity IN ('memory', 'episode')", changeID).
			Scan(&seq, &action, &beforeJSON, &afterJSON)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("memory: undo: %w", err)
		}
		decode := func(v sql.NullString) (*record, error) {
			if !v.Valid {
				return nil, nil
			}
			r := new(record)
			return r, json.Unmarshal([]byte(v.String), r)
		}
		before, err1 := decode(beforeJSON)
		after, err2 := decode(afterJSON)
		if err := errors.Join(err1, err2); err != nil {
			return nil, fmt.Errorf("memory: undo: %w", err)
		}
		last := after
		if last == nil {
			last = before
		}
		if last == nil || last.Owner != string(id.Profile) || (before != nil && before.Owner != string(id.Profile)) {
			return nil, ErrNotFound
		}
		ids := []string{last.ID, last.ID}
		if before != nil {
			ids[1] = before.ID
		}
		var blocked int
		err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM changes c WHERE
			(c.id = ?1 AND (c.action = 'undo' OR EXISTS (SELECT 1 FROM changes u WHERE u.undoes_id = c.id)))
			OR (c.seq > ?2 AND c.action != 'undo' AND NOT EXISTS (SELECT 1 FROM changes u WHERE u.undoes_id = c.id)
				AND (c.entity_id IN (?3, ?4) OR json_extract(c.before_json, '$.id') IN (?3, ?4)))`,
			changeID, seq, ids[0], ids[1]).Scan(&blocked)
		if err != nil {
			return nil, fmt.Errorf("memory: undo: %w", err)
		}
		if blocked > 0 {
			return nil, fmt.Errorf("%w: already undone or followed by a newer change", ErrConflict)
		}
		if action != "delete" {
			if _, err := s.own(ctx, tx, id, last.ID); err != nil {
				return nil, err
			}
		}
		if before != nil {
			before.UpdatedAt = max(s.cfg.Now().UnixMilli(), before.UpdatedAt+1, last.UpdatedAt+1)
		}
		var restore []record
		switch action {
		case "add":
			err = remove(ctx, tx, *after)
		case "supersede":
			if err = remove(ctx, tx, *after); err == nil {
				err, restore = s.restore(ctx, tx, id, *before), []record{*before}
			}
		case "update", "delete":
			err, restore = s.restore(ctx, tx, id, *before), []record{*before}
		}
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM trash WHERE change_id = ?", changeID); err != nil {
			return nil, fmt.Errorf("memory: undo: %w", err)
		}
		if _, err := s.log(ctx, tx, id, "undo", after, before, "undo", changeID); err != nil {
			return nil, err
		}
		return restore, nil
	})
}

func (s *DB) restore(ctx context.Context, tx *sql.Tx, id core.Identity, r record) error {
	if err := s.checkQuota(ctx, tx, id); err != nil {
		return err
	}
	return save(ctx, tx, r)
}

// PurgeTrash removes for good the items whose retention ended, with their change
// history. It is meant for a scheduled retention job.
func (s *DB) PurgeTrash(ctx context.Context) (int64, error) {
	res, err := s.cfg.DB.ExecContext(ctx, `DELETE FROM changes WHERE entity_id IN
		(SELECT entity_id FROM trash WHERE purge_after <= ?) AND entity IN ('memory', 'episode')`, s.cfg.Now().UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("memory: purge: %w", err)
	}
	return res.RowsAffected()
}

// Export returns the memory held about a contact, for a data subject request.
func (s *DB) Export(ctx context.Context, p core.PrincipalID) ([]Item, error) {
	records, err := s.all(ctx, s.cfg.DB, "t.contact_id = ?", string(p))
	if err != nil {
		return nil, err
	}
	out := make([]Item, len(records))
	for i, r := range records {
		out[i] = r.item()
	}
	return out, nil
}

// Correct replaces the content of a memory or episode about a contact, for a
// data subject request (F-091). The full-text index and the vector follow the
// row, and the change history of the item is removed so that the incorrect
// content is not kept for undo.
func (s *DB) Correct(ctx context.Context, p core.PrincipalID, itemID, content string) error {
	if p == "" || itemID == "" {
		return ErrInvalid
	}
	return s.tx(ctx, core.Identity{}, func(tx *sql.Tx) ([]record, error) {
		records, err := s.all(ctx, tx, "t.contact_id = ? AND t.id = ?", p, itemID)
		if err != nil {
			return nil, err
		}
		if len(records) == 0 {
			return nil, ErrNotFound
		}
		r := records[0]
		if _, r.Content, _, err = clean(r.Title, content, nil); err != nil {
			return nil, err
		}
		r.UpdatedAt = max(s.cfg.Now().UnixMilli(), r.UpdatedAt+1)
		if err := save(ctx, tx, r); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM changes WHERE entity = ? AND (entity_id = ? OR
			json_extract(before_json, '$.id') = ? OR json_extract(after_json, '$.id') = ?)`,
			r.table().kind, r.ID, r.ID, r.ID); err != nil {
			return nil, fmt.Errorf("memory: correct: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM memory_proposals WHERE target_id = ?", r.ID); err != nil {
			return nil, err
		}
		return nil, nil // Backfill can re-embed using an authorized identity.
	})
}

// Forget erases memory, proposals, trash and change history about a contact.
// Call it before deleting the contact.
func (s *DB) Forget(ctx context.Context, p core.PrincipalID) error {
	if p == "" {
		return ErrInvalid
	}
	return s.tx(ctx, core.Identity{}, func(tx *sql.Tx) ([]record, error) {
		for _, q := range []string{
			`DELETE FROM memory_proposals WHERE proposer_contact = ?1 OR target_id IN (
				SELECT id FROM memories WHERE contact_id = ?1 UNION ALL SELECT id FROM episodes WHERE contact_id = ?1
				UNION ALL SELECT entity_id FROM changes WHERE entity IN ('memory', 'episode') AND
				(json_extract(before_json, '$.contact') = ?1 OR json_extract(after_json, '$.contact') = ?1))`,
			`DELETE FROM changes WHERE entity IN ('memory', 'episode') AND
				(json_extract(before_json, '$.contact') = ?1 OR json_extract(after_json, '$.contact') = ?1)`,
			"DELETE FROM memories WHERE contact_id = ?1",
			"DELETE FROM episodes WHERE contact_id = ?1",
		} {
			if _, err := tx.ExecContext(ctx, q, p); err != nil {
				return nil, fmt.Errorf("memory: forget: %w", err)
			}
		}
		return nil, nil
	})
}
