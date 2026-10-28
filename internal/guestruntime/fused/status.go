package guestfused

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/jingkaihe/matchlock/internal/observe"
)

const (
	// defaultFusedStatusDir is the guest-local directory for VFS mount status
	// documents. It is deliberately outside every FUSE mount (the workspace),
	// so an operator can stat and read it even when the mount returns EIO.
	defaultFusedStatusDir = "/run/matchlock/vfs-status"

	// fusedStatusStateOK and fusedStatusStateLost are the two documented
	// session states of a mount status document.
	fusedStatusStateOK   = "ok"
	fusedStatusStateLost = "lost"

	// fusedStatusMountIDLength is the number of sha256 hex characters used as
	// the stable on-disk mount identifier.
	fusedStatusMountIDLength = 16
)

// The two documented session states are also exported so the host CLI
// (`matchlock inspect --probe-mounts`) reads the same values the guest writes.
const (
	FusedStatusStateOK   = fusedStatusStateOK
	FusedStatusStateLost = fusedStatusStateLost
)

// fusedStatusDirFn resolves the status directory. Production uses the fixed
// guest path; tests substitute a temporary directory without touching /run.
var fusedStatusDirFn = func() string { return defaultFusedStatusDir }

// fusedStatusRename is the atomic-replacement seam. It is a variable so tests
// can observe the old document during the write and simulate rename failures.
var fusedStatusRename = os.Rename

// FusedStatusRecord is the on-disk schema of a guest VFS mount status document.
// It is deliberately small and self-contained: an operator (or the host CLI)
// can read it without going through the possibly-broken FUSE mount. `requests`
// is the number of VFS requests observed when the document was written.
type FusedStatusRecord struct {
	Mount     string `json:"mount"`
	State     string `json:"state"`
	Since     string `json:"since"`
	LastError string `json:"last_error,omitempty"`
	LastOp    string `json:"last_op,omitempty"`
	Requests  uint64 `json:"requests"`
}

// FusedStatusDir returns the guest directory holding mount status documents.
func FusedStatusDir() string {
	if fusedStatusDirFn == nil {
		return defaultFusedStatusDir
	}
	return fusedStatusDirFn()
}

// FusedStatusMountID returns the stable, filesystem-safe identifier for a guest
// mount path: a short sha256 of the path. The same path always yields the same
// id and different paths yield different ids.
func FusedStatusMountID(mountPath string) string {
	sum := sha256.Sum256([]byte(mountPath))
	return hex.EncodeToString(sum[:])[:fusedStatusMountIDLength]
}

// FusedStatusPath returns the status document path for a guest mount path.
func FusedStatusPath(mountPath string) string {
	return filepath.Join(FusedStatusDir(), FusedStatusMountID(mountPath)+".json")
}

// fusedStatusRecorder writes the status document for one mount. It is attached
// to the VFSClient of that mount and driven by the mount transition and by the
// same latched failure path that emits session_lost.
type fusedStatusRecorder struct {
	mount string
	dir   string
	path  string
	now   func() time.Time

	mu          sync.Mutex
	record      FusedStatusRecord
	writeFailed bool
}

// newFusedStatusRecorder builds the recorder for a raw guest mount path. It
// creates nothing on disk until the first transition is written.
func newFusedStatusRecorder(mountPath string) *fusedStatusRecorder {
	return &fusedStatusRecorder{
		mount: mountPath,
		dir:   FusedStatusDir(),
		path:  FusedStatusPath(mountPath),
		now:   time.Now,
	}
}

// mountSucceeded records the ok transition after mount completion. It never
// downgrades an already-lost session (the mount cannot complete after a loss,
// but the guard keeps the document monotonic).
func (r *fusedStatusRecorder) mountSucceeded() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.record.State == fusedStatusStateLost {
		return
	}
	r.record = FusedStatusRecord{
		Mount: r.mount,
		State: fusedStatusStateOK,
		Since: r.timestamp(),
	}
	r.writeLocked()
}

// recordFailure updates the document for a failed operation. The first failure
// transitions the state to lost and latches `since`; later failures keep that
// transition time and only refresh the last error/operation and the request
// count. It never emits a session_lost event (that latch belongs to the client),
// and a write failure never changes the caller's syscall.EIO result.
func (r *fusedStatusRecorder) recordFailure(op string, err error, requests uint64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.record.State != fusedStatusStateLost {
		r.record.State = fusedStatusStateLost
		r.record.Mount = r.mount
		r.record.Since = r.timestamp()
	}
	r.record.LastError = fusedStatusErrorText(err, op)
	r.record.LastOp = op
	r.record.Requests = requests
	r.writeLocked()
}

// timestamp formats the current time as RFC3339 UTC.
func (r *fusedStatusRecorder) timestamp() string {
	now := time.Now
	if r.now != nil {
		now = r.now
	}
	return now().UTC().Format(time.RFC3339)
}

// writeLocked atomically replaces the status document. Status-file problems are
// reported once and then ignored: instrumentation must never affect a FUSE
// operation result.
func (r *fusedStatusRecorder) writeLocked() {
	if err := writeFusedStatusFile(r.dir, r.path, r.record); err != nil {
		if !r.writeFailed {
			r.writeFailed = true
			fmt.Fprintf(os.Stderr, "guest-fused: write VFS status %s: %v\n", r.path, err)
		}
	}
}

// fusedStatusErrorText renders the last error for the document. A nil error
// (the fail-closed degenerate-lookup guard) still yields a non-empty value so a
// lost document always explains itself.
func fusedStatusErrorText(err error, op string) string {
	if err != nil {
		return observe.DescribeError(err)
	}
	return fmt.Sprintf("%s failed with EIO", op)
}

// writeFusedStatusFile writes rec to target atomically: the JSON document is
// written to a temporary file in the same directory and renamed into place, so
// a reader always sees either the previous complete document or the new one,
// never a partial write.
func writeFusedStatusFile(dir, target string, rec FusedStatusRecord) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".vfs-status-*.tmp")
	if err != nil {
		return err
	}
	// CreateTemp uses 0600; a status document is diagnostic and should stay
	// readable by an operator (or the host-side reader) without extra rights.
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := fusedStatusRename(tmpName, target); err != nil {
		return err
	}
	tmpName = ""
	return nil
}
