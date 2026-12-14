package bus

import "testing"

func TestEvents_StreamKindsAreDistinctAndRefIsCarried(t *testing.T) {
	kinds := []string{TurnDone, TurnFailed, ChannelDegraded, HandoffStarted, HandoffMessage, HandoffReleased, MessageEcho,
		MessageInbound, MessageOutbound, ApprovalPending, ApprovalResolved, AgentStatus, BudgetWarning, PolicyDenied,
		PaymentReview, PaymentPriority, CustomerPriority, KnowledgeProposal}
	seen := map[string]bool{}
	for _, k := range kinds {
		if k == "" || seen[k] {
			t.Fatalf("kind %q empty or duplicated", k)
		}
		seen[k] = true
	}
	var e Events
	var got Event
	e.Subscribe(func(ev Event) { got = ev })
	e.Publish(Event{Kind: ApprovalPending, Ref: "ap-1"})
	if got.Kind != ApprovalPending || got.Ref != "ap-1" {
		t.Fatalf("got %+v", got)
	}
}
