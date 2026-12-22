package harness

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
)

// ArgRule forbids calls by what they ask for, not just which tool they use.
// The grant remains the outer wall — a rule can only narrow, never widen —
// and rules close the gap scopes cannot see: a scope says "may delete
// buckets", a rule says "but never one named production-*".
//
// Patterns are shell-style: * matches any run of characters, everything else
// is literal. Matching is case-sensitive on tool names and case-insensitive
// on values, because models re-case identifiers freely.
type ArgRule struct {
	// Tool is a pattern on the tool name, e.g. "relay_delete_*" or "*".
	Tool string
	// Field is the top-level JSON argument to test, e.g. "name" or "ref".
	// Empty tests the raw argument JSON as one string — the catch-all for
	// nested values, at the cost of precision.
	Field string
	// Match is a pattern on the value, e.g. "production-*" or "*.internal.*".
	Match string
	// Reason is told to the model, and should say what to do instead.
	Reason string
}

// Restrict installs deny rules over the arguments of every call. A matching
// call never executes; the model reads the rule's reason. Rules complement
// grants, they do not replace them: a call must pass both.
//
//	kit = kit.Guarded(harness.Restrict(
//		harness.ArgRule{Tool: "relay_delete_*", Field: "ref", Match: "prod*",
//			Reason: "Production resources are deleted through the change process, not by the agent."},
//	))
func Restrict(rules ...ArgRule) Guard {
	compiled := make([]compiledRule, 0, len(rules))
	for _, r := range rules {
		compiled = append(compiled, compiledRule{
			rule:  r,
			tool:  wildcard(r.Tool, false),
			match: wildcard(r.Match, true),
		})
	}
	return func(next Runner) Runner {
		return func(ctx context.Context, call Call) Output {
			for _, c := range compiled {
				if !c.tool.MatchString(call.Tool) {
					continue
				}
				value, ok := argValue(call.Args, c.rule.Field)
				if !ok || !c.match.MatchString(value) {
					continue
				}
				return Problem(
					"This call is blocked by a policy rule: %s Do not retry the same "+
						"call or look for another tool that achieves the same thing; "+
						"tell the user what you were asked to do and why it is blocked.",
					c.rule.Reason).
					As("blocked by policy: %s", call.Tool)
			}
			return next(ctx, call)
		}
	}
}

type compiledRule struct {
	rule  ArgRule
	tool  *regexp.Regexp
	match *regexp.Regexp
}

// wildcard compiles a shell-style pattern: * is the only metacharacter.
// An empty or uncompilable (e.g. invalid UTF-8) pattern matches nothing rather
// than panicking the host process.
func wildcard(pattern string, caseInsensitive bool) *regexp.Regexp {
	never := regexp.MustCompile(`\A\z.`) // matches nothing
	if pattern == "" {
		return never
	}
	parts := strings.Split(pattern, "*")
	for i, p := range parts {
		parts[i] = regexp.QuoteMeta(p)
	}
	// (?s) lets * span newlines so multiline JSON or strings with embedded
	// newlines cannot bypass a Restrict rule.
	expr := `(?s)\A` + strings.Join(parts, ".*") + `\z`
	if caseInsensitive {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return never
	}
	return re
}

// argValue extracts the value a rule tests. A named field reads the
// top-level argument and renders scalars as strings; an empty field returns
// the raw JSON, so patterns like "*production*" still catch nested values.
func argValue(args json.RawMessage, field string) (string, bool) {
	if field == "" {
		return string(args), len(args) > 0
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(args, &decoded); err != nil {
		return "", false
	}
	raw, ok := decoded[field]
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, true
	}
	return string(raw), true
}
