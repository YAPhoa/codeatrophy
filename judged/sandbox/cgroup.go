package sandbox

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Cgroups is the cgroup v2 subtree judged owns. Every run gets a group of
// its own under runs/; judged itself lives in supervisor/, since a group
// with processes cannot hand controllers to its children.
type Cgroups struct {
	Root string
	seq  atomic.Uint64
}

const controllers = "+cpu +memory +pids"

// Setup moves this process into supervisor/ and enables the cpu, memory
// and pids controllers for runs/.
func (c *Cgroups) Setup() error {
	sup := filepath.Join(c.Root, "supervisor")
	if err := os.MkdirAll(sup, 0o755); err != nil {
		return err
	}
	if err := write(sup, "cgroup.procs", strconv.Itoa(os.Getpid())); err != nil {
		return fmt.Errorf("cgroup: moving judged into %s: %w", sup, err)
	}
	if err := write(c.Root, "cgroup.subtree_control", controllers); err != nil {
		return fmt.Errorf("cgroup: enabling controllers in %s: %w", c.Root, err)
	}
	runs := filepath.Join(c.Root, "runs")
	if err := os.MkdirAll(runs, 0o755); err != nil {
		return err
	}
	if err := write(runs, "cgroup.subtree_control", controllers); err != nil {
		return fmt.Errorf("cgroup: enabling controllers in %s: %w", runs, err)
	}
	return nil
}

// Group is one run's cgroup.
type Group struct {
	Path string
}

// New creates a group with the run's memory and process limits.
func (c *Cgroups) New(l Limits) (*Group, error) {
	p := filepath.Join(c.Root, "runs", fmt.Sprintf("run-%d-%d", os.Getpid(), c.seq.Add(1)))
	if err := os.Mkdir(p, 0o755); err != nil {
		return nil, err
	}
	g := &Group{Path: p}
	err := errors.Join(
		write(p, "memory.max", strconv.FormatInt(l.MemoryBytes, 10)),
		write(p, "memory.swap.max", "0"),
		write(p, "pids.max", strconv.Itoa(l.Processes)),
	)
	if err != nil {
		_ = g.Remove()
		return nil, fmt.Errorf("cgroup: setting limits: %w", err)
	}
	return g, nil
}

// CPUTime is the CPU time used so far by every process of the group.
func (g *Group) CPUTime() (time.Duration, error) {
	v, err := keyed(g.Path, "cpu.stat", "usage_usec")
	return time.Duration(v) * time.Microsecond, err
}

// PeakMemory is the most memory the group used at once.
func (g *Group) PeakMemory() (int64, error) {
	b, err := os.ReadFile(filepath.Join(g.Path, "memory.peak"))
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
}

// OOMKilled reports whether the kernel killed a process of the group for
// reaching memory.max.
func (g *Group) OOMKilled() (bool, error) {
	v, err := keyed(g.Path, "memory.events", "oom_kill")
	return v > 0, err
}

// Kill kills every process of the group at once.
func (g *Group) Kill() error { return write(g.Path, "cgroup.kill", "1") }

// Remove deletes the group, which must have no processes left.
func (g *Group) Remove() error {
	var err error
	for range 50 {
		if err = os.Remove(g.Path); err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		// The kernel frees a group shortly after its last process.
		time.Sleep(10 * time.Millisecond)
	}
	return err
}

func write(dir, file, value string) error {
	return os.WriteFile(filepath.Join(dir, file), []byte(value), 0o644)
}

// keyed reads the value of key from a flat-keyed cgroup file.
func keyed(dir, file, key string) (int64, error) {
	b, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		return 0, err
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), " ")
		if ok && k == key {
			return strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		}
	}
	return 0, fmt.Errorf("cgroup: no %s in %s", key, file)
}
