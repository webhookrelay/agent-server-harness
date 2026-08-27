// The tests that should accompany a new tool. Run it through the kit rather
// than calling Invoke directly, so the scope check and panic containment are
// part of what you exercise.
package example

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	harness "github.com/webhookrelay/agent-server-harness"
)

// call is the standard helper: build a one-tool kit, run it under a grant.
func call(t *testing.T, tool harness.Tool, args any, grant harness.Grant) harness.Output {
	t.Helper()
	kit, err := harness.NewKit([]harness.Tool{tool})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return kit.Run(context.Background(), harness.Call{
		Tool: tool.Name, Args: raw, Grant: grant,
	})
}

// Assert the scope, not the implementation. If someone widens this tool to
// See-only by accident, this is what catches it.
func TestUpdateBucketNeedsChange(t *testing.T) {
	tool := updateBucket(fakeAPI(t))

	if out := call(t, tool, map[string]string{"ref": "acme"}, harness.Advisor); !out.Refused {
		t.Fatal("an advisor grant was allowed to change routing")
	}
	if out := call(t, tool, map[string]string{"ref": "acme"}, harness.Assistant); out.Refused {
		t.Fatal("an assistant grant was refused a routing change")
	}
}

// A missing required argument must produce guidance, not a bare error.
func TestUpdateBucketGuidesOnBadArguments(t *testing.T) {
	out := call(t, updateBucket(fakeAPI(t)), map[string]string{}, harness.Assistant)
	if !out.Failed {
		t.Fatal("an empty ref was accepted")
	}
	if !strings.Contains(out.Body, "list") && !strings.Contains(out.Body, "List") {
		t.Errorf("failure should say what to do next, got: %s", out.Body)
	}
}

// The projection must not leak credentials. Worth asserting explicitly for any
// tool whose SDK type carries secrets.
func TestUpdateBucketDoesNotReturnCredentials(t *testing.T) {
	out := call(t, updateBucket(fakeAPIWithAuth(t, "s3cret")),
		map[string]string{"ref": "acme"}, harness.Assistant)

	if strings.Contains(out.Body, "s3cret") {
		t.Fatal("bucket credentials reached the model")
	}
}
