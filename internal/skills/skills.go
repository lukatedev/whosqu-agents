// Package skills loads operator-written SKILL.md files:
// profiles/<profile>/skills/<name>/SKILL.md. Only the name and description go in
// the prompt; the body is loaded on demand. There is no way to write a skill from
// the engine.
package skills

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/lukatedev/whosqu-agents/internal/media/storage"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	maxSize        = 64 << 10
	maxDescription = 500
	maxSkills      = 100
)

// ErrNotFound means the profile has no such skill.
var ErrNotFound = errors.New("skills: no such skill")

// Skill is one parsed SKILL.md.
type Skill struct {
	Name        string
	Description string
	Body        string
}

// Library reads the skills of the profiles of one agent.
type Library struct {
	home   storage.Home
	tenant core.TenantID
}

// New returns the skills of an agent.
func New(home storage.Home, tenant core.TenantID) *Library {
	return &Library{home: home, tenant: tenant}
}

// open confines every read to the skills directory of the profile: names and
// symlinks cannot lead outside it.
func (l *Library) open(profile core.ProfileID) (*os.Root, error) {
	if l.home == nil || !core.ValidTenantID(l.tenant) || !core.ValidTenantID(core.TenantID(profile)) {
		return nil, core.ErrInvalidIdentity
	}
	tenant, err := l.home.TenantSubRoot(l.tenant, ".")
	if err != nil {
		return nil, err
	}
	defer tenant.Close()
	return storage.OpenDir(tenant, path.Join("profiles", string(profile), "skills"), false)
}

func read(root *os.Root, name string) (Skill, error) {
	skill, err := storage.OpenDir(root, name, false)
	if err != nil {
		return Skill{}, err
	}
	defer skill.Close()
	f, err := storage.OpenRegular(skill, "SKILL.md", os.O_RDONLY)
	if err != nil {
		return Skill{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return Skill{}, err
	}
	if len(data) > maxSize {
		return Skill{}, errors.New("larger than 64 KiB")
	}
	return parse(name, data)
}

// parse reads the YAML front matter (name, description) and the Markdown body.
// Other front matter keys are ignored, for compatibility with published skills.
func parse(dir string, data []byte) (Skill, error) {
	data = bytes.ReplaceAll(bytes.TrimPrefix(data, []byte("\ufeff")), []byte("\r\n"), []byte("\n"))
	rest, ok := bytes.CutPrefix(data, []byte("---\n"))
	if !ok {
		return Skill{}, errors.New("missing front matter")
	}
	head, body, ok := bytes.Cut(rest, []byte("\n---\n"))
	if !ok && bytes.HasSuffix(rest, []byte("\n---")) {
		head, ok = bytes.TrimSuffix(rest, []byte("\n---")), true
	}
	if !ok {
		return Skill{}, errors.New("unterminated front matter")
	}
	var meta struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
	}
	if err := yaml.Unmarshal(head, &meta); err != nil {
		return Skill{}, fmt.Errorf("front matter: %w", err)
	}
	if meta.Name == "" {
		meta.Name = dir
	}
	meta.Description = strings.Join(strings.Fields(meta.Description), " ")
	if meta.Name != dir || meta.Description == "" || len(meta.Description) > maxDescription {
		return Skill{}, errors.New("name must match the directory and a description of up to 500 bytes is required")
	}
	return Skill{Name: meta.Name, Description: meta.Description, Body: strings.TrimSpace(string(body))}, nil
}

// Index returns the valid skills of a profile sorted by name, without bodies.
// The error lists the invalid ones; the valid ones are still returned.
func (l *Library) Index(profile core.ProfileID) ([]Skill, error) {
	root, err := l.open(profile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("skills: %w", err)
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, fmt.Errorf("skills: %w", err)
	}
	var out []Skill
	var bad []error
	for _, e := range entries {
		if !e.IsDir() || !core.ValidTenantID(core.TenantID(e.Name())) || len(out) == maxSkills {
			continue
		}
		s, err := read(root, e.Name())
		if err != nil {
			bad = append(bad, fmt.Errorf("skills: %s: %w", e.Name(), err))
			continue
		}
		s.Body = ""
		out = append(out, s)
	}
	return out, errors.Join(bad...)
}

// Load reads the current file on each call so edits take effect on the next turn.
func (l *Library) Load(profile core.ProfileID, name string) (Skill, error) {
	if !core.ValidTenantID(core.TenantID(name)) {
		return Skill{}, ErrNotFound
	}
	root, err := l.open(profile)
	if errors.Is(err, fs.ErrNotExist) {
		return Skill{}, ErrNotFound
	}
	if err != nil {
		return Skill{}, fmt.Errorf("skills: %w", err)
	}
	defer root.Close()
	s, err := read(root, name)
	if err != nil {
		return Skill{}, fmt.Errorf("%w: %s: %v", ErrNotFound, name, err)
	}
	return s, nil
}
