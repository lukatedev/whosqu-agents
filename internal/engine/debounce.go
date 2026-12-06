package engine

import (
	"slices"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type dispatchUnit struct {
	items   []bus.Item
	readyAt time.Time
}

func chatKey(m core.InboundMessage) string {
	return m.Channel + "\x00" + m.Account + "\x00" + m.ChatID
}

// planUnits groups consecutive mergeable text messages from the same chat and
// sender when debounce is configured, holding until delay or maxHold elapses.
// A non-mergeable item (media, poll vote, owner answer, approval command,
// consent/opt-out/opt-in/handoff keyword) is never delayed and flushes any open
// run before it in the same chat so message order is preserved.
func planUnits(items []bus.Item, mergeable func(bus.Item) bool, delay, maxHold time.Duration) []dispatchUnit {
	if delay <= 0 {
		out := make([]dispatchUnit, len(items))
		for i, it := range items {
			out[i] = dispatchUnit{items: []bus.Item{it}}
		}
		return out
	}
	if maxHold <= 0 || maxHold < delay {
		maxHold = delay * 3
	}
	var out []dispatchUnit
	open := map[string]int{} // chat -> index of its open mergeable run
	for _, it := range items {
		chat := chatKey(it.Message)
		canMerge := mergeable != nil && mergeable(it)
		i, growing := open[chat]
		if growing {
			last := out[i].items[len(out[i].items)-1]
			switch {
			case !canMerge:
				// Flush the preceding run immediately so the non-mergeable item is not held behind it.
				out[i].readyAt = time.Time{}
				delete(open, chat)
				growing = false
			case last.Message.SenderID != it.Message.SenderID || last.Message.GroupID != it.Message.GroupID || len(out[i].items) >= 8:
				delete(open, chat)
				growing = false
			}
		}
		switch {
		case !canMerge:
			out = append(out, dispatchUnit{items: []bus.Item{it}})
		case growing:
			out[i].items = append(out[i].items, it)
			firstAt := out[i].items[0].ReceivedAt
			cand := it.ReceivedAt.Add(delay)
			capAt := firstAt.Add(maxHold)
			if cand.After(capAt) {
				cand = capAt
			}
			out[i].readyAt = cand
		default:
			open[chat] = len(out)
			out = append(out, dispatchUnit{items: []bus.Item{it}, readyAt: it.ReceivedAt.Add(delay)})
		}
	}
	return out
}

// mergeItems combines a unit of debounced messages into one logical item while
// keeping the original item IDs for acknowledgement.
func mergeItems(items []bus.Item) (bus.Item, []string) {
	if len(items) == 1 {
		return items[0], []string{items[0].ID}
	}
	merged := items[0]
	ids := make([]string, len(items))
	parts := make([]string, 0, len(items))
	for i, it := range items {
		ids[i] = it.ID
		if t := strings.TrimSpace(it.Message.Text); t != "" {
			parts = append(parts, t)
		}
		if len(it.Message.Attachments) > 0 {
			merged.Message.Attachments = append(merged.Message.Attachments, it.Message.Attachments...)
		}
		if it.Attempts > merged.Attempts {
			merged.Attempts = it.Attempts
		}
	}
	merged.Message.Text = strings.Join(parts, "\n")
	merged.Message.SenderAliases = slices.Clone(items[0].Message.SenderAliases)
	return merged, ids
}
