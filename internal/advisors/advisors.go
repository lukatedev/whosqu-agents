// Package advisors assigns a new handoff to one of the staff advisors of an
// agent. Assignment is opt-in (no advisors configured means no assignment),
// deterministic and made in SQL: an advisor must be a staff contact of this
// agent's database, must have room under max_open, and the capacity check and
// the write are one statement, so concurrent handoffs never overfill an advisor.
// It never reads message text.
package advisors

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Strategy picks the advisor among the eligible ones.
type Strategy string

// Strategies.
const (
	RoundRobin Strategy = "round_robin" // next eligible advisor after the last one assigned
	LeastOpen  Strategy = "least_open"  // fewest open assigned handoffs; ties keep config order
	ByTag      Strategy = "by_tag"      // advisor sharing a tag with the contact; else least_open
)

// VIPTag marks an advisor that high-priority handoffs prefer.
const VIPTag = "vip"

// stateRR is the agent_state key holding the last principal of round_robin.
const stateRR = "advisors:rr"

// ErrNoHandoff means the conversation has no active handoff to assign.
var ErrNoHandoff = errors.New("advisors: the conversation is not with a person")

// ParseStrategy validates a strategy name; empty means least_open.
func ParseStrategy(s string) (Strategy, error) {
	switch Strategy(s) {
	case "":
		return LeastOpen, nil
	case RoundRobin, LeastOpen, ByTag:
		return Strategy(s), nil
	}
	return "", fmt.Errorf("advisors: unknown strategy %q (want round_robin, least_open or by_tag)", s)
}

// Advisor is a staff contact that can hold handoffs.
type Advisor struct {
	Principal core.PrincipalID
	Name      string
	Tags      []string
	// MaxOpen caps the open handoffs assigned to the advisor; 0 means no cap.
	MaxOpen int
}

func (a Advisor) hasTag(tag string) bool {
	return slices.Contains(a.Tags, tag)
}

// Request describes the handoff being assigned. The handoff priority and the
// contact's tags are read from the database; Tags adds routing tags (skills).
type Request struct {
	Tags []string
}

// Router assigns handoffs of one agent database.
type Router struct {
	db       *sql.DB
	strategy Strategy
	list     []Advisor
}

// New returns a router. Advisors need a principal, a non-negative max_open and
// a unique principal; tags are lower-cased. An empty list is valid and never assigns.
func New(db *sql.DB, strategy Strategy, list []Advisor) (*Router, error) {
	if db == nil {
		return nil, errors.New("advisors: database is required")
	}
	if _, err := ParseStrategy(string(strategy)); err != nil {
		return nil, err
	}
	if strategy == "" {
		strategy = LeastOpen
	}
	seen := map[core.PrincipalID]bool{}
	out := make([]Advisor, len(list))
	for i, a := range list {
		if a.Principal == "" || seen[a.Principal] {
			return nil, fmt.Errorf("advisors: advisor %d needs a unique principal", i)
		}
		if a.MaxOpen < 0 {
			return nil, fmt.Errorf("advisors: advisor %d: max_open cannot be negative", i)
		}
		seen[a.Principal] = true
		a.Tags = normTags(a.Tags)
		out[i] = a
	}
	return &Router{db: db, strategy: strategy, list: out}, nil
}

func normTags(in []string) []string {
	var out []string
	for _, t := range in {
		if t = strings.ToLower(strings.TrimSpace(t)); t != "" && !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

// Assign gives the active handoff of conv to an advisor. It reports false with
// no error when nobody can take it (no advisors, none staff, all full): the
// handoff stays unassigned. An already assigned handoff is returned unchanged
// (second value false).
func (r *Router) Assign(ctx context.Context, conv core.ConversationID, req Request) (Advisor, bool, error) {
	if len(r.list) == 0 {
		return Advisor{}, false, nil
	}
	var priority, assigned, contact string
	err := r.db.QueryRowContext(ctx, `SELECT h.priority, h.assigned_to, c.principal_id
		FROM handoffs h JOIN conversations c ON c.id = h.conversation_id WHERE h.conversation_id = ?`, string(conv)).
		Scan(&priority, &assigned, &contact)
	if errors.Is(err, sql.ErrNoRows) {
		return Advisor{}, false, ErrNoHandoff
	}
	if err != nil {
		return Advisor{}, false, fmt.Errorf("advisors: assign: %w", err)
	}
	if assigned != "" {
		return r.byPrincipal(assigned), false, nil
	}
	open, err := r.openCounts(ctx)
	if err != nil {
		return Advisor{}, false, err
	}
	staff, err := r.staffSet(ctx)
	if err != nil {
		return Advisor{}, false, err
	}
	var eligible []Advisor
	for _, a := range r.list {
		if staff[a.Principal] && (a.MaxOpen == 0 || open[a.Principal] < a.MaxOpen) {
			eligible = append(eligible, a)
		}
	}
	if priority == "high" {
		var vip []Advisor
		for _, a := range eligible {
			if a.hasTag(VIPTag) {
				vip = append(vip, a)
			}
		}
		if len(vip) > 0 {
			eligible = vip
		}
	}
	order, err := r.order(ctx, eligible, open, contact, req)
	if err != nil {
		return Advisor{}, false, err
	}
	for _, a := range order {
		ok, err := r.claim(ctx, conv, a)
		if err != nil {
			return Advisor{}, false, err
		}
		if ok {
			if r.strategy == RoundRobin {
				// The claim already committed; a stale cursor only skews the next
				// pick, so the assignment still gets its audit, event and notice.
				_ = r.setCursor(ctx, a.Principal)
			}
			return a, true, nil
		}
	}
	return Advisor{}, false, nil
}

// claim assigns the handoff in one statement that re-checks, atomically, that
// it is still unassigned, that the advisor is a staff contact and that the
// advisor still has room.
func (r *Router) claim(ctx context.Context, conv core.ConversationID, a Advisor) (bool, error) {
	res, err := r.db.ExecContext(ctx, `UPDATE handoffs SET assigned_to = ?
		WHERE conversation_id = ? AND assigned_to = ''
		AND EXISTS (SELECT 1 FROM contacts WHERE id = ? AND trust = 'staff')
		AND (? = 0 OR (SELECT COUNT(*) FROM handoffs WHERE assigned_to = ?) < ?)`,
		string(a.Principal), string(conv), string(a.Principal), a.MaxOpen, string(a.Principal), a.MaxOpen)
	if err != nil {
		return false, fmt.Errorf("advisors: assign: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (r *Router) order(ctx context.Context, eligible []Advisor, open map[core.PrincipalID]int, contact string, req Request) ([]Advisor, error) {
	out := slices.Clone(eligible)
	byLeast := func(list []Advisor) {
		sort.SliceStable(list, func(i, j int) bool { return open[list[i].Principal] < open[list[j].Principal] })
	}
	switch r.strategy {
	case RoundRobin:
		last, err := r.cursor(ctx)
		if err != nil {
			return nil, err
		}
		// Rotate the configured order so the advisor after the last one comes first.
		pos := -1
		for i, a := range r.list {
			if a.Principal == last {
				pos = i
			}
		}
		rank := func(p core.PrincipalID) int {
			for i, a := range r.list {
				if a.Principal == p {
					return (i - pos - 1 + len(r.list)) % len(r.list)
				}
			}
			return len(r.list)
		}
		sort.SliceStable(out, func(i, j int) bool { return rank(out[i].Principal) < rank(out[j].Principal) })
	case ByTag:
		want, err := r.contactTags(ctx, contact, req.Tags)
		if err != nil {
			return nil, err
		}
		var match, rest []Advisor
		for _, a := range out {
			if slices.ContainsFunc(a.Tags, func(t string) bool { return slices.Contains(want, t) }) {
				match = append(match, a)
			} else {
				rest = append(rest, a)
			}
		}
		byLeast(match)
		byLeast(rest)
		out = append(match, rest...)
	default:
		byLeast(out)
	}
	return out, nil
}

func (r *Router) contactTags(ctx context.Context, contact string, extra []string) ([]string, error) {
	want := normTags(extra)
	if contact == "" {
		return want, nil
	}
	rows, err := r.db.QueryContext(ctx, "SELECT tag FROM contact_tags WHERE contact_id = ?", contact)
	if err != nil {
		return nil, fmt.Errorf("advisors: tags: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, fmt.Errorf("advisors: tags: %w", err)
		}
		want = append(want, strings.ToLower(t))
	}
	return want, rows.Err()
}

func (r *Router) openCounts(ctx context.Context) (map[core.PrincipalID]int, error) {
	rows, err := r.db.QueryContext(ctx, "SELECT assigned_to, COUNT(*) FROM handoffs WHERE assigned_to != '' GROUP BY assigned_to")
	if err != nil {
		return nil, fmt.Errorf("advisors: open counts: %w", err)
	}
	defer rows.Close()
	out := map[core.PrincipalID]int{}
	for rows.Next() {
		var p string
		var n int
		if err := rows.Scan(&p, &n); err != nil {
			return nil, fmt.Errorf("advisors: open counts: %w", err)
		}
		out[core.PrincipalID(p)] = n
	}
	return out, rows.Err()
}

// staffSet returns the configured advisors that are staff contacts of this
// database. Anyone else (customer, owner, unknown) is skipped: fail closed.
func (r *Router) staffSet(ctx context.Context) (map[core.PrincipalID]bool, error) {
	out := map[core.PrincipalID]bool{}
	for _, a := range r.list {
		var trust string
		err := r.db.QueryRowContext(ctx, "SELECT trust FROM contacts WHERE id = ?", string(a.Principal)).Scan(&trust)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("advisors: staff check: %w", err)
		}
		out[a.Principal] = trust == "staff"
	}
	return out, nil
}

func (r *Router) byPrincipal(p string) Advisor {
	for _, a := range r.list {
		if string(a.Principal) == p {
			return a
		}
	}
	return Advisor{Principal: core.PrincipalID(p)}
}

func (r *Router) cursor(ctx context.Context) (core.PrincipalID, error) {
	var v string
	err := r.db.QueryRowContext(ctx, "SELECT value FROM agent_state WHERE key = ?", stateRR).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return core.PrincipalID(v), err
}

func (r *Router) setCursor(ctx context.Context, p core.PrincipalID) error {
	_, err := r.db.ExecContext(ctx, `INSERT INTO agent_state (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, stateRR, string(p))
	return err
}
