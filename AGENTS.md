# Matchlock Agent Guide

Concise contributor guide for working in this repo.

## What Matchlock Is

Matchlock is a Go-based micro-VM sandbox for running AI-generated code with:
- cross-platform VM backends (Linux + macOS/Apple Silicon)
- network interception/policy controls
- secret protection
- host-guest communication over vsock
- JSON-RPC control surface

## Core Stack

- Go 1.25
- Linux VM backend: Firecracker (`pkg/vm/linux`), preferred when `/dev/kvm` is usable
- QEMU TCG fallback backend (`pkg/vm/qemu`), used when `/dev/kvm` is absent/unusable; selected by `MATCHLOCK_BACKEND` or automatically
- macOS VM backend: Virtualization.framework (`pkg/vm/darwin`)
- Network:
  - Linux: nftables transparent proxy + HTTP/TLS MITM
  - macOS: native NAT or gVisor userspace stack when interception is required
- VFS: pluggable providers in `pkg/vfs`

## Repo Map (High Signal)

- `cmd/matchlock`: CLI
- `cmd/guest-init`: unified in-VM runtime entrypoint (init/agent/fused dispatch)
- `internal/guestruntime/agent`: in-VM exec agent runtime
- `internal/guestruntime/fused`: in-VM FUSE daemon runtime
- `internal/observe`: shared JSONL event schema, path redaction, error classification, and the non-blocking `Sink` (bounded drop-oldest queue, size-capped rotation, failure-isolated async writer; a nil `*Sink` is a no-op) used by host and guest instrumentation (platform-neutral leaf package)
- `pkg/sandbox`: sandbox lifecycle + exec relay
- `pkg/image`: image pull/import/build + rootfs prep
- `pkg/net`: interception, MITM, policy plumbing
- `pkg/rpc`: JSON-RPC server
- `pkg/policy`: allowlist + secret replacement
- `pkg/state`: VM/subnet state on host
- `internal/errx`: sentinel error wrapping helpers

## Build and Setup (Must Follow)

Always build with `mise`, not raw `go build`.

```bash
# one-time local tooling install
mise install
```

```bash
# macOS (usable, codesigned binary for usage and acceptance tests)
mise run build

# Linux (usable binary + one-time setup)
mise run build && sudo ./bin/matchlock setup linux
```

Linux sudo rule:
- Use `sudo` only for the one-time `setup linux` / `setup user` commands above.
- Do not run `matchlock run` or `matchlock exec` with `sudo`.
- NEVER EVER run `matchlock` with `sudo`.

## Packaging Notes

- Linux package artifacts are generated with GoReleaser/nfpm via `mise run package:linux`.
- Use `mise run package:linux:snapshot` for local snapshot/test artifacts.
- Starter package config lives in `.goreleaser.yaml` and `packaging/linux/`.
- Package lifecycle scripts must stay machine-safe: capabilities/sysctl/module loading are okay; user-specific `usermod` logic is not.

## Test and Check

```bash
mise run test
mise run test:acceptance
mise run test:coverage
mise run check
mise run check:errx
mise run fmt
mise run package:linux
mise run package:linux:snapshot
```

Testing standard:
- Use `testify/require` and `testify/assert`.
- Use `require` for hard preconditions; `assert` for follow-on checks.

Lint scope:
- `golangci-lint run` (repo-wide) reports pre-existing `unused` findings in
  files unrelated to any current change, so `mise run lint` exits non-zero.
  When a change touches a Go package, prove that package is lint-clean with a
  scoped run, e.g. `golangci-lint run ./internal/guestruntime/agent/...`, and
  require 0 issues there.

FUSE-dependent tests (`internal/guestruntime/fused` `TestFuseMount_*`):
- They self-SKIP when `fusermount3` cannot mount; a skip is not a pass. A
  session with `NoNewPrivs: 1` (e.g. the DSH sandbox) prints
  `fusermount3: mount failed: Operation not permitted` and skips — run the gate
  where FUSE is usable.
- FUSE-capable local recipe (no host privileges needed): compile
  `CGO_ENABLED=0 go test -c -o /tmp/fused.test ./internal/guestruntime/fused/`,
  then run that static binary in `docker run --rm --privileged
  -v /tmp/us006:/out:ro ubuntu:24.04` after installing `fuse3 git`, as a
  NON-root user (`runuser -u <user>`) with `HOME`/`TMPDIR` under `/tmp`.
  `--device /dev/fuse --cap-add SYS_ADMIN` mounts but fails unmount with EACCES;
  `--privileged` is required for the go-fuse `fusermount3 -u` path. The host
  AppArmor `fusermount3` profile only permits mounts under `$HOME`, `/mnt`,
  `/media`, `/run/user/<uid>` and `/tmp`, so keep `TMPDIR=/tmp`.

TAP/network acceptance tests under `NoNewPrivs: 1` (e.g. the DSH Linux sandbox):
- A session with `NoNewPrivs: 1` cannot gain `CAP_NET_ADMIN`, so any acceptance
  test that creates a TAP fails at launch with
  `create TAP device: TUNSETIFF: operation not permitted`
  (e.g. `TestSDKAltPortTCPPolicyDifferential`). `--no-network` acceptance tests
  (e.g. `TestCLIRunInteractivePTYResize`) do not need a TAP and still run.
- `matchlock rm`/`prune` also fail in that session:
  `reconcile nftables rule: netlink receive: operation not permitted`, which
  leaves the stopped VM row in `~/.matchlock/vms/state.db`. There is no
  passwordless sudo to work around it. To close such a stopped VM, call
  `state.NewManager().Remove(id)` directly (bypasses the reconciler), then
  confirm `matchlock list` is empty. Never run matchlock with `sudo`.
- When a TAP test must actually run from a `NoNewPrivs: 1` sandbox, run the
  compiled acceptance binary inside a privileged container that shares the host
  network namespace, e.g.
  `docker run --rm --privileged --network host -v /nix:/nix:ro -v "$HOME:$HOME"
  -v "$PWD:$PWD" -v /tmp/acc:/tmp/acc:ro -e HOME="$HOME"
  -e MATCHLOCK_BACKEND=qemu -e MATCHLOCK_BIN="$PWD/bin/matchlock"
  -e PATH="$HOME/.nix-profile/bin:$PATH" -w "$PWD" node:22-bookworm-slim
  sh -c 'apt-get update -qq && apt-get install -y -qq e2fsprogs ca-certificates &&
  exec /tmp/acc/acceptance.test -test.v -test.parallel 2'`.
  The container needs the host `/nix` store (the Linux `bin/matchlock` is
  dynamically linked against a Nix glibc and QEMU/erofs live there),
  `e2fsprogs` (`mke2fs`/`debugfs`), and `MATCHLOCK_BACKEND=qemu` (Firecracker is
  not installed). It also needs `ca-certificates`: `node:22-bookworm-slim` ships
  no system trust store, so the MITM proxy cannot verify upstream TLS and every
  acceptance test that expects a permitted host to succeed over HTTPS fails with
  `wget: error getting response: Invalid argument` (or `Resource temporarily
  unavailable`). The HTTP `permits` tests still pass, which makes the failure
  look like a policy bug when it is only a missing trust store.
  Run as root, so afterwards `find "$HOME/.matchlock"
  "$HOME/.cache/matchlock" -user root` and `chown`/remove anything the container
  created before trusting host state; `matchlock list` must be empty.
- Under the QEMU TCG fallback an interactive zsh (`zsh -ic ...`) in the Ubuntu
  bedlam image is slow — tens of seconds — because its `/etc/zsh/zshrc` runs a
  `compinit` sweep. Give such an exec a >=120s timeout instead of the usual 30s;
  `TestHomeResolutionCdAndZshRc` uses 180s.

Cross-platform test compilation (darwin/arm64):
- There is no macOS runner on the Linux host; prove the darwin test surface
  compiles with cross-compile checks:
  ```bash
  CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go list ./...
  for p in $(CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go list ./...); do
    CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go test -c -o /dev/null "$p" || echo "FAIL $p"
  done
  CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go test -c -tags acceptance -o /dev/null ./tests/acceptance/
  ```
  Linux-only packages (`cmd/guest-init`, `cmd/vsockprobe`, `cmd/crossconnect`,
  `internal/guestruntime/agent`, `pkg/firecracker`, `pkg/kvm`, `pkg/vm/linux`,
  `pkg/vm/qemu`, `tests/acceptance/probe/ip6probe`) are absent from the darwin
  `go list` output and need no check; `pkg/vm/darwin` is darwin-only.
- `scripts/darwin-crosscompile-gate.sh` (also `mise run check:darwin`) codifies
  this gate: it compiles every darwin package's test binary plus the acceptance
  binary, tolerates only failures whose compiler errors point into
  `Code-Hex/vz`, runs `go vet ./...`, and supports `--self-test` for its
  classification helpers. It exits non-zero on any genuine non-cgo failure.
- `scripts/linux-crosscompile-gate.sh` (also `mise run check:linux`, and part of
  `mise run check`) is the Linux counterpart: it builds `./...` for linux/amd64
  and linux/arm64, vets the linux/amd64 test surface, compiles the linux/amd64
  acceptance test binary, and supports `--self-test` without invoking Go. It
  catches linux-tagged compile breaks a darwin-only dev host would otherwise
  miss.
- `scripts/validate-darwin-altport-contract.py` (with `--self-test`) is the
  executable shape check for the out-of-repo darwin delivery contract
  `/home/kaladin/matchlock-work/matchlock-darwin-altport-contract.json`. It
  asserts the required keys, that the alt-port finding names
  `pkg/net/stack_darwin.go` `handlePassthrough`, that the resize finding names
  `pkg/vsock` `SendMessage` plus `pkg/vm/darwin` `ExecInteractive`, and that the
  coordinator action re-runs the macOS acceptance suite and compares
  `TestSDKAltPortTCPPolicyDifferential` and `TestCLIRunInteractivePTYResize`.
  Run it against the published contract; `--self-test` exercises every
  classifier without the artifact.
- `github.com/Code-Hex/vz/v3` is cgo/Objective-C and needs the macOS SDK, so
  `cmd/matchlock`, `pkg/diagnose`, `pkg/rpc`, `pkg/sandbox` and `pkg/vm/darwin`
  cannot cross-compile test binaries with `CGO_ENABLED=0`. On a real macOS host
  they build with cgo enabled; a cross-compile/vet failure whose only errors
  point into the `Code-Hex/vz/v3` module is expected, not a repo bug.
- macOS caps `sockaddr_un.sun_path` at 104 bytes (Linux: 108). Any cross-platform
  test that binds a Unix socket must create it under a short directory (with
  `t.Cleanup` removal) and assert the path length, never under `t.TempDir()`
  (which resolves under `/var/folders/...` on macOS and embeds the long test
  name). `os.MkdirTemp("", "<short>-*")` alone is not enough when TMPDIR itself
  is long; use `internal/testutil.ShortTempDir(t)` (plus
  `testutil.RequireSockPathFits`) instead of hand-rolling it. See
  `pkg/policy/network_callback_test.go`,
  `pkg/sandbox/exec_relay_test.go` and
  `internal/guestruntime/fused/caller_owner_e2e_test.go`.
- When a `//go:build linux` file defines a symbol that a cross-platform
  (acceptance) test imports, add a `//go:build !linux` sibling exposing the same
  symbol instead of gating the test linux-only. Example:
  `internal/assets/qemu-kernel/assets_other.go` defines `Ensure` returning the
  shared `ErrNotQEMUKernel` sentinel.

## Coding Standards (Explicit)

### Error handling

Use sentinel errors per package (`errors.go`) and wrap with `internal/errx`.

- Define sentinels with `errors.New`.
- Wrap underlying errors with `errx.Wrap`.
- Add context with `errx.With`.
- Use `errors.Is` at call sites.
- Avoid direct `%w` `fmt.Errorf` in packages (enforced by `mise run check:errx`).

Example pattern:

```go
var ErrParseReference = errors.New("parse image reference")

if err != nil {
    return errx.Wrap(ErrParseReference, err)
}
```

### CLI/runtime behavior

- Keep host-side behavior cross-platform unless platform-specific behavior is required.
- Preserve parity between Linux/macOS guest-agent exec semantics where feasible.
- Keep cancellation semantics intact (host cancel -> guest process termination).

## Runtime Facts Worth Remembering

### Vsock ports

- `5000`: exec service (host -> guest)
- `5001`: VFS service (guest -> host)
- `5002`: ready signal (host -> guest)

### Guest agent startup ordering (critical)

The guest-agent must bind the exec service (port `5000`) **synchronously before**
it serves the ready signal (port `5002`). The host's `waitReady` dials `5002` and
returns the instant it accepts, then immediately dials `5000` to run the
entrypoint. If `5000` is not yet bound, the kernel answers the dial with
`ECONNRESET` ("connection reset by peer") and a cold sandbox Launch fails
intermittently. This is a one-shot ordering rule — the exec listener must be in
place before the first ready accept, otherwise the QEMU/Firecracker launch path
is flaky. The regression is locked by `internal/guestruntime/agent/init_order_test.go`.

### Firecracker vsock connection model

- Host-initiated calls use `CONNECT <port>` on base `vsock.sock`.
- Guest-initiated calls use `{uds_path}_{port}` listener sockets.
- Do not mix the two patterns.

### Interactive-exec frame serialization

`pkg/vsock.SendMessage` writes the 5-byte header and the payload with two
separate `conn.Write` calls. That is safe only when a single goroutine writes
the connection. The interactive exec paths (`pkg/vm/darwin/machine.go` and
`pkg/vm/linux/backend.go` `ExecInteractive`) send `MsgTypeStdin`, `MsgTypeResize`
and `MsgTypeSignal` from independent goroutines, so they must use
`pkg/vsock.FrameWriter` (`NewFrameWriter(conn).Send(msgType, data)`): one buffer,
one locked `conn.Write` per frame, `io.ErrShortWrite` on a short write. Create
one `FrameWriter` per dialed session and route the initial `MsgTypeExecTTY`
frame through it too. The QEMU backend predates this with `vsockConn.writeFrame`
(`pkg/vm/qemu/vsockconn.go`); do not replace its semantics.

### macOS networking modes

- Default: native NAT (no interception).
- Interception mode activates when policy/secret features require it (for example `--allow-host`, `--secret`).

### Build VM resource caps

`matchlock build` treats `0` as "all host resources", which is unsafe on large
hosts. Two absolute caps apply before any VM is created
(`cmd/matchlock/cmd_build.go`):

- `--build-cpus`: the default resolves to `min(hostCPUs, api.MaxFirecrackerVCPUs)`
  (`pkg/api/cpu.go`, currently `32`); an explicit request above the limit fails
  fast. `pkg/vm/linux` `Create` independently rejects `vcpus > 32` wrapping
  `ErrInvalidCPUCount`, and the `matchlock.cpus=` boot arg uses the effective
  (capped) count.
- `--build-memory`: the default (and explicit `0`) is capped at
  `defaultMaxBuildMemoryMB` (32 GiB). All host RAM on a very large host makes the
  guest kernel memory init outlast the 30s ready window, which surfaces only as a
  ready-signal timeout.

### VMM readiness and teardown

- `pkg/vm/linux.LinuxMachine.Start` spawns exactly ONE `cmd.Wait` goroutine and
  publishes the result through a memoized `done` channel. `Stop`, `Wait`, `Close`
  and `waitForReady` all observe that channel; never call `cmd.Wait()` twice.
- If the VMM exits before the ready signal, `Start` returns an error wrapping
  `ErrVMNotReady` that includes the VMM log tail (the real `VM config error`),
  not just `ErrVMReadyTimeout`.
- `Close` must reap the VMM **independently of the caller's context** before it
  deletes a persistent `fc-*` TAP: `--graceful-shutdown` defaults to 0, so the
  normal `matchlock run` close context is already expired. `waitForVMMExit`
  provides that bounded wait; skipping it leaks the TAP with `TUNSETIFF: EBUSY`.

### VFS caller ownership

`internal/guestruntime/fused` sends the FUSE caller uid/gid in
`VFSRequest.UID/GID`; `pkg/vfs` server dispatch forwards them via an optional
`withCaller(uid, gid) Provider` hook. Ownership precedence on `RealFSProvider` is
explicit `WithOwner` > caller > upstream `0/0`. Every provider wrapper
(`MountRouter`, `interceptProvider`, `ReadonlyProvider`) must forward
`withCaller` or the caller identity is silently dropped. This is what lets
non-root git trust a FUSE-mounted repo without `safe.directory`.

### VFS op instrumentation and stats

`pkg/vfs` dispatch is instrumented through a wrapper (`dispatchForSession`) around
the unchanged `dispatchRequest`: the wrapper records always-on per-op/`err_kind`
counters and (sink permitting) `op` records, while a `opTrace.fail` helper keeps
the guest-visible errno exactly as `errnoFromError` computes it. Error replies
must always go through `opTrace.fail`/`failErrno` so the original error remains
available for `err_original`; never change `errnoFromError`'s mapping to improve
a log. `Stats()` returns the counter snapshot used by the diagnostic surfaces,
op records take their path through `observe.RedactPath` with the server's
`SetPathMode` (default prefix), and successes are sampled at debug level while
failures are always recorded.

`pkg/vfs` provider and hook instrumentation is separate from the request
counters and must stay behaviour-neutral. `RealFSProvider.ResourceStats()`
(and `ResourceStatsOf` for wrappers) returns always-on `opens`/`emfile`/`enospc`
and `errors_by_op` counters kept in a shared `providerResourceCounters` pointer:
`withCaller` clones and every wrapper (`MountRouter`, `interceptProvider`,
`ReadonlyProvider`) forward that pointer or aggregate it, so no wrapper silently
drops the counters. A `hostOpen` field on `RealFSProvider` is the (nil in
production) low-level open seam tests use to drive a deterministic EMFILE/ENOSPC
without touching process-wide `RLIMIT_NOFILE`. Error classification happens in
one deferred counter per exported operation so an error is counted once and the
returned value is never altered. `HookEngine.SetEventSink` makes a failing
`before` hook (or an `after` hook that observed a failed operation) emit one
`hook_error` record at warn level with `hook`, `phase`, `op`, redacted path,
`dur_ms`, `err_kind` and `err_original`; a nil sink keeps the hook engine
byte-identical to the pre-instrumentation behaviour.

### VFS session registry

`pkg/vfs/sessions.go` keeps an always-on, bounded registry of host VFS connections
(`Sessions()`, `SessionCounters()`, `DropSession()`) that feeds the diagnostic
surfaces: SIGUSR1 dumps, the persisted host status file, and the additive
`vfs_stats`/`vfs_drop_session` RPC methods. `HandleConnection` registers on accept
and marks the session closed exactly once with its close reason; a session is
attributed to a guest mount from the first request path that matches the mount
table via the optional `mountPathLookup` interface (`MountRouter.MountPathForPath`),
and an unmatched path never drops or breaks the session. Only the most recent
`maxRetainedClosedSessions` closed sessions are retained, while `SessionCounters`
keeps the full lost total. Request counters are atomics; the registry lock is taken
only on register/attribute/finish/error/snapshot, never on a successful dispatch.
`DropSession` marks the session closed synchronously with `observe.ReasonDiagnostic`
and closes the host side of the connection; the handler's deferred close then emits
the recorded reason instead of the read error the forced close causes, so requests
on that mount still fail with the same errno as before. Session and op records now
carry `sessions_open`/`sessions_lost` in their `counters` block and the close record
carries the redacted `mount`.

### Host mount probe and persisted host VFS status file

`VFSServer.Probe(guestPath)` performs one fresh, read-only internal dispatch
(`OpGetattr` through the configured provider, including the interception wrapper) and
returns ok, the mapped errno, `err_kind`, `err_original` and duration; the probe is a
normal dispatch, so it increments the always-on counters and never changes session or
protocol state. `VFSServer.Mounts()` enumerates configured guest mount paths through the
optional `MountPaths` provider capability (`MountRouter` implements it; the intercept
and read-only wrappers forward it and now also forward `MountPathForPath`, without which
sessions on intercepted/read-only mounts were never attributed).

`pkg/sandbox` persists the host half of `inspect --probe-mounts` to
`<vm dir>/vfs/host-status.json` (`VFSStatus()`, `ProbeVFSMounts(ctx)`): listener,
per-mount provider/session state, counters and the rlimit/fd snapshot. Writes are
temp+rename (`vfsHostStatusRename` test seam) and never fail the caller; a failed write
or rename leaves the previous complete document. Guest mount paths stay complete in the
document (the CLI matches them against the VM config) while host paths are redacted per
`--log-paths`. The document is refreshed at startup and at VFS session transitions via
`VFSServer.SetSessionObserver`, which fires once on register, once on first mount
attribution and once on close, runs outside registry locks, and recovers panics.

### `matchlock inspect --probe-mounts` (operator diagnostic)

`cmd/matchlock/cmd_inspect.go` keeps the pre-probe document byte-identical when the flag
is off (the probe section is only marshaled through the embedding
`inspectOutputWithProbe`). With the flag, `cmd/matchlock/inspect_probe_mounts.go` reports
per configured mount `host_side` (`ok|error|unknown`) and `probe` (`live|persisted`)
separately from `guest_session` (`ok|lost|unknown`): a healthy host side plus a lost guest
session is the incident signature. The persisted `host_side` is produced in production by
the read-only probe `sandbox.ProbeVFSMounts`, scheduled as a coalesced, bounded background
pass by VFS session transitions (`sandbox.onVFSSessionChange`; one worker per sandbox,
stopped in `Close`), so a mount the host can serve is recorded `ok`/`error` rather than
always `unknown`. Host-side probing dials the Firecracker-style VFS UDS
`sandbox.VFSProbeSocketPath(<vm dir>)` (`vsock.sock_5001`; `sandbox.ProbeVFSMountOverSocket`
sends one CBOR-framed `OpGetattr`), so it is only `live` when that socket exists — QEMU
(AF_VSOCK) and darwin (Virtualization.framework socket device) report the persisted
`host-status.json` with `probe=persisted`. The guest half runs `cat
/run/matchlock/vfs-status/<mount-id>.json` over the exec relay (`sandbox.ExecViaRelay`,
injectable via `inspectProbeOptions.execGuest`) under one shared bounded timeout covering
all mounts, so a hung exec cannot hang `inspect`; a missing document, relay error, timeout
or decode failure is `guest_session=unknown` with a `guest_source` explaining why. Guest
status paths/ids come from `guestfused.FusedStatusPath`/`FusedStatusMountID`, and the
exported `FusedStatusStateOK`/`FusedStatusStateLost` constants let the host read the same
values the guest writes. The guest daemon layout is recorded (`VFSHostStatus.FUSEDaemonRoots`,
`VFSMountStatus.DaemonRoot`; `sandbox.VFSDaemonRoots`/`VFSDaemonRootForMount`): in the
default single-daemon layout a mount beneath the workspace is served by the workspace
daemon, so when the exact mount document is missing inspect retries once with the owning
daemon root's document (derived from the VM config for older snapshots) and reports
`guest_status_mount`, keeping a daemon-level `lost` (which covers every mount beneath it)
visible as such. Probe reports go to stdout as JSON; the per-mount summary lines
go to stderr. Host paths (state dir, status document, probe socket, mount host path) go
through `observe.RedactPath` with the `--log-paths` mode; guest paths are not redacted.

### SIGUSR1 host VFS session dump (RPC daemon diagnostic)

`pkg/rpc/vfs_session_dump.go` installs an additive `SIGUSR1` handler for the `matchlock
rpc` daemon (`startSessionDumpSignal`, started from `Handler.Run` on its own dedicated
`os/signal` channel; `cmd/matchlock/signal.go` SIGINT/SIGTERM handling is untouched).
The extracted `handleSessionDumpSignal(vm, fallbackSink, w)` is the testable body: it
snapshots `VFSSessions()` (the always-on registry, including recently *closed* sessions
so a just-lost session is still diagnosable), emits one `state` record per session with
`reason=session_dump`, `session_id`, `session_state`, `session_requests`/
`session_errors`, `close_reason`, `op`, `err_kind`/`err_original` and the process-wide
`counters`, and writes a one-line summary per session to stderr. A dump with no VM, or
against a backend without `VFSSessions`, emits exactly one `session_dump_no_vm`/
`session_dump_unsupported` record instead of panicking; a nil sink only skips records.

Capability interfaces stay optional and independently assertable (`vfsSessionListVM`,
`vfsEventSinkVM`); `*sandbox.Sandbox` implements them via `VFSSessions()`/`VFSEventSink()`.
The handler caches the most recent VM's sink (`Handler.dumpSink`) so a post-close dump
still records into that VM's `events.jsonl`. Records are gated by one
`sink.EnabledAt(slog.LevelInfo)` atomic check (the stderr summary is written either way),
the registry snapshot is taken before any record is built, and the sink enqueue is
non-blocking, so the signal goroutine can never block request serving. Tests drive the
real goroutine through the `sessionDumpSignalNotify`/`sessionDumpSignalStop` seams rather
than signalling the whole test process.

### `matchlock log --source` (host event timeline)

`cmd/matchlock/cmd_log.go` adds an additive `--source` selector (`console`, `events`, `all`;
default `console`, which stays byte-identical to the previous behaviour). `events` prints the
host `events.jsonl` records verbatim via `state.CopyEventsFile` (rotated `.1` generation
first, then the current file; a missing file is not an error, so VMs that never emitted
records print nothing and exit 0). `all` merges console and event lines by timestamp in
`cmd/matchlock/log_merge.go`: an event record's `ts` and a leading console timestamp
(`2026-10-28T00:00:00Z`, space-separated, or slog's `time=`) are parsed; a line without a
parseable timestamp inherits the timestamp of the preceding line in its own file, and
equal timestamps keep the stable file order (console before events). `-f/--follow` keeps
flowing for every source: merged follow orders each poll batch instead of holding lines
back, and a cancelled follow is not reported as an error. An invalid `--source` value
fails with `ErrInvalidLogSource` naming the valid sources. `state.Manager.EventsPath(id)`
is the single path helper (`<vm dir>/logs/events.jsonl`).

### Sandbox VFS host startup observability

When VFS mounts are configured, `pkg/sandbox` creates the per-VM host event sink at
`<state dir>/logs/events.jsonl`, attaches it to the VFS server/hook engine with the
resolved path mode and VM id, and records the redacted mount table (guest path ->
provider type plus host path), listener kind/address, `RLIMIT_NOFILE` and open fd
count as `state` records. The VFS accept paths record a non-`net.ErrClosed` failure as
an `accept_error` record without changing control flow: the darwin loop keeps serving
after such an error, while `pkg/vfs.Serve` (the linux/QEMU listener) still returns the
error. Platform fd counting lives in `fdcount_linux.go` (`/proc/self/fd`) and
`fdcount_darwin.go` (`/dev/fd`, read with `Readdirnames` because the fdescfs entries
are live descriptors and `os.ReadDir`'s per-entry stat can fail on a busy process).

### VFS session drop acceptance coverage

`tests/acceptance/vfs_session_drop_test.go` (`//go:build acceptance`) is the
end-to-end proof for the phase-0 visibility work: seed two `host_fs` mounts, read
both (which attributes the host sessions to their guest mount paths), call the SDK
`VFSDropSession(ctx, mount)`, then require the host `session_close` record with
reason `diagnostic` in `<vm dir>/logs/events.jsonl`, exactly one guest
`session_lost` with a documented `err_kind` in `<vm dir>/logs/vm.log`, `EIO` from
the dropped mount, the guest status document reporting `lost` (sibling still
`ok`), and the sibling mount plus `matchlock exec`/`list` still healthy. It runs
on the macOS/Virtualization.framework host in seconds; the guest status document
is read with `cat /run/matchlock/vfs-status/<mount-id>.json` over the exec relay.

The session key in these records must correlate: the host derives the guest's
`cid:port` from the connection peer (Virtualization.framework's
`vz.VirtioSocketConnection` exposes the peer ports because its `net.Addr` is an
unnamed socketpair; QEMU/AF_VSOCK exposes the peer address), and the guest
resolves its real CID with `IOCTL_VM_SOCKETS_GET_LOCAL_CID` (on a connected client
socket, whose `getsockname` reports `VMADDR_CID_ANY`; the pinned 6.19.8 kernel
returns ENOTTY for the per-socket form and reports the CID on `/dev/vsock`, so
both sources are tried) and pairs it with its port.
`TestVFSDropSessionObservability` pins the equality on a vsock transport; only
the Firecracker UDS path is exempt, because its host key is a socket path while
the guest reports `cid:port` (the test then asserts non-empty keys only). When
neither side can resolve a CID both fall back to the documented port-only
`observe.SessionKey` form. `pkg/vfs`/`internal/guestruntime/fused` unit tests
pin both forms with fake vsock addresses.

Mount isolation for the test needs `sdk.WithExactDestinations()`
(`CreateOptions.ExactDestinations` -> `vfs.exact_destinations`, additive and
off by default): without it every mount beneath one workspace is served by a
single guest `guest-fused` daemon over ONE VFS connection, so dropping that
mount's session kills every mount in that workspace. Exact destinations give
each destination its own daemon and session, which is the shape the incident VM
used.

### Exec relay session instrumentation

`pkg/sandbox/exec_relay.go` records exec-relay connection lifecycle to the same
host event sink (component `exec_relay`): one debug-level `session_open` and at
most one `session_close` per connection, with the method name (`exec`,
`exec_interactive`, `exec_pipe`, `port_forward`, `allow_list_*`), the redacted
peer/socket identity, `dur_ms` and `err_kind`/`err_original`. The close reason is
`client_disconnect` when the cancellation watcher observes the peer drop,
`read_header` when no complete header arrived, `unknown` for an unrecognised
first message, and `completed` otherwise.

The close record is latched (`relaySession.finish` CAS), so the watcher and the
handler can race without producing a duplicate record; instrumentation has no
deadlines, retries or new error paths. `NewExecRelay` is unchanged and nil-safe;
`NewExecRelayWithEventSink` injects a sink for tests, and `StartExecRelay`
propagates the sandbox sink/path mode/VM id (which exist when VFS mounts are
configured). Lifecycle records are gated at debug so the default level stays
byte-identical.

### Guest agent lifecycle instrumentation

`internal/guestruntime/agent` records its own lifecycle to the guest console
(captured in `<vm state dir>/logs/vm.log`) through an `internal/observe` sink
whose `Options.Writer` is stderr; there is no sink file in the guest. The sink is
asynchronous, bounded and failure-isolated, so a slow or broken console can only
drop records and increment counters. `startAgentEventRecorder` is installed in
`Run()`; tests inject a file-backed sink with `setAgentEventSink` and stub the
vsock peer with `setVsockPeerAddrFn`.

The agent emits debug-level `session_open`/`session_close` records for accepted
connections on ports 5000 (exec) and 5002 (ready), carrying the service port as
`listener` (`vsock:5000`) and the peer as `session` (`cid:port`), the same key
the host VFS records use. `vsockPeerAddr` must use a raw `getpeername(2)` with
the repo's `sockaddrVM`: Go's `syscall.Getpeername` has no AF_VSOCK mapping and
returns EAFNOSUPPORT. The agent's `readFull` returns its own `ErrEOF` sentinel,
so `agentErrKind` maps it to `observe.ErrKindEOF` for the close record.

Exec sessions emit `op` records with reason `exec_start`/`exec_end` carrying
`command` and `exit_code` (a pointer, so exit 0 is still recorded). The end
record is latched (`execSession.finish` CAS) and emitted from a `defer`, so every
handler exit path (including early errors) yields exactly one end record.
`sendMessage` still ignores relay write errors but counts them
(`relayWriteErrors`); the counter must never change the write result.

### Guest fused VFS-session instrumentation

`internal/guestruntime/fused` instruments the guest side of a `host_fs` mount
without changing any FUSE reply: every former bare `return syscall.EIO` site
now calls `(*VFSClient).fail(op, ino, err)`, which increments the always-on
`errors_by_op`/total counters and returns the identical `syscall.EIO`. The
first transport failure is latched (atomic CAS) and emits exactly one
debug-level `session_lost` record (component `fused`, `err_kind`, requests so
far, failing op/inode, `err_original`); later failures only increment counters,
so a permanently broken mount cannot flood the guest console. Records go to the
guest console via `startFusedEventRecorder` (a `observe.Options.Writer` sink on
stderr, installed in `Run()`); tests inject a file sink with
`setFusedEventSink`. `internal/guestruntime/fused/main.go` must contain no bare
`syscall.EIO` (locked by `TestNoBareEIOInMain`).

The guest `session` value is its local vsock `cid:port`, resolved once after
dial with a raw `getsockname(2)` (`fusedLocalPeerAddr`, stubbed in tests via
`fusedLocalPeerAddrFn`; AF_UNIX socketpairs have no vsock identity). The host
observes the same address as the connection peer, so host `session_*` and guest
`session_lost` records correlate on that key. Client counters are exposed by
`(*VFSClient).Stats()` for later diagnostics.

`internal/guestruntime/fused/status.go` writes a guest-local mount status
document to `/run/matchlock/vfs-status/<short-sha256-of-mount-path>.json` (`ok`
after mount completion, `lost` on the first failure with `last_error`/`last_op`,
updated on later failures). The directory is outside every FUSE mount, so an
operator can read it when the mount returns EIO. Writes are atomic (temp file in
the same directory plus rename), and a write failure is logged once and ignored:
it can never change a FUSE result. `FusedStatusDir`/`FusedStatusPath`/
`FusedStatusMountID`/`FusedStatusRecord` are exported so the host CLI shares the
naming rule; tests override the directory through `fusedStatusDirFn` and the
rename step through `fusedStatusRename`.

### QEMU-only acceptance gating

Tests that derive a `qm-*` TAP or need QEMU devices must gate on
`MATCHLOCK_BACKEND=qemu` (see `tests/acceptance/qemu_backend_gate_test.go`,
which has no build tag and is unit-tested by `TestQEMUBackendGate`). On a KVM host
the default Firecracker backend creates `fc-*` TAPs, so a `qm-*` assertion can
never pass.

### Observability settings transport

`--log-paths` / `MATCHLOCK_LOG_PATHS` (`prefix` default, `full`, `hash`) chooses how
paths are rendered in structured event records. The CLI validates it at startup
(an invalid value fails every command). A non-default mode is announced to the
guest as the `matchlock.log_paths=` kernel argument; `cmd/guest-init` parses it
leniently (invalid -> `prefix`, never a boot failure) and exports
`MATCHLOCK_LOG_PATHS` for the guest-fused/guest-agent runtimes. The guest agent
filters that variable out of the workload environment via
`filterSandboxEnv`, so it is not part of the workload contract. Default/`prefix`
emits no kernel argument, keeping an unconfigured command line byte-identical.

### Guest swap device isolation

`matchlock run --swap <MB>` attaches a raw swap block device that `guest-init`
(PID 1) enables before the launcher drops `CAP_SYS_ADMIN`. Access to the block
device is DAC-governed, not `CAP_SYS_ADMIN`-governed, so after `swapon` guest-init
pins the node to `root:root` `0600` (`restrictSwapDevice` in
`cmd/guest-init/main.go`); devtmpfs already defaults to `0600 0:0`, so the chmod
is a forward guarantee. A non-root workload gets EACCES; a root workload keeps
`CAP_DAC_OVERRIDE`/`CAP_MKNOD` (only SYS_PTRACE/SYS_ADMIN/SYS_MODULE/SYS_RAWIO/
SYS_BOOT are dropped) and can read the device or recreate the node from
`/sys/block/<dev>/dev` — residual risk, bindable only by a device cgroup/BPF
policy. Do not hide the node; a present 0600 node yields a clear EACCES.

Live acceptance coverage lives in `tests/acceptance/swap_test.go`
(`//go:build acceptance`, `TestSwap*`). It uses `--no-network` because swap is a
block-device feature independent of TAP networking, which also lets it run under
a `NoNewPrivs` harness; it drives a detached `--rm=false` sandbox, reads
`/proc/swaps`, and falls back to `state.NewManager().Remove(id)` when
`matchlock rm` cannot reconcile nftables. The pressure case allocates and touches
384 MB in a 256 MB guest with `python3` (the bedlam image has no stress-ng) and
asserts `/proc/swaps` `used > 0` while the workload survives, and that the same
workload without `--swap` fails.

## JSON-RPC Surface (Current)

- `create`
- `exec`
- `exec_stream`
- `write_file`
- `read_file`
- `list_files`
- `allow_list_add`
- `allow_list_delete`
- `port_forward`
- `vfs_stats` (additive diagnostic)
- `vfs_drop_session` (additive diagnostic)
- `cancel`
- `close`

`cancel` should reliably stop in-flight execution via context cancellation and connection teardown.

`vfs_stats` and `vfs_drop_session` are optional backend capabilities
(`vfsStatsVM`/`vfsDropSessionVM` in `pkg/rpc/vfs.go`), so a VM that does not
implement them answers a clear "not supported" error (code `-32600`) instead
of panicking and no existing `VM` mock/backend had to change. `vfs_stats`
returns the always-on `vfs.VFSServer.Stats()` counters plus the host event sink
`dropped` count; `vfs_drop_session` takes a guest `mount` path, closes exactly
that mount's host-side VFS session with close reason `diagnostic`, and errors
only for an unknown path. The sandbox side is
`pkg/sandbox/vfs_diagnostics.go`; the SDK wrappers are
`(*Client).VFSStats(ctx)` / `(*Client).VFSDropSession(ctx, mount)` in
`pkg/sdk/vfs.go`.

## Kernel and Images (Minimal)

- Kernel version is pinned in `pkg/kernel/kernel.go` and distributed via GHCR.
- Guest kernel configs live under `guest/kernel/`.
- Image cache/local store lives under `~/.cache/matchlock/images/`.
- **Two kernel artifacts coexist** under `~/.cache/matchlock/kernels/<ver>/`: `kernel` (ELF vmlinux, Firecracker/generic) and `kernel-qemu` (bzImage, QEMU amd64). They are NOT interchangeable — QEMU's `-kernel` requires the bzImage. When a `file://` kernel ref is supplied on the amd64 QEMU backend it must point at a bootable bzImage, or QEMU exits (`qemu exited: exit status 1`); the default (no override) path resolves the vendored `kernel-qemu` automatically.

## Useful CLI Examples

```bash
matchlock run --image alpine:latest cat /etc/os-release
matchlock run --image alpine:latest -it sh
matchlock run --image alpine:latest --rm=false
matchlock exec <vm-id> echo hello
matchlock list
matchlock kill <vm-id>
matchlock prune
matchlock rpc
```

## Known Constraints

- macOS backend supports Apple Silicon only (not Intel).
- gVisor userspace stack is used on macOS interception path; Linux uses nftables.
- Some subsystems still need deeper tests (see package tests and acceptance coverage).
