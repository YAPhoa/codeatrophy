package sandbox

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// newJail returns a jail on the real nsjail and cgroup subtree named by
// JUDGED_TEST_NSJAIL and JUDGED_TEST_CGROUP. Both exist in judged's
// container, not on a developer's machine or a plain CI runner, so the
// test is skipped without them.
func newJail(t *testing.T) *NSJail {
	bin, root := os.Getenv("JUDGED_TEST_NSJAIL"), os.Getenv("JUDGED_TEST_CGROUP")
	if bin == "" || root == "" {
		t.Skip("needs nsjail and a delegated cgroup v2 subtree: set JUDGED_TEST_NSJAIL and JUDGED_TEST_CGROUP")
	}
	c := &Cgroups{Root: root}
	if err := c.Setup(); err != nil {
		t.Fatal(err)
	}
	return &NSJail{Binary: bin, Cgroups: c}
}

func shell(script string) Spec {
	return Spec{
		Root: "/", Work: os.TempDir(), Argv: []string{"/bin/sh", "-c", script},
		Env: map[string]string{"PATH": "/usr/bin:/bin"},
		Limits: Limits{CPUTime: time.Second, WallTime: 3 * time.Second, MemoryBytes: 64 << 20,
			Processes: 8, StdoutBytes: 1 << 20, StderrBytes: 1 << 16, TmpBytes: 1 << 20},
	}
}

func TestNSJailRuns(t *testing.T) {
	j := newJail(t)
	ctx := context.Background()

	s := shell("read x; echo got $x; id -u; exit 3")
	s.Stdin = strings.NewReader("7\n")
	r, err := j.Run(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	if r.ExitCode != 3 || string(r.Stdout) != "got 7\n65534\n" {
		t.Errorf("exit = %d, stdout = %q", r.ExitCode, r.Stdout)
	}

	r, err = j.Run(ctx, shell("while :; do :; done"))
	if err != nil || r.Killed != KillCPU || r.CPUTime < time.Second {
		t.Errorf("busy loop: killed = %q, cpu = %v, err = %v", r.Killed, r.CPUTime, err)
	}

	r, err = j.Run(ctx, shell("sleep 10"))
	if err != nil || r.Killed != KillWall {
		t.Errorf("sleep: killed = %q, err = %v", r.Killed, err)
	}

	r, err = j.Run(ctx, shell("unshare -U true && echo escaped"))
	if err != nil || strings.Contains(string(r.Stdout), "escaped") {
		t.Errorf("unshare: stdout = %q, err = %v", r.Stdout, err)
	}
}
