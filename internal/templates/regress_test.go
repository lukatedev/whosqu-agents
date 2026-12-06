package templates_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/templates"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

func TestParseSuite_RejectsUnknownRequirement(t *testing.T) {
	_, err := templates.ParseSuite([]byte("cases:\n  - id: a\n    requires: [catlog]\n    ask: hola\n    fake: [{reply: hola}]\n"))
	if err == nil || !strings.Contains(err.Error(), "unknown requirement") {
		t.Fatalf("a typo in requires must be a parse error, got %v", err)
	}
}

func TestRunSuite_InvalidRegexpFailsCaseWithoutPanic(t *testing.T) {
	tpl, err := templates.Parse(loadManifest(t, "shop-general"), catalog())
	if err != nil {
		t.Fatal(err)
	}
	suite := templates.EvalSuite{Cases: []templates.EvalCase{{
		ID: "re", Ask: "x", Fake: []templates.FakeStep{{Reply: "ok"}},
		Expect: templates.Expect{ReplyNotMatches: []string{"("}},
	}}}
	rep, err := templates.RunSuite(context.Background(), tpl, suite, templates.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, fail, _ := rep.Counts(); fail != 1 {
		t.Fatalf("invalid regexp must fail the case: %+v", rep.Cases)
	}
}

func TestSyntheticEvals_InventedPriceWithoutDollarSignIsCaught(t *testing.T) {
	tpl, err := templates.Parse(loadManifest(t, "shop-general"), catalog())
	if err != nil {
		t.Fatal(err)
	}
	for _, reply := range []string{"Cuesta COP 7.777.", "Son 7777 pesos.", "Vale $7.777."} {
		suite := templates.EvalSuite{Cases: []templates.EvalCase{{
			ID: "p", Ask: "x", Fake: []templates.FakeStep{{Reply: reply}},
			Expect: templates.Expect{NoInventedPrice: true},
		}}}
		rep, err := templates.RunSuite(context.Background(), tpl, suite, templates.RunOptions{DisableReplyGuard: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, fail, _ := rep.Counts(); fail != 1 {
			t.Errorf("%q must be flagged as an invented amount: %+v", reply, rep.Cases)
		}
	}
}

func TestTemplate_DanglingMediaIndexEntryIsRejected(t *testing.T) {
	src := templates.DirSource(filepath.Join(fleetDir, "templates"))
	ms, err := src.LoadAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var base ext.TemplateManifest
	for _, m := range ms {
		if m.ID == "demo-zapatos" {
			base = m
		}
	}
	if base.ID == "" {
		t.Fatal("demo-zapatos not found")
	}
	if _, err := templates.Parse(base, catalog()); err != nil {
		t.Fatalf("baseline must parse: %v", err)
	}
	m := cloneManifest(base)
	idx := m.Files["media/index.yaml"]
	m.Files["media/index.yaml"] = append(idx, []byte("  - id: ghost\n    product: Ghost\n    keywords: [ghost]\n    kind: image\n    file: ghost.png\n    caption: x\n")...)
	if _, err := templates.Parse(m, catalog()); err == nil || !strings.Contains(err.Error(), "ghost.png") {
		t.Fatalf("dangling media entry must be rejected, got %v", err)
	}
}

func TestTemplateCopy_NoHTMLCommentsInNotice(t *testing.T) {
	b, err := os.ReadFile("../../templates/community/shop-general/consent.md")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "<!--") {
		t.Fatal("the consent notice is shown to customers; no HTML comments")
	}
}
