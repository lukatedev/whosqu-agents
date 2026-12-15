package main

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestTyping_GoesOnlineAndOfflineAgain(t *testing.T) {
	f := newFake()
	a, _ := buildAcct(t, f)
	a.onlineFor = 30 * time.Millisecond
	db, err := openSession(t.Context(), a.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := remember(t.Context(), db, "200@s.whatsapp.net"); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.cli, a.db = f, db
	a.mu.Unlock()
	for _, active := range []bool{true, true, false} {
		if err := a.typing(t.Context(), "200@s.whatsapp.net", active); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		f.mu.Lock()
		typing, presence := slices.Clone(f.typing), slices.Clone(f.presence)
		f.mu.Unlock()
		if slices.Equal(typing, []bool{true, true, false}) && slices.Equal(presence, []bool{true, true, false}) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("typing=%v presence=%v", typing, presence)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestReadReceipt_OnlyOwnDirectReadsReachTheCore(t *testing.T) {
	f, core := attachedFake(t)
	self, _ := f.Self()
	receipt := func(id string, kind types.ReceiptType, fromMe, group bool) *events.Receipt {
		return &events.Receipt{MessageSource: types.MessageSource{Chat: jid("200", types.DefaultUserServer), Sender: self, IsFromMe: fromMe, IsGroup: group},
			MessageIDs: []string{id}, Type: kind}
	}
	f.emit(receipt("customer", types.ReceiptTypeRead, false, false))
	f.emit(receipt("group", types.ReceiptTypeRead, true, true))
	f.emit(receipt("delivered", types.ReceiptTypeDelivered, true, false))
	for _, kind := range []types.ReceiptType{types.ReceiptTypeRead, types.ReceiptTypeReadSelf} {
		f.emit(receipt("m-"+string(kind), kind, true, false))
		var got ReadEvent
		if err := json.Unmarshal(core.event("read").Params, &got); err != nil {
			t.Fatal(err)
		}
		if got.Account != "main" || !slices.Equal(got.MessageIDs, []string{"m-" + string(kind)}) {
			t.Fatalf("read event = %+v", got)
		}
	}
}

func TestReadReceipt_NotAcknowledgedWhileTheCoreIsAway(t *testing.T) {
	f, _ := attachedFake(t)
	self, _ := f.Self()
	read := &events.Receipt{MessageSource: types.MessageSource{Chat: jid("200", types.DefaultUserServer), Sender: self, IsFromMe: true},
		MessageIDs: []string{"m"}, Type: types.ReceiptTypeRead}
	if !f.emit(read) {
		t.Fatal("a delivered read was not acknowledged")
	}
	g := newFake()
	a, _ := buildAcct(t, g) // its sink takes no events, like a detached core
	defer startAcct(t, a, g)()
	if g.emit(read) {
		t.Fatal("a lost read was acknowledged")
	}
}
