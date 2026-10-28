package observe

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestSessionKeyCorrelatesBothSides documents the cross-side contract: the
// cid:port form is what the host and the guest must derive for one connection.
func TestSessionKeyCorrelatesBothSides(t *testing.T) {
	assert.Equal(t, "3:4242", SessionKey(3, 4242))
	assert.Equal(t, "2:5001", SessionKey(2, 5001))
}

// TestSessionKeyPortOnlyFallback pins the last-resort form used when neither
// side can resolve a CID (the guest ioctl failed, so the peer CID is unknown).
func TestSessionKeyPortOnlyFallback(t *testing.T) {
	assert.Equal(t, "4242", SessionKey(0, 4242))
	assert.Equal(t, "4242", SessionKey(VMAddrCIDAny, 4242),
		"a client getsockname reports VMADDR_CID_ANY and must not leak 4294967295 into records")
}

// TestSessionKeyUnknownPortIsEmpty keeps an unresolvable peer visibly empty.
func TestSessionKeyUnknownPortIsEmpty(t *testing.T) {
	assert.Empty(t, SessionKey(0, 0))
	assert.Empty(t, SessionKey(3, 0))
	assert.Empty(t, SessionKey(VMAddrCIDAny, 0))
}
