package assemble

import (
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/campaigns"
	"github.com/lukatedev/whosqu-agents/internal/reviews"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// TestReviews_SubjectExportAndErasureCoverReviewsSendsAndTags proves Ley 1581
// export includes the subject's reviews, campaign sends and tags, and complete
// erasure removes them (and only theirs).
func TestReviews_SubjectExportAndErasureCoverReviewsSendsAndTags(t *testing.T) {
	f := newLey1581Fixture(t)
	ctx := t.Context()
	alice, bob := core.PrincipalID("c-rev-alice"), core.PrincipalID("c-rev-bob")
	f.seedContact(t, alice, "Cliente Sintetico Uno", "573001110011")
	f.seedContact(t, bob, "Cliente Sintetico Dos", "573001110012")
	st := reviews.New(f.agentDB)
	now := time.Now()
	for _, c := range []core.PrincipalID{alice, bob} {
		rv, err := st.Begin(ctx, reviews.Due{Ref: "order:o-" + string(c), Contact: string(c), Conversation: "conv-" + string(c)})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.MarkRequested(ctx, rv.ID, now); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Answer(ctx, rv.ID, 5, "comentario sintetico", now); err != nil {
			t.Fatal(err)
		}
		if err := campaigns.SetTags(ctx, f.agentDB, c, []string{"mayorista"}); err != nil {
			t.Fatal(err)
		}
	}
	cs := campaigns.New(f.agentDB)
	if _, err := cs.Create(ctx, campaigns.Campaign{ID: "cmp_x", Text: "hola"}, []campaigns.Recipient{{Contact: alice}, {Contact: bob}}); err != nil {
		t.Fatal(err)
	}

	exp, err := f.subjects.Export(ctx, f.tenant, f.agentDB, alice)
	if err != nil {
		t.Fatal(err)
	}
	sec, ok := exp.Sections["reviews"].(map[string]any)
	if !ok {
		t.Fatalf("export has no reviews section: %v", exp.Sections)
	}
	rs := sec["reviews"].([]map[string]any)
	if len(rs) != 1 || rs[0]["rating"] != 5 || rs[0]["ref"] != "order:o-c-rev-alice" {
		t.Fatalf("reviews section: %v", rs)
	}
	if len(sec["campaign_sends"].([]map[string]any)) != 1 || len(sec["tags"].([]map[string]any)) != 1 {
		t.Fatalf("sends or tags missing: %v", sec)
	}

	if err := f.subjects.Erase(ctx, f.tenant, f.agentDB, alice); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"SELECT COUNT(*) FROM reviews WHERE contact_id = 'c-rev-alice'",
		"SELECT COUNT(*) FROM campaign_sends WHERE contact_id = 'c-rev-alice'",
		"SELECT COUNT(*) FROM contact_tags WHERE contact_id = 'c-rev-alice'",
	} {
		var n int
		if err := f.agentDB.QueryRowContext(ctx, q).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s = %d %v, want 0", q, n, err)
		}
	}
	for _, q := range []string{
		"SELECT COUNT(*) FROM reviews WHERE contact_id = 'c-rev-bob'",
		"SELECT COUNT(*) FROM campaign_sends WHERE contact_id = 'c-rev-bob'",
		"SELECT COUNT(*) FROM contact_tags WHERE contact_id = 'c-rev-bob'",
	} {
		var n int
		if err := f.agentDB.QueryRowContext(ctx, q).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s = %d %v, want 1", q, n, err)
		}
	}
}
