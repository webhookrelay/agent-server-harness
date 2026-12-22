package harness_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestArchitectureBoundaries enforces the repository's non-negotiable import
// invariants mechanically during `go test ./...`, even when external linters
// are not installed:
//   - Invariant 1: root harness imports neither tools/* nor workspace.
//   - Invariant 6: workspace never imports os.
//   - Vendor LLM SDKs stay inside llm/<provider>.
//   - Product SDKs stay inside examples/, evals/, and cmd/.
func TestArchitectureBoundaries(t *testing.T) {
	fset := token.NewFileSet()
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "vendor" || name == "skills" || strings.HasPrefix(name, "_") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}

		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		require.NoError(t, err)

		dir := filepath.ToSlash(filepath.Dir(path))
		for _, spec := range file.Imports {
			imp := strings.Trim(spec.Path.Value, `"`)

			if dir == "." {
				require.False(t, strings.HasPrefix(imp, "github.com/webhookrelay/agent-server-harness/tools"),
					"%s violates Invariant 1 by importing %s", path, imp)
				require.NotEqual(t, "github.com/webhookrelay/agent-server-harness/workspace", imp,
					"%s violates Invariant 1 by importing %s", path, imp)
			}
			if dir == "workspace" {
				require.NotEqual(t, "os", imp,
					"%s violates Invariant 6 by importing os", path)
			}
			if dir != "llm/anthropicprov" {
				require.False(t, strings.HasPrefix(imp, "github.com/anthropics/anthropic-sdk-go"),
					"%s leaks vendor SDK %s outside llm/anthropicprov", path, imp)
			}
			if !strings.HasPrefix(dir, "examples/") && dir != "evals" && !strings.HasPrefix(dir, "cmd/") {
				require.False(t, strings.HasPrefix(imp, "github.com/webhookrelay/webhookrelay-go"),
					"%s leaks product SDK %s into generic core", path, imp)
			}
		}
		return nil
	})
	require.NoError(t, err)
}
