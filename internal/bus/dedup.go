package bus

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	// ContentDedupWindow is how long the same content in the same chat, arriving
	// through a different channel with a different id, counts as a duplicate.
	ContentDedupWindow = 5 * time.Second
	// dedupRetention bounds how long inbound_dedup rows are kept.
	dedupRetention = 24 * time.Hour
)

// NormalizeChatID reduces a chat id to a channel-independent form. Phone JIDs
// and Cloud API numbers become their digits ("+57 300...", "57300...:12@s.whatsapp.net"
// all give "57300..."); "@lid" and group ids are kept lowercased.
func NormalizeChatID(id string) string {
	s := strings.ToLower(strings.TrimSpace(id))
	if s == "" || strings.Contains(s, "@lid") || strings.Contains(s, "@g.us") {
		return s
	}
	user, server, hasServer := strings.Cut(s, "@")
	if hasServer && server != "s.whatsapp.net" && server != "c.us" {
		return s
	}
	user, _, _ = strings.Cut(user, ":")
	user = strings.TrimPrefix(user, "+")
	if user == "" {
		return s
	}
	for _, r := range user {
		if r < '0' || r > '9' {
			return s
		}
	}
	return user
}

// dedupChatID is the normalized chat of a message. A LID direct chat whose
// sender has a phone alias is keyed by the phone, which wins over the LID.
func dedupChatID(m core.InboundMessage) string {
	chat := NormalizeChatID(m.ChatID)
	if m.GroupID != "" || !strings.Contains(chat, "@lid") {
		return chat
	}
	for _, a := range m.SenderAliases {
		if n := NormalizeChatID(a); n != "" && !strings.Contains(n, "@") {
			return n
		}
	}
	return chat
}

// ContentHash is the exported form of the content hash used for dedup; an empty
// result means the message has no content to compare.
func ContentHash(m core.InboundMessage) string { return contentHash(m) }

// contentHash is the sha256 of the whitespace- and case-normalized text plus the
// size and MIME type of each attachment (refs differ between channels). A
// message without text and attachments has no hash and never matches by content.
func contentHash(m core.InboundMessage) string {
	text := strings.Join(strings.Fields(strings.ToLower(m.Text)), " ")
	if text == "" && len(m.Attachments) == 0 {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "t:%d:%s", len(text), text)
	for _, a := range m.Attachments {
		fmt.Fprintf(h, "|a:%d:%s", a.Size, strings.ToLower(a.MIME))
	}
	return hex.EncodeToString(h.Sum(nil))
}
