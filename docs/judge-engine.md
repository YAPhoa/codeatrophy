# judged: Codeatrophy's own judge engine

`judged` is a sandboxed code runner written for Codeatrophy, meant to
replace Judge0 as the default judge engine. It lives in `judged/` as its own
Go module, so it can move to a repository of its own without changes, and
the app reaches it through `internal/judge/judged`, an implementation of
`judge.Engine` like the Judge0 adapter. Judge0 stays available.

Status: a first version with C, Python and Go; the app can use it with
`CODEATROPHY_JUDGE_ENGINE=judged`.

## Why

Judge0 runs submissions in isolate 1.x inside a `privileged` container on
the app's host. isolate has no syscall filter, and on cgroup v2 hosts (most
current distributions) it cannot use control groups, so memory is an
address-space limit and CPU time is checked only after a program exits.
One sandbox or kernel bug gives root on the host. Judge0 also compiles
the program again for every test case, and brings four containers (API,
workers, PostgreSQL, Redis) to do one job.

`judged` is built around three goals, in this order:

1. **Containment.** Every compile and every run happens in its own nsjail
   jail: new user, pid, mount, network, IPC, UTS and cgroup namespaces, a
   read-only root, no network, a seccomp filter, and a cgroup v2 group
   with hard limits. Compiling is treated as untrusted too (Rust macros,
   C++ templates that eat memory, build tooling).
2. **Accurate limits.** Memory is the cgroup's peak, counting every
   process and the page cache; CPU time is the cgroup's usage, enforced
   while the program runs; the whole group is killed at once.
3. **Languages are plug and play.** A language is an OCI image with its
   toolchain and a small contract. Adding one changes no engine code.

## Architecture

```
app ──HTTP, NDJSON──► judged ──► nsjail ──► /judge/compile   (once)
 internal/judge/judged          │           /judge/run × N   (per case)
                                └── cgroup v2: one group per jail
```

- **One process, no database.** A request carries the program and every
  input; the response streams one result per input as it finishes. Nothing
  is stored after the response ends, so nothing has to be deleted.
- **Compile once, run many.** The program is compiled once per request
  into a work directory; each case runs against a read-only view of it.
- **One execution budget.** A fixed number of slots (`JUDGED_SLOTS`) bounds
  the jails running at once across all requests. Requests queue for slots,
  and a case's time limits start only when it gets one.
- **A separate container.** judged needs `CAP_SYS_ADMIN` to create
  namespaces and a writable cgroup v2 subtree. It never runs in the app's
  container, and the app's container gains no privilege.

### HTTP API

Every request needs `Authorization: Bearer <JUDGED_TOKEN>`.

| Route | Answer |
| --- | --- |
| `GET /v1/health` | `200 {"status":"ok"}` |
| `GET /v1/languages` | `{"languages":[{"id","name","version","sourceFile"}]}` |
| `POST /v1/execute` | A stream of JSON lines (`application/x-ndjson`) |

`POST /v1/execute` takes

```json
{"language": "c", "source": "…", "timeLimitMs": 2000, "memoryLimitKb": 262144,
 "stdins": ["1 2\n", "3 4\n"]}
```

and answers with events, one per line:

```json
{"type":"compile","status":"ok","output":"","timeMs":412}
{"type":"result","index":1,"status":"ok","stdout":"7\n","stderr":"","exitCode":0,"timeMs":3,"wallTimeMs":9,"memoryKb":1180}
{"type":"result","index":0,"status":"ok","stdout":"3\n","stderr":"","exitCode":0,"timeMs":2,"wallTimeMs":8,"memoryKb":1172}
{"type":"done"}
```

`compile` comes first, and only for compiled languages. When it has
`status: "compile_error"` no case runs and `done` follows. Results come in
the order they finish. A `result` has the statuses of `judge.Status`
(`ok`, `runtime_error`, `time_limit`, `memory_limit`, `internal_error`),
plus `signal` and `message` when there is something to say. An
`{"type":"error","message":…}` line means the engine failed and no more
results follow. Closing the connection cancels the request and kills its
jails.

Request bounds: the body is at most 64 MiB, a program 1 MiB, at most 1000
inputs, a time limit of at most 30 s and a memory limit of at most 4 GiB.

## Languages

A language is a directory, normally unpacked from an OCI image, that is
the root file system of its jails. judged reads every directory under
`JUDGED_LANGUAGES_DIR` at start and offers each one that passes checks:

```
/opt/judged/languages/c/            the language's root file system
  judge/language.json               the manifest
  judge/compile                     executable, if the manifest has "compile"
  judge/run                         executable
  usr/ lib/ bin/ …                  the toolchain
```

`language.json`:

```json
{
  "id": "c",
  "name": "C",
  "version": "GCC 14.2",
  "sourceFile": "main.c",
  "compile": {"timeLimitMs": 10000, "memoryLimitMb": 512, "processes": 16},
  "run": {"memoryOverheadMb": 8, "processes": 1},
  "env": {"PATH": "/usr/local/bin:/usr/bin:/bin"}
}
```

| Field | Meaning |
| --- | --- |
| `id` | The app's canonical language id (`c`, `python`, `go`, …); must match the directory name |
| `name`, `version` | Shown in the UI |
| `sourceFile` | File name the program is written to in `/work`; also how compilers name it in messages |
| `compile` | Absent for interpreted languages. Limits for the compile step, which the item's limits do not change |
| `run.memoryOverheadMb` | Added to the item's memory limit for the cgroup, for a runtime's fixed footprint. The item's limit is still what the verdict is checked against |
| `run.processes` | Processes and threads a run may have (the cgroup's `pids.max`); a JVM or Go program needs more than 1 |
| `env` | The whole environment of compile and run; nothing else is passed |

The contract of the two entrypoints:

- `compile` runs with `/work` writable, holding only `sourceFile`. Exit 0
  means it compiled; anything else is a compile error, and what it wrote to
  stdout and stderr is the compile output. Whatever it leaves in `/work` is
  what runs.
- `run` runs with `/work` read-only, stdin the test input, and a fresh
  writable tmpfs at `/tmp` (`HOME=/tmp`). Its stdout is the program's
  output. It should `exec` the program, so that signals and exit codes are
  the program's own.

Both run as an unprivileged user with the language directory as a
read-only root, so a language image never gets any privilege and cannot
change itself between runs.

### Adding a language

1. Write `judged/languages/<id>/Dockerfile`, usually `FROM` the official
   image of the toolchain, copying in `judge/`.
2. Add `COPY --from=<that image> / /opt/judged/languages/<id>/` to
   `judged/Dockerfile`.
3. If the id is new to the app, add it to `domain` languages and give it a
   harness for solution-only problems.

Images are unpacked when the judged image is built, so judged needs no
registry client. Pulling language images at run time, by digest, can come
later without changing the manifest.

### Why not one container per run

Airbyte-style connectors run each image as a container through the
Docker daemon. For a judge that is the wrong boundary: a container shares
the host kernel behind Docker's default seccomp profile, the engine would
need the Docker socket (root on the host in all but name), and starting a
container costs about 0.3 to 1 s per test case. judged keeps the image as
the unit of packaging and puts its own jail around it.

## Sandbox

Each compile and each run is one nsjail invocation in "once" mode:

- `--chroot <language dir>` read-only; `/work` bind-mounted (rw for
  compile, ro for run); tmpfs `/tmp` of 64 MiB for runs; `/proc` of the
  jail's own pid namespace; no `/dev` beyond `null`, `zero`, `urandom`.
- Uid and gid 65534 inside the jail's user namespace; no capabilities.
- New network namespace with no interfaces but loopback.
- rlimits as a backstop: `nofile` 64, `fsize` 16 MiB (no single output
  file is bigger), `core` 0, `stack` 64 MiB, `cpu` the time limit + 1 s.
- `--time_limit` (wall) as a backstop for judged's own timer.
- A seccomp-bpf policy (kafel) that denies, with `EPERM`, what no program
  needs and most kernel exploits use: `ptrace`, `process_vm_*`, `bpf`,
  `perf_event_open`, `userfaultfd`, `io_uring_*`, `keyctl`, `add_key`,
  `request_key`, `mount`, `umount2`, `pivot_root`, `chroot`, `setns`,
  `unshare`, `clone` with namespace flags, `kexec_*`, module loading,
  `open_by_handle_at`, `name_to_handle_at`, `swapon`, `swapoff`,
  `reboot`, `settimeofday`, `clock_settime`, `acct`, `quotactl`,
  `fanotify_init`. `clone3` answers `ENOSYS`, so that libc falls back to
  `clone`, whose flags the filter can see. It is a deny list, so that
  every runtime works unchanged; an allow list per language is a later
  step.

### Limits and measurement

judged owns a cgroup v2 subtree (`JUDGED_CGROUP`, delegated to its
container). At start it moves itself into `<subtree>/supervisor` and
enables the `cpu`, `memory` and `pids` controllers for the rest. Each jail
gets its own group, and nsjail is started directly inside it
(`clone3` with `CLONE_INTO_CGROUP`), so no process of the jail ever runs
outside it.

| Limit | Set as | Verdict |
| --- | --- | --- |
| Memory | `memory.max` = item limit + `memoryOverheadMb`; `memory.swap.max` = 0 | `memory_limit` when `memory.events` counts an `oom_kill`, or `memory.peak` passes the item's limit |
| CPU time | `cpu.stat` `usage_usec` polled every 10 ms; over the limit, `cgroup.kill` | `time_limit`; time reported is CPU time |
| Wall time | 2 × the time limit + 1 s; then `cgroup.kill` | `time_limit` (sleeping or blocked programs) |
| Processes | `pids.max` = `run.processes` (compile: `compile.processes`) | Fork fails inside the program |
| Output | stdout read up to 16 MiB, stderr up to 64 KiB | `runtime_error` with "output limit exceeded" |
| Files | tmpfs `/tmp` 64 MiB, `/work` read-only | Writes fail inside the program |

A group is removed once its jail has exited and its figures are read.

### Deploying

judged runs in its own container with `cap_add: [SYS_ADMIN]`, a private
cgroup namespace with a writable `/sys/fs/cgroup`, `seccomp` and
`apparmor` profiles that allow nsjail to create namespaces, a read-only
root, and its work directory on a tmpfs. It is on an internal network
with the app only. It does not need `privileged`. Running it on a
separate VM, reached over WireGuard, contains a kernel exploit to that
VM; the app only needs `CODEATROPHY_JUDGED_URL` and the token.

## In the app

`internal/judge/judged` implements `judge.Engine`, `judge.BatchEngine` and
`judge.SourceNamer`. `ExecuteBatch` sends one request for all the
inputs of a program, so the program compiles once per batch; `Execute`
is a batch of one. Configuration:

| Variable | Meaning |
| --- | --- |
| `CODEATROPHY_JUDGE_ENGINE=judged` | Use judged |
| `CODEATROPHY_JUDGED_URL` | Its base URL, e.g. `http://judged:8090` |
| `CODEATROPHY_JUDGED_TOKEN` | The bearer token judged expects |

The grader runs the first case alone to detect a compile error once, so a
submission compiles twice: once for case 0 and once for the rest. A
compile cache in judged keyed by language and source hash would remove
the second; it is not in the skeleton.

## Not yet done

- The judged image and the language images are written but not yet built
  or run in CI; the sandbox's integration tests need nsjail and run there.
- More languages (C++, Java, Kotlin, JavaScript, TypeScript, Rust, Ruby,
  C#), with the JVM's process and memory needs in their manifests.
- Compose service and its security options; per-language seccomp allow
  lists; the compile cache; pulling language images by digest.
