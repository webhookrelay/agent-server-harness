package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	harness "github.com/webhookrelay/agent-server-harness"
)

func runServe(argv []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	var o options
	o.bind(fs)
	addr := fs.String("addr", ":8099", "listen address")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, "Usage: relayagent serve [flags]\n\n"+
			"Serves the agent over HTTP. POST /ask with {\"prompt\": \"...\"} and read the\n"+
			"SSE event stream back.\n\n"+
			"This is a reference host, not a production service: it has no authentication\n"+
			"and every request uses the same RELAY_API_KEY. A real deployment builds the\n"+
			"Webhook Relay client from the authenticated caller instead — see build() in\n"+
			"main.go for the shape.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(argv); err != nil {
		return err
	}

	a, err := build(&o)
	if err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /ask", askHandler(a, &o))
	mux.HandleFunc("GET /tools", toolsHandler(a))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})

	server := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errs := make(chan error, 1)
	go func() {
		fmt.Fprintf(os.Stderr, "listening on %s — grant %s, %d tools, %d playbooks\n",
			*addr, a.grant.Label(), len(a.kit.Available(a.grant)), a.guides.Len())
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- err
		}
	}()

	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}

	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return server.Shutdown(shutdown)
}

type askBody struct {
	Prompt string            `json:"prompt"`
	Files  map[string]string `json:"files,omitempty"`
}

func askHandler(a *agent, o *options) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body askBody
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&body); err != nil {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
		if body.Prompt == "" {
			http.Error(w, "prompt is required", http.StatusBadRequest)
			return
		}

		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming is not supported by this connection", http.StatusInternalServerError)
			return
		}

		// A per-request agent, so each caller gets its own workspace rather than
		// reading whatever the last caller uploaded. A real deployment rebuilds
		// the Webhook Relay client here too, from the authenticated caller.
		perRequest, err := build(o)
		if err != nil {
			a.logger.Error("wiring failed", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		for path, content := range body.Files {
			if err := perRequest.notes.Seed(path, content); err != nil {
				http.Error(w, fmt.Sprintf("file %s: %v", path, err), http.StatusBadRequest)
				return
			}
		}

		session, err := harness.NewSession(r.Context(), perRequest.setup(), perRequest.budget)
		if err != nil {
			a.logger.Error("session start failed", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		defer session.Close()

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		if err := session.Send(body.Prompt); err != nil {
			return
		}

		enc := json.NewEncoder(w)
		for event := range session.Events() {
			if _, err := fmt.Fprintf(w, "event: %s\ndata: ", event.Type); err != nil {
				return
			}
			if err := enc.Encode(event); err != nil {
				return
			}
			if _, err := fmt.Fprint(w, "\n"); err != nil {
				return
			}
			flusher.Flush()
			if event.Type == harness.EventDone {
				return
			}
		}
	}
}

// toolsHandler publishes what the agent can do, so a UI can render its
// capabilities without hard-coding them.
func toolsHandler(a *agent) http.HandlerFunc {
	type toolInfo struct {
		Name      string          `json:"name"`
		Purpose   string          `json:"purpose"`
		Needs     string          `json:"needs"`
		Available bool            `json:"available"`
		Params    json.RawMessage `json:"params"`
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		infos := make([]toolInfo, 0, len(a.kit.Tools()))
		for _, tool := range a.kit.Tools() {
			infos = append(infos, toolInfo{
				Name: tool.Name, Purpose: tool.Purpose, Needs: tool.Needs.String(),
				Available: a.grant.Permits(tool.Needs), Params: tool.Params.JSONSchema(),
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"grant": a.grant.String(),
			"tools": infos,
		})
	}
}
