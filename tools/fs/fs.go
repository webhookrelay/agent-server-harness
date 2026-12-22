// Package fs gives an agent a filesystem — but only ever the one the host
// constructed. The tools operate on an afero.Fs value, so what "filesystem"
// means is a host decision made before the agent exists:
//
//	fs.Tools(afero.NewMemMapFs(), fs.Options{})                  // a scratch VFS
//	fs.Tools(afero.NewReadOnlyFs(afero.NewOsFs()), ...)          // NOT this — see below
//	fs.Tools(afero.NewBasePathFs(afero.NewOsFs(), dir), ...)     // a jailed real dir
//
// This is capability injection, not sandboxing: the security model of the
// harness holds only because the agent's reach is whatever Fs the host chose.
// Handing these tools a bare afero.NewOsFs() is handing the agent the
// process's entire filesystem, which the repo's own rules forbid. Note that
// afero.NewBasePathFs does not prevent symlink traversal out of a real host
// directory; if backing with real disk that may contain symlinks, jail it via
// Go's os.Root or use a MemMapFs. The tools themselves never import os and
// never see an absolute path: every path is cleaned and rooted before it
// touches the Fs.
package fs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"path"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/spf13/afero"

	harness "github.com/webhookrelay/agent-server-harness"
)

// Domain is the permission domain for filesystem access. It is declared here
// rather than in the root package: the harness does not assume a filesystem
// exists, and a grant only mentions this domain when a host wired these tools
// in — deliberately, with Need(fs.Domain, ...).
const Domain harness.Domain = "files"

// Options bound the tools.
type Options struct {
	// MaxFileBytes caps one written file. Zero means 256 KiB.
	MaxFileBytes int
	// MaxFiles caps the total number of files stored in the filesystem.
	// Zero means 256.
	MaxFiles int
	// MaxTotalBytes caps total bytes across all files in the filesystem so a
	// looping agent cannot exhaust host RAM or disk. Zero means 4 MiB.
	MaxTotalBytes int64
	// MaxReadBytes caps what one read returns to the model; larger files are
	// clipped with a note, because a 10 MB file in the context window helps
	// nobody. Zero means 64 KiB.
	MaxReadBytes int
	// MaxEntries caps a listing. Zero means 500.
	MaxEntries int
}

func (o Options) withDefaults() Options {
	if o.MaxFileBytes <= 0 {
		o.MaxFileBytes = 256 << 10
	}
	if o.MaxFiles <= 0 {
		o.MaxFiles = 256
	}
	if o.MaxTotalBytes <= 0 {
		o.MaxTotalBytes = 4 << 20
	}
	if o.MaxReadBytes <= 0 {
		o.MaxReadBytes = 64 << 10
	}
	if o.MaxEntries <= 0 {
		o.MaxEntries = 500
	}
	return o
}

// Tools returns the filesystem tool group over the given Fs.
func Tools(vfs afero.Fs, opts Options) []harness.Tool {
	opts = opts.withDefaults()
	return []harness.Tool{
		listFiles(vfs, opts),
		readFile(vfs, opts),
		writeFile(vfs, opts),
		deleteFile(vfs),
	}
}

// cleanPath normalises a model-supplied path into a rooted, relative one.
// The model will eventually produce "../x", "/etc/passwd" and "./a//b".
// A ".." segment is rejected rather than silently rewritten: rooted Clean
// would neutralise it anyway, but telling the model its path escaped teaches
// it faster than quietly acting somewhere it did not name.
func cleanPath(raw string) (string, error) {
	raw = strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
	for _, seg := range strings.Split(raw, "/") {
		if strings.TrimSpace(seg) == ".." {
			return "", fmt.Errorf("path %q escapes the workspace; use a path inside it", raw)
		}
	}
	p := path.Clean("/" + raw)
	for {
		trimmed := strings.TrimSpace(strings.TrimPrefix(p, "/"))
		next := path.Clean("/" + trimmed)
		if next == p {
			break
		}
		p = next
	}
	if p == "/" {
		return "", fmt.Errorf("a file path is required")
	}
	return strings.TrimPrefix(p, "/"), nil
}

func listFiles(vfs afero.Fs, opts Options) harness.Tool {
	return harness.Tool{
		Name: "fs_list",
		Purpose: "List files in the workspace filesystem, with sizes. Use it before reading " +
			"or writing so you know what already exists.",
		Params: harness.Object(
			harness.Text("prefix", "Optional directory or path prefix to list under."),
		),
		Needs: harness.Need(Domain, harness.See),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Prefix string `json:"prefix"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			prefix := ""
			if a.Prefix != "" {
				if prefix, err = cleanPath(a.Prefix); err != nil {
					return harness.Problem("%v", err), nil
				}
			}

			type entry struct {
				Path  string `json:"path"`
				Bytes int64  `json:"bytes"`
			}
			var entries []entry
			err = afero.Walk(vfs, ".", func(p string, info iofs.FileInfo, err error) error {
				if err != nil || info == nil || info.IsDir() {
					return nil
				}
				p = strings.TrimPrefix(path.Clean("/"+p), "/")
				if prefix != "" && p != prefix && !strings.HasPrefix(p, prefix+"/") {
					return nil
				}
				entries = append(entries, entry{Path: p, Bytes: info.Size()})
				return nil
			})
			if err != nil && !errors.Is(err, io.EOF) {
				return harness.Problem("could not list: %v", err), nil
			}
			sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
			clipped := false
			if len(entries) > opts.MaxEntries {
				entries = entries[:opts.MaxEntries]
				clipped = true
			}
			if len(entries) == 0 {
				return harness.Say("The workspace filesystem is empty under that prefix.").
					As("0 files"), nil
			}
			out := harness.Data(entries)
			if clipped {
				out = out.Plus("Only the first %d files are shown; narrow the prefix.", opts.MaxEntries)
			}
			return out.As("%d files", len(entries)), nil
		},
	}
}

func readFile(vfs afero.Fs, opts Options) harness.Tool {
	return harness.Tool{
		Name:    "fs_read",
		Purpose: "Read one file from the workspace filesystem.",
		Params: harness.Object(
			harness.Text("path", "The file path, e.g. 'notes/todo.md'.").Required(),
		),
		Needs: harness.Need(Domain, harness.See),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Path string `json:"path"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			p, err := cleanPath(a.Path)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			f, err := vfs.Open(p)
			if err != nil {
				return harness.Problem("No file at %q. Use fs_list to see what exists.", p), nil
			}
			defer f.Close()

			raw, err := io.ReadAll(io.LimitReader(f, int64(opts.MaxReadBytes)+1))
			if err != nil {
				return harness.Problem("could not read %s: %v", p, err), nil
			}
			out := harness.Say(string(clip(raw, opts.MaxReadBytes)))
			if len(raw) > opts.MaxReadBytes {
				out = out.Plus("The file continues past the %d-byte read limit; this is a prefix.",
					opts.MaxReadBytes)
			}
			return out.As("read %s", p), nil
		},
	}
}

func writeFile(vfs afero.Fs, opts Options) harness.Tool {
	return harness.Tool{
		Name: "fs_write",
		Purpose: "Create or overwrite one file in the workspace filesystem. Parent " +
			"directories are created for you.",
		Params: harness.Object(
			harness.Text("path", "The file path, e.g. 'drafts/plan.md'.").Required(),
			harness.Text("content", "The full file content; this replaces what was there.").Required(),
		),
		Needs: harness.Need(Domain, harness.Change),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			p, err := cleanPath(a.Path)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if len(a.Content) > opts.MaxFileBytes {
				return harness.Problem(
					"That is %d bytes and the per-file limit is %d. Split it up.",
					len(a.Content), opts.MaxFileBytes), nil
			}
			count, totalBytes, replacing, prevSize, err := fsUsage(vfs, p)
			if err != nil {
				return harness.Problem("could not check filesystem quota: %v", err), nil
			}
			if !replacing && count >= opts.MaxFiles {
				return harness.Problem(
					"The workspace filesystem already has %d files (limit %d). Delete unused files first.",
					count, opts.MaxFiles), nil
			}
			newTotal := totalBytes - prevSize + int64(len(a.Content))
			if newTotal > opts.MaxTotalBytes {
				return harness.Problem(
					"Writing %d bytes would bring total usage to %d bytes (limit %d). Delete unused files or write less.",
					len(a.Content), newTotal, opts.MaxTotalBytes), nil
			}
			if dir := path.Dir(p); dir != "." {
				if err := vfs.MkdirAll(dir, 0o755); err != nil {
					return harness.Problem("could not create %s: %v", dir, err), nil
				}
			}
			if err := afero.WriteFile(vfs, p, []byte(a.Content), 0o644); err != nil {
				return harness.Problem("could not write %s: %v", p, err), nil
			}
			return harness.Say(fmt.Sprintf("Wrote %s (%d bytes).", p, len(a.Content))).
				As("wrote %s", p), nil
		},
	}
}

func deleteFile(vfs afero.Fs) harness.Tool {
	return harness.Tool{
		Name: "fs_delete",
		Purpose: "Delete one file from the workspace filesystem. Directories are not " +
			"deleted; empty ones simply stop mattering.",
		Params: harness.Object(
			harness.Text("path", "The file path to delete.").Required(),
		),
		Needs: harness.Need(Domain, harness.Drop),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Path string `json:"path"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			p, err := cleanPath(a.Path)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			info, err := vfs.Stat(p)
			if err != nil {
				return harness.Problem("No file at %q; nothing was deleted.", p), nil
			}
			if info.IsDir() {
				// Refusing recursive deletion keeps one call's blast radius at
				// one file — the same instinct as the kit's Destructive gate.
				return harness.Problem("%q is a directory. Delete its files one by one.", p), nil
			}
			if err := vfs.Remove(p); err != nil {
				return harness.Problem("could not delete %s: %v", p, err), nil
			}
			return harness.Say("Deleted "+p+".").As("deleted %s", p), nil
		},
	}
}

func fsUsage(vfs afero.Fs, target string) (count int, total int64, replacing bool, prevSize int64, err error) {
	err = afero.Walk(vfs, ".", func(p string, info iofs.FileInfo, walkErr error) error {
		if walkErr != nil || info == nil || info.IsDir() {
			return nil
		}
		cleaned := strings.TrimPrefix(path.Clean("/"+p), "/")
		count++
		total += info.Size()
		if cleaned == target {
			replacing = true
			prevSize = info.Size()
		}
		return nil
	})
	return count, total, replacing, prevSize, err
}

func clip(b []byte, n int) []byte {
	if len(b) <= n {
		return b
	}
	cut := n
	for cut > 0 && !utf8.Valid(b[:cut]) {
		cut--
	}
	return b[:cut]
}
