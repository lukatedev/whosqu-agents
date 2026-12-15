package engine

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/handoff"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	// readWait is how long a new message may stay unread before the agent takes
	// the chat back from the person who was reading it.
	readWait = time.Minute
	// readWindow limits a read to recent messages: opening an old chat is not a takeover.
	readWindow = 24 * time.Hour
)

// errDeferred means the items went back to the queue to wait for a person.
var errDeferred = errors.New("engine: waiting for a person")

// Read hands a read receipt of the business phone to the tenant runtime.
func (o tenantObserver) Read(ctx context.Context, channel, account string, messageIDs []string) error {
	rt, rel, err := o.e.acquireRuntime(ctx, o.tenant)
	if err != nil {
		return err
	}
	defer rel()
	return rt.handleRead(ctx, channel, account, messageIDs)
}

// readTakeover reports whether reads on this channel hand the chat to a person.
// Only the bridge reports them, and in a hybrid topology the same message can be
// stored under the id of the other channel.
func (rt *runtime) readTakeover(channel string) bool {
	w := rt.rtCfg.WhatsApp
	return channel == channelKindWABridge && rt.rtCfg.ReadHandoff() && (w == nil || w.Topology != TopologyHybrid)
}

// handleRead leaves the chat of the read messages to the person who read them.
// Ids the engine does not know are ignored.
func (rt *runtime) handleRead(ctx context.Context, channel, account string, messageIDs []string) error {
	if !rt.readTakeover(channel) {
		return nil
	}
	reads, err := rt.inbox.FindRead(ctx, channel, account, messageIDs, rt.now().Add(-readWindow))
	if err != nil {
		return err
	}
	for _, r := range reads {
		m, err := rt.router.Route(ctx, r.Message)
		if errors.Is(err, router.ErrDropped) {
			continue
		}
		if err != nil {
			return err
		}
		if _, ok := rt.tCfg.Profiles[m.Profile]; !ok {
			continue
		}
		conv, err := rt.sessions.Conversation(ctx, r.Message, m.Profile, m.Principal)
		if err != nil {
			return err
		}
		if err := rt.markRead(ctx, r.Message, conv, r.ReceivedAt); err != nil {
			return err
		}
	}
	return nil
}

// markRead records how far a person read the chat and lets its waiting
// messages go to them.
func (rt *runtime) markRead(ctx context.Context, msg core.InboundMessage, conv core.ConversationID, through time.Time) error {
	if _, err := rt.db.ExecContext(ctx, `INSERT INTO chat_reads (conversation_id, read_through) VALUES (?, ?)
		ON CONFLICT (conversation_id) DO UPDATE SET read_through = MAX(read_through, excluded.read_through)`,
		string(conv), through.UnixMilli()); err != nil {
		return err
	}
	if err := rt.inbox.Wake(ctx, msg.Channel, msg.Account, msg.ChatID); err != nil {
		return err
	}
	wake(rt.wakeIn)
	return nil
}

// heldByReader decides who answers the items of a chat that a person has read
// or answered from the phone. It reports true when that person has already seen
// them, and errDeferred while they still have time to. After readWait the chat
// returns to the agent.
func (rt *runtime) heldByReader(ctx context.Context, msg core.InboundMessage, conv core.ConversationID, itemIDs []string, received []time.Time) (bool, error) {
	if len(received) == 0 || msg.GroupID != "" || !rt.readTakeover(msg.Channel) {
		return false, nil
	}
	active, err := rt.handoff.Active(ctx, conv)
	if err != nil {
		return false, err
	}
	auto, err := rt.handoff.AutoResumes(ctx, conv)
	if err != nil || (active && !auto) {
		return false, err
	}
	var through int64
	err = rt.db.QueryRowContext(ctx, "SELECT read_through FROM chat_reads WHERE conversation_id = ?", string(conv)).Scan(&through)
	if errors.Is(err, sql.ErrNoRows) && !auto {
		return false, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	// The wait runs from the oldest unread message, so a customer who keeps
	// writing does not push it back.
	unread := slices.IndexFunc(received, func(at time.Time) bool { return at.UnixMilli() > through })
	if unread < 0 {
		return true, nil
	}
	if until := received[unread].Add(readWait); rt.now().Before(until) {
		for _, id := range itemIDs {
			if err := rt.inbox.Defer(ctx, id, until); err != nil {
				return false, err
			}
		}
		return false, errDeferred
	}
	// A read that arrives now keeps the chat with the person.
	res, err := rt.db.ExecContext(ctx, "DELETE FROM chat_reads WHERE conversation_id = ? AND read_through = ?", string(conv), through)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || (n == 0 && through > 0) {
		return err == nil, err
	}
	if auto {
		sys := rt.systemIdentity()
		if err := rt.handoff.Release(ctx, sys, conv, "a message stayed unread"); err != nil && !errors.Is(err, handoff.ErrNotActive) {
			return false, err
		}
		rt.publishHandoff(bus.HandoffReleased, sys, msg.Channel, msg.Account, conv, "unread")
	}
	return false, nil
}

type receivedCtxKey struct{}

// withReceived notes when the newest message of the turn arrived.
func withReceived(ctx context.Context, at time.Time) context.Context {
	return context.WithValue(ctx, receivedCtxKey{}, at)
}

// readDuringTurn reports whether a person read the messages of this turn while
// the agent was writing. The unsent reply then leaves the transcript.
func (rt *runtime) readDuringTurn(ctx context.Context, id core.Identity, msg core.InboundMessage) (bool, error) {
	at, ok := ctx.Value(receivedCtxKey{}).(time.Time)
	if !ok || msg.GroupID != "" || !rt.readTakeover(msg.Channel) {
		return false, nil
	}
	var read bool
	if err := rt.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM chat_reads WHERE conversation_id = ? AND read_through >= ?)",
		string(id.Conversation), at.UnixMilli()).Scan(&read); err != nil || !read {
		return false, err
	}
	_, err := rt.db.ExecContext(ctx, `DELETE FROM messages WHERE role = 'assistant'
		AND seq = (SELECT MAX(seq) FROM messages WHERE conversation_id = ? AND turn_id = ?)`, string(id.Conversation), string(id.Turn))
	return true, err
}
