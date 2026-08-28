package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/harnesstest"
)

func TestSteerEndpointContinuesTheActiveEventStream(t *testing.T) {
	started := make(chan struct{})
	slow := harness.Tool{
		Name: "slow", Purpose: "Wait until a human changes the active request.", Params: harness.NoParams(),
		Needs: harness.Need(harness.DomainRouting, harness.See),
		Invoke: func(ctx context.Context, _ json.RawMessage) (harness.Output, error) {
			close(started)
			<-ctx.Done()
			return harness.Output{}, ctx.Err()
		},
	}
	kit, err := harness.NewKit([]harness.Tool{slow})
	require.NoError(t, err)
	provider := harnesstest.Script(
		harnesstest.ToolCall("slow-1", "slow", `{}`),
		harnesstest.Text("continued with the new instruction"),
	)
	session, err := harness.NewSession(t.Context(), harness.Setup{
		Provider: provider, Kit: kit, Grant: harness.Advisor, Prompt: "test",
	}, harness.DefaultBudget())
	require.NoError(t, err)
	defer session.Close()
	require.NoError(t, session.Send("old instruction"))
	<-started

	registry := newSessionRegistry()
	entry := &activeSession{session: session}
	registry.add("active", entry)
	req := httptest.NewRequest(http.MethodPost, "/sessions/active/steer",
		bytes.NewBufferString(`{"prompt":"use the completed work and change direction"}`))
	req.SetPathValue("id", "active")
	recorder := httptest.NewRecorder()
	steerHandler(registry).ServeHTTP(recorder, req)
	require.Equal(t, http.StatusAccepted, recorder.Code)

	var causes []harness.StopCause
	deadline := time.After(5 * time.Second)
	for len(causes) < 2 {
		select {
		case event := <-session.Events():
			if event.Type == harness.EventDone {
				causes = append(causes, event.Reason)
				if len(causes) == 1 {
					require.True(t, entry.consumeSteer(), "the SSE handler would have closed before the steered turn")
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for the canceled and steered turns")
		}
	}
	require.Equal(t, []harness.StopCause{harness.StopCauseCanceled, harness.StopCauseComplete}, causes)
}

func TestControlEndpointsDoNotGuessSessions(t *testing.T) {
	registry := newSessionRegistry()
	for _, handler := range []http.HandlerFunc{cancelHandler(registry), steerHandler(registry)} {
		req := httptest.NewRequest(http.MethodPost, "/sessions/missing/control", bytes.NewBufferString(`{"prompt":"x"}`))
		req.SetPathValue("id", "missing")
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		require.Equal(t, http.StatusNotFound, recorder.Code)
	}
}
