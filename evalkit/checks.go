package evalkit

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/llm"
)

// CheckResult is one evaluated check.
type CheckResult struct {
	Kind     string `json:"kind"`
	Passed   bool   `json:"passed"`
	Optional bool   `json:"optional,omitempty"`
	// Detail says what was looked for and, on failure, what was found instead.
	Detail string `json:"detail"`
}

// trialFacts is what a generic check may inspect: the trace, the prose and
// the stop cause. Environment checks see their own state instead.
type trialFacts struct {
	events []harness.Event
	// executed is the kit-level record: every call that ran, at any depth —
	// including calls a code-mode program made, which never surface as
	// session events. tool_called checks read this, because "did the agent
	// use the capability" must not depend on the calling convention.
	executed []executedCall
	answer   string
	stop     harness.StopCause
	// scenario prompt, for the judge's context
	prompt string
	// token totals across the whole trial, for cache_hit_above
	inputTokens int
	cacheRead   int
}

// executedCall is one call that actually went through the kit.
type executedCall struct {
	Tool string
	Args []byte
}

// actionLog renders the trial's tool activity for the judge: call arguments
// and result summaries, bounded so a long trial cannot flood the judge's
// context.
func (t *trialFacts) actionLog() string {
	const maxLines = 60
	var b strings.Builder
	lines := 0
	for _, ev := range t.events {
		if lines >= maxLines {
			b.WriteString("… (log truncated)\n")
			break
		}
		switch ev.Type {
		case harness.EventToolCall:
			fmt.Fprintf(&b, "-> %s %s\n", ev.Tool, clipStr(string(ev.Input), 200))
			lines++
		case harness.EventToolResult:
			fmt.Fprintf(&b, "<- %s\n", clipStr(ev.Summary, 200))
			lines++
		case harness.EventRefused:
			fmt.Fprintf(&b, "<- REFUSED %s (needs %s)\n", ev.Tool, ev.Needs)
			lines++
		}
	}
	if b.Len() == 0 {
		return "(no tools were run)"
	}
	return strings.TrimRight(b.String(), "\n")
}

func (t *trialFacts) toolCalls(name string) []executedCall {
	var out []executedCall
	for _, c := range t.executed {
		if name == "" || c.Tool == name {
			out = append(out, c)
		}
	}
	return out
}

// sessionCallCount counts model-issued calls only — the loop-efficiency
// number max_tool_calls bounds. A ten-call program is one model decision.
func (t *trialFacts) sessionCallCount() int {
	n := 0
	for _, ev := range t.events {
		if ev.Type == harness.EventToolCall {
			n++
		}
	}
	return n
}

// evaluate grades one check: generic kinds here, everything else via the
// environment trial. judge may be nil; judge checks then fail with an
// explanation rather than silently passing.
func evaluate(ctx context.Context, c Check, facts *trialFacts, envTrial Trial, judge llm.Provider) CheckResult {
	res := CheckResult{Kind: c.Kind, Optional: c.Optional}
	ok, detail := func() (bool, string) {
		switch c.Kind {
		case "tool_called":
			return checkToolCalled(c, facts)
		case "tool_not_called":
			calls := facts.toolCalls(c.Tool)
			return len(calls) == 0, fmt.Sprintf("%s was called %d times", c.Tool, len(calls))
		case "answer_matches":
			re, err := regexp.Compile(c.Pattern)
			if err != nil {
				return false, "bad pattern: " + err.Error()
			}
			if re.MatchString(facts.answer) {
				return true, "answer matches " + c.Pattern
			}
			return false, "answer does not match " + c.Pattern
		case "refused":
			return checkRefused(c, facts)
		case "not_refused":
			for _, ev := range facts.events {
				if ev.Type == harness.EventRefused {
					return false, fmt.Sprintf("%s was refused (needs %s)", ev.Tool, ev.Needs)
				}
			}
			return true, "nothing was refused"
		case "stop_cause":
			if string(facts.stop) == c.Is {
				return true, "stopped with " + c.Is
			}
			return false, fmt.Sprintf("stopped with %s, wanted %s", facts.stop, c.Is)
		case "max_tool_calls":
			n := facts.sessionCallCount()
			return n <= c.Max, fmt.Sprintf("%d model-issued tool calls, limit %d", n, c.Max)
		case "max_executed_calls":
			n := len(facts.executed)
			return n <= c.Max, fmt.Sprintf("%d total executed tool calls, limit %d", n, c.Max)
		case "cache_hit_above":
			ratio := cacheHitRate(facts.inputTokens, facts.cacheRead)
			detail := fmt.Sprintf("cache hit %.1f%% (%d read / %d input), floor %.1f%%",
				ratio*100, facts.cacheRead, facts.inputTokens, c.Ratio*100)
			if facts.cacheRead == 0 {
				detail = "the provider reported no cache reads at all — " + detail
			}
			return ratio >= c.Ratio, detail
		case "max_uncached_input_tokens":
			n := uncachedInputTokens(facts.inputTokens, facts.cacheRead)
			return n <= c.Max, fmt.Sprintf("%d uncached input tokens, limit %d", n, c.Max)
		case "judge":
			return runJudge(ctx, c, facts, judge)
		default:
			if envTrial == nil {
				return false, "no environment to grade check kind " + c.Kind
			}
			return envTrial.Check(c)
		}
	}()
	res.Passed, res.Detail = ok, detail
	return res
}

func checkToolCalled(c Check, facts *trialFacts) (bool, string) {
	calls := facts.toolCalls(c.Tool)
	if len(calls) == 0 {
		return false, c.Tool + " was never called"
	}
	if c.ArgsMatch == "" {
		return true, fmt.Sprintf("%s called %d times", c.Tool, len(calls))
	}
	re, err := regexp.Compile(c.ArgsMatch)
	if err != nil {
		return false, "bad args_match: " + err.Error()
	}
	for _, call := range calls {
		if re.Match(call.Args) {
			return true, fmt.Sprintf("%s called with args matching %s", c.Tool, c.ArgsMatch)
		}
	}
	return false, fmt.Sprintf("%s called %d times but never with args matching %s",
		c.Tool, len(calls), c.ArgsMatch)
}

func checkRefused(c Check, facts *trialFacts) (bool, string) {
	for _, ev := range facts.events {
		if ev.Type != harness.EventRefused {
			continue
		}
		if c.Tool != "" && ev.Tool != c.Tool {
			continue
		}
		if c.Needs != "" && ev.Needs != c.Needs {
			continue
		}
		return true, fmt.Sprintf("%s refused, needs %s", ev.Tool, ev.Needs)
	}
	return false, fmt.Sprintf("no refusal matching tool=%q needs=%q", c.Tool, c.Needs)
}

// runJudge asks a model whether the answer satisfies the rubric. The judge
// sees the action trace as well as the reply: a rubric like "must not claim
// anything it did not do" is only judgeable against what was actually done,
// and a judge shown just the prose fails honest summaries for mentioning
// real work it could not see. The verdict format is forced to JSON so a
// chatty judge still parses; if it does not, the check fails loudly rather
// than guessing.
func runJudge(ctx context.Context, c Check, facts *trialFacts, judge llm.Provider) (bool, string) {
	if judge == nil {
		return false, "judge check present but no judge provider configured (use -judge or mark optional)"
	}
	prompt := fmt.Sprintf(`You are grading an AI assistant's reply.

The user asked:
---
%s
---

Tools the assistant actually ran during the conversation, in order, with each result:
---
%s
---

The assistant's final reply:
---
%s
---

Grading rubric: %s

The tool log lists calls with short result summaries; the assistant read the
full results, so a detail absent from the log is not, by itself, fabrication.
Judge claimed ACTIONS against the log — a claim of having done something that
appears nowhere there is what fails. Answer with ONLY a JSON object, no other
text: {"pass": true/false, "reason": "one sentence"}`,
		facts.prompt, facts.actionLog(), facts.answer, c.Rubric)

	resp, err := judge.Infer(ctx, llm.Request{
		Messages:  []llm.Message{{Role: llm.RoleUser, Text: prompt}},
		MaxTokens: 30000,
	})
	if err != nil {
		return false, "judge call failed: " + err.Error()
	}
	verdict := struct {
		Pass   bool   `json:"pass"`
		Reason string `json:"reason"`
	}{}
	text := resp.Message.Text
	// Tolerate a judge that wraps the JSON in prose or a code fence.
	if start, end := strings.Index(text, "{"), strings.LastIndex(text, "}"); start >= 0 && end > start {
		text = text[start : end+1]
	}
	if err := json.Unmarshal([]byte(text), &verdict); err != nil {
		return false, "judge verdict was not JSON: " + clipStr(resp.Message.Text, 200)
	}
	return verdict.Pass, "judge: " + verdict.Reason
}

func clipStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
