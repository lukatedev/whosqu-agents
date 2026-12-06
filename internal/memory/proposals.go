package memory

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"strings"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const maxPendingPerContact = 20

// stored is the op_json of a proposal. Base is the version of the target the
// proposer saw: an approval of a stale proposal is refused.
type stored struct {
	Op   brainclient.MemoryOp `json:"op"`
	Base int64                `json:"base,omitempty"`
}

// Propose implements Store.
func (s *DB) Propose(ctx context.Context, id core.Identity, p Proposal) (proposal string, err error) {
	if err := s.check(id); err != nil {
		return "", err
	}
	if strings.TrimSpace(p.Reason) == "" {
		return "", fmt.Errorf("%w: a reason is required", ErrInvalid)
	}
	op := p.Op
	op.Provenance = min(op.Provenance, id.EffectiveTrust())
	if p.Tainted {
		op.Provenance = core.TrustUntrusted
	}
	err = s.tx(ctx, id, func(tx *sql.Tx) ([]record, error) {
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM memory_proposals WHERE state = 'pending' AND proposer_profile = ? AND IFNULL(proposer_contact, '') = ?",
			string(id.Profile), string(id.Principal)).Scan(&n); err != nil {
			return nil, fmt.Errorf("memory: propose: %w", err)
		}
		if n >= maxPendingPerContact {
			return nil, fmt.Errorf("%w: too many pending proposals", ErrForbidden)
		}
		v := stored{Op: op}
		action := "add"
		switch {
		case p.Delete:
			action = "delete"
		case op.Action == brainclient.MemoryUpdate || op.Action == brainclient.MemorySupersede:
			action = "update"
		case op.Action != brainclient.MemoryAdd:
			return nil, fmt.Errorf("%w: unknown action", ErrInvalid)
		}
		var target *record
		if action == "add" {
			if op.TargetID != "" {
				return nil, ErrInvalid
			}
		} else {
			r, err := s.own(ctx, tx, id, op.TargetID)
			if err != nil {
				return nil, err
			}
			if r.ValidTo != nil {
				return nil, ErrConflict
			}
			v.Base = r.UpdatedAt
			target = &r
		}
		if action != "delete" {
			if _, err := s.semantic(op, target); err != nil {
				return nil, err
			}
		} else {
			v.Op = brainclient.MemoryOp{TargetID: op.TargetID, Provenance: op.Provenance}
		}
		if err := s.ensureContact(ctx, tx, id.Principal); err != nil {
			return nil, err
		}
		b, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("memory: propose: %w", err)
		}
		proposal = newID("prop")
		_, err = tx.ExecContext(ctx, `INSERT INTO memory_proposals (id, action, target_id, op_json, reason, proposer_profile,
			proposer_contact, provenance, created_at) VALUES (?, ?, NULLIF(?, ''), ?, ?, ?, NULLIF(?, ''), ?, ?)`,
			proposal, action, v.Op.TargetID, string(b), strings.TrimSpace(p.Reason), string(id.Profile),
			string(id.Principal), op.Provenance.String(), s.cfg.Now().UnixMilli())
		if err != nil {
			return nil, fmt.Errorf("memory: propose: %w", err)
		}
		return nil, nil
	})
	return proposal, err
}

// Pending implements Store.
func (s *DB) Pending(ctx context.Context, id core.Identity) ([]Proposal, error) {
	if err := s.check(id); err != nil {
		return nil, err
	}
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT id, action, op_json, reason, proposer_profile, IFNULL(proposer_contact, '')
		FROM memory_proposals WHERE state = 'pending' AND (? OR (proposer_profile = ? AND (? OR IFNULL(proposer_contact, '') = ?)))
		ORDER BY created_at, id LIMIT 100`, id.Trust >= core.TrustSystem, string(id.Profile), owner(id), string(id.Principal))
	if err != nil {
		return nil, fmt.Errorf("memory: pending: %w", err)
	}
	defer rows.Close()
	var out []Proposal
	for rows.Next() {
		var p Proposal
		var action, op string
		if err := rows.Scan(&p.ID, &action, &op, &p.Reason, &p.Profile, &p.Proposer); err != nil {
			return nil, fmt.Errorf("memory: pending: %w", err)
		}
		var v stored
		if err := json.Unmarshal([]byte(op), &v); err != nil {
			return nil, fmt.Errorf("memory: pending: %w", err)
		}
		p.Op, p.Delete = v.Op, action == "delete"
		out = append(out, p)
	}
	return out, rows.Err()
}

// Decide implements Store. An owner decides each proposal once; approval preserves provenance.
func (s *DB) Decide(ctx context.Context, id core.Identity, proposalID string, approve bool, why string) (change string, err error) {
	if err := s.check(id); err != nil {
		return "", err
	}
	if !owner(id) {
		return "", fmt.Errorf("%w: only an owner decides proposals", ErrForbidden)
	}
	if strings.TrimSpace(why) == "" {
		return "", fmt.Errorf("%w: a reason is required", ErrInvalid)
	}
	err = s.tx(ctx, id, func(tx *sql.Tx) ([]record, error) {
		var action, op, profile, contact, provenance string
		err := tx.QueryRowContext(ctx, `SELECT action, op_json, proposer_profile, IFNULL(proposer_contact, ''), provenance
			FROM memory_proposals WHERE id = ? AND state = 'pending' AND proposer_profile = ?`, proposalID, id.Profile).Scan(&action, &op, &profile, &contact, &provenance)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("memory: decide: %w", err)
		}
		var v stored
		if err := json.Unmarshal([]byte(op), &v); err != nil {
			return nil, fmt.Errorf("memory: decide: %w", err)
		}
		// Only an approval needs the target. A rejection must work even when the
		// target was deleted or replaced, or the proposal would stay pending forever
		// and count against the proposer's limit. The proposal itself is already
		// restricted to the caller's profile by the query above.
		var target *record
		if action != "add" && approve {
			r, err := s.own(ctx, tx, id, v.Op.TargetID)
			if err != nil {
				return nil, err
			}
			if r.UpdatedAt != v.Base || r.ValidTo != nil {
				return nil, fmt.Errorf("%w: the item changed after this proposal", ErrConflict)
			}
			target = &r
		}
		state := "rejected"
		var changed []record
		if approve {
			state = "approved"
			if action == "delete" {
				if change, err = s.trash(ctx, tx, id, *target, why); err != nil {
					return nil, err
				}
			} else {
				o := origin{owner: core.ProfileID(profile), provenance: min(v.Op.Provenance, parseTrust(provenance), id.EffectiveTrust())}
				if target == nil && o.provenance < core.TrustOwner {
					if contact == "" {
						return nil, ErrForbidden
					}
					o.contact = core.PrincipalID(contact)
				}
				var r record
				if change, r, err = s.apply(ctx, tx, id, o, v.Op, target, why); err != nil {
					return nil, err
				}
				changed = []record{r}
			}
		}
		res, err := tx.ExecContext(ctx, `UPDATE memory_proposals SET state = ?, decided_by = ?, decided_at = ?, decision_reason = ?
			WHERE id = ? AND state = 'pending'`, state, string(id.Principal), s.cfg.Now().UnixMilli(), why, proposalID)
		if err != nil {
			return nil, fmt.Errorf("memory: decide: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return nil, ErrConflict
		}
		return changed, nil
	})
	return change, err
}

// ensureContact initializes the audit salt even for previously unsalted contacts.
// The default trust stays untrusted until the identity subsystem verifies it.
func (s *DB) ensureContact(ctx context.Context, tx *sql.Tx, p core.PrincipalID) error {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO contacts (id, created_at, audit_hmac_salt) VALUES (?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET audit_hmac_salt = excluded.audit_hmac_salt
		WHERE contacts.audit_hmac_salt IS NULL OR length(contacts.audit_hmac_salt) = 0`, p, s.cfg.Now().UnixMilli(), salt)
	return err
}
