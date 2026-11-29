// Package judged implements judge.Engine on top of judged, Codeatrophy's
// own sandboxed runner (judged/ in this repository, docs/judge-engine.md),
// reached over its HTTP API.
package judged

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"codeatrophy/internal/domain"
	"codeatrophy/internal/judge"
)

// Config configures the adapter.
type Config struct {
	// URL is judged's base URL, e.g. http://judged:8090.
	URL string
	// Token is the bearer token judged expects.
	Token string
	// Timeout bounds one request: a program and all its inputs. Default 10
	// minutes.
	Timeout time.Duration
	// HTTPClient is used for requests; nil means http.DefaultClient, the
	// request's context bounding each one.
	HTTPClient *http.Client
}

// maxSourceBytes is the largest program judged accepts.
const maxSourceBytes = 1 << 20

// languagesTTL is how long the language list is kept.
const languagesTTL = time.Minute

// Engine is a judged-backed judge.Engine.
type Engine struct {
	cfg    Config
	client *http.Client

	mu      sync.Mutex
	langs   []language
	langsAt time.Time
}

type language struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Version    string `json:"version"`
	SourceFile string `json:"sourceFile"`
}

var (
	_ judge.BatchEngine   = (*Engine)(nil)
	_ judge.SourceLimiter = (*Engine)(nil)
	_ judge.SourceNamer   = (*Engine)(nil)
)

// New returns a judged engine.
func New(cfg Config) (*Engine, error) {
	if cfg.URL == "" {
		return nil, errors.New("judged: URL is required")
	}
	if cfg.Token == "" {
		return nil, errors.New("judged: a token is required")
	}
	cfg.URL = strings.TrimRight(cfg.URL, "/")
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Minute
	}
	client := cfg.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	return &Engine{cfg: cfg, client: client}, nil
}

// Name implements judge.Engine.
func (e *Engine) Name() string { return "judged" }

// Health implements judge.Engine.
func (e *Engine) Health(ctx context.Context) error {
	return e.get(ctx, "/v1/health", &struct{}{})
}

// Languages implements judge.Engine.
func (e *Engine) Languages(ctx context.Context) ([]judge.Language, error) {
	ls, err := e.languages(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]judge.Language, 0, len(ls))
	for _, l := range ls {
		if !domain.KnownLanguage(l.ID) {
			continue
		}
		out = append(out, judge.Language{ID: l.ID, Name: l.Name, Version: l.Version})
	}
	return out, nil
}

func (e *Engine) languages(ctx context.Context) ([]language, error) {
	e.mu.Lock()
	if e.langs != nil && time.Since(e.langsAt) < languagesTTL {
		ls := e.langs
		e.mu.Unlock()
		return ls, nil
	}
	e.mu.Unlock()
	var body struct {
		Languages []language `json:"languages"`
	}
	if err := e.get(ctx, "/v1/languages", &body); err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.langs, e.langsAt = body.Languages, time.Now()
	e.mu.Unlock()
	return body.Languages, nil
}

// MaxSourceBytes implements judge.SourceLimiter.
func (e *Engine) MaxSourceBytes(context.Context, string) (int, error) { return maxSourceBytes, nil }

// SourceNames implements judge.SourceNamer: judged writes the program to
// /work under the language's file name, and toolchains name it in those
// three ways.
func (e *Engine) SourceNames(lang string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, l := range e.langs {
		if l.ID == lang {
			return []string{l.SourceFile, "./" + l.SourceFile, "/work/" + l.SourceFile}
		}
	}
	return nil
}

// Execute implements judge.Engine.
func (e *Engine) Execute(ctx context.Context, req judge.ExecRequest) (judge.ExecResult, error) {
	var res judge.ExecResult
	var resErr error
	e.executeGroup(ctx, []judge.ExecRequest{req}, func(_ int, r judge.ExecResult, err error) { res, resErr = r, err })
	return res, resErr
}

// ExecuteBatch implements judge.BatchEngine. Requests for the same program
// under the same limits go to judged as one request, so the program
// compiles once for them.
func (e *Engine) ExecuteBatch(ctx context.Context, reqs []judge.ExecRequest, continueFn func() bool,
	onDone func(i int, r judge.ExecResult, err error)) error {
	failed := false
	for start := 0; start < len(reqs); {
		end := start + 1
		for end < len(reqs) && sameProgram(reqs[start], reqs[end]) {
			end++
		}
		if failed || (continueFn != nil && !continueFn()) {
			for i := start; i < end; i++ {
				onDone(i, judge.ExecResult{}, judge.ErrNotRun)
			}
		} else {
			off := start
			e.executeGroup(ctx, reqs[start:end], func(i int, r judge.ExecResult, err error) {
				if err != nil {
					failed = true
				}
				onDone(off+i, r, err)
			})
		}
		start = end
	}
	return nil
}

func sameProgram(a, b judge.ExecRequest) bool {
	return a.Language == b.Language && a.Source == b.Source && a.TimeLimitMs == b.TimeLimitMs &&
		a.MemoryLimitKb == b.MemoryLimitKb
}

type executeRequest struct {
	Language      string   `json:"language"`
	Source        string   `json:"source"`
	TimeLimitMs   int      `json:"timeLimitMs"`
	MemoryLimitKb int      `json:"memoryLimitKb"`
	Stdins        []string `json:"stdins"`
}

type event struct {
	Type     string `json:"type"`
	Index    *int   `json:"index"`
	Status   string `json:"status"`
	Output   string `json:"output"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode *int   `json:"exitCode"`
	Message  string `json:"message"`
	TimeMs   *int   `json:"timeMs"`
	MemoryKb *int   `json:"memoryKb"`
}

// executeGroup runs one program on the stdins of reqs and calls onDone once
// for every request.
func (e *Engine) executeGroup(ctx context.Context, reqs []judge.ExecRequest, onDone func(i int, r judge.ExecResult, err error)) {
	reported := make([]bool, len(reqs))
	failRest := func(err error) {
		for i := range reqs {
			if !reported[i] {
				reported[i] = true
				onDone(i, judge.ExecResult{}, err)
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, e.cfg.Timeout)
	defer cancel()
	first := reqs[0]
	body := executeRequest{Language: first.Language, Source: first.Source, TimeLimitMs: first.TimeLimitMs,
		MemoryLimitKb: first.MemoryLimitKb, Stdins: make([]string, len(reqs))}
	if body.TimeLimitMs <= 0 {
		body.TimeLimitMs = 2000
	}
	for i, r := range reqs {
		body.Stdins[i] = r.Stdin
	}
	resp, err := e.post(ctx, "/v1/execute", body)
	if err != nil {
		failRest(err)
		return
	}
	defer resp.Body.Close()

	compileOutput := ""
	sc := bufio.NewScanner(resp.Body)
	// A result line carries up to 16 MiB of stdout, which JSON escaping
	// can make longer.
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	for sc.Scan() {
		var ev event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			failRest(fmt.Errorf("judged: decoding the response: %w", err))
			return
		}
		switch ev.Type {
		case "compile":
			compileOutput = ev.Output
			if ev.Status == string(judge.StatusCompileError) {
				for i := range reqs {
					reported[i] = true
					onDone(i, judge.ExecResult{Status: judge.StatusCompileError, CompileOutput: ev.Output}, nil)
				}
				return
			}
		case "result":
			if ev.Index == nil || *ev.Index < 0 || *ev.Index >= len(reqs) || reported[*ev.Index] {
				failRest(errors.New("judged: a result for an input it was not sent"))
				return
			}
			reported[*ev.Index] = true
			onDone(*ev.Index, judge.ExecResult{
				Status: judge.Status(ev.Status), Stdout: ev.Stdout, Stderr: ev.Stderr, CompileOutput: compileOutput,
				Message: ev.Message, ExitCode: ev.ExitCode, TimeMs: ev.TimeMs, MemoryKb: ev.MemoryKb,
			}, nil)
		case "error":
			failRest(fmt.Errorf("judged: %s", ev.Message))
			return
		case "done":
			failRest(errors.New("judged: the response ended without every result"))
			return
		}
	}
	if err := sc.Err(); err != nil {
		failRest(fmt.Errorf("judged: reading the response: %w", err))
		return
	}
	failRest(errors.New("judged: the response ended early"))
}

func (e *Engine) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, e.cfg.URL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+e.cfg.Token)
	return req, nil
}

func (e *Engine) get(ctx context.Context, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := e.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return fmt.Errorf("judged: GET %s: %w", path, err)
	}
	defer resp.Body.Close()
	if err := statusError(resp); err != nil {
		return fmt.Errorf("judged: GET %s: %w", path, err)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

func (e *Engine) post(ctx context.Context, path string, in any) (*http.Response, error) {
	b, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	req, err := e.newRequest(ctx, http.MethodPost, path, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("judged: POST %s: %w", path, err)
	}
	if err := statusError(resp); err != nil {
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnprocessableEntity && strings.Contains(err.Error(), "is not offered") {
			return nil, judge.ErrUnsupportedLanguage
		}
		return nil, fmt.Errorf("judged: POST %s: %w", path, err)
	}
	return resp, nil
}

func statusError(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	var body struct {
		Error string `json:"error"`
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if json.Unmarshal(data, &body) == nil && body.Error != "" {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, body.Error)
	}
	return fmt.Errorf("HTTP %d: %s", resp.StatusCode, domain.Truncate(strings.TrimSpace(string(data)), 300))
}
