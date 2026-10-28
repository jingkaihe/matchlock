package vfs

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jingkaihe/matchlock/internal/observe"
)

// sessionRegistryMounts is the two-mount table the registry tests attribute
// sessions against.
func sessionRegistryMounts() *MountRouter {
	return NewMountRouter(map[string]Provider{
		"/guest/repo": NewMemoryProvider(),
		"/guest/data": NewMemoryProvider(),
	})
}

// startAddressedSession wires a net.Pipe to HandleConnection through a
// connection whose RemoteAddr reports the given vsock peer address, so the
// session identity looks exactly like a real guest connection.
func startAddressedSession(t *testing.T, server *VFSServer, peer string) (net.Conn, <-chan struct{}) {
	t.Helper()
	client, raw := net.Pipe()
	handler := fixedAddrConn{
		Conn:   raw,
		remote: stubAddr{network: "vsock", value: peer},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.HandleConnection(handler)
	}()
	return client, done
}

func sessionByPeer(t *testing.T, sessions []SessionInfo, peer string) SessionInfo {
	t.Helper()
	for _, info := range sessions {
		if info.Session == peer {
			return info
		}
	}
	t.Fatalf("no session reported for peer %q (have %+v)", peer, sessions)
	return SessionInfo{}
}

// TestSessionsReportAttributedMountsForLiveConnections is acceptance criterion
// 1: two connections issuing requests on differing mount paths are both tracked
// and each is attributed to the correct guest mount.
func TestSessionsReportAttributedMountsForLiveConnections(t *testing.T) {
	server := NewVFSServer(sessionRegistryMounts())

	repoClient, repoDone := startAddressedSession(t, server, "3:5001")
	writeVFSRequest(t, repoClient, VFSRequest{Op: OpGetattr, Path: "/guest/repo"})
	require.Equal(t, int32(0), readVFSResponse(t, repoClient).Err)

	dataClient, dataDone := startAddressedSession(t, server, "4:5002")
	writeVFSRequest(t, dataClient, VFSRequest{Op: OpGetattr, Path: "/guest/data"})
	require.Equal(t, int32(0), readVFSResponse(t, dataClient).Err)

	sessions := server.Sessions()
	require.Len(t, sessions, 2, "both live connections must be tracked")

	repo := sessionByPeer(t, sessions, "3:5001")
	assert.Equal(t, "/guest/repo", repo.Mount)
	assert.Equal(t, SessionStateOpen, repo.State)
	assert.Equal(t, uint64(1), repo.Requests)
	assert.Equal(t, uint64(0), repo.Errors)
	assert.NotEmpty(t, repo.OpenedAt, "the registry records the accept time")
	assert.NotZero(t, repo.ID)

	data := sessionByPeer(t, sessions, "4:5002")
	assert.Equal(t, "/guest/data", data.Mount)
	assert.Equal(t, SessionStateOpen, data.State)
	assert.NotEqual(t, repo.ID, data.ID, "per-connection ids are unique even across peers")

	open, lost := server.SessionCounters()
	assert.Equal(t, uint64(2), open)
	assert.Equal(t, uint64(0), lost)

	require.NoError(t, repoClient.Close())
	require.NoError(t, dataClient.Close())
	waitHandleReturn(t, repoDone)
	waitHandleReturn(t, dataDone)
}

// failingGetattrProvider delegates to a MemoryProvider but fails Stat, which
// lets the registry tests drive a per-session request failure.
type failingGetattrProvider struct {
	Provider
	err error
}

func (p *failingGetattrProvider) Stat(path string) (FileInfo, error) { return FileInfo{}, p.err }

// TestSessionsTrackPerSessionErrors feeds one failing request through a tracked
// connection and asserts the per-session error counters and last-error fields.
func TestSessionsTrackPerSessionErrors(t *testing.T) {
	router := NewMountRouter(map[string]Provider{
		"/guest/broken": &failingGetattrProvider{
			Provider: NewMemoryProvider(),
			err:      errors.New("boom"),
		},
	})
	server := NewVFSServer(router)

	client, done := startAddressedSession(t, server, "5:5001")
	writeVFSRequest(t, client, VFSRequest{Op: OpGetattr, Path: "/guest/broken/file"})
	require.Equal(t, -int32(syscall.EIO), readVFSResponse(t, client).Err, "EIO is unchanged")

	info := sessionByPeer(t, server.Sessions(), "5:5001")
	assert.Equal(t, uint64(1), info.Requests)
	assert.Equal(t, uint64(1), info.Errors)
	assert.Equal(t, observe.ErrKindOther, info.ErrKind)
	assert.Contains(t, info.ErrOriginal, "boom")
	assert.Equal(t, "getattr", info.LastOp)

	require.NoError(t, client.Close())
	waitHandleReturn(t, done)
}

// TestSessionClosedOnPeerDisconnect is acceptance criterion 2: closing one
// connection marks its session closed with the close reason while the other
// session stays open.
func TestSessionClosedOnPeerDisconnect(t *testing.T) {
	server := NewVFSServer(sessionRegistryMounts())

	repoClient, repoDone := startAddressedSession(t, server, "3:5001")
	writeVFSRequest(t, repoClient, VFSRequest{Op: OpGetattr, Path: "/guest/repo"})
	require.Equal(t, int32(0), readVFSResponse(t, repoClient).Err)

	dataClient, dataDone := startAddressedSession(t, server, "4:5002")
	writeVFSRequest(t, dataClient, VFSRequest{Op: OpGetattr, Path: "/guest/data"})
	require.Equal(t, int32(0), readVFSResponse(t, dataClient).Err)

	require.NoError(t, repoClient.Close())
	waitHandleReturn(t, repoDone)

	sessions := server.Sessions()
	repo := sessionByPeer(t, sessions, "3:5001")
	assert.Equal(t, SessionStateClosed, repo.State)
	assert.Equal(t, observe.ReasonReadHeader, repo.CloseReason,
		"the close reason must be recorded")
	assert.Equal(t, observe.ErrKindEOF, repo.ErrKind)
	assert.NotEmpty(t, repo.ErrOriginal)
	assert.NotEmpty(t, repo.ClosedAt)

	data := sessionByPeer(t, sessions, "4:5002")
	assert.Equal(t, SessionStateOpen, data.State, "the remaining session stays open")
	assert.Empty(t, data.CloseReason)

	// Acceptance criterion 3: the session counters follow the transition.
	open, lost := server.SessionCounters()
	assert.Equal(t, uint64(1), open)
	assert.Equal(t, uint64(1), lost)

	require.NoError(t, dataClient.Close())
	waitHandleReturn(t, dataDone)
}

// TestSessionAttributionIgnoresUnmatchedPaths proves attribution failures never
// drop or break a session: a request outside every configured mount keeps the
// session tracked, open and serving.
func TestSessionAttributionIgnoresUnmatchedPaths(t *testing.T) {
	server := NewVFSServer(sessionRegistryMounts())

	client, done := startAddressedSession(t, server, "3:5001")
	writeVFSRequest(t, client, VFSRequest{Op: OpGetattr, Path: "/nowhere/at/all"})
	require.Equal(t, -int32(syscall.ENOENT), readVFSResponse(t, client).Err, "ENOENT is unchanged")

	writeVFSRequest(t, client, VFSRequest{Op: OpGetattr, Path: "/guest/repo"})
	require.Equal(t, int32(0), readVFSResponse(t, client).Err, "the session keeps serving")

	info := sessionByPeer(t, server.Sessions(), "3:5001")
	assert.Equal(t, SessionStateOpen, info.State)
	assert.Equal(t, "/guest/repo", info.Mount,
		"a later attributable request still attributes the session")
	assert.Equal(t, uint64(2), info.Requests)

	require.NoError(t, client.Close())
	waitHandleReturn(t, done)
}

// TestDropSessionClosesOnlyTheAddressedMount covers the close primitive later
// stories build on: the dropped session is marked closed with the diagnostic
// reason and the other mount's session keeps working.
func TestDropSessionClosesOnlyTheAddressedMount(t *testing.T) {
	server := NewVFSServer(sessionRegistryMounts())

	repoClient, repoDone := startAddressedSession(t, server, "3:5001")
	writeVFSRequest(t, repoClient, VFSRequest{Op: OpGetattr, Path: "/guest/repo"})
	require.Equal(t, int32(0), readVFSResponse(t, repoClient).Err)

	dataClient, dataDone := startAddressedSession(t, server, "4:5002")
	writeVFSRequest(t, dataClient, VFSRequest{Op: OpGetattr, Path: "/guest/data"})
	require.Equal(t, int32(0), readVFSResponse(t, dataClient).Err)

	dropped, err := server.DropSession("/guest/repo")
	require.NoError(t, err)
	assert.Equal(t, "3:5001", dropped.Session)
	assert.Equal(t, "/guest/repo", dropped.Mount)
	assert.Equal(t, SessionStateClosed, dropped.State)
	assert.Equal(t, observe.ReasonDiagnostic, dropped.CloseReason,
		"a deliberate drop is recorded with the diagnostic reason, not a read error")

	sessions := server.Sessions()
	repo := sessionByPeer(t, sessions, "3:5001")
	assert.Equal(t, SessionStateClosed, repo.State)
	assert.Equal(t, observe.ReasonDiagnostic, repo.CloseReason)

	data := sessionByPeer(t, sessions, "4:5002")
	assert.Equal(t, SessionStateOpen, data.State, "the other mount's session is untouched")

	open, lost := server.SessionCounters()
	assert.Equal(t, uint64(1), open)
	assert.Equal(t, uint64(1), lost)

	waitHandleReturn(t, repoDone)

	// The dropped connection is gone on the host, but the other session keeps
	// serving requests exactly as before.
	_, err = repoClient.Read(make([]byte, 1))
	assert.Error(t, err)
	writeVFSRequest(t, dataClient, VFSRequest{Op: OpGetattr, Path: "/guest/data"})
	require.Equal(t, int32(0), readVFSResponse(t, dataClient).Err)

	require.NoError(t, dataClient.Close())
	waitHandleReturn(t, dataDone)
}

// TestDropSessionUnknownMountReturnsSentinelError covers the error path the
// vfs_drop_session RPC method needs: an unknown path is reported, not guessed.
func TestDropSessionUnknownMountReturnsSentinelError(t *testing.T) {
	server := NewVFSServer(sessionRegistryMounts())

	client, done := startAddressedSession(t, server, "3:5001")
	writeVFSRequest(t, client, VFSRequest{Op: OpGetattr, Path: "/guest/repo"})
	require.Equal(t, int32(0), readVFSResponse(t, client).Err)

	_, err := server.DropSession("/guest/missing")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrSessionNotFound)
	assert.Contains(t, err.Error(), "/guest/missing")

	_, err = server.DropSession("/guest/data")
	require.ErrorIs(t, err, ErrSessionNotFound,
		"a configured but unused mount has no live session to drop")

	assert.Equal(t, SessionStateOpen, sessionByPeer(t, server.Sessions(), "3:5001").State)

	require.NoError(t, client.Close())
	waitHandleReturn(t, done)
}

// TestDropSessionOnZeroValueServerIsSafe keeps the nil/zero-value server a
// no-op rather than a panic.
func TestDropSessionOnZeroValueServerIsSafe(t *testing.T) {
	var server VFSServer
	_, err := server.DropSession("/guest/repo")
	require.ErrorIs(t, err, ErrSessionNotFound)
	assert.Empty(t, server.Sessions())
}

// TestSessionCloseRecordCarriesMountAndSessionCounters asserts the close record
// of the incident case now carries the mount identity and the session counters,
// and that the mount path is redacted by default.
func TestSessionCloseRecordCarriesMountAndSessionCounters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "events.jsonl")
	sink := observe.NewSink(observe.Options{Path: path})
	server := NewVFSServer(NewMountRouter(map[string]Provider{
		"/Users/alice/secret-repo": NewMemoryProvider(),
	}))
	server.SetEventSink(sink)

	type closeRecord struct {
		Event    string            `json:"event"`
		Session  string            `json:"session"`
		Mount    string            `json:"mount"`
		Reason   string            `json:"reason"`
		Counters *observe.Counters `json:"counters"`
	}

	client, done := startAddressedSession(t, server, "3:5001")
	writeVFSRequest(t, client, VFSRequest{Op: OpGetattr, Path: "/Users/alice/secret-repo"})
	require.Equal(t, int32(0), readVFSResponse(t, client).Err)
	require.NoError(t, client.Close())
	waitHandleReturn(t, done)

	require.NoError(t, sink.Close())
	raw, err := os.ReadFile(path)
	require.NoError(t, err)

	var closes []closeRecord
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec closeRecord
		require.NoError(t, json.Unmarshal([]byte(line), &rec), "line %q", line)
		if rec.Event == observe.EventSessionClose {
			closes = append(closes, rec)
		}
	}

	require.Len(t, closes, 1)
	assert.Equal(t, "3:5001", closes[0].Session)
	assert.Equal(t, observe.ReasonReadHeader, closes[0].Reason)
	assert.Equal(t, "/Users/alice/...", closes[0].Mount,
		"the session record carries the guest mount, redacted the same way as request paths")
	require.NotNil(t, closes[0].Counters)
	assert.Equal(t, uint64(1), closes[0].Counters.SessionsLost)
	assert.Equal(t, uint64(0), closes[0].Counters.SessionsOpen)
}

// TestRegistryBoundsRetainedClosedSessions keeps the registry bounded: a long
// lived process must not accumulate every closed connection forever.
func TestRegistryBoundsRetainedClosedSessions(t *testing.T) {
	server := NewVFSServer(sessionRegistryMounts())

	const connections = maxRetainedClosedSessions + 8
	for i := 0; i < connections; i++ {
		client, done := startSession(t, server)
		require.NoError(t, client.Close())
		waitHandleReturn(t, done)
	}

	sessions := server.Sessions()
	assert.LessOrEqual(t, len(sessions), maxRetainedClosedSessions,
		"only the most recent closed sessions are retained")
	assert.Len(t, sessions, maxRetainedClosedSessions)

	open, lost := server.SessionCounters()
	assert.Equal(t, uint64(0), open)
	assert.Equal(t, uint64(connections), lost, "the lost counter keeps the full total")
}

// TestSessionsSnapshotIsAnIndependentCopy proves Sessions() callers cannot
// mutate registry state.
func TestSessionsSnapshotIsAnIndependentCopy(t *testing.T) {
	server := NewVFSServer(sessionRegistryMounts())

	client, done := startAddressedSession(t, server, "3:5001")
	writeVFSRequest(t, client, VFSRequest{Op: OpGetattr, Path: "/guest/repo"})
	require.Equal(t, int32(0), readVFSResponse(t, client).Err)

	first := server.Sessions()
	require.Len(t, first, 1)
	first[0].Mount = "mutated"

	second := server.Sessions()
	require.Len(t, second, 1)
	assert.Equal(t, "/guest/repo", second[0].Mount)

	require.NoError(t, client.Close())
	waitHandleReturn(t, done)
}

// TestSessionRegistryClockIsInjected keeps the snapshot timestamps
// deterministic-testable without touching the wall clock.
func TestSessionRegistryClockIsInjected(t *testing.T) {
	registry := newSessionRegistry()
	fixed := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	registry.clock = func() time.Time { return fixed }

	client, serverSide := net.Pipe()
	entry := registry.register(serverSide, "3:5001")
	require.NotNil(t, entry)
	registry.attribute(entry, "/guest/repo")

	sessions := registry.snapshot()
	require.Len(t, sessions, 1)
	assert.Equal(t, fixed.Format(time.RFC3339Nano), sessions[0].OpenedAt)

	registry.finish(entry, observe.ReasonReadHeader, nil, "")
	sessions = registry.snapshot()
	require.Len(t, sessions, 1)
	assert.Equal(t, fixed.Format(time.RFC3339Nano), sessions[0].ClosedAt)
	assert.False(t, entry.attributed.Load(), "attribute does not mark attribution")

	require.NoError(t, client.Close())
}

// TestMountRouterMountPathForPath covers the lookup the attribution uses,
// including the no-match and nil-router cases.
func TestMountRouterMountPathForPath(t *testing.T) {
	router := sessionRegistryMounts()
	assert.Equal(t, "/guest/repo", router.MountPathForPath("/guest/repo"))
	assert.Equal(t, "/guest/repo", router.MountPathForPath("/guest/repo/src/main.go"))
	assert.Equal(t, "/guest/repo", router.MountPathForPath("/guest/repo/../repo/file"))
	assert.Equal(t, "/guest/data", router.MountPathForPath("/guest/data/x"))
	assert.Empty(t, router.MountPathForPath("/guest/repository"), "no prefix confusion")
	assert.Empty(t, router.MountPathForPath("/"))
	assert.Empty(t, router.MountPathForPath(""))
	assert.Empty(t, (*MountRouter)(nil).MountPathForPath("/guest/repo"))
	assert.Empty(t, NewVFSServer(NewMemoryProvider()).Sessions())
}

// TestSessionRegistryConcurrentDispatchAndSnapshots exercises the registry
// under concurrent dispatch, snapshots and a diagnostic drop. It is meant to be
// run under -race: the registry must never block a request indefinitely or
// mutate shared state without its lock.
func TestSessionRegistryConcurrentDispatchAndSnapshots(t *testing.T) {
	server := NewVFSServer(sessionRegistryMounts())

	const connections = 4
	clients := make([]net.Conn, connections)
	dones := make([]<-chan struct{}, connections)
	for i := range clients {
		peer := "3:" + string(rune('1'+i))
		client, done := startAddressedSession(t, server, peer)
		clients[i], dones[i] = client, done
		writeVFSRequest(t, client, VFSRequest{Op: OpGetattr, Path: "/guest/repo"})
		require.Equal(t, int32(0), readVFSResponse(t, client).Err)
	}

	var wg sync.WaitGroup
	for i := range clients {
		wg.Add(1)
		go func(conn net.Conn) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				writeVFSRequest(t, conn, VFSRequest{Op: OpGetattr, Path: "/guest/repo"})
				readVFSResponse(t, conn)
			}
		}(clients[i])
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 50; j++ {
			_ = server.Sessions()
			_, _ = server.SessionCounters()
			_ = server.Stats()
		}
	}()
	wg.Wait()

	// A diagnostic drop races with reader snapshots of the same registry.
	var dropWG sync.WaitGroup
	dropWG.Add(2)
	go func() {
		defer dropWG.Done()
		_, _ = server.DropSession("/guest/repo")
	}()
	go func() {
		defer dropWG.Done()
		for j := 0; j < 20; j++ {
			_ = server.Sessions()
			_, _ = server.SessionCounters()
		}
	}()
	dropWG.Wait()

	open, lost := server.SessionCounters()
	assert.LessOrEqual(t, lost, uint64(connections))
	assert.Equal(t, uint64(connections)-lost, open)

	for i, client := range clients {
		_ = client.Close()
		waitHandleReturn(t, dones[i])
	}
}
