// Package docs gives the agent read access to the official Webhook Relay
// documentation, and nothing else.
//
// The host allowlist is a constant, not configuration: this tool exists so the
// agent can ground product answers in what the site actually says, and a
// configurable host would quietly turn it into a general-purpose fetcher with
// none of the guards the web package carries.
package docs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	harness "github.com/webhookrelay/agent-server-harness"
	webtools "github.com/webhookrelay/agent-server-harness/tools/web"
)

const (
	host        = "webhookrelay.com"
	maxBytes    = 60 << 10
	httpTimeout = 15 * time.Second
	userAgent   = "webhookrelay-agent-harness/1.0"
)

// hasExtension matches a trailing file extension, so paths that already name a
// file are not given a second one.
var hasExtension = regexp.MustCompile(`\.[a-zA-Z0-9]+$`)

// Options configure the docs tool.
type Options struct {
	// Client is optional; a bounded default is used when nil.
	Client *http.Client
}

// Tools returns the documentation tool group.
func Tools(opts Options) []harness.Tool {
	client := opts.Client
	if client == nil {
		client = defaultClient()
	}
	return []harness.Tool{fetchTool(client)}
}

func defaultClient() *http.Client {
	client := webtools.SafeClient(httpTimeout)
	prior := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || req.URL.User != nil || !allowedHost(req.URL.Hostname()) {
			return fmt.Errorf("docs_read: redirect left %s", host)
		}
		if prior != nil {
			return prior(req, via)
		}
		return nil
	}
	return client
}

func allowedHost(h string) bool {
	return strings.EqualFold(h, host) || strings.EqualFold(h, "www."+host)
}

func fetchTool(client *http.Client) harness.Tool {
	return harness.Tool{
		Name: "docs_read",
		Purpose: "Read a page of the official webhookrelay.com documentation, as markdown. " +
			"Start at '/llms.txt' for the index of every page, then fetch the one you need — " +
			"'/docs.md' for getting started, '/docs/webhooks/functions.md' for the function " +
			"API, '/features/<name>.md' for one feature. If it returns successfully the " +
			"page exists, so the URL is safe to give the user. Prefer this over recalling " +
			"product details from memory — recall is where wrong links come from.",
		Params: harness.Object(
			harness.Text("path",
				"A webhookrelay.com path, e.g. '/llms.txt' or '/features/throttling.md'.").Required(),
		),
		Needs: harness.Need(harness.DomainDocs, harness.See),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Path string `json:"path"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			target, err := resolve(a.Path)
			if err != nil {
				return harness.Problem("%v", err), nil
			}

			req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			req.Header.Set("User-Agent", userAgent)
			req.Header.Set("Accept", "text/markdown, text/plain, text/html;q=0.8")

			resp, err := client.Do(req)
			if err != nil {
				return harness.Problem("Could not reach %s: %v", target, err), nil
			}
			defer resp.Body.Close()

			body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
			if err != nil {
				return harness.Problem("Could not read %s: %v", target, err), nil
			}
			if resp.StatusCode != http.StatusOK {
				return harness.Problem(
					"%s returned HTTP %d, so that page does not exist. Read /llms.txt for the "+
						"index and pick a real path. Do not give this URL to the user.",
					target, resp.StatusCode), nil
			}

			text := string(body)
			if len(body) > maxBytes {
				cut := maxBytes
				for cut > 0 && !utf8.ValidString(text[:cut]) {
					cut--
				}
				text = text[:cut] + "\n\n…[truncated]"
			}
			return harness.Say(fmt.Sprintf("Source: %s\n\n%s", target, text)).
				As("read %s", target), nil
		},
	}
}

// resolve turns a model-supplied path into an absolute webhookrelay.com URL,
// rejecting anything that points elsewhere.
func resolve(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("path is required")
	}

	var u *url.URL
	var err error
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		u, err = url.Parse(raw)
	} else {
		if !strings.HasPrefix(raw, "/") {
			raw = "/" + raw
		}
		u, err = url.Parse("https://" + host + raw)
	}
	if err != nil {
		return "", fmt.Errorf("%q is not a usable path: %w", raw, err)
	}
	if u.User != nil {
		return "", fmt.Errorf("docs_read does not accept credentials in URLs")
	}

	if !allowedHost(u.Hostname()) {
		return "", fmt.Errorf(
			"docs_read only reads %s, not %s. Use web_read for third-party documentation.",
			host, u.Hostname())
	}
	u.Scheme = "https"
	u.Host = host

	// The site serves a clean markdown rendering at .md, which costs far fewer
	// tokens than the HTML page and is what the index links to.
	if u.Path != "/" && !hasExtension.MatchString(u.Path) {
		u.Path += ".md"
	}
	return u.String(), nil
}
