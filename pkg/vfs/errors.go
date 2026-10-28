package vfs

import "errors"

// ErrSessionNotFound is returned when a diagnostic operation targets a VFS
// session (for example by guest mount path) that the registry is not tracking.
var ErrSessionNotFound = errors.New("vfs session not found")
