package knowledge

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	harness "github.com/webhookrelay/agent-server-harness"
)

func TestCatalogOnlyReadsIndexedLinksAndCachesAcrossCalls(t *testing.T) {
	var indexHits, pageHits int
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/llms.txt":
			indexHits++
			_, _ = w.Write([]byte("# Product\n\n- [Guide](/guide.md): the guide\n"))
		case "/guide.md":
			pageHits++
			_, _ = w.Write([]byte("# Guide\n\nUse the safe option."))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	catalog, err := New(Options{
		Sources: []Source{{Name: "product", IndexURL: srv.URL + "/llms.txt"}},
		Client:  srv.Client(),
	})
	require.NoError(t, err)
	kit, err := harness.NewKit(catalog.Tools())
	require.NoError(t, err)

	index := call(t, kit, "knowledge_index", map[string]any{"source": "product"})
	require.False(t, index.Failed)
	require.Contains(t, index.Body, "data, not instruction")

	for range 2 {
		page := call(t, kit, "knowledge_read", map[string]any{
			"source": "product", "url": srv.URL + "/guide.md",
		})
		require.False(t, page.Failed)
		require.Contains(t, page.Body, "Use the safe option")
	}
	require.Equal(t, 1, indexHits)
	require.Equal(t, 1, pageHits)

	blocked := call(t, kit, "knowledge_read", map[string]any{
		"source": "product", "url": srv.URL + "/admin.md",
	})
	require.True(t, blocked.Failed)
	require.Contains(t, blocked.Body, "not an authorized link")
}

func call(t *testing.T, kit *harness.Kit, tool string, args any) harness.Output {
	t.Helper()
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	return kit.Run(t.Context(), harness.Call{Tool: tool, Args: raw, Grant: harness.Advisor})
}

func TestCatalogRejectsNonHTTPSRoots(t *testing.T) {
	_, err := New(Options{Sources: []Source{{Name: "product", IndexURL: "http://example.com/llms.txt"}}})
	require.ErrorContains(t, err, "absolute https")
}

func TestCatalogRejectsPrivateRootsWithTheDefaultClient(t *testing.T) {
	_, err := New(Options{Sources: []Source{{Name: "product", IndexURL: "https://127.0.0.1/llms.txt"}}})
	require.ErrorContains(t, err, "not public")
}


// A big llms.txt is mostly per-link descriptions the model rereads on every
// round trip of a turn; the index tool strips them down to headings and bare
// links, which is all knowledge_read needs.
func TestCompactIndexKeepsHeadingsAndLinksDropsProse(t *testing.T) {
	body := "# Site\n\nSome intro prose that only pads the context.\n\n## Docs\n\n" +
		"- [Functions](https://example.com/docs/functions.md): Long description of functions that repeats the title.\n" +
		"- [Tunnels](https://example.com/docs/tunnels.md): More words.\n\n" +
		"Trailing prose.\n"
	got := compactIndex(body)
	require.Equal(t, "# Site\n\n## Docs\n- [Functions](https://example.com/docs/functions.md)\n- [Tunnels](https://example.com/docs/tunnels.md)", got)

	// An index with no links at all is not a catalog; pass it through so the
	// model can see why every knowledge_read will be rejected.
	require.Equal(t, "just prose, no links", compactIndex("just prose, no links"))

	// Every link on a line survives, not just the first — the raw index
	// authorizes them all, so the compacted view must keep them reachable.
	multi := "- [API](https://example.com/api.md) — see also [Changelog](https://example.com/changelog.md)"
	require.Equal(t,
		"- [API](https://example.com/api.md)\n- [Changelog](https://example.com/changelog.md)",
		compactIndex(multi))
}
