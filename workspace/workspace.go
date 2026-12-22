// Package workspace gives the agent somewhere to keep files, without giving it
// a filesystem.
//
// A Workspace is a map in memory, scoped to one session and discarded with it.
// Nothing here touches disk: there is no os call in this package, so a path is
// a key and not a path, and the traversal, symlink, permission and TOCTOU
// problems that come with a real filesystem simply do not arise. Quotas bound
// it so a runaway agent cannot exhaust the host's memory either.
//
// What it is for:
//
//   - the host seeds a captured webhook payload or a user's upload, so the
//     agent can work from a real example instead of an imagined one;
//   - the agent drafts a transformation function over several turns before
//     creating it on the account;
//   - the agent parks a long document it fetched, so a later turn can re-read
//     it without spending another fetch and another context window.
//
// Entries carry their Origin. Anything a person or an external system put here
// is untrusted text, and the reading tool labels it as such — the same rule
// that applies to fetched web pages applies to an uploaded file.
package workspace

import (
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
)

// Origin records where an entry came from, which decides whether its content is
// treated as trusted.
type Origin string

const (
	// FromHost marks content the embedding application placed here: an upload,
	// a captured payload, a support ticket. Untrusted.
	FromHost Origin = "host"
	// FromAgent marks content the agent wrote itself.
	FromAgent Origin = "agent"
	// FromTool marks output spilled from a tool call. It may contain customer or
	// internet-controlled text, so reads carry the untrusted-content banner.
	FromTool Origin = "tool"
)

// Entry is one stored file.
type Entry struct {
	Path    string
	Content string
	Origin  Origin
	Written time.Time
}

// Size reports the entry's byte length.
func (e Entry) Size() int { return len(e.Content) }

// Limits bound a workspace. Zero values fall back to DefaultLimits.
type Limits struct {
	MaxEntries   int
	MaxEntrySize int
	MaxTotalSize int
}

// DefaultLimits are sized for the job: a handful of payload samples and drafts,
// not a document store.
func DefaultLimits() Limits {
	return Limits{MaxEntries: 64, MaxEntrySize: 256 << 10, MaxTotalSize: 2 << 20}
}

func (l Limits) withDefaults() Limits {
	d := DefaultLimits()
	if l.MaxEntries <= 0 {
		l.MaxEntries = d.MaxEntries
	}
	if l.MaxEntrySize <= 0 {
		l.MaxEntrySize = d.MaxEntrySize
	}
	if l.MaxTotalSize <= 0 {
		l.MaxTotalSize = d.MaxTotalSize
	}
	return l
}

var (
	ErrNotFound  = errors.New("workspace: no such entry")
	ErrBadPath   = errors.New("workspace: invalid path")
	ErrTooLarge  = errors.New("workspace: entry exceeds the size limit")
	ErrTooMany   = errors.New("workspace: entry limit reached")
	ErrNoRoom    = errors.New("workspace: workspace is full")
	ErrProtected = errors.New("workspace: entry is read-only")
)

// Workspace is a session's in-memory file store. It is safe for concurrent use.
type Workspace struct {
	mu      sync.RWMutex
	entries map[string]Entry
	total   int
	limits  Limits
}

// New builds an empty workspace.
func New(limits Limits) *Workspace {
	return &Workspace{entries: make(map[string]Entry), limits: limits.withDefaults()}
}

// Limits reports the workspace's bounds.
func (w *Workspace) Limits() Limits { return w.limits }

// Seed stores host-provided content. Hosts call this before a session starts —
// it is the supported way to get a real payload in front of the agent.
func (w *Workspace) Seed(p, content string) error { return w.put(p, content, FromHost) }

// Write stores agent-authored content.
func (w *Workspace) Write(p, content string) error { return w.put(p, content, FromAgent) }

// StoreToolOutput stores content produced by a tool. It is separate from Write
// because the origin decides whether notes_read labels the content untrusted.
func (w *Workspace) StoreToolOutput(p, content string) error {
	return w.put(p, content, FromTool)
}

func (w *Workspace) put(p, content string, origin Origin) error {
	key, err := Clean(p)
	if err != nil {
		return err
	}
	if len(content) > w.limits.MaxEntrySize {
		return fmt.Errorf("%w: %d bytes, limit is %d",
			ErrTooLarge, len(content), w.limits.MaxEntrySize)
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	previous, replacing := w.entries[key]
	// Host-seeded entries are the agent's ground truth. Letting the agent
	// overwrite a captured payload with its own guess would quietly destroy the
	// only reliable thing in the workspace.
	if replacing && previous.Origin == FromHost && origin == FromAgent {
		return fmt.Errorf("%w: %s was provided by the user", ErrProtected, key)
	}
	if !replacing && len(w.entries) >= w.limits.MaxEntries {
		return fmt.Errorf("%w: %d entries", ErrTooMany, w.limits.MaxEntries)
	}

	newTotal := w.total + len(content)
	if replacing {
		newTotal -= len(previous.Content)
	}
	if newTotal > w.limits.MaxTotalSize {
		return fmt.Errorf("%w: %d bytes would exceed the %d byte limit",
			ErrNoRoom, newTotal, w.limits.MaxTotalSize)
	}

	w.entries[key] = Entry{Path: key, Content: content, Origin: origin, Written: time.Now().UTC()}
	w.total = newTotal
	return nil
}

// Read returns one entry.
func (w *Workspace) Read(p string) (Entry, error) {
	key, err := Clean(p)
	if err != nil {
		return Entry{}, err
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	entry, ok := w.entries[key]
	if !ok {
		return Entry{}, fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	return entry, nil
}

// Remove deletes an agent- or tool-written entry. Host-seeded entries are
// read-only (ErrProtected) so the agent cannot delete a captured payload and
// replace it with a guess. Removing something absent is not an error, so a
// retry after a partial failure behaves.
func (w *Workspace) Remove(p string) error {
	key, err := Clean(p)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if entry, ok := w.entries[key]; ok {
		if entry.Origin == FromHost {
			return fmt.Errorf("%w: %s was provided by the user", ErrProtected, key)
		}
		w.total -= len(entry.Content)
		delete(w.entries, key)
	}
	return nil
}

// List returns every entry, without content, ordered by path.
func (w *Workspace) List() []Entry {
	w.mu.RLock()
	defer w.mu.RUnlock()
	out := make([]Entry, 0, len(w.entries))
	for _, entry := range w.entries {
		entry.Content = ""
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// Usage reports how full the workspace is.
func (w *Workspace) Usage() (entries, bytes int) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return len(w.entries), w.total
}

// Clean normalises a path into a workspace key.
//
// The rejections here are not defence against filesystem escape — there is no
// filesystem to escape into. They keep the key space predictable, so that
// "notes/draft.js" and "./notes//draft.js" are the same entry and the agent
// cannot convince itself it has two.
func Clean(p string) (string, error) {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return "", fmt.Errorf("%w: path is empty", ErrBadPath)
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", fmt.Errorf("%w: path contains a null byte", ErrBadPath)
	}
	normalized := strings.ReplaceAll(trimmed, "\\", "/")
	if strings.HasPrefix(normalized, "/") {
		return "", fmt.Errorf("%w: %s — paths are relative to the workspace", ErrBadPath, p)
	}
	cleaned := path.Clean(normalized)
	for {
		next := path.Clean(strings.TrimSpace(cleaned))
		if next == cleaned {
			break
		}
		cleaned = next
	}
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%w: %s", ErrBadPath, p)
	}
	if len(cleaned) > 255 {
		return "", fmt.Errorf("%w: path is too long", ErrBadPath)
	}
	return cleaned, nil
}
