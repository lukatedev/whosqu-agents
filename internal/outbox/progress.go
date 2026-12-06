package outbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// Done implements ext.OutboxProgress. It reports whether piece of outboxID was
// already delivered and returns its recorded platformID.
func (d *DB) Done(ctx context.Context, tenant core.TenantID, outboxID int64, piece int) (string, bool, error) {
	if tenant != d.tenant {
		return "", false, ErrTenantMismatch
	}
	if outboxID <= 0 || piece < 0 {
		return "", false, errors.New("outbox: invalid outbox id or piece index")
	}
	var platformID string
	err := d.db.QueryRowContext(ctx,
		`SELECT platform_id FROM outbox_progress WHERE outbox_id = ? AND piece_index = ?`,
		outboxID, piece).Scan(&platformID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("outbox: progress done: %w", err)
	}
	return platformID, true, nil
}

// Mark implements ext.OutboxProgress. It durably records that piece of outboxID
// was delivered with platformID so retries and restarts never resend it.
func (d *DB) Mark(ctx context.Context, tenant core.TenantID, outboxID int64, piece int, platformID string) error {
	if tenant != d.tenant {
		return ErrTenantMismatch
	}
	if outboxID <= 0 || piece < 0 || platformID == "" {
		return errors.New("outbox: valid outbox id, piece index, and platform id are required")
	}
	_, err := d.db.ExecContext(ctx, `INSERT INTO outbox_progress (outbox_id, piece_index, platform_id, sent_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (outbox_id, piece_index) DO UPDATE SET platform_id = excluded.platform_id, sent_at = excluded.sent_at`,
		outboxID, piece, platformID, d.now().UnixMilli())
	if err != nil {
		return fmt.Errorf("outbox: progress mark: %w", err)
	}
	return nil
}

// ResumeSend executes a multi-piece delivery sequence (e.g., text pieces plus
// attachments as one unified piece list, fixing findings 2.3 and 2.9). Each
// piece already recorded in progress is skipped without calling send; each newly
// sent piece is recorded durably before advancing to the next piece.
func ResumeSend(
	ctx context.Context,
	progress ext.OutboxProgress,
	tenant core.TenantID,
	outboxID int64,
	pieces int,
	send func(ctx context.Context, piece int) (string, error),
) (string, error) {
	if progress == nil || send == nil {
		return "", errors.New("outbox: progress and send callback are required")
	}
	if pieces < 0 {
		return "", errors.New("outbox: negative piece count")
	}
	var lastID string
	for i := 0; i < pieces; i++ {
		if id, ok, err := progress.Done(ctx, tenant, outboxID, i); err != nil {
			return lastID, err
		} else if ok {
			lastID = id
			continue
		}
		id, err := send(ctx, i)
		if err != nil {
			return lastID, err
		}
		if err := progress.Mark(ctx, tenant, outboxID, i, id); err != nil {
			return id, err
		}
		lastID = id
	}
	return lastID, nil
}
