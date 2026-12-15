package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	wm "go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type sentMessage struct {
	to   string
	text string
	id   types.MessageID
	msg  *waE2E.Message
}

// fakeClient is an in-memory whatsmeow client: nothing here touches a network.
type fakeClient struct {
	paired bool
	codes  chan wm.QRChannelItem
	data   []byte
	dlErr  error

	vote    [][]byte // selected options of the next decrypted vote
	voteErr error

	mu        sync.Mutex
	handler   func(any) bool
	connected bool
	connects  int
	sent      []sentMessage
	nextID    int
	onSend    func(sentMessage)
	typing    []bool
	presence  []bool
	ready     chan struct{}
}

func newFake() *fakeClient {
	return &fakeClient{paired: true, ready: make(chan struct{}, 8), codes: make(chan wm.QRChannelItem, 8)}
}

func jid(user, server string) types.JID { return types.NewJID(user, server) }

func (f *fakeClient) Paired() bool { return f.paired }
func (f *fakeClient) Self() (types.JID, types.JID) {
	return types.JID{User: "100", Device: 3, Server: types.DefaultUserServer}, jid("900", types.HiddenUserServer)
}
func (f *fakeClient) Handle(h func(any) bool)                             { f.mu.Lock(); f.handler = h; f.mu.Unlock() }
func (f *fakeClient) QR(context.Context) (<-chan wm.QRChannelItem, error) { return f.codes, nil }
func (f *fakeClient) Connect(context.Context) error {
	f.mu.Lock()
	f.connected = true
	f.connects++
	h := f.handler
	f.mu.Unlock()
	h(&events.Connected{})
	f.ready <- struct{}{}
	return nil
}
func (f *fakeClient) Disconnect() { f.mu.Lock(); f.connected = false; f.mu.Unlock() }
func (f *fakeClient) Connected() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected
}
func (f *fakeClient) GenerateMessageID() types.MessageID {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	return fmt.Sprintf("generated-%d", f.nextID)
}

func (f *fakeClient) Send(_ context.Context, to types.JID, m *waE2E.Message, id types.MessageID) error {
	sent := sentMessage{to.String(), m.GetConversation(), id, m}
	f.mu.Lock()
	f.sent = append(f.sent, sent)
	onSend := f.onSend
	f.mu.Unlock()
	if onSend != nil {
		onSend(sent)
	}
	return nil
}
func (f *fakeClient) Upload(_ context.Context, data []byte, _ wm.MediaType) (wm.UploadResponse, error) {
	return wm.UploadResponse{URL: "https://example.invalid/u", DirectPath: "/u", FileLength: uint64(len(data))}, nil
}
func (f *fakeClient) Typing(_ context.Context, _ types.JID, composing bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.typing = append(f.typing, composing)
	return nil
}
func (f *fakeClient) Presence(_ context.Context, available bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.presence = append(f.presence, available)
	return nil
}
func (f *fakeClient) Download(_ context.Context, _ wm.DownloadableMessage, file wm.File) error {
	if f.dlErr != nil {
		return f.dlErr
	}
	_, err := io.Copy(file, strings.NewReader(string(f.data)))
	return err
}
func (f *fakeClient) buildPoll(question string, options []string, selectable int) *waE2E.Message {
	return &waE2E.Message{Conversation: proto.String("poll:" + question)}
}
func (f *fakeClient) pollVote(context.Context, *events.Message) (*waE2E.PollVoteMessage, error) {
	if f.voteErr != nil {
		return nil, f.voteErr
	}
	return &waE2E.PollVoteMessage{SelectedOptions: f.vote}, nil
}
func (f *fakeClient) emit(evt any) bool {
	f.mu.Lock()
	h := f.handler
	f.mu.Unlock()
	return h(evt)
}
func (f *fakeClient) sentCount() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.sent) }

// recordingSink collects inbound messages and answers with a fixed verdict.
type recordingSink struct {
	mu  sync.Mutex
	got []Inbound
	ok  bool
}

func (r *recordingSink) deliver(_ context.Context, _ string, m Inbound) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, m)
	return r.ok
}

func (r *recordingSink) messages() []Inbound {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Inbound(nil), r.got...)
}

func buildAcct(t *testing.T, f *fakeClient, allow ...string) (*acct, *recordingSink) {
	t.Helper()
	c := newAcct(t.TempDir(), "main")
	c.open = func(context.Context, *sql.DB) (client, error) { return f, nil }
	c.gap, c.fatal, c.settle = time.Millisecond, time.Millisecond, time.Second
	c.allow = allowList(allow)
	s := &recordingSink{ok: true}
	c.setSink(s)
	return c, s
}

func startAcct(t *testing.T, c *acct, f *fakeClient) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { c.loop(ctx); close(done) }()
	select {
	case <-f.ready:
	case <-time.After(5 * time.Second):
		t.Fatal("not connected")
	}
	return func() { cancel(); <-done }
}

func message(chat, sender, alt types.JID, id string, m *waE2E.Message) *events.Message {
	return &events.Message{Message: m, Info: types.MessageInfo{ID: types.MessageID(id), PushName: "Ada",
		MessageSource: types.MessageSource{Chat: chat, Sender: sender, SenderAlt: alt, IsGroup: chat.Server == types.GroupServer}}}
}

func text(s string) *waE2E.Message { return &waE2E.Message{Conversation: proto.String(s)} }
