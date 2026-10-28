package observe

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRedactPathPrefixIsDefaultAndNeverEmitsFullPath(t *testing.T) {
	const full = "/Users/alice/work/repo/subdir/file.txt"

	got := RedactPath(PathModePrefix, full)

	assert.Equal(t, "/Users/alice/...", got)
	assert.NotEqual(t, full, got)
	assert.NotContains(t, got, "file.txt")
	assert.NotContains(t, got, "subdir")
}

func TestRedactPathPrefixRelativeAndEdgeCases(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "empty", input: "", want: ""},
		{name: "root", input: "/", want: "/"},
		{name: "relative dot", input: ".", want: "."},
		{name: "single absolute component", input: "/tmp", want: "/tmp"},
		{name: "two absolute components", input: "/Users/alice", want: "/Users/alice"},
		{name: "deep absolute", input: "/a/b/c/d", want: "/a/b/..."},
		{name: "deep relative", input: "a/b/c/d", want: "a/b/..."},
		{name: "trailing separator", input: "/a/b/c/", want: "/a/b/..."},
		{name: "unclean absolute", input: "/a//b/./c", want: "/a/b/..."},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, RedactPath(PathModePrefix, tt.input))
		})
	}
}

func TestRedactPathDefaultModeIsPrefix(t *testing.T) {
	assert.Equal(t, PathModePrefix, DefaultPathMode)

	var zero PathMode
	assert.Equal(t, "/Users/alice/...", RedactPath(zero, "/Users/alice/work/repo"))

	const full = "/Users/alice/work/repo"
	assert.Equal(t, "/Users/alice/...", RedactPath(PathMode("bogus"), full))
}

func TestRedactPathFull(t *testing.T) {
	const full = "/Users/alice/work/repo/subdir/file.txt"
	assert.Equal(t, full, RedactPath(PathModeFull, full))
	assert.Equal(t, "relative/path", RedactPath(PathModeFull, "relative/path"))
	assert.Equal(t, "", RedactPath(PathModeFull, ""))
}

func TestRedactPathHashIsDeterministicAndOpaque(t *testing.T) {
	const path = "/Users/alice/work/repo/subdir/file.txt"

	first := RedactPath(PathModeHash, path)
	second := RedactPath(PathModeHash, path)

	assert.Equal(t, first, second, "hash redaction must be deterministic")
	assert.Len(t, first, hashPathLen)
	assert.NotContains(t, first, "/")
	assert.NotContains(t, first, "alice")
	assert.NotContains(t, first, "file.txt")

	other := RedactPath(PathModeHash, "/Users/alice/work/repo/subdir/other.txt")
	assert.NotEqual(t, first, other, "different paths must hash differently")
	assert.Equal(t, "", RedactPath(PathModeHash, ""))
}

func TestParsePathMode(t *testing.T) {
	tests := []struct {
		input string
		want  PathMode
	}{
		{input: "", want: PathModePrefix},
		{input: "prefix", want: PathModePrefix},
		{input: "PREFIX", want: PathModePrefix},
		{input: " full ", want: PathModeFull},
		{input: "hash", want: PathModeHash},
	}

	for _, tt := range tests {
		mode, err := ParsePathMode(tt.input)
		require.NoError(t, err, "input %q", tt.input)
		assert.Equal(t, tt.want, mode, "input %q", tt.input)
	}
}

func TestParsePathModeRejectsInvalidValue(t *testing.T) {
	mode, err := ParsePathMode("bogus")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidPathMode)
	assert.Contains(t, err.Error(), "bogus")
	assert.Contains(t, err.Error(), "prefix, full, hash")
	assert.Equal(t, DefaultPathMode, mode)
}

func TestParsePathModeLenientFallsBackToPrefix(t *testing.T) {
	assert.Equal(t, PathModePrefix, ParsePathModeLenient(""))
	assert.Equal(t, PathModePrefix, ParsePathModeLenient("bogus"))
	assert.Equal(t, PathModeFull, ParsePathModeLenient("full"))
	assert.Equal(t, PathModeHash, ParsePathModeLenient("hash"))
}

func TestRedactPathDoesNotIncludeFileContents(t *testing.T) {
	// Path redaction only ever operates on the path string, so a path that
	// happens to be long keeps only the configured rendering.
	long := "/a/" + strings100() + "/" + strings100() + "/tail"
	assert.Equal(t, "/a/"+strings100()+"/...", RedactPath(PathModePrefix, long))
}

func strings100() string {
	b := make([]byte, 100)
	for i := range b {
		b[i] = 'x'
	}
	return string(b)
}

func TestRedactPathHashDoesNotLeakSegments(t *testing.T) {
	got := RedactPath(PathModeHash, "/Users/alice/secret-project/token.txt")
	assert.NotContains(t, got, "Users")
	assert.NotContains(t, got, "alice")
	assert.NotContains(t, got, "secret-project")
	assert.NotContains(t, got, "token.txt")
}
