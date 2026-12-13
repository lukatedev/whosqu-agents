package push

import (
	"net/http"
	"testing"
)

func TestPaymentEventsAreAcceptedAndNtfyMarksPriorityUrgent(t *testing.T) {
	d := New(Options{Queue: 4})
	for _, kind := range []string{"payment.review", "payment.priority"} {
		before := len(d.queue)
		d.Enqueue(Event{ID: "x", Kind: kind, Agent: "shop"})
		if len(d.queue) != before+1 {
			t.Errorf("%s not accepted", kind)
		}
	}
	for kind, want := range map[string]string{"payment.priority": "5", "payment.review": "4", "handoff.started": "3"} {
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
