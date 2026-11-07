//go:build linux

package net

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
)

// TestDNSRewriteSilentPrimaryDelayedFallbackStillAnswers is the component
// reproduction of the real-guest defect: the configured primary is silent and
// the healthy fallback answers A and AAAA late in the relay budget. The AAAA
// answer is already in hand, so optional IPv4-preference work must not withhold
// it for a fresh probe budget aimed at the silent primary.
func TestDNSRewriteSilentPrimaryDelayedFallbackStillAnswers(t *testing.T) {
	const (
		relayBudget   = 800 * time.Millisecond
		fallbackDelay = 100 * time.Millisecond
		guestDeadline = 1500 * time.Millisecond
	)

	silent := newRWStub(t, func(dnsmessage.Header, dnsmessage.Question) *dnsmessage.Message {
		return nil // black hole: the silent primary
	})
	fallback := newRWStub(t, func(hdr dnsmessage.Header, q dnsmessage.Question) *dnsmessage.Message {
		time.Sleep(fallbackDelay)
		name := strings.ToLower(q.Name.String())
		msg := rwEcho(hdr, q)
		if q.Type == dnsmessage.TypeA {
			msg.Answers = []dnsmessage.Resource{rwARes(t, name, "203.0.113.31", 60)}
		} else {
			msg.Answers = []dnsmessage.Resource{rwAAAARes(t, name, "2001:db8::31", 60)}
		}
		return msg
	})

	d := newInternalRWForwarder(t, []string{silent.addr(), fallback.addr()}, dnsForwarderSettings{
		mode:        dnsForwardModeIPv4Prefer,
		relayBudget: relayBudget,
	})

	const name = "twoarm.example"
	started := time.Now()
	resp, err := queryForwarderWithDeadline(t, d, buildQuery(0x8a01, 28, name), guestDeadline)
	elapsed := time.Since(started)
	require.NoError(t, err,
		"an answer already in hand must not be withheld for optional IPv4-preference work")
	require.Less(t, elapsed, guestDeadline,
		"the relayed answer must arrive inside the guest resolver's deadline")

	upstream, ok := fallback.sentFor(dnsmessage.TypeAAAA, name+".")
	require.True(t, ok, "the healthy fallback must have answered the AAAA query")
	assert.Equal(t, upstream, resp,
		"with no optional-probe allowance left, the healthy AAAA answer must be relayed verbatim")
	assert.Equal(t, 0, fallback.aQueryCount(),
		"the optional probe must not start once the relay budget's delivery headroom is gone")
	assert.Equal(t, 1, fallback.totalQueries(),
		"the fallback supplied the AAAA answer and must not also be asked for optional evidence")
}

// TestDNSRewriteProbesWinningResolverFirst proves the resolver that supplied the
// usable AAAA answer is the first probe candidate: when the relay fallback wins,
// the probe reaches that resolver instead of the silent configured primary.
func TestDNSRewriteProbesWinningResolverFirst(t *testing.T) {
	const (
		relayBudget   = 3 * time.Second
		guestDeadline = 2500 * time.Millisecond
	)

	silent := newRWStub(t, func(dnsmessage.Header, dnsmessage.Question) *dnsmessage.Message {
		return nil // black hole: the configured primary
	})
	winner := newRWStub(t, rwTableReply(
		map[string][]dnsmessage.Resource{"winner.example.": {rwARes(t, "winner.example.", "203.0.113.32", 60)}},
		map[string][]dnsmessage.Resource{"winner.example.": {rwAAAARes(t, "winner.example.", "2001:db8::32", 60)}},
	))

	d := newInternalRWForwarder(t, []string{silent.addr(), winner.addr()}, dnsForwarderSettings{
		mode:        dnsForwardModeIPv4Prefer,
		relayBudget: relayBudget,
	})

	query := buildQuery(0x8a02, 28, "winner.example")
	started := time.Now()
	resp, err := queryForwarderWithDeadline(t, d, query, guestDeadline)
	elapsed := time.Since(started)
	require.NoError(t, err, "the relay winner's AAAA answer must be delivered inside the guest deadline")
	require.Less(t, elapsed, guestDeadline)
	requireNODATAResponse(t, query, resp)

	assert.Equal(t, 1, winner.aQueryCount(),
		"the winning resolver must be the first (and decisive) A-probe candidate")
	assert.Equal(t, 0, silent.aQueryCount(),
		"the silent configured primary must not be probed before the resolver that supplied the AAAA answer")
}

// TestDNSRewriteBoundedProbeRelaysAAAAWhenAProbeSilent proves the optional probe
// has a fixed small ceiling: a resolver that answers AAAA but not A cannot hold
// the AAAA answer past the probe allowance.
func TestDNSRewriteBoundedProbeRelaysAAAAWhenAProbeSilent(t *testing.T) {
	const guestDeadline = 2 * time.Second

	stub := newRWStub(t, func(hdr dnsmessage.Header, q dnsmessage.Question) *dnsmessage.Message {
		if q.Type == dnsmessage.TypeA {
			return nil // answers AAAA, silent for the A-existence probe
		}
		name := strings.ToLower(q.Name.String())
		msg := rwEcho(hdr, q)
		msg.Answers = []dnsmessage.Resource{rwAAAARes(t, name, "2001:db8::33", 60)}
		return msg
	})

	d := newInternalRWForwarder(t, []string{stub.addr()}, dnsForwarderSettings{
		mode:        dnsForwardModeIPv4Prefer,
		relayBudget: guestDeadline,
	})

	const name = "aasilent.example"
	started := time.Now()
	resp, err := queryForwarderWithDeadline(t, d, buildQuery(0x8a03, 28, name), guestDeadline)
	elapsed := time.Since(started)
	require.NoError(t, err, "an inconclusive optional A probe must never withhold the valid AAAA answer")
	require.Less(t, elapsed, guestDeadline,
		"the bounded probe must finish inside the guest resolver's deadline")

	upstream, ok := stub.sentFor(dnsmessage.TypeAAAA, name+".")
	require.True(t, ok)
	assert.Equal(t, upstream, resp, "an inconclusive A probe must relay the AAAA answer verbatim")
	assert.Equal(t, 1, stub.aQueryCount(), "the optional probe must have been attempted once, with a bounded budget")
}

// TestDNSRewriteLateAnswerAfterFallbackStartedStillAccepted guards the relay: a
// slow-but-valid first-resolver answer that arrives after the fallback launched
// is still accepted, and the optional rewrite must not shorten that attempt.
func TestDNSRewriteLateAnswerAfterFallbackStartedStillAccepted(t *testing.T) {
	const (
		relayBudget = 900 * time.Millisecond
		firstDelay  = 600 * time.Millisecond
		guestWait   = 1 * time.Second
	)

	first := newRWStub(t, func(hdr dnsmessage.Header, q dnsmessage.Question) *dnsmessage.Message {
		time.Sleep(firstDelay)
		name := strings.ToLower(q.Name.String())
		msg := rwEcho(hdr, q)
		if q.Type == dnsmessage.TypeA {
			return nil // the A probe is silent; the AAAA answer is what matters
		}
		msg.Answers = []dnsmessage.Resource{rwAAAARes(t, name, "2001:db8::34", 60)}
		return msg
	})
	// The fallback launches at the fair-share boundary but never answers, so the
	// late first-resolver answer is the only valid one.
	fallback := newRWStub(t, func(dnsmessage.Header, dnsmessage.Question) *dnsmessage.Message {
		return nil
	})

	d := newInternalRWForwarder(t, []string{first.addr(), fallback.addr()}, dnsForwarderSettings{
		mode:        dnsForwardModeIPv4Prefer,
		relayBudget: relayBudget,
	})

	const name = "late.example"
	started := time.Now()
	resp, err := queryForwarderWithDeadline(t, d, buildQuery(0x8a04, 28, name), guestWait)
	elapsed := time.Since(started)
	require.NoError(t, err, "a valid answer after the fallback launched must still be accepted")
	require.Less(t, elapsed, guestWait)

	upstream, ok := first.sentFor(dnsmessage.TypeAAAA, name+".")
	require.True(t, ok)
	assert.Equal(t, upstream, resp, "the late first-resolver answer must be relayed verbatim")
	assert.Equal(t, 1, fallback.totalQueries(),
		"the fallback must have been launched at its boundary (proving the answer arrived after it)")
}

// TestDNSRewriteSingleflightWaiterReturnsWithinOwnDeadline proves a caller that
// joined another caller's in-flight A probe can abandon the optional wait at its
// OWN delivery deadline without cancelling the leader and without writing the
// abandoned result into the rewrite cache.
func TestDNSRewriteSingleflightWaiterReturnsWithinOwnDeadline(t *testing.T) {
	aSeen := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseProbe := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseProbe)

	stub := newRWStub(t, func(hdr dnsmessage.Header, q dnsmessage.Question) *dnsmessage.Message {
		msg := rwEcho(hdr, q)
		if q.Type == dnsmessage.TypeA {
			select {
			case aSeen <- struct{}{}:
			default:
			}
			<-release
			msg.Answers = []dnsmessage.Resource{rwARes(t, "waiter.example.", "203.0.113.35", 60)}
			return msg
		}
		msg.Answers = []dnsmessage.Resource{rwAAAARes(t, strings.ToLower(q.Name.String()), "2001:db8::35", 60)}
		return msg
	})
	d := newInternalRWForwarder(t, []string{stub.addr()}, dnsForwarderSettings{mode: dnsForwardModeIPv4Prefer})

	q := dnsmessage.Question{Name: dnsmessage.MustNewName("waiter.example."), Type: dnsmessage.TypeAAAA, Class: dnsmessage.ClassINET}
	leaderResult := make(chan dnsProbeOutcome, 1)
	go func() {
		leaderResult <- d.probeAEvidence(q, stub.addr(), time.Now().Add(5*time.Second))
	}()
	waitFor(t, aSeen, "the leader's A probe to reach the upstream")

	// The waiter has a much shorter optional-work window than the leader. It
	// must return within that window without cancelling the leader.
	started := time.Now()
	follower := d.probeAEvidence(q, stub.addr(), time.Now().Add(100*time.Millisecond))
	elapsed := time.Since(started)
	assert.Equal(t, dnsProbeUnknown, follower.evidence,
		"an expired optional wait is inconclusive, never negative evidence")
	assert.Less(t, elapsed, time.Second, "a waiter must return within its own deadline")

	key := canonicalDNSName(q.Name)
	d.rewriteMu.Lock()
	_, cached := d.rewriteCache[key]
	inflight := len(d.rewriteInflight)
	d.rewriteMu.Unlock()
	assert.False(t, cached, "an abandoned wait must not write cache evidence")
	assert.Equal(t, 1, inflight, "the leader's probe must stay in flight after the waiter gives up")

	releaseProbe()
	select {
	case leader := <-leaderResult:
		assert.Equal(t, dnsProbeAExists, leader.evidence,
			"the leader must not be cancelled by a waiter that gave up")
		assert.Equal(t, uint32(60), leader.ttl)
	case <-time.After(5 * time.Second):
		t.Fatal("the leader's probe did not complete after the waiter gave up")
	}
	assert.Equal(t, 1, stub.aQueryCount(),
		"the waiter must join the one in-flight probe instead of starting another")
}
