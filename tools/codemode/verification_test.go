package codemode

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	harness "github.com/webhookrelay/agent-server-harness"
)

func TestRefusalSurfacesMissingScopeFromCodeExecute(t *testing.T) {
	del := harness.Tool{
		Name: "delete_bucket", Purpose: "delete", Params: harness.NoParams(),
		Needs: harness.Need(harness.DomainRouting, harness.Drop),
		Invoke: func(context.Context, json.RawMessage) (harness.Output, error) {
			return harness.Say("deleted"), nil
		},
	}
	code := New(Options{Askable: harness.Custodian})
	kit, err := harness.NewKit([]harness.Tool{del}, code.Tools())
	require.NoError(t, err)
	code.Bind(kit)

	grant := harness.Assistant.Plus(harness.Need(Domain, harness.See|harness.Run))
	out := kit.Run(context.Background(), harness.Call{
		Tool:  "code_execute",
		Args:  json.RawMessage(`{"code":"return tools.delete_bucket({});"}`),
		Grant: grant,
	})
	require.True(t, out.Refused, "uncaught refusal inside code_execute must preserve Refused")
	require.Equal(t, harness.Need(harness.DomainRouting, harness.Drop), out.Missing)
}

func TestLogCaptureIsBounded(t *testing.T) {
	code := New(Options{})
	kit, err := harness.NewKit(code.Tools())
	require.NoError(t, err)
	code.Bind(kit)

	grant := harness.NewGrant("code", harness.Need(Domain, harness.See|harness.Run))
	out := kit.Run(context.Background(), harness.Call{
		Tool:  "code_execute",
		Args:  json.RawMessage(`{"code":"const s = 'x'.repeat(2000); for (let i = 0; i < 200; i++) console.log(s); return 'ok';"}`),
		Grant: grant,
	})
	require.False(t, out.Failed, out.Body)
	require.LessOrEqual(t, len(out.Body), code.opts.MaxResultBytes+256)
}

func TestCommentsMentioningAsyncOrAwaitAreAllowed(t *testing.T) {
	code := New(Options{})
	kit, err := harness.NewKit(code.Tools())
	require.NoError(t, err)
	code.Bind(kit)

	grant := harness.NewGrant("code", harness.Need(Domain, harness.See|harness.Run))
	out := kit.Run(context.Background(), harness.Call{
		Tool:  "code_execute",
		Args:  json.RawMessage(`{"code":"// no async or await needed\n/* await nothing */\nreturn 42;"}`),
		Grant: grant,
	})
	require.False(t, out.Failed, out.Body)
	require.Contains(t, out.Body, "42")
}
