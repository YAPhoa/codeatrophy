package engine

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codeatrophy/judged/language"
	"codeatrophy/judged/sandbox"
)

// fakeRunner answers each run with what script returns for it, and
// records the specs and how many runs overlapped.
type fakeRunner struct {
	mu     sync.Mutex
	specs  []sandbox.Spec
	stdins []string
	active atomic.Int32
	peak   atomic.Int32
	// gate, when set, holds every run until it is closed.
	gate    chan struct{}
	script  func(s sandbox.Spec, stdin string) (sandbox.Result, error)
	sources []string
}

func (f *fakeRunner) Run(_ context.Context, s sandbox.Spec) (sandbox.Result, error) {
	n := f.active.Add(1)
	defer f.active.Add(-1)
	for {
		p := f.peak.Load()
		if n <= p || f.peak.CompareAndSwap(p, n) {
			break
		}
	}
	var in string
	if s.Stdin != nil {
		b, _ := io.ReadAll(s.Stdin)
		in = string(b)
	}
	src, _ := os.ReadFile(filepath.Join(s.Work, "main.c"))
	f.mu.Lock()
	f.specs = append(f.specs, s)
	f.stdins = append(f.stdins, in)
	f.sources = append(f.sources, string(src))
	f.mu.Unlock()
	if f.gate != nil {
		<-f.gate
	}
	return f.script(s, in)
}

var cLang = language.Language{Root: "/langs/c", Manifest: language.Manifest{
	ID: "c", Name: "C", SourceFile: "main.c",
	Compile: &language.Step{TimeLimitMs: 5000, MemoryLimitMb: 256, Processes: 8},
	Run:     language.Run{MemoryOverheadMb: 8, Processes: 1},
	Env:     map[string]string{"PATH": "/usr/bin"},
}}

func newEngine(t *testing.T, f *fakeRunner, slots int) *Engine {
	return New(map[string]language.Language{"c": cLang}, f, t.TempDir(), -1, slots)
}

type collected struct {
	compiles []Compile
	results  map[int]Result
}

func run(t *testing.T, e *Engine, r Request) (collected, error) {
	c := collected{results: map[int]Result{}}
	err := e.Execute(context.Background(), r, Emitter{
		Compile: func(x Compile) { c.compiles = append(c.compiles, x) },
		Result:  func(x Result) { c.results[x.Index] = x },
	})
	return c, err
}

func req(stdins ...string) Request {
	return Request{Language: "c", Source: "int main(){}", TimeLimit: time.Second, MemoryBytes: 64 << 20, Stdins: stdins}
}

func TestCompilesOnceAndRunsEachInput(t *testing.T) {
	f := &fakeRunner{script: func(s sandbox.Spec, in string) (sandbox.Result, error) {
		return sandbox.Result{Stdout: []byte("out:" + in), CPUTime: 5 * time.Millisecond, PeakMemory: 1 << 20}, nil
	}}
	c, err := run(t, newEngine(t, f, 4), req("a", "b", "c"))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.compiles) != 1 || c.compiles[0].Status != StatusOK || len(c.results) != 3 {
		t.Fatalf("compiles = %+v, results = %+v", c.compiles, c.results)
	}
	for i, in := range []string{"a", "b", "c"} {
		if r := c.results[i]; r.Status != StatusOK || r.Stdout != "out:"+in {
			t.Errorf("result %d = %+v", i, r)
		}
	}
	compile := f.specs[0]
	if !compile.WorkWritable || compile.Argv[0] != "/judge/compile" || compile.Limits.MemoryBytes != 256<<20 {
		t.Errorf("compile spec = %+v", compile)
	}
	for _, s := range f.specs[1:] {
		if s.WorkWritable || s.Argv[0] != "/judge/run" || s.Limits.MemoryBytes != 72<<20 ||
			s.Limits.CPUTime != time.Second || s.Limits.Processes != 1 || s.Env["HOME"] != "/tmp" {
			t.Errorf("run spec = %+v", s)
		}
	}
	if f.sources[0] != "int main(){}" {
		t.Errorf("source = %q", f.sources[0])
	}
}

func TestCompileErrorRunsNothing(t *testing.T) {
	f := &fakeRunner{script: func(s sandbox.Spec, _ string) (sandbox.Result, error) {
		return sandbox.Result{ExitCode: 1, Stderr: []byte("main.c:1: error")}, nil
	}}
	c, err := run(t, newEngine(t, f, 2), req("a", "b"))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.compiles) != 1 || c.compiles[0].Status != StatusCompileError || c.compiles[0].Output != "main.c:1: error" {
		t.Fatalf("compiles = %+v", c.compiles)
	}
	if len(c.results) != 0 || len(f.specs) != 1 {
		t.Fatalf("results = %+v, runs = %d", c.results, len(f.specs))
	}
}

func TestVerdicts(t *testing.T) {
	cases := map[string]struct {
		res    sandbox.Result
		status Status
		msg    string
	}{
		"ok":          {sandbox.Result{PeakMemory: 1 << 20}, StatusOK, ""},
		"cpu":         {sandbox.Result{Killed: sandbox.KillCPU, Signal: 9}, StatusTimeLimit, ""},
		"wall":        {sandbox.Result{Killed: sandbox.KillWall, Signal: 9}, StatusTimeLimit, "wall-clock time limit exceeded"},
		"oom":         {sandbox.Result{OOMKilled: true, Signal: 9}, StatusMemoryLimit, ""},
		"over limit":  {sandbox.Result{PeakMemory: 65 << 20}, StatusMemoryLimit, ""},
		"output":      {sandbox.Result{Killed: sandbox.KillOutput, Signal: 9}, StatusRuntimeError, "output limit exceeded"},
		"segfault":    {sandbox.Result{Signal: 11, ExitCode: 139}, StatusRuntimeError, "segmentation fault (signal 11)"},
		"exit code 3": {sandbox.Result{ExitCode: 3}, StatusRuntimeError, "exit code 3"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := verdict(req("x"), tc.res)
			if r.Status != tc.status || r.Message != tc.msg {
				t.Fatalf("got %s %q, want %s %q", r.Status, r.Message, tc.status, tc.msg)
			}
			if tc.status == StatusTimeLimit && r.CPUTime < time.Second {
				t.Errorf("time = %v, want at least the limit", r.CPUTime)
			}
		})
	}
}

func TestSlotsBoundRunsAcrossRequests(t *testing.T) {
	f := &fakeRunner{gate: make(chan struct{}), script: func(sandbox.Spec, string) (sandbox.Result, error) {
		return sandbox.Result{}, nil
	}}
	e := newEngine(t, f, 2)
	// Every run waits until two hold a slot at once; from then on they
	// pass, and the peak shows whether a third ever got in.
	go func() {
		for f.active.Load() < 2 {
			runtime.Gosched()
		}
		close(f.gate)
	}()
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := run(t, e, req("1", "2", "3", "4")); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if p := f.peak.Load(); p != 2 {
		t.Fatalf("peak concurrent runs = %d, want 2", p)
	}
}

func TestSandboxFailureIsInternalError(t *testing.T) {
	f := &fakeRunner{script: func(s sandbox.Spec, _ string) (sandbox.Result, error) {
		if s.WorkWritable {
			return sandbox.Result{}, nil
		}
		return sandbox.Result{}, errors.New("nsjail failed")
	}}
	c, err := run(t, newEngine(t, f, 1), req("a"))
	if err != nil {
		t.Fatal(err)
	}
	if r := c.results[0]; r.Status != StatusInternalError || !strings.Contains(r.Message, "nsjail failed") {
		t.Fatalf("result = %+v", r)
	}
}

func TestRefusesBadRequests(t *testing.T) {
	e := newEngine(t, &fakeRunner{}, 1)
	for name, r := range map[string]Request{
		"language":  {Language: "cobol", Source: "x", TimeLimit: time.Second, MemoryBytes: 64 << 20, Stdins: []string{""}},
		"no inputs": {Language: "c", Source: "x", TimeLimit: time.Second, MemoryBytes: 64 << 20},
		"time":      {Language: "c", Source: "x", TimeLimit: time.Minute, MemoryBytes: 64 << 20, Stdins: []string{""}},
		"memory":    {Language: "c", Source: "x", TimeLimit: time.Second, MemoryBytes: 8 << 30, Stdins: []string{""}},
		"source":    {Language: "c", TimeLimit: time.Second, MemoryBytes: 64 << 20, Stdins: []string{""}},
	} {
		if _, err := run(t, e, r); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
