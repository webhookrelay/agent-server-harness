package knowledge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	harness "github.com/webhookrelay/agent-server-harness"
)

func TestCacheSizeIsBoundedAndEmptyConditionalHeadersOmitted(t *testing.T) {
	var sawEmptyCondHeader bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Header["If-None-Match"]; ok && r.Header.Get("If-None-Match") == "" {
			sawEmptyCondHeader = true
		}
		if _, ok := r.Header["If-Modified-Since"]; ok && r.Header.Get("If-Modified-Since") == "" {
			sawEmptyCondHeader = true
		}
		if r.URL.Path == "/llms.txt" {
			_, _ = fmt.Fprintf(w, "- [p1](https://%s/p1)\n- [p2](https://%s/p2)\n- [p3](https://%s/p3)\n", r.Host, r.Host, r.Host)
			return
		}
		_, _ = fmt.Fprintf(w, "body of %s", r.URL.Path)
	}))
	t.Cleanup(srv.Close)

	cat, err := New(Options{
		Sources:         []Source{{Name: "test", IndexURL: srv.URL + "/llms.txt"}},
		Client:          srv.Client(),
		CacheTTL:        10 * time.Millisecond,
		MaxCacheEntries: 2,
	})
	require.NoError(t, err)
	kit, err := harness.NewKit(cat.Tools())
	require.NoError(t, err)

	for _, path := range []string{"/p1", "/p2", "/p3"} {
		args, _ := json.Marshal(map[string]string{"source": "test", "url": srv.URL + path})
		out := kit.Run(context.Background(), harness.Call{Tool: "knowledge_read", Args: args, Grant: harness.Advisor})
		require.False(t, out.Failed, out.Body)
	}

	cat.mu.Lock()
	cacheLen := len(cat.cache)
	cat.mu.Unlock()
	require.LessOrEqual(t, cacheLen, 2, "cache must not grow past MaxCacheEntries")

	// Wait past TTL and re-fetch; must not send empty If-None-Match / If-Modified-Since headers.
	time.Sleep(15 * time.Millisecond)
	args, _ := json.Marshal(map[string]string{"source": "test"})
	out := kit.Run(context.Background(), harness.Call{Tool: "knowledge_index", Args: args, Grant: harness.Advisor})
	require.False(t, out.Failed, out.Body)
	require.False(t, sawEmptyCondHeader, "empty conditional cache headers must not be sent")
}

func TestCrossSourceRedirectIsBlocked(t *testing.T) {
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("source B content"))
	}))
	t.Cleanup(target.Close)

	sourceA := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/secret", http.StatusFound)
	}))
	t.Cleanup(sourceA.Close)

	// Share a transport trusting both local TLS test servers.
	client := sourceA.Client()
	cat, err := New(Options{
		Sources: []Source{
			{Name: "a", IndexURL: sourceA.URL + "/llms.txt"},
			{Name: "b", IndexURL: target.URL + "/llms.txt"},
		},
		Client: client,
	})
	require.NoError(t, err)
	kit, err := harness.NewKit(cat.Tools())
	require.NoError(t, err)

	args, _ := json.Marshal(map[string]string{"source": "a"})
	out := kit.Run(context.Background(), harness.Call{Tool: "knowledge_index", Args: args, Grant: harness.Advisor})
	require.True(t, out.Failed, "source A redirecting to source B must be rejected")
	require.Contains(t, out.Body, "redirect left")
}
