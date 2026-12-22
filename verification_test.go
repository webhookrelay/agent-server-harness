package harness

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/quick"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/webhookrelay/agent-server-harness/llm"
)

func TestRestrictMatchesAcrossNewlines(t *testing.T) {
	called := false
	tool := Tool{
		Name: "relay_delete_bucket", Purpose: "delete", Params: NoParams(),
		Needs: Need(DomainRouting, Drop),
		Invoke: func(context.Context, json.RawMessage) (Output, error) {
			called = true
			return Say("deleted"), nil
		},
	}
	kit, err := NewKit([]Tool{tool})
	require.NoError(t, err)
	kit = kit.Guarded(
		Restrict(
			ArgRule{Tool: "relay_delete_*", Field: "ref", Match: "prod*", Reason: "no prod"},
			ArgRule{Tool: "*", Field: "", Match: "*secret-prod*", Reason: "no nested prod"},
		),
	)

	out := kit.Run(context.Background(), Call{
		Tool:  "relay_delete_bucket",
		Args:  json.RawMessage(`{"ref":"prod\nnewline"}`),
		Grant: Custodian,
	})
	require.True(t, out.Failed)
	require.False(t, called, "newline in field value must not bypass Restrict")

	out = kit.Run(context.Background(), Call{
		Tool:  "relay_delete_bucket",
		Args:  json.RawMessage("{\n  \"nested\": {\n    \"ref\": \"secret-prod-1\"\n  }\n}"),
		Grant: Custodian,
	})
	require.True(t, out.Failed)
	require.False(t, called, "multiline JSON must not bypass catch-all Restrict rule")
}

func TestZeroAccessScopeDoesNotPolluteGrantEmpty(t *testing.T) {
	g := NewGrant("zero", Scope{Domain: DomainRouting, Access: 0}, Scope{Domain: "", Access: See})
	require.True(t, g.Empty())
	require.Empty(t, g.Scopes())

	g2 := Locked.Plus(Scope{Domain: DomainRouting, Access: 0})
	require.True(t, g2.Empty())
}

func TestSessionGrantAndWidenAreRaceFreeAndNeverDeadlockInAskCall(t *testing.T) {
	var runs atomic.Int32
	writeTool := Tool{
		Name: "write_item", Purpose: "write", Params: NoParams(),
		Needs: Need(DomainRouting, Change),
		Invoke: func(context.Context, json.RawMessage) (Output, error) {
			runs.Add(1)
			return Say("ok"), nil
		},
	}

	var sess *Session
	var asks atomic.Int32
	kit, err := NewKit([]Tool{writeTool})
	require.NoError(t, err)
	kit = kit.Guarded(AskCall(func(_ context.Context, _ Call, missing Scope) (bool, string) {
		asks.Add(1)
		// Call Widen > 4 times synchronously from inside AskCall (on the
		// session goroutine) to prove there is no channel-buffer deadlock, and
		// verify subsequent calls in the same turn see the widened grant.
		for range 6 {
			_ = sess.Widen(missing)
		}
		return true, ""
	}))

	prov := &fakeProvider{turns: []*llm.Response{
		{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				ToolCalls: []llm.ToolCall{
					{ID: "c1", Name: "write_item", Input: json.RawMessage(`{"i":1}`)},
					{ID: "c2", Name: "write_item", Input: json.RawMessage(`{"i":2}`)},
				},
			},
			StopReason: llm.StopToolUse,
		},
		textTurn("done"),
	}}

	sess, err = NewSession(context.Background(), Setup{
		Provider: prov,
		Kit:      kit,
		Grant:    Advisor,
		Askable:  Assistant,
		Prompt:   "test",
	}, DefaultBudget())
	require.NoError(t, err)
	defer sess.Close()

	// Concurrent Grant() reads while Widen() runs must be race-free.
	stopReaders := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopReaders:
				return
			default:
				_ = sess.Grant().Scopes()
			}
		}
	}()

	require.NoError(t, sess.Send("do two writes"))
	for ev := range sess.Events() {
		if ev.Type == EventDone {
			require.Equal(t, StopCauseComplete, ev.Reason)
			break
		}
	}
	close(stopReaders)
	wg.Wait()

	require.EqualValues(t, 2, runs.Load())
	require.EqualValues(t, 1, asks.Load(), "second call in the same batch should see the mid-turn Widen")
	require.True(t, sess.Grant().Permits(Need(DomainRouting, Change)))
}

func TestPromptDescribeGrantHandlesNonDropAndReadOnlyAskable(t *testing.T) {
	// Askable with Change only (no Drop) must not mention deleting tools.
	nonDrop := BuildPrompt(Brief{
		Grant:   Advisor.Plus(Need(DomainRouting, Change)),
		Askable: NewGrant("ask-sched", Need(DomainSchedules, Change)),
	})
	require.NotContains(t, nonDrop, "call the deleting tool")
	require.Contains(t, nonDrop, "schedules:change")

	// Read-only grant with Askable Change must not contradict itself with "cannot change anything".
	readOnlyAsk := BuildPrompt(Brief{
		Grant:   Advisor,
		Askable: Assistant,
	})
	require.NotContains(t, readOnlyAsk, "cannot change anything")
	require.Contains(t, readOnlyAsk, "explicit approval")

	// Non-Webhook-Relay host granting files:change is not described as read-only.
	filesOnly := BuildPrompt(Brief{
		Grant: NewGrant("fs-editor", Need(Domain("files"), See|Change)),
	})
	require.NotContains(t, filesOnly, "You are in read-only mode")
}

func TestCompactHandlesSmallWindowAndCapsTranscript(t *testing.T) {
	small := &CompactPolicy{ContextTokens: 8000}
	require.Greater(t, small.threshold(16000), 0, "small context window must not yield negative threshold")

	var big []llm.Message
	for range 200 {
		big = append(big, llm.Message{Role: llm.RoleUser, Text: strings.Repeat("x", 3000)})
	}
	rendered := renderTranscript(big, 8192)
	require.Less(t, len(rendered), 9000)
	require.True(t, utf8.ValidString(rendered))
}

func TestOverflowRecoveryDoesNotBurnIteration(t *testing.T) {
	prov := &fakeProvider{turns: []*llm.Response{
		textTurn("first"),
	}}
	// First call overflows, second call is compaction summary, third call is
	// the retried turn. With MaxIterations=1, retrying must still succeed.
	calls := 0
	var p llm.Provider = providerFunc(func(_ context.Context, req llm.Request) (*llm.Response, error) {
		calls++
		switch calls {
		case 1:
			return nil, llm.ContextOverflow(errors.New("prompt is too long"))
		case 2:
			return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Text: "summary"}, StopReason: llm.StopEndTurn}, nil
		default:
			return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Text: "recovered"}, StopReason: llm.StopEndTurn}, nil
		}
	})
	_ = prov

	sess, err := NewSession(context.Background(), Setup{
		Provider: p,
		Kit:      mustKit(t),
		Grant:    Advisor,
		Prompt:   "test",
		Compact:  &CompactPolicy{ContextTokens: 10000, KeepRecent: 10},
		History: []llm.Message{
			{Role: llm.RoleUser, Text: "old question"},
			{Role: llm.RoleAssistant, Text: "old answer"},
		},
	}, Budget{MaxIterations: 1})
	require.NoError(t, err)
	defer sess.Close()

	require.NoError(t, sess.Send("new question"))
	var done Event
	for ev := range sess.Events() {
		if ev.Type == EventDone {
			done = ev
			break
		}
	}
	require.Equal(t, StopCauseComplete, done.Reason)
	require.Equal(t, 3, calls)
}

func TestUTF8ClippingNeverProducesInvalidUTF8(t *testing.T) {
	sample := strings.Repeat("🚀", 80) // 4-byte runes
	require.True(t, utf8.ValidString(Say(sample).summary()))
	require.True(t, utf8.ValidString(clipTo(sample, 17)))
	require.True(t, utf8.ValidString(clipLine(sample)))
}

// TestGrantAlgebraProperties verifies core authorization invariants across
// randomized Grants and Scopes.
func TestGrantAlgebraProperties(t *testing.T) {
	domains := []Domain{DomainRouting, DomainFunctions, DomainSchedules, DomainLogs, DomainWeb, DomainNotes, DomainAgents}
	f := func(seed int64) bool {
		rng := rand.New(rand.NewSource(seed))
		randomScopes := func() []Scope {
			n := rng.Intn(6)
			out := make([]Scope, 0, n)
			for range n {
				d := domains[rng.Intn(len(domains))]
				a := Access(rng.Intn(int(Full) + 1))
				out = append(out, Scope{Domain: d, Access: a})
			}
			return out
		}
		g := NewGrant("prop", randomScopes()...)
		extra := randomScopes()
		before := g.String()

		widened := g.Plus(extra...)
		if g.String() != before {
			return false // Plus mutated receiver
		}
		narrowed := widened.Minus(extra...)
		if widened.String() != g.Plus(extra...).String() {
			return false // Minus mutated receiver
		}
		if g.Empty() != (len(g.Scopes()) == 0) {
			return false
		}
		for _, s := range extra {
			if s.Access == 0 {
				continue
			}
			if !widened.Permits(s) || widened.Shortfall(s) != 0 {
				return false
			}
			if narrowed.Permits(s) && s.Access != 0 {
				return false
			}
		}
		return true
	}
	require.NoError(t, quick.Check(f, &quick.Config{MaxCount: 500}))
}

func TestRetryBackoffHonorsRetryAfterUnderSynctest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		started := time.Now()
		var secondAt time.Time
		prov := providerFunc(func(_ context.Context, _ llm.Request) (*llm.Response, error) {
			n := attempts.Add(1)
			if n == 1 {
				return nil, llm.RetryableAfter(errors.New("429"), 5*time.Second)
			}
			secondAt = time.Now()
			return &llm.Response{
				Message:    llm.Message{Role: llm.RoleAssistant, Text: "ok"},
				StopReason: llm.StopEndTurn,
			}, nil
		})
		sess, err := NewSession(context.Background(), Setup{
			Provider: prov,
			Kit:      mustKit(t),
			Grant:    Advisor,
			Prompt:   "test",
		}, DefaultBudget())
		require.NoError(t, err)
		defer sess.Close()

		require.NoError(t, sess.Send("hi"))
		for ev := range sess.Events() {
			if ev.Type == EventDone {
				require.Equal(t, StopCauseComplete, ev.Reason)
				break
			}
		}
		require.Equal(t, 5*time.Second, secondAt.Sub(started))
	})
}

func FuzzParseScope(f *testing.F) {
	f.Add("routing:change")
	f.Add("functions:see+change+run")
	f.Add("bad")
	f.Add(":see")
	f.Add("routing:unknown")
	f.Fuzz(func(t *testing.T, input string) {
		s, err := ParseScope(input)
		if err != nil {
			return
		}
		if err := s.valid(); err != nil {
			t.Fatalf("ParseScope(%q) returned invalid scope %v: %v", input, s, err)
		}
		roundTrip, err := ParseScope(s.String())
		if err != nil || roundTrip != s {
			t.Fatalf("ParseScope round-trip failed for %q -> %v -> %v (%v)", input, s, roundTrip, err)
		}
	})
}

func FuzzRestrictWildcard(f *testing.F) {
	f.Add("prod*", `{"ref":"prod-1"}`)
	f.Add("*secret*", "{\n\"k\":\"my-secret-val\"\n}")
	f.Add("", `{}`)
	f.Fuzz(func(t *testing.T, pattern, rawArgs string) {
		g := Restrict(ArgRule{Tool: "*", Field: "", Match: pattern, Reason: "blocked"})
		runner := g(func(context.Context, Call) Output { return Say("ok") })
		_ = runner(context.Background(), Call{Tool: "any", Args: json.RawMessage(rawArgs), Grant: Custodian})
	})
}

type providerFunc func(context.Context, llm.Request) (*llm.Response, error)

func (f providerFunc) Name() string { return "func" }
func (f providerFunc) Infer(ctx context.Context, req llm.Request) (*llm.Response, error) {
	return f(ctx, req)
}
