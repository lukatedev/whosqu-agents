// Package migrations embeds the immutable SQLite schema migrations for engine.db and agent.db.
package migrations

import (
	"embed"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
)

// FS holds all embedded SQL migration files under engine/ and agent/.
//
//go:embed engine/*.sql agent/*.sql
var FS embed.FS

// Kind selects which embedded migration set to load.
type Kind string

const (
	KindEngine Kind = "engine"
	KindAgent  Kind = "agent"
)

// File represents one numbered SQL migration file.
type File struct {
	Version int
	Name    string
	SQL     string
}

// EngineFiles returns all embedded engine.db migrations in 1-based contiguous order.
func EngineFiles() ([]File, error) {
	return Files(KindEngine)
}

// AgentFiles returns all embedded agent.db migrations in 1-based contiguous order.
func AgentFiles() ([]File, error) {
	return Files(KindAgent)
}

// Files returns all embedded migrations for kind, validating 1-based contiguous numbering with zero gaps.
func Files(kind Kind) ([]File, error) {
	if kind != KindEngine && kind != KindAgent {
		return nil, fmt.Errorf("migrations: unknown kind %q", kind)
	}
	dir := string(kind)
	entries, err := fs.ReadDir(FS, dir)
	if err != nil {
		return nil, fmt.Errorf("migrations: read dir %s: %w", dir, err)
	}

	var files []File
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		ver, err := parseVersion(entry.Name())
		if err != nil {
			return nil, fmt.Errorf("migrations: %s/%s: %w", dir, entry.Name(), err)
		}
		data, err := fs.ReadFile(FS, path.Join(dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("migrations: read %s/%s: %w", dir, entry.Name(), err)
		}
		files = append(files, File{
			Version: ver,
			Name:    entry.Name(),
			SQL:     string(data),
		})
	}

	sort.Slice(files, func(i, j int) bool {
		if files[i].Version != files[j].Version {
			return files[i].Version < files[j].Version
		}
		return files[i].Name < files[j].Name
	})

	for i, f := range files {
		want := i + 1
		if f.Version != want {
			return nil, fmt.Errorf("migrations: %s version gap or duplicate: got %d (%s), want %d", dir, f.Version, f.Name, want)
		}
	}
	return files, nil
}

func parseVersion(filename string) (int, error) {
	prefix, _, ok := strings.Cut(filename, "_")
	if !ok || prefix == "" {
		return 0, fmt.Errorf("expected NNN_<name>.sql filename")
	}
	ver, err := strconv.Atoi(prefix)
	if err != nil || ver < 1 {
		return 0, fmt.Errorf("invalid migration version %q", prefix)
	}
	return ver, nil
}
