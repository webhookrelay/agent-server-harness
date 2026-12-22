// Package sessionstore persists agent conversations in a relational
// database, so a host resumes a session with three lines instead of building
// its own history plumbing:
//
//	store, _ := sessionstore.New(db) // the host's own *gorm.DB
//	history, _, _ := store.History(ctx, sessionID)
//	recorder := store.Recorder(sessionID)
//	session, _ := harness.NewSession(ctx, harness.Setup{
//		History:      history,
//		Admissions:   store.Admissions(sessionID),
//		OnCheckpoint: store.Checkpoint(sessionID),
//		OnInference:  recorder.Inference,
//		OnTurn:       recorder.Hook(),
//		...
//	}, budget)
//	_, _ = session.Submit(harness.Prompt{ID: requestID, Text: text})
//	kit = kit.Guarded(store.Guard(sessionID)) // tool-call analytics, optional
//
// A backend that already holds a *gorm.DB passes it straight in — same
// connection pool, same transaction and logging config — which is the wiring
// an embedding host like the Webhook Relay backend wants. OpenPostgres exists
// for standalone use. Tables are created by automigration on New.
//
// What is stored is the provider-neutral history: roles, text, tool calls,
// tool results. Provider-specific opaque blocks (Anthropic thinking blocks)
// are deliberately not persisted — they are one provider's wire detail, and
// dropping them is what lets a conversation started on one provider resume on
// another, each applying its own prompt-caching strategy to the same neutral
// prefix.
package sessionstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/llm"
	"github.com/webhookrelay/agent-server-harness/observe"
	"github.com/webhookrelay/agent-server-harness/sessionreview"
)

// SessionRecord is one conversation's header row, with running totals a
// dashboard can query without loading messages.
type SessionRecord struct {
	ID        string `gorm:"primaryKey;size:128"`
	CreatedAt time.Time
	UpdatedAt time.Time

	Provider string `gorm:"size:128"`
	Grant    string `gorm:"size:64"`

	Turns         int
	LastStopCause string `gorm:"size:32"`

	InputTokens         int
	OutputTokens        int
	CacheReadTokens     int
	CacheWriteTokens    int
	ToolCalls           int
	Iterations          int
	ModelCalls          int
	ModelFailures       int
	ModelLatencyMs      int64
	TTFTSamples         int
	TTFTTotalMs         int64
	GenerationMs        int64
	TimedOutputTokens   int
	ExpectedCacheTokens int
	CacheMissTokens     int
	CacheMissCostUSD    float64
}

func (SessionRecord) TableName() string { return "agent_sessions" }

// MessageRecord is one history message. ToolCalls, ToolResults and Attachments
// are JSON blobs of the llm types: they are payload, not query surface.
//
// Attachments carry raw image bytes, so a turn where someone pasted screenshots
// writes a correspondingly large row. Storing them is deliberate: a resumed
// conversation that silently lost its images would leave the agent answering
// confidently about something it can no longer see.
type MessageRecord struct {
	ID          uint   `gorm:"primaryKey"`
	SessionID   string `gorm:"index;size:128"`
	Seq         int
	Role        string `gorm:"size:16"`
	Text        string
	ToolCalls   []byte
	ToolResults []byte
	Attachments []byte
}

func (MessageRecord) TableName() string { return "agent_session_messages" }

// ToolCallRecord is one tool invocation, refused or not — the analytics row
// "which tools does this agent actually use, and where is it being refused".
type ToolCallRecord struct {
	ID         uint   `gorm:"primaryKey"`
	SessionID  string `gorm:"index;size:128"`
	At         time.Time
	Tool       string `gorm:"size:128"`
	Refused    bool
	Failed     bool
	Missing    string `gorm:"size:64"`
	DurationMs int64
	Summary    string
	TurnID     string `gorm:"index;size:256"`
	RequestID  string `gorm:"index;size:256"`
	CallID     string `gorm:"size:256"`
	Iteration  int
}

func (ToolCallRecord) TableName() string { return "agent_session_tool_calls" }

// InferenceRecord is one provider attempt. It stores timings and counts only,
// never prompts, responses, tool arguments, or error text.
type InferenceRecord struct {
	ID                    uint   `gorm:"primaryKey"`
	SessionID             string `gorm:"index;size:128"`
	At                    time.Time
	Provider              string `gorm:"size:128"`
	Attempt               int
	Failed                bool
	StopReason            string `gorm:"size:32"`
	LatencyMs             int64
	TTFTMs                *int64
	GenerationMs          int64
	InputTokens           int
	OutputTokens          int
	CacheRead             int
	CacheWrite            int
	OutputTokensPerSecond float64
	TurnID                string `gorm:"index;size:256"`
	RequestID             string `gorm:"index;size:256"`
	Iteration             int
	Kind                  string `gorm:"size:32"`
	PrefixHash            string `gorm:"size:64"`
	ExpectedCacheTokens   int
	CacheMissTokens       int
	CacheMissReason       string `gorm:"size:32"`
	IdleSincePreviousMs   int64
	PrefixChanged         bool
	ProviderChanged       bool
	CacheMissCostUSD      float64
}

func (InferenceRecord) TableName() string { return "agent_session_inferences" }

// ReviewRecord stores one immutable transcript review. Report is JSON because
// findings evolve as review heuristics improve; Analyzer and FindingCount stay
// queryable for dashboards without tying the database schema to every field.
type ReviewRecord struct {
	ID           uint   `gorm:"primaryKey"`
	SessionID    string `gorm:"index;size:128"`
	CreatedAt    time.Time
	Analyzer     string `gorm:"size:128"`
	FindingCount int
	Report       []byte
}

func (ReviewRecord) TableName() string { return "agent_session_reviews" }

// FindingRecord is the normalized, queryable projection of one report
// finding. The full immutable report remains on ReviewRecord; this row lets a
// host find repeated mistakes and heuristic candidates without decoding every
// transcript review.
type FindingRecord struct {
	ID           uint   `gorm:"primaryKey"`
	ReviewID     uint   `gorm:"index"`
	SessionID    string `gorm:"index;size:128"`
	CreatedAt    time.Time
	Analyzer     string `gorm:"index;size:128"`
	Code         string `gorm:"index;size:128"`
	Category     string `gorm:"index;size:64"`
	Severity     string `gorm:"index;size:16"`
	Title        string
	Improvement  string
	Evidence     []byte
	HasHeuristic bool
	Trigger      string
	Instruction  string
	Confidence   float64
}

func (FindingRecord) TableName() string { return "agent_session_review_findings" }

// FindingQuery filters findings across an explicit host-authorized set of
// session ids. Empty filters mean all findings within that set, never all
// tenants in the database.
type FindingQuery struct {
	Codes          []string
	Categories     []string
	Severities     []string
	Analyzer       string
	HeuristicsOnly bool
	Limit          int
	Offset         int
}

type FindingStat struct {
	Code     string
	Category string
	Severity string
	Count    int64
	Sessions int64
}

// PromptRecord is the durable inbox for one idempotent user request. The
// composite key keeps caller-supplied ids scoped to the host-authorized
// session closure rather than making them global account identifiers.
type PromptRecord struct {
	SessionID string `gorm:"primaryKey;size:128"`
	PromptID  string `gorm:"primaryKey;size:256"`
	Text      string
	// Attachments is the JSON of the prompt's llm.Attachment slice. A recovered
	// prompt that never started is re-sent from this row, so dropping them here
	// would replay the message without its images.
	Attachments []byte
	State       string `gorm:"index;size:16"`
	StopCause   string `gorm:"size:32"`
	AcceptedAt  time.Time
	StartedAt   *time.Time
	SettledAt   *time.Time
}

func (PromptRecord) TableName() string { return "agent_session_prompts" }

// StoredReview is one decoded review and its storage identity.
type StoredReview struct {
	ID        uint
	CreatedAt time.Time
	Report    sessionreview.Report
}

// Store persists sessions. Safe for concurrent use to the extent the
// underlying *gorm.DB is (it is, over a pooled sql.DB).
type Store struct {
	db *gorm.DB
	// Log receives storage failures from the fire-and-forget paths (Hook,
	// Guard), which have no error return by design. Defaults to discard.
	Log observe.Logger
}

// Models lists the gorm models the store persists, for a host that owns its
// schema and runs one AutoMigrate for every table in the process. Pass them
// straight to db.AutoMigrate alongside the host's own models, then build the
// store with Attach.
func Models() []any {
	return []any{
		&SessionRecord{}, &MessageRecord{}, &ToolCallRecord{}, &InferenceRecord{},
		&ReviewRecord{}, &FindingRecord{}, &PromptRecord{},
	}
}

// New wraps an existing *gorm.DB — the nicest handoff for a backend that
// already has one — and automigrates the storage tables.
func New(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, fmt.Errorf("sessionstore: db is nil")
	}
	if err := db.AutoMigrate(Models()...); err != nil {
		return nil, fmt.Errorf("sessionstore: automigrate: %w", err)
	}
	return Attach(db)
}

// Attach wraps an existing *gorm.DB without touching the schema. It is for
// hosts where exactly one process may run migrations (a backend with several
// API replicas and a dedicated migrator, say): that process migrates Models,
// every other process attaches. Nothing is verified up front — a missing
// table surfaces on first use, as it would for any of the host's own tables.
func Attach(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, fmt.Errorf("sessionstore: db is nil")
	}
	return &Store{db: db, Log: observe.NopLogger()}, nil
}

// OpenPostgres connects to a postgres URL and builds the store, for hosts
// without their own gorm wiring.
func OpenPostgres(url string) (*Store, error) {
	db, err := gorm.Open(postgres.Open(url), &gorm.Config{})
	if err != nil {
		return nil, fmt.Errorf("sessionstore: connecting: %w", err)
	}
	return New(db)
}

// SaveTurn records a finished turn: the full history replaces the stored one,
// and the session row accumulates the turn's totals. Everything happens in
// one transaction, so a crash mid-save never leaves a half-written history.
func (s *Store) SaveTurn(ctx context.Context, id string, history []llm.Message,
	cause harness.StopCause, totals harness.UsageTotals) error {
	return s.saveTurn(ctx, id, history, cause, totals, nil)
}

func (s *Store) saveTurn(ctx context.Context, id string, history []llm.Message,
	cause harness.StopCause, totals harness.UsageTotals, inferences []InferenceRecord) error {
	if id == "" {
		return fmt.Errorf("sessionstore: session id is required")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var rec SessionRecord
		err := tx.Where("id = ?", id).First(&rec).Error
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			rec = SessionRecord{ID: id}
		case err != nil:
			return err
		}
		rec.Turns++
		rec.LastStopCause = string(cause)
		rec.InputTokens += totals.InputTokens
		rec.OutputTokens += totals.OutputTokens
		rec.CacheReadTokens += totals.CacheRead
		rec.CacheWriteTokens += totals.CacheWrite
		rec.ToolCalls += totals.ToolCalls
		rec.Iterations += totals.Iterations
		rec.ModelCalls += totals.ModelCalls
		rec.ModelFailures += totals.ModelFailures
		rec.ModelLatencyMs += totals.ModelLatencyMs
		rec.TTFTSamples += totals.TTFTSamples
		rec.TTFTTotalMs += totals.TTFTTotalMs
		rec.GenerationMs += totals.GenerationMs
		rec.TimedOutputTokens += totals.TimedOutputTokens
		rec.ExpectedCacheTokens += totals.ExpectedCacheTokens
		rec.CacheMissTokens += totals.CacheMissTokens
		rec.CacheMissCostUSD += totals.CacheMissCostUSD
		if err := tx.Save(&rec).Error; err != nil {
			return err
		}

		if err := replaceHistory(tx, id, history); err != nil {
			return err
		}
		if len(inferences) > 0 {
			if err := tx.Create(&inferences).Error; err != nil {
				return err
			}
		}
		now := time.Now().UTC()
		if err := tx.Model(&PromptRecord{}).
			Where("session_id = ? AND state = ?", id, harness.AdmissionRunning).
			Updates(map[string]any{"state": harness.AdmissionSettled, "stop_cause": string(cause), "settled_at": &now}).Error; err != nil {
			return err
		}
		return nil
	})
}

// SaveCheckpoint records in-progress history without counting a completed
// turn or accumulating usage. The session calls this before executing tools
// and after each result, so a restart resumes from the last durable boundary
// rather than from the previous user turn.
func (s *Store) SaveCheckpoint(ctx context.Context, id string, history []llm.Message) error {
	if id == "" {
		return fmt.Errorf("sessionstore: session id is required")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var rec SessionRecord
		if err := tx.Where("id = ?", id).FirstOrCreate(&rec, SessionRecord{ID: id}).Error; err != nil {
			return err
		}
		return replaceHistory(tx, id, history)
	})
}

// Checkpoint adapts SaveCheckpoint to harness.Setup.OnCheckpoint.
func (s *Store) Checkpoint(id string) func(context.Context, []llm.Message) error {
	return func(ctx context.Context, history []llm.Message) error {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return s.SaveCheckpoint(ctx, id, history)
	}
}

type admissions struct {
	store *Store
	id    string
}

// Admissions returns a durable prompt inbox bound to one host-authorized
// session id. Wire it to harness.Setup.Admissions alongside Checkpoint and a
// turn hook/Recorder.
func (s *Store) Admissions(id string) harness.PromptAdmissions {
	return &admissions{store: s, id: id}
}

func (a *admissions) Admit(ctx context.Context, prompt harness.Prompt) (harness.AdmissionReceipt, error) {
	if a.id == "" {
		return harness.AdmissionReceipt{}, fmt.Errorf("sessionstore: session id is required")
	}
	if prompt.ID == "" {
		return harness.AdmissionReceipt{}, harness.ErrEmptyPromptID
	}
	var receipt harness.AdmissionReceipt
	err := a.store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var session SessionRecord
		if err := tx.Where("id = ?", a.id).FirstOrCreate(&session, SessionRecord{ID: a.id}).Error; err != nil {
			return err
		}
		row := PromptRecord{
			SessionID: a.id, PromptID: prompt.ID, Text: prompt.Text,
			State: string(harness.AdmissionAccepted), AcceptedAt: time.Now().UTC(),
		}
		if len(prompt.Attachments) > 0 {
			encoded, err := json.Marshal(prompt.Attachments)
			if err != nil {
				return fmt.Errorf("sessionstore: encoding prompt attachments: %w", err)
			}
			row.Attachments = encoded
		}
		created := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
		if created.Error != nil {
			return created.Error
		}
		var existing PromptRecord
		if err := tx.Where("session_id = ? AND prompt_id = ?", a.id, prompt.ID).First(&existing).Error; err != nil {
			return err
		}
		if existing.Text != prompt.Text {
			return fmt.Errorf("sessionstore: prompt id %q was already admitted with different text", prompt.ID)
		}
		if !bytes.Equal(existing.Attachments, row.Attachments) {
			return fmt.Errorf("sessionstore: prompt id %q was already admitted with different attachments", prompt.ID)
		}
		receipt = harness.AdmissionReceipt{
			ID: prompt.ID, State: harness.AdmissionState(existing.State), New: created.RowsAffected == 1,
		}
		return nil
	})
	return receipt, err
}

func (a *admissions) Recover(ctx context.Context) ([]harness.AdmittedPrompt, error) {
	if a.id == "" {
		return nil, fmt.Errorf("sessionstore: session id is required")
	}
	var rows []PromptRecord
	if err := a.store.db.WithContext(ctx).
		Where("session_id = ? AND state IN ?", a.id, []string{string(harness.AdmissionAccepted), string(harness.AdmissionRunning)}).
		Order("accepted_at asc").Find(&rows).Error; err != nil {
		return nil, err
	}
	history, _, err := a.store.loadHistory(ctx, a.id)
	if err != nil {
		return nil, err
	}
	out := make([]harness.AdmittedPrompt, 0, len(rows))
	for _, row := range rows {
		recovered := harness.Prompt{ID: row.PromptID, Text: row.Text}
		if len(row.Attachments) > 0 {
			if err := json.Unmarshal(row.Attachments, &recovered.Attachments); err != nil {
				return nil, fmt.Errorf("sessionstore: decoding prompt attachments for %q: %w", row.PromptID, err)
			}
		}
		out = append(out, harness.AdmittedPrompt{
			Prompt: recovered,
			Resume: row.State == string(harness.AdmissionRunning) && len(history) > 0,
		})
	}
	return out, nil
}

func (a *admissions) Start(ctx context.Context, promptID string) error {
	return a.store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row PromptRecord
		if err := tx.Where("session_id = ? AND prompt_id = ?", a.id, promptID).First(&row).Error; err != nil {
			return err
		}
		if row.State == string(harness.AdmissionRunning) {
			return nil
		}
		if row.State != string(harness.AdmissionAccepted) {
			return fmt.Errorf("sessionstore: prompt %q is already %s", promptID, row.State)
		}
		now := time.Now().UTC()
		return tx.Model(&row).Updates(map[string]any{
			"state": string(harness.AdmissionRunning), "started_at": &now,
		}).Error
	})
}

func (a *admissions) Settle(ctx context.Context, promptID string, cause harness.StopCause) error {
	return a.store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row PromptRecord
		if err := tx.Where("session_id = ? AND prompt_id = ?", a.id, promptID).First(&row).Error; err != nil {
			return err
		}
		if row.State == string(harness.AdmissionSettled) {
			return nil
		}
		now := time.Now().UTC()
		return tx.Model(&row).Updates(map[string]any{
			"state": string(harness.AdmissionSettled), "stop_cause": string(cause), "settled_at": &now,
		}).Error
	})
}

// Prompts lists durable admissions in arrival order for operations/debugging.
func (s *Store) Prompts(ctx context.Context, id string, limit int) ([]PromptRecord, error) {
	if limit <= 0 {
		limit = 200
	}
	var out []PromptRecord
	err := s.db.WithContext(ctx).Where("session_id = ?", id).
		Order("accepted_at asc").Limit(limit).Find(&out).Error
	return out, err
}

// replaceHistory is shared by final saves and in-progress checkpoints.
// Replacing is intentional: compaction rewrites a prefix, so append-only rows
// would need a second protocol for invalidating an older surface.
func replaceHistory(tx *gorm.DB, id string, history []llm.Message) error {
	if err := tx.Where("session_id = ?", id).Delete(&MessageRecord{}).Error; err != nil {
		return err
	}
	rows := make([]MessageRecord, 0, len(history))
	for i, m := range history {
		row := MessageRecord{SessionID: id, Seq: i, Role: string(m.Role), Text: m.Text}
		var err error
		if len(m.ToolCalls) > 0 {
			if row.ToolCalls, err = json.Marshal(m.ToolCalls); err != nil {
				return fmt.Errorf("encoding tool calls: %w", err)
			}
		}
		if len(m.ToolResults) > 0 {
			if row.ToolResults, err = json.Marshal(m.ToolResults); err != nil {
				return fmt.Errorf("encoding tool results: %w", err)
			}
		}
		if len(m.Attachments) > 0 {
			if row.Attachments, err = json.Marshal(m.Attachments); err != nil {
				return fmt.Errorf("encoding attachments: %w", err)
			}
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil
	}
	return tx.Create(&rows).Error
}

// History loads a session's messages, ready for harness.Setup.History. The
// second return says whether the session exists at all.
func (s *Store) History(ctx context.Context, id string) ([]llm.Message, bool, error) {
	out, found, err := s.loadHistory(ctx, id)
	if err != nil || !found {
		return out, found, err
	}
	return repairHistory(out), true, nil
}

// loadHistory returns exactly what was stored. History repairs interrupted
// calls for provider compatibility; transcript review must see the interruption
// rather than a synthetic result added during load.
func (s *Store) loadHistory(ctx context.Context, id string) ([]llm.Message, bool, error) {
	var count int64
	if err := s.db.WithContext(ctx).Model(&SessionRecord{}).
		Where("id = ?", id).Count(&count).Error; err != nil {
		return nil, false, err
	}
	if count == 0 {
		return nil, false, nil
	}
	out, err := s.loadMessages(ctx, id)
	return out, true, err
}

func (s *Store) loadMessages(ctx context.Context, id string) ([]llm.Message, error) {
	var rows []MessageRecord
	if err := s.db.WithContext(ctx).
		Where("session_id = ?", id).Order("seq asc").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]llm.Message, 0, len(rows))
	for _, row := range rows {
		m := llm.Message{Role: llm.Role(row.Role), Text: row.Text}
		if len(row.Attachments) > 0 {
			if err := json.Unmarshal(row.Attachments, &m.Attachments); err != nil {
				return nil, fmt.Errorf("sessionstore: message %d attachments: %w", row.Seq, err)
			}
		}
		if len(row.ToolCalls) > 0 {
			if err := json.Unmarshal(row.ToolCalls, &m.ToolCalls); err != nil {
				return nil, fmt.Errorf("sessionstore: message %d: %w", row.Seq, err)
			}
		}
		if len(row.ToolResults) > 0 {
			if err := json.Unmarshal(row.ToolResults, &m.ToolResults); err != nil {
				return nil, fmt.Errorf("sessionstore: message %d: %w", row.Seq, err)
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// repairHistory answers any tool call that never got a result. The harness's
// own OnTurn hook only persists complete turns, but a history written by
// other tooling — or a store snapshot taken mid-crash — can end on an
// assistant message with dangling calls, and providers reject a tool call
// with no result. Each dangling call gets an explicit interrupted-error
// result, which is also the honest description of what happened.
func repairHistory(in []llm.Message) []llm.Message {
	out := make([]llm.Message, 0, len(in)+1)
	for i := 0; i < len(in); i++ {
		m := in[i]
		out = append(out, m)
		if m.Role != llm.RoleAssistant || len(m.ToolCalls) == 0 {
			continue
		}

		var next *llm.Message
		if i+1 < len(in) && in[i+1].Role == llm.RoleUser && len(in[i+1].ToolResults) > 0 {
			copied := in[i+1]
			next = &copied
			i++
		}
		answered := map[string]bool{}
		if next != nil {
			for _, r := range next.ToolResults {
				answered[r.CallID] = true
			}
		}
		var repairs []llm.ToolResult
		firstMissing := true
		for _, c := range m.ToolCalls {
			if !answered[c.ID] {
				content := "This call was not run because an earlier call in its sequential batch was interrupted."
				if firstMissing {
					content = "This call was interrupted before its result was durably recorded. Its outcome is unknown; inspect current state before retrying a mutation."
					firstMissing = false
				}
				repairs = append(repairs, llm.ToolResult{
					CallID:  c.ID,
					Content: content,
					IsError: true,
				})
			}
		}
		switch {
		case next == nil && len(repairs) > 0:
			out = append(out, llm.Message{Role: llm.RoleUser, ToolResults: repairs})
		case next != nil:
			if len(repairs) > 0 {
				next.ToolResults = append(append([]llm.ToolResult{}, next.ToolResults...), repairs...)
			}
			out = append(out, *next)
		}
	}
	return out
}

// Describe attaches identity to a session row — who it runs as, on what.
// Call it once when the session starts; SaveTurn keeps the totals.
func (s *Store) Describe(ctx context.Context, id, provider, grant string) error {
	rec := SessionRecord{ID: id, Provider: provider, Grant: grant}
	return s.db.WithContext(ctx).
		Where("id = ?", id).
		Assign(map[string]any{"provider": provider, "grant": grant}).
		FirstOrCreate(&rec).Error
}

// Hook adapts SaveTurn to harness.Setup.OnTurn. It runs on the session
// goroutine, so failures are logged rather than surfaced — a database blip
// must not end a conversation that is otherwise fine.
func (s *Store) Hook(id string) func([]llm.Message, harness.StopCause, harness.UsageTotals) {
	return func(history []llm.Message, cause harness.StopCause, totals harness.UsageTotals) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := s.SaveTurn(ctx, id, history, cause, totals); err != nil {
			s.Log.Error("sessionstore: saving turn", "session", id, "err", err)
		}
	}
}

// Recorder buffers per-inference telemetry and flushes it in the same
// transaction as the completed turn. Create one per session and wire both
// callbacks from that same value.
type Recorder struct {
	store *Store
	id    string
	mu    sync.Mutex
	rows  []InferenceRecord
}

// Recorder builds a telemetry recorder for one already-authorized session id.
func (s *Store) Recorder(id string) *Recorder { return &Recorder{store: s, id: id} }

// Inference adapts to harness.Setup.OnInference. It performs no database I/O.
func (r *Recorder) Inference(trace harness.InferenceTrace) {
	row := InferenceRecord{
		SessionID: r.id, At: trace.At, Provider: trace.Provider, Attempt: trace.Attempt,
		Failed: trace.Failed, StopReason: string(trace.StopReason),
		LatencyMs: trace.Latency.Milliseconds(), GenerationMs: trace.GenerationDuration().Milliseconds(),
		InputTokens: trace.Usage.InputTokens, OutputTokens: trace.Usage.OutputTokens,
		CacheRead: trace.Usage.CacheRead, CacheWrite: trace.Usage.CacheWrite,
		OutputTokensPerSecond: trace.OutputTokensPerSecond(),
		TurnID:                trace.TurnID, RequestID: trace.RequestID, Iteration: trace.Iteration,
		Kind: trace.Kind, PrefixHash: trace.PrefixHash,
		ExpectedCacheTokens: trace.ExpectedCacheTokens, CacheMissTokens: trace.CacheMissTokens,
		CacheMissReason: trace.CacheMissReason, IdleSincePreviousMs: trace.IdleSincePrevious.Milliseconds(),
		PrefixChanged: trace.PrefixChanged, ProviderChanged: trace.ProviderChanged,
		CacheMissCostUSD: trace.CacheMissCostUSD,
	}
	if row.At.IsZero() {
		row.At = time.Now().UTC()
	}
	if trace.HasTTFT {
		ms := trace.TTFT.Milliseconds()
		row.TTFTMs = &ms
	}
	r.mu.Lock()
	r.rows = append(r.rows, row)
	r.mu.Unlock()
}

// Hook adapts to harness.Setup.OnTurn and atomically writes the turn plus all
// inference samples buffered since the previous completed turn.
func (r *Recorder) Hook() func([]llm.Message, harness.StopCause, harness.UsageTotals) {
	return func(history []llm.Message, cause harness.StopCause, totals harness.UsageTotals) {
		r.mu.Lock()
		rows := append([]InferenceRecord(nil), r.rows...)
		r.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := r.store.saveTurn(ctx, r.id, history, cause, totals, rows); err != nil {
			r.store.Log.Error("sessionstore: saving turn with inference telemetry", "session", r.id, "err", err)
			return
		}
		r.mu.Lock()
		if len(r.rows) >= len(rows) {
			r.rows = r.rows[len(rows):]
		}
		r.mu.Unlock()
	}
}

// Guard records every tool call against the session. Compose it like any
// guard; it never blocks a call on a storage failure. Uses a detached context
// with its own timeout so cancelled or timed-out tool calls are still recorded.
func (s *Store) Guard(id string) harness.Guard {
	return harness.Record(func(ctx context.Context, t harness.Trace) {
		row := ToolCallRecord{
			SessionID: id, At: time.Now().UTC(), Tool: t.Tool,
			Refused: t.Refused, Failed: t.Failed, Missing: t.Missing.String(),
			DurationMs: t.Duration.Milliseconds(), Summary: t.Summary,
			TurnID: t.TurnID, RequestID: t.RequestID, CallID: t.CallID, Iteration: t.Iteration,
		}
		if t.Missing.Access == 0 {
			row.Missing = ""
		}
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := s.db.WithContext(writeCtx).Create(&row).Error; err != nil {
			s.Log.Error("sessionstore: recording tool call", "session", id, "err", err)
		}
	})
}

// Sessions lists session headers, newest first.
func (s *Store) Sessions(ctx context.Context, limit, offset int) ([]SessionRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	var out []SessionRecord
	err := s.db.WithContext(ctx).
		Order("updated_at desc").Limit(limit).Offset(offset).Find(&out).Error
	return out, err
}

// ToolCalls lists a session's tool calls in order, newest last.
func (s *Store) ToolCalls(ctx context.Context, id string, limit int) ([]ToolCallRecord, error) {
	if limit <= 0 {
		limit = 200
	}
	var newest []ToolCallRecord
	err := s.db.WithContext(ctx).
		Where("session_id = ?", id).Order("id desc").Limit(limit).Find(&newest).Error
	for left, right := 0, len(newest)-1; left < right; left, right = left+1, right-1 {
		newest[left], newest[right] = newest[right], newest[left]
	}
	return newest, err
}

// Inferences lists the most recent provider attempts in chronological order.
func (s *Store) Inferences(ctx context.Context, id string, limit int) ([]InferenceRecord, error) {
	if limit <= 0 {
		limit = 500
	}
	var newest []InferenceRecord
	err := s.db.WithContext(ctx).Where("session_id = ?", id).
		Order("id desc").Limit(limit).Find(&newest).Error
	for left, right := 0, len(newest)-1; left < right; left, right = left+1, right-1 {
		newest[left], newest[right] = newest[right], newest[left]
	}
	return newest, err
}

// Transcript loads the latest neutral history and recent queryable tool-call
// audit rows for an authorized session. callLimit is bounded by ToolCalls and
// defaults to 200, so review never requires an unbounded analytics query.
func (s *Store) Transcript(ctx context.Context, id string, callLimit int) (sessionreview.Transcript, bool, error) {
	var rec SessionRecord
	err := s.db.WithContext(ctx).Where("id = ?", id).First(&rec).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return sessionreview.Transcript{}, false, nil
	}
	if err != nil {
		return sessionreview.Transcript{}, true, err
	}
	history, err := s.loadMessages(ctx, id)
	if err != nil {
		return sessionreview.Transcript{}, true, err
	}
	calls, err := s.ToolCalls(ctx, id, callLimit)
	if err != nil {
		return sessionreview.Transcript{}, true, err
	}
	projected := make([]sessionreview.ToolCall, 0, len(calls))
	for _, c := range calls {
		projected = append(projected, sessionreview.ToolCall{
			Tool: c.Tool, Refused: c.Refused, Failed: c.Failed, Missing: c.Missing,
			Summary: c.Summary, DurationMs: c.DurationMs,
		})
	}
	return sessionreview.Transcript{
		ID: id, History: history, ToolCalls: projected,
		StopCause: harness.StopCause(rec.LastStopCause),
		Usage: harness.UsageTotals{
			InputTokens: rec.InputTokens, OutputTokens: rec.OutputTokens,
			CacheRead: rec.CacheReadTokens, CacheWrite: rec.CacheWriteTokens,
			Iterations: rec.Iterations, ToolCalls: rec.ToolCalls,
			ModelCalls: rec.ModelCalls, ModelFailures: rec.ModelFailures,
			ModelLatencyMs: rec.ModelLatencyMs, TTFTSamples: rec.TTFTSamples,
			TTFTTotalMs: rec.TTFTTotalMs, GenerationMs: rec.GenerationMs,
			TimedOutputTokens:   rec.TimedOutputTokens,
			ExpectedCacheTokens: rec.ExpectedCacheTokens,
			CacheMissTokens:     rec.CacheMissTokens, CacheMissCostUSD: rec.CacheMissCostUSD,
		},
	}, true, nil
}

// SaveReview persists a report for later comparison and human promotion of
// useful heuristics. It never changes runtime prompts or memory.
func (s *Store) SaveReview(ctx context.Context, id string, report sessionreview.Report) (uint, error) {
	if id == "" {
		return 0, fmt.Errorf("sessionstore: session id is required")
	}
	var count int64
	if err := s.db.WithContext(ctx).Model(&SessionRecord{}).Where("id = ?", id).Count(&count).Error; err != nil {
		return 0, err
	}
	if count == 0 {
		return 0, fmt.Errorf("sessionstore: session %q does not exist", id)
	}
	if report.SessionID != "" && report.SessionID != id {
		return 0, fmt.Errorf("sessionstore: review belongs to session %q, not %q", report.SessionID, id)
	}
	report.SessionID = id
	if report.CreatedAt.IsZero() {
		report.CreatedAt = time.Now().UTC()
	}
	raw, err := json.Marshal(report)
	if err != nil {
		return 0, fmt.Errorf("sessionstore: encoding review: %w", err)
	}
	row := ReviewRecord{SessionID: id, CreatedAt: report.CreatedAt, Analyzer: report.Analyzer,
		FindingCount: len(report.Findings), Report: raw}
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		findings := make([]FindingRecord, 0, len(report.Findings))
		for _, finding := range report.Findings {
			evidence, err := json.Marshal(finding.Evidence)
			if err != nil {
				return fmt.Errorf("sessionstore: encoding finding evidence: %w", err)
			}
			record := FindingRecord{
				ReviewID: row.ID, SessionID: id, CreatedAt: report.CreatedAt, Analyzer: report.Analyzer,
				Code: finding.Code, Category: finding.Category, Severity: string(finding.Severity),
				Title: finding.Title, Improvement: finding.Improvement, Evidence: evidence,
			}
			if finding.Heuristic != nil {
				record.HasHeuristic = true
				record.Trigger = finding.Heuristic.Trigger
				record.Instruction = finding.Heuristic.Instruction
				record.Confidence = finding.Heuristic.Confidence
			}
			findings = append(findings, record)
		}
		if len(findings) > 0 {
			return tx.Create(&findings).Error
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return row.ID, nil
}

// Reviews lists a session's newest reviews first.
func (s *Store) Reviews(ctx context.Context, id string, limit int) ([]StoredReview, error) {
	if limit <= 0 {
		limit = 20
	}
	var rows []ReviewRecord
	if err := s.db.WithContext(ctx).Where("session_id = ?", id).
		Order("id desc").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]StoredReview, 0, len(rows))
	for _, row := range rows {
		var report sessionreview.Report
		if err := json.Unmarshal(row.Report, &report); err != nil {
			return nil, fmt.Errorf("sessionstore: review %d: %w", row.ID, err)
		}
		out = append(out, StoredReview{ID: row.ID, CreatedAt: row.CreatedAt, Report: report})
	}
	return out, nil
}

// Findings searches normalized findings across only the session ids the host
// has already authorized. Requiring a non-empty set prevents an analytics
// convenience call from becoming a cross-tenant read primitive.
func (s *Store) Findings(ctx context.Context, sessionIDs []string, query FindingQuery) ([]FindingRecord, error) {
	if len(sessionIDs) == 0 {
		return nil, fmt.Errorf("sessionstore: at least one authorized session id is required")
	}
	db := applyFindingQuery(s.db.WithContext(ctx).Where("session_id IN ?", sessionIDs), query)
	limit := query.Limit
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	var out []FindingRecord
	err := db.Order("created_at desc, id desc").Limit(limit).Offset(max(0, query.Offset)).Find(&out).Error
	return out, err
}

// FindingStats groups repeated mistakes across an explicit authorized session
// set. It is the small dashboard surface needed to decide which inert
// heuristic candidates deserve human promotion.
func (s *Store) FindingStats(ctx context.Context, sessionIDs []string, query FindingQuery) ([]FindingStat, error) {
	if len(sessionIDs) == 0 {
		return nil, fmt.Errorf("sessionstore: at least one authorized session id is required")
	}
	db := applyFindingQuery(s.db.WithContext(ctx).Model(&FindingRecord{}).
		Where("session_id IN ?", sessionIDs), query)
	var out []FindingStat
	err := db.Select("code, category, severity, COUNT(*) AS count, COUNT(DISTINCT session_id) AS sessions").
		Group("code, category, severity").Order("count desc, code asc").Scan(&out).Error
	return out, err
}

func applyFindingQuery(db *gorm.DB, query FindingQuery) *gorm.DB {
	if len(query.Codes) > 0 {
		db = db.Where("code IN ?", query.Codes)
	}
	if len(query.Categories) > 0 {
		db = db.Where("category IN ?", query.Categories)
	}
	if len(query.Severities) > 0 {
		db = db.Where("severity IN ?", query.Severities)
	}
	if query.Analyzer != "" {
		db = db.Where("analyzer = ?", query.Analyzer)
	}
	if query.HeuristicsOnly {
		db = db.Where("has_heuristic = ?", true)
	}
	return db
}

// Delete removes a session and everything under it.
func (s *Store) Delete(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("session_id = ?", id).Delete(&MessageRecord{}).Error; err != nil {
			return err
		}
		if err := tx.Where("session_id = ?", id).Delete(&ToolCallRecord{}).Error; err != nil {
			return err
		}
		if err := tx.Where("session_id = ?", id).Delete(&InferenceRecord{}).Error; err != nil {
			return err
		}
		if err := tx.Where("session_id = ?", id).Delete(&ReviewRecord{}).Error; err != nil {
			return err
		}
		if err := tx.Where("session_id = ?", id).Delete(&FindingRecord{}).Error; err != nil {
			return err
		}
		if err := tx.Where("session_id = ?", id).Delete(&PromptRecord{}).Error; err != nil {
			return err
		}
		return tx.Where("id = ?", id).Delete(&SessionRecord{}).Error
	})
}
