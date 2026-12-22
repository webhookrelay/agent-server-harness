package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// ErrNoSuchChild is returned when a host asks to stop a sub-agent that is not
// running: it already finished, or the id was never live on this session.
var ErrNoSuchChild = errors.New("harness: no such child session")

// ChildStatus is a live snapshot of one sub-agent session running inside a
// tool call on this session. It exists so a host can render what is happening
// without replaying the event stream — a client that attaches mid-turn asks
// Session.Children rather than reconstructing state from events it missed.
type ChildStatus struct {
	// ID names the child within its parent session. It is what a host shows
	// the user and passes back to Session.CancelChild.
	ID string `json:"id"`
	// Task is the assignment the parent agent gave this child.
	Task string `json:"task"`
	// Tool is the tool that spawned it and CallID the parent tool call, so a
	// host can nest the child under the EventToolCall it already rendered.
	Tool   string `json:"tool"`
	CallID string `json:"call_id,omitempty"`
	TurnID string `json:"turn_id,omitempty"`
	// StartedAt is when the child was registered, which is before it was given
	// a model: a queued child is visible and cancellable straight away.
	StartedAt time.Time `json:"started_at"`
	// Activity is the child's most recent step in one human-readable line.
	Activity string `json:"activity,omitempty"`
	// Stopping is true once a host asked this child to stop and it has not yet
	// unwound. A client should render it as stopping, not as still working.
	Stopping bool `json:"stopping"`
}

// Child is a sub-agent session registered with its parent so a host can watch
// it and stop it on its own. Tools obtain one from StartChild and must call
// Finish exactly once, from a defer, so a panicking child still deregisters.
//
// Cancellation is a signal, not a kill: Done closes and the tool decides how to
// unwind. The subagents package translates it into Session.CancelTurn on the
// child, which keeps the work the child already finished.
type Child struct {
	id, task, tool, callID, turnID string
	startedAt                      time.Time
	iteration                      int
	redactToolInput                func(string, json.RawMessage) json.RawMessage

	// emit is nil when the child was started outside a session — a tool under
	// unit test, or a dispatcher that is not Kit.Run. Reporting is then a
	// no-op, so tool code has a single path.
	emit    func(Event)
	release func(string)

	mu       sync.Mutex
	activity string
	stopping bool

	done chan struct{}
	once sync.Once
	fin  sync.Once
}

// ID names the child within its parent session.
func (c *Child) ID() string { return c.id }

// Done closes when a host asks this child to stop. A tool selects on it
// alongside its own ctx: ctx means the whole turn is going away, Done means
// this one assignment was singled out. It never closes for a child started
// outside a session.
func (c *Child) Done() <-chan struct{} { return c.done }

// Stopping reports whether a host asked this child to stop. A tool uses it to
// tell a deliberate interruption apart from a failure or a parent-wide cancel,
// because the two mean different things to the agent reading the result.
func (c *Child) Stopping() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopping
}

// Report forwards one of the child's own events onto the parent session's
// stream, tagged with this child's id. It is safe to call concurrently.
//
// Two of the child's event types are deliberately not forwarded. EventDone
// would read as the parent turn ending; a child's end is EventChildDone, which
// Finish emits. EventTextDelta from several concurrent children interleaves
// into noise, and the whole text still arrives as EventText.
func (c *Child) Report(ev Event) {
	if note := activityOf(ev); note != "" {
		c.mu.Lock()
		c.activity = note
		c.mu.Unlock()
	}
	if c.emit == nil {
		return
	}
	switch ev.Type {
	case EventDone, EventTextDelta:
		return
	}
	ev.Child = c.id
	// The parent turn is the correlation a client cares about; the child's own
	// turn id names a conversation the client never sees.
	ev.TurnID = c.turnID
	c.emit(ev)
}

// Finish deregisters the child and announces its outcome. Calling it more than
// once is a no-op, so a defer and an explicit call cannot double-report.
func (c *Child) Finish(reason StopCause, usage UsageTotals) {
	c.fin.Do(func() {
		if c.release != nil {
			c.release(c.id)
		}
		if c.emit == nil {
			return
		}
		c.mu.Lock()
		activity := c.activity
		c.mu.Unlock()
		c.emit(Event{
			Type: EventChildDone, Child: c.id, Tool: c.tool, CallID: c.callID,
			TurnID: c.turnID, Text: c.task, Summary: activity,
			Reason: reason, Usage: &usage, Iteration: c.iteration,
		})
	})
}

// maxChildSteps bounds the tool trail kept for a child that stopped before
// writing anything. It is a breadcrumb, not a transcript.
const maxChildSteps = 12

// ChildReport is what one child session produced, projected for its parent.
// It carries no history and no arguments: a parent agent reads the child's
// conclusion, not its transcript.
type ChildReport struct {
	// Status is the child turn's stop cause.
	Status StopCause
	// StoppedByUser marks a child a host stopped from the client while it ran.
	// It is not a failure, and the caller must say so in what the model reads.
	StoppedByUser bool
	// Text is the child's last substantive prose, empty if it never wrote any.
	Text string
	// Steps names the tools the child ran, capped. It is what makes a stopped
	// child's result usable: the parent needs it to decide whether to continue.
	Steps []string
	Usage UsageTotals
}

// Run drives one child session from an assignment to a projected report,
// forwarding its activity to the host and honouring a per-child stop.
//
// It is the shared body of every delegating tool: create the session, send the
// assignment, forward what happens, translate a host stop into a graceful
// CancelTurn, and project the outcome. Callers supply the capability — provider,
// kit, grant, prompt — and decide how to word the result for the model.
func (c *Child) Run(ctx context.Context, setup Setup, budget Budget, assignment string) ChildReport {
	report := ChildReport{Status: StopCauseProviderFail}
	if setup.RedactToolInput == nil {
		setup.RedactToolInput = c.redactToolInput
	}
	if setup.SessionID == "" {
		// The id the host is already watching, so a child's log lines and its
		// rendered progress name the same thing.
		setup.SessionID = c.id
	}
	session, err := NewSession(ctx, setup, budget)
	if err != nil {
		report.Text = "Could not start the child session: " + err.Error()
		return report
	}
	defer session.Close()
	if err := session.Send(assignment); err != nil {
		report.Text = "Could not send the assignment to the child session: " + err.Error()
		return report
	}

	// A host stop is graceful: CancelTurn rather than tearing the context down,
	// so tool results the child already recorded survive into its report. Send
	// has queued the turn by now, so a stop arriving early is not lost.
	watching := make(chan struct{})
	defer close(watching)
	go func() {
		select {
		case <-c.Done():
			_ = session.CancelTurn()
		case <-watching:
		}
	}()

	var lastError string
	for done := false; !done; {
		event, open := <-session.Events()
		if !open {
			break
		}
		// Forwarded first, so a host sees the step even for the event types
		// that do not change the report.
		c.Report(event)
		switch event.Type {
		case EventText:
			// Only prose from a numbered loop iteration is the child's own
			// report. The session also emits a canned wrap-up with no iteration
			// when a turn ends badly ("This turn was cancelled."), which would
			// bury the child's actual findings — and the parent already learns
			// that far more precisely from Status.
			if event.Iteration > 0 && strings.TrimSpace(event.Text) != "" {
				report.Text = event.Text
			}
		case EventToolResult, EventRefused:
			if len(report.Steps) < maxChildSteps && event.Tool != "" {
				report.Steps = append(report.Steps, event.Tool)
			}
		case EventError:
			lastError = event.Text
		case EventDone:
			report.Status = event.Reason
			if event.Usage != nil {
				report.Usage = *event.Usage
			}
			done = true
		}
	}
	if c.Stopping() {
		report.Status, report.StoppedByUser = StopCauseCanceled, true
	} else if ctx.Err() != nil && report.Status != StopCauseComplete {
		report.Status = StopCauseCanceled
	}
	if report.Text == "" {
		report.Text = lastError
	}
	return report
}

// stop marks the child stopping and closes Done. Idempotent: a host clicking
// twice, or a host cancel racing the parent session ending, must not panic.
func (c *Child) stop() {
	c.mu.Lock()
	c.stopping = true
	c.mu.Unlock()
	c.signalDone()
}

// signalDone closes Done without marking the child stopping. A parent-wide
// teardown uses it so the child does not report itself as user-stopped: the
// user cancelled the whole turn, not this one assignment.
func (c *Child) signalDone() {
	c.once.Do(func() { close(c.done) })
}

func (c *Child) status() ChildStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return ChildStatus{
		ID: c.id, Task: c.task, Tool: c.tool, CallID: c.callID, TurnID: c.turnID,
		StartedAt: c.startedAt, Activity: c.activity, Stopping: c.stopping,
	}
}

// activityOf renders one child event as a status line. It uses only fields
// that are already safe to show a host: never Input, which holds arguments.
func activityOf(ev Event) string {
	switch ev.Type {
	case EventToolCall:
		return "calling " + ev.Tool
	case EventToolResult:
		if ev.Summary != "" {
			return ev.Summary
		}
		return "finished " + ev.Tool
	case EventRefused:
		return "refused " + ev.Tool + " — needs " + ev.Needs
	case EventRetry:
		return fmt.Sprintf("retrying the model (attempt %d)", ev.Attempt)
	case EventCompaction:
		return "compacted its context"
	case EventError:
		return "error: " + clipLine(ev.Text)
	case EventText:
		return clipLine(ev.Text)
	}
	return ""
}

func clipLine(text string) string {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\n", " "))
	if len(text) <= 120 {
		return text
	}
	return clipUTF8(text, 117) + "..."
}

// StartChild registers a sub-agent session with the parent session, making it
// visible to the host immediately and cancellable on its own. Call it as early
// as the assignment is known — before queueing for a concurrency slot, not
// after — so a host can stop a child that has not started yet.
//
// The returned Child is detached when ctx did not come from Kit.Run inside a
// session: reporting is a no-op and Done never closes. That keeps tool code
// and its unit tests on one path.
func StartChild(ctx context.Context, task string) *Child {
	child := &Child{
		id: "child", task: task, startedAt: time.Now().UTC(),
		done: make(chan struct{}),
	}
	host, ok := ctx.Value(childHostKey{}).(*childHost)
	if !ok || host == nil {
		return child
	}
	child.tool, child.callID, child.turnID, child.iteration = host.tool, host.callID, host.turnID, host.iteration
	child.redactToolInput = host.redactToolInput
	child.emit, child.release = host.emit, host.registry.remove
	host.registry.add(child)
	child.emit(Event{
		Type: EventChildStart, Child: child.id, Tool: child.tool,
		CallID: child.callID, TurnID: child.turnID, Text: task,
		Iteration: child.iteration,
	})
	return child
}

type childHostKey struct{}

// childHost carries the correlation fields by value rather than reading them
// off the session: the session goroutine is blocked inside Kit.Run while child
// goroutines report, so nothing here may touch session state concurrently.
type childHost struct {
	registry        *childRegistry
	emit            func(Event)
	tool            string
	callID          string
	turnID          string
	iteration       int
	redactToolInput func(string, json.RawMessage) json.RawMessage
}

func withChildHost(ctx context.Context, host *childHost) context.Context {
	return context.WithValue(ctx, childHostKey{}, host)
}

// childRegistry tracks the sub-agents live on one session. It is session-scoped
// on purpose: ids are only ever meaningful to the session that emitted them, so
// no host can reach another tenant's child by guessing one.
type childRegistry struct {
	mu   sync.Mutex
	seq  int
	live map[string]*Child
}

func newChildRegistry() *childRegistry {
	return &childRegistry{live: make(map[string]*Child)}
}

func (r *childRegistry) add(child *Child) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	// Short and typeable: a host renders this id and a user types it back.
	child.id = fmt.Sprintf("child-%d", r.seq)
	r.live[child.id] = child
}

func (r *childRegistry) remove(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.live, id)
}

func (r *childRegistry) cancel(id string) error {
	r.mu.Lock()
	child, ok := r.live[id]
	r.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: %s", ErrNoSuchChild, id)
	}
	child.stop()
	return nil
}

func (r *childRegistry) statuses() []ChildStatus {
	r.mu.Lock()
	children := make([]*Child, 0, len(r.live))
	for _, child := range r.live {
		children = append(children, child)
	}
	r.mu.Unlock()

	out := make([]ChildStatus, 0, len(children))
	for _, child := range children {
		out = append(out, child.status())
	}
	// Registration order, so a client's list does not reshuffle on every poll.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].StartedAt.Before(out[j-1].StartedAt); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// releaseAll empties the registry at the end of a turn. A tool that returned
// without calling Finish would otherwise leave a child that a host can still
// see and try to stop, on a turn that is already over: the registry is empty
// between turns, and anything still waiting on the signal is woken.
func (r *childRegistry) releaseAll() {
	r.mu.Lock()
	children := make([]*Child, 0, len(r.live))
	for _, child := range r.live {
		children = append(children, child)
	}
	clear(r.live)
	r.mu.Unlock()
	for _, child := range children {
		child.signalDone()
	}
}
