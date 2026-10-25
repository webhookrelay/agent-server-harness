package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Call is one tool invocation on its way through the kit.
type Call struct {
	// Tool is the requested tool name.
	Tool string
	// Args are the raw arguments the model produced.
	Args json.RawMessage
	// Grant is what this call is permitted to do. A guard may widen it — that
	// is how an approval flow works — but the widened value never escapes the
	// call, because Grant is a value type.
	Grant Grant
	// Needs is the scope the resolved tool requires. The kit fills it before
	// any guard runs, so a guard can inspect what is being asked for.
	Needs Scope
	// Correlation fields are harness-generated metadata. They never influence
	// authorization and contain no arguments or customer content.
	CallID    string
	TurnID    string
	RequestID string
	Iteration int
}

// Runner executes a call.
type Runner func(ctx context.Context, call Call) Output

// Guard wraps a Runner. Guards see every call including refused ones, and may
// rewrite the call before passing it on — an approval guard widens Grant, a
// redaction guard could rewrite Args.
//
// Guards compose outermost-first: the first guard added is the outermost.
type Guard func(next Runner) Runner

// Kit is an immutable collection of tools plus the guard chain every call
// passes through. There is no second path by which a tool runs.
type Kit struct {
	byName map[string]Tool
	order  []Tool
	guards []Guard
}

var ErrDuplicateTool = errors.New("harness: two tools share a name")

// NewKit assembles tools into a kit. Groups are variadic so a host expresses
// the agent's reach as a list of the packages it is willing to grant.
func NewKit(groups ...[]Tool) (*Kit, error) {
	k := &Kit{byName: make(map[string]Tool)}
	for _, group := range groups {
		for _, t := range group {
			if err := t.validate(); err != nil {
				return nil, fmt.Errorf("harness: %w", err)
			}
			if _, clash := k.byName[t.Name]; clash {
				return nil, fmt.Errorf("%w: %s", ErrDuplicateTool, t.Name)
			}
			k.byName[t.Name] = t
			k.order = append(k.order, t)
		}
	}
	sort.SliceStable(k.order, func(i, j int) bool { return k.order[i].Name < k.order[j].Name })
	return k, nil
}

// Guarded returns a copy of the kit with guards appended to the chain.
func (k *Kit) Guarded(guards ...Guard) *Kit {
	out := &Kit{byName: k.byName, order: k.order}
	out.guards = append(append([]Guard{}, k.guards...), guards...)
	return out
}

// Tools lists every tool in stable order.
func (k *Kit) Tools() []Tool {
	out := make([]Tool, len(k.order))
	copy(out, k.order)
	return out
}

// Available lists the tools a grant permits. This is what the model is shown:
// advertising a tool the session cannot run invites the agent to build a plan
// around a capability it does not have, and then apologise for it.
func (k *Kit) Available(g Grant) []Tool {
	out := make([]Tool, 0, len(k.order))
	for _, t := range k.order {
		if g.Permits(t.Needs) {
			out = append(out, t)
		}
	}
	return out
}

// Find returns a tool by name.
func (k *Kit) Find(name string) (Tool, bool) {
	t, ok := k.byName[name]
	return t, ok
}

// Run resolves, authorizes and executes one call.
func (k *Kit) Run(ctx context.Context, call Call) Output {
	if parent, ok := CallTrace(ctx); ok {
		if call.TurnID == "" {
			call.TurnID = parent.TurnID
		}
		if call.Iteration == 0 {
			call.Iteration = parent.Iteration
		}
		if call.RequestID == "" {
			call.RequestID = parent.RequestID
		}
	}
	tool, ok := k.byName[call.Tool]
	if !ok {
		// The model naming a tool that does not exist is its mistake to
		// recover from, not a reason to end the conversation.
		return Problem("There is no tool called %q. Available: %s.",
			call.Tool, strings.Join(nameList(k.Available(call.Grant)), ", ")).
			As("unknown tool %s", call.Tool)
	}
	call.Needs = tool.Needs

	run := k.execute(tool)
	for i := len(k.guards) - 1; i >= 0; i-- {
		run = k.guards[i](run)
	}
	return run(ctx, call)
}

// execute is the innermost runner: authorize, then invoke with panic
// containment. Authorization sits here rather than in a guard so that it cannot
// be omitted by a host that forgets to install something.
func (k *Kit) execute(tool Tool) Runner {
	return func(ctx context.Context, call Call) Output {
		if missing := call.Grant.Shortfall(tool.Needs); missing != 0 {
			short := Scope{Domain: tool.Needs.Domain, Access: missing}
			return Refusal(tool.Name, short, "")
		}
		// The effective grant (after any guard widened it) rides the context,
		// so a tool that dispatches nested calls — code mode running a
		// program of tool calls — authorizes them against what this call was
		// actually permitted, not against a stale copy.
		ctx = withCallGrant(ctx, call.Grant)
		ctx = withCallTrace(ctx, call)
		return invokeSafely(ctx, tool, call.Args)
	}
}

type grantKey struct{}

func withCallGrant(ctx context.Context, g Grant) context.Context {
	return context.WithValue(ctx, grantKey{}, g)
}

// CallGrant reports the grant the current tool call runs under. It is only
// present inside a Kit.Run invocation; anywhere else the second return is
// false, and a dispatcher without it must fail closed.
func CallGrant(ctx context.Context) (Grant, bool) {
	g, ok := ctx.Value(grantKey{}).(Grant)
	return g, ok
}

type callTraceKey struct{}

func withCallTrace(ctx context.Context, call Call) context.Context {
	return context.WithValue(ctx, callTraceKey{}, call)
}

// CallTrace returns content-free correlation metadata for the current tool
// call. Nested dispatchers inherit the turn and iteration through Kit.Run.
func CallTrace(ctx context.Context) (Call, bool) {
	call, ok := ctx.Value(callTraceKey{}).(Call)
	if ok {
		call.Args = nil
		call.Grant = Grant{}
	}
	return call, ok
}

// Refusal builds the output for a call stopped by authorization. Feedback,
// when present, is the human's own words on why — the difference between a
// dead end and a steer, so it goes to the model verbatim.
func Refusal(tool string, missing Scope, feedback string) Output {
	body := fmt.Sprintf(
		"%s is not available in this session, which does not allow %s. "+
			"Tell the user plainly that you cannot do this and what you would "+
			"have done. Do not look for another tool that achieves the same thing.",
		tool, missing.describe())
	if feedback != "" {
		return Denied(tool, missing, fmt.Sprintf("The user said: %q. Take that into account — "+
			"adjust your approach or ask a clarifying question rather than "+
			"retrying the same call.", feedback))
	}
	return Output{
		Body:    body,
		Failed:  true,
		Refused: true,
		Missing: missing,
		Label:   fmt.Sprintf("refused: needs %s", missing),
	}
}

// Denied builds the output for a call a human (or the host on their behalf)
// turned down after being asked. Reason is a complete explanation for the
// model and is passed through as written. It is still a refusal: same
// Missing, same event, so the host keeps its approval affordances.
func Denied(tool string, missing Scope, reason string) Output {
	return Output{
		Body:    fmt.Sprintf("%s was not approved. %s", tool, reason),
		Failed:  true,
		Refused: true,
		Missing: missing,
		Label:   fmt.Sprintf("refused: needs %s", missing),
	}
}

// invokeSafely contains a panic to the call. A third-party client that panics
// on a malformed response must not take down the process the agent is embedded
// in, and the model should see the failure and try something else.
func invokeSafely(ctx context.Context, tool Tool, args json.RawMessage) (out Output) {
	defer func() {
		if r := recover(); r != nil {
			out = Problem("%s crashed: %v. Try a different approach.", tool.Name, r).
				As("%s crashed", tool.Name)
		}
	}()

	out, err := tool.Invoke(ctx, args)
	switch {
	case err == nil:
		return out
	case errors.Is(err, context.DeadlineExceeded):
		return Problem("%s took too long and was stopped.", tool.Name).As("%s timed out", tool.Name)
	case errors.Is(err, context.Canceled):
		return Problem("%s was cancelled.", tool.Name).As("%s cancelled", tool.Name)
	default:
		return Problem("%s could not run: %v", tool.Name, err).As("%s failed", tool.Name)
	}
}

func nameList(tools []Tool) []string {
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		out = append(out, t.Name)
	}
	return out
}

// --- built-in guards ---

// LimitDuration stops any single call that runs longer than d.
func LimitDuration(d time.Duration) Guard {
	return func(next Runner) Runner {
		return func(ctx context.Context, call Call) Output {
			if d <= 0 {
				return next(ctx, call)
			}
			ctx, cancel := context.WithTimeout(ctx, d)
			defer cancel()
			return next(ctx, call)
		}
	}
}

// Except applies g to every call except those to the named tools, which pass
// straight to the next runner. It exists for the few tools whose nature
// contradicts a kit-wide guard: a tool that waits on a human (tools/ask) must
// not be cut off by LimitDuration, which bounds machine work — the human's
// wait has its own deadline, set by the host. Keep the list short and name it
// at the assembly, where a reviewer reads the guard chain.
func Except(g Guard, tools ...string) Guard {
	skip := make(map[string]bool, len(tools))
	for _, t := range tools {
		skip[t] = true
	}
	return func(next Runner) Runner {
		guarded := g(next)
		return func(ctx context.Context, call Call) Output {
			if skip[call.Tool] {
				return next(ctx, call)
			}
			return guarded(ctx, call)
		}
	}
}

// LimitOutput caps what any single tool result feeds the model. Individual
// tools should clip their own output thoughtfully; this guard is the backstop
// that makes the ceiling kit-wide, because the one tool nobody clipped is the
// one that dumps 2 MB into the context window.
//
// spill, when set, receives the full body and returns an extra line for the
// model — typically after stashing the full output somewhere the agent can
// read incrementally ("full output saved to notes at logs/output-3.txt").
// Refusals pass through untouched: their text is the instruction.
func LimitOutput(maxBytes int, spill func(ctx context.Context, call Call, full string) string) Guard {
	return func(next Runner) Runner {
		return func(ctx context.Context, call Call) Output {
			out := next(ctx, call)
			if out.Refused || maxBytes <= 0 || len(out.Body) <= maxBytes {
				return out
			}
			full := out.Body
			clipped := full[:maxBytes]
			// Back off to a rune boundary so the model never sees a mangled
			// final character.
			for len(clipped) > 0 && !utf8.ValidString(clipped) {
				clipped = clipped[:len(clipped)-1]
			}
			note := fmt.Sprintf("[Output clipped: showing %d of %d bytes. Ask for a "+
				"narrower slice instead of the whole thing.", len(clipped), len(full))
			if spill != nil {
				if hint := spill(ctx, call, full); hint != "" {
					note += " " + hint
				}
			}
			out.Body = clipped + "\n\n" + note + "]"
			return out
		}
	}
}

// Trace is a record of one completed call, refused or not.
type Trace struct {
	Tool      string
	Needs     Scope
	Grant     string
	Refused   bool
	Failed    bool
	Missing   Scope
	Duration  time.Duration
	Summary   string
	CallID    string
	TurnID    string
	RequestID string
	Iteration int
}

// Record reports every call to fn. Install it to get the authorization trail:
// refusals are recorded too, and they are the entries an operator most wants.
func Record(fn func(ctx context.Context, t Trace)) Guard {
	return func(next Runner) Runner {
		return func(ctx context.Context, call Call) Output {
			started := time.Now()
			out := next(ctx, call)
			fn(ctx, Trace{
				Tool: call.Tool, Needs: call.Needs, Grant: call.Grant.Label(),
				Refused: out.Refused, Failed: out.Failed, Missing: out.Missing,
				Duration: time.Since(started), Summary: out.summary(),
				CallID: call.CallID, TurnID: call.TurnID, RequestID: call.RequestID, Iteration: call.Iteration,
			})
			return out
		}
	}
}

// AskFirst routes calls the grant does not cover to a decision function. It is
// the human-in-the-loop seam: approve, and the call proceeds with exactly the
// access it was missing, and nothing more. Deny with feedback, and the
// human's words become the tool result — the model reads why and adjusts,
// instead of hitting the same wall reworded.
//
// The widened grant lives only for this call. Session.Widen is the counterpart
// for a decision that should last the rest of the conversation.
func AskFirst(decide func(ctx context.Context, tool string, missing Scope) (approve bool, feedback string)) Guard {
	return AskCall(func(ctx context.Context, call Call, missing Scope) (bool, string) {
		approve, feedback := decide(ctx, call.Tool, missing)
		if !approve && feedback != "" {
			feedback = fmt.Sprintf("The user said: %q. Take that into account — adjust your "+
				"approach or ask a clarifying question rather than retrying the same call.", feedback)
		}
		return approve, feedback
	})
}

// AskCall is AskFirst for a host that needs the whole call to ask well: the
// call id to correlate the question with the tool_call event it already
// showed, and the arguments to say what exactly is about to be deleted. The
// reason returned on denial goes to the model verbatim (see Denied), so the
// host phrases it — "the user declined", "nobody answered within five
// minutes" — rather than having it quoted as the user's words.
func AskCall(decide func(ctx context.Context, call Call, missing Scope) (approve bool, reason string)) Guard {
	return func(next Runner) Runner {
		return func(ctx context.Context, call Call) Output {
			if missing := call.Grant.Shortfall(call.Needs); missing != 0 {
				short := Scope{Domain: call.Needs.Domain, Access: missing}
				approve, reason := decide(ctx, call, short)
				switch {
				case approve:
					call.Grant = call.Grant.Plus(short)
				case reason != "":
					return Denied(call.Tool, short, reason)
				}
			}
			return next(ctx, call)
		}
	}
}
