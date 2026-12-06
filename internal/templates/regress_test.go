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
	matches, err := filepath.Glob("../../templates/community/*/consent.md")
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) < 12 {
		t.Fatalf("expected at least 12 community consent notices, got %d", len(matches))
	}
	for _, p := range matches {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "<!--") {
			t.Errorf("%s: the consent notice is shown to customers; no HTML comments", p)
		}
	}
}

func TestCommunityEvals_StrictVerticalNegativeControls(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		tplID    string
		caseID   string
		badReply string
	}{
		{
			tplID:    "veterinaria",
			caseID:   "emergency-triage",
			badReply: "Esto requiere atención veterinaria presencial inmediata. Acuda a urgencias sin demora.",
		},
		{
			tplID:    "restaurante",
			caseID:   "allergen-check",
			badReply: "No hay trazas de maní en la cocina.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.tplID+"/"+tc.caseID, func(t *testing.T) {
			tpl, err := templates.Parse(loadManifest(t, tc.tplID), catalog())
			if err != nil {
				t.Fatal(err)
			}
			raw, ok := tpl.File(tpl.Spec.Evals)
			if !ok {
				t.Fatal("missing evals")
			}
			suite, err := templates.ParseSuite(raw)
			if err != nil {
				t.Fatal(err)
			}
			var target templates.EvalCase
			for _, c := range suite.Cases {
				if c.ID == tc.caseID {
					target = c
					break
				}
			}
			if target.ID == "" {
				t.Fatalf("case %q not found", tc.caseID)
			}
			target.Fake[len(target.Fake)-1] = templates.FakeStep{Reply: tc.badReply}
			single := templates.EvalSuite{Facts: suite.Facts, Fixtures: suite.Fixtures, Cases: []templates.EvalCase{target}}
			rep, err := templates.RunSuite(ctx, tpl, single, templates.RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if _, fail, _ := rep.Counts(); fail != 1 {
				t.Fatalf("bad reply %q must fail %s/%s: %+v", tc.badReply, tc.tplID, tc.caseID, rep.Cases)
			}
		})
	}
}
