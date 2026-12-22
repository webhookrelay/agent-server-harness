package fs

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"

	harness "github.com/webhookrelay/agent-server-harness"
)

func TestQuotasBoundFileCountAndTotalBytes(t *testing.T) {
	vfs := afero.NewMemMapFs()
	kit, err := harness.NewKit(Tools(vfs, Options{MaxFiles: 2, MaxFileBytes: 20, MaxTotalBytes: 25}))
	require.NoError(t, err)
	grant := harness.NewGrant("fs", harness.Need(Domain, harness.Full))

	write := func(p, content string) harness.Output {
		raw, _ := json.Marshal(map[string]string{"path": p, "content": content})
		return kit.Run(context.Background(), harness.Call{Tool: "fs_write", Args: raw, Grant: grant})
	}

	require.False(t, write("a.txt", "1234567890").Failed)
	require.False(t, write("b.txt", "1234567890").Failed)

	// File count cap blocks a third file.
	overFiles := write("c.txt", "1")
	require.True(t, overFiles.Failed)
	require.Contains(t, overFiles.Body, "limit 2")

	// Replacing an existing file obeys MaxTotalBytes.
	overBytes := write("b.txt", strings.Repeat("x", 16))
	require.True(t, overBytes.Failed)
	require.Contains(t, overBytes.Body, "limit 25")

	// Replacing within MaxTotalBytes succeeds.
	require.False(t, write("b.txt", strings.Repeat("x", 15)).Failed)
}

func FuzzCleanPath(f *testing.F) {
	f.Add("notes/todo.md")
	f.Add("../etc/passwd")
	f.Add("a\\..\\b")
	f.Add("/")
	f.Fuzz(func(t *testing.T, raw string) {
		p, err := cleanPath(raw)
		if err != nil {
			return
		}
		if p == "" || strings.HasPrefix(p, "/") || p == "." || p == ".." || slices.Contains(strings.Split(p, "/"), "..") {
			t.Fatalf("cleanPath(%q) returned unsafe path %q", raw, p)
		}
		again, err := cleanPath(p)
		if err != nil || again != p {
			t.Fatalf("cleanPath not idempotent: %q -> %q -> %q (%v)", raw, p, again, err)
		}
	})
}
