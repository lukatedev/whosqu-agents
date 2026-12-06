package cloudapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels"
)

// A failure supersedes sent. Confirmed delivery or read supersedes failure.
var deliveryStatuses = [...]string{"accepted", "sent", "failed", "delivered", "read"}

var errWindowStoreUnavailable = errors.New("cloudapi: could not open service window storage")

func (c *Channel) recordInbound(ctx context.Context, ids []string, at time.Time) error {
	db, release, err := c.openAgentDB(ctx)
	if err != nil {
		return errors.Join(errWindowStoreUnavailable, err)
	}
	defer release()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `INSERT INTO cloudapi_windows (account, phone_number_id, chat_id, last_inbound_at)
			VALUES (?, ?, ?, ?) ON CONFLICT (account, phone_number_id, chat_id) DO UPDATE
			SET last_inbound_at = max(last_inbound_at, excluded.last_inbound_at)`, c.account, c.phoneNumberID, id, at.Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// checkWindow verifies the 24 h service window once per message. A database
// failure is temporary (the outbox retries it, 2.6); only a missing or expired
// window is permanent.
func (c *Channel) checkWindow(ctx context.Context, chatID string) error {
	db, release, err := c.openAgentDB(ctx)
	if err != nil {
		return errors.Join(errRetry, errors.New("cloudapi: could not verify 24h service window"), err)
	}
	defer release()
	var sec int64
	err = db.QueryRowContext(ctx, `SELECT last_inbound_at FROM cloudapi_windows
		WHERE account = ? AND phone_number_id = ? AND chat_id = ?`, c.account, c.phoneNumberID, chatID).Scan(&sec)
	switch {
	case err == nil:
		if age := c.now().Sub(time.Unix(sec, 0)); age >= 0 && age < serviceWindow {
			return nil
		}
	case !errors.Is(err, sql.ErrNoRows):
		return errors.Join(errRetry, errors.New("cloudapi: could not verify 24h service window"), err)
	}
	return errors.Join(channels.ErrPermanent, errors.New("cloudapi: 24h service window closed"))
}

func (c *Channel) recordAccepted(ctx context.Context, id, kind, chatID string) error {
	db, release, err := c.openAgentDB(ctx)
	if err != nil {
		return err
	}
	defer release()
	_, err = db.ExecContext(ctx, `INSERT INTO cloudapi_delivery (account, platform_id, phone_number_id, kind, market)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT (account, platform_id) DO NOTHING`,
		c.account, id, c.phoneNumberID, kind, c.pricing.marketOf(chatID))
	return err
}

// audit records a decision of the adapter in the engine audit log. reason must
// hold no message content or recipient.
func (c *Channel) audit(ctx context.Context, stage, decision, reason string) {
	c.deps.RecordAudit(ctx, stage, decision, reason)
}

// recordPricing keeps the delivery time and Meta's pricing object of a message.
func (c *Channel) recordPricing(ctx context.Context, tx *sql.Tx, status webhookStatus) error {
	var deliveredAt, billable, category, kind sql.NullString
	if status.Status == "delivered" || status.Status == "read" {
		at := c.now().Unix()
		if sec, err := strconv.ParseInt(status.Timestamp, 10, 64); err == nil && sec > 0 {
			at = sec
		}
		deliveredAt = sql.NullString{String: strconv.FormatInt(at, 10), Valid: true}
	}
	if p := status.Pricing; p != nil {
		if p.Billable != nil {
			billable = sql.NullString{String: "0", Valid: true}
			if *p.Billable {
				billable.String = "1"
			}
		}
		category = sql.NullString{String: p.Category, Valid: p.Category != ""}
		kind = sql.NullString{String: p.Type, Valid: p.Type != ""}
	}
	if !deliveredAt.Valid && status.Pricing == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE cloudapi_delivery SET delivered_at = coalesce(delivered_at, CAST(? AS INTEGER)),
		pricing_billable = coalesce(CAST(? AS INTEGER), pricing_billable), pricing_category = coalesce(?, pricing_category),
		pricing_type = coalesce(?, pricing_type) WHERE account = ? AND platform_id = ?`,
		deliveredAt, billable, category, kind, c.account, status.ID)
	return err
}

func (c *Channel) recordStatus(ctx context.Context, status webhookStatus) error {
	rank := slices.Index(deliveryStatuses[:], status.Status)
	if rank < 1 || status.ID == "" {
		return nil
	}
	var code sql.NullInt64
	if status.Status == "failed" {
		code.Valid = true
		if len(status.Errors) > 0 {
			code.Int64 = status.Errors[0].Code
		}
	}

	db, release, err := c.openAgentDB(ctx)
	if err != nil {
		return err
	}
	defer release()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := c.recordPricing(ctx, tx, status); err != nil {
		return err
	}
	var id int64
	var current int
	err = tx.QueryRowContext(ctx, `UPDATE cloudapi_delivery
		SET status = max(status, ?), failure_code = coalesce(nullif(failure_code, 0), ?, failure_code)
		WHERE account = ? AND platform_id = ?
		  AND (status < ? OR (? IS NOT NULL AND (failure_code IS NULL OR (failure_code = 0 AND ? <> 0))))
		RETURNING id, status`, rank, code, c.account, status.ID, rank, code, code).Scan(&id, &current)
	if errors.Is(err, sql.ErrNoRows) {
		return tx.Commit() // the pricing of a repeated status
	}
	if err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	// Only the local row ID, a recognized status, and the numeric code reach the audit log.
	decision, failure := "allow", ""
	if code.Valid {
		decision = "deny"
		if code.Int64 != 0 {
			failure = fmt.Sprintf("provider error code %d", code.Int64)
		}
	}
	reason := fmt.Sprintf("delivery %d %s", id, status.Status)
	if current != rank {
		reason += " (current status: " + deliveryStatuses[current] + ")"
	}
	if failure != "" {
		reason += "; " + failure
	}
	c.audit(ctx, "cloudapi_delivery", decision, reason)
	return nil
}
