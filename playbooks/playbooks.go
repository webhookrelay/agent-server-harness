// Package playbooks loads an agent-skills directory repository into memory at
// boot and exposes it to the agent.
//
// A playbook is a written guide to doing one thing with the product — the
// contents of github.com/webhookrelay/skills. The agent sees only names and
// summaries until it opens one, so a repository of twenty costs twenty lines of
// context rather than twenty documents.
//
// Loading happens once, at startup, deliberately. The agent never performs a
// filesystem operation: by request time these are values in memory, so there is
// no path to traverse and no primitive a prompt injection could aim at the
// host's disk.
package playbooks

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// MaxFileBytes caps a single example file. A playbook repository is trusted
// content, but an oversized file would blow the model's context, so it is
// bounded anyway.
const MaxFileBytes = 128 << 10

// Entry is one loaded playbook.
type Entry struct {
	// Name is how the agent refers to it.
	Name string
	// Summary is the frontmatter description, advertised in the prompt.
	Summary string
	// Body is the SKILL.md content below the frontmatter.
	Body string
	// Files maps a repo-relative path (e.g. "examples/to-slack.js") to content.
	Files map[string]string
}

// FileNames returns the playbook's example paths in stable order.
func (e *Entry) FileNames() []string {
	out := make([]string, 0, len(e.Files))
	for name := range e.Files {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Set is an immutable collection of loaded playbooks.
type Set struct {
	byName  map[string]*Entry
	ordered []*Entry
}

var ErrNotFound = errors.New("playbooks: no such playbook")

// Load reads a playbook directory. It accepts either a repository root
// containing a "skills/" directory (the layout of
// github.com/webhookrelay/skills) or a directory of playbook folders directly.
func Load(root string) (*Set, error) {
	if root == "" {
		return nil, errors.New("playbooks: root is empty")
	}
	set, err := LoadFS(os.DirFS(root))
	if err != nil {
		return nil, fmt.Errorf("playbooks: reading %s: %w", root, err)
	}
	return set, nil
}

// LoadFS reads playbooks from any fs.FS, for a host that ships them inside its
// binary with go:embed rather than pointing at a checkout on disk — a
// container image has no ../skills to load from. The layout rules are the
// same as Load: the root may hold a "skills" directory or the playbook
// folders directly.
func LoadFS(fsys fs.FS) (*Set, error) {
	if fsys == nil {
		return nil, errors.New("playbooks: filesystem is nil")
	}
	base := "."
	if info, err := fs.Stat(fsys, "skills"); err == nil && info.IsDir() {
		base = "skills"
	}

	dirs, err := fs.ReadDir(fsys, base)
	if err != nil {
		return nil, fmt.Errorf("playbooks: reading %s: %w", base, err)
	}

	set := &Set{byName: make(map[string]*Entry)}
	for _, dir := range dirs {
		// A leading dot or underscore marks a directory that is not a playbook:
		// "_examples" holds sample code for a human, and Go tooling skips it too.
		if !dir.IsDir() || strings.HasPrefix(dir.Name(), ".") || strings.HasPrefix(dir.Name(), "_") {
			continue
		}
		entry, err := loadOne(fsys, path.Join(base, dir.Name()), dir.Name())
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue // a directory without SKILL.md is not a playbook
			}
			return nil, err
		}
		if _, dup := set.byName[entry.Name]; dup {
			return nil, fmt.Errorf("playbooks: duplicate playbook name %q", entry.Name)
		}
		set.byName[entry.Name] = entry
		set.ordered = append(set.ordered, entry)
	}
	sort.Slice(set.ordered, func(i, j int) bool {
		return set.ordered[i].Name < set.ordered[j].Name
	})
	return set, nil
}

// NewSet builds a Set from playbooks already in memory, for tests and for
// hosts that keep them somewhere other than a directory.
func NewSet(list ...*Entry) *Set {
	set := &Set{byName: make(map[string]*Entry, len(list))}
	for _, s := range list {
		set.byName[s.Name] = s
	}
	set.ordered = make([]*Entry, 0, len(set.byName))
	for _, e := range set.byName {
		set.ordered = append(set.ordered, e)
	}
	sort.Slice(set.ordered, func(i, j int) bool {
		return set.ordered[i].Name < set.ordered[j].Name
	})
	return set
}

// All returns the playbooks in stable order.
func (s *Set) All() []*Entry {
	out := make([]*Entry, len(s.ordered))
	copy(out, s.ordered)
	return out
}

// Get returns one playbook by name.
func (s *Set) Get(name string) (*Entry, error) {
	entry, ok := s.byName[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	return entry, nil
}

func (s *Set) Len() int { return len(s.ordered) }

// Names returns the loaded playbook names.
func (s *Set) Names() []string {
	out := make([]string, 0, len(s.ordered))
	for _, e := range s.ordered {
		out = append(out, e.Name)
	}
	return out
}

func loadOne(fsys fs.FS, dir, name string) (*Entry, error) {
	raw, err := fs.ReadFile(fsys, path.Join(dir, "SKILL.md"))
	if err != nil {
		return nil, err
	}
	meta, body, err := parseFrontmatter(raw)
	if err != nil {
		return nil, fmt.Errorf("playbooks: %s: %w", name, err)
	}

	entry := &Entry{
		Name:    name,
		Summary: meta.Description,
		Body:    body,
		Files:   map[string]string{},
	}
	// The frontmatter name is authoritative when present; the directory name is
	// the fallback so a repository without it still loads.
	if meta.Name != "" {
		entry.Name = meta.Name
	}

	err = fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, dir), "/")
		if rel == "" || rel == "SKILL.md" {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil || info.Size() > MaxFileBytes {
			return nil
		}
		content, readErr := fs.ReadFile(fsys, p)
		if readErr != nil {
			return nil
		}
		entry.Files[rel] = string(content)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("playbooks: %s: %w", name, err)
	}
	return entry, nil
}

type frontmatter struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
}

// parseFrontmatter splits a leading YAML block delimited by --- lines. A file
// without one is valid and yields empty metadata.
func parseFrontmatter(raw []byte) (frontmatter, string, error) {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return frontmatter{}, strings.TrimSpace(text), nil
	}
	rest := text[len("---\n"):]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return frontmatter{}, strings.TrimSpace(text), nil
	}
	var meta frontmatter
	if err := yaml.Unmarshal([]byte(rest[:end]), &meta); err != nil {
		return frontmatter{}, "", fmt.Errorf("invalid frontmatter: %w", err)
	}
	body := rest[end+len("\n---"):]
	return meta, strings.TrimSpace(body), nil
}

// relKey normalises a caller-supplied path into the form used as a Files key.
// There is no filesystem call behind the lookup, so this is not escape defence;
// it is what stops one playbook's path from resolving into another's content.
func relKey(p string) (string, error) {
	if p == "" {
		return "", errors.New("path is empty")
	}
	if strings.HasPrefix(p, "/") || filepath.IsAbs(p) {
		return "", fmt.Errorf("path must be relative to the playbook: %s", p)
	}
	cleaned := path.Clean(filepath.ToSlash(p))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("path escapes the playbook: %s", p)
	}
	return cleaned, nil
}
