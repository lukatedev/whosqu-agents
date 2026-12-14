package engine

import (
	"context"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/reviews"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const reviewThanks = "Gracias por tu opinión. Nos ayuda a mejorar."

// captureReview stores a customer's answer to a post-sale review request: a
// rating from 1 to 5 with an optional comment. It only acts
// in a direct chat, only while a request to that contact is awaiting an answer,
// and only when the agent has reviews enabled. The answer is acknowledged and
// does not reach the model. The audit row carries the rating, never the text.
func (rt *runtime) captureReview(ctx context.Context, id core.Identity, it bus.Item, itemIDs []string) (bool, error) {
	msg := it.Message
	if !rt.tCfg.Reviews.Enabled || id.Principal == "" || msg.GroupID != "" || msg.Vote != nil || len(msg.Attachments) > 0 {
		return false, nil
	}
	rating, comment, ok := reviews.ParseReply(msg.Text)
	if !ok {
		return false, nil
	}
	st := reviews.New(rt.db)
	rv, found, err := st.Awaiting(ctx, id.Principal, rt.now())
	if err != nil || !found {
		return false, err
	}
	// A person is handling this customer: the reply belongs to that chat.
	var inHandoff bool
	if err := rt.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM handoffs h JOIN conversations c ON c.id = h.conversation_id
		WHERE c.principal_id = ?)`, string(id.Principal)).Scan(&inHandoff); err != nil {
		return false, err
	}
	if inHandoff {
		return false, nil
	}
	// Queue the acknowledgment before recording the answer so a failed enqueue
	// leaves the reply retryable (the key makes a retry a no-op).
	if err := rt.send(ctx, id, core.OutboundMessage{
		TenantID:       rt.tenant,
		IdempotencyKey: "review-ack:" + rv.ID,
		Channel:        msg.Channel,
		Account:        msg.Account,
		ChatID:         msg.ChatID,
		Text:           reviewThanks,
	}); err != nil {
		return false, err
	}
	if _, err := st.Answer(ctx, rv.ID, rating, comment, rt.now()); err != nil {
		return false, err
	}
	if err := rt.redactInbox(ctx, itemIDs); err != nil {
		return false, err
	}
	rt.recordAudit(ctx, id, "review", core.Allow, reviewReason(rating))
	return true, nil
}

func reviewReason(rating int) string {
	if rating == 0 {
		return "review answered: comment"
	}
	return "review answered: rating " + string(rune('0'+rating))
}
