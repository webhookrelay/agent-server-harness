package workspace

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	harness "github.com/webhookrelay/agent-server-harness"
)

// OutputSpill persists oversized tool results into a session's quota-bounded
// workspace. The locator is a manifest rather than a host path: the model can
// retrieve every byte through notes_read without gaining filesystem access.
type OutputSpill struct {
	workspace *Workspace
	next      atomic.Uint64
}

// NewOutputSpill builds a spill callback for harness.LimitOutput.
func NewOutputSpill(w *Workspace) *OutputSpill { return &OutputSpill{workspace: w} }

// Save matches the callback accepted by harness.LimitOutput.
func (s *OutputSpill) Save(_ context.Context, call harness.Call, full string) string {
	if s == nil || s.workspace == nil {
		return "The full output could not be saved because no workspace spill store is configured."
	}

	id := s.next.Add(1)
	base := fmt.Sprintf("spills/%06d-%s", id, safeName(call.Tool))
	parts := splitUTF8(full, maxReadChars)
	paths := make([]string, 0, len(parts))
	written := make([]string, 0, len(parts)+1)
	for i, part := range parts {
		p := fmt.Sprintf("%s/part-%03d.txt", base, i+1)
		if err := s.workspace.StoreToolOutput(p, part); err != nil {
			s.cleanup(written)
			return fmt.Sprintf("The full output could not be saved in the workspace: %v", err)
		}
		paths = append(paths, p)
		written = append(written, p)
	}

	var manifest strings.Builder
	fmt.Fprintf(&manifest, "Oversized output from %s (%d bytes) is stored in %d part(s).\n", call.Tool, len(full), len(paths))
	for i, p := range paths {
		fmt.Fprintf(&manifest, "- %s (%d bytes)\n", p, len(parts[i]))
	}
	manifestPath := base + "/manifest.txt"
	if err := s.workspace.Write(manifestPath, manifest.String()); err != nil {
		s.cleanup(written)
		return fmt.Sprintf("The full output could not be saved in the workspace: %v", err)
	}

	return fmt.Sprintf("Full output saved to %s. Read that manifest with notes_read, then read its parts.", manifestPath)
}

func (s *OutputSpill) cleanup(paths []string) {
	for _, p := range paths {
		_ = s.workspace.Remove(p)
	}
}

func splitUTF8(text string, maxBytes int) []string {
	if text == "" {
		return []string{""}
	}
	if maxBytes < utf8.UTFMax {
		maxBytes = utf8.UTFMax
	}
	var out []string
	for len(text) > maxBytes {
		cut := maxBytes
		for cut > 0 && !utf8.ValidString(text[:cut]) {
			cut--
		}
		if cut == 0 {
			_, cut = utf8.DecodeRuneInString(text)
		}
		out = append(out, text[:cut])
		text = text[cut:]
	}
	return append(out, text)
}

func safeName(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 {
		return "tool"
	}
	return b.String()
}
