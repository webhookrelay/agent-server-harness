// Package sessionstore persists agent conversations in a relational
// database, so a host resumes a session with three lines instead of building
// its own history plumbing:
//
//	store, _ := sessionstore.New(db) // the host's own *gorm.DB
//	history, _, _ := store.History(ctx, sessionID)
//	session, _ := harness.NewSession(ctx, harness.Setup{
//		History:      history,
//		OnCheckpoint: store.Checkpoint(sessionID),
//		OnTurn:       store.Hook(sessionID),
//		...
//	}, budget)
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
	"context"
	"encoding/json"
	"fmt"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/llm"
	"github.com/webhookrelay/agent-server-harness/observe"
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

	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	ToolCalls        int
}

func (SessionRecord) TableName() string { return "agent_sessions" }

// MessageRecord is one history message. ToolCalls and ToolResults are JSON
// blobs of the llm types: they are payload, not query surface.
type MessageRecord struct {
	ID          uint   `gorm:"primaryKey"`
	SessionID   string `gorm:"index;size:128"`
	Seq         int
	Role        string `gorm:"size:16"`
	Text        string
	ToolCalls   []byte
	ToolResults []byte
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
}

func (ToolCallRecord) TableName() string { return "agent_session_tool_calls" }

// Store persists sessions. Safe for concurrent use to the extent the
// underlying *gorm.DB is (it is, over a pooled sql.DB).
type Store struct {
	db *gorm.DB
	// Log receives storage failures from the fire-and-forget paths (Hook,
	// Guard), which have no error return by design. Defaults to discard.
	Log observe.Logger
}

// New wraps an existing *gorm.DB — the nicest handoff for a backend that
// already has one — and automigrates the three tables.
func New(db *gorm.DB) (*Store, error) {
	if db == nil {
		return nil, fmt.Errorf("sessionstore: db is nil")
	}
	if err := db.AutoMigrate(&SessionRecord{}, &MessageRecord{}, &ToolCallRecord{}); err != nil {
		return nil, fmt.Errorf("sessionstore: automigrate: %w", err)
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
	if id == "" {
		return fmt.Errorf("sessionstore: session id is required")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var rec SessionRecord
		err := tx.Where("id = ?", id).First(&rec).Error
		switch {
		case err == gorm.ErrRecordNotFound:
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
		if err := tx.Save(&rec).Error; err != nil {
			return err
		}

		return replaceHistory(tx, id, history)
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
	var count int64
	if err := s.db.WithContext(ctx).Model(&SessionRecord{}).
		Where("id = ?", id).Count(&count).Error; err != nil {
		return nil, false, err
	}
	if count == 0 {
		return nil, false, nil
	}

	var rows []MessageRecord
	if err := s.db.WithContext(ctx).
		Where("session_id = ?", id).Order("seq asc").Find(&rows).Error; err != nil {
		return nil, true, err
	}
	out := make([]llm.Message, 0, len(rows))
	for _, row := range rows {
		m := llm.Message{Role: llm.Role(row.Role), Text: row.Text}
		if len(row.ToolCalls) > 0 {
			if err := json.Unmarshal(row.ToolCalls, &m.ToolCalls); err != nil {
				return nil, true, fmt.Errorf("sessionstore: message %d: %w", row.Seq, err)
			}
		}
		if len(row.ToolResults) > 0 {
			if err := json.Unmarshal(row.ToolResults, &m.ToolResults); err != nil {
				return nil, true, fmt.Errorf("sessionstore: message %d: %w", row.Seq, err)
			}
		}
		out = append(out, m)
	}
	return repairHistory(out), true, nil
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
		for _, c := range m.ToolCalls {
			if !answered[c.ID] {
				repairs = append(repairs, llm.ToolResult{
					CallID:  c.ID,
					Content: "This call was interrupted before it produced a result.",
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

// Guard records every tool call against the session. Compose it like any
// guard; it never blocks a call on a storage failure.
func (s *Store) Guard(id string) harness.Guard {
	return harness.Record(func(ctx context.Context, t harness.Trace) {
		row := ToolCallRecord{
			SessionID: id, At: time.Now().UTC(), Tool: t.Tool,
			Refused: t.Refused, Failed: t.Failed, Missing: t.Missing.String(),
			DurationMs: t.Duration.Milliseconds(), Summary: t.Summary,
		}
		if t.Missing.Access == 0 {
			row.Missing = ""
		}
		if err := s.db.WithContext(ctx).Create(&row).Error; err != nil {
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
	var out []ToolCallRecord
	err := s.db.WithContext(ctx).
		Where("session_id = ?", id).Order("id asc").Limit(limit).Find(&out).Error
	return out, err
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
		return tx.Where("id = ?", id).Delete(&SessionRecord{}).Error
	})
}
