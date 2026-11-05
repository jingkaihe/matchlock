//go:build linux

package net

import (
	"encoding/binary"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// buildQuery crafts a minimal A/AAAA query for hostname.
func buildQuery(id uint16, qtype uint16, hostname string) []byte {
	q := make([]byte, 0, 32)
	var header [12]byte
	binary.BigEndian.PutUint16(header[0:2], id)
	header[2] = 0x01 // RD=1
	header[3] = 0x00
	binary.BigEndian.PutUint16(header[4:6], 1) // QDCOUNT
	q = append(q, header[:]...)

	for _, label := range splitLabels(hostname) {
		q = append(q, byte(len(label)))
		q = append(q, []byte(label)...)
	}
	q = append(q, 0x00) // null terminator

	var tail [4]byte
	binary.BigEndian.PutUint16(tail[0:2], qtype)
	binary.BigEndian.PutUint16(tail[2:4], 1) // class IN
	q = append(q, tail[:]...)
	return q
}

func splitLabels(s string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == '.' {
			if i > start {
				out = append(out, s[start:i])
			}
			start = i + 1
		}
	}
	return out
}

func buildResponse(query []byte, answerIP net.IP) []byte {
	resp := append([]byte(nil), query...)
	resp[2] = 0x81 // QR=1, RD=1
	resp[3] = 0x80 // RA=1
	binary.BigEndian.PutUint16(resp[6:8], 1)

	answer := make([]byte, 16)
	answer[0] = 0xc0
	answer[1] = 0x0c
	binary.BigEndian.PutUint16(answer[2:4], 1)
	binary.BigEndian.PutUint16(answer[4:6], 1)
	binary.BigEndian.PutUint32(answer[6:10], 60)
	binary.BigEndian.PutUint16(answer[10:12], 4)
	copy(answer[12:16], answerIP.To4())

	return append(resp, answer...)
}

func startStubDNSServer(t *testing.T, ip net.IP) string {
	t.Helper()

	ln, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = ln.Close()
	})

	go func() {
		buf := make([]byte, dnsPacketBufSize)
		for {
			n, addr, err := ln.ReadFromUDP(buf)
			if err != nil {
				return
			}
			resp := buildResponse(buf[:n], ip)
			_, _ = ln.WriteToUDP(resp, addr)
		}
	}()

	return ln.LocalAddr().String()
}

func startBlackholeDNSServer(t *testing.T, seen chan<- struct{}) string {
	t.Helper()

	ln, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = ln.Close()
	})

	go func() {
		buf := make([]byte, dnsPacketBufSize)
		for {
			_, _, err := ln.ReadFromUDP(buf)
			if err != nil {
				return
			}
			select {
			case seen <- struct{}{}:
			default:
			}
		}
	}()

	return ln.LocalAddr().String()
}

// startDelayedDNSServer answers every query with ip after delay. It models an
// upstream whose answer is slow but still inside the forwarder's total relay
// budget.
func startDelayedDNSServer(t *testing.T, ip net.IP, delay time.Duration) string {
	t.Helper()

	ln, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = ln.Close()
	})

	go func() {
		buf := make([]byte, dnsPacketBufSize)
		for {
			n, addr, err := ln.ReadFromUDP(buf)
			if err != nil {
				return
			}
			query := append([]byte(nil), buf[:n]...)
			go func() {
				timer := time.NewTimer(delay)
				defer timer.Stop()
				<-timer.C
				_, _ = ln.WriteToUDP(buildResponse(query, ip), addr)
			}()
		}
	}()

	return ln.LocalAddr().String()
}

func responseAnswerIPv4(t *testing.T, resp []byte) net.IP {
	t.Helper()

	require.GreaterOrEqual(t, len(resp), 12, "response too short")
	ancount := binary.BigEndian.Uint16(resp[6:8])
	require.NotZero(t, ancount, "expected at least 1 answer")

	off := 12
	for off < len(resp) && resp[off] != 0 {
		off += 1 + int(resp[off])
	}
	off += 5 // null terminator + qtype(2) + qclass(2)
	require.LessOrEqual(t, off+12, len(resp), "response too short to contain answer record")
	off += 2 + 2 + 2 + 4
	rdlen := binary.BigEndian.Uint16(resp[off : off+2])
	off += 2
	require.Equal(t, uint16(4), rdlen, "expected IPv4 answer")
	require.LessOrEqual(t, off+4, len(resp), "response too short for IPv4 answer")

	return net.IPv4(resp[off], resp[off+1], resp[off+2], resp[off+3])
}

func TestDNSForwarderEndToEnd(t *testing.T) {
	serverIP := net.IPv4(203, 0, 113, 9)
	server := startStubDNSServer(t, serverIP)
	d, err := NewDNSForwarder("127.0.0.1", []string{server})
	require.NoError(t, err)
	defer d.Close()

	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: d.Port()})
	require.NoError(t, err)
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, err = conn.Write(buildQuery(0x4242, 1, "google.com"))
	require.NoError(t, err)
	buf := make([]byte, 512)
	n, err := conn.Read(buf)
	require.NoError(t, err)
	require.Equal(t, uint16(0x4242), binary.BigEndian.Uint16(buf[0:2]), "id not echoed")
	ip := responseAnswerIPv4(t, buf[:n])
	require.True(t, ip.Equal(serverIP), fmt.Sprintf("expected %s, got %s", serverIP, ip))
}

func TestDNSForwarderFallsBackAcrossServers(t *testing.T) {
	serverIP := net.IPv4(198, 51, 100, 7)
	server := startStubDNSServer(t, serverIP)
	d, err := NewDNSForwarder("127.0.0.1", []string{"127.0.0.1:1", server})
	require.NoError(t, err)
	defer d.Close()

	resp, err := d.exchange(buildQuery(0x5151, 1, "example.com"), "127.0.0.1:1")
	require.Error(t, err)
	require.Nil(t, resp)

	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: d.Port()})
	require.NoError(t, err)
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, err = conn.Write(buildQuery(0x6161, 1, "example.com"))
	require.NoError(t, err)

	buf := make([]byte, dnsPacketBufSize)
	n, err := conn.Read(buf)
	require.NoError(t, err)
	require.GreaterOrEqual(t, n, 12)
	require.Equal(t, uint16(0x6161), binary.BigEndian.Uint16(buf[0:2]))
}

func TestDNSForwarderPreservesResolverOrder(t *testing.T) {
	firstIP := net.IPv4(203, 0, 113, 10)
	secondIP := net.IPv4(203, 0, 113, 11)
	first := startStubDNSServer(t, firstIP)
	second := startStubDNSServer(t, secondIP)
	d, err := NewDNSForwarder("127.0.0.1", []string{first, second})
	require.NoError(t, err)
	defer d.Close()

	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: d.Port()})
	require.NoError(t, err)
	defer conn.Close()

	for i := range 4 {
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, err = conn.Write(buildQuery(uint16(0x7000+i), 1, "example.internal"))
		require.NoError(t, err)

		buf := make([]byte, dnsPacketBufSize)
		n, err := conn.Read(buf)
		require.NoError(t, err)
		ip := responseAnswerIPv4(t, buf[:n])
		require.True(t, ip.Equal(firstIP), fmt.Sprintf("expected %s, got %s", firstIP, ip))
	}
}

func TestDNSForwarderCloseInterruptsInFlightExchange(t *testing.T) {
	seen := make(chan struct{}, 1)
	server := startBlackholeDNSServer(t, seen)
	d, err := NewDNSForwarder("127.0.0.1", []string{server})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = d.Close()
	})

	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: d.Port()})
	require.NoError(t, err)
	defer conn.Close()

	_, err = conn.Write(buildQuery(0x7878, 1, "example.com"))
	require.NoError(t, err)

	select {
	case <-seen:
	case <-time.After(2 * time.Second):
		t.Fatal("forwarder did not send query to upstream")
	}

	closed := make(chan struct{})
	go func() {
		_ = d.Close()
		close(closed)
	}()

	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close blocked waiting for upstream timeout")
	}
}

func TestDNSForwarderRejectsNoServers(t *testing.T) {
	_, err := NewDNSForwarder("127.0.0.1", nil)
	require.Error(t, err)
}

// startRcodeDNSServer answers every query with a well-formed header-only
// response carrying rcode, and counts the queries it received.
func startRcodeDNSServer(t *testing.T, rcode int) (addr string, queries *atomic.Int32) {
	t.Helper()

	ln, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = ln.Close()
	})

	queries = &atomic.Int32{}
	go func() {
		buf := make([]byte, dnsPacketBufSize)
		for {
			n, clientAddr, err := ln.ReadFromUDP(buf)
			if err != nil {
				return
			}
			queries.Add(1)

			resp := append([]byte(nil), buf[:n]...)
			resp[2] = 0x81 // QR=1, RD=1
			resp[3] = 0x80 | byte(rcode&0x0f)
			binary.BigEndian.PutUint16(resp[6:8], 0) // ANCOUNT
			_, _ = ln.WriteToUDP(resp, clientAddr)
		}
	}()

	return ln.LocalAddr().String(), queries
}

// queryForwarderWithDeadline sends one query to the forwarder and waits at
// most guestDeadline for the reply, the way a guest resolver bounds its own
// wait.
func queryForwarderWithDeadline(t *testing.T, d *DNSForwarder, query []byte, guestDeadline time.Duration) ([]byte, error) {
	t.Helper()

	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: d.Port()})
	require.NoError(t, err)
	defer conn.Close()

	require.NoError(t, conn.SetDeadline(time.Now().Add(guestDeadline)))
	if _, err := conn.Write(query); err != nil {
		return nil, err
	}
	buf := make([]byte, dnsPacketBufSize)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}

// TestDNSForwarderFallsBackOnSERVFAIL proves the configured fallback resolver
// is consulted when the first resolver answers SERVFAIL. Before the fix the
// relay wrote the first SERVFAIL straight back to the guest and never asked
// the second server, so a fast declining resolver defeated the fallback
// entirely (and the guest's own retry was DNATed back to the same forwarder).
func TestDNSForwarderFallsBackOnSERVFAIL(t *testing.T) {
	const rcodeServFail = 2

	declining, decliningQueries := startRcodeDNSServer(t, rcodeServFail)
	healthyIP := net.IPv4(198, 51, 100, 42)
	healthy := startStubDNSServer(t, healthyIP)

	d, err := NewDNSForwarder("127.0.0.1", []string{declining, healthy})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = d.Close()
	})

	resp, err := queryForwarderWithDeadline(t, d, buildQuery(0x6262, 1, "example.com"), 5*time.Second)
	require.NoError(t, err)

	require.EqualValues(t, 1, decliningQueries.Load(), "the first resolver must be asked")
	ip := responseAnswerIPv4(t, resp)
	require.True(t, ip.Equal(healthyIP), "the guest must receive the healthy fallback answer, got %s", ip)
}

// TestDNSForwarderBlackholedFirstUpstreamFallsBackWithinTotalBudget proves the
// relay budget is ONE total per-query bound shared by the resolver list, not a
// fresh per-server timeout. The first resolver is black-holed and the second
// answers immediately; the guest waits 4s, less than the 5s default budget but
// more than half of it. Before the fix the first server consumed its own full
// 5s, so the fallback was never tried inside the guest's deadline.
func TestDNSForwarderBlackholedFirstUpstreamFallsBackWithinTotalBudget(t *testing.T) {
	const guestDeadline = 4 * time.Second

	seen := make(chan struct{}, 1)
	blackholed := startBlackholeDNSServer(t, seen)
	healthyIP := net.IPv4(198, 51, 100, 43)
	healthy := startStubDNSServer(t, healthyIP)

	d, err := NewDNSForwarder("127.0.0.1", []string{blackholed, healthy})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = d.Close()
	})

	started := time.Now()
	resp, err := queryForwarderWithDeadline(t, d, buildQuery(0x6363, 1, "example.com"), guestDeadline)
	require.NoError(t, err, "the fallback resolver must answer inside the guest's deadline")
	require.Less(t, time.Since(started), guestDeadline)

	ip := responseAnswerIPv4(t, resp)
	require.True(t, ip.Equal(healthyIP), "the guest must receive the healthy fallback answer, got %s", ip)
}

// TestDNSForwarderSlowFirstResolverIsNotCutOffByFallback is the regression test
// for the relay slicing defect: the first resolver answers A at 3s, inside the
// forwarder's 5s total budget but after the 2.5s fair-share boundary assigned to
// a two-resolver list. The second resolver is black-holed. Slicing the budget
// gave the first resolver only 2.5s and closed its socket, so the 3s answer was
// discarded and the guest saw "bad address"; a staggered launch keeps the same
// 5s cap while every exchange shares the one total deadline, so the 3s answer is
// accepted.
func TestDNSForwarderSlowFirstResolverIsNotCutOffByFallback(t *testing.T) {
	const (
		firstAnswerDelay = 3 * time.Second
		guestDeadline    = 5 * time.Second
	)

	firstIP := net.IPv4(198, 51, 100, 44)
	first := startDelayedDNSServer(t, firstIP, firstAnswerDelay)
	seen := make(chan struct{}, 1)
	blackholed := startBlackholeDNSServer(t, seen)

	d, err := NewDNSForwarder("127.0.0.1", []string{first, blackholed})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = d.Close()
	})

	started := time.Now()
	resp, err := queryForwarderWithDeadline(t, d, buildQuery(0x6464, 1, "example.com"), guestDeadline)
	require.NoError(t, err, "a first resolver answering at 3s must not be cut off by the 2.5s fallback boundary")
	require.Less(t, time.Since(started), guestDeadline)

	ip := responseAnswerIPv4(t, resp)
	require.True(t, ip.Equal(firstIP), "the guest must receive the slow first resolver's answer, got %s", ip)
}

// TestDNSForwarderCloseInterruptsHedgedExchange proves Close aborts a relay
// that already launched its hedged fallback: both resolvers are black-holed and
// the second is launched at its boundary, so Close must release both upstream
// sockets instead of waiting for the total relay deadline.
func TestDNSForwarderCloseInterruptsHedgedExchange(t *testing.T) {
	firstSeen := make(chan struct{}, 1)
	secondSeen := make(chan struct{}, 1)
	first := startBlackholeDNSServer(t, firstSeen)
	second := startBlackholeDNSServer(t, secondSeen)

	d, err := NewDNSForwarder("127.0.0.1", []string{first, second})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = d.Close()
	})

	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: d.Port()})
	require.NoError(t, err)
	defer conn.Close()

	_, err = conn.Write(buildQuery(0x6565, 1, "example.com"))
	require.NoError(t, err)

	for _, resolver := range []struct {
		name string
		seen chan struct{}
	}{
		{name: "first", seen: firstSeen},
		{name: "hedged fallback", seen: secondSeen},
	} {
		select {
		case <-resolver.seen:
		case <-time.After(4 * time.Second):
			t.Fatalf("forwarder did not reach the %s resolver", resolver.name)
		}
	}

	closed := make(chan struct{})
	go func() {
		_ = d.Close()
		close(closed)
	}()

	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close blocked on a hedged exchange")
	}
}
