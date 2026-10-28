# VFS Interception

VFS interception lets you inspect and control filesystem operations on mounted guest paths from the host side.

## Rule Model

Each rule has:
- `phase`: `before` or `after`
- `ops`: operation filter (`create`, `write`, `read`, etc.)
- `path`: filepath-style glob (for example `/workspace/*`)

Behavior by phase:
- `before`: supports wire `action=block`, SDK `action_hook` callbacks, and SDK `mutate_hook` callbacks
- `after`: supports SDK `hook` and `dangerous_hook` callbacks

## Host Rules vs SDK-Local Hooks

There are two different enforcement paths:

- Host wire rules (`action=block`) are sent to the sandbox and evaluated inside host VFS interception.
- SDK-local callbacks (`action_hook`, `mutate_hook`, `hook`, `dangerous_hook`) run in your SDK process.

For `action_hook`, matching is based on the SDK API operation:

- `WriteFile`/`WriteFileMode` -> `op=write`
- `ReadFile` -> `op=read`
- `ListFiles` -> `op=readdir`

So an `action_hook` with `ops=[create]` will not match `WriteFile`.
If you want to block create of a file, use a host wire rule with `action=block` and `ops=[create]`.
If you want to block SDK write calls directly, use `action_hook` with `ops=[write]`.

Example:

```go
Rules: []sdk.VFSHookRule{
	// Host-side VFS create enforcement.
	{
		Phase:  sdk.VFSHookPhaseBefore,
		Ops:    []sdk.VFSHookOp{sdk.VFSHookOpCreate},
		Path:   "/workspace/blocked-create.txt",
		Action: sdk.VFSHookActionBlock,
	},
	// SDK-local write call enforcement.
	{
		Phase: sdk.VFSHookPhaseBefore,
		Ops:   []sdk.VFSHookOp{sdk.VFSHookOpWrite},
		Path:  "/workspace/blocked-write.txt",
		ActionHook: func(ctx context.Context, req sdk.VFSActionRequest) sdk.VFSHookAction {
			return sdk.VFSHookActionBlock
		},
	},
}
```

## Go SDK

Use typed constants for phases and ops:

```go
sandbox := sdk.New("alpine:latest").WithVFSInterception(&sdk.VFSInterceptionConfig{
	Rules: []sdk.VFSHookRule{
		{
			Phase:  sdk.VFSHookPhaseBefore,
			Ops:    []sdk.VFSHookOp{sdk.VFSHookOpCreate},
			Path:   "/workspace/blocked.txt",
			Action: sdk.VFSHookActionBlock,
		},
		{
			Phase: sdk.VFSHookPhaseBefore,
			Ops:   []sdk.VFSHookOp{sdk.VFSHookOpWrite},
			Path:  "/workspace/mutated.txt",
			MutateHook: func(ctx context.Context, req sdk.VFSMutateRequest) ([]byte, error) {
				return []byte("mutated-by-hook"), nil
			},
		},
		{
			Phase: sdk.VFSHookPhaseAfter,
			Ops:   []sdk.VFSHookOp{sdk.VFSHookOpWrite},
			Path:  "/workspace/*",
			Hook: func(ctx context.Context, event sdk.VFSHookEvent) error {
				fmt.Printf("op=%s path=%s size=%d mode=%#o uid=%d gid=%d\n",
					event.Op, event.Path, event.Size, event.Mode, event.UID, event.GID)
				return nil
			},
		},
		{
			Phase: sdk.VFSHookPhaseAfter,
			Ops:   []sdk.VFSHookOp{sdk.VFSHookOpWrite},
			Path:  "/workspace/trigger.txt",
			DangerousHook: func(ctx context.Context, client *sdk.Client, event sdk.VFSHookEvent) error {
				_, err := client.Exec(ctx, "echo hook >> /workspace/hook.log")
				return err
			},
		},
	},
})
```

See full runnable examples:
- [`examples/go/basic/main.go`](../examples/go/basic/main.go)
- [`examples/go/vfs_hooks/main.go`](../examples/go/vfs_hooks/main.go)

## Python SDK

Use exported constants for phases and ops:

```python
from matchlock import (
    Sandbox,
    VFSInterceptionConfig,
    VFSHookRule,
    VFSMutateRequest,
    VFS_HOOK_ACTION_BLOCK,
    VFS_HOOK_PHASE_BEFORE,
    VFS_HOOK_PHASE_AFTER,
    VFS_HOOK_OP_CREATE,
    VFS_HOOK_OP_WRITE,
)

def after_write(event):
    print(
        f"op={event.op} path={event.path} size={event.size} "
        f"mode={oct(event.mode)} uid={event.uid} gid={event.gid}"
    )

def dangerous_after_write(client, event):
    client.exec("echo hook >> /workspace/hook.log")

def mutate_write(req: VFSMutateRequest) -> bytes:
    return b"mutated-by-hook"

sandbox = Sandbox("alpine:latest").with_vfs_interception(
    VFSInterceptionConfig(
        rules=[
            VFSHookRule(
                phase=VFS_HOOK_PHASE_BEFORE,
                ops=[VFS_HOOK_OP_CREATE],
                path="/workspace/blocked.txt",
                action=VFS_HOOK_ACTION_BLOCK,
            ),
            VFSHookRule(
                phase=VFS_HOOK_PHASE_BEFORE,
                ops=[VFS_HOOK_OP_WRITE],
                path="/workspace/mutated.txt",
                mutate_hook=mutate_write,
            ),
            VFSHookRule(
                phase=VFS_HOOK_PHASE_AFTER,
                ops=[VFS_HOOK_OP_WRITE],
                path="/workspace/*",
                hook=after_write,
            ),
            VFSHookRule(
                phase=VFS_HOOK_PHASE_AFTER,
                ops=[VFS_HOOK_OP_WRITE],
                path="/workspace/trigger.txt",
                dangerous_hook=dangerous_after_write,
            ),
        ],
    )
)
```

See full runnable examples:
- [`examples/python/basic/main.py`](../examples/python/basic/main.py)
- [`examples/python/vfs_hooks/main.py`](../examples/python/vfs_hooks/main.py)

## Recursion and Safety

- `hook` callbacks are `after`-only and run with recursion suppression enabled.
- `dangerous_hook` callbacks are `after`-only and bypass recursion suppression.
- When SDK after-event callbacks (`hook`/`dangerous_hook`) are present, event emission is enabled automatically for interception.

## Host-Side Dynamic Mutate (Go, In-Process)

If you are wiring `pkg/vfs` directly in host Go code, `mutate_write` can be dynamic per write:

```go
hooks := vfs.NewHookEngine([]vfs.HookRule{
	{
		Phase:  vfs.HookPhaseBefore,
		Ops:    []vfs.HookOp{vfs.HookOpWrite},
		Action: vfs.HookActionMutateWrite,
		MutateWriteFunc: func(ctx context.Context, req vfs.MutateWriteRequest) ([]byte, error) {
			// Decide replacement bytes dynamically from metadata.
			// req has: path, size, offset, mode, uid, gid.
			return []byte("prefix:" + req.Path), nil
		},
	},
})
```

Notes:
- This is host in-process only (`pkg/vfs` / `pkg/sandbox` integration), not JSON-RPC payload.
- Returning an error from `MutateWriteFunc` fails the write.

## Observability and Troubleshooting

A `host_fs` mount is served by `guest-fused` over vsock port 5001 to the host
VFS server. The mount can lose that session while the guest daemon stays alive;
afterwards every operation on the mount returns `EIO`, including `stat` of the
mount root, so you cannot read your way to a diagnosis through the filesystem.
The surfaces below record the host side and the guest side separately so the
next occurrence is diagnosable without hand-written AF_VSOCK probes.

This instrumentation is **visibility-only**: there is no reconnect and no
retry, no new timeouts (no new idle/dial timeouts), the errno returned to the
guest is unchanged (`EIO`), and `kill`/`gc`/`exec` semantics are unchanged. Logging is
failure-isolated: a broken or full log sink can drop records but never changes
an operation's result.

### Host event timeline (`events.jsonl`)

Host records are JSONL written to `<state dir>/logs/events.jsonl`, where the
default state dir is `~/.matchlock/vms/<vm-id>`. The sink is bounded and may
rotate the previous generation to `events.jsonl.1`; read both files for a
complete timeline. Guest records are written to the guest console, captured at
`<state dir>/logs/vm.log`. Records never contain file contents.

Documented record fields:

| Field | Meaning |
|-------|---------|
| `ts` | RFC3339 UTC timestamp |
| `vm_id` | sandbox id |
| `side` | `host` or `guest` |
| `component` | `vfs`, `exec_relay`, `fused` or `agent` |
| `event` | `session_open`, `session_close`, `session_lost`, `op`, `hook_error`, `accept_error` or `state` |
| `reason` | exit reason or state transition (for example `read_header`, `read_body`, `cbor_decode`, `marshal`, `write`, `diagnostic`, `session_dump`) |
| `session` | vsock identity; host and guest records for the same connection correlate on `cid:port` (see below) |
| `mount` | guest mount path the session belongs to (when attributed) |
| `provider` | provider type and host path for `host_fs` |
| `op`, `ino`, `bytes`, `dur_ms` | operation name, inode, byte count and duration |
| `err_kind` | `eof`, `econnreset`, `epipe`, `emfile`, `enospc`, `cbor`, `write`, `read`, `other` |
| `errno_mapped` | errno mapped for the guest |
| `err_original` | original error text, so `EIO` becomes `EIO <- *fs.PathError: open ...: too many open files` |
| `counters` | requests, errors, sessions_open, sessions_lost, dropped |

Startup and session-transition `state` records also carry `listener`,
`nofile_limit`, `nofile_cur`, `open_fds`, and per-session `session_id`,
`session_state`, `close_reason`, `session_requests`/`session_errors` on dumps.

Session correlation: the host derives the key from the accepted connection's
peer ports on backends that expose them (Virtualization.framework's
`vz.VirtioSocketConnection`, whose `net.Addr` is an unnamed socketpair) and from
the peer address on QEMU/AF_VSOCK, while the guest resolves its real CID with
`IOCTL_VM_SOCKETS_GET_LOCAL_CID` (per socket, falling back to the `/dev/vsock`
device where the per-socket form is unsupported) and pairs it with the port from
`getsockname`.
Both sides therefore emit the same `cid:port` for one connection. When neither
side can resolve a CID (a kernel without that ioctl) both fall back to the
documented port-only form. The one documented exception is the Firecracker UDS
transport: the host key is the socket path while the guest reports `cid:port`, so
that pair is not correlatable (the records stay self-describing).

### Path redaction

Paths in records are rendered according to `--log-paths` /
`MATCHLOCK_LOG_PATHS`: `prefix` (default, first two components plus `...`),
`full`, or `hash` (deterministic short sha256). An invalid value fails the CLI
at startup instead of silently changing policy. The host announces a non-default
mode to the guest kernel command line, and guest-init exports it to
`guest-fused`/`guest-agent`, so both sides apply the same redaction.

### Guest mount status file

On state transitions `guest-fused` writes a status document to
`/run/matchlock/vfs-status/<mount-id>.json`. `<mount-id>` is the first 16 hex
characters of `sha256(mount path)`, so it is stable and filesystem-safe. A
document is written **per daemon**: one for the workspace root in the default
single-daemon layout (where that daemon serves every mount beneath it), and one
per exact destination in exact-destinations mode. The
directory sits outside every FUSE mount, which is what makes it readable when
the mount itself returns `EIO`. The document fields are:

| Field | Meaning |
|-------|---------|
| `mount` | guest mount path |
| `state` | `ok` or `lost` |
| `since` | transition timestamp |
| `last_error` | last transport error text (on `lost`) |
| `last_op` | operation that failed |
| `requests` | VFS requests observed when the document was written |

Writes are atomic (temp file plus rename) and a write failure never changes a
FUSE result.

### Reading the host timeline

`matchlock log` gains an additive `--source` selector. Without it the command is
byte-identical to previous releases (console log only):

```bash
matchlock log <id> --source=console   # default: console/guest log
matchlock log <id> --source=events    # host events.jsonl, rotated .1 first
matchlock log <id> --source=all       # console and events merged by timestamp
```

`--source=console|events|all` accepts `-f/--follow`. A missing
`events.jsonl` is not an error: `events` prints nothing and exits 0, and `all`
prints only the console timeline. An invalid source is rejected with an error
naming the valid values.

### Probing mounts (`matchlock inspect --probe-mounts`)

`matchlock inspect <id> --probe-mounts` is read-only and reproduces the manual
diagnosis as a product feature. For every configured mount the JSON document on
stdout (and the one-line-per-mount summary on stderr) reports:

- `host_side`: `ok`, `error` or `unknown`. The persisted
  `<state dir>/vfs/host-status.json` is refreshed by a real read-only host probe
  that is scheduled (coalesced and bounded, off the request path) by VFS session
  transitions, so a mount the host can serve reports `ok` even on backends with
  no dialable UDS listener;
- `probe=live|persisted`: `live` when this command made a fresh probe
  connection to the host VFS listener, or `persisted` when it read the last
  snapshot written by the host's background probe because the backend has no
  dialable UDS listener (QEMU/AF_VSOCK and macOS/Virtualization.framework);
- `guest_session`: `ok`, `lost` or `unknown`, read from the guest status file
  above over the exec relay, with a `guest_source` explaining an `unknown`
  (missing file, timeout, relay error, decode error);
- `daemon_root` and `guest_status_mount`: the guest-fused daemon root that
  serves the mount and the guest path whose status document actually answered.

A healthy `host_side` together with `guest_session=lost` is the incident
signature: the host VFS server is fine and the guest's session is gone.

The guest status lookup is per daemon, not per configured mount: inspect first
reads the document for the exact mount path, and when that document is absent it
retries once with the owning daemon root's document (recorded in the host status
snapshot, or derived from the VM config for older snapshots) inside the same
shared guest budget. In the default single-daemon layout, `guest_session`
therefore reflects the workspace daemon document and a `lost` daemon document
means every mount beneath that daemon is lost; `guest_status_mount` makes that
daemon-level answer visible so it is never mistaken for a per-mount one. The guest
read shares one bounded timeout across all mounts, so a hung exec cannot hang
`inspect`. Host paths are redacted per `--log-paths`; guest paths stay complete.

### SIGUSR1 session dump

Sending `SIGUSR1` to the `matchlock rpc` daemon (`kill -USR1 <pid>`) dumps the
live VFS session registry. This is an additional handler; the existing
SIGINT/SIGTERM handling is untouched. The dump emits one `state` record with
`reason=session_dump` per known session (including recently closed sessions, so
a just-lost session is still visible) carrying peer, mount, state, request/error
counters, close reason and last error, plus one summary line per session on
stderr. With no VM it emits a single `session_dump_no_vm` record; against a
backend without a session registry it emits `session_dump_unsupported`. The
handler only reads state and enqueues records without blocking, so it cannot
stall request serving.

### Additive RPC methods

The RPC server exposes two optional, additive diagnostic methods; older clients
that do not know them are unaffected, and a backend that does not implement them
answers a clear "not supported" error (code `-32600`):

- `vfs_stats` (no params) returns the always-on host VFS counters: `requests`,
  `errors`, `sessions_open`, `sessions_lost`, `dropped` (records dropped by a
  full sink queue), `ops` and `errors_by_kind`.
- `vfs_drop_session` takes `{"mount": "/workspace"}` and deliberately closes the
  host side of exactly that mount's session with `close_reason=diagnostic`. It
  returns the closed session (`id`, `session`, `mount`, `state`, `close_reason`,
  `requests`, `errors`). Other mounts keep serving, and operations on the
  dropped mount still return the same `EIO` as any transport failure. An unknown
  mount path is the only error case.

The Go SDK exposes both as `VFSStats(ctx)` and `VFSDropSession(ctx, mount)`.

### Diagnosis walkthrough

1. `matchlock log <id> --source=all` (or `--source=events`) and look for a
   `session_close` record with an exit reason and `err_kind`/`err_original`.
2. `matchlock inspect <id> --probe-mounts`: `host_side=ok` with
   `guest_session=lost` confirms the host VFS server is healthy and the guest
   session is dead; `probe=persisted` tells you the report came from the stored
   snapshot rather than a live dial.
3. `matchlock exec <id> -- cat /run/matchlock/vfs-status/<mount-id>.json` (or
   let `inspect` read it) for the guest's own view: `state`, `last_error`,
   `last_op`.
4. `kill -USR1 <matchlock-rpc-pid>` for a session-registry snapshot when you need
   the exact peer/mount/counters at that moment.
5. Use `vfs_stats` for always-on totals and `vfs_drop_session` to reproduce a
   lost session deterministically in tests.
