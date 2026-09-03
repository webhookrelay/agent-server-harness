package playbooks

import (
	"strings"
	"testing"
	"testing/fstest"
)

func TestLoadFSReadsAnEmbeddedRepositoryLayout(t *testing.T) {
	fsys := fstest.MapFS{
		"skills/webhook-transformations/SKILL.md": {Data: []byte(`---
name: webhook-transformations
description: Write and test transformation functions.
---

# Transforming webhooks
`)},
		"skills/webhook-transformations/examples/to-slack.js": {Data: []byte("r.setBody('hi')")},
		"skills/_examples/SKILL.md":                           {Data: []byte("not a playbook")},
		"skills/notes-only/README.md":                         {Data: []byte("no SKILL.md here")},
		"README.md":                                           {Data: []byte("repository readme")},
	}
	set, err := LoadFS(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if got := set.Names(); len(got) != 1 || got[0] != "webhook-transformations" {
		t.Fatalf("names = %v", got)
	}
	entry, err := set.Get("webhook-transformations")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(entry.Body, "# Transforming webhooks") || entry.Summary == "" {
		t.Fatalf("entry not parsed: %+v", entry)
	}
	if entry.Files["examples/to-slack.js"] != "r.setBody('hi')" {
		t.Fatalf("files = %v", entry.Files)
	}
}

func TestLoadFSAcceptsPlaybookFoldersAtTheRoot(t *testing.T) {
	fsys := fstest.MapFS{
		"relay-tunnels/SKILL.md": {Data: []byte("# Tunnels")},
	}
	set, err := LoadFS(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if set.Len() != 1 {
		t.Fatalf("len = %d", set.Len())
	}
}

func TestLoadFSSkipsOversizedFiles(t *testing.T) {
	fsys := fstest.MapFS{
		"big/SKILL.md":    {Data: []byte("# Big")},
		"big/huge.txt":    {Data: []byte(strings.Repeat("x", MaxFileBytes+1))},
		"big/small.txt":   {Data: []byte("ok")},
		"big/.hidden.txt": {Data: []byte("hidden")},
	}
	set, err := LoadFS(fsys)
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := set.Get("big")
	if _, ok := entry.Files["huge.txt"]; ok {
		t.Fatal("oversized file was loaded")
	}
	if _, ok := entry.Files[".hidden.txt"]; ok {
		t.Fatal("hidden file was loaded")
	}
	if entry.Files["small.txt"] != "ok" {
		t.Fatalf("files = %v", entry.Files)
	}
}

// Load and LoadFS must agree: the directory loader is the fs loader over
// os.DirFS, so a checkout and an embed of the same tree produce the same Set.
func TestLoadMatchesLoadFS(t *testing.T) {
	set := fixture(t)
	if set.Len() == 0 {
		t.Fatal("fixture is empty")
	}
	for _, entry := range set.All() {
		if entry.Name == "" || entry.Body == "" {
			t.Fatalf("entry incomplete: %+v", entry)
		}
	}
}

func TestLoadFSRejectsNil(t *testing.T) {
	if _, err := LoadFS(nil); err == nil {
		t.Fatal("expected an error")
	}
}
