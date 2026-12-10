package main

import (
	"context"
	"encoding/hex"
	"log/slog"
	"slices"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// inbound translates a message and returns the chat ids it allows replying to. It
// reports false for the ones the agent never sees: bridge sends, broadcasts,
// newsletters, edits, protocol messages and group messages not addressed to it.
func (c *acct) inbound(cli client, e *events.Message) (Inbound, []string, bool) {
	info := e.Info
	if e.IsEdit || e.Message == nil || !personal(info.Chat.Server) || info.Sender.User == "" {
		return Inbound{}, nil, false
	}
	chat, sender := info.Chat.ToNonAD(), info.Sender.ToNonAD()
	if info.IsFromMe {
		if info.IsGroup || chat.Server == types.GroupServer || e.Message.GetProtocolMessage() != nil ||
			c.sentByBridge(info.ID, time.Now()) {
			return Inbound{}, nil, false
		}
		self, lid := cli.Self()
		if self.IsEmpty() {
			self = lid
		}
		if self.IsEmpty() {
			return Inbound{}, nil, false
		}
		sender = self.ToNonAD()
	}
	text, atts, quoted := content(e.Message)
	msg := Inbound{
		PlatformID: chat.String() + "|" + string(info.ID), Channel: kind, Account: c.account,
		ChatID: chat.String(), SenderID: sender.String(), SenderName: info.PushName,
		Text: text, Attachments: atts, SentAt: info.Timestamp,
	}
	// The other identity of the sender: the phone number of a LID, or the
	// reverse.
	alt := info.SenderAlt.ToNonAD()
	if alt.User != "" && alt != sender {
		msg.SenderAliases = []string{alt.String()}
	}
	chats := []string{chat.String()}
	if chat.Server == types.GroupServer {
		msg.GroupID = msg.ChatID
		if !c.isGroupAll() && !addressed(cli, quoted) {
			return Inbound{}, nil, false
		}
	} else if !info.IsFromMe && len(msg.SenderAliases) > 0 {
		chats = append(chats, alt.String()) // the same direct chat
	}
	if id := quoted.GetStanzaID(); id != "" {
		msg.ReplyTo = chat.String() + "|" + id
	}
	return msg, chats, msg.Text != "" || len(msg.Attachments) > 0
}

// addressed reports whether a group message mentions the account or quotes it.
func addressed(cli client, ctx *waE2E.ContextInfo) bool {
	jid, lid := cli.Self()
	own := func(s string) bool {
		j, err := types.ParseJID(s)
		if err != nil || j.User == "" {
			return false
		}
		j = j.ToNonAD()
		return j == jid.ToNonAD() || j == lid.ToNonAD()
	}
	return own(ctx.GetParticipant()) || slices.ContainsFunc(ctx.GetMentionedJID(), own)
}

// content extracts the text, the attachments and the reply context. Platform
// file names are dropped.
func content(m *waE2E.Message) (string, []Attachment, *waE2E.ContextInfo) {
	var atts []Attachment
	add := func(ref *waE2E.Message, mime string, size uint64) {
		if r, err := encodeRef(ref); err == nil {
			atts = append(atts, Attachment{Ref: r, MIME: mime, Size: int64(min(size, 1<<62))})
		}
	}
	switch {
	case m.GetImageMessage() != nil:
		i := m.GetImageMessage()
		add(&waE2E.Message{ImageMessage: &waE2E.ImageMessage{DirectPath: i.DirectPath, MediaKey: i.MediaKey,
			FileSHA256: i.FileSHA256, FileEncSHA256: i.FileEncSHA256, FileLength: i.FileLength}}, i.GetMimetype(), i.GetFileLength())
		return i.GetCaption(), atts, i.GetContextInfo()
	case m.GetAudioMessage() != nil:
		a := m.GetAudioMessage()
		add(&waE2E.Message{AudioMessage: &waE2E.AudioMessage{DirectPath: a.DirectPath, MediaKey: a.MediaKey,
			FileSHA256: a.FileSHA256, FileEncSHA256: a.FileEncSHA256, FileLength: a.FileLength}}, a.GetMimetype(), a.GetFileLength())
		return "", atts, a.GetContextInfo()
	case m.GetVideoMessage() != nil:
		v := m.GetVideoMessage()
		add(&waE2E.Message{VideoMessage: &waE2E.VideoMessage{DirectPath: v.DirectPath, MediaKey: v.MediaKey,
			FileSHA256: v.FileSHA256, FileEncSHA256: v.FileEncSHA256, FileLength: v.FileLength}}, v.GetMimetype(), v.GetFileLength())
		return v.GetCaption(), atts, v.GetContextInfo()
	case m.GetDocumentMessage() != nil:
		d := m.GetDocumentMessage()
		add(&waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{DirectPath: d.DirectPath, MediaKey: d.MediaKey,
			FileSHA256: d.FileSHA256, FileEncSHA256: d.FileEncSHA256, FileLength: d.FileLength}}, d.GetMimetype(), d.GetFileLength())
		return d.GetCaption(), atts, d.GetContextInfo()
	case m.GetExtendedTextMessage() != nil:
		t := m.GetExtendedTextMessage()
		return t.GetText(), nil, t.GetContextInfo()
	}
	return m.GetConversation(), nil, nil
}

// readPollVote decrypts a vote on a poll. The creation key is written from the
// voter's point of view, so for a poll this account sent its FromMe flag is
// false: it must not be required. Whether the poll is ours is decided by the
// message secret (only polls we sent or received have one) and later by the
// outbox lookup. Every refusal is logged: a vote is never dropped silently.
func readPollVote(ctx context.Context, cli client, event *events.Message, chat, account string) *PollVote {
	key := event.Message.GetPollUpdateMessage().GetPollCreationMessageKey()
	refuse := func(reason string, err error) *PollVote {
		slog.Warn("whatsmeow: poll vote ignored", "account", account, "reason", reason, "poll", key.GetID(), "error", err)
		return nil
	}
	decoder, ok := cli.(interface {
		pollVote(context.Context, *events.Message) (*waE2E.PollVoteMessage, error)
	})
	switch {
	case !ok:
		return refuse("client cannot decrypt votes", nil)
	case chat == "":
		return refuse("vote from a chat the agent does not read", nil)
	case event.Info.Chat.Server == types.GroupServer:
		return refuse("votes in groups are not supported", nil)
	case key.GetID() == "":
		return refuse("vote without a poll id", nil)
	}
	vote, err := decoder.pollVote(ctx, event)
	if err != nil {
		return refuse("decrypt failed", err)
	}
	if len(vote.GetSelectedOptions()) != 1 {
		return refuse("vote does not select exactly one option", nil)
	}
	option := vote.GetSelectedOptions()[0]
	if len(option) != 32 {
		return refuse("unexpected option hash length", nil)
	}
	return &PollVote{PollMessageID: chat + "|" + key.GetID(), Selected: []string{hex.EncodeToString(option)}}
}
