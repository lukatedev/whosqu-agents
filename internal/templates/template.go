package templates

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// checkMediaIndex parses the media index and requires every listed file to be
// in the bundle (relative to the index's directory).
func (t *Template) checkMediaIndex(index string) error {
	if err := checkPath(index); err != nil {
		return fmt.Errorf("referenced path %q: %w", index, err)
	}
	raw, ok := t.files[index]
	if !ok {
		return fmt.Errorf("referenced file %q is not in the template", index)
	}
	var idx struct {
		Items []struct {
			ID   string `yaml:"id"`
			Kind string `yaml:"kind"`
			File string `yaml:"file"`
		} `yaml:"items"`
	}
	if err := yaml.Unmarshal(raw, &idx); err != nil {
		return fmt.Errorf("media index %q: %w", index, err)
	}
	for _, it := range idx.Items {
		if it.File == "" && it.Kind == "link" {
			continue
		}
		if it.File == "" {
			return fmt.Errorf("media index %q: item %q has no file", index, it.ID)
		}
		p := path.Join(path.Dir(index), it.File)
		if err := checkPath(p); err != nil {
			return fmt.Errorf("media index %q: file %q: %w", index, it.File, err)
		}
		if _, ok := t.files[p]; !ok {
			return fmt.Errorf("media index %q: file %q is not in the template", index, it.File)
		}
	}
	return nil
}

// Size limits that keep a hostile or broken template bundle bounded.
// loadErrorFile is the pseudo-file a source adds to a bundle it could not read safely.
const loadErrorFile = "_load_error.md"

const (
	MaxSpecBytes  = 64 << 10
	MaxFileBytes  = 2 << 20
	MaxFiles      = 200
	MaxTotalBytes = 16 << 20
	maxFactValue  = 500
)

var allowedExt = map[string]bool{".md": true, ".yaml": true, ".yml": true, ".png": true, ".jpg": true, ".jpeg": true, ".mp4": true}

var (
	idPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	factRefExpr = regexp.MustCompile(`\{\{fact:([^}]*)\}\}`)
	factKeyExpr = regexp.MustCompile(`^[a-z][a-z0-9_]{0,40}$`)
)

// Spec is the parsed, closed template.yaml.
type Spec struct {
	SchemaVersion     int                `yaml:"schema_version"`
	ID                string             `yaml:"id"`
	Name              string             `yaml:"name"`
	Description       string             `yaml:"description,omitempty"`
	Version           string             `yaml:"version"`
	Kind              string             `yaml:"kind"`
	Language          string             `yaml:"language"`
	Timezone          string             `yaml:"timezone,omitempty"`
	Paused            bool               `yaml:"paused,omitempty"`
	RequiredFacts     []string           `yaml:"required_facts"`
	Facts             map[string]string  `yaml:"facts"`
	Tools             []string           `yaml:"tools"`
	Profiles          map[string]Profile `yaml:"profiles"`
	Knowledge         []string           `yaml:"knowledge,omitempty"`
	PriceGuardSources []string           `yaml:"price_guard_sources,omitempty"`
	Handoff           bool               `yaml:"handoff,omitempty"`
	Limits            Limits             `yaml:"limits,omitempty"`
	Consent           *Consent           `yaml:"consent,omitempty"`
	Media             string             `yaml:"media,omitempty"`
	Evals             string             `yaml:"evals,omitempty"`
}

// Profile is one conversation profile of a template.
type Profile struct {
	Public      bool     `yaml:"public,omitempty"`
	Persona     string   `yaml:"persona"`
	Rules       string   `yaml:"rules"`
	Tools       []string `yaml:"tools"`
	Collections []string `yaml:"collections,omitempty"`
}

// Limits are per-agent defaults; zero means "engine default".
type Limits struct {
	DailyUSD        float64 `yaml:"daily_usd,omitempty"`
	MonthlyUSD      float64 `yaml:"monthly_usd,omitempty"`
	PerMinute       int     `yaml:"per_minute,omitempty"`
	Burst           int     `yaml:"burst,omitempty"`
	MaxModelCalls   int     `yaml:"max_model_calls,omitempty"`
	MaxOutputTokens int     `yaml:"max_output_tokens,omitempty"`
	IdleReset       string  `yaml:"idle_reset,omitempty"`
}

// Consent describes the privacy notice shown before the first reply.
type Consent struct {
	Enabled bool     `yaml:"enabled"`
	Version string   `yaml:"version"`
	Notice  string   `yaml:"notice,omitempty"`
	Accept  []string `yaml:"accept,omitempty"`
}

// Template is a validated template bundle. It is shared by every reader of the
// registry and must be treated as read-only: do not modify Spec or its maps and
// slices.
type Template struct {
	Spec   Spec
	Source string
	Digest string
	files  map[string][]byte
}

// ID returns the template id.
func (t *Template) ID() string { return t.Spec.ID }

// File returns a copy of a bundled file.
func (t *Template) File(name string) ([]byte, bool) {
	b, ok := t.files[name]
	return slices.Clone(b), ok
}

// FileNames lists the bundled files (not template.yaml), sorted.
func (t *Template) FileNames() []string {
	return slices.Sorted(maps.Keys(t.files))
}

// PublicProfile returns the customer-facing profile name ("customer" first).
func (t *Template) PublicProfile() (string, bool) {
	if p, ok := t.Spec.Profiles["customer"]; ok && p.Public {
		return "customer", true
	}
	for _, n := range slices.Sorted(maps.Keys(t.Spec.Profiles)) {
		if t.Spec.Profiles[n].Public {
			return n, true
		}
	}
	return "", false
}

func (t *Template) text(name string) string { return string(t.files[name]) }

// Parse validates one manifest against the closed schema and the compiled tool catalog.
func Parse(m ext.TemplateManifest, catalog ext.ToolCatalog) (*Template, error) {
	if catalog == nil {
		return nil, errors.New("templates: a tool catalog is required (fail closed)")
	}
	if b, ok := m.Files[loadErrorFile]; ok {
		return nil, fmt.Errorf("template could not be read: %s", b)
	}
	if len(m.RawYAML) == 0 {
		return nil, errors.New("template.yaml is missing")
	}
	if len(m.RawYAML) > MaxSpecBytes {
		return nil, fmt.Errorf("template.yaml is larger than %d bytes", MaxSpecBytes)
	}
	if err := checkFiles(m.Files); err != nil {
		return nil, err
	}

	var doc any
	if err := yaml.Unmarshal(m.RawYAML, &doc); err != nil {
		return nil, fmt.Errorf("template.yaml is not valid YAML: %w", err)
	}
	if err := validateSchema(doc); err != nil {
		return nil, err
	}
	var spec Spec
	dec := yaml.NewDecoder(bytes.NewReader(m.RawYAML))
	dec.KnownFields(true)
	if err := dec.Decode(&spec); err != nil {
		return nil, fmt.Errorf("template.yaml has an unknown or invalid field: %w", err)
	}
	if m.ID != "" && m.ID != spec.ID {
		return nil, fmt.Errorf("template id %q does not match its directory %q", spec.ID, m.ID)
	}

	t := &Template{Spec: spec, Source: m.Source, files: make(map[string][]byte, len(m.Files))}
	for k, v := range m.Files {
		t.files[k] = slices.Clone(v)
	}
	if err := t.validate(catalog); err != nil {
		return nil, fmt.Errorf("template %q: %w", spec.ID, err)
	}
	t.Digest = digest(m.RawYAML, t.files)
	return t, nil
}

func digest(raw []byte, files map[string][]byte) string {
	h := sha256.New()
	h.Write(raw)
	for _, n := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(h, "\x00%s\x00%d\x00", n, len(files[n]))
		h.Write(files[n])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func checkFiles(files map[string][]byte) error {
	if len(files) > MaxFiles {
		return fmt.Errorf("template has more than %d files", MaxFiles)
	}
	total := 0
	for name, b := range files {
		if err := checkPath(name); err != nil {
			return fmt.Errorf("file %q: %w", name, err)
		}
		if !allowedExt[strings.ToLower(path.Ext(name))] {
			return fmt.Errorf("file %q: extension not allowed in a template", name)
		}
		if len(b) > MaxFileBytes {
			return fmt.Errorf("file %q is larger than %d bytes", name, MaxFileBytes)
		}
		total += len(b)
	}
	if total > MaxTotalBytes {
		return fmt.Errorf("template is larger than %d bytes", MaxTotalBytes)
	}
	return nil
}

// checkPath accepts only clean, relative, slash-separated paths.
func checkPath(p string) error {
	if p == "" || strings.ContainsAny(p, "\\\x00") || strings.HasPrefix(p, "/") {
		return errors.New("path must be relative and use forward slashes")
	}
	if path.Clean(p) != p {
		return errors.New("path must be clean")
	}
	for _, seg := range strings.Split(p, "/") {
		if strings.HasPrefix(seg, ".") {
			return errors.New("path must not contain dot segments or hidden names")
		}
	}
	return nil
}

func (t *Template) validate(catalog ext.ToolCatalog) error {
	s := &t.Spec
	if s.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported schema_version %d", s.SchemaVersion)
	}
	if !idPattern.MatchString(s.ID) {
		return fmt.Errorf("invalid id %q", s.ID)
	}

	known := make(map[string]bool)
	for _, n := range catalog.Names() {
		known[n] = true
	}
	var unknown []string
	declared := make(map[string]bool, len(s.Tools))
	for _, n := range s.Tools {
		declared[n] = true
		if !known[n] {
			unknown = append(unknown, n)
		}
	}
	for _, pn := range slices.Sorted(maps.Keys(s.Profiles)) {
		for _, n := range s.Profiles[pn].Tools {
			if !declared[n] {
				return fmt.Errorf("profile %q uses tool %q that the template does not declare in tools", pn, n)
			}
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("unknown tools (not in the compiled tool catalog): %s", strings.Join(unknown, ", "))
	}

	for _, k := range s.RequiredFacts {
		if _, ok := s.Facts[k]; !ok {
			return fmt.Errorf("required fact %q is not declared in facts", k)
		}
	}
	if s.Kind != "demo" && len(s.RequiredFacts) == 0 {
		return errors.New("a non-demo template must declare required_facts")
	}
	if s.Kind == "community" {
		if s.Evals == "" {
			return errors.New("a community template must ship a synthetic eval file")
		}
		if s.Consent == nil || !s.Consent.Enabled {
			return errors.New("a community template must enable the consent notice")
		}
	}
	if _, ok := t.PublicProfile(); !ok {
		return errors.New("template needs one public (customer-facing) profile")
	}

	var refs []string
	for _, pn := range slices.Sorted(maps.Keys(s.Profiles)) {
		p := s.Profiles[pn]
		refs = append(refs, p.Persona, p.Rules)
	}
	refs = append(refs, s.Knowledge...)
	refs = append(refs, s.PriceGuardSources...)
	for _, r := range []string{s.Media, s.Evals} {
		if r != "" {
			refs = append(refs, r)
		}
	}
	if s.Consent != nil && s.Consent.Notice != "" {
		refs = append(refs, s.Consent.Notice)
	}
	if s.Media != "" {
		if err := t.checkMediaIndex(s.Media); err != nil {
			return err
		}
	}
	for _, r := range refs {
		if err := checkPath(r); err != nil {
			return fmt.Errorf("referenced path %q: %w", r, err)
		}
		if _, ok := t.files[r]; !ok {
			return fmt.Errorf("referenced file %q is not in the template", r)
		}
	}
	for name, b := range t.files {
		if strings.ToLower(path.Ext(name)) != ".md" {
			continue
		}
		for _, m := range factRefExpr.FindAllSubmatch(b, -1) {
			if _, ok := s.Facts[string(m[1])]; !ok {
				return fmt.Errorf("file %q references undeclared fact %q", name, m[1])
			}
		}
	}
	return nil
}

// MissingFacts lists the required facts that are absent or blank in provided.
func (t *Template) MissingFacts(provided map[string]string) []string {
	var missing []string
	for _, k := range t.Spec.RequiredFacts {
		if strings.TrimSpace(provided[k]) == "" {
			missing = append(missing, k)
		}
	}
	return missing
}

// Instantiate checks the required business facts and returns the bundle's
// Markdown files with {{fact:key}} placeholders replaced. A fact value must be a
// single line without placeholders, so a business cannot rewrite the rules.
func (t *Template) Instantiate(provided map[string]string) (map[string][]byte, error) {
	if missing := t.MissingFacts(provided); len(missing) > 0 {
		return nil, fmt.Errorf("missing required business facts: %s", strings.Join(missing, ", "))
	}
	for k, v := range provided {
		if !factKeyExpr.MatchString(k) {
			return nil, fmt.Errorf("invalid fact key %q", k)
		}
		if _, ok := t.Spec.Facts[k]; !ok {
			return nil, fmt.Errorf("fact %q is not declared by the template", k)
		}
		if len(v) > maxFactValue || strings.ContainsAny(v, "\n\r\x00") || strings.Contains(v, "{{") {
			return nil, fmt.Errorf("fact %q must be one line of at most %d characters without placeholders", k, maxFactValue)
		}
	}
	out := make(map[string][]byte, len(t.files))
	for name, b := range t.files {
		if strings.ToLower(path.Ext(name)) == ".md" {
			b = factRefExpr.ReplaceAllFunc(b, func(m []byte) []byte {
				key := string(factRefExpr.FindSubmatch(m)[1])
				if v, ok := provided[key]; ok {
					return []byte(v)
				}
				return m
			})
		}
		out[name] = slices.Clone(b)
	}
	return out, nil
}
