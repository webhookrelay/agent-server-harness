package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dop251/goja"

	harness "github.com/webhookrelay/agent-server-harness"
)

const maxLogBytes = 64 << 10

// logCapture collects console output; it is the program's channel back to the
// model besides the return value. Bounded so a JS loop calling console.log
// cannot exhaust host memory.
type logCapture struct {
	mu        sync.Mutex
	lines     []string
	bytes     int
	truncated bool
}

func (l *logCapture) add(prefix string, args []goja.Value) {
	parts := make([]string, 0, len(args))
	for _, a := range args {
		parts = append(parts, renderValue(a.Export()))
	}
	line := prefix + strings.Join(parts, " ")
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.truncated {
		return
	}
	if l.bytes+len(line) > maxLogBytes {
		remaining := maxLogBytes - l.bytes
		if remaining > 0 {
			l.lines = append(l.lines, clipUTF8(line, remaining))
			l.bytes = maxLogBytes
		}
		l.truncated = true
		return
	}
	l.lines = append(l.lines, line)
	l.bytes += len(line) + 1
}

func (l *logCapture) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := strings.Join(l.lines, "\n")
	if l.truncated {
		out += "\n[console output truncated]"
	}
	return out
}

// awaitPattern catches the single most common program mistake before it
// produces a confusing outcome: goja parses async/await, but this runtime
// drives no event loop, so an async continuation may never run and a Promise
// never usefully settles — top-level await (what model code amounts to inside
// the wrapper) is a plain SyntaxError besides. The fastest correction is a
// message naming exactly that. String literals and comments are stripped first
// so prose mentioning the word is not flagged.
var (
	awaitPattern       = regexp.MustCompile(`(^|[^\w])(await|async)\s`)
	stringsAndComments = regexp.MustCompile(`'(?:[^'\\]|\\.)*'|"(?:[^"\\]|\\.)*"|` + "`(?:[^`\\\\]|\\\\.)*`" + `|//[^\n]*|/\*[\s\S]*?\*/`)
)

type refusalError struct {
	output harness.Output
}

func (e *refusalError) Error() string { return e.output.Body }

// run executes one program. Every result — success, program error, budget
// exhaustion — comes back as an Output the model reads: a broken program is
// the model's to fix, not a reason to end the turn.
func (g *Group) run(ctx context.Context, kit *harness.Kit, grant harness.Grant, code string) (out harness.Output) {
	if awaitPattern.MatchString(stringsAndComments.ReplaceAllString(code, ` `)) {
		return harness.Problem(
			"This runtime is synchronous: remove every `await` and `async` — a " +
				"tools.* call returns its result directly. Rewrite the program " +
				"without them and run code_execute again.").
			As("program used await/async")
	}
	vm := goja.New()
	logs := &logCapture{}
	calls := 0

	// One timer bounds each in-program call, reset as each starts; the outer
	// context (turn timeout, per-tool guard) interrupts everything.
	timer := time.AfterFunc(g.opts.PerCallTimeout, func() {
		vm.Interrupt("a tool call exceeded its time limit")
	})
	defer timer.Stop()
	watchdogDone := make(chan struct{})
	defer close(watchdogDone)
	go func() {
		select {
		case <-ctx.Done():
			vm.Interrupt("the turn was cancelled")
		case <-watchdogDone:
		}
	}()

	console := vm.NewObject()
	logFn := func(prefix string) func(call goja.FunctionCall) goja.Value {
		return func(call goja.FunctionCall) goja.Value {
			logs.add(prefix, call.Arguments)
			return goja.Undefined()
		}
	}
	_ = console.Set("log", logFn(""))
	_ = console.Set("warn", logFn("WARN: "))
	_ = console.Set("error", logFn("ERROR: "))
	_ = vm.Set("console", console)

	tools := vm.NewObject()
	for _, t := range g.visible(grant) {
		name := t.Name
		_ = tools.Set(name, func(call goja.FunctionCall) goja.Value {
			if calls >= g.opts.MaxToolCalls {
				// Interrupt rather than throw. A thrown error is catchable, and
				// a program wrapping its calls in try/catch swallowed this one
				// and kept looping — every further call refused, every failure
				// looking like an ordinary per-call error, and the program
				// finishing on partial data it had no reason to distrust. A
				// budget a program can decide to ignore is not a budget.
				vm.Interrupt(fmt.Sprintf(
					"the program exceeded its budget of %d tool calls", g.opts.MaxToolCalls))
				panic(vm.NewGoError(fmt.Errorf(
					"the program exceeded its budget of %d tool calls", g.opts.MaxToolCalls)))
			}
			calls++
			timer.Reset(g.opts.PerCallTimeout)

			args := json.RawMessage(`{}`)
			if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
				raw, err := json.Marshal(call.Arguments[0].Export())
				if err != nil {
					panic(vm.NewGoError(fmt.Errorf("arguments to %s are not plain data: %w", name, err)))
				}
				args = raw
			}

			result := kit.Run(ctx, harness.Call{Tool: name, Args: args, Grant: grant})
			if result.Refused {
				panic(vm.NewGoError(&refusalError{output: result}))
			}
			if result.Failed {
				// A thrown error is what makes try/catch in the program work;
				// the body carries the same guidance a direct call would get.
				panic(vm.NewGoError(errors.New(result.Body)))
			}
			// JSON results become objects the program can traverse; prose stays
			// a string. Data(...).Plus(...) is common for a structured result
			// followed by model guidance, so decode its JSON prefix as well. A
			// create-and-wire program otherwise loses the returned ID and spends
			// another round trip listing the resource it just created.
			if decoded, ok := decodeToolResult(result.Body); ok {
				return vm.ToValue(decoded)
			}
			return vm.ToValue(result.Body)
		})
	}
	_ = vm.Set("tools", tools)

	// The wrapper gives programs `return` and their own scope; goja has no
	// ambient authority to hide beyond what was never bound.
	value, err := vm.RunString("(function() {\n" + code + "\n})()")
	if err != nil {
		return programProblem(err, logs, calls)
	}

	body := renderResult(value, logs)
	if len(body) > g.opts.MaxResultBytes {
		body = clipUTF8(body, g.opts.MaxResultBytes) +
			"\n\n[Result clipped. Return a smaller value: summarize in the program, do not dump.]"
	}
	return harness.Say(body).As("program ran: %d tool calls", calls)
}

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

func decodeToolResult(body string) (any, bool) {
	var decoded any
	if err := json.Unmarshal([]byte(body), &decoded); err == nil {
		return decoded, true
	}
	if end := strings.Index(body, "\n\n"); end >= 0 {
		if err := json.Unmarshal([]byte(body[:end]), &decoded); err == nil {
			return decoded, true
		}
	}
	return nil, false
}

// programProblem turns an execution failure into something the model can fix.
func programProblem(err error, logs *logCapture, calls int) harness.Output {
	// An uncaught refusal from an inner kit.Run preserves Refused and Missing
	// so the outer Session still emits EventRefused with the exact shortfall.
	var refErr *refusalError
	if errors.As(err, &refErr) {
		out := refErr.output
		if captured := logs.String(); captured != "" {
			out.Body += "\n\nLogs before the refusal:\n" + captured
		}
		return out
	}
	var interrupted *goja.InterruptedError
	message := err.Error()
	if errors.As(err, &interrupted) {
		message = fmt.Sprint(interrupted.Value())
	}
	var exception *goja.Exception
	if errors.As(err, &exception) {
		message = exception.Error() // includes the JS stack line for the model
	}
	body := "The program failed: " + message +
		"\n\nFix the program and run code_execute again. Failed tool calls throw — " +
		"wrap the risky call in try/catch if the rest of the program should continue. " +
		"The runtime is synchronous standard JavaScript: no async, await or " +
		"Promises (there is no event loop here — a tools.* call already returns " +
		"its result directly)."
	if captured := logs.String(); captured != "" {
		body += "\n\nLogs before the failure:\n" + captured
	}
	return harness.Problem("%s", body).As("program failed after %d tool calls", calls)
}

func renderResult(value goja.Value, logs *logCapture) string {
	var b strings.Builder
	if captured := logs.String(); captured != "" {
		b.WriteString("Logs:\n" + captured + "\n\n")
	}
	if value == nil || goja.IsUndefined(value) || goja.IsNull(value) {
		b.WriteString("The program returned nothing.")
		return b.String()
	}
	b.WriteString("Result:\n" + renderValue(value.Export()))
	return b.String()
}

func renderValue(v any) string {
	switch typed := v.(type) {
	case nil:
		return "null"
	case string:
		return typed
	default:
		encoded, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(encoded)
	}
}
