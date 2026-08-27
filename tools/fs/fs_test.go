package fs_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/harnesstest"
	fstools "github.com/webhookrelay/agent-server-harness/tools/fs"
)

var (
	reader = harness.NewGrant("fs-reader", harness.Need(fstools.Domain, harness.See))
	editor = harness.NewGrant("fs-editor", harness.Need(fstools.Domain, harness.See|harness.Change))
	full   = harness.NewGrant("fs-full", harness.Need(fstools.Domain, harness.Full))
)

// call runs a tool through the kit, never Invoke directly: the scope check
// and panic containment are part of what is being tested.
func call(t *testing.T, vfs afero.Fs, opts fstools.Options, tool string, args any, grant harness.Grant) harness.Output {
	t.Helper()
	kit, err := harness.NewKit(fstools.Tools(vfs, opts))
	require.NoError(t, err)
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	return kit.Run(context.Background(), harness.Call{Tool: tool, Args: raw, Grant: grant})
}

// The generic conformance suite covers naming, refusal precision and the
// empty grant; the bespoke tests below cover only what it cannot know.
func TestFsKitConformance(t *testing.T) {
	kit, err := harness.NewKit(fstools.Tools(afero.NewMemMapFs(), fstools.Options{}))
	require.NoError(t, err)
	suite.Run(t, &harnesstest.KitSuite{
		Kit: kit,
		Grants: map[string]harness.Grant{
			"reader": reader, "editor": editor, "full": full,
		},
		Expect: map[string][]string{
			"reader": {"fs_list", "fs_read"},
			"editor": {"fs_list", "fs_read", "fs_write"},
			"full":   {"fs_delete", "fs_list", "fs_read", "fs_write"},
		},
	})
}

func TestReaderCannotWrite(t *testing.T) {
	vfs := afero.NewMemMapFs()
	out := call(t, vfs, fstools.Options{}, "fs_write",
		map[string]string{"path": "a.txt", "content": "x"}, reader)
	require.True(t, out.Refused, "a see-only grant was allowed to write a file")

	out = call(t, vfs, fstools.Options{}, "fs_delete",
		map[string]string{"path": "a.txt"}, editor)
	require.True(t, out.Refused, "an editor grant without drop was allowed to delete")
}

func TestWriteReadRoundTrip(t *testing.T) {
	vfs := afero.NewMemMapFs()
	out := call(t, vfs, fstools.Options{}, "fs_write",
		map[string]string{"path": "drafts/plan.md", "content": "# plan"}, editor)
	require.False(t, out.Failed, out.Body)

	out = call(t, vfs, fstools.Options{}, "fs_read",
		map[string]string{"path": "drafts/plan.md"}, reader)
	require.False(t, out.Failed, out.Body)
	require.Equal(t, "# plan", out.Body)

	out = call(t, vfs, fstools.Options{}, "fs_list", map[string]string{}, reader)
	require.Contains(t, out.Body, "drafts/plan.md")
}

// Both cases matter: the traversal is rejected AND a normal nested path
// works. A cleaner that rejected everything would pass the first alone.
func TestTraversalIsRejectedInsidePathsWork(t *testing.T) {
	vfs := afero.NewMemMapFs()
	for _, p := range []string{"../secrets", "a/../../b", `..\windows`, "/../etc/passwd"} {
		out := call(t, vfs, fstools.Options{}, "fs_write",
			map[string]string{"path": p, "content": "x"}, editor)
		require.True(t, out.Failed, "path %q was permitted", p)
		require.Contains(t, out.Body, "escapes", "the model is not told why %q failed", p)
	}
	// Absolute and dotted-but-inside paths normalise rather than fail.
	for _, p := range []string{"/rooted.txt", "./a/b.txt", "a//b//c.txt"} {
		out := call(t, vfs, fstools.Options{}, "fs_write",
			map[string]string{"path": p, "content": "x"}, editor)
		require.False(t, out.Failed, "path %q was rejected: %s", p, out.Body)
	}
}

func TestWriteQuotaAndReadClip(t *testing.T) {
	vfs := afero.NewMemMapFs()
	opts := fstools.Options{MaxFileBytes: 10, MaxReadBytes: 4}

	out := call(t, vfs, opts, "fs_write",
		map[string]string{"path": "big.txt", "content": "12345678901"}, editor)
	require.True(t, out.Failed, "an oversized write was accepted")

	require.NoError(t, afero.WriteFile(vfs, "long.txt", []byte("abcdefgh"), 0o644))
	out = call(t, vfs, opts, "fs_read", map[string]string{"path": "long.txt"}, reader)
	require.False(t, out.Failed)
	require.True(t, strings.HasPrefix(out.Body, "abcd"), "clip lost the prefix: %q", out.Body)
	require.Contains(t, out.Body, "read limit", "the model is not told the file was clipped")
}

func TestDeleteIsOneFileAtATime(t *testing.T) {
	vfs := afero.NewMemMapFs()
	require.NoError(t, afero.WriteFile(vfs, "dir/a.txt", []byte("a"), 0o644))

	out := call(t, vfs, fstools.Options{}, "fs_delete", map[string]string{"path": "dir"}, full)
	require.True(t, out.Failed, "a directory delete was accepted; that is a recursive primitive")

	out = call(t, vfs, fstools.Options{}, "fs_delete", map[string]string{"path": "dir/a.txt"}, full)
	require.False(t, out.Failed, out.Body)
	if _, err := vfs.Stat("dir/a.txt"); err == nil {
		t.Fatal("the file survived its deletion")
	}
}

// A read-only backing keeps its promise even under a grant that permits
// writing: the host's Fs choice is the outer wall, the grant the inner one.
func TestReadOnlyBackingWins(t *testing.T) {
	backing := afero.NewMemMapFs()
	require.NoError(t, afero.WriteFile(backing, "readme.md", []byte("hi"), 0o644))
	vfs := afero.NewReadOnlyFs(backing)

	out := call(t, vfs, fstools.Options{}, "fs_write",
		map[string]string{"path": "new.txt", "content": "x"}, full)
	require.True(t, out.Failed, "a read-only Fs accepted a write")

	out = call(t, vfs, fstools.Options{}, "fs_read", map[string]string{"path": "readme.md"}, reader)
	require.Equal(t, "hi", out.Body)
}
