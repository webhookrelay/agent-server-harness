// Package ask lets the agent put a structured question to the human mid-turn
// and wait for the answer: "rename it in place, or delete it and start
// fresh?". It exists because the alternative is a guess, and the costly
// guesses are the ones that destroy something — an agent told to "recreate"
// a resource that other systems depend on should ask what the user meant, not
// pick the interpretation that deletes.
//
// The harness owns the tool's contract (arguments, validation, what the model
// reads back); the host owns the asking. Options.Ask receives the question and
// blocks until the human answers, the host gives up, or the turn ends. A host
// typically records the question, publishes harness.EventQuestionAsked into
// its event stream, and waits on the same channel its approval flow uses.
//
// Waiting on a human is not machine work: install the kit's LimitDuration
// guard with harness.Except(..., Name) so the host's own deadline governs.
package ask

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	harness "github.com/webhookrelay/agent-server-harness"
)

// Domain is the scope asking needs. It is not in the presets; a host that
// wires the tool adds Need(Domain, Run) to its grants, as with tools/wait.
// Run, because a question has an effect outside the session — a person is
// interrupted — while changing nothing the agent could later read back.
const Domain harness.Domain = "ask"

// Name is the tool's name, for harness.Except and for hosts that render the
// question specially.
const Name = "ask_user"

// Limits on what the model may put in front of a person. A question is a
// sentence and an option a short course of action; a wall of text is the
// model thinking aloud at the user.
const (
	MinOptions     = 2
	MaxOptions     = 4
	maxQuestion    = 500
	maxLabel       = 80
	maxDescription = 300
	maxAnswerText  = 2000
)

// Option is one answer the user can pick.
type Option struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// Question is what the agent asks.
type Question struct {
	Text    string   `json:"question"`
	Options []Option `json:"options"`
	// AllowText lets the user answer in their own words instead of, or as
	// well as, picking an option.
	AllowText bool `json:"allow_text,omitempty"`
}

// Outcome says how the question ended.
type Outcome string

const (
	// Answered: the user picked an option or wrote an answer.
	Answered Outcome = "answered"
	// Expired: nobody answered before the host's deadline.
	Expired Outcome = "expired"
	// Canceled: the turn ended (stopped, timed out) while waiting.
	Canceled Outcome = "canceled"
)

// Answer is the human's reply.
type Answer struct {
	Outcome Outcome `json:"outcome"`
	// Choice is the label of the picked option, exactly as offered.
	Choice string `json:"choice,omitempty"`
	// Text is the user's own words, when the question allowed them.
	Text string `json:"text,omitempty"`
}

// Options configure the tool.
type Options struct {
	// Ask puts q to the human and blocks until there is an answer, the host
	// gives up (Answer{Outcome: Expired}) or ctx ends. call carries the
	// correlation ids (CallID, TurnID) a host needs to tie the question to
	// the tool_call event it already showed; it carries no arguments. An
	// error means the host could not ask at all; the model is told so.
	Ask func(ctx context.Context, call harness.Call, q Question) (Answer, error)
}

// ErrInvalidAnswer reports an answer that does not fit the question.
var ErrInvalidAnswer = errors.New("ask: the answer does not match the question")

// Normalize trims the question and checks it against the limits. The tool
// calls it on the model's arguments; a host may call it on a stored question.
func (q Question) Normalize() (Question, error) {
	q.Text = strings.TrimSpace(q.Text)
	if q.Text == "" {
		return q, errors.New("question is required")
	}
	if utf8.RuneCountInString(q.Text) > maxQuestion {
		return q, fmt.Errorf("question is longer than %d characters; ask one short question", maxQuestion)
	}
	if len(q.Options) < MinOptions || len(q.Options) > MaxOptions {
		return q, fmt.Errorf("offer between %d and %d options, got %d", MinOptions, MaxOptions, len(q.Options))
	}
	seen := make(map[string]bool, len(q.Options))
	out := make([]Option, 0, len(q.Options))
	for i, o := range q.Options {
		o.Label = strings.TrimSpace(o.Label)
		o.Description = strings.TrimSpace(o.Description)
		switch {
		case o.Label == "":
			return q, fmt.Errorf("option %d has no label", i+1)
		case utf8.RuneCountInString(o.Label) > maxLabel:
			return q, fmt.Errorf("option %d label is longer than %d characters", i+1, maxLabel)
		case utf8.RuneCountInString(o.Description) > maxDescription:
			return q, fmt.Errorf("option %d description is longer than %d characters", i+1, maxDescription)
		case seen[strings.ToLower(o.Label)]:
			return q, fmt.Errorf("option %q is offered twice", o.Label)
		}
		seen[strings.ToLower(o.Label)] = true
		out = append(out, o)
	}
	q.Options = out
	return q, nil
}

// Check validates an answer against the question and returns it normalized:
// a choice must be one of the offered labels (matched case-insensitively and
// returned as offered), and free text is accepted only when the question
// allowed it. Hosts call it where the answer arrives, so the model never
// reads a choice it did not offer.
func (q Question) Check(a Answer) (Answer, error) {
	a.Choice = strings.TrimSpace(a.Choice)
	a.Text = strings.TrimSpace(a.Text)
	if a.Outcome == "" {
		a.Outcome = Answered
	}
	if a.Outcome != Answered {
		return Answer{Outcome: a.Outcome}, nil
	}
	if a.Text != "" && !q.AllowText {
		return a, fmt.Errorf("%w: this question takes one of the offered options, not free text", ErrInvalidAnswer)
	}
	if utf8.RuneCountInString(a.Text) > maxAnswerText {
		return a, fmt.Errorf("%w: the answer is longer than %d characters", ErrInvalidAnswer, maxAnswerText)
	}
	if a.Choice == "" {
		if a.Text == "" {
			return a, fmt.Errorf("%w: pick an option or write an answer", ErrInvalidAnswer)
		}
		return a, nil
	}
	for _, o := range q.Options {
		if strings.EqualFold(o.Label, a.Choice) {
			a.Choice = o.Label
			return a, nil
		}
	}
	return a, fmt.Errorf("%w: %q is not one of the offered options", ErrInvalidAnswer, a.Choice)
}

// Reply is the tool result the model reads for an answer.
func Reply(a Answer) string {
	switch a.Outcome {
	case Answered:
		var b strings.Builder
		switch {
		case a.Choice != "" && a.Text != "":
			fmt.Fprintf(&b, "The user chose %q and added: %q.", a.Choice, a.Text)
		case a.Choice != "":
			fmt.Fprintf(&b, "The user chose %q.", a.Choice)
		default:
			fmt.Fprintf(&b, "The user answered: %q.", a.Text)
		}
		b.WriteString(" Act on that answer; do not ask the same question again.")
		return b.String()
	case Canceled:
		return "The question was withdrawn before the user answered (the turn was stopped). Do nothing that depended on the answer."
	default:
		return "The user did not answer. Do not guess: do nothing that depended on the answer, and say what you need decided."
	}
}

var params = harness.Schema(json.RawMessage(`{
  "type": "object",
  "properties": {
    "question": {"type": "string", "description": "One short, plain question for the user."},
    "options": {
      "type": "array",
      "minItems": 2,
      "maxItems": 4,
      "description": "2 to 4 distinct courses of action. Put the safest first.",
      "items": {
        "type": "object",
        "properties": {
          "label": {"type": "string", "description": "A few words: what the user picks."},
          "description": {"type": "string", "description": "One sentence on what happens if they pick it, including anything that stops working."}
        },
        "required": ["label"]
      }
    },
    "allow_text": {"type": "boolean", "description": "Also let the user answer in their own words."}
  },
  "required": ["question", "options"]
}`))

// Tools returns the ask group: one tool, ask_user.
func Tools(o Options) []harness.Tool {
	return []harness.Tool{{
		Name: Name,
		Purpose: "Ask the user a multiple-choice question and wait for the answer. Use it when the request " +
			"can be read two ways and the readings lead to different results — above all when one of them " +
			"deletes or replaces something (\"recreate\" can mean change it in place or delete it and start over). " +
			"Offer 2-4 concrete options, each with a one-sentence consequence, safest first. Do not use it to " +
			"confirm something the user already asked for plainly, to ask permission for a call (the approval " +
			"prompt does that), or to collect passwords, keys or other secrets. The turn pauses until they " +
			"answer; the answer is this tool's result.",
		Params: params,
		Needs:  harness.Need(Domain, harness.Run),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			q, err := harness.Decode[Question](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if q, err = q.Normalize(); err != nil {
				return harness.Problem("Could not ask: %v.", err), nil
			}
			if o.Ask == nil {
				return harness.Problem("Asking the user is not available here. Say what you need decided in your reply instead."), nil
			}
			call, _ := harness.CallTrace(ctx)
			a, err := o.Ask(ctx, call, q)
			if err != nil {
				if ctx.Err() != nil {
					return harness.Say(Reply(Answer{Outcome: Canceled})).As("question withdrawn"), nil
				}
				return harness.Problem("Could not reach the user: %v. Say what you need decided in your reply instead.", err), nil
			}
			out := harness.Say(Reply(a))
			switch {
			case a.Outcome != Answered:
				return out.As("no answer: %s", a.Outcome), nil
			case a.Choice != "":
				return out.As("user chose %q", a.Choice), nil
			default:
				return out.As("user answered"), nil
			}
		},
	}}
}
