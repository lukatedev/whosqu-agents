package engine

import (
	"context"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/handoff"
	"github.com/lukatedev/whosqu-agents/internal/session"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

const readerChat = "573001112233@s.whatsapp.net"

// typingChannel is a spyChannel that also records the typing indicator.
type typingChannel struct {
	*spyChannel
	typing chan bool
}

func (c typingChannel) Typing(_ context.Context, chat string, active bool) error {
	if chat == readerChat {
		c.typing <- active
	}
	return nil
}

type readerEnv struct {
	t      *testing.T
	rt     *runtime
	log    *evLog
	typing chan bool
	clock  time.Time
	nextID int

	mu       sync.Mutex
	calls    int
	onAnswer func() // runs while the model is answering
}

func newReaderEnv(t *testing.T, wa string) *readerEnv {
	t.Helper()
	env := &readerEnv{t: t, clock: time.Now(), log: &evLog{}, typing: make(chan bool, 100)}
	gw := &extfake.Gateway{GenerateFn: func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) {
		env.mu.Lock()
		env.calls++
		hook := env.onAnswer
		env.mu.Unlock()
		if hook != nil {
			hook()
		}
		return ext.ModelResponse{Model: "fake/test", Message: core.Message{Role: core.RoleAssistant,
			Parts: []core.Part{{Text: "respuesta del agente", Trust: core.TrustSystem}}}}, nil
	}}
	home, tid := setupEngineFixture(t, echoAgentYAML, echoRuntimeBase+wa)
	e, err := New(t.Context(), Options{Home: home, Offline: true, Gateway: gw})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	rt, rel, err := e.acquireRuntime(t.Context(), tid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rel)
	e.Events().Subscribe(func(ev bus.Event) {
		env.log.mu.Lock()
		env.log.all = append(env.log.all, ev)
		env.log.mu.Unlock()
	})
	e.mapsMu.Lock()
	e.chans[channelKey{tenant: tid, kind: "wa-bridge", account: "ws"}] = &liveChannel{
		ch: typingChannel{&spyChannel{kind: "wa-bridge", account: "ws"}, env.typing}, cancel: func() {}}
	e.mapsMu.Unlock()
	env.rt = rt
	rt.now = func() time.Time { return env.clock }
	return env
}

// write stores a customer message and returns its WhatsApp id.
func (env *readerEnv) write(text string) string {
	env.t.Helper()
	env.nextID++
	id := "MSG" + strconv.Itoa(env.nextID)
	dup, err := env.rt.inbox.Put(env.t.Context(), core.InboundMessage{Channel: "wa-bridge", Account: "ws", ChatID: readerChat,
		SenderID: readerChat, PlatformID: readerChat + "|" + id, Text: text})
	if err != nil || dup {
		env.t.Fatalf("put: %v %v", dup, err)
	}
	// Arrival times follow the test clock, one millisecond apart.
	env.clock = env.clock.Add(time.Millisecond)
	if _, err := env.rt.db.ExecContext(env.t.Context(), "UPDATE inbox SET received_at = ? WHERE platform_id = ?", env.clock.UnixMilli(), readerChat+"|"+id); err != nil {
		env.t.Fatal(err)
	}
	return id
}

func (env *readerEnv) read(ids ...string) {
	env.t.Helper()
	if err := env.rt.handleRead(context.WithoutCancel(env.t.Context()), "wa-bridge", "ws", ids); err != nil {
		env.t.Fatal(err)
	}
}

// work processes everything that is ready and returns how many items it took.
func (env *readerEnv) work() int {
	env.t.Helper()
	items, err := env.rt.inbox.Claim(env.t.Context(), 100, time.Minute)
	if err != nil {
		env.t.Fatal(err)
	}
	for _, it := range items {
		env.rt.processItem(env.t.Context(), it, []string{it.ID})
	}
	return len(items)
}

// minute lets the wait of the deferred items end.
func (env *readerEnv) minute() {
	env.t.Helper()
	env.clock = env.clock.Add(readWait)
	if _, err := env.rt.db.ExecContext(env.t.Context(), "UPDATE inbox SET next_attempt_at = 0 WHERE state = 'pending' AND next_attempt_at <= ?", env.clock.UnixMilli()); err != nil {
		env.t.Fatal(err)
	}
}

func (env *readerEnv) want(step string, replies, waiting int) {
	env.t.Helper()
	if n := count(env.t, env.rt, "SELECT COUNT(*) FROM outbox"); n != replies {
		env.t.Fatalf("%s: %d replies, want %d", step, n, replies)
	}
	if n := count(env.t, env.rt, "SELECT COUNT(*) FROM inbox WHERE state = 'pending'"); n != waiting {
		env.t.Fatalf("%s: %d waiting messages, want %d", step, n, waiting)
	}
	if n := count(env.t, env.rt, "SELECT COUNT(*) FROM inbox WHERE state = 'dead' OR attempts > 1"); n != 0 {
		env.t.Fatalf("%s: waiting was charged as a failure", step)
	}
}

func (env *readerEnv) transcript(role, text string) int {
	return count(env.t, env.rt, "SELECT COUNT(*) FROM messages WHERE role = ? AND parts_json LIKE ?", role, "%"+text+"%")
}

func TestReadTakeover_UnreadMessageIsAnsweredAtOnce(t *testing.T) {
	env := newReaderEnv(t, "")
	env.write("hola")
	env.work()
	env.want("unread", 1, 0)
}

func TestReadTakeover_ReadBeforeTheAnswerLeavesTheChatToThePerson(t *testing.T) {
	env := newReaderEnv(t, "")
	env.read(env.write("hola"))
	env.work()
	env.want("read first", 0, 0)
	if env.calls != 0 {
		t.Fatalf("the model ran %d times", env.calls)
	}
	// The agent still knows what was said once it is back.
	if n := env.transcript("user", "hola"); n != 1 {
		t.Fatalf("transcript has the message %d times", n)
	}

	// The next message waits for the person, and the agent takes it after a minute.
	env.write("¿sigues ahí?")
	env.work()
	env.want("waiting", 0, 1)
	if n := env.work(); n != 0 {
		t.Fatalf("a waiting message was claimed again: %d", n)
	}
	env.minute()
	env.work()
	env.want("unread for a minute", 1, 0)

	// The chat is the agent's again.
	env.write("gracias")
	env.work()
	env.want("resumed", 2, 0)
}

func TestReadTakeover_WaitRunsFromTheOldestUnreadMessage(t *testing.T) {
	env := newReaderEnv(t, "")
	env.read(env.write("hola"))
	env.work()
	env.write("primera")
	env.work()
	env.want("waiting", 0, 1)
	// The customer keeps writing; debounce merges what was waiting.
	env.clock = env.clock.Add(readWait - time.Second)
	env.write("segunda")
	env.clock = env.clock.Add(time.Second)
	if _, err := env.rt.db.ExecContext(t.Context(), "UPDATE inbox SET next_attempt_at = 0"); err != nil {
		t.Fatal(err)
	}
	items, err := env.rt.inbox.Claim(t.Context(), 100, time.Minute)
	if err != nil || len(items) != 2 {
		t.Fatalf("claimed %d, %v", len(items), err)
	}
	merged, ids := mergeItems(items)
	env.rt.processItem(t.Context(), merged, ids)
	env.want("a minute after the first", 1, 0)
}

func TestReadTakeover_ReadWhileWaitingForAnApprovalDropsTheReply(t *testing.T) {
	for _, read := range []bool{false, true} {
		env := newReaderEnv(t, "")
		ctx := t.Context()
		waID := env.write("hola")
		items, err := env.rt.inbox.Claim(ctx, 1, time.Minute)
		if err != nil || len(items) != 1 {
			t.Fatalf("claimed %d, %v", len(items), err)
		}
		m, err := env.rt.router.Route(ctx, items[0].Message)
		if err != nil {
			t.Fatal(err)
		}
		conv, err := env.rt.sessions.Conversation(ctx, items[0].Message, m.Profile, m.Principal)
		if err != nil {
			t.Fatal(err)
		}
		turn, err := env.rt.sessions.Open(ctx, conv, items[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := env.rt.sessions.SetState(ctx, turn.ID, session.WaitingApproval, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := env.rt.db.ExecContext(ctx, `INSERT INTO approvals (id, turn_id, call_id, profile_id, principal_id, tool, args_json, args_hash, requested_by, state, expires_at, created_at)
			VALUES ('a1', ?, 'call', ?, ?, 'tool', '{}', 'x', 'x', 'denied', 1, 1)`, turn.ID, m.Profile, m.Principal); err != nil {
			t.Fatal(err)
		}
		want := 1
		if read {
			want = 0
			env.read(waID)
		}
		if err := env.rt.resumeWaiting(ctx); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for count(t, env.rt, "SELECT COUNT(*) FROM turns WHERE state = 'done'") == 0 {
			if time.Now().After(deadline) {
				t.Fatal("the turn did not resume")
			}
			time.Sleep(5 * time.Millisecond)
		}
		if n := count(t, env.rt, "SELECT COUNT(*) FROM outbox"); n != want {
			t.Fatalf("read=%v: %d replies, want %d", read, n, want)
		}
	}
}

func TestReadTakeover_ReadDuringTheAnswerDropsIt(t *testing.T) {
	env := newReaderEnv(t, "")
	id := env.write("hola")
	env.onAnswer = func() { env.read(id) }
	env.work()
	env.want("read while writing", 0, 0)
	if env.calls == 0 || env.transcript("assistant", "respuesta del agente") != 0 || env.transcript("user", "hola") != 1 {
		t.Fatalf("calls=%d: an unsent reply stayed in the transcript", env.calls)
	}
}

func TestReadTakeover_ReadAfterTheAnswerHoldsTheNextMessage(t *testing.T) {
	env := newReaderEnv(t, "")
	id := env.write("hola")
	env.work()
	env.read(id)
	second := env.write("otra pregunta")
	env.work()
	env.want("held", 1, 1)
	// The person opens it within the minute: it is theirs.
	env.read(second)
	env.work()
	env.want("read in time", 1, 0)
}

func TestReadTakeover_EchoHoldsTheChatUntilAMessageStaysUnread(t *testing.T) {
	env := newReaderEnv(t, "")
	conv := openConv(t, env.rt, "wa-bridge", "ws", readerChat)
	if err := env.rt.handleEcho(t.Context(), echoMsg("wa-bridge", "ws", readerChat, "e1", "te atiendo yo")); err != nil {
		t.Fatal(err)
	}
	env.write("perfecto")
	env.work()
	env.want("person answering", 0, 1)
	env.minute()
	env.work()
	env.want("unread for a minute", 1, 0)
	if active, _ := env.rt.handoff.Active(t.Context(), conv); active || env.log.count(bus.HandoffReleased) != 1 {
		t.Fatalf("active=%v events=%v", active, env.log.kinds())
	}
}

func TestReadTakeover_ManualHandoffIsNeverResumed(t *testing.T) {
	for name, take := range map[string]func(*readerEnv, core.ConversationID) error{
		"panel takeover": func(env *readerEnv, conv core.ConversationID) error {
			_, err := env.rt.handoff.Start(t.Context(), env.rt.systemIdentity(), conv, handoff.Operator, "admin takeover")
			return err
		},
		"panel reply": func(env *readerEnv, conv core.ConversationID) error {
			return env.rt.handoff.Reply(t.Context(), env.rt.systemIdentity(), conv, "desde el panel", "k1", "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newReaderEnv(t, "")
			conv := openConv(t, env.rt, "wa-bridge", "ws", readerChat)
			if err := env.rt.handleEcho(t.Context(), echoMsg("wa-bridge", "ws", readerChat, "e1", "te atiendo yo")); err != nil {
				t.Fatal(err)
			}
			if err := take(env, conv); err != nil {
				t.Fatal(err)
			}
			env.write("hola")
			env.minute()
			env.work()
			if active, _ := env.rt.handoff.Active(t.Context(), conv); !active || env.calls != 0 {
				t.Fatalf("active=%v model calls=%d", active, env.calls)
			}
		})
	}
}

func TestReadTakeover_IgnoredReads(t *testing.T) {
	for name, tc := range map[string]struct {
		wa   string
		read func(*readerEnv, string)
	}{
		"turned off":  {"whatsapp: {topology: wabridge, read_handoff: false}\n", func(env *readerEnv, id string) { env.read(id) }},
		"hybrid":      {hybridBlock, func(env *readerEnv, id string) { env.read(id) }},
		"unknown id":  {"", func(env *readerEnv, _ string) { env.read("OTHER") }},
		"old message": {"", func(env *readerEnv, id string) { env.clock = env.clock.Add(readWindow + time.Hour); env.read(id) }},
	} {
		t.Run(name, func(t *testing.T) {
			env := newReaderEnv(t, tc.wa)
			tc.read(env, env.write("hola"))
			env.work()
			env.want(name, 1, 0)
		})
	}
}

func TestReadTakeover_ConcurrentReadsAndMessages(t *testing.T) {
	env := newReaderEnv(t, "")
	var ids []string
	for range 10 {
		ids = append(ids, env.write("hola"))
	}
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() { env.read(id) })
	}
	env.work()
	wg.Wait()
	if n := count(t, env.rt, "SELECT COUNT(*) FROM chat_reads"); n > 1 {
		t.Fatalf("reads=%d", n)
	}
	if n := count(t, env.rt, "SELECT COUNT(*) FROM inbox WHERE state IN ('claimed', 'dead')"); n != 0 {
		t.Fatalf("%d messages were lost", n)
	}
}

func TestTyping_ShownWhileTheAgentWritesAndClearedAfter(t *testing.T) {
	prev := typingEvery
	typingEvery = 5 * time.Millisecond
	t.Cleanup(func() { typingEvery = prev })
	env := newReaderEnv(t, "")
	env.onAnswer = func() { time.Sleep(60 * time.Millisecond) }
	env.write("hola")
	env.work()
	var got []bool
	for {
		select {
		case v := <-env.typing:
			if got = append(got, v); !v {
				if i := slices.Index(got, false); i < 2 {
					t.Fatalf("the indicator was not repeated: %v", got)
				}
				return
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("the indicator was never cleared: %v", got)
		}
	}
}

func TestTyping_NotShownWhileAPersonHasTheChat(t *testing.T) {
	env := newReaderEnv(t, "")
	env.read(env.write("hola"))
	env.work()
	select {
	case v := <-env.typing:
		t.Fatalf("typing %v shown", v)
	case <-time.After(50 * time.Millisecond):
	}
}
