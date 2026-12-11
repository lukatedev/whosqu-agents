package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

func TestRedaction_OutboundReplyRedacted(t *testing.T) {
	home, tid := setupEngineFixture(t, `name: Redact Shop
timezone: UTC
plan: starter
profiles:
  owner:
    kind: owner
    channels: [fake]
    models: [fake/test]
`, `channels:
  - type: fake
    account: main
routes:
  - match: default
    profile: owner
owners:
  - platform: fake
    id: owner-1
`)
	outHook := &captureOutboundHook{}
	spyFac := &spyChannelFactory{kind: "fake"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	eng, err := New(ctx, Options{Home: home, Gateway: nil, Hooks: []ext.Hook{outHook}, ChannelFactories: []ext.ChannelFactory{spyFac}, Tick: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	rt, rel, err := eng.acquireRuntime(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	id, err := core.NewIdentity(tid, rt.tCfg.Profiles["owner"].Profile, "owner-contact", core.TrustOwner, core.OriginDirect, "", "")
	if err != nil {
		t.Fatal(err)
	}
	token := "wsq_" + strings.Repeat("a1B2", 8)
	pem := "-----BEGIN " + "PRIVATE KEY-----\nMIIBVgIBADANBgkqhkiG9w0BAQEFAASC\n-----END PRIVATE KEY-----"
	text := "token " + token + " " + pem + " write to ana@example.com or +57 300 123 4567"
	if err := rt.send(ctx, id, core.OutboundMessage{
		IdempotencyKey: "k1", Channel: "fake", Account: "main", ChatID: "owner-1", Text: text,
		Poll: &core.Poll{Question: "use " + token + "?", Options: []string{"yes", token}},
	}); err != nil {
		t.Fatal(err)
	}
	rt.flushOutbox(ctx)
	spyFac.mu.Lock()
	ch := spyFac.lastCh
	spyFac.mu.Unlock()
	ch.mu.Lock()
	defer ch.mu.Unlock()
	outHook.mu.Lock()
	defer outHook.mu.Unlock()
	if len(ch.sent) != 1 || len(outHook.seen) != 1 {
		t.Fatalf("sent=%d hooked=%d", len(ch.sent), len(outHook.seen))
	}
	for name, m := range map[string]core.OutboundMessage{"channel": ch.sent[0], "hook": outHook.seen[0]} {
		all := m.Text
		if m.Poll != nil {
			all += m.Poll.Question + strings.Join(m.Poll.Options, " ")
		}
		if strings.Contains(all, token) || strings.Contains(all, "PRIVATE KEY") || strings.Contains(all, "MIIB") {
			t.Errorf("%s: secret left the engine: %q", name, all)
		}
		if !strings.Contains(m.Text, "ana@example.com") || !strings.Contains(m.Text, "+57 300 123 4567") {
			t.Errorf("%s: e-mail or phone was redacted: %q", name, m.Text)
		}
	}
}
