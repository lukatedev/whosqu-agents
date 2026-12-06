package builtin

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"github.com/lukatedev/whosqu-agents/internal/memory"
	"github.com/lukatedev/whosqu-agents/internal/tools"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// taintWindow bounds how long earlier untrusted content of a conversation makes
// memory writes wait for approval.
const taintWindow = 24 * time.Hour

// tainted checks inherited taint and the P3 durable context and journal.
// SQL trust is text-encoded by core.Trust. Numeric values are accepted for
// earlier journal entries.
func tainted(ctx context.Context, d Deps, id core.Identity) (bool, error) {
	if tools.IsTainted(ctx) || id.EffectiveTrust() == core.TrustUntrusted {
		return true, nil
	}
	if d.DB == nil {
		return false, nil
	}
	var yes bool
	err := d.DB.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM messages m JOIN conversations c ON c.id = m.conversation_id
		WHERE m.conversation_id = ?1 AND c.profile_id = ?4 AND m.tainted = 1
		  AND (m.turn_id = ?2 OR (m.seq > c.reset_seq AND m.created_at >= ?3)))
		OR EXISTS (
			SELECT 1 FROM tool_calls tc JOIN turns t ON t.id = tc.turn_id
			WHERE t.id = ?2 AND t.conversation_id = ?1 AND tc.state IN ('done', 'failed')
			  AND json_extract(tc.result_json, '$.trust') IN ('untrusted', 'customer', 0, 1
				, CASE WHEN ?5 = 'owner' THEN 'staff' ELSE NULL END
				, CASE WHEN ?5 = 'owner' THEN 2 ELSE NULL END))`,
		id.Conversation, id.Turn, time.Now().Add(-taintWindow).UnixMilli(), id.Profile, id.EffectiveTrust().String()).Scan(&yes)
	if err != nil {
		return true, fmt.Errorf("builtin: taint: %w", err)
	}
	return yes, nil
}

// copied checks directly read chat exports as well as delegated excerpts.
func copied(ctx context.Context, d Deps, id core.Identity, content string) error {
	refusal := fmt.Errorf("%w: write it in your own words; it copies %d or more words of the source", errInput, tools.VerbatimWords)
	if d.CopyGuard.Copied(id, content) {
		return refusal
	}
	rows, err := d.DB.QueryContext(ctx, `SELECT IFNULL(json_extract(c.result_json, '$.content'), '') FROM tool_calls c
		JOIN turns t ON t.id = c.turn_id
		JOIN conversations conv ON conv.id = t.conversation_id
		WHERE c.tool = 'chat_import_read' AND c.state = 'done' AND conv.profile_id = ?
		  AND t.conversation_id = ? AND (t.id = ? OR (conv.principal_id = ? AND c.started_at >= ?))`,
		id.Profile, id.Conversation, id.Turn, id.Principal, time.Now().Add(-taintWindow).UnixMilli())
	if err != nil {
		return fmt.Errorf("builtin: excerpts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var excerpt string
		if err := rows.Scan(&excerpt); err != nil {
			return err
		}
		if tools.Copies(excerpt, content) {
			return refusal
		}
	}
	return rows.Err()
}

type memoryArgs struct {
	ID       string            `json:"id"`
	Action   string            `json:"action"`
	Kind     string            `json:"kind"`
	Title    string            `json:"title"`
	Content  string            `json:"content"`
	Tags     []string          `json:"tags"`
	Scope    brainclient.Scope `json:"scope"`
	Audience []core.ProfileID  `json:"audience"`
	Date     string            `json:"date"`
	Reason   string            `json:"reason"`
	Replace  bool              `json:"keep_history"`
	Approve  bool              `json:"approve"`
	ChangeID string            `json:"change_id"`
	Query    string            `json:"query"`
	Limit    int               `json:"limit"`
}

type itemView struct {
	ID        string            `json:"id"`
	Kind      string            `json:"kind"`
	Title     string            `json:"title,omitempty"`
	Content   string            `json:"content"`
	Tags      []string          `json:"tags,omitempty"`
	Scope     brainclient.Scope `json:"scope"`
	Owner     string            `json:"profile"`
	Source    string            `json:"source"`
	Date      string            `json:"date"`
	ValidTill string            `json:"replaced_on,omitempty"`
}

// items renders memories with the lowest trust among them.
func items(d Deps, in []memory.Item) answer {
	trust := core.TrustSystem
	out := make([]itemView, len(in))
	for i, m := range in {
		trust = min(trust, m.Provenance)
		out[i] = itemView{ID: m.ID, Kind: string(m.Layer), Title: m.Title, Content: m.Content, Tags: m.Tags, Scope: m.Scope,
			Owner: string(m.Owner), Source: m.Provenance.String(), Date: m.ValidFrom.In(d.Location).Format(time.DateOnly)}
		if !m.ValidTo.IsZero() {
			out[i].ValidTill = m.ValidTo.In(d.Location).Format(time.DateOnly)
		}
	}
	return answer{out, trust}
}

func memoryTools(d Deps) []core.Tool {
	id := str("Id of the memory or episode")
	why := str("Why, in one sentence")
	fields := func(extra map[string]any) map[string]any {
		m := map[string]any{
			"title": str("Short title"), "content": str("The fact or account, in your own words"), "tags": list("Keywords"),
			"scope": str("Who may read it: private (this profile), shared (listed profiles), team (every non-public profile), public (every profile)",
				"private", "shared", "team", "public"),
			"audience": list("Profile ids, only with scope shared"),
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	// propose files a change for an owner to decide.
	propose := func(ctx context.Context, caller core.Identity, p memory.Proposal) (answer, error) {
		dirty, err := tainted(ctx, d, caller)
		if err != nil {
			return answer{}, err
		}
		p.Tainted = dirty || caller.EffectiveTrust() < core.TrustOwner
		if p.Tainted {
			p.Op.Provenance = core.TrustUntrusted
		}
		pid, err := d.Memory.Propose(ctx, caller, p)
		if err != nil {
			return answer{}, err
		}
		return ok(map[string]string{"proposal_id": pid, "status": "pending approval by an owner; nothing was changed yet"})
	}
	saved := func(change string, err error) (answer, error) {
		if err != nil {
			return answer{}, err
		}
		return ok(map[string]string{"change_id": change, "status": "saved"})
	}
	// direct says whether a write applies now: below owner trust it fails in the
	// store, and with untrusted content in context it becomes a proposal.
	direct := func(ctx context.Context, caller core.Identity) (bool, error) {
		if caller.EffectiveTrust() < core.TrustOwner {
			return false, memory.ErrNeedsApproval
		}
		t, err := tainted(ctx, d, caller)
		return !t, err
	}
	operation := func(ctx context.Context, a memoryArgs, action brainclient.MemoryAction, caller core.Identity) (brainclient.MemoryOp, error) {
		if err := copied(ctx, d, caller, a.Title+" "+a.Content); err != nil {
			return brainclient.MemoryOp{}, err
		}
		op := brainclient.MemoryOp{Action: action, TargetID: a.ID, Title: a.Title, Content: a.Content, Tags: a.Tags, Scope: a.Scope,
			Audience: a.Audience, Provenance: caller.EffectiveTrust(), SourceRef: "conversation:" + string(caller.Conversation)}
		if a.Date != "" {
			t, err := time.ParseInLocation(time.DateOnly, a.Date, d.Location)
			if err != nil {
				return op, fmt.Errorf("%w: date must be YYYY-MM-DD", errInput)
			}
			op.ValidFrom = &t
		}
		return op, nil
	}

	return []core.Tool{
		define("memory_search", "Search remembered facts and past episodes visible to you.", core.EffectRead, core.TrustUntrusted, true, true,
			object([]string{"query"}, map[string]any{"query": str("What to look for"), "limit": integer("At most 20"),
				"kind": str("Limit to one kind", "semantic", "episodic")}),
			func(ctx context.Context, caller core.Identity, a memoryArgs) (answer, error) {
				q := memory.Query{Text: a.Query, Limit: min(a.Limit, 20)}
				if a.Kind != "" {
					q.Layers = []memory.Layer{memory.Layer(a.Kind)}
				}
				found, err := d.Memory.Search(ctx, caller, q)
				if err != nil {
					return answer{}, err
				}
				return items(d, found), nil
			}),
		define("memory_read", "Read one memory or episode by id.", core.EffectRead, core.TrustUntrusted, true, true, object([]string{"id"}, map[string]any{"id": id}),
			func(ctx context.Context, caller core.Identity, a memoryArgs) (answer, error) {
				m, err := d.Memory.Get(ctx, caller, a.ID)
				if err != nil {
					return answer{}, err
				}
				return items(d, []memory.Item{m}), nil
			}),
		define("memory_save", "Save a new fact (kind semantic) or a dated account of something that happened (kind episodic). "+
			"Only say you will remember something after this succeeds. Owners only; others use memory_propose.", core.EffectWriteSensitive, core.TrustOwner, false, false,
			object([]string{"content", "reason"}, fields(map[string]any{"reason": why,
				"kind": str("Default semantic", "semantic", "episodic"), "date": str("YYYY-MM-DD when it happened or became true")})),
			func(ctx context.Context, caller core.Identity, a memoryArgs) (answer, error) {
				op, err := operation(ctx, a, brainclient.MemoryAdd, caller)
				if err != nil {
					return answer{}, err
				}
				op.TargetID = ""
				now, err := direct(ctx, caller)
				if err != nil {
					return answer{}, err
				}
				if !now {
					op.Provenance = core.TrustUntrusted
					return propose(ctx, caller, memory.Proposal{Op: op, Reason: a.Reason})
				}
				if a.Kind == string(memory.Episodic) {
					e := memory.Episode{Title: a.Title, Summary: a.Content, Tags: a.Tags, Scope: a.Scope, Audience: a.Audience,
						Provenance: caller.EffectiveTrust(), SourceRef: op.SourceRef}
					if op.ValidFrom != nil {
						e.OccurredAt = *op.ValidFrom
					}
					return saved(d.Memory.AddEpisode(ctx, caller, e, a.Reason))
				}
				return saved(d.Memory.Apply(ctx, caller, op, a.Reason))
			}),
		define("memory_correct", "Correct a fact. Use keep_history when it was true before and changed; otherwise it is rewritten. "+
			"Omitted fields stay. Returns a change_id for memory_undo.", core.EffectWriteSensitive, core.TrustOwner, false, false,
			object([]string{"id", "reason"}, fields(map[string]any{"id": id, "reason": why, "date": str("YYYY-MM-DD from which the new fact holds"),
				"keep_history": map[string]any{"type": "boolean", "description": "Keep the old fact as history"}})),
			func(ctx context.Context, caller core.Identity, a memoryArgs) (answer, error) {
				action := brainclient.MemoryUpdate
				if a.Replace {
					action = brainclient.MemorySupersede
				}
				op, err := operation(ctx, a, action, caller)
				if err != nil {
					return answer{}, err
				}
				now, err := direct(ctx, caller)
				if err != nil {
					return answer{}, err
				}
				if !now {
					op.Provenance = core.TrustUntrusted
					return propose(ctx, caller, memory.Proposal{Op: op, Reason: a.Reason})
				}
				return saved(d.Memory.Apply(ctx, caller, op, a.Reason))
			}),
		define("memory_delete", "Delete a memory or episode that is wrong or that the owner asks to remove. It goes to the trash "+
			"and memory_undo restores it.", core.EffectWriteSensitive, core.TrustOwner, false, false, object([]string{"id", "reason"}, map[string]any{"id": id, "reason": why}),
			func(ctx context.Context, caller core.Identity, a memoryArgs) (answer, error) {
				now, err := direct(ctx, caller)
				if err != nil {
					return answer{}, err
				}
				if !now {
					return propose(ctx, caller, memory.Proposal{Op: brainclient.MemoryOp{TargetID: a.ID, Provenance: core.TrustUntrusted}, Delete: true, Reason: a.Reason})
				}
				return saved(d.Memory.Delete(ctx, caller, a.ID, a.Reason))
			}),
		define("memory_undo", "Undo the latest change to an item, given its change_id.", core.EffectExternal, core.TrustOwner, false, false,
			object([]string{"change_id"}, map[string]any{"change_id": str("Id returned by the change")}),
			func(ctx context.Context, caller core.Identity, a memoryArgs) (answer, error) {
				if err := d.Memory.Undo(ctx, caller, a.ChangeID); err != nil {
					return answer{}, err
				}
				return ok("undone")
			}),
		define("memory_propose", "Propose adding, correcting or deleting a memory. An owner decides; nothing changes until then.", core.EffectWriteInternal, core.TrustUntrusted, false, false,
			object([]string{"action", "reason"}, fields(map[string]any{"id": id, "reason": why, "action": str("What to do", "add", "update", "supersede", "delete")})),
			func(ctx context.Context, caller core.Identity, a memoryArgs) (answer, error) {
				actions := map[string]brainclient.MemoryAction{"add": brainclient.MemoryAdd, "update": brainclient.MemoryUpdate, "supersede": brainclient.MemorySupersede, "delete": ""}
				action, ok := actions[a.Action]
				if !ok {
					return answer{}, errInput
				}
				op, err := operation(ctx, a, action, caller)
				if err != nil {
					return answer{}, err
				}
				return propose(ctx, caller, memory.Proposal{Op: op, Delete: a.Action == "delete", Reason: a.Reason})
			}),
		define("memory_pending", "List memory proposals waiting for a decision.", core.EffectRead, core.TrustOwner, false, false, object(nil, map[string]any{}),
			func(ctx context.Context, caller core.Identity, _ memoryArgs) (answer, error) {
				pending, err := d.Memory.Pending(ctx, caller)
				if err != nil {
					return answer{}, err
				}
				trust := core.TrustSystem
				var out []map[string]any
				for _, p := range pending {
					provenance := p.Op.Provenance
					if provenance < core.TrustOwner {
						provenance = core.TrustUntrusted
					}
					trust = min(trust, provenance)
					action := strings.ToLower(string(p.Op.Action))
					if p.Delete {
						action = "delete"
					}
					out = append(out, map[string]any{"proposal_id": p.ID, "action": action, "id": p.Op.TargetID, "title": p.Op.Title,
						"content": p.Op.Content, "scope": p.Op.Scope, "reason": p.Reason, "from_profile": p.Profile})
				}
				if out == nil {
					return ok("no pending proposals")
				}
				return answer{out, trust}, nil
			}),
		// External: with untrusted content in context it needs human approval.
		define("memory_decide", "Approve or reject a pending memory proposal. Only after the owner says so.", core.EffectExternal, core.TrustOwner, false, false,
			object([]string{"id", "approve", "reason"}, map[string]any{"id": str("proposal_id"), "reason": why,
				"approve": map[string]any{"type": "boolean"}}),
			func(ctx context.Context, caller core.Identity, a memoryArgs) (answer, error) {
				change, err := d.Memory.Decide(ctx, caller, a.ID, a.Approve, a.Reason)
				if err != nil {
					return answer{}, err
				}
				if !a.Approve {
					return ok("rejected")
				}
				return ok(map[string]string{"change_id": change, "status": "approved and applied"})
			}),
	}
}
