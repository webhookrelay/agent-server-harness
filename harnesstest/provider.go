// Package harnesstest validates a harness assembly the way pi and opencode
// validate theirs: a scripted stand-in for the model that the real machinery
// runs against unmodified, and conformance suites shipped next to the
// interfaces they check.
//
// Nothing here knows about any particular tool group or backend. A host
// embeds the suites in its own go test run:
//
//	func TestKit(t *testing.T) {
//		suite.Run(t, &harnesstest.KitSuite{Kit: buildMyKit()})
//	}
//	func TestLoop(t *testing.T) {
//		suite.Run(t, &harnesstest.LoopSuite{})
//	}
//
// The suites are deterministic — no model, no network — so they belong in CI.
// Model-in-the-loop scoring is a different tier (see evals in this repo for
// one implementation); the line between the two is the same line pi's harness
// tests and opencode's recorded suites draw: CI proves the machinery, paid
// runs measure the model.
package harnesstest

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/webhookrelay/agent-server-harness/llm"
)

// Step produces one scripted turn. Most scripts use the canned builders
// (Text, ToolCall); a func lets a step react to the request it was sent —
// pi's "response factory" pattern — for scripts that must branch.
type Step func(req llm.Request) (*llm.Response, error)

// ScriptedProvider replays a script and records every request it was sent.
// The recording is where the value is: it lets a test assert on what the loop
// sent back to the model, which is the part that breaks quietly.
//
// It is an llm.Provider, so everything above it — session, kit, guards —
// runs unmodified, exactly as pi registers its faux model into the real
// provider registry.
type ScriptedProvider struct {
	name string

	mu       sync.Mutex
	steps    []Step
	next     int
	requests []llm.Request
}

// Script builds a provider that plays steps in order. A call past the end of
// the script fails the turn: a loop that asks for more turns than the script
// holds is a finding, not something to paper over.
func Script(steps ...Step) *ScriptedProvider {
	return &ScriptedProvider{name: "scripted", steps: steps}
}

// Named sets the provider name reported to logs and events.
func (p *ScriptedProvider) Named(name string) *ScriptedProvider {
	p.name = name
	return p
}

func (p *ScriptedProvider) Name() string { return p.name }

// Infer plays the next step.
func (p *ScriptedProvider) Infer(_ context.Context, req llm.Request) (*llm.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req)
	if p.next >= len(p.steps) {
		return nil, fmt.Errorf("harnesstest: script exhausted after %d turns", len(p.steps))
	}
	step := p.steps[p.next]
	p.next++
	return step(req)
}

// Requests returns a copy of every request seen, in order.
func (p *ScriptedProvider) Requests() []llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]llm.Request, len(p.requests))
	copy(out, p.requests)
	return out
}

// Calls reports how many times Infer ran.
func (p *ScriptedProvider) Calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

// --- step builders ---

// Text is a turn of plain prose that ends the turn.
func Text(text string) Step {
	return Respond(&llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Text: text},
		StopReason: llm.StopEndTurn,
	})
}

// ToolCall is a turn holding one tool call.
func ToolCall(id, tool, args string) Step {
	return Respond(&llm.Response{
		Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: id, Name: tool, Input: json.RawMessage(args)},
		}},
		StopReason: llm.StopToolUse,
	})
}

// Truncated is a tool call cut off at the output limit. The loop must not
// execute it.
func Truncated(id, tool, args string) Step {
	return Respond(&llm.Response{
		Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: id, Name: tool, Input: json.RawMessage(args)},
		}},
		StopReason: llm.StopMaxTokens,
	})
}

// Respond replays a fully built response, for turns the builders do not cover.
func Respond(resp *llm.Response) Step {
	return func(llm.Request) (*llm.Response, error) { return resp, nil }
}

// Fail makes the inference call return err. Wrap it with llm.Retryable to
// exercise the retry path.
func Fail(err error) Step {
	return func(llm.Request) (*llm.Response, error) { return nil, err }
}
