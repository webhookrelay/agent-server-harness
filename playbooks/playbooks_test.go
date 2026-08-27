package playbooks

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	harness "github.com/webhookrelay/agent-server-harness"
)

func writePlaybook(t *testing.T, root, name, content string, files map[string]string) {
	t.Helper()
	dir := filepath.Join(root, "skills", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	for path, body := range files {
		full := filepath.Join(dir, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func fixture(t *testing.T) *Set {
	t.Helper()
	root := t.TempDir()
	writePlaybook(t, root, "webhook-transformations", `---
name: webhook-transformations
description: >-
  Write and test JavaScript transformation functions that run on
  Webhook Relay.
---

# Transforming webhooks

Attach a function to an output to reshape the request.
`, map[string]string{
		"examples/to-slack.js": "r.setBody(JSON.stringify({text: 'hi'}))",
	})
	writePlaybook(t, root, "relay-tunnels", `---
description: Expose a local service over a tunnel.
---

# Tunnels
`, nil)

	set, err := Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return set
}

func TestLoadParsesFrontmatterAndExamples(t *testing.T) {
	set := fixture(t)

	if set.Len() != 2 {
		t.Fatalf("expected 2 playbooks, got %d (%v)", set.Len(), set.Names())
	}

	entry, err := set.Get("webhook-transformations")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(entry.Summary, "transformation functions") {
		t.Errorf("folded description was not parsed: %q", entry.Summary)
	}
	if strings.HasPrefix(entry.Body, "---") {
		t.Error("frontmatter leaked into the body")
	}
	if _, ok := entry.Files["examples/to-slack.js"]; !ok {
		t.Errorf("example file not loaded, have %v", entry.FileNames())
	}
}

// A playbook directory without a frontmatter name still loads, keyed by folder.
func TestLoadFallsBackToDirectoryName(t *testing.T) {
	set := fixture(t)
	if _, err := set.Get("relay-tunnels"); err != nil {
		t.Fatalf("directory-named playbook not loaded: %v", err)
	}
}

// A directory prefixed with an underscore holds sample code for a human, not a
// playbook. Go tooling skips those too, which is why the skills in this repo
// use _examples rather than examples.
func TestLoadSkipsUnderscoreDirectories(t *testing.T) {
	root := t.TempDir()
	writePlaybook(t, root, "real", "---\ndescription: a real one.\n---\n\nbody\n", nil)
	if err := os.MkdirAll(filepath.Join(root, "skills", "_examples"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(root, "skills", "_examples", "SKILL.md"), []byte("---\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	set, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if set.Len() != 1 || set.Names()[0] != "real" {
		t.Fatalf("underscore directory was loaded as a playbook: %v", set.Names())
	}
}

// The prompt advertises name and summary only; bodies stay out of context until
// the agent opens one.
func TestPlaybookRefsCarryNoBody(t *testing.T) {
	for _, p := range fixture(t).Refs() {
		if p.Name == "" || p.Summary == "" {
			t.Errorf("incomplete playbook ref: %+v", p)
		}
		if strings.Contains(p.Summary, "# ") {
			t.Errorf("body leaked into a playbook ref: %+v", p)
		}
	}
}

func call(t *testing.T, set *Set, tool string, args any) harness.Output {
	t.Helper()
	kit, err := harness.NewKit(set.Tools())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return kit.Run(context.Background(), harness.Call{
		Tool: tool, Args: raw, Grant: harness.Advisor,
	})
}

func TestOpenReturnsBodyAndListsExamples(t *testing.T) {
	out := call(t, fixture(t), "playbook_open",
		map[string]string{"name": "webhook-transformations"})

	if out.Failed {
		t.Fatalf("playbook_open failed: %s", out.Body)
	}
	if !strings.Contains(out.Body, "Attach a function to an output") {
		t.Error("playbook body was not returned")
	}
	if !strings.Contains(out.Body, "examples/to-slack.js") {
		t.Error("example files were not advertised")
	}
}

func TestExampleReturnsFileContent(t *testing.T) {
	out := call(t, fixture(t), "playbook_example", map[string]string{
		"playbook": "webhook-transformations", "path": "examples/to-slack.js",
	})
	if out.Failed {
		t.Fatalf("playbook_example failed: %s", out.Body)
	}
	if !strings.Contains(out.Body, "setBody") {
		t.Errorf("example content not returned: %q", out.Body)
	}
}

// The path is a map key, not a filesystem path — but a permissive key would
// still let one playbook resolve into another's content.
func TestExampleRejectsTraversal(t *testing.T) {
	set := fixture(t)
	for _, p := range []string{
		"../relay-tunnels/SKILL.md",
		"/etc/passwd",
		"examples/../../../etc/passwd",
		"..",
	} {
		out := call(t, set, "playbook_example",
			map[string]string{"playbook": "webhook-transformations", "path": p})
		if !out.Failed {
			t.Errorf("path %q was served", p)
		}
	}
}

func TestUnknownPlaybookListsWhatExists(t *testing.T) {
	out := call(t, fixture(t), "playbook_open", map[string]string{"name": "nope"})
	if !out.Failed {
		t.Fatal("unknown playbook was accepted")
	}
	if !strings.Contains(out.Body, "relay-tunnels") {
		t.Errorf("error should list the available playbooks, got: %s", out.Body)
	}
}
