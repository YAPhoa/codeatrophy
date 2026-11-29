package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func spec(writable bool) Spec {
	return Spec{
		Root: "/opt/judged/languages/c", Work: "/var/lib/judged/w1", WorkWritable: writable,
		Argv: []string{"/judge/run"}, Env: map[string]string{"PATH": "/usr/bin", "HOME": "/tmp"},
		Limits: Limits{CPUTime: 1500 * time.Millisecond, WallTime: 4 * time.Second, TmpBytes: 64 << 20},
	}
}

// pair reports whether flag is followed by value somewhere in args.
func pair(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

func TestArgs(t *testing.T) {
	n := &NSJail{}
	run := n.args(spec(false))
	for _, p := range [][2]string{
		{"--mode", "o"}, {"--chroot", "/opt/judged/languages/c"}, {"--cwd", "/work"},
		{"--user", "65534:65534:1"}, {"--group", "65534:65534:1"},
		{"--bindmount_ro", "/var/lib/judged/w1:/work"},
		{"--mount", "none:/tmp:tmpfs:size=67108864"},
		{"--rlimit_cpu", "3"}, {"--time_limit", "5"}, {"--log_fd", "3"},
		{"--seccomp_string", DefaultPolicy},
	} {
		if !pair(run, p[0], p[1]) {
			t.Errorf("run args lack %s %s: %q", p[0], p[1], run)
		}
	}
	// The environment is only what the spec gives, in a stable order, and
	// the command comes last, after "--".
	envs := []string{}
	for i, a := range run {
		if a == "--env" {
			envs = append(envs, run[i+1])
		}
	}
	if !slices.Equal(envs, []string{"HOME=/tmp", "PATH=/usr/bin"}) {
		t.Errorf("env = %q", envs)
	}
	if tail := run[len(run)-2:]; !slices.Equal(tail, []string{"--", "/judge/run"}) {
		t.Errorf("tail = %q", tail)
	}
	if slices.Contains(run, "--keep_env") || slices.Contains(run, "--disable_clone_newnet") {
		t.Errorf("run args weaken the jail: %q", run)
	}

	compile := n.args(spec(true))
	if !pair(compile, "--bindmount", "/var/lib/judged/w1:/work") || pair(compile, "--bindmount_ro", "/var/lib/judged/w1:/work") {
		t.Errorf("compile args do not mount /work writable: %q", compile)
	}
}

func TestDefaultPolicyDenies(t *testing.T) {
	for _, sys := range []string{"ptrace", "bpf", "io_uring_setup", "unshare", "setns", "mount", "keyctl", "userfaultfd"} {
		if !strings.Contains(DefaultPolicy, sys) {
			t.Errorf("policy does not deny %s", sys)
		}
	}
}

func TestCgroups(t *testing.T) {
	root := t.TempDir()
	c := &Cgroups{Root: root}
	if err := c.Setup(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "supervisor", "cgroup.procs")); string(b) != strconv.Itoa(os.Getpid()) {
		t.Errorf("supervisor procs = %q", b)
	}
	for _, dir := range []string{root, filepath.Join(root, "runs")} {
		if b, _ := os.ReadFile(filepath.Join(dir, "cgroup.subtree_control")); string(b) != controllers {
			t.Errorf("%s subtree_control = %q", dir, b)
		}
	}

	g, err := c.New(Limits{MemoryBytes: 256 << 20, Processes: 4})
	if err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{"memory.max": "268435456", "memory.swap.max": "0", "pids.max": "4"} {
		if b, _ := os.ReadFile(filepath.Join(g.Path, file)); string(b) != want {
			t.Errorf("%s = %q, want %q", file, b, want)
		}
	}
	// What the kernel would report.
	files := map[string]string{
		"cpu.stat":      "usage_usec 1520000\nuser_usec 1500000\nsystem_usec 20000\n",
		"memory.peak":   "8388608\n",
		"memory.events": "low 0\nhigh 0\nmax 3\noom 1\noom_kill 1\n",
	}
	for f, v := range files {
		if err := os.WriteFile(filepath.Join(g.Path, f), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if cpu, err := g.CPUTime(); err != nil || cpu != 1520*time.Millisecond {
		t.Errorf("cpu = %v, %v", cpu, err)
	}
	if peak, err := g.PeakMemory(); err != nil || peak != 8<<20 {
		t.Errorf("peak = %v, %v", peak, err)
	}
	if oom, err := g.OOMKilled(); err != nil || !oom {
		t.Errorf("oom = %v, %v", oom, err)
	}
	if err := g.Kill(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(g.Path, "cgroup.kill")); string(b) != "1" {
		t.Errorf("cgroup.kill = %q", b)
	}
}

func TestCapped(t *testing.T) {
	calls := 0
	c := &capped{n: 5, over: func() { calls++ }}
	_, _ = c.Write([]byte("abc"))
	_, _ = c.Write([]byte("defg"))
	_, _ = c.Write([]byte("h"))
	if c.buf.String() != "abcde" || calls != 1 {
		t.Fatalf("buf = %q, calls = %d", c.buf.String(), calls)
	}
}
