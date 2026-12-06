package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// conceptEmbedder maps words to axes, so that a query and a note that share no
// word can still be close: "beacon" and "lighthouse" are one concept.
type conceptEmbedder struct {
	model string
	axes  [][]string
}

var testAxes = [][]string{{"lighthouse", "beacon"}, {"bicycle", "cycle"}, {"kettle", "teapot"}}

func (e conceptEmbedder) Model() string { return e.model }
func (e conceptEmbedder) Dim() int      { return len(e.axes) + 1 }
func (e conceptEmbedder) Embed(_ context.Context, _ core.Identity, _ bool, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		v := make([]float32, e.Dim())
		for axis, words := range e.axes {
			for _, w := range words {
				if strings.Contains(strings.ToLower(text), w) {
					v[axis] = 1
				}
			}
		}
		v[len(e.axes)] = 0.1 // never the zero vector
		out[i] = v
	}
	return out, nil
}

func countVectors(t *testing.T, db *sql.DB, model string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM vectors WHERE model = ?", model).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func add(t *testing.T, s *DB, id core.Identity, title, content string) string {
	t.Helper()
	change, err := s.Apply(t.Context(), id, brainclient.MemoryOp{Action: brainclient.MemoryAdd, Title: title, Content: content, Provenance: core.TrustOwner}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	return change
}

func TestMemoryDecide_RejectsProposalWhoseTargetIsGone(t *testing.T) {
	s, db := memoryFixture(t, nil)
	ctx := t.Context()
	alpha := identity(t, s, "alpha", "owner-a", core.TrustOwner, "")
	contact := identity(t, s, "alpha", "c1", core.TrustCustomer, "")
	execSQL(t, db, `INSERT INTO memories (id, scope, owner_profile, content, provenance, valid_from, created_at, updated_at)
		VALUES ('target', 'private', 'alpha', 'original', 'owner', 1, 1, 1)`)
	execSQL(t, db, "INSERT INTO contacts (id, created_at) VALUES ('c1', 1)")
	var proposals []string
	for i := range maxPendingPerContact {
		p, err := s.Propose(ctx, alpha, Proposal{Op: brainclient.MemoryOp{Action: brainclient.MemoryUpdate, TargetID: "target", Content: fmt.Sprint("new ", i)}, Reason: "synthetic"})
		if err != nil {
			t.Fatal(err)
		}
		proposals = append(proposals, p)
	}
	if _, err := s.Propose(ctx, alpha, Proposal{Op: brainclient.MemoryOp{Action: brainclient.MemoryUpdate, TargetID: "target", Content: "one more"}, Reason: "synthetic"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("the pending limit did not apply: %v", err)
	}
	if _, err := s.Delete(ctx, alpha, "target", "synthetic delete"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(ctx, alpha, proposals[0], true, "synthetic approval"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("approving a proposal of a deleted target returned %v", err)
	}
	for _, p := range proposals {
		if _, err := s.Decide(ctx, alpha, p, false, "synthetic rejection"); err != nil {
			t.Fatalf("rejecting a proposal of a deleted target: %v", err)
		}
	}
	var pending int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM memory_proposals WHERE state = 'pending'").Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("pending = %d, err = %v", pending, err)
	}
	// The limit is free again.
	if _, err := s.Propose(ctx, contact, Proposal{Op: brainclient.MemoryOp{Action: brainclient.MemoryAdd, Content: "fresh"}, Reason: "synthetic"}); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryReindex_CoversEveryProfileAndBackfillFollows(t *testing.T) {
	s, db := memoryFixture(t, nil)
	ctx := t.Context()
	alpha := identity(t, s, "alpha", "owner-a", core.TrustOwner, "")
	beta := identity(t, s, "beta", "owner-b", core.TrustOwner, "")
	add(t, s, alpha, "Harbour", "the old lighthouse keeper")
	add(t, s, beta, "Workshop", "bicycle repair stand")
	first := conceptEmbedder{model: "concept-1", axes: testAxes}
	if err := s.Reindex(ctx, alpha, first); err != nil {
		t.Fatal(err)
	}
	if n := countVectors(t, db, "concept-1"); n != 2 {
		t.Fatalf("vectors for the new model = %d, want one per row of every profile", n)
	}
	// A query with no word in common is found by meaning for both profiles.
	for _, tc := range []struct {
		id    core.Identity
		query string
		want  string
	}{{alpha, "beacon", "Harbour"}, {beta, "cycle", "Workshop"}} {
		hits, err := s.Search(ctx, tc.id, Query{Text: tc.query})
		if err != nil || len(hits) != 1 || hits[0].Title != tc.want {
			t.Fatalf("%s semantic search = %+v, err = %v", tc.id.Profile, hits, err)
		}
	}
	// Model switch: the second model has its own vectors for both profiles.
	second := conceptEmbedder{model: "concept-2", axes: testAxes[:2]}
	if err := s.Reindex(ctx, alpha, second); err != nil {
		t.Fatal(err)
	}
	if n := countVectors(t, db, "concept-2"); n != 2 {
		t.Fatalf("vectors after the model switch = %d", n)
	}
	if hits, err := s.Search(ctx, beta, Query{Text: "cycle"}); err != nil || len(hits) != 1 {
		t.Fatalf("beta search after the switch = %+v, err = %v", hits, err)
	}
	// A row written without a vector for another profile is found by Backfill.
	execSQL(t, db, `INSERT INTO memories (id, scope, owner_profile, title, content, provenance, valid_from, created_at, updated_at)
		VALUES ('late', 'private', 'beta', 'Kitchen', 'a copper kettle', 'owner', 1, 1, 1)`)
	if n, err := s.Backfill(ctx, alpha); err != nil || n != 1 {
		t.Fatalf("Backfill = %d, err = %v", n, err)
	}
	if n := countVectors(t, db, "concept-2"); n != 3 {
		t.Fatalf("vectors after Backfill = %d", n)
	}
}

type testQuota struct {
	full  bool
	calls int
	inTx  bool
}

func (q *testQuota) CheckMemoryIn(ctx context.Context, tx *sql.Tx, _ core.Identity) error {
	q.calls++
	var n int
	// The check runs inside the write transaction: it can read through tx.
	q.inTx = tx.QueryRowContext(ctx, "SELECT count(*) FROM memories").Scan(&n) == nil
	if q.full {
		return fmt.Errorf("synthetic plan full: %w", core.ErrQuotaExceeded)
	}
	return nil
}

func rows(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestMemoryQuota_AppliesInsideApplyEpisodeAndRestore(t *testing.T) {
	s, db := memoryFixture(t, nil)
	quota := &testQuota{}
	s.cfg.Quota = quota
	ctx := t.Context()
	alpha := identity(t, s, "alpha", "owner-a", core.TrustOwner, "")
	add(t, s, alpha, "Kept", "first fact")
	if quota.calls != 1 || !quota.inTx {
		t.Fatalf("quota calls = %d, inside the transaction = %v", quota.calls, quota.inTx)
	}
	del := add(t, s, alpha, "Doomed", "second fact")
	var id string
	if err := db.QueryRowContext(ctx, "SELECT id FROM memories WHERE title = 'Doomed'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	deleted, err := s.Delete(ctx, alpha, id, "synthetic delete")
	if err != nil {
		t.Fatal(err)
	}
	_ = del
	quota.full = true
	if _, err := s.Apply(ctx, alpha, brainclient.MemoryOp{Action: brainclient.MemoryAdd, Content: "third fact", Provenance: core.TrustOwner}, "synthetic"); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("Apply with a full quota returned %v", err)
	}
	if _, err := s.AddEpisode(ctx, alpha, Episode{Title: "Day", Summary: "something happened", Provenance: core.TrustOwner}, "synthetic"); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("AddEpisode with a full quota returned %v", err)
	}
	if err := s.Undo(ctx, alpha, deleted); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("restoring from the trash with a full quota returned %v", err)
	}
	if rows(t, db, "memories") != 1 || rows(t, db, "episodes") != 0 || rows(t, db, "trash") != 1 {
		t.Fatalf("a refused write left rows behind: memories=%d episodes=%d trash=%d", rows(t, db, "memories"), rows(t, db, "episodes"), rows(t, db, "trash"))
	}
	quota.full = false
	if err := s.Undo(ctx, alpha, deleted); err != nil {
		t.Fatal(err)
	}
	if rows(t, db, "memories") != 2 || rows(t, db, "trash") != 0 {
		t.Fatalf("restore did not happen: memories=%d trash=%d", rows(t, db, "memories"), rows(t, db, "trash"))
	}
}

func TestMemoryUndo_CannotTouchAnotherProfile(t *testing.T) {
	s, db := memoryFixture(t, nil)
	ctx := t.Context()
	alpha := identity(t, s, "alpha", "owner-a", core.TrustOwner, "")
	beta := identity(t, s, "beta", "owner-b", core.TrustOwner, "")
	created := add(t, s, alpha, "Mine", "alpha fact")
	if err := s.Undo(ctx, beta, created); !errors.Is(err, ErrNotFound) {
		t.Fatalf("beta undoing alpha's add returned %v", err)
	}
	if rows(t, db, "memories") != 1 {
		t.Fatal("beta removed alpha's memory")
	}
	var id string
	if err := db.QueryRowContext(ctx, "SELECT id FROM memories").Scan(&id); err != nil {
		t.Fatal(err)
	}
	deleted, err := s.Delete(ctx, alpha, id, "synthetic delete")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Undo(ctx, beta, deleted); !errors.Is(err, ErrNotFound) {
		t.Fatalf("beta restoring alpha's deleted memory returned %v", err)
	}
	if rows(t, db, "memories") != 0 || rows(t, db, "trash") != 1 {
		t.Fatalf("cross-profile undo changed state: memories=%d trash=%d", rows(t, db, "memories"), rows(t, db, "trash"))
	}
}

func TestMemoryCorrectAndForget_ScrubHistoryTrashAndProposals(t *testing.T) {
	s, db := memoryFixture(t, nil)
	ctx := t.Context()
	alpha := identity(t, s, "alpha", "owner-a", core.TrustOwner, "")
	execSQL(t, db, "INSERT INTO contacts (id, created_at) VALUES ('c1', 1)")
	insert := func(id, content string) {
		execSQL(t, db, `INSERT INTO memories (id, scope, owner_profile, contact_id, title, content, provenance, valid_from, created_at, updated_at)
			VALUES (?, 'private', 'alpha', 'c1', 't', ?, 'customer', 1, 1, 1)`, id, content)
	}
	insert("keep", "wrong phone sentinel")
	insert("gone", "forgotten sentinel")
	// Change history with the old content, a trash entry and a proposal about each.
	if _, err := s.Delete(ctx, alpha, "gone", "synthetic delete"); err != nil {
		t.Fatal(err)
	}
	insert("gone2", "forgotten sentinel again")
	for _, target := range []string{"keep", "gone2"} {
		if _, err := s.Propose(ctx, alpha, Proposal{Op: brainclient.MemoryOp{Action: brainclient.MemoryUpdate, TargetID: target, Content: "edit"}, Reason: "synthetic"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Apply(ctx, alpha, brainclient.MemoryOp{Action: brainclient.MemoryUpdate, TargetID: "keep", Content: "newer wrong phone sentinel"}, "synthetic edit"); err != nil {
		t.Fatal(err)
	}
	mentions := func(table, column, text string) int {
		var n int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM "+table+" WHERE "+column+" LIKE ?", "%"+text+"%").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if mentions("changes", "before_json", "wrong phone sentinel") == 0 {
		t.Fatal("test setup: no change history to scrub")
	}
	if err := s.Correct(ctx, "c1", "keep", "right phone"); err != nil {
		t.Fatal(err)
	}
	var content string
	if err := db.QueryRowContext(ctx, "SELECT content FROM memories WHERE id = 'keep'").Scan(&content); err != nil || content != "right phone" {
		t.Fatalf("content = %q, err = %v", content, err)
	}
	if n := mentions("changes", "before_json", "wrong phone sentinel") + mentions("changes", "after_json", "wrong phone sentinel"); n != 0 {
		t.Fatalf("the incorrect content is still in the change history (%d)", n)
	}
	var proposals int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM memory_proposals WHERE target_id = 'keep'").Scan(&proposals); err != nil || proposals != 0 {
		t.Fatalf("proposals about the corrected item = %d, err = %v", proposals, err)
	}
	if err := s.Forget(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"memories", "episodes", "changes", "trash", "memory_proposals"} {
		if n := rows(t, db, table); n != 0 {
			t.Errorf("%s keeps %d rows after Forget", table, n)
		}
	}
}

func TestMemoryPropose_TaintForcesUntrustedProvenance(t *testing.T) {
	s, db := memoryFixture(t, nil)
	ctx := t.Context()
	alpha := identity(t, s, "alpha", "owner-a", core.TrustOwner, "")
	contact := identity(t, s, "alpha", "c1", core.TrustCustomer, "")
	for _, tc := range []struct {
		name    string
		id      core.Identity
		tainted bool
		want    string
	}{{"clean owner", alpha, false, "owner"}, {"tainted owner", alpha, true, "untrusted"}, {"clean customer", contact, false, "customer"}, {"tainted customer", contact, true, "untrusted"}} {
		p, err := s.Propose(ctx, tc.id, Proposal{Op: brainclient.MemoryOp{Action: brainclient.MemoryAdd, Content: tc.name, Provenance: core.TrustSystem}, Tainted: tc.tainted, Reason: "synthetic"})
		if err != nil {
			t.Fatal(err)
		}
		var got string
		if err := db.QueryRowContext(ctx, "SELECT provenance FROM memory_proposals WHERE id = ?", p).Scan(&got); err != nil || got != tc.want {
			t.Errorf("%s: provenance = %q, err = %v, want %q", tc.name, got, err, tc.want)
		}
	}
}

type judgeFunc func() (bool, error)

func (f judgeFunc) Answerable(context.Context, core.Identity, string, []Item) (bool, error) {
	return f()
}

func TestMemorySearch_JudgeFailsOpen(t *testing.T) {
	s, _ := memoryFixture(t, nil)
	ctx := t.Context()
	alpha := identity(t, s, "alpha", "owner-a", core.TrustOwner, "")
	add(t, s, alpha, "Harbour", "the old lighthouse keeper")
	for _, tc := range []struct {
		name  string
		judge Judge
		want  int
	}{
		{"no judge", nil, 1},
		{"says yes", judgeFunc(func() (bool, error) { return true, nil }), 1},
		{"says no", judgeFunc(func() (bool, error) { return false, nil }), 0},
		{"fails", judgeFunc(func() (bool, error) { return false, errors.New("gateway down") }), 1},
	} {
		s.cfg.Judge = tc.judge
		hits, err := s.Search(ctx, alpha, Query{Text: "lighthouse"})
		if err != nil || len(hits) != tc.want {
			t.Errorf("%s: hits = %d, err = %v, want %d", tc.name, len(hits), err, tc.want)
		}
	}
}

func TestGuardReply_AddsNoteOnlyWithoutAWriteInTheTurn(t *testing.T) {
	s, db := memoryFixture(t, nil)
	ctx := t.Context()
	execSQL(t, db, "INSERT INTO contacts (id, created_at) VALUES ('c1', 1)")
	execSQL(t, db, `INSERT INTO conversations (id, channel, account, chat_id, profile_id, principal_id, created_at, last_activity_at)
		VALUES ('conversation', 'synthetic', 'account', 'chat', 'alpha', 'c1', 1, 1)`)
	execSQL(t, db, "INSERT INTO turns (id, conversation_id, state, started_at) VALUES ('turn-1', 'conversation', 'done', 1), ('turn-2', 'conversation', 'done', 1)")
	execSQL(t, db, `INSERT INTO tool_calls (turn_id, call_id, tool, effect, args_hash, state, started_at)
		VALUES ('turn-2', 'call', 'memory_save', 'write_internal', 'h', 'done', 1), ('turn-1', 'call', 'memory_save', 'write_internal', 'h', 'failed', 1)`)
	id := identity(t, s, "alpha", "owner-a", core.TrustOwner, "conversation")
	const reply = "Claro, lo recordaré para la próxima vez."
	for _, tc := range []struct {
		turn, reply string
		note        bool
	}{
		{"turn-1", reply, true},                   // the only write failed
		{"turn-2", reply, false},                  // a write succeeded
		{"turn-1", "Hola, ¿en qué ayudo?", false}, // no claim
	} {
		id.Turn = core.TurnID(tc.turn)
		out, noted, err := GuardReply(ctx, db, id, tc.reply)
		if err != nil || noted != tc.note || (strings.HasSuffix(out, UnsavedNote) != tc.note) {
			t.Errorf("%s %q: noted = %v, out = %q, err = %v", tc.turn, tc.reply, noted, out, err)
		}
	}
}

func TestMemoryConsolidate_BacksOffWhenThePlanQuotaIsFull(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	s, db := memoryFixture(t, func() time.Time { return now })
	quota := &testQuota{full: true}
	s.cfg.Quota = quota
	execSQL(t, db, "INSERT INTO contacts (id, created_at) VALUES ('c1', 1)")
	execSQL(t, db, `INSERT INTO conversations (id, channel, account, chat_id, profile_id, principal_id, created_at, last_activity_at)
		VALUES ('conversation', 'synthetic', 'account', 'chat', 'alpha', 'c1', 1, 1)`)
	execSQL(t, db, `INSERT INTO messages (id, conversation_id, contact_id, role, parts_json, tainted, created_at)
		VALUES ('m1', 'conversation', 'c1', 'user', '[{"text":"synthetic fact","trust":"owner"}]', 0, 1)`)
	id := identity(t, s, "alpha", "c1", core.TrustOwner, "conversation")
	var extractions int
	b, err := NewConsolidator(ConsolidatorConfig{Store: s, TokenCap: -1, Extractor: extractionFunc(
		func(context.Context, brainclient.ExtractRequest) (brainclient.ExtractResponse, error) {
			extractions++
			return brainclient.ExtractResponse{Ops: []brainclient.MemoryOp{{Action: brainclient.MemoryAdd, Title: "Fact", Content: "synthetic fact"}}}, nil
		})})
	if err != nil {
		t.Fatal(err)
	}
	cursor := func() int {
		var seq int
		if err := db.QueryRow("SELECT consolidated_seq FROM conversations WHERE id = 'conversation'").Scan(&seq); err != nil {
			t.Fatal(err)
		}
		return seq
	}
	for i := range 3 {
		err := b.Consolidate(t.Context(), id)
		// The first refusal carries the quota error; later calls only back off.
		if !errors.Is(err, ErrQuotaFull) || (i == 0 && !errors.Is(err, core.ErrQuotaExceeded)) {
			t.Fatalf("Consolidate %d with a full quota returned %v", i, err)
		}
	}
	if extractions != 1 || cursor() != 0 || rows(t, db, "memories") != 0 {
		t.Fatalf("extractions = %d (want 1), cursor = %d (want 0), memories = %d", extractions, cursor(), rows(t, db, "memories"))
	}
	if err := b.ConsolidatePending(t.Context()); !errors.Is(err, ErrQuotaFull) || extractions != 1 {
		t.Fatalf("ConsolidatePending = %v, extractions = %d", err, extractions)
	}
	// Once the backoff passes and the quota has room, the pending messages go through.
	quota.full = false
	now = now.Add(quotaBackoff + time.Minute)
	if err := b.Consolidate(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if extractions != 2 || cursor() == 0 || rows(t, db, "memories") != 1 {
		t.Fatalf("after the backoff: extractions = %d, cursor = %d, memories = %d", extractions, cursor(), rows(t, db, "memories"))
	}
}
