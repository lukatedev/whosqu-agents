package push

import (
	"net/http"
	"testing"
)

func TestUrgent_KeywordRaisesPriorityPush(t *testing.T) {
	d := New(Options{Queue: 4})
	before := len(d.queue)
	d.Enqueue(Event{ID: "x", Kind: "customer.priority", Agent: "shop"})
	if len(d.queue) != before+1 {
		t.Fatal("customer.priority not accepted by push")
	}
	for kind, want := range map[string]string{"customer.priority": "5", "handoff.started": "3"} {
		client := newClient()
		got := ""
		client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
			got = r.Header.Get("Priority")
			return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
		})
		err := Ntfy{client}.Notify(t.Context(), Target{Kind: KindNtfy, Endpoint: "https://push.example/topic"}, Event{ID: "e", Kind: kind, Agent: "shop"})
		if err != nil || got != want {
			t.Errorf("%s: priority %q (%v), want %q", kind, got, err, want)
		}
	}
}
