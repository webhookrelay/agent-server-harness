package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

// Tool is one named operation the agent can perform.
//
// Note what the Invoke signature does not contain: no path, no working
// directory, no command runner, no account identifier. A tool reaches the
// outside world only through collaborators captured when the host built it,
// which is what keeps the agent's reach a decision the host makes explicitly.
type Tool struct {
	// Name is what the model calls.
	Name string
	// Purpose is shown to the model. Write it as guidance, not a label: say
	// when to reach for the tool and what to do with what comes back.
	Purpose string
	// Params describes the arguments.
	Params ParamSpec
	// Needs is the single scope this tool requires. One scope per tool is a
	// constraint, not an oversight: a tool spanning two domains is doing two
	// things and should be split.
	Needs Scope
	// Invoke runs the tool.
	Invoke Invoke
}

// Invoke performs a tool call.
//
// The returned error means the harness itself failed — the process could not
// make the attempt. A tool that ran and produced a bad outcome returns
// Problem(...) with a nil error, because that outcome is something the model
// should read and recover from, not something that ends the conversation.
type Invoke func(ctx context.Context, args json.RawMessage) (Output, error)

// Output is what a tool produces.
type Output struct {
	// Body is the text handed to the model.
	Body string
	// Failed marks an outcome the model should react to.
	Failed bool
	// Refused marks a call stopped before it ran. Set by the kit, not by tools.
	Refused bool
	// Missing is the access that was lacking on a refusal, so a host can offer
	// the user a precise approval rather than a vague one.
	Missing Scope
	// Label is a short human phrase for the event stream. Falls back to a
	// truncated Body.
	Label string
}

// Say returns a plain text result.
func Say(text string) Output { return Output{Body: text} }

// Data returns v as indented JSON. Encoding failure becomes a Problem, because
// a tool that cannot describe its own result has failed at the tool level.
func Data(v any) Output {
	encoded, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return Problem("could not encode the result: %v", err)
	}
	return Output{Body: string(encoded)}
}

// Problem returns a failure the model should read and act on.
func Problem(format string, a ...any) Output {
	return Output{Body: fmt.Sprintf(format, a...), Failed: true}
}

// As sets the short label shown to a human watching the session.
func (o Output) As(format string, a ...any) Output {
	o.Label = fmt.Sprintf(format, a...)
	return o
}

// Plus appends a line to the body, for a hint the model should act on next.
func (o Output) Plus(format string, a ...any) Output {
	o.Body += "\n\n" + fmt.Sprintf(format, a...)
	return o
}

// summary is the human-facing one-liner for an event.
func (o Output) summary() string {
	if o.Label != "" {
		return o.Label
	}
	const limit = 180
	if len(o.Body) > limit {
		return clipUTF8(o.Body, limit) + "…"
	}
	return o.Body
}

// clipUTF8 slices s to at most maxBytes without splitting a multi-byte UTF-8 rune.
func clipUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.ValidString(s[:cut]) {
		cut--
	}
	return s[:cut]
}

// Decode unmarshals tool arguments. Absent arguments yield the zero value,
// which is what a no-argument tool receives.
func Decode[T any](args json.RawMessage) (T, error) {
	var out T
	if len(args) == 0 || string(args) == "null" {
		return out, nil
	}
	if err := json.Unmarshal(args, &out); err != nil {
		return out, fmt.Errorf("arguments were not valid JSON for this tool: %w", err)
	}
	return out, nil
}

func (t Tool) validate() error {
	if t.Name == "" {
		return fmt.Errorf("tool has no name")
	}
	if t.Invoke == nil {
		return fmt.Errorf("tool %q has no Invoke", t.Name)
	}
	if t.Purpose == "" {
		return fmt.Errorf("tool %q has no Purpose; the model needs one to choose it", t.Name)
	}
	if err := t.Needs.valid(); err != nil {
		return fmt.Errorf("tool %q: %w", t.Name, err)
	}
	return nil
}
