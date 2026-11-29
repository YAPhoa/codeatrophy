package judged

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"codeatrophy/internal/judge"
)

// fakeJudged answers like judged: every input's result is its stdin
// upper-cased, a source of "bad" fails to compile, and "boom" makes the
// engine fail after the first result.
type fakeJudged struct {
	mu       sync.Mutex
	requests []executeRequest
}

func (f *fakeJudged) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer tok" {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":"a valid bearer token is required"}`)
		return
	}
	switch r.URL.Path {
	case "/v1/health":
		fmt.Fprint(w, `{"status":"ok"}`)
	case "/v1/languages":
		fmt.Fprint(w, `{"languages":[{"id":"c","name":"C","version":"GCC 14","sourceFile":"main.c"},{"id":"brainfuck","name":"BF","version":"1","sourceFile":"main.bf"}]}`)
	case "/v1/execute":
		var in executeRequest
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		f.requests = append(f.requests, in)
		f.mu.Unlock()
		if in.Language != "c" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			fmt.Fprintf(w, `{"error":"language %q is not offered"}`, in.Language)
			return
		}
		enc := json.NewEncoder(w)
		if in.Source == "bad" {
			_ = enc.Encode(map[string]any{"type": "compile", "status": "compile_error", "output": "main.c:1: error"})
			_ = enc.Encode(map[string]any{"type": "done"})
			return
		}
		_ = enc.Encode(map[string]any{"type": "compile", "status": "ok", "output": "warning: x"})
		// In reverse, as results come in the order they finish.
		for i := len(in.Stdins) - 1; i >= 0; i-- {
			_ = enc.Encode(map[string]any{"type": "result", "index": i, "status": "ok",
				"stdout": strings.ToUpper(in.Stdins[i]), "exitCode": 0, "timeMs": 3, "memoryKb": 1024})
			if in.Source == "boom" {
				_ = enc.Encode(map[string]any{"type": "error", "message": "nsjail failed"})
				return
			}
		}
		_ = enc.Encode(map[string]any{"type": "done"})
	default:
		http.NotFound(w, r)
	}
}

func newEngine(t *testing.T) (*Engine, *fakeJudged) {
	f := &fakeJudged{}
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	e, err := New(Config{URL: ts.URL + "/", Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	return e, f
}

func reqs(source string, stdins ...string) []judge.ExecRequest {
	out := make([]judge.ExecRequest, len(stdins))
	for i, s := range stdins {
		out[i] = judge.ExecRequest{Language: "c", Source: source, Stdin: s, TimeLimitMs: 1000, MemoryLimitKb: 65536}
	}
	return out
}

type done struct {
	res judge.ExecResult
	err error
}

func batch(t *testing.T, e *Engine, rs []judge.ExecRequest) map[int]done {
	got := map[int]done{}
	err := e.ExecuteBatch(context.Background(), rs, nil, func(i int, r judge.ExecResult, err error) {
		if _, dup := got[i]; dup {
			t.Errorf("index %d reported twice", i)
		}
		got[i] = done{r, err}
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(rs) {
		t.Fatalf("%d of %d reported", len(got), len(rs))
	}
	return got
}

func TestHealthAndLanguages(t *testing.T) {
	e, _ := newEngine(t)
	if err := e.Health(context.Background()); err != nil {
		t.Fatal(err)
	}
	langs, err := e.Languages(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// A language the app does not know is not offered.
	if len(langs) != 1 || langs[0] != (judge.Language{ID: "c", Name: "C", Version: "GCC 14"}) {
		t.Fatalf("languages = %+v", langs)
	}
	if got := e.SourceNames("c"); !slices.Equal(got, []string{"main.c", "./main.c", "/work/main.c"}) {
		t.Fatalf("source names = %q", got)
	}
}

func TestWrongToken(t *testing.T) {
	e, _ := newEngine(t)
	e.cfg.Token = "nope"
	if err := e.Health(context.Background()); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err = %v", err)
	}
}

func TestBatchCompilesOnce(t *testing.T) {
	e, f := newEngine(t)
	got := batch(t, e, reqs("int main", "a", "b", "c"))
	for i, want := range []string{"A", "B", "C"} {
		d := got[i]
		if d.err != nil || d.res.Status != judge.StatusOK || d.res.Stdout != want || d.res.CompileOutput != "warning: x" ||
			*d.res.TimeMs != 3 || *d.res.MemoryKb != 1024 {
			t.Errorf("result %d = %+v, %v", i, d.res, d.err)
		}
	}
	if len(f.requests) != 1 || !slices.Equal(f.requests[0].Stdins, []string{"a", "b", "c"}) {
		t.Fatalf("requests = %+v", f.requests)
	}
}

func TestBatchSplitsByProgram(t *testing.T) {
	e, f := newEngine(t)
	rs := append(reqs("one", "a"), reqs("two", "b", "c")...)
	got := batch(t, e, rs)
	if len(f.requests) != 2 || got[2].res.Stdout != "C" {
		t.Fatalf("requests = %+v, got = %+v", f.requests, got)
	}
}

func TestCompileError(t *testing.T) {
	e, _ := newEngine(t)
	for i, d := range batch(t, e, reqs("bad", "a", "b")) {
		if d.err != nil || d.res.Status != judge.StatusCompileError || d.res.CompileOutput != "main.c:1: error" {
			t.Errorf("result %d = %+v, %v", i, d.res, d.err)
		}
	}
}

func TestEngineFailureFailsTheRest(t *testing.T) {
	e, _ := newEngine(t)
	got := batch(t, e, reqs("boom", "a", "b", "c"))
	if got[2].err != nil || got[2].res.Stdout != "C" {
		t.Errorf("finished result = %+v", got[2])
	}
	for _, i := range []int{0, 1} {
		if err := got[i].err; err == nil || !strings.Contains(err.Error(), "nsjail failed") {
			t.Errorf("result %d err = %v", i, err)
		}
	}
	// A later program is not started once one failed.
	rs := append(reqs("boom", "a", "b"), reqs("next", "c")...)
	if got := batch(t, e, rs); !errors.Is(got[2].err, judge.ErrNotRun) {
		t.Errorf("later program err = %v", got[2].err)
	}
}

func TestExecuteAndUnsupportedLanguage(t *testing.T) {
	e, _ := newEngine(t)
	r, err := e.Execute(context.Background(), reqs("x", "hi")[0])
	if err != nil || r.Stdout != "HI" {
		t.Fatalf("r = %+v, err = %v", r, err)
	}
	_, err = e.Execute(context.Background(), judge.ExecRequest{Language: "cobol", Source: "x", TimeLimitMs: 1000, MemoryLimitKb: 65536})
	if !errors.Is(err, judge.ErrUnsupportedLanguage) {
		t.Fatalf("err = %v", err)
	}
}
