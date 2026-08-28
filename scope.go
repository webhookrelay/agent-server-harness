package harness

import (
	"fmt"
	"sort"
	"strings"
)

// Domain is an area of the product a tool touches. Domains are coarse on
// purpose: they are the units a person can reason about when granting an agent
// permission, and they line up with how Webhook Relay's own API tokens are
// scoped.
type Domain string

const (
	DomainRouting   Domain = "routing"   // buckets, inputs, outputs
	DomainFunctions Domain = "functions" // transformation code
	DomainSchedules Domain = "schedules" // recurring webhooks
	DomainLogs      Domain = "logs"      // delivery history
	DomainAccount   Domain = "account"   // plan, identity, limits
	DomainDocs      Domain = "docs"      // official documentation
	DomainWeb       Domain = "web"       // the open internet
	DomainNotes     Domain = "notes"     // the session workspace
	DomainPlaybooks Domain = "playbooks" // loaded skills
	DomainMemory    Domain = "memory"    // tenant-scoped facts and goals across sessions
	DomainKnowledge Domain = "knowledge" // host-authorized reference material
	DomainAgents    Domain = "agents"    // bounded child sessions
)

// Access is a bit mask of what may be done in a domain. Masks compose, so a
// grant holds one value per domain rather than a set of every permitted pair.
type Access uint8

const (
	See    Access = 1 << iota // read state
	Change                    // create or modify
	Run                       // cause a side effect without persisting state
	Drop                      // destroy

	// Manage is the everyday working mask: look, change, and run things.
	// Destruction is excluded deliberately and must be named separately.
	Manage = See | Change | Run
	// Full is every access in a domain.
	Full = See | Change | Run | Drop
)

var accessNames = []struct {
	bit  Access
	name string
	verb string
}{
	{See, "see", "reading"},
	{Change, "change", "changing"},
	{Run, "run", "running"},
	{Drop, "drop", "deleting"},
}

func (a Access) String() string {
	if a == 0 {
		return "none"
	}
	parts := make([]string, 0, 4)
	for _, an := range accessNames {
		if a&an.bit != 0 {
			parts = append(parts, an.name)
		}
	}
	return strings.Join(parts, "+")
}

// verbs renders the access as a human phrase, for refusal text a model reads
// and a person may see.
func (a Access) verbs() string {
	parts := make([]string, 0, 4)
	for _, an := range accessNames {
		if a&an.bit != 0 {
			parts = append(parts, an.verb)
		}
	}
	if len(parts) == 0 {
		return "doing anything"
	}
	return strings.Join(parts, " and ")
}

// Scope is what a tool needs: some access within one domain. A tool declares
// exactly one, which forces each tool to stay in a single area of the product —
// if a tool needs two domains it is doing two things and should be two tools.
type Scope struct {
	Domain Domain
	Access Access
}

// Need is shorthand for a scope literal.
func Need(d Domain, a Access) Scope { return Scope{Domain: d, Access: a} }

func (s Scope) String() string { return string(s.Domain) + ":" + s.Access.String() }

// describe renders the scope as a sentence fragment, e.g. "changing routing".
func (s Scope) describe() string {
	return fmt.Sprintf("%s %s", s.Access.verbs(), s.Domain)
}

func (s Scope) valid() error {
	if s.Domain == "" {
		return fmt.Errorf("scope has no domain")
	}
	if s.Access == 0 {
		return fmt.Errorf("scope %s grants no access", s.Domain)
	}
	if s.Access&^Full != 0 {
		return fmt.Errorf("scope %s has unknown access bits", s.Domain)
	}
	return nil
}

// sortScopes orders scopes for stable rendering in logs and help output.
func sortScopes(scopes []Scope) {
	sort.Slice(scopes, func(i, j int) bool {
		if scopes[i].Domain != scopes[j].Domain {
			return scopes[i].Domain < scopes[j].Domain
		}
		return scopes[i].Access < scopes[j].Access
	})
}
