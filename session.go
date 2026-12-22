package harness

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/webhookrelay/agent-server-harness/llm"
)

// Budget bounds one session. Every field is a hard stop: exhausting one ends
// the turn with an explicit StopCause, never a fabricated completion.
type Budget struct {
	// MaxIterations caps model round trips per turn.
	MaxIterations int
	// MaxTokens caps cumulative effective tokens per turn across all round
	// trips: cache reads count at one tenth, uncached prompt and output at
	// full weight (UsageTotals.EffectiveTokens). Metering raw tokens instead
	// would charge the whole resent context every round trip and cut off a
	// tool-heavy turn after a handful of cache-hit iterations.
	MaxTokens int
	// PerToolTimeout bounds a single tool call. Enforced by the LimitDuration
	// guard, which NewSession does not install for you — a host that wants it
	// adds it to the kit, so the guard chain stays the single place a call can
	// be intercepted.
	PerToolTimeout time.Duration
	// TurnTimeout bounds one user message end to end.
	TurnTimeout time.Duration
	// MaxOutputTokens caps a single model response.
	MaxOutputTokens int
	// MaxRepeats bounds consecutive identical tool calls — same tool, byte-
	// identical arguments. When the model asks for the same call the
	// MaxRepeats-th time in a row, the loop answers it with an error instead
	// of executing, because a model in a loop does not need the same result
	// a third time, it needs to be told it is looping. Zero means 3.
	MaxRepeats int
}

// DefaultBudget is a conservative starting point for an interactive session.
func DefaultBudget() Budget {
	return Budget{
		MaxIterations:   24,
		MaxTokens:       400_000,
		PerToolTimeout:  20 * time.Second,
		TurnTimeout:     5 * time.Minute,
		MaxOutputTokens: 16000,
	}
}

func (b Budget) withDefaults() Budget {
	d := DefaultBudget()
	if b.MaxIterations <= 0 {
		b.MaxIterations = d.MaxIterations
	}
	if b.MaxTokens <= 0 {
		b.MaxTokens = d.MaxTokens
	}
	if b.PerToolTimeout <= 0 {
		b.PerToolTimeout = d.PerToolTimeout
	}
	if b.TurnTimeout <= 0 {
		b.TurnTimeout = d.TurnTimeout
	}
	if b.MaxOutputTokens <= 0 {
		b.MaxOutputTokens = d.MaxOutputTokens
	}
	if b.MaxRepeats <= 0 {
		b.MaxRepeats = 3
	}
	return b
}

// Setup are the collaborators a session needs. Provider, Kit and Prompt are
// required: a session missing one is a wiring bug, and letting it degrade
// silently would hide that until production.
type Setup struct {
	Provider llm.Provider
	Kit      *Kit
	// Grant is what this session may do. Build the prompt from the same grant.
	Grant Grant
	// Askable is what the session could do with a per-call approval (an
	// AskCall guard in the kit). Tools it covers are offered to the model even
	// though the grant refuses them, so the model can ask; authorization still
	// runs against Grant, which is what makes the guard fire. Zero means no
	// asking: the model only sees what the grant permits.
	Askable Grant
	// Prompt is the system prompt. Build it with BuildPrompt.
	Prompt string
	// Logger is optional; slog.Default() is used when nil.
	Logger *slog.Logger
	// Retries bounds provider retries on transient failures. Zero means 2.
	Retries int

	// RedactToolInput removes secrets from neutral tool arguments before they
	// reach events or persisted history. The original arguments are still
	// passed to the tool exactly once. Provider-owned opaque replay stays only
	// in the live session because some providers require signed response blocks
	// to be echoed verbatim; it is stripped from checkpoints and OnTurn history.
	// A redactor that panics or returns invalid JSON fails closed to a fully
	// redacted object.
	RedactToolInput func(tool string, input json.RawMessage) json.RawMessage

	// Compact enables context compaction. Nil disables it: the harness does
	// not guess the model's window. See CompactPolicy.
	Compact *CompactPolicy

	// SessionID names the conversation in logs. Empty means one is generated;
	// a session resumed from a store should keep its stored id.
	SessionID string

	// History seeds the conversation, for a session resumed from a store.
	// Messages carry only the provider-neutral fields; provider-specific
	// extras (Anthropic thinking blocks, say) are not restored, and every
	// provider rebuilds its wire format from the neutral parts.
	History []llm.Message
	// OnTurn, when set, is called at the end of every turn with a copy of
	// the full history and the turn's outcome — the persistence seam a
	// session store hooks. It runs on the session goroutine: keep it quick,
	// and treat storage failure as the host's problem to log, not a reason
	// to interrupt the conversation.
	OnTurn func(history []llm.Message, cause StopCause, totals UsageTotals)
	// OnInference observes one provider attempt, including failures later
	// retried. It receives timing and token counts but no customer content.
	// Keep it quick; sessionstore.Recorder buffers these and writes them with
	// the completed turn rather than adding a database write to every step.
	OnInference func(InferenceTrace)
	// OnCheckpoint persists in-progress history. It is called synchronously
	// after every history transition, including before tools execute and after
	// each individual tool result. Returning an error stops the turn: continuing
	// after losing the durable record could repeat a live mutation after a
	// process restart.
	OnCheckpoint func(ctx context.Context, history []llm.Message) error
	// FinishCheck, when set, is consulted once per turn at the moment the
	// model ends the turn on its own (a reply with no tool calls) while steps
	// remain. A non-empty return is appended as a host notice (see
	// HostNoticePrefix) and the loop continues, so the model can act on what
	// the host noticed — clean up resources it created for its own testing,
	// say, or verify a claim — before the turn really ends. If the model then
	// answers with nothing at all, the notice and the empty reply are dropped
	// and the earlier reply stands. turn is a copy of the current turn's
	// messages from its opening user prompt, rebuilt from checkpointed
	// history on a resumed turn, so a host can derive what the turn did from
	// it instead of keeping in-memory state a restart would lose. It runs on
	// the session goroutine: keep it quick. A panic is treated as an empty
	// return.
	FinishCheck func(ctx context.Context, turn []llm.Message) string
	// TurnContext, when set, is consulted once when a turn starts. A
	// non-empty return is shown to the model with that turn's prompt — as a
	// host notice ahead of the user's words — on every request of the turn,
	// and is never written to history. It is for facts that go stale between
	// turns, such as the account's current inventory: a model that listed
	// resources in an earlier turn otherwise answers from that list, even
	// when told not to. Because it is not stored it does not accumulate turn
	// after turn, and the cached prefix of earlier turns is untouched. It
	// runs on the session goroutine before the first request: keep it quick
	// and bounded. A panic is treated as an empty return.
	TurnContext func(ctx context.Context) string
	// Admissions makes prompt acceptance durable before Send/Submit returns.
	// The store is session-bound by the host, so no tenant/account id comes
	// from a caller or model. Nil preserves the in-memory queue.
	Admissions PromptAdmissions
}

// Prompt is one idempotently admitted user request. Hosts should pass their
// HTTP/job request id to Submit; Send generates an id for interactive callers.
type Prompt struct {
	ID   string
	Text string
	// Attachments is non-text content the human sent with this message —
	// screenshots and diagrams. The host supplies bytes it already holds; see
	// llm.Attachment for why a URL is not accepted. Text is still required:
	// an image with no instruction is a question the agent has to guess at.
	Attachments []llm.Attachment
}

// AdmittedPrompt is returned during recovery. Resume means the process died
// after the turn started, so the loop continues from checkpointed history
// instead of appending the original user text a second time.
type AdmittedPrompt struct {
	Prompt
	Resume bool
}

type AdmissionState string

const (
	AdmissionAccepted AdmissionState = "accepted"
	AdmissionRunning  AdmissionState = "running"
	AdmissionSettled  AdmissionState = "settled"
)

// AdmissionReceipt tells a caller whether this submission created work or
// matched an existing idempotency key.
type AdmissionReceipt struct {
	ID    string
	State AdmissionState
	New   bool
}

// PromptAdmissions is a host-constructed, session-bound durable inbox.
// Implementations must make Admit idempotent by Prompt.ID and reject reuse
// with different text.
type PromptAdmissions interface {
	Admit(context.Context, Prompt) (AdmissionReceipt, error)
	Recover(context.Context) ([]AdmittedPrompt, error)
	Start(context.Context, string) error
	Settle(context.Context, string, StopCause) error
}

var (
	ErrNoProvider    = errors.New("harness: Setup.Provider is required")
	ErrNoKit         = errors.New("harness: Setup.Kit is required")
	ErrNoPrompt      = errors.New("harness: Setup.Prompt is required")
	ErrSessionEnd    = errors.New("harness: session closed")
	ErrNoActiveTurn  = errors.New("harness: no turn is active")
	ErrEmptySteer    = errors.New("harness: steering instruction is empty")
	ErrEmptyPromptID = errors.New("harness: prompt id is empty")
	ErrEmptyMessage  = errors.New("harness: prompt text is empty")
	ErrResumeHistory = errors.New("harness: a running admitted prompt requires resumed history")
)

// Session is one conversation, running as a goroutine in the host process.
// Send a message, range over Events until EventDone, repeat. The message
// history is retained across turns.
type Session struct {
	ctx    context.Context
	cancel context.CancelFunc

	setup  Setup
	budget Budget
	log    *slog.Logger

	in     chan AdmittedPrompt
	out    chan Event
	closed sync.Once

	activeMu     sync.Mutex
	activeCancel context.CancelFunc
	queued       int
	cancelQueued int

	// grantMu protects grant so Session.Grant and Session.Widen are race-free
	// and never deadlock when Widen is invoked synchronously inside an AskCall
	// guard. history is owned solely by the run goroutine.
	grantMu sync.RWMutex
	grant   Grant
	history []llm.Message
	repeats repeatTracker
	// turnContext is the host's TurnContext for the current turn ("" when
	// none); shown with the prompt, never stored.
	turnContext string
	// turnStart indexes the current turn's opening user message; compaction
	// uses it to recognize balanced intra-turn cuts. lastUsage is the previous
	// inference's usage — the freshest measure of how full the context is.
	turnStart int
	lastUsage llm.Usage

	requestSeq       int64
	currentTurnID    string
	currentIteration int
	currentRequestID string
	lastInferenceAt  time.Time
	lastProvider     string
	lastPrefix       string
	cacheBaselines   map[string]cacheBaseline
	sendSeq          atomic.Uint64

	// children tracks sub-agent sessions running inside the current tool call.
	// It is session-scoped so a child id is only ever meaningful to the client
	// watching this conversation.
	children *childRegistry
}

type cacheBaseline struct {
	tokens int
}

// NewSession starts a session goroutine. The caller must Close it.
func NewSession(ctx context.Context, setup Setup, budget Budget) (*Session, error) {
	switch {
	case setup.Provider == nil:
		return nil, ErrNoProvider
	case setup.Kit == nil:
		return nil, ErrNoKit
	case setup.Prompt == "":
		return nil, ErrNoPrompt
	}
	if setup.Logger == nil {
		setup.Logger = slog.Default()
	}
	if setup.Retries <= 0 {
		setup.Retries = 2
	}
	if setup.SessionID == "" {
		setup.SessionID = fmt.Sprintf("ses-%d", time.Now().UnixNano())
	}
	info := llm.Info(setup.Provider)
	if info.ContextTokens > 0 {
		if setup.Compact == nil {
			setup.Compact = &CompactPolicy{ContextTokens: info.ContextTokens}
		} else if setup.Compact.ContextTokens == 0 {
			copy := *setup.Compact
			copy.ContextTokens = info.ContextTokens
			setup.Compact = &copy
		}
	}

	var recovered []AdmittedPrompt
	if setup.Admissions != nil {
		var err error
		recovered, err = setup.Admissions.Recover(ctx)
		if err != nil {
			return nil, fmt.Errorf("harness: recovering admitted prompts: %w", err)
		}
		for _, prompt := range recovered {
			if prompt.Resume && len(setup.History) == 0 {
				return nil, ErrResumeHistory
			}
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	queueSize := max(16, len(recovered))
	resolvedBudget := budget.withDefaults()
	if info.MaxOutputTokens > 0 && resolvedBudget.MaxOutputTokens > info.MaxOutputTokens {
		resolvedBudget.MaxOutputTokens = info.MaxOutputTokens
	}
	s := &Session{
		ctx:    ctx,
		cancel: cancel,
		setup:  setup,
		budget: resolvedBudget,
		grant:  setup.Grant,
		log: setup.Logger.With("session_id", setup.SessionID,
			"grant", setup.Grant.Label(), "provider", setup.Provider.Name()),
		in:             make(chan AdmittedPrompt, queueSize),
		out:            make(chan Event, 32),
		cacheBaselines: make(map[string]cacheBaseline),
		children:       newChildRegistry(),
		// The seed is copied so a caller reusing its slice cannot mutate a
		// running conversation.
		history: append([]llm.Message(nil), setup.History...),
	}
	// A resumed transcript may predate the host's redaction policy. Sanitize it
	// before the first checkpoint or provider request so legacy tool arguments
	// cannot be disclosed again. Provider-specific replay blocks are never
	// required across sessions and may contain the original arguments.
	s.history = s.persistenceHistory(s.history)
	for _, prompt := range recovered {
		s.in <- prompt
		s.queued++
	}
	go s.run()
	return s, nil
}

// Widen adds a scope to the session's grant for the rest of the conversation.
//
// This is the approval seam. When the agent is refused, the refusal event
// carries exactly the access it lacked; a host can show the user a specific
// question ("allow this agent to change routing?") and call Widen on yes. The
// next turn sees the widened grant, including in the tool list the model is
// shown, so the agent stops planning around a limit that no longer applies.
//
// For a decision that should apply to one call only, install the AskFirst guard
// on the kit instead.
func (s *Session) Widen(scope Scope) error {
	if err := scope.valid(); err != nil {
		return err
	}
	if s.ctx.Err() != nil {
		return ErrSessionEnd
	}
	s.grantMu.Lock()
	s.grant = s.grant.Plus(scope)
	updated := s.grant
	s.grantMu.Unlock()
	s.log.Info("grant widened", "scope", scope.String(), "grant", updated.String())
	return nil
}

// Grant reports a snapshot of the session's current grant. Safe for concurrent
// use from any goroutine.
func (s *Session) Grant() Grant {
	s.grantMu.RLock()
	defer s.grantMu.RUnlock()
	return s.grant
}

// Send queues a user message. A small bounded queue lets a UI submit a follow-up
// while the current turn is wrapping up; it blocks only when that queue is full.
func (s *Session) Send(text string) error { return s.SendWith(text) }

// SendWith queues a user message carrying attachments. It is Send for a client
// that lets someone paste a screenshot; Submit is the durable equivalent for a
// host that has its own request id.
func (s *Session) SendWith(text string, attachments ...llm.Attachment) error {
	id := fmt.Sprintf("%s/prompt-%d-%d", s.setup.SessionID, time.Now().UnixNano(), s.sendSeq.Add(1))
	_, err := s.Submit(Prompt{ID: id, Text: text, Attachments: attachments})
	return err
}

// Submit durably admits an idempotent prompt before queueing it. Reusing an
// id with the same text returns the existing state and does not queue a second
// turn; reusing it with different text is a storage error.
func (s *Session) Submit(prompt Prompt) (AdmissionReceipt, error) {
	if strings.TrimSpace(prompt.ID) == "" {
		return AdmissionReceipt{}, ErrEmptyPromptID
	}
	if strings.TrimSpace(prompt.Text) == "" {
		return AdmissionReceipt{}, ErrEmptyMessage
	}
	// Rejected here rather than at inference: a prompt that cannot be sent must
	// not be durably admitted, or recovery replays it into the same failure.
	if err := llm.ValidateAttachments(llm.RoleUser, prompt.Attachments); err != nil {
		return AdmissionReceipt{}, err
	}
	receipt := AdmissionReceipt{ID: prompt.ID, State: AdmissionAccepted, New: true}
	if s.setup.Admissions != nil {
		var err error
		receipt, err = s.setup.Admissions.Admit(context.WithoutCancel(s.ctx), prompt)
		if err != nil {
			return AdmissionReceipt{}, err
		}
		if !receipt.New {
			return receipt, nil
		}
	}
	s.activeMu.Lock()
	s.queued++
	s.activeMu.Unlock()
	select {
	case s.in <- AdmittedPrompt{Prompt: prompt}:
		return receipt, nil
	case <-s.ctx.Done():
		s.activeMu.Lock()
		s.queued--
		s.activeMu.Unlock()
		return AdmissionReceipt{}, ErrSessionEnd
	}
}

// CancelTurn interrupts the active user turn without ending the conversation.
// Completed tool results remain in history and are checkpointed; calls that
// had not started are answered as unrun so the next provider request is valid.
func (s *Session) CancelTurn() error {
	s.activeMu.Lock()
	cancel := s.activeCancel
	if cancel == nil && s.queued > 0 {
		s.cancelQueued++
		s.activeMu.Unlock()
		return nil
	}
	s.activeMu.Unlock()
	if cancel == nil {
		return ErrNoActiveTurn
	}
	cancel()
	return nil
}

// Children lists the sub-agent sessions running inside the current tool call.
// It is the snapshot a client renders, and safe to call from any goroutine
// while the turn is running — which is the only time it is non-empty.
func (s *Session) Children() []ChildStatus { return s.children.statuses() }

// CancelChild stops one sub-agent without ending the parent turn. This is the
// per-child kill switch a client wires to a stop button next to each child it
// is rendering; CancelTurn remains the way to stop everything at once.
//
// The stop is graceful and asynchronous. The child is asked to unwind, keeps
// the work it already finished, and returns a partial report that names itself
// as user-stopped, so the parent agent can decide whether to continue with the
// remaining evidence or come back to the user. Returning nil means the request
// was delivered, not that the child has finished.
func (s *Session) CancelChild(id string) error { return s.children.cancel(id) }

// Steer interrupts the active turn, if any, and queues the human's replacement
// instruction as the next turn. It is the atomic form of CancelTurn followed
// by Send: the instruction cannot be lost in the gap between the two calls.
func (s *Session) Steer(text string) error {
	if strings.TrimSpace(text) == "" {
		return ErrEmptySteer
	}
	s.activeMu.Lock()
	cancel := s.activeCancel
	if cancel != nil {
		cancel()
	} else if s.queued > 0 {
		s.cancelQueued++
	}
	s.activeMu.Unlock()
	return s.Send(text)
}

// Events is the output stream. It is closed when the session ends.
func (s *Session) Events() <-chan Event { return s.out }

// Close ends the session and releases its goroutine. Safe to call repeatedly.
func (s *Session) Close() {
	s.closed.Do(func() { s.cancel() })
}

// run owns the session goroutine. The recover is not defensive decoration: a
// panic in a session must not take down the backend process it is embedded in.
func (s *Session) run() {
	defer close(s.out)
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("session panicked", "panic", r)
			s.emit(Event{Type: EventError, Text: "the agent crashed and the turn was abandoned"})
		}
	}()

	s.log.Info("session started")
	defer s.log.Info("session ended")

	for {
		select {
		case <-s.ctx.Done():
			return
		case prompt, ok := <-s.in:
			if !ok {
				return
			}
			s.turn(prompt)
		}
	}
}

// turn drives one user message to completion.
func (s *Session) turn(admitted AdmittedPrompt) {
	s.currentTurnID = admitted.ID
	s.currentIteration = 0
	s.currentRequestID = ""
	defer func() {
		s.currentTurnID = ""
		s.currentIteration = 0
		s.currentRequestID = ""
	}()
	if s.setup.Admissions != nil {
		if err := s.setup.Admissions.Start(context.WithoutCancel(s.ctx), admitted.ID); err != nil {
			s.activeMu.Lock()
			s.queued--
			s.activeMu.Unlock()
			s.persistenceError(err)
			totals := UsageTotals{}
			s.emit(Event{Type: EventDone, Reason: StopCauseStoreFail, Usage: &totals})
			return
		}
	}
	ctx, cancel := context.WithTimeout(s.ctx, s.budget.TurnTimeout)
	s.activeMu.Lock()
	s.queued--
	s.activeCancel = cancel
	if s.cancelQueued > 0 {
		s.cancelQueued--
		cancel()
	}
	s.activeMu.Unlock()
	defer func() {
		cancel()
		// The registry is empty between turns. Releasing without marking a child
		// stopping keeps the distinction the agent reads: the turn ended, the
		// user did not single this assignment out.
		s.children.releaseAll()
		s.activeMu.Lock()
		s.activeCancel = nil
		s.activeMu.Unlock()
	}()

	s.turnStart = len(s.history)
	if admitted.Resume {
		s.turnStart = lastUserMessage(s.history)
	} else {
		s.history = append(s.history, llm.Message{
			Role: llm.RoleUser, Text: admitted.Text, Attachments: admitted.Attachments,
		})
	}
	s.repeats = repeatTracker{}
	s.turnContext = s.turnContextText(ctx)
	defer func() { s.turnContext = "" }()

	totals := UsageTotals{}
	cause, wrapped := StopCauseStoreFail, false
	if err := s.checkpoint(s.history); err != nil {
		s.persistenceError(err)
	} else {
		cause, wrapped = s.loop(ctx, &totals)
	}
	if cause == StopCauseCanceled {
		s.history = append(s.history, llm.Message{
			Role: llm.RoleAssistant,
			Text: "The user interrupted this turn. Tool results already recorded above " +
				"are complete; calls marked unrun did not execute.",
		})
		if err := s.checkpoint(s.history); err != nil {
			s.persistenceError(err)
			cause = StopCauseStoreFail
		}
	}

	// When the model already delivered its own wrap-up on the final step,
	// the canned explanation would just contradict it.
	if msg := cause.explain(); msg != "" && !wrapped {
		s.emit(Event{Type: EventText, Text: msg})
	}
	if s.setup.OnTurn != nil {
		s.setup.OnTurn(s.persistenceHistory(s.history), cause, totals)
	}
	if s.setup.Admissions != nil {
		if err := s.setup.Admissions.Settle(context.WithoutCancel(s.ctx), admitted.ID, cause); err != nil {
			s.persistenceError(err)
			cause = StopCauseStoreFail
		}
	}
	s.emit(Event{Type: EventDone, Reason: cause, Usage: &totals})
}

func lastUserMessage(history []llm.Message) int {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == llm.RoleUser && history[i].Text != "" && !IsHostNotice(history[i]) {
			return i
		}
	}
	return 0
}

// HostNoticePrefix starts every message the harness appends on the host's
// behalf in the user role (a FinishCheck notice, the final-step notice). The
// model reads it as the host speaking, not the user; a host rendering stored
// history should hide such messages from the user's transcript, and resume
// never mistakes one for the user's prompt (see IsHostNotice).
const HostNoticePrefix = "[Host notice, not written by the user] "

// IsHostNotice reports whether m is a harness-appended host notice rather
// than something the user wrote.
func IsHostNotice(m llm.Message) bool {
	return m.Role == llm.RoleUser && len(m.ToolResults) == 0 && strings.HasPrefix(m.Text, HostNoticePrefix)
}

// turnContextText runs the host's TurnContext, containing a panic.
func (s *Session) turnContextText(ctx context.Context) (text string) {
	if s.setup.TurnContext == nil {
		return ""
	}
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("turn context panicked", "panic", r)
			text = ""
		}
	}()
	return strings.TrimSpace(s.setup.TurnContext(ctx))
}

// withTurnContext returns the messages a request sends: history, with the
// turn's context ahead of the current prompt in a copy of that message. The
// stored history is never changed.
func (s *Session) withTurnContext(history []llm.Message) []llm.Message {
	if s.turnContext == "" {
		return history
	}
	i := lastUserMessage(history)
	if i >= len(history) || history[i].Role != llm.RoleUser || history[i].Text == "" || IsHostNotice(history[i]) {
		return history
	}
	out := make([]llm.Message, len(history))
	copy(out, history)
	m := out[i]
	m.Text = HostNoticePrefix + s.turnContext + "\n\n[The user's message follows.]\n" + m.Text
	out[i] = m
	return out
}

// finishCheck runs the host's FinishCheck, containing a panic.
func (s *Session) finishCheck(ctx context.Context) (notice string) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("finish check panicked", "panic", r)
			notice = ""
		}
	}()
	start := min(max(s.turnStart, 0), len(s.history))
	turn := s.persistenceHistory(s.history[start:])
	return strings.TrimSpace(s.setup.FinishCheck(ctx, turn))
}

// stepLimitNotice is what the model reads on its final budgeted step. Tools
// are withheld on that step, so the turn ends with the model's own honest
// summary instead of a mid-plan cliff.
const stepLimitNotice = HostNoticePrefix + "You have reached the final step for this turn; tools are no " +
	"longer available. Summarize what you accomplished, what remains unfinished, and " +
	"what the user should do next. Be honest about incomplete work."

// loop is the inner agent loop: infer, dispatch tools, append results, repeat.
// The second return reports whether the model delivered its own wrap-up after
// exhausting the step budget.
func (s *Session) loop(ctx context.Context, totals *UsageTotals) (StopCause, bool) {
	recoveredOverflow := false
	// finishChecked limits FinishCheck to once per turn; noticeAt indexes the
	// notice it appended, or -1.
	finishChecked, noticeAt := false, -1

	for iteration := 1; ; iteration++ {
		s.currentIteration = iteration
		if iteration > s.budget.MaxIterations {
			s.log.Warn("iteration budget exhausted", "max", s.budget.MaxIterations)
			return StopCauseMaxIter, false
		}
		if spent := totals.EffectiveTokens(); spent >= s.budget.MaxTokens {
			s.log.Warn("token budget exhausted", "max", s.budget.MaxTokens,
				"spent", spent, "raw", totals.InputTokens+totals.OutputTokens)
			return StopCauseTokenBudget, false
		}
		totals.Iterations = iteration
		if err := s.maybeCompact(ctx, totals); err != nil {
			s.persistenceError(err)
			return StopCauseStoreFail, false
		}

		// Re-read the current grant each iteration so mid-turn Widen calls
		// (e.g. Approve & Remember) take effect immediately. For an unchanged
		// grant, Available produces the exact same sorted list and cache key.
		tools := toolDefs(s.setup.Kit.Available(s.Grant().Plus(s.setup.Askable.Scopes()...)))

		// The last budgeted step is the wrap-up: no tools, an explicit notice,
		// and whatever the model says stands as its honest account of the turn.
		finale := iteration == s.budget.MaxIterations && iteration > 1
		callTools := tools
		reqMessages := s.history
		if finale {
			s.log.Info("final step; asking the model to wrap up")
			// Pass the wrap-up notice in the request without mutating s.history
			// until inference succeeds, so a failed or overflowed finale never
			// leaves a dangling synthetic user message in history.
			reqMessages = append(append([]llm.Message(nil), s.history...), llm.Message{Role: llm.RoleUser, Text: stepLimitNotice})
			callTools = nil
		}

		resp, err := s.inferWith(ctx, llm.Request{
			System:    s.setup.Prompt,
			Messages:  s.withTurnContext(reqMessages),
			Tools:     callTools,
			MaxTokens: s.budget.MaxOutputTokens,
		}, "agent", func(delta string) {
			s.emit(Event{Type: EventTextDelta, Text: delta, Iteration: iteration})
		}, totals)
		if err != nil {
			// One overflow may be recovered by compaction; a second means the
			// conversation cannot be made to fit, and retrying would only
			// overflow a third time.
			if llm.IsContextOverflow(err) && s.setup.Compact != nil && !recoveredOverflow {
				recoveredOverflow = true
				if cErr := s.compact(ctx, totals); cErr == nil {
					// Compaction recovered the failed step; retry the same
					// iteration rather than burning one step of MaxIterations.
					iteration--
					continue
				}
				s.log.Warn("could not compact after overflow")
			}
			return s.classifyLoopError(ctx, err), false
		}

		totals.InputTokens += resp.Usage.InputTokens
		totals.OutputTokens += resp.Usage.OutputTokens
		totals.CacheRead += resp.Usage.CacheRead
		totals.CacheWrite += resp.Usage.CacheWrite
		s.lastUsage = resp.Usage

		if finale {
			s.history = append(s.history, llm.Message{Role: llm.RoleUser, Text: stepLimitNotice})
		}
		s.history = append(s.history, s.visibleMessage(resp.Message))
		if err := s.checkpoint(s.history); err != nil {
			s.persistenceError(err)
			return StopCauseStoreFail, false
		}

		if resp.Message.Text != "" {
			s.emit(Event{Type: EventText, Text: resp.Message.Text, Iteration: iteration})
		}

		if resp.StopReason == llm.StopRefusal {
			if resp.Refusal != "" {
				s.emit(Event{Type: EventError, Text: resp.Refusal, Iteration: iteration})
			}
			return StopCauseRefusal, false
		}

		// The wrap-up ends the turn whatever the model produced. A tool call
		// here (some models emit one even with no tools advertised) is never
		// executed, but must be answered so a resumed history replays cleanly.
		if finale {
			if len(resp.Message.ToolCalls) > 0 {
				s.history = append(s.history, unrunResults(resp.Message.ToolCalls,
					"This call was not run: the turn's step limit was reached."))
				if err := s.checkpoint(s.history); err != nil {
					s.persistenceError(err)
					return StopCauseStoreFail, false
				}
			}
			return StopCauseMaxIter, resp.Message.Text != ""
		}

		// A turn cut off at max_tokens may carry a truncated tool call: the
		// arguments JSON can be syntactically complete but semantically short.
		// Executing it would act on arguments the model never finished choosing,
		// so every call in the turn is failed back instead.
		if resp.StopReason == llm.StopMaxTokens && len(resp.Message.ToolCalls) > 0 {
			s.log.Warn("turn truncated with pending tool calls", "calls", len(resp.Message.ToolCalls))
			s.history = append(s.history, truncatedResults(resp.Message.ToolCalls))
			if err := s.checkpoint(s.history); err != nil {
				s.persistenceError(err)
				return StopCauseStoreFail, false
			}
			continue
		}

		if len(resp.Message.ToolCalls) == 0 {
			if noticeAt >= 0 && noticeAt == len(s.history)-2 && strings.TrimSpace(resp.Message.Text) == "" {
				// Nothing to add after the notice: the earlier reply stands, and
				// an empty assistant message would only trouble a replay.
				s.history = s.history[:noticeAt]
				if err := s.checkpoint(s.history); err != nil {
					s.persistenceError(err)
					return StopCauseStoreFail, false
				}
				return StopCauseComplete, false
			}
			// The notice needs a step with tools after it; the last budgeted
			// step has none, so a check there could only be talked about.
			if !finishChecked && s.setup.FinishCheck != nil && iteration+1 < s.budget.MaxIterations {
				finishChecked = true
				if notice := s.finishCheck(ctx); notice != "" {
					s.log.Info("host finish check continued the turn")
					noticeAt = len(s.history)
					s.history = append(s.history, llm.Message{Role: llm.RoleUser, Text: HostNoticePrefix + notice})
					if err := s.checkpoint(s.history); err != nil {
						s.persistenceError(err)
						return StopCauseStoreFail, false
					}
					continue
				}
			}
			return StopCauseComplete, false
		}

		results, stopped := s.runCalls(ctx, resp.Message.ToolCalls, iteration, totals)
		// All results for one assistant turn go back in a single user message.
		s.history = append(s.history, llm.Message{Role: llm.RoleUser, ToolResults: results})
		if err := s.checkpoint(s.history); err != nil {
			s.persistenceError(err)
			return StopCauseStoreFail, false
		}
		if stopped != "" {
			return stopped, false
		}

		s.emit(Event{Type: EventUsage, Iteration: iteration, Usage: copyTotals(totals)})
	}
}

// repeatTracker spots a doom loop: the same tool called with byte-identical
// arguments again and again. Consecutive on purpose — alternating between two
// calls is exploration, hammering one is a stuck model.
type repeatTracker struct {
	tool  string
	args  string
	count int
}

func (r *repeatTracker) observe(call llm.ToolCall) int {
	args := string(call.Input)
	if call.Name == r.tool && args == r.args {
		r.count++
	} else {
		r.tool, r.args, r.count = call.Name, args, 1
	}
	return r.count
}

// runCalls executes a turn's tool calls one at a time.
//
// Sequential is deliberate. A scope is declared per tool, not per call, so the
// kit cannot tell a harmless call from a destructive one of the same tool — and
// two concurrent writes to the same bucket are precisely the race it could not
// prevent. Parallelism here would buy latency and cost correctness.
func (s *Session) runCalls(ctx context.Context, calls []llm.ToolCall, iteration int, totals *UsageTotals) ([]llm.ToolResult, StopCause) {
	results := make([]llm.ToolResult, 0, len(calls))
	for i, call := range calls {
		if ctx.Err() != nil {
			cause := s.classifyLoopError(ctx, ctx.Err())
			results = append(results, stoppedResults(calls[i:], cause)...)
			return results, cause
		}
		totals.ToolCalls++

		s.emit(Event{
			Type: EventToolCall, Tool: call.Name, Input: s.visibleToolInput(call), Iteration: iteration,
			CallID: call.ID,
		})

		// The doom-loop check bypasses the kit deliberately: the call is not
		// executed, so guards must not see it as one.
		if s.repeats.observe(call) >= s.budget.MaxRepeats {
			out := Problem(
				"You have now asked for %s with identical arguments %d times in a row. "+
					"The result will not change. Step back: re-read the earlier result, try "+
					"different arguments or a different tool, or tell the user what you are "+
					"stuck on.", call.Name, s.repeats.count).
				As("blocked a repeated %s call", call.Name)
			s.log.Warn("doom loop interrupted", "tool", call.Name, "repeats", s.repeats.count)
			s.emit(Event{
				Type: EventToolResult, Tool: call.Name, Summary: out.summary(),
				IsError: true, Iteration: iteration, CallID: call.ID,
			})
			results = append(results, llm.ToolResult{
				CallID: call.ID, Content: out.Body, IsError: true,
			})
			if err := s.checkpointWithResults(results); err != nil {
				s.persistenceError(err)
				results = append(results, stoppedResults(calls[i+1:], StopCauseStoreFail)...)
				return results, StopCauseStoreFail
			}
			continue
		}

		callCtx := withChildHost(ctx, &childHost{
			registry: s.children, emit: s.emit, tool: call.Name,
			callID: call.ID, turnID: s.currentTurnID, iteration: iteration,
			redactToolInput: s.setup.RedactToolInput,
		})
		out := s.setup.Kit.Run(callCtx, Call{
			Tool: call.Name, Args: call.Input, Grant: s.Grant(),
			CallID: call.ID, TurnID: s.currentTurnID, RequestID: s.currentRequestID, Iteration: iteration,
		})

		ev := Event{
			Type: EventToolResult, Tool: call.Name, Summary: out.summary(),
			IsError: out.Failed, Iteration: iteration, CallID: call.ID,
		}
		if out.Refused {
			// A refusal is not a tool error. The host needs to distinguish them
			// to offer the user a precise approval, so it gets its own event
			// carrying exactly the access that was lacking.
			ev.Type = EventRefused
			ev.Needs = out.Missing.String()
		}
		s.emit(ev)

		results = append(results, llm.ToolResult{
			CallID: call.ID, Content: out.Body, IsError: out.Failed,
		})
		if err := s.checkpointWithResults(results); err != nil {
			s.persistenceError(err)
			results = append(results, stoppedResults(calls[i+1:], StopCauseStoreFail)...)
			return results, StopCauseStoreFail
		}
		if ctx.Err() != nil {
			cause := s.classifyLoopError(ctx, ctx.Err())
			results = append(results, stoppedResults(calls[i+1:], cause)...)
			return results, cause
		}
	}
	return results, ""
}

func (s *Session) visibleMessage(message llm.Message) llm.Message {
	if len(message.ToolCalls) == 0 {
		return message
	}
	message.ToolCalls = append([]llm.ToolCall(nil), message.ToolCalls...)
	for i := range message.ToolCalls {
		message.ToolCalls[i].Input = s.visibleToolInput(message.ToolCalls[i])
	}
	return message
}

// persistenceHistory redacts every neutral tool call and removes live provider
// replay blocks before history reaches a host callback. Reapplying the host's
// policy is deliberate: seeded history may have been stored by an older
// process before redaction was configured. Opaque blocks can also contain an
// original copy of tool arguments and are only valid inside the live session
// that received them.
func (s *Session) persistenceHistory(history []llm.Message) []llm.Message {
	visible := append([]llm.Message(nil), history...)
	if s.setup.RedactToolInput == nil {
		return visible
	}
	for i := range visible {
		visible[i] = s.visibleMessage(visible[i])
		visible[i].Opaque = nil
	}
	return visible
}

func (s *Session) visibleToolInput(call llm.ToolCall) (visible json.RawMessage) {
	if s.setup.RedactToolInput == nil {
		return append(json.RawMessage(nil), call.Input...)
	}
	visible = json.RawMessage(`{"redacted":true}`)
	defer func() {
		if recover() != nil || !json.Valid(visible) {
			visible = json.RawMessage(`{"redacted":true}`)
		}
		visible = append(json.RawMessage(nil), visible...)
	}()
	visible = s.setup.RedactToolInput(call.Name, append(json.RawMessage(nil), call.Input...))
	return visible
}

func stoppedResults(calls []llm.ToolCall, cause StopCause) []llm.ToolResult {
	reason := "This call was not run because the turn stopped."
	switch cause {
	case StopCauseCanceled:
		reason = "This call was not run because the user interrupted the turn."
	case StopCauseDeadline:
		reason = "This call was not run because the turn's time limit was reached."
	case StopCauseStoreFail:
		reason = "This call was not run because the session checkpoint could not be saved."
	}
	results := make([]llm.ToolResult, 0, len(calls))
	for _, call := range calls {
		results = append(results, llm.ToolResult{
			CallID:  call.ID,
			Content: reason,
			IsError: true,
		})
	}
	return results
}

// checkpointWithResults persists a valid partial batch without mutating the
// live history. A crash after the first of several calls therefore resumes
// with that result and explicit repairs only for calls that never finished.
func (s *Session) checkpointWithResults(results []llm.ToolResult) error {
	history := append([]llm.Message(nil), s.history...)
	history = append(history, llm.Message{
		Role: llm.RoleUser, ToolResults: append([]llm.ToolResult(nil), results...),
	})
	return s.checkpoint(history)
}

func (s *Session) checkpoint(history []llm.Message) error {
	if s.setup.OnCheckpoint == nil {
		return nil
	}
	return s.setup.OnCheckpoint(context.WithoutCancel(s.ctx), s.persistenceHistory(history))
}

func (s *Session) persistenceError(err error) {
	s.log.Error("persisting session checkpoint", "err", err)
	s.emit(Event{Type: EventError, Text: "I could not save the session checkpoint: " + err.Error()})
}

// maxRetryDelay caps a server-requested Retry-After; anything longer and the
// turn should fail visibly rather than hang in silence.
const maxRetryDelay = 30 * time.Second

// infer calls the provider without streaming — the compaction summarizer's
// path, and any other internal call whose text nobody watches live.
func (s *Session) infer(ctx context.Context, req llm.Request, totals *UsageTotals) (*llm.Response, error) {
	return s.inferWith(ctx, req, "compaction", nil, totals)
}

// inferWith calls the provider, retrying failures the provider marked
// transient. A server-requested Retry-After beats the exponential guess, and
// every retry is an event: a host showing a spinner needs to know the turn is
// waiting on the provider, not stuck. When the provider can stream and a
// delta consumer is given, text arrives as it generates.
func (s *Session) inferWith(ctx context.Context, req llm.Request, kind string, onDelta func(string), totals *UsageTotals) (*llm.Response, error) {
	if req.CacheKey == "" {
		req.CacheKey = promptCacheKey(req.System, req.Tools)
	}
	s.requestSeq++
	requestID := fmt.Sprintf("%s/request-%d", s.currentTurnID, s.requestSeq)
	s.currentRequestID = requestID
	streamer, canStream := s.setup.Provider.(llm.Streamer)
	var lastErr error
	for attempt := 0; attempt <= s.setup.Retries; attempt++ {
		if attempt > 0 {
			delay := time.Duration(1<<(attempt-1)) * time.Second
			if after, ok := llm.RetryDelay(lastErr); ok {
				delay = min(after, maxRetryDelay)
			}
			s.log.Warn("retrying inference", "attempt", attempt, "delay", delay, "err", lastErr)
			s.emit(Event{Type: EventRetry, Attempt: attempt, Text: lastErr.Error(), RequestID: requestID})
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		var resp *llm.Response
		var err error
		started := time.Now()
		if canStream && onDelta != nil {
			resp, err = streamer.InferStream(ctx, req, onDelta)
		} else {
			resp, err = s.setup.Provider.Infer(ctx, req)
		}
		trace := InferenceTrace{
			At: started.UTC(), Provider: s.setup.Provider.Name(), Attempt: attempt + 1,
			Failed: err != nil, Latency: time.Since(started),
			TurnID: s.currentTurnID, RequestID: requestID,
			Iteration: s.currentIteration, Kind: kind, PrefixHash: req.CacheKey,
		}
		if resp != nil {
			trace.StopReason = resp.StopReason
			trace.Usage = resp.Usage
			trace.HasTTFT = resp.Timing.HasTTFT
			trace.TTFT = resp.Timing.TTFT
			if trace.TTFT > trace.Latency {
				trace.TTFT = trace.Latency
			}
		}
		s.attributeCache(&trace)
		s.recordInference(trace, totals)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !llm.IsRetryable(err) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("inference failed after %d attempts: %w", s.setup.Retries+1, lastErr)
}

const cacheAttributionNoise = 1024

func (s *Session) attributeCache(trace *InferenceTrace) {
	if trace.Failed {
		return
	}
	if !s.lastInferenceAt.IsZero() {
		trace.IdleSincePrevious = trace.At.Sub(s.lastInferenceAt)
	}
	trace.ProviderChanged = s.lastProvider != "" && s.lastProvider != trace.Provider
	trace.PrefixChanged = s.lastPrefix != "" && s.lastPrefix != trace.PrefixHash

	key := trace.Provider + "\x00" + trace.PrefixHash
	current := contextEstimate(trace.Usage)
	previous, found := s.cacheBaselines[key]
	switch {
	case !found && len(s.cacheBaselines) == 0:
		trace.CacheMissReason = "cold_start"
	case !found:
		trace.CacheMissReason = "new_prefix"
	default:
		trace.ExpectedCacheTokens = min(previous.tokens, current)
		read := min(trace.Usage.CacheRead, trace.ExpectedCacheTokens)
		trace.CacheMissTokens = max(0, trace.ExpectedCacheTokens-read)
		if trace.CacheMissTokens <= cacheAttributionNoise {
			trace.CacheMissReason = "cache_hit"
		} else {
			trace.CacheMissReason = "cache_miss"
		}
		trace.CacheMissCostUSD = estimatedCacheMissCost(trace.CacheMissTokens, trace.Usage, llm.Info(s.setup.Provider).Pricing)
	}
	s.cacheBaselines[key] = cacheBaseline{tokens: current}
	s.lastInferenceAt = trace.At
	s.lastProvider = trace.Provider
	s.lastPrefix = trace.PrefixHash
}

func estimatedCacheMissCost(tokens int, usage llm.Usage, pricing *llm.Pricing) float64 {
	if tokens <= 0 || pricing == nil {
		return 0
	}
	paid := pricing.InputPerMillion
	if usage.CacheWrite > 0 && pricing.CacheWritePerMillion > 0 {
		paid = pricing.CacheWritePerMillion
	}
	delta := max(0.0, paid-pricing.CacheReadPerMillion)
	return float64(tokens) * delta / 1_000_000
}

// promptCacheKey groups requests by the exact stable prefix the harness owns:
// system instructions and tool definitions. Conversation IDs fragment that
// group across otherwise identical sessions; user content is still matched by
// the provider's exact-prefix cache and is never included in this identifier.
func promptCacheKey(system string, tools []llm.ToolDef) string {
	h := sha256.New()
	write := func(value string) {
		fmt.Fprintf(h, "%d:", len(value))
		_, _ = h.Write([]byte(value))
	}
	write(system)
	for _, tool := range tools {
		write(tool.Name)
		write(tool.Description)
		write(string(tool.Schema))
	}
	sum := h.Sum(nil)
	return fmt.Sprintf("harness-%x", sum[:16])
}

func (s *Session) recordInference(trace InferenceTrace, totals *UsageTotals) {
	if totals != nil {
		totals.ModelCalls++
		totals.ModelLatencyMs += trace.Latency.Milliseconds()
		if trace.Failed {
			totals.ModelFailures++
		}
		if trace.HasTTFT {
			totals.TTFTSamples++
			totals.TTFTTotalMs += trace.TTFT.Milliseconds()
			totals.GenerationMs += trace.GenerationDuration().Milliseconds()
			totals.TimedOutputTokens += trace.Usage.OutputTokens
		}
		totals.ExpectedCacheTokens += trace.ExpectedCacheTokens
		totals.CacheMissTokens += trace.CacheMissTokens
		totals.CacheMissCostUSD += trace.CacheMissCostUSD
	}
	if s.setup.OnInference != nil {
		s.setup.OnInference(trace)
	}
}

func (s *Session) classifyLoopError(ctx context.Context, err error) StopCause {
	switch {
	case errors.Is(err, context.Canceled):
		return StopCauseCanceled
	case errors.Is(err, context.DeadlineExceeded):
		if ctx.Err() != nil {
			return StopCauseDeadline
		}
		return StopCauseProviderFail
	case llm.IsContextOverflow(err):
		s.log.Warn("context overflow", "err", err)
		return StopCauseOverflow
	default:
		s.log.Error("inference failed", "err", err)
		s.emit(Event{Type: EventError, Text: "the model backend failed: " + err.Error()})
		return StopCauseProviderFail
	}
}

// emit publishes an event, dropping it if the session is ending. A slow or
// vanished consumer must not wedge the session goroutine.
func (s *Session) emit(ev Event) {
	ev.At = time.Now().UTC()
	// A child event is emitted from the child's own goroutine while the session
	// goroutine is blocked inside Kit.Run, so it must not read session state.
	// Child.Report has already filled its correlation fields by value.
	if ev.Child == "" {
		if ev.TurnID == "" {
			ev.TurnID = s.currentTurnID
		}
		if ev.RequestID == "" && ev.Iteration > 0 {
			ev.RequestID = s.currentRequestID
		}
	}
	select {
	case s.out <- ev:
	case <-s.ctx.Done():
	}
}

func truncatedResults(calls []llm.ToolCall) llm.Message {
	return unrunResults(calls,
		"This call was not run: your turn was cut off at the output limit, "+
			"so the arguments may be incomplete. Re-issue it with a shorter turn.")
}

// unrunResults answers calls that were never executed, so the assistant turn
// that made them still gets a result per call — a replayed history with a
// dangling tool call is a provider error waiting to happen.
func unrunResults(calls []llm.ToolCall, reason string) llm.Message {
	results := make([]llm.ToolResult, 0, len(calls))
	for _, c := range calls {
		results = append(results, llm.ToolResult{CallID: c.ID, Content: reason, IsError: true})
	}
	return llm.Message{Role: llm.RoleUser, ToolResults: results}
}

func toolDefs(tools []Tool) []llm.ToolDef {
	out := make([]llm.ToolDef, 0, len(tools))
	for _, t := range tools {
		out = append(out, llm.ToolDef{
			Name: t.Name, Description: t.Purpose, Schema: t.Params.JSONSchema(),
		})
	}
	return out
}

func copyTotals(t *UsageTotals) *UsageTotals {
	c := *t
	return &c
}
