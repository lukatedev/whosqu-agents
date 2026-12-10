package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	wm "go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// Only chats that wrote first can be answered, also under their other identity,
// and the list survives a restart; the session file is private.
func TestReplyOnlyAndSessionMode(t *testing.T) {
	f := newFake()
	c, sink := buildAcct(t, f)
	lid, phone := jid("555", types.HiddenUserServer), jid("573000000001", types.DefaultUserServer)
	stop := startAcct(t, c, f)
	send := func(to, key string, approved bool) error {
		_, err := c.sendPiece(t.Context(), SendParams{ChatID: to, IdempotencyKey: key, Text: "hi", Approved: approved})
		return err
	}
	if err := send(phone.String(), "a", false); !isPermanent(err) {
		t.Fatal("sent first:", err)
	}
	device := lid
	device.Device = 7
	if !f.emit(message(device, device, phone, "M1", text("hola"))) {
		t.Fatal("not acknowledged")
	}
	got := sink.messages()
	if len(got) != 1 || got[0].ChatID != "555@lid" || got[0].PlatformID != "555@lid|M1" || len(got[0].SenderAliases) != 1 || got[0].SenderAliases[0] != phone.String() {
		t.Fatalf("%+v", got)
	}
	for _, to := range []string{"555@lid", phone.String()} {
		if err := send(to, to, false); err != nil {
			t.Fatal(to, err)
		}
	}
	for _, to := range []string{"999@s.whatsapp.net", "status@broadcast", "1@newsletter", "573000000001", ""} {
		if err := send(to, "x"+to, false); !isPermanent(err) {
			t.Error(to, err)
		}
	}
	if f.sentCount() != 2 {
		t.Fatal("sent", f.sentCount())
	}
	if info, err := os.Stat(c.path); err != nil || info.Mode().Perm() != 0o600 {
		t.Error("session mode", err)
	}
	stop()
	if err := send(phone.String(), "late", false); err == nil || isPermanent(err) {
		t.Error("stopped must be temporary:", err)
	}
	stop = startAcct(t, c, f)
	defer stop()
	if err := send(phone.String(), "again", false); err != nil {
		t.Error("forgot after restart:", err)
	}
}

// Operator allow list and approved messages may start a conversation; groups never.
func TestProactiveGate(t *testing.T) {
	f := newFake()
	c, _ := buildAcct(t, f, "+573000000010", "573000000011@s.whatsapp.net", "120363000000000001@g.us", "junk")
	stop := startAcct(t, c, f)
	defer stop()
	send := func(to string, approved bool) error {
		_, err := c.sendPiece(t.Context(), SendParams{IdempotencyKey: to, ChatID: to, Text: "hi", Approved: approved})
		return err
	}
	if err := send("573000000099@s.whatsapp.net", false); !isPermanent(err) {
		t.Fatal("unknown JID sent:", err)
	}
	if err := send("573000000010@s.whatsapp.net", false); err != nil {
		t.Fatal(err)
	}
	if err := send("573000000011@s.whatsapp.net", false); err != nil {
		t.Fatal(err)
	}
	if err := send("120363000000000001@g.us", true); !isPermanent(err) {
		t.Fatal("group sent:", err)
	}
	if err := send("573000000098@s.whatsapp.net", true); err != nil {
		t.Fatal(err)
	}
	if f.sentCount() != 3 {
		t.Fatal(f.sentCount())
	}
}

// A message that the core did not store is not acknowledged; with no core
// attached it is not acknowledged either.
func TestNoAckWithoutStore(t *testing.T) {
	f := newFake()
	c, sink := buildAcct(t, f)
	sink.ok = false
	stop := startAcct(t, c, f)
	defer stop()
	a := jid("5", types.DefaultUserServer)
	if f.emit(message(a, a, types.EmptyJID, "1", text("x"))) {
		t.Error("acknowledged a refused message")
	}
	c.sink.Store(nil)
	if f.emit(message(a, a, types.EmptyJID, "2", text("x"))) {
		t.Error("acknowledged without a core")
	}
}

func TestInbound(t *testing.T) {
	f := newFake()
	c, _ := buildAcct(t, f)
	group, who := jid("120", types.GroupServer), jid("5", types.DefaultUserServer)
	ext := func(ctx *waE2E.ContextInfo) *waE2E.Message {
		return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("yo"), ContextInfo: ctx}}
	}
	for name, tc := range map[string]struct {
		m  *events.Message
		ok bool
	}{
		"chatter":    {message(group, who, types.EmptyJID, "1", text("x")), false},
		"phone":      {message(group, who, types.EmptyJID, "2", ext(&waE2E.ContextInfo{MentionedJID: []string{"100@s.whatsapp.net"}})), true},
		"lid":        {message(group, who, types.EmptyJID, "3", ext(&waE2E.ContextInfo{MentionedJID: []string{"900@lid"}})), true},
		"quote":      {message(group, who, types.EmptyJID, "4", ext(&waE2E.ContextInfo{Participant: proto.String("900@lid"), StanzaID: proto.String("Q")})), true},
		"other":      {message(group, who, types.EmptyJID, "5", ext(&waE2E.ContextInfo{MentionedJID: []string{"7@s.whatsapp.net"}})), false},
		"status":     {message(jid("status", types.BroadcastServer), who, types.EmptyJID, "6", text("x")), false},
		"newsletter": {message(jid("1", types.NewsletterServer), who, types.EmptyJID, "7", text("x")), false},
		"empty":      {message(who, who, types.EmptyJID, "8", &waE2E.Message{}), false},
	} {
		msg, chats, ok := c.inbound(f, tc.m)
		if ok != tc.ok {
			t.Error(name, ok)
		}
		if ok && (msg.GroupID != group.String() || len(chats) != 1) {
			t.Error(name, msg, chats)
		}
		if name == "quote" && msg.ReplyTo != group.String()+"|Q" {
			t.Error(msg.ReplyTo)
		}
	}
}

// A vote on a poll this account sent carries a creation key with FromMe false.
// It is delivered with the hex hash of the option; an undecryptable vote is
// logged, not silently dropped.
func TestPollVote(t *testing.T) {
	f := newFake()
	c, sink := buildAcct(t, f)
	stop := startAcct(t, c, f)
	defer stop()
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)

	owner := jid("5", types.HiddenUserServer)
	hash := sha256.Sum256([]byte("B"))
	f.vote = [][]byte{hash[:]}
	update := func(id string, fromMe bool) *events.Message {
		return message(owner, owner, types.EmptyJID, id, &waE2E.Message{PollUpdateMessage: &waE2E.PollUpdateMessage{
			PollCreationMessageKey: &waCommon.MessageKey{ID: proto.String("3EB0POLL"), FromMe: proto.Bool(fromMe),
				RemoteJID: proto.String(owner.String())}}})
	}
	for _, fromMe := range []bool{false, true} {
		if !f.emit(update("v", fromMe)) {
			t.Fatal("vote not acknowledged")
		}
	}
	got := sink.messages()
	if len(got) != 2 || got[0].Vote == nil || got[0].Vote.PollMessageID != owner.String()+"|3EB0POLL" ||
		len(got[0].Vote.Selected) != 1 || got[0].Vote.Selected[0] != hex.EncodeToString(hash[:]) {
		t.Fatalf("%+v", got)
	}
	f.voteErr = errors.New("synthetic decrypt failure")
	f.emit(update("v2", false))
	if len(sink.messages()) != 2 {
		t.Fatal("undecryptable vote delivered")
	}
	if s := logs.String(); !strings.Contains(s, "poll vote ignored") || !strings.Contains(s, "decrypt failed") {
		t.Fatalf("no warning: %q", s)
	}
}

// Attachments keep a self-contained reference, are size limited, and leave no
// temporary file.
func TestFetchMedia(t *testing.T) {
	f := newFake()
	c, _ := buildAcct(t, f)
	stop := startAcct(t, c, f)
	defer stop()
	a := jid("5", types.DefaultUserServer)
	doc := &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{FileName: proto.String("../../x"), Caption: proto.String("see"),
		Mimetype: proto.String("application/pdf"), FileLength: proto.Uint64(4), DirectPath: proto.String("/p"), MediaKey: []byte("k")}}
	msg, _, ok := c.inbound(f, message(a, a, types.EmptyJID, "1", doc))
	if !ok || msg.Text != "see" || len(msg.Attachments) != 1 || msg.Attachments[0].Name != "" {
		t.Fatalf("%+v", msg)
	}
	f.data = []byte("%PDF")
	r, err := c.fetch(t.Context(), msg.Attachments[0])
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	f.data = make([]byte, maxAttachment+4096)
	if _, err := c.fetch(t.Context(), msg.Attachments[0]); !isPermanent(err) {
		t.Error("limit:", err)
	}
	f.dlErr = wm.ErrMediaDownloadFailedWith410
	if _, err := c.fetch(t.Context(), msg.Attachments[0]); !isPermanent(err) {
		t.Error("gone:", err)
	}
	f.dlErr = errors.New("network")
	if _, err := c.fetch(t.Context(), msg.Attachments[0]); err == nil || isPermanent(err) {
		t.Error("transient:", err)
	}
	if _, err := c.fetch(t.Context(), Attachment{Ref: "!!"}); !isPermanent(err) {
		t.Error("ref:", err)
	}
	left, _ := os.ReadDir(c.dir)
	for _, e := range left {
		if strings.HasPrefix(e.Name(), ".wa-download") {
			t.Error("left behind", e.Name())
		}
	}
}

// Media pieces: a video goes as a video with its caption, an Ogg file as a
// voice note, a document keeps its name; duplicates share a message id.
func TestSendMediaPieces(t *testing.T) {
	f := newFake()
	c, _ := buildAcct(t, f, "573000000010")
	stop := startAcct(t, c, f)
	defer stop()
	to := "573000000010@s.whatsapp.net"
	send := func(i int, att Attachment) *waE2E.Message {
		t.Helper()
		if _, err := c.sendPiece(t.Context(), SendParams{ChatID: to, IdempotencyKey: "m", Piece: i, Attachment: &att, Data: []byte("0123456789")}); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.sent[len(f.sent)-1].msg
	}
	if v := send(0, Attachment{MIME: "video/mp4", Caption: "cap", Seconds: 5, Width: 720, Height: 1280}).GetVideoMessage(); v == nil || v.GetCaption() != "cap" || v.GetSeconds() != 5 {
		t.Fatal("video", v)
	}
	if a := send(1, Attachment{MIME: "audio/ogg", Seconds: 4}).GetAudioMessage(); a == nil || !a.GetPTT() || a.GetMimetype() != "audio/ogg; codecs=opus" {
		t.Fatal("voice", a)
	}
	if d := send(2, Attachment{MIME: "application/pdf", Name: "r.pdf"}).GetDocumentMessage(); d == nil || d.GetFileName() != "r.pdf" {
		t.Fatal("document", d)
	}
	if _, err := c.sendPiece(t.Context(), SendParams{ChatID: to, Attachment: &Attachment{MIME: "application/pdf"}}); !isPermanent(err) {
		t.Fatal("empty data accepted", err)
	}
	f.mu.Lock()
	same := f.sent[0].id != f.sent[1].id && strings.HasPrefix(string(f.sent[0].id), "3EB0")
	f.mu.Unlock()
	if !same {
		t.Fatal("ids per piece")
	}
	if _, err := c.sendPiece(t.Context(), SendParams{ChatID: to, IdempotencyKey: "p", Poll: &Poll{Question: "q", Options: []string{"a", "b"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.sendPiece(t.Context(), SendParams{ChatID: "120363000000000001@g.us", Approved: true, Poll: &Poll{Question: "q", Options: []string{"a", "b"}}}); !isPermanent(err) {
		t.Fatal("group poll", err)
	}
}

// A ban ends the session without reconnecting at once.
func TestBanHoldsTheSession(t *testing.T) {
	f := newFake()
	c, _ := buildAcct(t, f)
	done := make(chan struct{})
	var hold time.Duration
	var err error
	go func() { hold, err = c.run(t.Context()); close(done) }()
	<-f.ready
	f.emit(&events.TemporaryBan{Expire: 3 * time.Hour})
	<-done
	if err == nil || hold < 3*time.Hour || c.getState() != "temporarily banned" {
		t.Fatal(hold, err, c.getState())
	}
}

func TestRealStoreIsUnlinked(t *testing.T) {
	dir := t.TempDir()
	db, err := openSession(t.Context(), sessionPath(dir, "main"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cli, err := openClient(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	if cli.Paired() || cli.Connected() {
		t.Error("new store is linked")
	}
	_ = context.Background
}

func TestCoexistence_BreakerUsesRollingWindowAndRecovers(t *testing.T) {
	c, _ := buildAcct(t, newFake())
	chat := jid("200", types.DefaultUserServer)
	start := time.Unix(1, 0)
	for _, tc := range []struct {
		minute time.Duration
		retry  bool
	}{
		{0, true},
		{9, true},
		{11, true}, // The first failure has aged out.
		{12, false},
		{41, false},
		{42, true}, // The hold has expired.
		{43, true},
		{44, false},
	} {
		if got := c.allowDecryptRetry(chat, start.Add(tc.minute*time.Minute)); got != tc.retry {
			t.Errorf("at minute %d: allow library retry = %v, want %v", tc.minute, got, tc.retry)
		}
	}
}
