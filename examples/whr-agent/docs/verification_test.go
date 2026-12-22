package docs

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveRejectsOffHostAndUserInfo(t *testing.T) {
	u, err := resolve("/docs/webhooks/functions")
	require.NoError(t, err)
	require.Equal(t, "https://webhookrelay.com/docs/webhooks/functions.md", u)

	_, err = resolve("https://evil.example/docs")
	require.Error(t, err)

	_, err = resolve("https://user:pass@webhookrelay.com/docs")
	require.Error(t, err)
}

func TestDefaultClientBlocksOffHostAndDowngradeRedirects(t *testing.T) {
	c := defaultClient()
	require.NotNil(t, c.CheckRedirect)

	for _, raw := range []string{
		"https://evil.com/phish",
		"https://webhookrelay.com.evil.com/docs",
		"http://webhookrelay.com/docs",
		"https://user:pass@webhookrelay.com/docs",
	} {
		u, err := url.Parse(raw)
		require.NoError(t, err)
		require.Error(t, c.CheckRedirect(&http.Request{URL: u}, nil), "redirect to %s must be blocked", raw)
	}

	okURL, err := url.Parse("https://www.webhookrelay.com/docs.md")
	require.NoError(t, err)
	require.NoError(t, c.CheckRedirect(&http.Request{URL: okURL}, nil))
}
