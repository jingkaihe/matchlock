package vfs

import (
	"os"
	"syscall"
)

type ReadonlyProvider struct {
	inner Provider
}

func NewReadonlyProvider(inner Provider) *ReadonlyProvider {
	return &ReadonlyProvider{inner: inner}
}

// withCaller forwards the requesting identity to the wrapped provider when it
// supports it, so a read-only host_fs mount still reports the FUSE caller's
// ownership instead of the 0/0 default.
func (p *ReadonlyProvider) withCaller(uid, gid int) Provider {
	if p == nil {
		return nil
	}
	clone := *p
	if inner, ok := p.inner.(interface {
		withCaller(uid, gid int) Provider
	}); ok {
		clone.inner = inner.withCaller(uid, gid)
	}
	return &clone
}

func (p *ReadonlyProvider) Readonly() bool { return true }

// MountPaths forwards the wrapped provider's configured guest mount paths so
// diagnostic mount enumeration still sees the mount table through the
// read-only wrapper.
func (p *ReadonlyProvider) MountPaths() []string {
	if p == nil {
		return nil
	}
	if lister, ok := p.inner.(interface{ MountPaths() []string }); ok {
		return lister.MountPaths()
	}
	return nil
}

// MountPathForPath forwards the wrapped provider's mount attribution lookup, so
// a session on a read-only mount can still be attributed to its guest path.
func (p *ReadonlyProvider) MountPathForPath(path string) string {
	if p == nil {
		return ""
	}
	if lookup, ok := p.inner.(mountPathLookup); ok {
		return lookup.MountPathForPath(path)
	}
	return ""
}
func (p *ReadonlyProvider) Stat(path string) (FileInfo, error)      { return p.inner.Stat(path) }
func (p *ReadonlyProvider) ReadDir(path string) ([]DirEntry, error) { return p.inner.ReadDir(path) }

func (p *ReadonlyProvider) Open(path string, flags int, mode os.FileMode) (Handle, error) {
	if flags&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0 {
		return nil, syscall.EROFS
	}
	h, err := p.inner.Open(path, flags, mode)
	if err != nil {
		return nil, err
	}
	return &readonlyHandle{inner: h}, nil
}

func (p *ReadonlyProvider) Create(path string, mode os.FileMode) (Handle, error) {
	return nil, syscall.EROFS
}

func (p *ReadonlyProvider) Chmod(path string, mode os.FileMode) error { return syscall.EROFS }
func (p *ReadonlyProvider) Mkdir(path string, mode os.FileMode) error { return syscall.EROFS }
func (p *ReadonlyProvider) Remove(path string) error                  { return syscall.EROFS }
func (p *ReadonlyProvider) RemoveAll(path string) error               { return syscall.EROFS }
func (p *ReadonlyProvider) Rename(oldPath, newPath string) error      { return syscall.EROFS }
func (p *ReadonlyProvider) Symlink(target, link string) error         { return syscall.EROFS }
func (p *ReadonlyProvider) Readlink(path string) (string, error)      { return p.inner.Readlink(path) }
func (p *ReadonlyProvider) Fsync(path string) error                   { return p.inner.Fsync(path) }

type readonlyHandle struct {
	inner Handle
}

func (h *readonlyHandle) Read(p []byte) (int, error)                { return h.inner.Read(p) }
func (h *readonlyHandle) ReadAt(p []byte, off int64) (int, error)   { return h.inner.ReadAt(p, off) }
func (h *readonlyHandle) Seek(off int64, whence int) (int64, error) { return h.inner.Seek(off, whence) }
func (h *readonlyHandle) Stat() (FileInfo, error)                   { return h.inner.Stat() }
func (h *readonlyHandle) Close() error                              { return h.inner.Close() }
func (h *readonlyHandle) Sync() error                               { return nil }
func (h *readonlyHandle) Write(p []byte) (int, error)               { return 0, syscall.EROFS }
func (h *readonlyHandle) WriteAt(p []byte, off int64) (int, error)  { return 0, syscall.EROFS }
func (h *readonlyHandle) Truncate(size int64) error                 { return syscall.EROFS }
