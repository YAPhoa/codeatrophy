package api

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"codeatrophy/judged/engine"
	"codeatrophy/judged/language"
	"codeatrophy/judged/sandbox"
)

// echoRunner compiles every program and answers each run with its input.
type echoRunner struct{}

func (echoRunner) Run(_ context.Context, s sandbox.Spec) (sandbox.Result, error) {
	if s.WorkWritable {
		return sandbox.Result{CPUTime: 300 * time.Millisecond}, nil
	}
	var b strings.Builder
	_, _ = bufio.NewReader(s.Stdin).WriteTo(&b)
	return sandbox.Result{Stdout: []byte(b.String()), CPUTime: 2 * time.Millisecond, PeakMemory: 2 << 20}, nil
}

func server(t *testing.T) *httptest.Server {
	langs := map[string]language.Language{"c": {Root: "/langs/c", Manifest: language.Manifest{
		ID: "c", Name: "C", Version: "GCC 14", SourceFile: "main.c",
		Compile: &language.Step{TimeLimitMs: 5000, MemoryLimitMb: 256, Processes: 8},
		Run:     language.Run{Processes: 1},
	}}}
	s := &Server{Engine: engine.New(langs, echoRunner{}, t.TempDir(), -1, 2), Token: "secret"}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func do(t *testing.T, ts *httptest.Server, method, path, token, body string) *http.Response {
	req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestNeedsToken(t *testing.T) {
	ts := server(t)
	for _, token := range []string{"", "wrong"} {
		if resp := do(t, ts, "GET", "/v1/health", token, ""); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("token %q: status %d", token, resp.StatusCode)
		}
	}
	if resp := do(t, ts, "GET", "/v1/health", "secret", ""); resp.StatusCode != http.StatusOK {
		t.Errorf("status %d", resp.StatusCode)
	}
}

func TestLanguages(t *testing.T) {
	resp := do(t, server(t), "GET", "/v1/languages", "secret", "")
	var out struct{ Languages []Language }
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if len(out.Languages) != 1 || out.Languages[0] != (Language{"c", "C", "GCC 14", "main.c"}) {
		t.Fatalf("languages = %+v", out.Languages)
	}
}

func TestExecuteStreams(t *testing.T) {
	resp := do(t, server(t), "POST", "/v1/execute", "secret",
		`{"language":"c","source":"x","timeLimitMs":1000,"memoryLimitKb":65536,"stdins":["1\n","2\n"]}`)
	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != http.StatusOK || ct != "application/x-ndjson" {
		t.Fatalf("status %d, type %q", resp.StatusCode, ct)
	}
	var events []Event
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		var e Event
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("line %q: %v", sc.Text(), err)
		}
		events = append(events, e)
	}
	if len(events) != 4 || events[0].Type != "compile" || events[0].Status != "ok" || events[3].Type != "done" {
		t.Fatalf("events = %+v", events)
	}
	seen := map[int]string{}
	for _, e := range events[1:3] {
		if e.Type != "result" || e.Status != "ok" || *e.MemoryKb != 2048 {
			t.Errorf("event = %+v", e)
		}
		seen[*e.Index] = e.Stdout
	}
	if seen[0] != "1\n" || seen[1] != "2\n" {
		t.Errorf("results = %v", seen)
	}
}

func TestExecuteRefuses(t *testing.T) {
	ts := server(t)
	if resp := do(t, ts, "POST", "/v1/execute", "secret", `{"language":"cobol","source":"x","timeLimitMs":1000,"memoryLimitKb":65536,"stdins":[""]}`); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("unknown language: status %d", resp.StatusCode)
	}
	if resp := do(t, ts, "POST", "/v1/execute", "secret", `{"lang":"c"}`); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown field: status %d", resp.StatusCode)
	}
}
