package main

import (
	"container/list"
	"log/slog"
	"time"

	"go.mau.fi/whatsmeow/types"
)

const (
	sentIDTTL        = 24 * time.Hour
	maxSentIDs       = 4096
	burstWindow      = 10 * time.Minute
	breakerHold      = 30 * time.Minute
	maxBreakers      = 4096
	degradedInterval = 10 * time.Minute
)

type sentID struct {
	id      types.MessageID
	expires time.Time
}

// Sends are tracked in send order, which is also expiration order.
func (c *acct) trackSend(id types.MessageID, now time.Time) {
	c.deliveryMu.Lock()
	defer c.deliveryMu.Unlock()
	if c.sentIDs == nil {
		c.sentIDs = make(map[types.MessageID]*list.Element)
	}
	for first := c.sentOrder.Front(); first != nil && !now.Before(first.Value.(sentID).expires); first = c.sentOrder.Front() {
		c.removeSentID(first)
	}
	entry := sentID{id, now.Add(sentIDTTL)}
	if existing := c.sentIDs[id]; existing != nil {
		existing.Value = entry
		c.sentOrder.MoveToBack(existing)
		return
	}
	if len(c.sentIDs) >= maxSentIDs {
		c.removeSentID(c.sentOrder.Front())
	}
	c.sentIDs[id] = c.sentOrder.PushBack(entry)
}

func (c *acct) removeSentID(entry *list.Element) {
	delete(c.sentIDs, c.sentOrder.Remove(entry).(sentID).id)
}

func (c *acct) sentByBridge(id types.MessageID, now time.Time) bool {
	c.deliveryMu.Lock()
	defer c.deliveryMu.Unlock()
	entry := c.sentIDs[id]
	if entry == nil {
		return false
	}
	if !now.Before(entry.Value.(sentID).expires) {
		c.removeSentID(entry)
		return false
	}
	return true
}

type decryptBreaker struct {
	older, latest time.Time // the last two failures while closed
	openUntil     time.Time
}

// allowDecryptRetry classifies failures for bridge accounting. The event
// handler always acknowledges them so whatsmeow can complete its ACK path.
func (c *acct) allowDecryptRetry(chat types.JID, now time.Time) bool {
	c.coexistenceMu.Lock()
	defer c.coexistenceMu.Unlock()
	c.recoverLocked(now)
	if chat.IsEmpty() {
		return true
	}
	if c.breakers == nil {
		c.breakers = make(map[types.JID]decryptBreaker)
	}
	if !now.Before(c.sweepAt) {
		for jid, b := range c.breakers {
			if !now.Before(b.openUntil) && !now.Before(b.latest.Add(burstWindow)) {
				delete(c.breakers, jid)
			}
		}
		c.sweepAt = now.Add(burstWindow)
	}
	b, exists := c.breakers[chat]
	switch {
	case now.Before(b.openUntil):
		c.degradedLocked("undecryptable_burst", now)
		return false
	case now.Before(b.older.Add(burstWindow)):
		c.breakers[chat] = decryptBreaker{latest: now, openUntil: now.Add(breakerHold)}
		c.degradedLocked("undecryptable_burst", now)
		return false
	default:
		if !exists && len(c.breakers) >= maxBreakers {
			var oldestChat types.JID
			var oldest time.Time
			for jid, entry := range c.breakers {
				if oldestChat.IsEmpty() || entry.latest.Before(oldest) {
					oldestChat, oldest = jid, entry.latest
				}
			}
			delete(c.breakers, oldestChat)
			c.recoverLocked(now)
		}
		c.breakers[chat] = decryptBreaker{older: b.latest, latest: now}
		return true
	}
}

func (c *acct) dropHostedLID(src types.MessageSource) bool {
	if src.Chat.Server != types.HostedLIDServer && src.Sender.Server != types.HostedLIDServer &&
		src.SenderAlt.Server != types.HostedLIDServer && src.RecipientAlt.Server != types.HostedLIDServer {
		return false
	}
	c.degraded("hosted_lid_session", time.Now())
	return true
}

func (c *acct) degraded(reason string, now time.Time) {
	c.coexistenceMu.Lock()
	defer c.coexistenceMu.Unlock()
	c.degradedLocked(reason, now)
}

func (c *acct) degradedLocked(reason string, now time.Time) {
	if c.recoveryPending && reason != "undecryptable_burst" {
		c.awaitingDecrypt = true
	}
	if last, ok := c.lastDegraded[reason]; ok && now.Before(last.Add(degradedInterval)) {
		return
	}
	if c.lastDegraded == nil {
		c.lastDegraded = make(map[string]time.Time)
	}
	c.lastDegraded[reason] = now
	c.recoveryPending = true
	c.awaitingDecrypt = c.awaitingDecrypt || reason != "undecryptable_burst"
	c.push("state", StateEvent{Account: c.account, State: "degraded", Reason: reason})
}

func (c *acct) decrypted(chat types.JID, now time.Time) {
	c.coexistenceMu.Lock()
	defer c.coexistenceMu.Unlock()
	if !c.breakers[chat].openUntil.IsZero() {
		delete(c.breakers, chat)
	}
	c.awaitingDecrypt = false
	c.recoverLocked(now)
}

func (c *acct) recoverLocked(now time.Time) {
	if !c.recoveryPending || c.awaitingDecrypt {
		return
	}
	for _, b := range c.breakers {
		if now.Before(b.openUntil) {
			return
		}
	}
	c.recoveryPending = false
	c.push("state", StateEvent{Account: c.account, State: "connected", Reason: "recovered"})
}

// push sends an event that has no application acknowledgment and reports
// whether it was written to the core.
func (c *acct) push(name string, params any) bool {
	box := c.sink.Load()
	if box == nil {
		return false
	}
	events, ok := box.s.(interface{ event(string, any) error })
	if !ok {
		return false
	}
	if err := events.event(name, params); err != nil {
		slog.Debug("bridge: could not push event to core", "account", c.account)
		return false
	}
	return true
}
