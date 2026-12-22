package harness

import (
	"fmt"
	"sort"
	"strings"
)

// Grant is what a session is permitted to do: one access mask per domain.
// Grants are values, not registries — widening one produces a new Grant rather
// than mutating shared state, so a temporary elevation cannot leak into another
// session by accident.
type Grant struct {
	label string
	mask  map[Domain]Access
}

// NewGrant builds a grant from scopes. Repeating a domain merges the masks.
func NewGrant(label string, scopes ...Scope) Grant {
	g := Grant{label: label, mask: make(map[Domain]Access, len(scopes))}
	for _, s := range scopes {
		if s.Domain == "" || s.Access == 0 {
			continue
		}
		g.mask[s.Domain] |= s.Access
	}
	return g
}

// Label names the grant, for logs and refusal text.
func (g Grant) Label() string {
	if g.label == "" {
		return "unnamed"
	}
	return g.label
}

// Permits reports whether the grant covers every access the scope asks for.
func (g Grant) Permits(s Scope) bool {
	return g.mask[s.Domain]&s.Access == s.Access
}

// Shortfall returns the access bits the grant is missing for s, or zero when
// the scope is fully permitted. Refusal messages name the shortfall rather than
// the whole scope, so a session that can read but not change routing is told
// exactly that.
func (g Grant) Shortfall(s Scope) Access {
	return s.Access &^ g.mask[s.Domain]
}

// Plus returns a copy widened by scopes. The receiver is unchanged.
func (g Grant) Plus(scopes ...Scope) Grant {
	out := Grant{label: g.label, mask: make(map[Domain]Access, len(g.mask)+len(scopes))}
	for d, a := range g.mask {
		out.mask[d] = a
	}
	for _, s := range scopes {
		if s.Domain == "" || s.Access == 0 {
			continue
		}
		out.mask[s.Domain] |= s.Access
	}
	return out
}

// Minus returns a copy with access removed. Useful for handing a broad grant to
// a session that should not have one particular power.
func (g Grant) Minus(scopes ...Scope) Grant {
	out := g.Plus()
	for _, s := range scopes {
		if remaining := out.mask[s.Domain] &^ s.Access; remaining == 0 {
			delete(out.mask, s.Domain)
		} else {
			out.mask[s.Domain] = remaining
		}
	}
	return out
}

// Scopes lists the grant's contents in stable order.
func (g Grant) Scopes() []Scope {
	out := make([]Scope, 0, len(g.mask))
	for d, a := range g.mask {
		out = append(out, Scope{Domain: d, Access: a})
	}
	sortScopes(out)
	return out
}

func (g Grant) String() string {
	scopes := g.Scopes()
	if len(scopes) == 0 {
		return g.Label() + "[]"
	}
	parts := make([]string, 0, len(scopes))
	for _, s := range scopes {
		parts = append(parts, s.String())
	}
	return g.Label() + "[" + strings.Join(parts, " ") + "]"
}

// Empty reports whether the grant permits nothing.
func (g Grant) Empty() bool { return len(g.mask) == 0 }

// readEverything is the access every grant above Locked shares: the agent can
// always look, read the docs, search, and use its own notes and playbooks.
// Nothing here can change customer state.
func readEverything() []Scope {
	return []Scope{
		Need(DomainRouting, See),
		Need(DomainFunctions, See),
		Need(DomainSchedules, See),
		Need(DomainLogs, See),
		Need(DomainAccount, See),
		Need(DomainDocs, See),
		Need(DomainWeb, See|Run),
		Need(DomainNotes, See|Change|Drop),
		Need(DomainPlaybooks, See),
		Need(DomainMemory, See),
		Need(DomainKnowledge, See),
	}
}

// Preset grants, from least to most powerful.
var (
	// Locked permits nothing. It is the fallback for an unrecognised grant name
	// so a typo in configuration fails closed.
	Locked = NewGrant("locked")

	// Advisor answers questions and explains configuration. It cannot change a
	// single thing on the account.
	Advisor = NewGrant("advisor", readEverything()...)

	// Assistant is the everyday working grant: it configures routing, authors
	// transformation functions and executes them against synthetic requests to
	// test them. It cannot destroy anything.
	Assistant = Advisor.Plus(
		Need(DomainRouting, Change),
		Need(DomainFunctions, Change|Run),
		Need(DomainSchedules, Change),
		Need(DomainMemory, Change),
		Need(DomainAgents, Run),
	).named("assistant")

	// Custodian adds destruction. Intended for a supervised session — pair it
	// with an approval flow rather than handing it out by default.
	Custodian = Assistant.Plus(
		Need(DomainRouting, Drop),
		Need(DomainFunctions, Drop),
		Need(DomainSchedules, Drop),
		Need(DomainMemory, Drop),
	).named("custodian")
)

func (g Grant) named(label string) Grant {
	out := g.Plus()
	out.label = label
	return out
}

// presets maps configuration strings to grants.
var presets = map[string]Grant{
	"locked":    Locked,
	"advisor":   Advisor,
	"assistant": Assistant,
	"custodian": Custodian,
}

// GrantByName resolves a configured grant name. An unknown name is an error
// rather than a silent fallback: a mistyped grant that quietly became Locked
// would look like a broken agent, and one that quietly became Custodian would
// be worse.
func GrantByName(name string) (Grant, error) {
	g, ok := presets[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		return Locked, fmt.Errorf("unknown grant %q; choose one of %s",
			name, strings.Join(GrantNames(), ", "))
	}
	return g, nil
}

// GrantNames lists the preset names, ordered from least to most powerful.
func GrantNames() []string {
	out := make([]string, 0, len(presets))
	for name := range presets {
		out = append(out, name)
	}
	order := map[string]int{"locked": 0, "advisor": 1, "assistant": 2, "custodian": 3}
	sort.Slice(out, func(i, j int) bool { return order[out[i]] < order[out[j]] })
	return out
}
