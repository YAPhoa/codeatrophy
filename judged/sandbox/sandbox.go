// Package sandbox runs one command in a jail under hard limits and reports
// how it ended and what it used. The jail is nsjail; the limits and the
// figures come from a cgroup v2 group per run (see docs/judge-engine.md).
package sandbox

import (
	"bytes"
	"context"
	"io"
	"time"
)

// Limits bound one run.
type Limits struct {
	CPUTime  time.Duration
	WallTime time.Duration
	// MemoryBytes is the cgroup's memory.max, swap being off.
	MemoryBytes int64
	// Processes is the cgroup's pids.max.
	Processes int
	// StdoutBytes and StderrBytes bound what is kept of each stream; a
	// program that writes more is stopped.
	StdoutBytes int
	StderrBytes int
	// TmpBytes is the size of the writable tmpfs at /tmp, 0 for none.
	TmpBytes int64
}

// Spec is one command to run.
type Spec struct {
	// Root is the jail's read-only root file system on the host.
	Root string
	// Work is the host directory mounted at /work.
	Work         string
	WorkWritable bool
	Argv         []string
	Env          map[string]string
	Stdin        io.Reader
	Limits       Limits
}

// Kill says why the run was stopped from outside.
type Kill string

const (
	KillNone   Kill = ""
	KillCPU    Kill = "cpu"
	KillWall   Kill = "wall"
	KillOutput Kill = "output"
)

// Result reports one run. A run that the sandbox itself could not carry
// out is an error from Run instead.
type Result struct {
	ExitCode int
	// Signal is the signal that ended the program, 0 if it exited.
	Signal     int
	Killed     Kill
	OOMKilled  bool
	CPUTime    time.Duration
	WallTime   time.Duration
	PeakMemory int64
	Stdout     []byte
	Stderr     []byte
}

// Runner runs a spec. Cancelling ctx kills the run.
type Runner interface {
	Run(ctx context.Context, s Spec) (Result, error)
}

// capped keeps the first n bytes written to it and calls over once when
// more arrive.
type capped struct {
	buf  bytes.Buffer
	n    int
	over func()
	hit  bool
}

func (c *capped) Write(p []byte) (int, error) {
	room := c.n - c.buf.Len()
	if len(p) > room {
		c.buf.Write(p[:max(room, 0)])
		if !c.hit {
			c.hit = true
			if c.over != nil {
				c.over()
			}
		}
		return len(p), nil
	}
	return c.buf.Write(p)
}
