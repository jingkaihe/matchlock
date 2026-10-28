package observe

import "errors"

var (
	// ErrInvalidPathMode reports an unsupported path redaction mode.
	ErrInvalidPathMode = errors.New("invalid log path mode")
)
