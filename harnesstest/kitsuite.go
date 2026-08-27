package harnesstest

import (
	"context"
	"encoding/json"
	"regexp"
	"sort"

	"github.com/stretchr/testify/suite"

	harness "github.com/webhookrelay/agent-server-harness"
)

// KitSuite validates a kit assembly. It is the conformance-suite pattern pi
// ships next to its session interface: the checks live with the harness, the
// host runs them against its own wiring.
//
//	suite.Run(t, &harnesstest.KitSuite{Kit: myKit})
//
// Run it against the kit *before* guards are attached: the suite probes with
// an empty grant and expects refusals, and a guard that widens grants (an
// auto-approving AskFirst, say) would both defeat the probe and execute real
// tool closures.
type KitSuite struct {
	suite.Suite

	// Kit is the assembly under test. Required.
	Kit *harness.Kit

	// Grants maps a label to a grant whose visible tool set the suite should
	// verify against Expect. Optional.
	Grants map[string]harness.Grant
	// Expect is the exact sorted tool-name list each labelled grant may see.
	// Optional; with Grants set and Expect nil, the suite only checks that
	// wider entries never see fewer tools than empty.
	Expect map[string][]string

	// NamePattern overrides the tool-name convention. Default: lower snake.
	NamePattern string
}

func (s *KitSuite) SetupSuite() {
	s.Require().NotNil(s.Kit, "KitSuite.Kit is required")
	if s.NamePattern == "" {
		s.NamePattern = `^[a-z][a-z0-9_]*$`
	}
}

// TestEveryToolIsWellFormed checks the properties the model experiences:
// a describable name, a purpose to choose by, and a schema that parses.
func (s *KitSuite) TestEveryToolIsWellFormed() {
	name := regexp.MustCompile(s.NamePattern)
	for _, tool := range s.Kit.Tools() {
		s.Regexp(name, tool.Name, "tool %q breaks the naming convention", tool.Name)
		s.NotEmpty(tool.Purpose, "tool %q has no purpose; the model cannot choose it", tool.Name)
		schema := tool.Params.JSONSchema()
		s.True(json.Valid(schema),
			"tool %q renders an invalid parameter schema: %s", tool.Name, schema)
	}
}

// TestEmptyGrantRefusesEveryTool is the load-bearing check: with no access at
// all, every call must come back refused — not failed, not executed — naming
// exactly the scope it lacked. This is safe to run against real closures
// because authorization sits before Invoke.
func (s *KitSuite) TestEmptyGrantRefusesEveryTool() {
	empty := harness.NewGrant("conformance-empty")
	for _, tool := range s.Kit.Tools() {
		out := s.Kit.Run(context.Background(), harness.Call{
			Tool: tool.Name, Args: json.RawMessage(`{}`), Grant: empty,
		})
		s.True(out.Refused, "tool %q ran or failed instead of refusing under an empty grant", tool.Name)
		s.Equal(tool.Needs.Domain, out.Missing.Domain,
			"tool %q refused but misreported the missing domain", tool.Name)
		s.Equal(tool.Needs.Access, out.Missing.Access,
			"tool %q refused but misreported the missing access", tool.Name)
		s.NotEmpty(out.Body, "tool %q refused silently; the model gets nothing to relay", tool.Name)
	}
}

// TestEmptyGrantSeesNoTools: a session that may do nothing is shown nothing.
// Advertising a tool a grant cannot run invites the model to plan around it.
func (s *KitSuite) TestEmptyGrantSeesNoTools() {
	s.Empty(s.Kit.Available(harness.NewGrant("conformance-empty")),
		"an empty grant was shown tools it can never run")
}

// TestUnknownToolIsSurvivable: the model naming a nonexistent tool is its
// mistake to recover from, not a crash and not a refusal.
func (s *KitSuite) TestUnknownToolIsSurvivable() {
	out := s.Kit.Run(context.Background(), harness.Call{
		Tool: "no_such_tool_ever", Args: json.RawMessage(`{}`),
		Grant: harness.NewGrant("conformance-empty"),
	})
	s.True(out.Failed, "an unknown tool did not fail")
	s.False(out.Refused, "an unknown tool was reported as a refusal; those mean different things")
	s.NotEmpty(out.Body, "the model gets no hint about what went wrong")
}

// TestGrantsSeeWhatTheyShould verifies each labelled grant's visible tool set.
func (s *KitSuite) TestGrantsSeeWhatTheyShould() {
	if len(s.Grants) == 0 {
		s.T().Skip("no Grants configured")
	}
	for label, grant := range s.Grants {
		visible := names(s.Kit.Available(grant))
		if s.Expect == nil {
			continue
		}
		want, ok := s.Expect[label]
		if !ok {
			s.Failf("missing expectation", "grant %q has no Expect entry", label)
			continue
		}
		sorted := append([]string{}, want...)
		sort.Strings(sorted)
		s.Equal(sorted, visible, "grant %q sees the wrong tools", label)
	}
}

func names(tools []harness.Tool) []string {
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		out = append(out, t.Name)
	}
	sort.Strings(out)
	return out
}
