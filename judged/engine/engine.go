// Package engine compiles a program once and runs it on each input, every
// step in its own sandbox, within a fixed number of slots shared by all
// requests.
package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"codeatrophy/judged/language"
	"codeatrophy/judged/sandbox"
)

// Status is how one execution ended; the values are those of the app's
// judge.Status.
type Status string

const (
	StatusOK            Status = "ok"
	StatusCompileError  Status = "compile_error"
	StatusRuntimeError  Status = "runtime_error"
	StatusTimeLimit     Status = "time_limit"
	StatusMemoryLimit   Status = "memory_limit"
	StatusInternalError Status = "internal_error"
)

// Bounds of a request.
const (
	MaxSourceBytes = 1 << 20
	MaxInputs      = 1000
	MaxInputBytes  = 16 << 20
	MaxTimeLimit   = 30 * time.Second
	MaxMemoryBytes = 4 << 30
)

// Sizes of what a step may write and keep.
const (
	compileOutputBytes = 64 << 10
	compileTmpBytes    = 256 << 20
	runStdoutBytes     = 16 << 20
	runStderrBytes     = 64 << 10
	runTmpBytes        = 64 << 20
)

// Request is one program and the inputs to run it on.
type Request struct {
	Language    string
	Source      string
	TimeLimit   time.Duration
	MemoryBytes int64
	Stdins      []string
}

// Compile reports the compile step.
type Compile struct {
	Status Status
	Output string
	Time   time.Duration
}

// Result reports one input's run.
type Result struct {
	Index    int
	Status   Status
	Stdout   string
	Stderr   string
	ExitCode int
	Signal   int
	Message  string
	CPUTime  time.Duration
	WallTime time.Duration
	Memory   int64
}

// Emitter receives a request's events. Its calls never overlap.
type Emitter struct {
	Compile func(Compile)
	Result  func(Result)
}

// Engine runs requests.
type Engine struct {
	Langs  map[string]language.Language
	Runner sandbox.Runner
	// WorkDir holds one directory per request while it runs.
	WorkDir string
	// Owner is the uid and gid that own a request's directory, the jail's
	// user outside its namespace; -1 leaves the owner as it is.
	Owner int
	slots chan struct{}
}

// New returns an engine that runs at most slots jails at once.
func New(langs map[string]language.Language, r sandbox.Runner, workDir string, owner, slots int) *Engine {
	return &Engine{Langs: langs, Runner: r, WorkDir: workDir, Owner: owner, slots: make(chan struct{}, max(slots, 1))}
}

// ErrInvalid marks a request the engine refuses.
var ErrInvalid = errors.New("invalid request")

func (e *Engine) check(r Request) (language.Language, error) {
	l, ok := e.Langs[r.Language]
	switch {
	case !ok:
		return l, fmt.Errorf("%w: language %q is not offered", ErrInvalid, r.Language)
	case len(r.Source) == 0 || len(r.Source) > MaxSourceBytes:
		return l, fmt.Errorf("%w: the source must be 1 to %d bytes", ErrInvalid, MaxSourceBytes)
	case len(r.Stdins) == 0 || len(r.Stdins) > MaxInputs:
		return l, fmt.Errorf("%w: 1 to %d inputs", ErrInvalid, MaxInputs)
	case r.TimeLimit <= 0 || r.TimeLimit > MaxTimeLimit:
		return l, fmt.Errorf("%w: the time limit must be above 0 and at most %v", ErrInvalid, MaxTimeLimit)
	case r.MemoryBytes < 1<<20 || r.MemoryBytes > MaxMemoryBytes:
		return l, fmt.Errorf("%w: the memory limit must be 1 MiB to %d bytes", ErrInvalid, int64(MaxMemoryBytes))
	}
	for _, in := range r.Stdins {
		if len(in) > MaxInputBytes {
			return l, fmt.Errorf("%w: an input is over %d bytes", ErrInvalid, MaxInputBytes)
		}
	}
	return l, nil
}

// Execute compiles the program if its language needs it and runs it on
// every input, reporting each result as it finishes. An error before any
// run means the request was refused or the engine failed; results already
// emitted stand.
func (e *Engine) Execute(ctx context.Context, r Request, emit Emitter) error {
	l, err := e.check(r)
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp(e.WorkDir, "job-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	src := filepath.Join(work, l.SourceFile)
	if err := os.WriteFile(src, []byte(r.Source), 0o644); err != nil {
		return err
	}
	if err := os.Chmod(work, 0o755); err != nil {
		return err
	}
	if err := e.chown(work, src); err != nil {
		return err
	}
	var mu sync.Mutex
	if l.Compiled() {
		c, err := e.compile(ctx, l, work)
		if err != nil {
			return err
		}
		emit.Compile(c)
		if c.Status != StatusOK {
			return nil
		}
	}
	var wg sync.WaitGroup
	for i, in := range r.Stdins {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := e.run(ctx, l, work, r, in)
			res.Index = i
			if ctx.Err() != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			emit.Result(res)
		}()
	}
	wg.Wait()
	return ctx.Err()
}

func (e *Engine) chown(paths ...string) error {
	if e.Owner < 0 {
		return nil
	}
	for _, p := range paths {
		if err := os.Chown(p, e.Owner, e.Owner); err != nil {
			return err
		}
	}
	return nil
}

// slot runs f while holding one of the engine's slots.
func (e *Engine) slot(ctx context.Context, f func()) error {
	select {
	case e.slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-e.slots }()
	f()
	return nil
}

func env(l language.Language) map[string]string {
	m := map[string]string{"HOME": "/tmp"}
	for k, v := range l.Env {
		m[k] = v
	}
	return m
}

func (e *Engine) compile(ctx context.Context, l language.Language, work string) (Compile, error) {
	c := l.Compile
	limit := time.Duration(c.TimeLimitMs) * time.Millisecond
	spec := sandbox.Spec{
		Root: l.Root, Work: work, WorkWritable: true, Argv: []string{"/" + language.CompilePath}, Env: env(l),
		Limits: sandbox.Limits{CPUTime: limit, WallTime: 2 * limit, MemoryBytes: int64(c.MemoryLimitMb) << 20,
			Processes: c.Processes, StdoutBytes: compileOutputBytes, StderrBytes: compileOutputBytes, TmpBytes: compileTmpBytes},
	}
	var res sandbox.Result
	var runErr error
	if err := e.slot(ctx, func() { res, runErr = e.Runner.Run(ctx, spec) }); err != nil {
		return Compile{}, err
	}
	if runErr != nil {
		return Compile{}, runErr
	}
	out := Compile{Status: StatusOK, Output: truncate(string(res.Stdout)+string(res.Stderr), compileOutputBytes), Time: res.CPUTime}
	switch {
	case res.Killed == sandbox.KillCPU || res.Killed == sandbox.KillWall:
		out.Status, out.Output = StatusCompileError, out.Output+"\nCompilation took too long."
	case res.OOMKilled:
		out.Status, out.Output = StatusCompileError, out.Output+"\nThe compiler ran out of memory."
	case res.ExitCode != 0 || res.Signal != 0 || res.Killed != sandbox.KillNone:
		out.Status = StatusCompileError
	}
	return out, nil
}

func (e *Engine) run(ctx context.Context, l language.Language, work string, r Request, stdin string) Result {
	spec := sandbox.Spec{
		Root: l.Root, Work: work, Argv: []string{"/" + language.RunPath}, Env: env(l), Stdin: strings.NewReader(stdin),
		Limits: sandbox.Limits{CPUTime: r.TimeLimit, WallTime: 2*r.TimeLimit + time.Second,
			MemoryBytes: r.MemoryBytes + int64(l.Run.MemoryOverheadMb)<<20, Processes: l.Run.Processes,
			StdoutBytes: runStdoutBytes, StderrBytes: runStderrBytes, TmpBytes: runTmpBytes},
	}
	var res sandbox.Result
	var runErr error
	if err := e.slot(ctx, func() { res, runErr = e.Runner.Run(ctx, spec) }); err != nil {
		return Result{Status: StatusInternalError, Message: err.Error()}
	}
	if runErr != nil {
		return Result{Status: StatusInternalError, Message: runErr.Error()}
	}
	return verdict(r, res)
}

func verdict(r Request, res sandbox.Result) Result {
	out := Result{Stdout: string(res.Stdout), Stderr: string(res.Stderr), ExitCode: res.ExitCode, Signal: res.Signal,
		CPUTime: res.CPUTime, WallTime: res.WallTime, Memory: res.PeakMemory, Status: StatusOK}
	switch {
	case res.Killed == sandbox.KillCPU:
		out.Status, out.CPUTime = StatusTimeLimit, max(res.CPUTime, r.TimeLimit)
	case res.Killed == sandbox.KillWall:
		out.Status, out.Message = StatusTimeLimit, "wall-clock time limit exceeded"
		out.CPUTime = max(res.CPUTime, r.TimeLimit)
	case res.OOMKilled || res.PeakMemory > r.MemoryBytes:
		out.Status = StatusMemoryLimit
	case res.Killed == sandbox.KillOutput:
		out.Status, out.Message = StatusRuntimeError, "output limit exceeded"
	case res.Signal != 0:
		out.Status, out.Message = StatusRuntimeError, signalName(res.Signal)
	case res.ExitCode != 0:
		out.Status, out.Message = StatusRuntimeError, fmt.Sprintf("exit code %d", res.ExitCode)
	}
	return out
}

func signalName(n int) string {
	return fmt.Sprintf("%s (signal %d)", syscall.Signal(n).String(), n)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
