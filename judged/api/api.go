// Package api is judged's HTTP API (see docs/judge-engine.md): health, the
// languages on offer, and execute, which streams one JSON line per event.
package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"codeatrophy/judged/engine"
	"codeatrophy/judged/language"
)

// MaxBodyBytes bounds an execute request.
const MaxBodyBytes = 64 << 20

// Server serves the API.
type Server struct {
	Engine *engine.Engine
	// Token is the bearer token every request must carry.
	Token string
	Log   *slog.Logger
}

// Handler returns the API's routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /v1/languages", s.languages)
	mux.HandleFunc("POST /v1/execute", s.execute)
	return s.auth(mux)
}

func (s *Server) auth(next http.Handler) http.Handler {
	want := []byte("Bearer " + s.Token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get("Authorization"))
		if s.Token == "" || subtle.ConstantTimeCompare(got, want) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "a valid bearer token is required"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Language is one entry of GET /v1/languages.
type Language struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Version    string `json:"version"`
	SourceFile string `json:"sourceFile"`
}

func (s *Server) languages(w http.ResponseWriter, _ *http.Request) {
	out := []Language{}
	for _, l := range language.Sorted(s.Engine.Langs) {
		out = append(out, Language{ID: l.ID, Name: l.Name, Version: l.Version, SourceFile: l.SourceFile})
	}
	writeJSON(w, http.StatusOK, map[string]any{"languages": out})
}

// ExecuteRequest is the body of POST /v1/execute.
type ExecuteRequest struct {
	Language      string   `json:"language"`
	Source        string   `json:"source"`
	TimeLimitMs   int      `json:"timeLimitMs"`
	MemoryLimitKb int64    `json:"memoryLimitKb"`
	Stdins        []string `json:"stdins"`
}

// Event is one line of the execute stream.
type Event struct {
	Type       string `json:"type"` // compile, result, error, done
	Index      *int   `json:"index,omitempty"`
	Status     string `json:"status,omitempty"`
	Output     string `json:"output,omitempty"`
	Stdout     string `json:"stdout,omitempty"`
	Stderr     string `json:"stderr,omitempty"`
	ExitCode   *int   `json:"exitCode,omitempty"`
	Signal     int    `json:"signal,omitempty"`
	Message    string `json:"message,omitempty"`
	TimeMs     *int64 `json:"timeMs,omitempty"`
	WallTimeMs *int64 `json:"wallTimeMs,omitempty"`
	MemoryKb   *int64 `json:"memoryKb,omitempty"`
}

func ms(d time.Duration) *int64 { v := d.Milliseconds(); return &v }

func (s *Server) execute(w http.ResponseWriter, r *http.Request) {
	var in ExecuteRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body: " + err.Error()})
		return
	}
	req := engine.Request{Language: in.Language, Source: in.Source, Stdins: in.Stdins,
		TimeLimit: time.Duration(in.TimeLimitMs) * time.Millisecond, MemoryBytes: in.MemoryLimitKb << 10}

	flusher, _ := w.(http.Flusher)
	enc := json.NewEncoder(w)
	started := false
	send := func(e Event) {
		if !started {
			started = true
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(http.StatusOK)
		}
		_ = enc.Encode(e)
		if flusher != nil {
			flusher.Flush()
		}
	}
	err := s.Engine.Execute(r.Context(), req, engine.Emitter{
		Compile: func(c engine.Compile) {
			send(Event{Type: "compile", Status: string(c.Status), Output: c.Output, TimeMs: ms(c.Time)})
		},
		Result: func(x engine.Result) {
			i, code, mem := x.Index, x.ExitCode, x.Memory>>10
			send(Event{Type: "result", Index: &i, Status: string(x.Status), Stdout: x.Stdout, Stderr: x.Stderr,
				ExitCode: &code, Signal: x.Signal, Message: x.Message,
				TimeMs: ms(x.CPUTime), WallTimeMs: ms(x.WallTime), MemoryKb: &mem})
		},
	})
	switch {
	case err == nil:
		send(Event{Type: "done"})
	case r.Context().Err() != nil:
		// The client went away; there is no one to answer.
	case !started && errors.Is(err, engine.ErrInvalid):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": strings.TrimPrefix(err.Error(), "invalid request: ")})
	default:
		if s.Log != nil {
			s.Log.Error("execute failed", "language", in.Language, "error", err)
		}
		send(Event{Type: "error", Message: err.Error()})
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
