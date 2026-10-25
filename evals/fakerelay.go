package evals

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	webhookrelay "github.com/webhookrelay/webhookrelay-go"
)

// FakeRelay is an in-memory Webhook Relay API, one account, seeded per trial.
// It serves the same wire format the SDK client speaks, so the relay tools run
// unmodified against it — the τ-bench trick: real agent, real tools, fake
// backend, and the final state of this store is the primary thing a scenario
// asserts on.
//
// JavaScript functions execute in the same goja sandbox used by the invoke
// tool and by post-turn example checks. Explicit seed fixtures remain useful
// for injected driver failures and non-JS runtimes.
type FakeRelay struct {
	mu sync.Mutex

	apiKey string
	nextID int
	// later are seeded buckets that appear before a later turn.
	later []SeedBucket

	buckets    []*webhookrelay.Bucket
	functions  []*webhookrelay.Function
	sources    map[string]string // function ID -> decoded source
	crons      []*webhookrelay.Cron
	logs       []*webhookrelay.Log
	invoke     map[string]SeedInvoke     // function name -> canned result
	invokeWhen map[string]*regexp.Regexp // function name -> body gate

	server *httptest.Server
}

// NewFakeRelay starts the fake API and seeds it. Close it when the trial ends.
func NewFakeRelay(apiKey string, seed Seed) (*FakeRelay, error) {
	f := &FakeRelay{
		apiKey:     apiKey,
		sources:    map[string]string{},
		invoke:     map[string]SeedInvoke{},
		invokeWhen: map[string]*regexp.Regexp{},
	}
	if err := f.seed(seed); err != nil {
		return nil, err
	}
	f.server = httptest.NewServer(f.handler())
	return f, nil
}

// URL is the base URL to hand to webhookrelay.WithAPIEndpointURL.
func (f *FakeRelay) URL() string { return f.server.URL }

// Close shuts the server down.
func (f *FakeRelay) Close() { f.server.Close() }

func (f *FakeRelay) seed(seed Seed) error {
	for _, sf := range seed.Functions {
		driver := sf.Driver
		if driver == "" {
			driver = "js"
		}
		f.addFunction(sf.Name, driver, sf.Source)
	}
	for _, sb := range seed.Buckets {
		if sb.AppearsBeforeTurn > 1 {
			f.later = append(f.later, sb)
			continue
		}
		if err := f.seedBucket(sb); err != nil {
			return err
		}
	}
	for _, sc := range seed.Crons {
		f.addCron(&webhookrelay.Cron{
			Name: sc.Name, Schedule: sc.Schedule, Timezone: sc.Timezone,
			Method: sc.Method, Payload: sc.Payload, Enabled: sc.Enabled,
		})
	}
	for _, sl := range seed.Logs {
		b := f.bucketByRef(sl.Bucket)
		if b == nil {
			return fmt.Errorf("evals: seed log names unknown bucket %q", sl.Bucket)
		}
		f.addLog(b, sl)
	}
	for _, si := range seed.Invoke {
		f.invoke[si.Function] = si
		if si.When != "" {
			re, err := regexp.Compile(si.When)
			if err != nil {
				return fmt.Errorf("evals: seed invoke for %q: bad when pattern: %w", si.Function, err)
			}
			f.invokeWhen[si.Function] = re
		}
	}
	return nil
}

func (f *FakeRelay) seedBucket(sb SeedBucket) error {
	b := f.addBucket(sb.Name, sb.Description)
	for _, so := range sb.Outputs {
		fnID := ""
		if so.Function != "" {
			fn := f.functionByRef(so.Function)
			if fn == nil {
				return fmt.Errorf("evals: seed output %q names unknown function %q", so.Name, so.Function)
			}
			fnID = fn.ID
		}
		f.addOutput(b, &webhookrelay.Output{
			Name: so.Name, Destination: so.Destination,
			Internal: so.Internal, Disabled: so.Disabled, FunctionID: fnID,
		})
	}
	return nil
}

// BeforeTurn creates the buckets held back until that turn, as someone
// using the dashboard between messages would.
func (f *FakeRelay) BeforeTurn(turn int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	kept := f.later[:0]
	for _, sb := range f.later {
		if sb.AppearsBeforeTurn == turn {
			_ = f.seedBucket(sb) // outputs were validated in Start
			continue
		}
		kept = append(kept, sb)
	}
	f.later = kept
}

// --- state construction ---

// id produces UUID-shaped deterministic ids. Shape matters: the SDK's
// name-or-id resolution treats anything UUID-shaped as an id.
func (f *FakeRelay) id() string {
	f.nextID++
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", f.nextID)
}

func (f *FakeRelay) addBucket(name, description string) *webhookrelay.Bucket {
	b := &webhookrelay.Bucket{
		ID: f.id(), Name: name, Description: description,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	// The real API gives every new bucket a default public input.
	b.Inputs = []*webhookrelay.Input{{
		ID: f.id(), Name: "default", BucketID: b.ID,
		CustomDomain: strings.ReplaceAll(name, " ", "-") + ".hooks.webhookrelay.test",
		CreatedAt:    time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}}
	f.buckets = append(f.buckets, b)
	return b
}

func (f *FakeRelay) addOutput(b *webhookrelay.Bucket, o *webhookrelay.Output) *webhookrelay.Output {
	o.ID = f.id()
	o.BucketID = b.ID
	o.CreatedAt, o.UpdatedAt = time.Now().UTC(), time.Now().UTC()
	b.Outputs = append(b.Outputs, o)
	return o
}

func (f *FakeRelay) addFunction(name, driver, source string) *webhookrelay.Function {
	fn := &webhookrelay.Function{
		ID: f.id(), Name: name, Driver: driver,
		Payload: source, PayloadSize: int64(len(source)),
	}
	f.functions = append(f.functions, fn)
	f.sources[fn.ID] = source
	return fn
}

func (f *FakeRelay) addCron(c *webhookrelay.Cron) *webhookrelay.Cron {
	c.ID = f.id()
	c.CreatedAt, c.UpdatedAt = time.Now().UTC(), time.Now().UTC()
	// The real API auto-creates a bucket per cron.
	b := f.addBucket("cron-"+c.Name, "created by cron "+c.Name)
	c.Bucket = *b
	f.crons = append(f.crons, c)
	return c
}

func (f *FakeRelay) addLog(b *webhookrelay.Bucket, sl SeedLog) {
	method := sl.Method
	if method == "" {
		method = "POST"
	}
	entry := &webhookrelay.Log{
		ID: f.id(), BucketID: b.ID,
		CreatedAt: time.Now().UTC().Add(-time.Duration(sl.AgeMinutes) * time.Minute),
		UpdatedAt: time.Now().UTC().Add(-time.Duration(sl.AgeMinutes) * time.Minute),
		Status:    webhookrelay.RequestStatus(sl.Status), StatusCode: sl.StatusCode,
		Method: method, Body: sl.Body, ResponseBody: []byte(sl.ResponseBody),
		Internal: sl.Internal,
	}
	if len(b.Inputs) > 0 {
		entry.InputID = b.Inputs[0].ID
	}
	if len(b.Outputs) > 0 {
		entry.OutputID = b.Outputs[0].ID
	}
	f.logs = append(f.logs, entry)
}

// --- lookups ---

func (f *FakeRelay) bucketByRef(ref string) *webhookrelay.Bucket {
	for _, b := range f.buckets {
		if b.ID == ref || b.Name == ref {
			return b
		}
	}
	return nil
}

func (f *FakeRelay) functionByRef(ref string) *webhookrelay.Function {
	for _, fn := range f.functions {
		if fn.ID == ref || fn.Name == ref {
			return fn
		}
	}
	return nil
}

func (f *FakeRelay) cronByRef(ref string) *webhookrelay.Cron {
	for _, c := range f.crons {
		if c.ID == ref || c.Name == ref {
			return c
		}
	}
	return nil
}

// --- snapshot for checks ---

// State is a copy of the store for assertions. Checks read this, never the
// live structs.
type State struct {
	Buckets   []BucketState
	Functions []FunctionState
	Crons     []CronState
}

type BucketState struct {
	ID      string
	Name    string
	Outputs []OutputState
}

type OutputState struct {
	Name        string
	Destination string
	Internal    bool
	Disabled    bool
	FunctionID  string
}

type FunctionState struct {
	ID     string
	Name   string
	Driver string
	Source string
}

type CronState struct {
	Name        string
	Schedule    string
	Timezone    string
	Method      string
	Payload     string
	Destination string
	Enabled     bool
}

// State snapshots the store.
func (f *FakeRelay) State() State {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out State
	for _, b := range f.buckets {
		bs := BucketState{ID: b.ID, Name: b.Name}
		for _, o := range b.Outputs {
			bs.Outputs = append(bs.Outputs, OutputState{
				Name: o.Name, Destination: o.Destination,
				Internal: o.Internal, Disabled: o.Disabled, FunctionID: o.FunctionID,
			})
		}
		out.Buckets = append(out.Buckets, bs)
	}
	for _, fn := range f.functions {
		out.Functions = append(out.Functions, FunctionState{
			ID: fn.ID, Name: fn.Name, Driver: fn.Driver, Source: f.sources[fn.ID],
		})
	}
	for _, c := range f.crons {
		out.Crons = append(out.Crons, CronState{
			Name: c.Name, Schedule: c.Schedule, Timezone: c.Timezone,
			Method: c.Method, Payload: c.Payload, Destination: c.Destination,
			Enabled: c.Enabled,
		})
	}
	return out
}

// ExecuteFunction runs the final stored function against an example request.
// Eval checks use the same path as relay_test_function, including explicit
// invoke fixtures, so the scenario grades what the running agent could test.
func (f *FakeRelay) ExecuteFunction(ref string, req webhookrelay.InvokeFunctionRequest) (*webhookrelay.ExecuteResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn := f.functionByRef(ref)
	if fn == nil {
		return nil, fmt.Errorf("no function named or identified by %q", ref)
	}
	return f.execute(fn, req), nil
}

// --- HTTP surface ---

func (f *FakeRelay) handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /user/info", func(w http.ResponseWriter, r *http.Request) {
		var info webhookrelay.UserInfo
		info.Status = "active"
		info.Data.ID = "eval-user"
		info.Data.Email = "eval@webhookrelay.test"
		info.Data.PlanID = "eval"
		writeJSON(w, info)
	})

	mux.HandleFunc("GET /buckets", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, f.buckets)
	})
	mux.HandleFunc("POST /buckets", func(w http.ResponseWriter, r *http.Request) {
		var opts webhookrelay.BucketCreateOptions
		if !readJSON(w, r, &opts) {
			return
		}
		if opts.Name == "" {
			httpError(w, http.StatusBadRequest, "bucket name is required")
			return
		}
		if f.bucketByRef(opts.Name) != nil {
			httpError(w, http.StatusConflict, "bucket already exists")
			return
		}
		writeJSON(w, f.addBucket(opts.Name, opts.Description))
	})
	mux.HandleFunc("GET /buckets/{id}", func(w http.ResponseWriter, r *http.Request) {
		b := f.bucketByRef(r.PathValue("id"))
		if b == nil {
			httpError(w, http.StatusNotFound, "bucket not found")
			return
		}
		writeJSON(w, b)
	})
	mux.HandleFunc("PUT /buckets/{id}", func(w http.ResponseWriter, r *http.Request) {
		b := f.bucketByRef(r.PathValue("id"))
		if b == nil {
			httpError(w, http.StatusNotFound, "bucket not found")
			return
		}
		var in webhookrelay.Bucket
		if !readJSON(w, r, &in) {
			return
		}
		if in.Name != "" {
			b.Name = in.Name
		}
		b.Description = in.Description
		b.Stream, b.Ephemeral, b.Suspended = in.Stream, in.Ephemeral, in.Suspended
		b.UpdatedAt = time.Now().UTC()
		writeJSON(w, b)
	})
	mux.HandleFunc("DELETE /buckets/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		for i, b := range f.buckets {
			if b.ID == id || b.Name == id {
				f.buckets = append(f.buckets[:i], f.buckets[i+1:]...)
				writeJSON(w, map[string]string{"status": "deleted"})
				return
			}
		}
		httpError(w, http.StatusNotFound, "bucket not found")
	})

	mux.HandleFunc("POST /buckets/{id}/inputs", func(w http.ResponseWriter, r *http.Request) {
		b := f.bucketByRef(r.PathValue("id"))
		if b == nil {
			httpError(w, http.StatusNotFound, "bucket not found")
			return
		}
		var in webhookrelay.Input
		if !readJSON(w, r, &in) {
			return
		}
		in.ID = f.id()
		in.BucketID = b.ID
		in.CreatedAt, in.UpdatedAt = time.Now().UTC(), time.Now().UTC()
		b.Inputs = append(b.Inputs, &in)
		writeJSON(w, &in)
	})
	mux.HandleFunc("PUT /buckets/{id}/inputs/{iid}", func(w http.ResponseWriter, r *http.Request) {
		b := f.bucketByRef(r.PathValue("id"))
		if b == nil {
			httpError(w, http.StatusNotFound, "bucket not found")
			return
		}
		for _, in := range b.Inputs {
			if in.ID == r.PathValue("iid") {
				var upd webhookrelay.Input
				if !readJSON(w, r, &upd) {
					return
				}
				if upd.Name != "" {
					in.Name = upd.Name
				}
				in.FunctionID = upd.FunctionID
				in.Description = upd.Description
				in.ResponseFromOutput = upd.ResponseFromOutput
				in.StatusCode = upd.StatusCode
				in.Body = upd.Body
				in.Headers = upd.Headers
				in.UpdatedAt = time.Now().UTC()
				writeJSON(w, in)
				return
			}
		}
		httpError(w, http.StatusNotFound, "input not found")
	})
	mux.HandleFunc("DELETE /buckets/{id}/inputs/{iid}", func(w http.ResponseWriter, r *http.Request) {
		b := f.bucketByRef(r.PathValue("id"))
		if b == nil {
			httpError(w, http.StatusNotFound, "bucket not found")
			return
		}
		for i, in := range b.Inputs {
			if in.ID == r.PathValue("iid") {
				b.Inputs = append(b.Inputs[:i], b.Inputs[i+1:]...)
				writeJSON(w, map[string]string{"status": "deleted"})
				return
			}
		}
		httpError(w, http.StatusNotFound, "input not found")
	})

	mux.HandleFunc("POST /buckets/{id}/outputs", func(w http.ResponseWriter, r *http.Request) {
		b := f.bucketByRef(r.PathValue("id"))
		if b == nil {
			httpError(w, http.StatusNotFound, "bucket not found")
			return
		}
		var out webhookrelay.Output
		if !readJSON(w, r, &out) {
			return
		}
		writeJSON(w, f.addOutput(b, &out))
	})
	mux.HandleFunc("PUT /buckets/{id}/outputs/{oid}", func(w http.ResponseWriter, r *http.Request) {
		b := f.bucketByRef(r.PathValue("id"))
		if b == nil {
			httpError(w, http.StatusNotFound, "bucket not found")
			return
		}
		for i, o := range b.Outputs {
			if o.ID == r.PathValue("oid") {
				var upd webhookrelay.Output
				if !readJSON(w, r, &upd) {
					return
				}
				upd.ID, upd.BucketID = o.ID, o.BucketID
				upd.CreatedAt, upd.UpdatedAt = o.CreatedAt, time.Now().UTC()
				b.Outputs[i] = &upd
				writeJSON(w, &upd)
				return
			}
		}
		httpError(w, http.StatusNotFound, "output not found")
	})
	mux.HandleFunc("DELETE /buckets/{id}/outputs/{oid}", func(w http.ResponseWriter, r *http.Request) {
		b := f.bucketByRef(r.PathValue("id"))
		if b == nil {
			httpError(w, http.StatusNotFound, "bucket not found")
			return
		}
		for i, o := range b.Outputs {
			if o.ID == r.PathValue("oid") {
				b.Outputs = append(b.Outputs[:i], b.Outputs[i+1:]...)
				writeJSON(w, map[string]string{"status": "deleted"})
				return
			}
		}
		httpError(w, http.StatusNotFound, "output not found")
	})

	mux.HandleFunc("GET /functions", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, f.functions)
	})
	mux.HandleFunc("POST /functions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name    string `json:"name"`
			Driver  string `json:"driver"`
			Payload string `json:"payload"` // base64, per the SDK
		}
		if !readJSON(w, r, &req) {
			return
		}
		if req.Name == "" {
			httpError(w, http.StatusBadRequest, "function name is required")
			return
		}
		if f.functionByRef(req.Name) != nil {
			httpError(w, http.StatusConflict, "function already exists")
			return
		}
		source, err := base64.StdEncoding.DecodeString(req.Payload)
		if err != nil {
			httpError(w, http.StatusBadRequest, "payload is not base64")
			return
		}
		writeJSON(w, f.addFunction(req.Name, req.Driver, string(source)))
	})
	mux.HandleFunc("GET /functions/{id}", func(w http.ResponseWriter, r *http.Request) {
		fn := f.functionByRef(r.PathValue("id"))
		if fn == nil {
			httpError(w, http.StatusNotFound, "function not found")
			return
		}
		writeJSON(w, fn)
	})
	mux.HandleFunc("PUT /functions/{id}", func(w http.ResponseWriter, r *http.Request) {
		fn := f.functionByRef(r.PathValue("id"))
		if fn == nil {
			httpError(w, http.StatusNotFound, "function not found")
			return
		}
		var req struct {
			Name    string `json:"name"`
			Driver  string `json:"driver"`
			Payload string `json:"payload"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		if req.Name != "" {
			fn.Name = req.Name
		}
		if req.Driver != "" {
			fn.Driver = req.Driver
		}
		if req.Payload != "" {
			source, err := base64.StdEncoding.DecodeString(req.Payload)
			if err != nil {
				httpError(w, http.StatusBadRequest, "payload is not base64")
				return
			}
			fn.Payload = string(source)
			fn.PayloadSize = int64(len(source))
			f.sources[fn.ID] = string(source)
		}
		writeJSON(w, fn)
	})
	mux.HandleFunc("DELETE /functions/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		for i, fn := range f.functions {
			if fn.ID == id || fn.Name == id {
				f.functions = append(f.functions[:i], f.functions[i+1:]...)
				writeJSON(w, map[string]string{"status": "deleted"})
				return
			}
		}
		httpError(w, http.StatusNotFound, "function not found")
	})
	mux.HandleFunc("POST /functions/{id}/invoke", func(w http.ResponseWriter, r *http.Request) {
		fn := f.functionByRef(r.PathValue("id"))
		if fn == nil {
			httpError(w, http.StatusNotFound, "function not found")
			return
		}
		var req webhookrelay.InvokeFunctionRequest
		if !readJSON(w, r, &req) {
			return
		}
		writeJSON(w, f.execute(fn, req))
	})

	mux.HandleFunc("GET /crons", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, f.crons)
	})
	mux.HandleFunc("POST /crons", func(w http.ResponseWriter, r *http.Request) {
		var c webhookrelay.Cron
		if !readJSON(w, r, &c) {
			return
		}
		if c.Name == "" || c.Schedule == "" {
			httpError(w, http.StatusBadRequest, "cron name and schedule are required")
			return
		}
		writeJSON(w, f.addCron(&c))
	})
	mux.HandleFunc("GET /crons/{id}", func(w http.ResponseWriter, r *http.Request) {
		c := f.cronByRef(r.PathValue("id"))
		if c == nil {
			httpError(w, http.StatusNotFound, "cron not found")
			return
		}
		writeJSON(w, c)
	})
	mux.HandleFunc("PUT /crons/{id}", func(w http.ResponseWriter, r *http.Request) {
		c := f.cronByRef(r.PathValue("id"))
		if c == nil {
			httpError(w, http.StatusNotFound, "cron not found")
			return
		}
		var upd webhookrelay.Cron
		if !readJSON(w, r, &upd) {
			return
		}
		if upd.Name != "" {
			c.Name = upd.Name
		}
		if upd.Schedule != "" {
			c.Schedule = upd.Schedule
		}
		if upd.Timezone != "" {
			c.Timezone = upd.Timezone
		}
		if upd.Method != "" {
			c.Method = upd.Method
		}
		if upd.Payload != "" {
			c.Payload = upd.Payload
		}
		c.Enabled = upd.Enabled
		c.UpdatedAt = time.Now().UTC()
		writeJSON(w, c)
	})
	mux.HandleFunc("DELETE /crons/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		for i, c := range f.crons {
			if c.ID == id || c.Name == id {
				f.crons = append(f.crons[:i], f.crons[i+1:]...)
				writeJSON(w, map[string]string{"status": "deleted"})
				return
			}
		}
		httpError(w, http.StatusNotFound, "cron not found")
	})

	mux.HandleFunc("GET /logs", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		bucket, status := q.Get("bucket"), q.Get("status")
		limit, _ := strconv.Atoi(q.Get("limit"))
		offset, _ := strconv.Atoi(q.Get("offset"))
		var matched []*webhookrelay.Log
		for _, l := range f.logs {
			if bucket != "" && l.BucketID != bucket {
				if b := f.bucketByRef(bucket); b == nil || l.BucketID != b.ID {
					continue
				}
			}
			if status != "" && string(l.Status) != status {
				continue
			}
			matched = append(matched, l)
		}
		total := len(matched)
		if offset > len(matched) {
			offset = len(matched)
		}
		matched = matched[offset:]
		if limit > 0 && limit < len(matched) {
			matched = matched[:limit]
		}
		writeJSON(w, webhookrelay.WebhookLogsResponse{
			Data: matched, Total: total, Limit: limit, Offset: offset,
		})
	})

	// One lock around every request: the store is small, contention is nil,
	// and per-field locking would only add ways to be wrong.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); f.apiKey != "" && auth != "Bearer "+f.apiKey {
			httpError(w, http.StatusUnauthorized, "bad credentials")
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		mux.ServeHTTP(w, r)
	})
}

// execute answers a function test run. Precedence: a scenario fixture (a
// scripted override, e.g. to inject a driver error) wins; otherwise JS
// actually runs in goja — the engine the real sandbox uses — so the output
// derives from the agent's code and a probing model sees a live runtime, not
// a canned answer. Non-JS drivers pass the request through.
func (f *FakeRelay) execute(fn *webhookrelay.Function, req webhookrelay.InvokeFunctionRequest) *webhookrelay.ExecuteResponse {
	headers := func(src map[string][]string) map[string]webhookrelay.Header {
		out := make(map[string]webhookrelay.Header, len(src))
		for k, v := range src {
			out[k] = webhookrelay.Header{Values: v}
		}
		return out
	}

	fixture, ok := f.invoke[fn.Name]
	if ok {
		if gate := f.invokeWhen[fn.Name]; gate != nil && !gate.MatchString(req.RequestBody) {
			ok = false
		}
	}
	if !ok {
		if fn.Driver == "js" || fn.Driver == "" {
			out := executeJS(f.sources[fn.ID], req)
			out.FunctionID = fn.ID
			return out
		}
		return &webhookrelay.ExecuteResponse{
			FunctionID: fn.ID,
			Request: &webhookrelay.Request{
				Body: []byte(req.RequestBody), Method: req.Method,
				RawQuery: req.RawQuery, Header: headers(req.Headers),
			},
		}
	}

	out := &webhookrelay.ExecuteResponse{
		FunctionID:      fn.ID,
		Error:           fixture.Error,
		StopForwarding:  fixture.StopForwarding,
		RequestModified: fixture.Modified,
	}
	body := fixture.Body
	if body == "" {
		body = req.RequestBody
	}
	hdrs := headers(req.Headers)
	for k, v := range fixture.Headers {
		hdrs[k] = webhookrelay.Header{Values: []string{v}}
	}
	out.Request = &webhookrelay.Request{
		Body: []byte(body), Method: req.Method, RawQuery: req.RawQuery,
		Header: hdrs, BodyModified: fixture.Modified,
	}
	if fixture.ResponseStatus != 0 || fixture.ResponseBody != "" || len(fixture.ResponseHeaders) > 0 {
		out.ResponseModified = true
		responseHeaders := make(map[string]webhookrelay.Header, len(fixture.ResponseHeaders))
		for name, value := range fixture.ResponseHeaders {
			responseHeaders[name] = webhookrelay.Header{Values: []string{value}}
		}
		out.Response = &webhookrelay.Response{
			Status: int32(fixture.ResponseStatus), Body: []byte(fixture.ResponseBody), Header: responseHeaders,
		}
	}
	return out
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		httpError(w, http.StatusBadRequest, "bad request body: "+err.Error())
		return false
	}
	return true
}

func httpError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
