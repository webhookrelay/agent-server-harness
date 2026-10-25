package knowledge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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

// Documentation sites commonly list human URLs ("/docs/guide/") in llms.txt,
// ignore Accept: text/markdown and serve large HTML there, while publishing
// the page as markdown at the ".md" sibling. knowledge_read must read the
// sibling and never hand the model HTML.
func TestReadPrefersMarkdownSiblingAndNeverReturnsHTML(t *testing.T) {
	hits := map[string]int{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits[r.URL.Path]++
		switch r.URL.Path {
		case "/llms.txt":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("# Product\n\n" +
				"- [Guide](/docs/guide/): has a markdown sibling\n" +
				"- [Bare](/docs/bare): no trailing slash, has a sibling\n" +
				"- [Legacy](/docs/legacy/): HTML only\n" +
				"- [Plain](/docs/plain/): plain text, no sibling\n"))
		case "/docs/guide.md", "/docs/bare.md":
			w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
			_, _ = w.Write([]byte("# Guide\n\nUse the safe option."))
		case "/docs/guide/", "/docs/bare", "/docs/legacy/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<!doctype html><html><body>" + strings.Repeat("x", 200<<10) + "</body></html>"))
		case "/docs/plain/":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("plain page"))
		default:
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("<html>not found</html>"))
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

	for _, path := range []string{"/docs/guide/", "/docs/bare"} {
		page := call(t, kit, "knowledge_read", map[string]any{"source": "product", "url": srv.URL + path})
		require.False(t, page.Failed, page.Body)
		require.Contains(t, page.Body, "Use the safe option")
		require.Contains(t, page.Body, "Source: "+srv.URL+path, "the human URL stays the citation")
		require.NotContains(t, page.Body, "<html")
	}
	require.Zero(t, hits["/docs/guide/"], "the HTML page is not fetched when the sibling exists")

	legacy := call(t, kit, "knowledge_read", map[string]any{"source": "product", "url": srv.URL + "/docs/legacy/"})
	require.True(t, legacy.Failed)
	require.Contains(t, legacy.Body, "HTML and has no markdown version")
	require.Contains(t, legacy.Body, "could not be read")
	require.NotContains(t, legacy.Body, "xxxx")

	for range 2 {
		plain := call(t, kit, "knowledge_read", map[string]any{"source": "product", "url": srv.URL + "/docs/plain/"})
		require.False(t, plain.Failed, plain.Body)
		require.Contains(t, plain.Body, "plain page")
	}
	require.Equal(t, 1, hits["/docs/plain.md"], "a missing sibling is remembered for the cache TTL")
	require.Equal(t, 1, hits["/docs/plain/"])

	// The sibling is derived from an authorized URL; it does not authorize
	// reading other .md paths directly.
	direct := call(t, kit, "knowledge_read", map[string]any{"source": "product", "url": srv.URL + "/docs/guide.md"})
	require.True(t, direct.Failed)
	require.Contains(t, direct.Body, "not an authorized link")
}

// A transient sibling failure (5xx) is not remembered as a miss: the next
// read tries the markdown sibling again instead of the oversized HTML page.
func TestTransientSiblingFailureIsRetried(t *testing.T) {
	siblingHits := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/llms.txt":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("- [Guide](/docs/guide/)\n"))
		case "/docs/guide.md":
			siblingHits++
			if siblingHits == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = w.Write([]byte("# Guide"))
		default:
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>big</html>"))
		}
	}))
	t.Cleanup(srv.Close)
	catalog, err := New(Options{Sources: []Source{{Name: "product", IndexURL: srv.URL + "/llms.txt"}}, Client: srv.Client()})
	require.NoError(t, err)
	kit, err := harness.NewKit(catalog.Tools())
	require.NoError(t, err)

	first := call(t, kit, "knowledge_read", map[string]any{"source": "product", "url": srv.URL + "/docs/guide/"})
	require.True(t, first.Failed, "503 sibling, HTML page: nothing readable yet")
	second := call(t, kit, "knowledge_read", map[string]any{"source": "product", "url": srv.URL + "/docs/guide/"})
	require.False(t, second.Failed, second.Body)
	require.Contains(t, second.Body, "# Guide")
	require.Equal(t, 2, siblingHits)
}

func TestAbsentOnlyForDefiniteMisses(t *testing.T) {
	require.True(t, absent(statusError(http.StatusNotFound)))
	require.True(t, absent(statusError(http.StatusGone)))
	require.True(t, absent(errNotText))
	require.False(t, absent(statusError(http.StatusServiceUnavailable)))
	require.False(t, absent(statusError(http.StatusTooManyRequests)))
	require.False(t, absent(context.DeadlineExceeded))
}

func TestMarkdownSibling(t *testing.T) {
	for in, want := range map[string]string{
		"https://example.com/docs/guide/":     "https://example.com/docs/guide.md",
		"https://example.com/docs/guide":      "https://example.com/docs/guide.md",
		"https://example.com/docs/guide/?x=1": "https://example.com/docs/guide.md",
		"https://example.com/docs/guide.md":   "",
		"https://example.com/llms.txt":        "",
		"https://example.com/":                "",
		"https://example.com":                 "",
		"https://example.com/v1.2/docs/":      "https://example.com/v1.2/docs.md",
	} {
		require.Equal(t, want, markdownSibling(in), in)
	}
}

func TestTextual(t *testing.T) {
	require.True(t, textual("text/markdown; charset=utf-8", nil))
	require.True(t, textual("text/plain", nil))
	require.False(t, textual("text/html; charset=utf-8", nil))
	require.False(t, textual("application/json", nil))
	require.True(t, textual("", []byte("# heading")))
	require.False(t, textual("", []byte("  <!DOCTYPE html><html>")))
}

// The index itself must also be text: an HTML page served with 200 is not
// a catalog.
func TestIndexRejectsHTML(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html>maintenance</html>"))
	}))
	t.Cleanup(srv.Close)
	catalog, err := New(Options{Sources: []Source{{Name: "product", IndexURL: srv.URL + "/llms.txt"}}, Client: srv.Client()})
	require.NoError(t, err)
	kit, err := harness.NewKit(catalog.Tools())
	require.NoError(t, err)
	index := call(t, kit, "knowledge_index", map[string]any{"source": "product"})
	require.True(t, index.Failed)
	require.NotContains(t, index.Body, "maintenance")
}
