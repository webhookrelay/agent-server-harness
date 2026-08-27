package playbooks

import (
	"context"
	"encoding/json"
	"strings"

	harness "github.com/webhookrelay/agent-server-harness"
)

// Refs renders the set for the system prompt: name and summary only, so N
// playbooks cost N lines of context rather than N documents.
func (s *Set) Refs() []harness.Playbook {
	out := make([]harness.Playbook, 0, len(s.ordered))
	for _, e := range s.ordered {
		out = append(out, harness.Playbook{Name: e.Name, Summary: e.Summary})
	}
	return out
}

// Tools exposes the set to the agent. Both read from memory; neither touches a
// disk, because loading already happened at startup.
func (s *Set) Tools() []harness.Tool {
	return []harness.Tool{s.open(), s.example()}
}

func (s *Set) open() harness.Tool {
	return harness.Tool{
		Name: "playbook_open",
		Purpose: "Open the full guide for one of the playbooks listed in your instructions. " +
			"Returns the guide and the names of any example files it ships, which you can " +
			"then read with playbook_example. Open the relevant playbook before " +
			"attempting a task it covers — they carry specifics you do not have.",
		Params: harness.Object(
			harness.Choice("name", "The playbook to open.", s.Names()...).Required(),
		),
		Needs: harness.Need(harness.DomainPlaybooks, harness.See),
		Invoke: func(_ context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Name string `json:"name"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			entry, err := s.Get(a.Name)
			if err != nil {
				return harness.Problem("%v. Available: %s.", err, strings.Join(s.Names(), ", ")), nil
			}

			var body strings.Builder
			body.WriteString(entry.Body)
			if files := entry.FileNames(); len(files) > 0 {
				body.WriteString("\n\n---\n\nExample files in this playbook — read one with playbook_example:\n")
				for _, f := range files {
					body.WriteString("- " + f + "\n")
				}
			}
			return harness.Say(body.String()).As("opened %s", entry.Name), nil
		},
	}
}

func (s *Set) example() harness.Tool {
	return harness.Tool{
		Name: "playbook_example",
		Purpose: "Read one example file shipped with a playbook — typically a worked " +
			"transformation function you can adapt rather than write from scratch.",
		Params: harness.Object(
			harness.Choice("playbook", "The playbook the file belongs to.", s.Names()...).Required(),
			harness.Text("path", "The path as listed by playbook_open, e.g. 'examples/to-slack.js'.").Required(),
		),
		Needs: harness.Need(harness.DomainPlaybooks, harness.See),
		Invoke: func(_ context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Playbook string `json:"playbook"`
				Path     string `json:"path"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			entry, err := s.Get(a.Playbook)
			if err != nil {
				return harness.Problem("%v. Available: %s.", err, strings.Join(s.Names(), ", ")), nil
			}
			key, err := relKey(a.Path)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			content, ok := entry.Files[key]
			if !ok {
				return harness.Problem("%s has no file %q. It ships: %s.",
					entry.Name, a.Path, strings.Join(entry.FileNames(), ", ")), nil
			}
			return harness.Say(content).As("read %s/%s", entry.Name, key), nil
		},
	}
}
