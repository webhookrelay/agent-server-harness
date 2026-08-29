package evals

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dop251/goja"
	webhookrelay "github.com/webhookrelay/webhookrelay-go"
)

// jsTimeout bounds one function execution. The real sandbox has its own
// limit; here anything slow is a runaway loop the model wrote.
const jsTimeout = 2 * time.Second

// executeJS runs a transformation function's source against a request, in the
// same engine (goja) the real Webhook Relay sandbox uses.
//
// This exists because a static fixture cannot survive a rigorous model: given
// canned invoke results, models under eval probed with a second payload, saw
// the identical answer, wrote a nonce-echoing function to prove code was not
// executing, and honestly reported their work untested. The only fixture that
// convinces a good tester is actually running the code.
//
// The exposed surface mirrors the documented function API — r.body /
// r.headers / r.method / r.path to read, r.setBody / r.setHeader /
// r.deleteHeader / r.setMethod / r.setPath / r.setRawQuery to rewrite,
// r.setResponseBody / r.setResponseStatus / r.setResponseHeader to answer,
// r.stopForwarding() to drop, cfg.get for secrets — close enough
// for grading the write-test-fix workflow, without claiming byte-for-byte
// parity with the production runtime.
func executeJS(source string, req webhookrelay.InvokeFunctionRequest) (out *webhookrelay.ExecuteResponse) {
	state := &jsState{
		body:            req.RequestBody,
		method:          req.Method,
		query:           req.RawQuery,
		headers:         map[string]string{},
		responseHeaders: map[string]string{},
	}
	for name, values := range req.Headers {
		if len(values) > 0 {
			state.headers[name] = values[0]
		}
	}

	out = &webhookrelay.ExecuteResponse{}
	defer func() {
		// A crash in the interpreter must read like a function error, not
		// take down the fake API: the model should see it and fix its code.
		if r := recover(); r != nil {
			out.Error = fmt.Sprintf("function crashed: %v", r)
		}
	}()

	vm := goja.New()

	timer := time.AfterFunc(jsTimeout, func() {
		vm.Interrupt("execution took too long; is there an infinite loop?")
	})
	defer timer.Stop()

	if err := bindRuntime(vm, state); err != nil {
		out.Error = err.Error()
		return out
	}

	if _, err := vm.RunString(source); err != nil {
		var exc *goja.Exception
		if errors.As(err, &exc) {
			// The thrown value, not goja's wrapper: "TypeError: x is not a
			// function" is what the model can act on.
			out.Error = exc.Value().String()
		} else {
			out.Error = err.Error()
		}
	}

	return state.result(out)
}

type jsState struct {
	body    string
	method  string
	path    string
	query   string
	headers map[string]string

	bodyModified    bool
	methodModified  bool
	pathModified    bool
	queryModified   bool
	headersModified bool

	responseBody    string
	responseStatus  int64
	responseHeaders map[string]string
	responseSet     bool

	stopForwarding bool
}

func bindRuntime(vm *goja.Runtime, s *jsState) error {
	r := vm.NewObject()
	headers := vm.NewObject()
	for name, value := range s.headers {
		_ = headers.Set(name, value)
	}
	sets := []error{
		r.Set("body", s.body),
		r.Set("method", s.method),
		r.Set("path", s.path),
		r.Set("rawQuery", s.query),
		r.Set("query", s.query),
		r.Set("headers", headers),
		r.Set("setBody", func(v goja.Value) {
			s.body = v.String()
			s.bodyModified = true
		}),
		r.Set("setHeader", func(name, value string) {
			s.headers[name] = value
			s.headersModified = true
		}),
		r.Set("deleteHeader", func(name string) {
			for existing := range s.headers {
				if strings.EqualFold(existing, name) {
					delete(s.headers, existing)
				}
			}
			s.headersModified = true
		}),
		r.Set("setMethod", func(m string) {
			s.method = m
			s.methodModified = true
		}),
		r.Set("setPath", func(p string) {
			s.path = p
			s.pathModified = true
		}),
		r.Set("setRawQuery", func(q string) {
			s.query = q
			s.queryModified = true
		}),
		r.Set("setResponseBody", func(v goja.Value) {
			s.responseBody = v.String()
			s.responseSet = true
		}),
		r.Set("setResponseStatus", func(code int64) {
			s.responseStatus = code
			s.responseSet = true
		}),
		r.Set("setResponseHeader", func(name, value string) {
			s.responseHeaders[name] = value
			s.responseSet = true
		}),
		r.Set("stopForwarding", func() { s.stopForwarding = true }),
		vm.Set("r", r),
	}

	// cfg.get returns "" for everything: the fake account has no stored
	// secrets, and a function reading one should still run.
	cfg := vm.NewObject()
	sets = append(sets,
		cfg.Set("get", func(string) string { return "" }),
		vm.Set("cfg", cfg),
		// console.log is a no-op so debug prints do not crash the run.
		vm.Set("console", map[string]any{"log": func(...any) {}}),
	)

	for _, err := range sets {
		if err != nil {
			return fmt.Errorf("binding the function runtime: %w", err)
		}
	}
	return nil
}

// result projects the final state into the API's ExecuteResponse shape.
func (s *jsState) result(out *webhookrelay.ExecuteResponse) *webhookrelay.ExecuteResponse {
	headers := make(map[string]webhookrelay.Header, len(s.headers))
	for name, value := range s.headers {
		headers[name] = webhookrelay.Header{Values: []string{value}}
	}
	out.RequestModified = s.bodyModified || s.methodModified || s.pathModified ||
		s.queryModified || s.headersModified
	out.StopForwarding = s.stopForwarding
	out.Request = &webhookrelay.Request{
		Body:             []byte(s.body),
		BodyModified:     s.bodyModified,
		Method:           s.method,
		MethodModified:   s.methodModified,
		Path:             s.path,
		PathModified:     s.pathModified,
		RawQuery:         s.query,
		RawQueryModified: s.queryModified,
		Header:           headers,
		HeaderModified:   s.headersModified,
	}
	if s.responseSet {
		out.ResponseModified = true
		status := s.responseStatus
		if status == 0 {
			status = 200
		}
		responseHeaders := make(map[string]webhookrelay.Header, len(s.responseHeaders))
		for name, value := range s.responseHeaders {
			responseHeaders[name] = webhookrelay.Header{Values: []string{value}}
		}
		out.Response = &webhookrelay.Response{
			Status: int32(status),
			Body:   []byte(s.responseBody),
			Header: responseHeaders,
		}
	}
	return out
}
