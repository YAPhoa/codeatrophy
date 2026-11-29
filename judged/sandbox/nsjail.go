package sandbox

import (
	"fmt"
	"math"
	"sort"
	"strconv"
)

// NSJail runs specs in nsjail (https://github.com/google/nsjail), each in a
// cgroup of Cgroups.
type NSJail struct {
	// Binary is the nsjail executable.
	Binary  string
	Cgroups *Cgroups
	// Policy is the seccomp policy in kafel syntax; empty means
	// DefaultPolicy.
	Policy string
}

// Ids of the unprivileged user and group a jail runs as, inside its user
// namespace and outside it.
const jailID = 65534

// logFD is the descriptor nsjail writes its own messages to, so that the
// program's stderr holds only what the program wrote.
const logFD = 3

// args is nsjail's command line for s.
func (n *NSJail) args(s Spec) []string {
	policy := n.Policy
	if policy == "" {
		policy = DefaultPolicy
	}
	id := strconv.Itoa(jailID)
	a := []string{
		"--mode", "o",
		"--quiet",
		"--log_fd", strconv.Itoa(logFD),
		"--hostname", "judge",
		"--chroot", s.Root,
		"--user", id + ":" + id + ":1",
		"--group", id + ":" + id + ":1",
		"--cwd", "/work",
		"--bindmount", "/dev/null:/dev/null",
		"--bindmount_ro", "/dev/zero:/dev/zero",
		"--bindmount_ro", "/dev/urandom:/dev/urandom",
		"--time_limit", strconv.Itoa(int(math.Ceil(s.Limits.WallTime.Seconds())) + 1),
		"--max_cpus", "1",
		"--rlimit_as", "max",
		"--rlimit_cpu", strconv.Itoa(int(math.Ceil(s.Limits.CPUTime.Seconds())) + 1),
		"--rlimit_fsize", "16",
		"--rlimit_nofile", "64",
		"--rlimit_core", "0",
		"--rlimit_stack", "64",
		"--seccomp_string", policy,
	}
	if s.WorkWritable {
		a = append(a, "--bindmount", s.Work+":/work")
	} else {
		a = append(a, "--bindmount_ro", s.Work+":/work")
	}
	if s.Limits.TmpBytes > 0 {
		a = append(a, "--mount", fmt.Sprintf("none:/tmp:tmpfs:size=%d", s.Limits.TmpBytes))
	}
	keys := make([]string, 0, len(s.Env))
	for k := range s.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		a = append(a, "--env", k+"="+s.Env[k])
	}
	return append(append(a, "--"), s.Argv...)
}

// DefaultPolicy denies, with EPERM, the system calls no judged program
// needs and most kernel exploits use, and allows the rest so that every
// runtime works unchanged. clone3 answers ENOSYS: its flags are behind a
// pointer the filter cannot read, and libc then falls back to clone,
// whose namespace flags are denied.
const DefaultPolicy = `
#define CLONE_NAMESPACES 0x7e020000
POLICY judged {
  ERRNO(1) {
    ptrace, process_vm_readv, process_vm_writev, kcmp,
    bpf, perf_event_open, userfaultfd,
    io_uring_setup, io_uring_enter, io_uring_register,
    keyctl, add_key, request_key,
    mount, umount2, pivot_root, chroot, setns, unshare,
    open_by_handle_at, name_to_handle_at,
    kexec_load, kexec_file_load, init_module, finit_module, delete_module,
    swapon, swapoff, reboot, settimeofday, clock_settime, clock_adjtime, adjtimex,
    acct, quotactl, fanotify_init, syslog, vhangup, iopl, ioperm
  },
  ERRNO(1) {
    clone { (clone_flags & CLONE_NAMESPACES) != 0 }
  },
  ERRNO(38) {
    clone3
  }
}
USE judged DEFAULT ALLOW
`
