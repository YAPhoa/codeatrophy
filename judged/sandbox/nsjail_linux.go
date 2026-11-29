package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// pollInterval is how often a run's CPU time is checked.
const pollInterval = 10 * time.Millisecond

// Run implements Runner.
func (n *NSJail) Run(ctx context.Context, s Spec) (Result, error) {
	g, err := n.Cgroups.New(s.Limits)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = g.Remove() }()
	dir, err := os.Open(g.Path)
	if err != nil {
		return Result{}, err
	}
	defer dir.Close()

	var mu sync.Mutex
	var killed Kill
	kill := func(k Kill) {
		mu.Lock()
		if killed == KillNone {
			killed = k
		}
		mu.Unlock()
		_ = g.Kill()
	}
	stdout := &capped{n: s.Limits.StdoutBytes, over: func() { go kill(KillOutput) }}
	stderr := &capped{n: s.Limits.StderrBytes}
	logR, logW, err := os.Pipe()
	if err != nil {
		return Result{}, err
	}
	var logBuf bytes.Buffer
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		_, _ = logBuf.ReadFrom(logR)
	}()

	cmd := exec.Command(n.Binary, n.args(s)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s.Stdin, stdout, stderr
	cmd.ExtraFiles = []*os.File{logW} // descriptor 3, logFD
	cmd.Env = []string{}
	// nsjail starts inside the run's group, so no process of the run is
	// ever outside it.
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(dir.Fd()), Pdeathsig: syscall.SIGKILL}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		logW.Close()
		logR.Close()
		return Result{}, fmt.Errorf("sandbox: starting nsjail: %w", err)
	}
	logW.Close()

	done := make(chan struct{})
	go func() {
		t := time.NewTicker(pollInterval)
		defer t.Stop()
		wall := time.NewTimer(s.Limits.WallTime)
		defer wall.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				kill(KillWall)
				return
			case <-wall.C:
				kill(KillWall)
				return
			case <-t.C:
				if cpu, err := g.CPUTime(); err == nil && cpu > s.Limits.CPUTime {
					kill(KillCPU)
					return
				}
			}
		}
	}()
	waitErr := cmd.Wait()
	wallTime := time.Since(start)
	close(done)
	<-logDone
	logR.Close()

	res := Result{WallTime: wallTime, Stdout: stdout.buf.Bytes(), Stderr: stderr.buf.Bytes()}
	mu.Lock()
	res.Killed = killed
	mu.Unlock()
	if err := ctx.Err(); err != nil {
		return res, err
	}
	var exit *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exit) {
		return res, fmt.Errorf("sandbox: waiting for nsjail: %w", waitErr)
	}
	res.ExitCode = cmd.ProcessState.ExitCode()
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		// nsjail itself was killed: by cgroup.kill, or the OOM killer.
		res.Signal = int(ws.Signal())
	} else if res.ExitCode > 128 && res.ExitCode < 128+65 {
		// nsjail exits 128+N for a program ended by signal N.
		res.Signal = res.ExitCode - 128
	}
	if res.ExitCode == 255 && res.Killed == KillNone && nsjailFailed(logBuf.String()) {
		return res, fmt.Errorf("sandbox: nsjail failed: %s", strings.TrimSpace(logBuf.String()))
	}
	res.CPUTime, _ = g.CPUTime()
	res.PeakMemory, _ = g.PeakMemory()
	res.OOMKilled, _ = g.OOMKilled()
	return res, nil
}

// nsjailFailed reports whether nsjail's log holds an error of its own,
// which "--quiet" leaves as the only lines it writes.
func nsjailFailed(log string) bool {
	for _, l := range strings.Split(log, "\n") {
		if strings.HasPrefix(l, "[E]") || strings.HasPrefix(l, "[F]") {
			return true
		}
	}
	return false
}
