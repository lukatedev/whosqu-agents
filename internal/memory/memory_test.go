package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"modernc.org/sqlite"
)

const testTenant core.TenantID = "synthetic"

func memoryFixture(t *testing.T, now func() time.Time) (*DB, *sql.DB) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "agent.db")+
		"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	files, err := migrations.AgentFiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		execSQL(t, db, file.SQL)
	}
	profiles := map[core.ProfileID]core.Profile{
		"alpha": {ID: "alpha", TenantID: testTenant, Kind: core.ProfileOwner},
		"beta":  {ID: "beta", TenantID: testTenant, Kind: core.ProfileOwner},
		"guest": {ID: "guest", TenantID: testTenant, Kind: core.ProfilePublic},
	}
	s, err := New(Config{DB: db, Tenant: testTenant, Profiles: profiles, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	return s, db
}

func identity(t *testing.T, s *DB, profile core.ProfileID, principal core.PrincipalID, trust core.Trust, conv core.ConversationID) core.Identity {
	t.Helper()
	id, err := core.NewIdentity(testTenant, s.cfg.Profiles[profile], principal, trust, core.OriginDirect, conv, "")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func execSQL(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryDecide_RejectsCrossProfileUpdateSupersedeDelete(t *testing.T) {
	s, db := memoryFixture(t, nil)
	ctx := t.Context()
	alpha := identity(t, s, "alpha", "owner-a", core.TrustOwner, "")
	beta := identity(t, s, "beta", "owner-b", core.TrustOwner, "")
	for _, scope := range []string{"public", "team"} {
		t.Run(scope, func(t *testing.T) {
			execSQL(t, db, `INSERT INTO memories (id, scope, owner_profile, content, provenance, valid_from, created_at, updated_at)
				VALUES (?, ?, 'alpha', 'original fact', 'owner', 1, 1, 1)`, scope, scope)
			before, err := s.Get(ctx, beta, scope)
			if err != nil {
				t.Fatalf("the foreign target must be visible: %v", err)
			}
			for _, tc := range []struct {
				name   string
				action brainclient.MemoryAction
			}{{"update", brainclient.MemoryUpdate}, {"supersede", brainclient.MemorySupersede}, {"delete", ""}} {
				t.Run(tc.name, func(t *testing.T) {
					p := Proposal{Op: brainclient.MemoryOp{Action: tc.action, TargetID: scope, Content: "replacement", Provenance: core.TrustOwner},
						Delete: tc.name == "delete", Reason: "synthetic proposal"}
					if _, err := s.Propose(ctx, beta, p); !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrForbidden) {
						t.Fatalf("cross-profile Propose returned %v", err)
					}
					legitimate, err := s.Propose(ctx, alpha, p)
					if err != nil {
						t.Fatal(err)
					}
					assertDenied := func(proposal string) {
						t.Helper()
						if _, err := s.Decide(ctx, beta, proposal, true, "synthetic approval"); !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrForbidden) {
							t.Fatalf("cross-profile Decide returned %v", err)
						}
						var state string
						if err := db.QueryRowContext(ctx, "SELECT state FROM memory_proposals WHERE id = ?", proposal).Scan(&state); err != nil || state != "pending" {
							t.Fatalf("proposal state = %q, err = %v", state, err)
						}
					}
					assertDenied(legitimate)
					// Model a preexisting proposal from Beta so Decide must check target ownership independently.
					legacy := "legacy-" + scope + "-" + tc.name
					execSQL(t, db, `INSERT INTO memory_proposals (id, action, target_id, op_json, reason, proposer_profile, provenance, created_at)
						SELECT ?, action, target_id, op_json, reason, 'beta', provenance, created_at FROM memory_proposals WHERE id = ?`, legacy, legitimate)
					assertDenied(legacy)
					after, err := s.Get(ctx, alpha, scope)
					if err != nil || !reflect.DeepEqual(after, before) {
						t.Fatalf("target changed: before=%+v after=%+v err=%v", before, after, err)
					}
					var changes int
					if err := db.QueryRowContext(ctx, "SELECT count(*) FROM changes").Scan(&changes); err != nil || changes != 0 {
						t.Fatalf("unexpected mutations: changes = %d, err = %v", changes, err)
					}
				})
			}
		})
	}
}

func TestMemoryVisible_NeverExposesUntrustedNullContactRowsToGuests(t *testing.T) {
	s, db := memoryFixture(t, nil)
	for _, provenance := range []string{"untrusted", "owner"} {
		execSQL(t, db, `INSERT INTO memories (id, scope, owner_profile, content, provenance, pinned, valid_from, created_at, updated_at)
			VALUES (?, 'public', 'alpha', 'ceramic lighthouse', ?, 1, 1, 1, 1)`, provenance, provenance)
		execSQL(t, db, `INSERT INTO episodes (id, scope, owner_profile, summary, provenance, occurred_at, created_at)
			VALUES (?, 'public', 'alpha', 'ceramic lighthouse', ?, 1, 1)`, provenance+"-episode", provenance)
	}
	for _, trust := range []core.Trust{core.TrustCustomer, core.TrustUntrusted} {
		t.Run(trust.String(), func(t *testing.T) {
			id := identity(t, s, "guest", "visitor", trust, "")
			for _, layer := range []Layer{Semantic, Episodic} {
				want, hidden := "owner", "untrusted"
				if layer == Episodic {
					want, hidden = "owner-episode", "untrusted-episode"
				}
				hits, err := s.Search(t.Context(), id, Query{Text: "ceramic lighthouse", Layers: []Layer{layer}})
				if err != nil || len(hits) != 1 || hits[0].ID != want {
					t.Fatalf("%s search = %+v, err = %v", layer, hits, err)
				}
				if _, err := s.Get(t.Context(), id, hidden); !errors.Is(err, ErrNotFound) {
					t.Fatalf("Get(%q) returned %v", hidden, err)
				}
			}
			pinned, err := s.Pinned(t.Context(), id, 100)
			if err != nil || len(pinned) != 1 || pinned[0].ID != "owner" {
				t.Fatalf("Pinned = %+v, err = %v", pinned, err)
			}
		})
	}
}

func TestMemoryContactDelete_RefusesOrphanedNullContactLeak(t *testing.T) {
	s, db := memoryFixture(t, nil)
	ctx := t.Context()
	contact := identity(t, s, "alpha", "c1", core.TrustCustomer, "")
	_, err := s.Propose(ctx, contact, Proposal{Op: brainclient.MemoryOp{Action: brainclient.MemoryAdd, Content: "contact note", Provenance: core.TrustCustomer}, Reason: "contact creation"})
	if err != nil {
		t.Fatal(err)
	}
	var salt []byte
	if err := db.QueryRowContext(ctx, "SELECT audit_hmac_salt FROM contacts WHERE id = 'c1'").Scan(&salt); err != nil || len(salt) != 16 {
		t.Fatalf("new contact audit salt length = %d, err = %v", len(salt), err)
	}
	execSQL(t, db, `INSERT INTO memories (id, scope, owner_profile, contact_id, content, provenance, valid_from, created_at, updated_at)
		VALUES ('personal', 'public', 'alpha', 'c1', 'ceramic lighthouse', 'owner', 1, 1, 1)`)
	_, err = db.ExecContext(ctx, "DELETE FROM contacts WHERE id = 'c1'")
	var constraint *sqlite.Error
	// SQLite implements RESTRICT with a trigger and reports SQLITE_CONSTRAINT_TRIGGER (1811).
	if !errors.As(err, &constraint) || (constraint.Code() != 1811 && constraint.Code() != 787) {
		t.Fatalf("raw contact delete = %v, want foreign-key constraint", err)
	}
	var gotContact string
	if err := db.QueryRowContext(ctx, "SELECT contact_id FROM memories WHERE id = 'personal'").Scan(&gotContact); err != nil || gotContact != "c1" {
		t.Fatalf("contact_id = %q, err = %v", gotContact, err)
	}
	guest := identity(t, s, "guest", "other-contact", core.TrustCustomer, "")
	if _, err := s.Get(ctx, guest, "personal"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("personal memory visible to guest: %v", err)
	}
	if err := s.Forget(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, "DELETE FROM contacts WHERE id = 'c1'")
	if _, err := s.Get(ctx, identity(t, s, "alpha", "owner", core.TrustOwner, ""), "personal"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("personal memory persisted after Forget: %v", err)
	}
}

type extractionFunc func(context.Context, brainclient.ExtractRequest) (brainclient.ExtractResponse, error)

func (f extractionFunc) Extract(ctx context.Context, req brainclient.ExtractRequest) (brainclient.ExtractResponse, error) {
	return f(ctx, req)
}

func TestMemoryConsolidate_DrainsMultipleBatchesAndDefersTokenCap(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	s, db := memoryFixture(t, func() time.Time { return now })
	id := identity(t, s, "alpha", "c1", core.TrustOwner, "conversation")
	execSQL(t, db, "INSERT INTO contacts (id, created_at) VALUES ('c1', 1)")
	execSQL(t, db, `INSERT INTO conversations (id, channel, account, chat_id, profile_id, principal_id, created_at, last_activity_at)
		VALUES ('conversation', 'synthetic', 'account', 'chat', 'alpha', 'c1', 1, 1)`)
	appendMessages := func(first, last int) {
		t.Helper()
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		for i := first; i <= last; i++ {
			text, tainted := "synthetic fact", i == 2
			if tainted {
				text = "tainted sentinel"
			}
			parts, err := json.Marshal([]core.Part{{Text: text, Trust: core.TrustOwner}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO messages (id, conversation_id, contact_id, role, parts_json, tainted, created_at)
				VALUES (?, 'conversation', 'c1', 'user', ?, ?, 1)`, fmt.Sprint(i), string(parts), tainted); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	var calls []int
	b, err := NewConsolidator(ConsolidatorConfig{Store: s, TokenCap: 3000, Extractor: extractionFunc(
		func(_ context.Context, req brainclient.ExtractRequest) (brainclient.ExtractResponse, error) {
			for _, msg := range req.Messages {
				for _, part := range msg.Parts {
					if part.Text != "synthetic fact" {
						t.Fatalf("tainted input reached extractor: %q", part.Text)
					}
				}
			}
			calls = append(calls, len(req.Messages))
			return brainclient.ExtractResponse{Episode: "synthetic episode"}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	assertState := func(wantSeq int, wantCalls []int) {
		t.Helper()
		var seq, episodes int
		if err := db.QueryRow("SELECT consolidated_seq FROM conversations WHERE id = 'conversation'").Scan(&seq); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow("SELECT count(*) FROM episodes").Scan(&episodes); err != nil {
			t.Fatal(err)
		}
		if seq != wantSeq || !reflect.DeepEqual(calls, wantCalls) || episodes != len(wantCalls) {
			t.Fatalf("seq=%d calls=%v episodes=%d; want seq=%d calls=%v episodes=%d", seq, calls, episodes, wantSeq, wantCalls, len(wantCalls))
		}
	}
	appendMessages(1, 2*maxMessages+3)
	if err := b.Consolidate(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	assertState(2*maxMessages+3, []int{maxMessages - 1, maxMessages, 3})

	appendMessages(2*maxMessages+4, 2*maxMessages+5)
	execSQL(t, db, `INSERT INTO usage (day, profile_id, model, purpose, input_tokens, price_date, created_at)
		VALUES (?, 'alpha', 'synthetic', 'consolidation', 3000, '2026-01-01', 1)`, now.Format(time.DateOnly))
	if err := b.Consolidate(t.Context(), id); !errors.Is(err, ErrTokenCap) {
		t.Fatalf("capped consolidation returned %v", err)
	}
	execSQL(t, db, "DELETE FROM usage")
	if err := b.Consolidate(t.Context(), id); !errors.Is(err, ErrTokenCap) {
		t.Fatalf("same-day retry returned %v", err)
	}
	assertState(2*maxMessages+3, []int{maxMessages - 1, maxMessages, 3})
	now = now.AddDate(0, 0, 1)
	if err := b.Consolidate(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	assertState(2*maxMessages+5, []int{maxMessages - 1, maxMessages, 3, 2})
}
