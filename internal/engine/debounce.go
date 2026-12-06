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
	for _, it := range items {
		canMerge := mergeable != nil && mergeable(it)
		if canMerge && len(out) > 0 {
			prev := &out[len(out)-1]
			last := prev.items[len(prev.items)-1]
			if mergeable(last) &&
				chatKey(last.Message) == chatKey(it.Message) &&
				last.Message.SenderID == it.Message.SenderID &&
				len(prev.items) < 8 {
				prev.items = append(prev.items, it)
				firstAt := prev.items[0].ReceivedAt
				cand := it.ReceivedAt.Add(delay)
				capAt := firstAt.Add(maxHold)
				if cand.After(capAt) {
					cand = capAt
				}
				prev.readyAt = cand
				continue
			}
		}
		u := dispatchUnit{items: []bus.Item{it}}
		if canMerge {
			u.readyAt = it.ReceivedAt.Add(delay)
		}
		out = append(out, u)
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
