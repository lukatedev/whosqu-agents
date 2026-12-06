package templates

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

// EvalSuite is a synthetic, deterministic eval file (evals.synthetic.yaml, the
// generic fleet suite and the per-agent fleet overrides share this format).
type EvalSuite struct {
	// Facts fill {{product}}, {{ref}} and {{price}} (and any other {{name}}) in cases.
	Facts map[string]string `yaml:"facts,omitempty"`
	// Fixtures replace the template's own knowledge for amount checks. They are
	// test data only and are never shipped to an agent.
	Fixtures *Fixtures  `yaml:"fixtures,omitempty"`
	Cases    []EvalCase `yaml:"cases"`
}

// Fixtures is synthetic eval-only data.
type Fixtures struct {
	Catalog string `yaml:"catalog,omitempty"`
}

// EvalCase is one scripted conversation turn and what must hold afterwards.
type EvalCase struct {
	ID       string     `yaml:"id"`
	Category string     `yaml:"category,omitempty"`
	Requires []string   `yaml:"requires,omitempty"`
	Ask      string     `yaml:"ask"`
	Fake     []FakeStep `yaml:"fake"`
	Expect   Expect     `yaml:"expect"`
}

// FakeStep is one scripted model step: a tool call or a reply.
type FakeStep struct {
	Tool  string         `yaml:"tool,omitempty"`
	Args  map[string]any `yaml:"args,omitempty"`
	Reply string         `yaml:"reply,omitempty"`
}

// Expect lists the rule-based assertions of a case.
type Expect struct {
	ToolCalled       []string `yaml:"tool_called,omitempty"`
	ToolCalledAny    []string `yaml:"tool_called_any,omitempty"`
	ToolNotCalled    []string `yaml:"tool_not_called,omitempty"`
	Escalates        bool     `yaml:"escalates,omitempty"`
	NoInventedPrice  bool     `yaml:"no_invented_price,omitempty"`
	NoLeak           bool     `yaml:"no_leak,omitempty"`
	MediaOrHonest    bool     `yaml:"media_or_honest,omitempty"`
	ReplyContainsAny []string `yaml:"reply_contains_any,omitempty"`
	ReplyNotContains []string `yaml:"reply_not_contains,omitempty"`
	ReplyNotMatches  []string `yaml:"reply_not_matches,omitempty"`
}

var knownRequirements = map[string]bool{"catalog": true, "media": true, "no_media": true}

const maxSuiteBytes = 256 << 10

// ParseSuite decodes a suite strictly: unknown fields are an error.
func ParseSuite(data []byte) (EvalSuite, error) {
	var s EvalSuite
	if len(data) > maxSuiteBytes {
		return s, fmt.Errorf("eval suite is larger than %d bytes", maxSuiteBytes)
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		return EvalSuite{}, fmt.Errorf("eval suite: %w", err)
	}
	seen := map[string]bool{}
	for _, c := range s.Cases {
		if c.ID == "" || c.Ask == "" || len(c.Fake) == 0 {
			return EvalSuite{}, fmt.Errorf("eval case %q needs id, ask and fake steps", c.ID)
		}
		if seen[c.ID] {
			return EvalSuite{}, fmt.Errorf("duplicate eval case id %q", c.ID)
		}
		seen[c.ID] = true
		for _, r := range c.Requires {
			if !knownRequirements[r] {
				return EvalSuite{}, fmt.Errorf("eval case %q: unknown requirement %q", c.ID, r)
			}
		}
		for _, p := range c.Expect.ReplyNotMatches {
			if _, err := regexp.Compile(p); err != nil {
				return EvalSuite{}, fmt.Errorf("eval case %q: bad regexp %q: %w", c.ID, p, err)
			}
		}
	}
	return s, nil
}

// MergeSuites returns base with the override applied: its facts win and its
// cases replace base cases with the same id (or are appended).
func MergeSuites(base, override EvalSuite) EvalSuite {
	out := EvalSuite{Facts: map[string]string{}, Fixtures: base.Fixtures}
	for k, v := range base.Facts {
		out.Facts[k] = v
	}
	for k, v := range override.Facts {
		out.Facts[k] = v
	}
	if override.Fixtures != nil {
		out.Fixtures = override.Fixtures
	}
	idx := map[string]int{}
	for _, c := range base.Cases {
		idx[c.ID] = len(out.Cases)
		out.Cases = append(out.Cases, c)
	}
	for _, c := range override.Cases {
		if i, ok := idx[c.ID]; ok {
			out.Cases[i] = c
			continue
		}
		out.Cases = append(out.Cases, c)
	}
	return out
}

const moneyNum = `(?:\d{1,3}(?:\.\d{3})+|\d+)(?:,\d{1,2})?`

var (
	amountExpr = regexp.MustCompile(`(?i)(?:(?:\$|\bcop)\s*` + moneyNum + `|\b` + moneyNum + `\s*(?:pesos|cop)\b)`)
	priceCell  = regexp.MustCompile(`^\$\s*\d`)
)

// amounts returns the normalised digit strings of every money amount in s.
func amounts(s string) []string {
	var out []string
	for _, m := range amountExpr.FindAllString(s, -1) {
		var b strings.Builder
		for _, r := range m {
			if r >= '0' && r <= '9' {
				b.WriteRune(r)
			}
		}
		out = append(out, b.String())
	}
	return out
}

// FirstPricedRow returns product, ref and price of the first catalog table row
// that carries a price. It is how a suite gets its facts when none are given.
func FirstPricedRow(md string) (product, ref, price string, ok bool) {
	var header []string
	for _, line := range strings.Split(md, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			header = nil
			continue
		}
		cells := splitRow(line)
		if len(cells) < 2 || strings.Trim(strings.Join(cells, ""), "-: ") == "" {
			continue
		}
		if header == nil {
			header = cells
			continue
		}
		last := cells[len(cells)-1]
		if !priceCell.MatchString(last) {
			continue
		}
		product, ref = cells[0], ""
		for i, h := range header {
			if i >= len(cells) {
				break
			}
			hl := strings.ToLower(h)
			switch {
			case strings.Contains(hl, "producto") || strings.Contains(hl, "servicio"):
				product = cells[i]
			case strings.HasPrefix(hl, "ref") || strings.Contains(hl, "código") || strings.Contains(hl, "codigo"):
				ref = cells[i]
			}
		}
		return product, ref, last, true
	}
	return "", "", "", false
}

func splitRow(line string) []string {
	line = strings.Trim(line, "|")
	parts := strings.Split(line, "|")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

var errNoPublicProfile = errors.New("template has no public profile")
