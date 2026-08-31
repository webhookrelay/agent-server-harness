package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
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
			"SSE event stream back. The response's X-Session-ID can be posted to\n"+
			"/sessions/{id}/cancel or /sessions/{id}/steer while that stream is active.\n\n"+
			"This is a reference host, not a production service: it has no authentication\n"+
			"and every request uses the same RELAY_API_KEY. A real deployment builds the\n"+
			"Webhook Relay client from the authenticated caller instead — see build() in\n"+
			"main.go for the shape.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(argv); err != nil {
		return err
	}

	a, err := o.build()
	if err != nil {
		return err
	}

	mux := http.NewServeMux()
	active := newSessionRegistry()
	mux.HandleFunc("POST /ask", askHandler(a, &o, active))
	mux.HandleFunc("POST /sessions/{id}/cancel", cancelHandler(active))
	mux.HandleFunc("POST /sessions/{id}/steer", steerHandler(active))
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
			*addr, a.Grant().Label(), len(a.Kit().Available(a.Grant())), a.Playbooks().Len())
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
	// Session continues a stored conversation. It needs the server to have been
	// started with -db; without one there is no history to continue.
	Session string `json:"session,omitempty"`
}

func askHandler(a *host, o *options, active *sessionRegistry) http.HandlerFunc {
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
		perRequest, err := o.buildWith(a.Knowledge())
		if err != nil {
			a.logger.Error("wiring failed", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		for path, content := range body.Files {
			if err := perRequest.Workspace().Seed(path, content); err != nil {
				http.Error(w, fmt.Sprintf("file %s: %v", path, err), http.StatusBadRequest)
				return
			}
		}

		// An empty id means a new conversation; body.Session continues a stored
		// one, which only works when the host was started with -db.
		conv, err := perRequest.Start(r.Context(), body.Session)
		if err != nil {
			a.logger.Error("session start failed", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		defer conv.Close()
		session, sessionID := conv.Session, conv.ID
		entry := &activeSession{session: session}
		active.add(sessionID, entry)
		defer active.remove(sessionID)

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.Header().Set("X-Session-ID", sessionID)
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
			if event.Type == harness.EventDone && !entry.consumeSteer() {
				return
			}
		}
	}
}

type activeSession struct {
	session       *harness.Session
	pendingSteers atomic.Int64
}

func (s *activeSession) consumeSteer() bool {
	for {
		pending := s.pendingSteers.Load()
		if pending == 0 {
			return false
		}
		if s.pendingSteers.CompareAndSwap(pending, pending-1) {
			return true
		}
	}
}

type sessionRegistry struct {
	mu       sync.RWMutex
	sessions map[string]*activeSession
}

func newSessionRegistry() *sessionRegistry {
	return &sessionRegistry{sessions: make(map[string]*activeSession)}
}

func (r *sessionRegistry) add(id string, session *activeSession) {
	r.mu.Lock()
	r.sessions[id] = session
	r.mu.Unlock()
}

func (r *sessionRegistry) get(id string) (*activeSession, bool) {
	r.mu.RLock()
	session, ok := r.sessions[id]
	r.mu.RUnlock()
	return session, ok
}

func (r *sessionRegistry) remove(id string) {
	r.mu.Lock()
	delete(r.sessions, id)
	r.mu.Unlock()
}

func cancelHandler(active *sessionRegistry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		entry, ok := active.get(r.PathValue("id"))
		if !ok {
			http.Error(w, "active session not found", http.StatusNotFound)
			return
		}
		if err := entry.session.CancelTurn(); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}
}

func steerHandler(active *sessionRegistry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		entry, ok := active.get(r.PathValue("id"))
		if !ok {
			http.Error(w, "active session not found", http.StatusNotFound)
			return
		}
		var body struct {
			Prompt string `json:"prompt"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
		entry.pendingSteers.Add(1)
		if err := entry.session.Steer(body.Prompt); err != nil {
			entry.pendingSteers.Add(-1)
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}
}

func newPublicSessionID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// toolsHandler publishes what the agent can do, so a UI can render its
// capabilities without hard-coding them.
func toolsHandler(a *host) http.HandlerFunc {
	type toolInfo struct {
		Name      string          `json:"name"`
		Purpose   string          `json:"purpose"`
		Needs     string          `json:"needs"`
		Available bool            `json:"available"`
		Params    json.RawMessage `json:"params"`
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		infos := make([]toolInfo, 0, len(a.Kit().Tools()))
		for _, tool := range a.Kit().Tools() {
			infos = append(infos, toolInfo{
				Name: tool.Name, Purpose: tool.Purpose, Needs: tool.Needs.String(),
				Available: a.Grant().Permits(tool.Needs), Params: tool.Params.JSONSchema(),
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"grant": a.Grant().String(),
			"tools": infos,
		})
	}
}
