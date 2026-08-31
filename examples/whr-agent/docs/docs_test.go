package docs

import "testing"

// docs_fetch exists to ground answers in the real site. If it could be pointed
// at another host it would become an unguarded fetcher.
func TestResolveRejectsOtherHosts(t *testing.T) {
	for _, raw := range []string{
		"https://evil.example.com/page.md",
		"http://169.254.169.254/latest/meta-data/",
		"https://webhookrelay.com.evil.example/x",
	} {
		if got, err := resolve(raw); err == nil {
			t.Errorf("%s resolved to %s instead of being rejected", raw, got)
		}
	}
}

func TestResolveNormalisesPaths(t *testing.T) {
	cases := map[string]string{
		"/llms.txt":                       "https://webhookrelay.com/llms.txt",
		"llms.txt":                        "https://webhookrelay.com/llms.txt",
		"/docs":                           "https://webhookrelay.com/docs.md",
		"/features/throttling":            "https://webhookrelay.com/features/throttling.md",
		"/features/throttling.md":         "https://webhookrelay.com/features/throttling.md",
		"http://webhookrelay.com/docs.md": "https://webhookrelay.com/docs.md",
		"https://www.webhookrelay.com/pricing.md": "https://webhookrelay.com/pricing.md",
	}
	for in, want := range cases {
		got, err := resolve(in)
		if err != nil {
			t.Errorf("resolve(%q): %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("resolve(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveRejectsEmptyPath(t *testing.T) {
	if _, err := resolve("  "); err == nil {
		t.Error("empty path was accepted")
	}
}
