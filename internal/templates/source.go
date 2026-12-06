package templates

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// FSSource loads every template directory found directly under Root of FS.
// It implements ext.TemplateSource. Symlinks, hidden entries, oversized or
// too many files are rejected while reading, before any parsing.
type FSSource struct {
	FS    fs.FS
	Root  string // "." for the top of FS
	Label string // reported as Source in every manifest
}

var _ ext.TemplateSource = (*FSSource)(nil)

// DirSource returns a source for a host directory. A missing directory yields
// no templates (the template home is optional).
func DirSource(dir string) ext.TemplateSource {
	return &dirSource{dir: dir}
}

type dirSource struct{ dir string }

func (d *dirSource) LoadAll(ctx context.Context) ([]ext.TemplateManifest, error) {
	root, err := os.OpenRoot(d.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("templates: open %s: %w", d.dir, err)
	}
	defer root.Close()
	return (&FSSource{FS: root.FS(), Root: ".", Label: d.dir}).LoadAll(ctx)
}

// LoadAll implements ext.TemplateSource.
func (s *FSSource) LoadAll(ctx context.Context) ([]ext.TemplateManifest, error) {
	root := s.Root
	if root == "" {
		root = "."
	}
	entries, err := fs.ReadDir(s.FS, root)
	if err != nil {
		return nil, fmt.Errorf("templates: read %s: %w", root, err)
	}
	var out []ext.TemplateManifest
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		m, err := s.loadOne(ctx, path.Join(root, e.Name()), e.Name())
		if err != nil {
			// Surface the broken bundle as a manifest the parser rejects with a clear error.
			m = ext.TemplateManifest{ID: e.Name(), Source: s.Label, Files: map[string][]byte{loadErrorFile: []byte(err.Error())}}
		}
		out = append(out, m)
	}
	return out, nil
}

func (s *FSSource) loadOne(ctx context.Context, dir, id string) (ext.TemplateManifest, error) {
	m := ext.TemplateManifest{ID: id, Name: id, Source: s.Label, Files: map[string][]byte{}}
	total := 0
	err := fs.WalkDir(s.FS, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if p == dir {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("symlink %q is not allowed in a template", p)
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%q is not a regular file", p)
		}
		rel := strings.TrimPrefix(p, dir+"/")
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() > MaxFileBytes {
			return fmt.Errorf("file %q is larger than %d bytes", rel, MaxFileBytes)
		}
		if len(m.Files) >= MaxFiles {
			return fmt.Errorf("template has more than %d files", MaxFiles)
		}
		total += int(info.Size())
		if total > MaxTotalBytes {
			return fmt.Errorf("template is larger than %d bytes", MaxTotalBytes)
		}
		f, err := s.FS.Open(p)
		if err != nil {
			return err
		}
		b, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
		f.Close()
		if err != nil {
			return err
		}
		if len(b) > MaxFileBytes {
			return fmt.Errorf("file %q is larger than %d bytes", rel, MaxFileBytes)
		}
		if rel == "template.yaml" {
			m.RawYAML = b
			return nil
		}
		m.Files[rel] = b
		return nil
	})
	if err != nil {
		return ext.TemplateManifest{}, err
	}
	return m, nil
}

// sortedIDs is a small helper for stable reports.
func sortedIDs(m map[string]*Template) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}
