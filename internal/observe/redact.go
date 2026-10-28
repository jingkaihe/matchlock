package observe

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"strings"

	"github.com/jingkaihe/matchlock/internal/errx"
)

// PathMode controls how filesystem paths are rendered in event records.
type PathMode string

const (
	// PathModePrefix keeps only the first two path components and appends
	// "..." so an absolute path is never emitted verbatim. This is the default.
	PathModePrefix PathMode = "prefix"
	// PathModeFull emits the whole path.
	PathModeFull PathMode = "full"
	// PathModeHash replaces the path with a deterministic short sha256 digest.
	PathModeHash PathMode = "hash"
)

// DefaultPathMode is used when no mode is configured.
const DefaultPathMode = PathModePrefix

// hashPathLen is the number of hex characters kept from the sha256 digest.
const hashPathLen = 12

// ParsePathMode parses a configured path mode. An empty value selects
// DefaultPathMode; an unknown value returns an error wrapping
// ErrInvalidPathMode.
func ParsePathMode(value string) (PathMode, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	switch PathMode(normalized) {
	case "", PathModePrefix:
		return PathModePrefix, nil
	case PathModeFull:
		return PathModeFull, nil
	case PathModeHash:
		return PathModeHash, nil
	default:
		return DefaultPathMode, errx.With(ErrInvalidPathMode, ": %q (valid: prefix, full, hash)", strings.TrimSpace(value))
	}
}

// ParsePathModeLenient parses a path mode for callers that must never fail,
// such as guest runtimes. Empty or invalid input selects PathModePrefix.
func ParsePathModeLenient(value string) PathMode {
	mode, err := ParsePathMode(value)
	if err != nil {
		return PathModePrefix
	}
	return mode
}

// RedactPath renders p according to mode. An empty path stays empty and an
// unknown mode falls back to PathModePrefix, so a full absolute path can never
// leak because of a bad mode value.
//
// Prefix mode keeps the first two components, e.g.
// "/Users/alice/work/repo" -> "/Users/alice/...". Hash mode emits a
// deterministic short sha256 hex digest. Full mode returns p unchanged.
func RedactPath(mode PathMode, p string) string {
	if p == "" {
		return ""
	}
	switch mode {
	case PathModeFull:
		return p
	case PathModeHash:
		sum := sha256.Sum256([]byte(p))
		return hex.EncodeToString(sum[:])[:hashPathLen]
	default:
		return prefixPath(p)
	}
}

// prefixPath keeps the first two components of an absolute or slash-separated
// path and appends "..." when more components were dropped. Clean relative
// "." and absolute "/" are returned unchanged.
func prefixPath(p string) string {
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == "/" {
		return cleaned
	}

	absolute := strings.HasPrefix(cleaned, "/")
	trimmed := strings.TrimPrefix(cleaned, "/")
	parts := strings.Split(trimmed, "/")

	kept := make([]string, 0, 2)
	for _, part := range parts {
		if part == "" {
			continue
		}
		kept = append(kept, part)
		if len(kept) == 2 {
			break
		}
	}

	prefix := strings.Join(kept, "/")
	if absolute {
		prefix = "/" + prefix
	}
	if len(parts) > len(kept) {
		return prefix + "/..."
	}
	return prefix
}
