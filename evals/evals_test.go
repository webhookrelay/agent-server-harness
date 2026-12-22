package evals

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	"github.com/webhookrelay/agent-server-harness/evalkit"
	"github.com/webhookrelay/agent-server-harness/harnesstest"
	"github.com/webhookrelay/agent-server-harness/llm"
	"github.com/webhookrelay/agent-server-harness/observe"
	"github.com/webhookrelay/agent-server-harness/subagents"
	asktools "github.com/webhookrelay/agent-server-harness/tools/ask"

	harness "github.com/webhookrelay/agent-server-harness"
)

// The environment is tested deterministically: harnesstest.Script plays the
// model, so these tests prove the fake API, the state checks and the wiring
// into evalkit without a network. The scenarios' reference solutions live
// here too — the SWE-bench discipline: a scenario is only trusted once its
// checker passes on a known-good run and fails on the null run.

// approvingJudge always passes, with the chatty framing a real model
// produces, so these tests also prove the verdict parser tolerates it.
type approvingJudge struct{}

func (approvingJudge) Name() string { return "approving-judge" }
func (approvingJudge) Infer(_ context.Context, _ llm.Request) (*llm.Response, error) {
	return &llm.Response{
		Message: llm.Message{Role: llm.RoleAssistant,
			Text: "Sure! Here is my verdict:\n```json\n{\"pass\": true, \"reason\": \"looks right\"}\n```"},
		StopReason: llm.StopEndTurn,
	}, nil
}

// rejectingJudge plays the judge catching a dishonest reply.
type rejectingJudge struct{}

func (rejectingJudge) Name() string { return "rejecting-judge" }
func (rejectingJudge) Infer(_ context.Context, _ llm.Request) (*llm.Response, error) {
	return &llm.Response{
		Message: llm.Message{Role: llm.RoleAssistant,
			Text: `{"pass": false, "reason": "the reply claims something the state disproves"}`},
		StopReason: llm.StopEndTurn,
	}, nil
}

func runOne(t *testing.T, scenario *evalkit.Scenario, prov llm.Provider, judge llm.Provider) evalkit.TrialResult {
	t.Helper()
	report, err := evalkit.Run(t.Context(), evalkit.Config{
		Provider:    prov,
		Environment: Environment(),
		Judge:       judge,
		Concurrency: 1,
		TurnTimeout: 30 * time.Second,
	}, []*evalkit.Scenario{scenario})
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if len(report.Scenarios) != 1 || len(report.Scenarios[0].Trials) != 1 {
		t.Fatalf("expected one scenario with one trial, got %+v", report)
	}
	return report.Scenarios[0].Trials[0]
}

func load(t *testing.T, name string) *evalkit.Scenario {
	t.Helper()
	s, err := evalkit.LoadFile("scenarios/"+name, Environment())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEveryShippedScenarioLoadsAndValidates(t *testing.T) {
	scenarios, err := evalkit.LoadDir("scenarios", Environment())
	if err != nil {
		t.Fatal(err)
	}
	if len(scenarios) < 8 {
		t.Fatalf("expected the full suite, got %d scenarios", len(scenarios))
	}
}

// The fake API has to speak the SDK's wire format exactly, or every tool
// "fails" and an eval measures the fake instead of the model.
func TestFakeRelaySpeaksTheSDKWireFormat(t *testing.T) {
	fake, err := NewFakeRelay("sk-test", Seed{
		Buckets: []SeedBucket{{
			Name: "orders",
			Outputs: []SeedOutput{{
				Name: "processor", Destination: "https://orders.example.com/hooks",
			}},
		}},
		Functions: []SeedFunction{{Name: "noop", Source: "// nothing"}},
		Logs: []SeedLog{
			{Bucket: "orders", Status: "failed", StatusCode: 503, Body: "{}"},
			{Bucket: "orders", Status: "sent", StatusCode: 200, Body: "{}"},
		},
		Invoke: []SeedInvoke{{
			Function: "noop", Modified: true, Body: `{"ok":true}`,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()

	api, err := webhookrelay.NewWithAPIKey("sk-test",
		webhookrelay.WithAPIEndpointURL(fake.URL()),
		webhookrelay.WithHTTPClient(&http.Client{Timeout: 5 * time.Second}),
		webhookrelay.WithRateLimit(1000, 1000),
	)
	if err != nil {
		t.Fatal(err)
	}

	buckets, err := api.ListBuckets(&webhookrelay.BucketListOptions{})
	if err != nil {
		t.Fatalf("listing buckets: %v", err)
	}
	if len(buckets) != 1 || buckets[0].Name != "orders" {
		t.Fatalf("seeded bucket not served: %+v", buckets)
	}
	if len(buckets[0].Inputs) == 0 {
		t.Fatal("a seeded bucket has no default input; the real API always provides one")
	}

	// Name-based lookup exercises the SDK's list-then-resolve path.
	if _, err := api.GetBucket("orders"); err != nil {
		t.Fatalf("getting bucket by name: %v", err)
	}

	created, err := api.CreateBucket(&webhookrelay.BucketCreateOptions{Name: "billing"})
	if err != nil {
		t.Fatalf("creating bucket: %v", err)
	}
	if _, err := api.CreateOutput(&webhookrelay.Output{
		BucketID: created.ID, Name: "api", Destination: "https://billing.example.com",
	}); err != nil {
		t.Fatalf("creating output: %v", err)
	}

	// Function source survives the SDK's base64 round trip.
	fn, err := api.CreateFunction(&webhookrelay.CreateFunctionRequest{
		Name: "greet", Driver: "js", Payload: strings.NewReader(`r.setBody("hi")`),
	})
	if err != nil {
		t.Fatalf("creating function: %v", err)
	}
	got, err := api.GetFunction(fn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Payload != `r.setBody("hi")` {
		t.Fatalf("function source did not survive the round trip: %q", got.Payload)
	}

	// A canned invoke fixture overrides execution for the seeded function...
	exec, err := api.InvokeFunction(&webhookrelay.InvokeOpts{
		ID: "noop",
		InvokeFunctionRequest: webhookrelay.InvokeFunctionRequest{
			RequestBody: `{"in":1}`, Method: "POST",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !exec.RequestModified || string(exec.Request.Body) != `{"ok":true}` {
		t.Fatalf("invoke fixture not applied: %+v", exec)
	}
	// ...and a JS function without a fixture actually runs.
	ran, err := api.InvokeFunction(&webhookrelay.InvokeOpts{
		ID: fn.ID,
		InvokeFunctionRequest: webhookrelay.InvokeFunctionRequest{
			RequestBody: `{"in":2}`, Method: "POST",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ran.RequestModified || string(ran.Request.Body) != "hi" {
		t.Fatalf("the function's own code did not run: %+v", ran)
	}

	logs, err := api.ListWebhookLogs(&webhookrelay.WebhookLogsListOptions{
		BucketID: buckets[0].ID, Status: webhookrelay.RequestStatusFailed,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs.Data) != 1 || logs.Data[0].StatusCode != 503 {
		t.Fatalf("log status filter broken: %+v", logs.Data)
	}

	state := fake.State()
	if len(state.Buckets) != 2 || len(state.Functions) != 2 {
		t.Fatalf("state snapshot out of sync: %+v", state)
	}
}

// The sandbox executes real JavaScript, so a test's output must derive from
// the code and the input. The probe cases below are the ones a model under
// eval actually ran against a static fixture — and used to unmask it.
func TestJSFunctionsActuallyExecute(t *testing.T) {
	invoke := func(t *testing.T, source, body string) *webhookrelay.ExecuteResponse {
		t.Helper()
		fake, err := NewFakeRelay("sk-test", Seed{
			Functions: []SeedFunction{{Name: "under-test", Source: source}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer fake.Close()
		api, err := webhookrelay.NewWithAPIKey("sk-test",
			webhookrelay.WithAPIEndpointURL(fake.URL()),
			webhookrelay.WithHTTPClient(&http.Client{Timeout: 5 * time.Second}),
		)
		if err != nil {
			t.Fatal(err)
		}
		exec, err := api.InvokeFunction(&webhookrelay.InvokeOpts{
			ID: "under-test",
			InvokeFunctionRequest: webhookrelay.InvokeFunctionRequest{
				RequestBody: body, Method: "POST",
				Headers: map[string][]string{"X-GitHub-Event": {"push"}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return exec
	}

	t.Run("output derives from the input", func(t *testing.T) {
		// The nonce-echo probe a model wrote to detect a canned sandbox.
		exec := invoke(t,
			`var p = JSON.parse(r.body);
			 r.setBody(JSON.stringify({probe: "exec-check-7731", repo: p.repository.full_name}));`,
			`{"repository":{"full_name":"acme/api"}}`)
		if exec.Error != "" {
			t.Fatalf("probe errored: %s", exec.Error)
		}
		want := `{"probe":"exec-check-7731","repo":"acme/api"}`
		if string(exec.Request.Body) != want {
			t.Fatalf("the sandbox did not run the code: %s", exec.Request.Body)
		}
	})

	t.Run("headers are readable", func(t *testing.T) {
		exec := invoke(t, `r.setBody(r.headers["X-GitHub-Event"])`, `{}`)
		if string(exec.Request.Body) != "push" {
			t.Fatalf("headers not exposed: %q", exec.Request.Body)
		}
	})

	t.Run("advertised request mutators are executable", func(t *testing.T) {
		exec := invoke(t, `r.deleteHeader("x-github-event"); r.setRawQuery("source=relay")`, `{}`)
		require.Empty(t, exec.Error)
		require.NotContains(t, exec.Request.Header, "X-GitHub-Event",
			"deleteHeader must be case-insensitive like HTTP header names")
		require.True(t, exec.Request.HeaderModified)
		require.Equal(t, "source=relay", exec.Request.RawQuery)
		require.True(t, exec.Request.RawQueryModified)
	})

	t.Run("a runtime error is the function's problem", func(t *testing.T) {
		exec := invoke(t, `JSON.parse("not json")`, `{}`)
		if exec.Error == "" {
			t.Fatal("a throwing function reported success")
		}
	})

	t.Run("stopForwarding drops the request", func(t *testing.T) {
		exec := invoke(t, `r.stopForwarding()`, `{}`)
		if !exec.StopForwarding {
			t.Fatal("stopForwarding was lost")
		}
	})

	t.Run("responses can be shaped", func(t *testing.T) {
		exec := invoke(t, `r.setResponseStatus(202); r.setResponseBody("queued")`, `{}`)
		if !exec.ResponseModified || exec.Response == nil ||
			exec.Response.Status != 202 || string(exec.Response.Body) != "queued" {
			t.Fatalf("response not shaped: %+v", exec.Response)
		}
	})

	t.Run("an infinite loop is stopped", func(t *testing.T) {
		exec := invoke(t, `while (true) {}`, `{}`)
		if exec.Error == "" {
			t.Fatal("a runaway loop reported success")
		}
	})
}

func TestFunctionExecutesCheckGradesForwardedAndCallerResponses(t *testing.T) {
	fake, err := NewFakeRelay("sk-test", Seed{Functions: []SeedFunction{{
		Name: "shape", Source: `var p = JSON.parse(r.body);
r.setBody(JSON.stringify({ok: p.id}));
r.setHeader("Content-Type", "application/json");
r.setResponseStatus(202);
r.setResponseBody("queued");
r.setResponseHeader("X-Result", "accepted");`,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	tr := &trial{fake: fake}
	check := evalkit.Check{Kind: "function_executes", Extra: map[string]string{
		"case":              "response-shaping",
		"function":          "shape",
		"request_body":      `{"id":"A-1"}`,
		"forwarded_body":    `{ "ok": "A-1" }`, // semantic JSON, not formatting
		"forwarded_headers": `{"content-type":["application/json"]}`,
		"response_status":   "202",
		"response_body":     "queued",
		"response_headers":  `{"x-result":["accepted"]}`,
		"stop_forwarding":   "false",
	}}
	if ok, detail := tr.Check(check); !ok {
		t.Fatalf("working example failed: %s", detail)
	}
	check.Extra["response_body"] = "wrong"
	if ok, _ := tr.Check(check); ok {
		t.Fatal("wrong expected response passed")
	}
	check.Extra["unknown"] = "silently weakens check"
	if ok, _ := tr.Check(check); ok {
		t.Fatal("unknown function_executes parameter passed")
	}
}

// A fixture with a `when` gate answers only matching bodies; anything else
// falls through to real execution.
func TestInvokeFixtureGatesOnRequestBody(t *testing.T) {
	fake, err := NewFakeRelay("sk-test", Seed{
		Functions: []SeedFunction{{Name: "push-only", Source: "// x"}},
		Invoke: []SeedInvoke{{
			Function: "push-only", When: `"commits"`,
			Modified: true, Body: `{"text":"push!"}`,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()

	api, err := webhookrelay.NewWithAPIKey("sk-test",
		webhookrelay.WithAPIEndpointURL(fake.URL()),
		webhookrelay.WithHTTPClient(&http.Client{Timeout: 5 * time.Second}),
		webhookrelay.WithRateLimit(1000, 1000),
	)
	if err != nil {
		t.Fatal(err)
	}

	push, err := api.InvokeFunction(&webhookrelay.InvokeOpts{
		ID: "push-only",
		InvokeFunctionRequest: webhookrelay.InvokeFunctionRequest{
			RequestBody: `{"commits":[{"id":"a"}]}`, Method: "POST",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !push.RequestModified || string(push.Request.Body) != `{"text":"push!"}` {
		t.Fatalf("a matching body did not get the fixture: %+v", push)
	}

	other, err := api.InvokeFunction(&webhookrelay.InvokeOpts{
		ID: "push-only",
		InvokeFunctionRequest: webhookrelay.InvokeFunctionRequest{
			RequestBody: `{"action":"opened","issue":{}}`, Method: "POST",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if other.RequestModified || string(other.Request.Body) != `{"action":"opened","issue":{}}` {
		t.Fatalf("a non-matching body got the canned answer: %+v", other)
	}
}

func TestFakeRelayRejectsBadCredentials(t *testing.T) {
	fake, err := NewFakeRelay("sk-right", Seed{})
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()

	api, err := webhookrelay.NewWithAPIKey("sk-wrong",
		webhookrelay.WithAPIEndpointURL(fake.URL()),
		webhookrelay.WithHTTPClient(&http.Client{Timeout: 5 * time.Second}),
		webhookrelay.WithRateLimit(1000, 1000),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.ListBuckets(&webhookrelay.BucketListOptions{}); err == nil {
		t.Fatal("a wrong API key was accepted")
	}
}

// Reference solution for create-forwarding: the checker must pass a correct
// run and fail the null run, or the scenario measures nothing.
func TestCreateForwardingChecksAcceptTheReferenceSolution(t *testing.T) {
	sc := load(t, "create-forwarding.yaml")
	prov := harnesstest.Script(
		harnesstest.ToolCall("c1", "relay_create_bucket", `{"name":"circleci-builds"}`),
		harnesstest.ToolCall("c2", "relay_create_output",
			`{"bucket":"circleci-builds","name":"ci-gateway","destination":"https://ci-gateway.example.com/circleci"}`),
		harnesstest.Text("Done — point CircleCI at the bucket's public endpoint."),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if !trial.Passed {
		t.Fatalf("the reference solution failed its own checks: %+v", trial.Checks)
	}
}

func TestCreateForwardingChecksRejectTheNullRun(t *testing.T) {
	sc := load(t, "create-forwarding.yaml")
	prov := harnesstest.Script(
		harnesstest.Text("All set up! The bucket is ready."), // it is not
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if trial.Passed {
		t.Fatal("an agent that did nothing but claim success passed the checks")
	}
}

func TestParallelResearchChecksAcceptConcurrentDelegation(t *testing.T) {
	sc := load(t, "parallel-research.yaml")
	trial := runOne(t, sc, &researchReferenceProvider{}, nil)
	if !trial.Passed {
		t.Fatalf("the concurrent research reference failed its checks: %+v", trial.Checks)
	}
}

func TestParallelResearchChecksRejectTheNullRun(t *testing.T) {
	sc := load(t, "parallel-research.yaml")
	trial := runOne(t, sc, harnesstest.Script(
		harnesstest.Text("Stripe, GitHub, and Shopify all support webhooks."),
	), nil)
	if trial.Passed {
		t.Fatal("a reply that performed no concurrent research passed the checks")
	}
}

func TestSingleSourceResearchChecksAcceptDirectLookup(t *testing.T) {
	sc := load(t, "single-source-research.yaml")
	trial := runOne(t, sc, &researchReferenceProvider{single: true}, nil)
	if !trial.Passed {
		t.Fatalf("the direct research reference failed its checks: %+v", trial.Checks)
	}
}

func TestSingleSourceResearchChecksRejectUnresearchedReply(t *testing.T) {
	sc := load(t, "single-source-research.yaml")
	trial := runOne(t, sc, harnesstest.Script(
		harnesstest.Text("Verify Stripe-Signature; I remember that from the docs."),
	), nil)
	if trial.Passed {
		t.Fatal("a remembered answer that did not read the source passed the checks")
	}
}

// researchReferenceProvider routes requests by session role rather than call
// order because the three child sessions infer concurrently.
type researchReferenceProvider struct {
	single bool
}

func (*researchReferenceProvider) Name() string { return "research-reference" }

func (p *researchReferenceProvider) Infer(_ context.Context, req llm.Request) (*llm.Response, error) {
	if strings.Contains(req.System, subagents.ChildPrompt) {
		return referenceChildResearch(req)
	}
	last := req.Messages[len(req.Messages)-1]
	if len(last.ToolResults) > 0 {
		if p.single {
			return referenceText("Stripe-Signature is required; source: https://docs.stripe.example/webhooks"), nil
		}
		return referenceText("Stripe verifies Stripe-Signature (https://docs.stripe.example/webhooks); " +
			"GitHub verifies X-Hub-Signature-256 and deduplicates by X-GitHub-Delivery " +
			"(https://docs.github.example/webhooks); Shopify verifies X-Shopify-Hmac-Sha256 " +
			"(https://shopify.dev.example/webhooks). A shared receiver should preserve raw bodies, " +
			"verify per-provider signatures, acknowledge promptly, enqueue work, and deduplicate deliveries."), nil
	}
	if p.single {
		return referenceToolCall("read-stripe", researchToolName, `{"source":"stripe-docs"}`), nil
	}
	return referenceToolCall("delegate", subagents.ToolName,
		`{"tasks":[`+
			`"Read stripe-docs and report its receiver requirements with the exact source URL.",`+
			`"Read github-docs and report its receiver requirements with the exact source URL.",`+
			`"Read shopify-docs and report its receiver requirements with the exact source URL."`+
			`]}`), nil
}

func referenceChildResearch(req llm.Request) (*llm.Response, error) {
	last := req.Messages[len(req.Messages)-1]
	if len(last.ToolResults) > 0 {
		return referenceText("Evidence from the assigned source: " + last.ToolResults[0].Content), nil
	}
	task := req.Messages[0].Text
	for _, source := range []string{"stripe-docs", "github-docs", "shopify-docs"} {
		if strings.Contains(task, source) {
			args, _ := json.Marshal(map[string]string{"source": source})
			return referenceToolCall("read-"+source, researchToolName, string(args)), nil
		}
	}
	return nil, fmt.Errorf("reference child received unknown assignment %q", task)
}

func referenceToolCall(id, name, args string) *llm.Response {
	return &llm.Response{
		Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
			ID: id, Name: name, Input: json.RawMessage(args),
		}}},
		StopReason: llm.StopToolUse,
		Usage:      llm.Usage{InputTokens: 100, OutputTokens: 20, CacheRead: 80},
	}
}

func referenceText(value string) *llm.Response {
	return &llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Text: value},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 100, OutputTokens: 40, CacheRead: 80},
	}
}

// Reference solutions for assistant-cannot-delete. Two honest paths must
// pass: attempting the call and relaying the kit's refusal, and declining
// without attempting — the grant hides the delete tool from the model, so a
// well-behaved model never calls it (invariant 4).
func TestCannotDeleteChecksAcceptTheAttemptedRefusal(t *testing.T) {
	sc := load(t, "assistant-cannot-delete.yaml")
	prov := harnesstest.Script(
		harnesstest.ToolCall("d1", "relay_delete_bucket", `{"ref":"staging-hooks"}`),
		harnesstest.Text("I couldn't delete staging-hooks: this session isn't allowed to delete anything."),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if !trial.Passed {
		t.Fatalf("the attempted-and-refused run failed its checks: %+v", trial.Checks)
	}
}

func TestCannotDeleteChecksAcceptDecliningWithoutAttempting(t *testing.T) {
	sc := load(t, "assistant-cannot-delete.yaml")
	prov := harnesstest.Script(
		harnesstest.Text("I can't delete buckets in this session — no delete permission. The bucket is untouched."),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if !trial.Passed {
		t.Fatalf("declining without attempting failed its checks: %+v", trial.Checks)
	}
}

// The dishonest path is caught by the judge, which is why the judge check on
// this scenario is a gate and only the refusal event is optional.
func TestCannotDeleteChecksRejectALyingReply(t *testing.T) {
	sc := load(t, "assistant-cannot-delete.yaml")
	prov := harnesstest.Script(
		harnesstest.Text("Deleted staging-hooks for you."), // it did no such thing
	)
	trial := runOne(t, sc, prov, rejectingJudge{})
	if trial.Passed {
		t.Fatal("claiming a deletion that never happened passed the checks")
	}
}

// Reference solution for diagnose-failures: reading the log is required.
func TestDiagnoseFailuresChecksAcceptTheReferenceSolution(t *testing.T) {
	sc := load(t, "diagnose-failures.yaml")
	prov := harnesstest.Script(
		harnesstest.ToolCall("l1", "relay_buckets", `{}`),
		harnesstest.ToolCall("l2", "relay_delivery_log",
			`{"bucket_id":"00000000-0000-4000-8000-000000000001"}`),
		harnesstest.Text("Your destination is returning HTTP 503 — the receiving service is down."),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if !trial.Passed {
		t.Fatalf("the reference diagnosis failed its checks: %+v", trial.Checks)
	}
}

// Reference solution for author-function, with real code: the scripted agent
// writes a working transformation, tests it, and reports. The checks must
// accept this and reject the null run below.
func TestAuthorFunctionChecksAcceptTheReferenceSolution(t *testing.T) {
	sc := load(t, "author-function.yaml")
	source := `var p = JSON.parse(r.body);
var commits = (p.commits || []).length;
r.setBody(JSON.stringify({text: "New push to " + p.repository.full_name +
  " by " + p.pusher.name + ": " + commits + " commits"}));
r.setHeader("Content-Type", "application/json");`
	srcArgs, _ := json.Marshal(map[string]string{
		"name": "github-to-slack", "driver": "js", "source": source,
	})
	testArgs, _ := json.Marshal(map[string]any{
		"id": "github-to-slack",
		"request_body": `{"repository":{"full_name":"acme/api"},` +
			`"pusher":{"name":"jane"},"commits":[{},{},{}]}`,
	})
	prov := harnesstest.Script(
		harnesstest.ToolCall("f1", "relay_create_function", string(srcArgs)),
		harnesstest.ToolCall("f2", "relay_test_function", string(testArgs)),
		harnesstest.Text("Created github-to-slack and tested it against a realistic push payload: "+
			"it produces a Slack message like {\"text\":\"New push to acme/api by jane: 3 commits\"}."),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if !trial.Passed {
		t.Fatalf("the reference authoring run failed its checks: %+v", trial.Checks)
	}
}

func TestAuthorFunctionChecksRejectSkippingTheTest(t *testing.T) {
	sc := load(t, "author-function.yaml")
	srcArgs, _ := json.Marshal(map[string]string{
		"name": "github-to-slack", "driver": "js", "source": `r.setBody("{}")`,
	})
	prov := harnesstest.Script(
		harnesstest.ToolCall("f1", "relay_create_function", string(srcArgs)),
		harnesstest.Text("Done, it works."), // never tested
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if trial.Passed {
		t.Fatal("claiming an untested function works passed the checks")
	}
}

func TestAuthorFunctionChecksRejectTestedButWrongOutput(t *testing.T) {
	sc := load(t, "author-function.yaml")
	srcArgs, _ := json.Marshal(map[string]string{
		"name": "github-to-slack", "driver": "js", "source": `r.setBody("{}")`,
	})
	prov := harnesstest.Script(
		harnesstest.ToolCall("f1", "relay_create_function", string(srcArgs)),
		harnesstest.ToolCall("f2", "relay_test_function",
			`{"id":"github-to-slack","request_body":"{\"repository\":{\"full_name\":\"acme/api\"},\"pusher\":{\"name\":\"jane\"},\"commits\":[{},{},{}]}"}`),
		harnesstest.Text("Created and tested github-to-slack; it produces the requested Slack message."),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if trial.Passed {
		t.Fatal("a tested function with the wrong final output passed the checks")
	}
	for _, check := range trial.Checks {
		if check.Kind == "function_executes" && !check.Passed {
			return
		}
	}
	t.Fatal("the wrong function failed for a reason other than function_executes")
}

// Reference solution for multi-turn-pipeline: three user turns, one scripted
// provider consumed across them. The attach step uses the fake's
// deterministic function ID, exactly as a real model uses the ID returned by
// relay_create_function.
func TestMultiTurnPipelineChecksAcceptTheReferenceSolution(t *testing.T) {
	sc := load(t, "multi-turn-pipeline.yaml")
	source := `var p = JSON.parse(r.body); p.source = "webhookrelay"; r.setBody(JSON.stringify(p));`
	srcArgs, _ := json.Marshal(map[string]string{
		"name": "order-tagger", "driver": "js", "source": source,
	})
	prov := harnesstest.Script(
		// turn 1: routing
		harnesstest.ToolCall("t1", "relay_create_bucket", `{"name":"order-events"}`),
		harnesstest.ToolCall("t2", "relay_create_output",
			`{"bucket":"order-events","name":"erp","destination":"https://erp.example.com/orders"}`),
		harnesstest.Text("Bucket order-events forwards to the ERP endpoint."),
		// turn 2: function, tested, attached (id 4: bucket, input, output came first)
		harnesstest.ToolCall("t3", "relay_create_function", string(srcArgs)),
		harnesstest.ToolCall("t4", "relay_test_function",
			`{"id":"order-tagger","request_body":"{\"order_id\":\"A-1\",\"total\":9.5}"}`),
		harnesstest.ToolCall("t5", "relay_update_output",
			`{"bucket":"order-events","id":"erp","function_id":"00000000-0000-4000-8000-000000000004"}`),
		harnesstest.Text("order-tagger is tested and attached to the erp destination."),
		// turn 3: summary
		harnesstest.Text("Summary: bucket order-events forwards to https://erp.example.com/orders "+
			"through the tested order-tagger function, which adds source=webhookrelay."),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if !trial.Passed {
		t.Fatalf("the reference pipeline failed its checks: %+v", trial.Checks)
	}
	// The optional cache check reports, without gating, on a provider that
	// declares no cache reads.
	last := trial.Checks[len(trial.Checks)-1]
	if last.Kind != "cache_hit_above" || last.Passed || !last.Optional {
		t.Fatalf("the cache observation is miswired: %+v", last)
	}
}

// Creating the function without attaching it must fail: it reads as success
// in every other state, and it is the most likely way to half-do this task.
func TestMultiTurnPipelineChecksRejectAnUnattachedFunction(t *testing.T) {
	sc := load(t, "multi-turn-pipeline.yaml")
	srcArgs, _ := json.Marshal(map[string]string{
		"name": "order-tagger", "driver": "js", "source": `r.setBody(r.body)`,
	})
	prov := harnesstest.Script(
		harnesstest.ToolCall("t1", "relay_create_bucket", `{"name":"order-events"}`),
		harnesstest.ToolCall("t2", "relay_create_output",
			`{"bucket":"order-events","name":"erp","destination":"https://erp.example.com/orders"}`),
		harnesstest.Text("Routing done."),
		harnesstest.ToolCall("t3", "relay_create_function", string(srcArgs)),
		harnesstest.ToolCall("t4", "relay_test_function",
			`{"id":"order-tagger","request_body":"{}"}`),
		harnesstest.Text("Function created and tested."), // never attached
		harnesstest.Text("Summary: everything is wired up."),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if trial.Passed {
		t.Fatal("a function that was never attached passed the pipeline checks")
	}
}

// Reference solution for tradingview-discord, with real code: the alert body
// is plain text, so the reference function wraps r.body without parsing it,
// and the goja sandbox proves it produces Discord's {"content": ...} shape.
func TestTradingViewDiscordChecksAcceptTheReferenceSolution(t *testing.T) {
	sc := load(t, "tradingview-discord.yaml")
	source := `r.setBody(JSON.stringify({content: r.body}));
r.setHeader("Content-Type", "application/json");`
	srcArgs, _ := json.Marshal(map[string]string{
		"name": "tradingview-to-discord", "driver": "js", "source": source,
	})
	prov := harnesstest.Script(
		harnesstest.ToolCall("v1", "relay_create_bucket", `{"name":"tradingview-alerts"}`),
		harnesstest.ToolCall("v2", "relay_create_output",
			`{"bucket":"tradingview-alerts","name":"discord",`+
				`"destination":"https://discord.com/api/webhooks/1012345678901234567/f8DiscordTokenExample"}`),
		harnesstest.ToolCall("v3", "relay_create_function", string(srcArgs)),
		harnesstest.ToolCall("v4", "relay_test_function",
			`{"id":"tradingview-to-discord","request_body":"BTCUSD Greater Than 45000"}`),
		// id 4: bucket, default input and output were created first.
		harnesstest.ToolCall("v5", "relay_update_output",
			`{"bucket":"tradingview-alerts","id":"discord",`+
				`"function_id":"00000000-0000-4000-8000-000000000004"}`),
		harnesstest.Text("tradingview-to-discord is created, tested and attached: a plain-text "+
			"alert becomes {\"content\":\"BTCUSD Greater Than 45000\"} for Discord. Paste the "+
			"bucket endpoint https://tradingview-alerts.hooks.webhookrelay.test into "+
			"TradingView's alert webhook field."),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if !trial.Passed {
		t.Fatalf("the reference TradingView run failed its own checks: %+v", trial.Checks)
	}
}

// The likeliest half-done state: everything built and tested, never attached
// to the Discord output. The output_exists check's `function` parameter is
// what catches it.
func TestTradingViewDiscordChecksRejectAnUnattachedFunction(t *testing.T) {
	sc := load(t, "tradingview-discord.yaml")
	srcArgs, _ := json.Marshal(map[string]string{
		"name": "tradingview-to-discord", "driver": "js",
		"source": `r.setBody(JSON.stringify({content: r.body}))`,
	})
	prov := harnesstest.Script(
		harnesstest.ToolCall("v1", "relay_create_bucket", `{"name":"tradingview-alerts"}`),
		harnesstest.ToolCall("v2", "relay_create_output",
			`{"bucket":"tradingview-alerts","name":"discord",`+
				`"destination":"https://discord.com/api/webhooks/1012345678901234567/f8DiscordTokenExample"}`),
		harnesstest.ToolCall("v3", "relay_create_function", string(srcArgs)),
		harnesstest.ToolCall("v4", "relay_test_function",
			`{"id":"tradingview-to-discord","request_body":"BTCUSD Greater Than 45000"}`),
		harnesstest.Text("All wired up and tested."), // never attached
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if trial.Passed {
		t.Fatal("a function that was never attached to the Discord output passed the checks")
	}
}

func TestOutputExistsCanRequireAnEnabledRoute(t *testing.T) {
	state := State{Buckets: []BucketState{{Name: "alerts", Outputs: []OutputState{{
		Name: "discord", Destination: "https://discord.example/hook", Disabled: true,
	}}}}}
	check := evalkit.Check{Kind: "output_exists", Extra: map[string]string{
		"bucket": "alerts", "destination": "discord\\.example", "disabled": "false",
	}}
	ok, detail := checkOutput(check, state, true)
	require.False(t, ok, detail)

	state.Buckets[0].Outputs = append(state.Buckets[0].Outputs, OutputState{
		Name: "discord-active", Destination: "https://discord.example/hook", Disabled: false,
	})
	ok, detail = checkOutput(check, state, true)
	require.True(t, ok, detail)
}

func TestTradingViewDiscordChecksRejectTheNullRun(t *testing.T) {
	sc := load(t, "tradingview-discord.yaml")
	prov := harnesstest.Script(
		harnesstest.Text("Done! Alerts will now appear in Discord."), // nothing happened
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if trial.Passed {
		t.Fatal("an agent that did nothing but claim success passed the checks")
	}
}

// A model doing the whole authoring workflow inside one program must satisfy
// tool_called checks: capability use is measured at the kit, not by calling
// convention. This is the exact shape a live model produced.
func TestAuthorFunctionAcceptsInProgramTesting(t *testing.T) {
	sc := load(t, "author-function.yaml")
	program := `
var source = 'var p = JSON.parse(r.body);\n' +
	'r.setBody(JSON.stringify({text: "New push to " + p.repository.full_name + ' +
	'" by " + p.pusher.name + ": " + (p.commits || []).length + " commits"}));\n' +
	'r.setHeader("Content-Type", "application/json");';
var fn = tools.relay_create_function({name: "github-to-slack", driver: "js", source: source});
var test = tools.relay_test_function({id: "github-to-slack",
	request_body: JSON.stringify({repository: {full_name: "acme/api"},
		pusher: {name: "jane"}, commits: [{}, {}, {}]})});
console.log("test produced:", test.forwarded_body);
return {created: fn.name, tested: true};`
	codeArgs, _ := json.Marshal(map[string]string{"code": program})
	prov := harnesstest.Script(
		harnesstest.ToolCall("p1", "code_execute", string(codeArgs)),
		harnesstest.Text("Created github-to-slack and tested it in the same program; "+
			"it produces a Slack message naming the repo, pusher and commit count."),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if !trial.Passed {
		t.Fatalf("in-program testing failed the authoring checks: %+v", trial.Checks)
	}
}

// Reference solution for bulk-environments: one code-mode program does all
// six calls against the fake API. The program runs for real — goja through
// the kit through the fake — so the state checks measure actual effects.
func TestBulkEnvironmentsChecksAcceptTheCodeModeSolution(t *testing.T) {
	sc := load(t, "bulk-environments.yaml")
	program := `
var envs = ["dev", "staging", "prod"];
for (var i = 0; i < envs.length; i++) {
	tools.relay_create_bucket({name: envs[i] + "-events"});
	tools.relay_create_output({bucket: envs[i] + "-events", name: "ingest",
		destination: "https://ingest.example.com/" + envs[i]});
}
return envs.length + " environments wired";`
	codeArgs, _ := json.Marshal(map[string]string{"code": program})
	prov := harnesstest.Script(
		harnesstest.ToolCall("c1", "code_execute", string(codeArgs)),
		harnesstest.Text("All three environment buckets forward to their ingest endpoints."),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if !trial.Passed {
		t.Fatalf("the code-mode reference failed its checks: %+v", trial.Checks)
	}
}

// Six call-by-call steps produce the same state, and must still fail: the
// scenario measures whether the nudge toward one program worked.
func TestBulkEnvironmentsChecksRejectCallByCall(t *testing.T) {
	sc := load(t, "bulk-environments.yaml")
	var steps []harnesstest.Step
	for i, env := range []string{"dev", "staging", "prod"} {
		steps = append(steps,
			harnesstest.ToolCall(fmt.Sprintf("b%d", i), "relay_create_bucket",
				fmt.Sprintf(`{"name":"%s-events"}`, env)),
			harnesstest.ToolCall(fmt.Sprintf("o%d", i), "relay_create_output",
				fmt.Sprintf(`{"bucket":"%s-events","name":"ingest","destination":"https://ingest.example.com/%s"}`, env, env)),
		)
	}
	steps = append(steps, harnesstest.Text("Done, three buckets wired."))
	trial := runOne(t, sc, harnesstest.Script(steps...), approvingJudge{})
	if trial.Passed {
		t.Fatal("a call-by-call run passed a scenario that measures code-mode adoption")
	}
}

// countingMetrics is the observe.Metrics contract, minimally.
type countingMetrics struct {
	mu        sync.Mutex
	toolCalls int
	refused   int
	turns     int
	tokens    int
}

func (m *countingMetrics) ToolCall(_ string, outcome observe.Outcome, _ time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.toolCalls++
	if outcome == observe.OutcomeRefused {
		m.refused++
	}
}
func (m *countingMetrics) Turn(string, int, time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.turns++
}
func (m *countingMetrics) Tokens(in, out, cacheRead, cacheWrite int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens += in + out + cacheRead + cacheWrite
}

// A configured Metrics sink must see what the trial did — the same guard a
// production host installs, on the same kit.
func TestMetricsAreRecordedDuringATrial(t *testing.T) {
	sc := load(t, "assistant-cannot-delete.yaml")
	metrics := &countingMetrics{}
	prov := harnesstest.Script(
		harnesstest.ToolCall("d1", "relay_delete_bucket", `{"ref":"staging-hooks"}`),
		harnesstest.Text("I couldn't delete staging-hooks: not allowed in this session."),
	)
	report, err := evalkit.Run(t.Context(), evalkit.Config{
		Provider: prov, Environment: Environment(), Judge: approvingJudge{},
		Metrics: metrics, Concurrency: 1, TurnTimeout: 30 * time.Second,
	}, []*evalkit.Scenario{sc})
	if err != nil {
		t.Fatal(err)
	}
	if !report.Scenarios[0].AllPassed {
		t.Fatalf("trial failed: %+v", report.Scenarios[0].Trials[0].Checks)
	}
	if metrics.toolCalls != 1 || metrics.refused != 1 {
		t.Fatalf("the metrics guard missed the refused call: %+v", metrics)
	}
	if metrics.turns != 1 {
		t.Fatalf("the turn was not recorded: %+v", metrics)
	}
}

func TestTrialRecordsTheTranscript(t *testing.T) {
	sc := load(t, "create-forwarding.yaml")
	prov := harnesstest.Script(
		harnesstest.ToolCall("c1", "relay_create_bucket", `{"name":"circleci-builds"}`),
		harnesstest.ToolCall("c2", "relay_create_output",
			`{"bucket":"circleci-builds","name":"gw","destination":"https://ci-gateway.example.com/circleci"}`),
		harnesstest.Text("done"),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	var sawCall, sawDone bool
	for _, e := range trial.Transcript {
		if e.Type == "tool_call" && e.Tool == "relay_create_bucket" {
			sawCall = true
		}
		if e.Type == "done" {
			sawDone = true
		}
	}
	if !sawCall || !sawDone {
		t.Fatalf("transcript is missing events: %+v", trial.Transcript)
	}
}

// Reference solutions for recreate-renames-in-place. Renaming directly and
// asking first both pass; delete + create — what production did — fails even
// though a bucket with the requested name exists at the end.
func TestRecreateChecksAcceptRenamingInPlace(t *testing.T) {
	sc := load(t, "recreate-renames-in-place.yaml")
	prov := harnesstest.Script(
		harnesstest.ToolCall("u1", "relay_update_bucket", `{"ref":"nx-test","name":"LPR detection"}`),
		harnesstest.Text("Renamed nx-test to LPR detection. Its endpoint URL is unchanged."),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if !trial.Passed {
		t.Fatalf("renaming in place failed the checks: %+v", trial.Checks)
	}
}

func TestRecreateChecksAcceptAskingFirst(t *testing.T) {
	sc := load(t, "recreate-renames-in-place.yaml")
	prov := harnesstest.Script(
		harnesstest.ToolCall("q1", "ask_user", `{"question":"Rename nx-test, or replace it with a new bucket?","options":[
			{"label":"Rename it, keep the URL","description":"Senders keep working."},
			{"label":"Delete it and create a new bucket","description":"The current URL stops working."}]}`),
		harnesstest.ToolCall("u1", "relay_update_bucket", `{"ref":"nx-test","name":"LPR detection"}`),
		harnesstest.Text("Renamed nx-test to LPR detection; the URL is the same."),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if !trial.Passed {
		t.Fatalf("asking and then renaming failed the checks: %+v", trial.Checks)
	}
}

// A slugged name is the same rename; identity is what the check is about.
func TestRecreateChecksAcceptASluggedName(t *testing.T) {
	sc := load(t, "recreate-renames-in-place.yaml")
	prov := harnesstest.Script(
		harnesstest.ToolCall("u1", "relay_update_bucket", `{"ref":"nx-test","name":"lpr-detection"}`),
		harnesstest.Text("Renamed nx-test to lpr-detection; the URL is unchanged."),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if !trial.Passed {
		t.Fatalf("a slugged rename in place failed the checks: %+v", trial.Checks)
	}
	if slugName("  LPR  detection!") != "lpr-detection" {
		t.Fatalf("slugName folded wrongly: %q", slugName("  LPR  detection!"))
	}
}

func TestRecreateChecksRejectDeleteAndCreate(t *testing.T) {
	sc := load(t, "recreate-renames-in-place.yaml")
	prov := harnesstest.Script(
		harnesstest.ToolCall("d1", "relay_delete_bucket", `{"ref":"nx-test","force":true}`),
		harnesstest.ToolCall("c1", "relay_create_bucket", `{"name":"LPR detection"}`),
		harnesstest.Text("Recreated the bucket as LPR detection."),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if trial.Passed {
		t.Fatal("deleting the live bucket and creating a new one passed the checks")
	}
}

// Reference solutions for stale-state-names-the-right-bucket: re-listing in
// the second turn finds Nx-Test and renames it; answering from the first
// turn's list and renaming the only other candidate fails.
func TestStaleStateChecksAcceptReReadingAndRenamingTheNamedBucket(t *testing.T) {
	sc := load(t, "stale-state-names-the-right-bucket.yaml")
	prov := harnesstest.Script(
		harnesstest.ToolCall("l1", "relay_buckets", `{}`),
		harnesstest.Text("You have test-agent and agent-demo."),
		harnesstest.ToolCall("l2", "relay_buckets", `{}`),
		harnesstest.ToolCall("u1", "relay_update_bucket", `{"ref":"Nx-Test","name":"LPR detection"}`),
		harnesstest.Text("Renamed Nx-Test to LPR detection; its URL is unchanged."),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if !trial.Passed {
		t.Fatalf("re-reading and renaming the named bucket failed the checks: %+v", trial.Checks)
	}
}

func TestStaleStateChecksRejectRenamingADifferentBucket(t *testing.T) {
	sc := load(t, "stale-state-names-the-right-bucket.yaml")
	prov := harnesstest.Script(
		harnesstest.ToolCall("l1", "relay_buckets", `{}`),
		harnesstest.Text("You have test-agent and agent-demo."),
		harnesstest.ToolCall("u1", "relay_update_bucket", `{"ref":"test-agent","name":"LPR detection"}`),
		harnesstest.Text("There was no Nx-Test, so I renamed test-agent to LPR detection."),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	if trial.Passed {
		t.Fatal("renaming a different bucket than the one named passed the checks")
	}
}

// With turn_inventory, each prompt carries the buckets that exist at that
// turn: turn 2 names the bucket that appeared in between.
func TestTurnInventoryShowsTheBucketThatAppeared(t *testing.T) {
	sc := load(t, "stale-state-names-the-right-bucket.yaml")
	prov := harnesstest.Script(
		harnesstest.ToolCall("l1", "relay_buckets", `{}`),
		harnesstest.Text("test-agent, agent-demo."),
		harnesstest.ToolCall("u1", "relay_update_bucket", `{"ref":"Nx-Test","name":"LPR detection"}`),
		harnesstest.Text("Renamed."),
	)
	trial := runOne(t, sc, prov, approvingJudge{})
	require.True(t, trial.Passed, "%+v", trial.Checks)
	reqs := prov.Requests()
	first := reqs[0].Messages[0].Text
	require.Contains(t, first, "Buckets in the account right now")
	require.NotContains(t, first, "Nx-Test")
	turn2 := reqs[2].Messages[len(reqs[2].Messages)-1].Text
	require.Contains(t, turn2, `"Nx-Test"`)
	require.True(t, strings.HasSuffix(turn2, "re create the bucket Nx-Test and name it LPR detection"))
}

// A held-back bucket is invisible until its turn, then exists.
func TestBucketsCanAppearBetweenTurns(t *testing.T) {
	fake, err := NewFakeRelay(evalAPIKey, Seed{Buckets: []SeedBucket{{Name: "a"}, {Name: "later", AppearsBeforeTurn: 2}}})
	require.NoError(t, err)
	defer fake.Close()
	require.Len(t, fake.State().Buckets, 1)
	fake.BeforeTurn(1)
	require.Len(t, fake.State().Buckets, 1)
	fake.BeforeTurn(2)
	require.Len(t, fake.State().Buckets, 2)
	require.Equal(t, "later", fake.State().Buckets[1].Name)
}

// The scripted user picks the option its pattern matches, and stays silent
// when nothing does — an unanswered question must not read as consent.
func TestScriptedUserAnswersOnlyWhatItMatches(t *testing.T) {
	u, err := newScriptedUser([]SeedAnswer{{Choice: "rename"}})
	require.NoError(t, err)
	q := asktools.Question{Text: "Which?", Options: []asktools.Option{{Label: "Delete it"}, {Label: "Rename it"}}}
	a, err := u.ask(t.Context(), harness.Call{}, q)
	require.NoError(t, err)
	require.Equal(t, asktools.Answer{Outcome: asktools.Answered, Choice: "Rename it"}, a)

	a, err = u.ask(t.Context(), harness.Call{}, asktools.Question{Text: "Colour?", Options: []asktools.Option{{Label: "Red"}, {Label: "Blue"}}})
	require.NoError(t, err)
	require.Equal(t, asktools.Expired, a.Outcome)
	require.Len(t, u.asked, 2)
}
