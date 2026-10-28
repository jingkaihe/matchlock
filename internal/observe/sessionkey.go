package observe

import (
	"fmt"
	"strconv"
)

// VMAddrCIDAny is the vsock "any" CID (VMADDR_CID_ANY) the Linux kernel reports
// from getsockname(2) on a *connected* client socket. Only listening sockets
// report the real local CID, so a client that trusted getsockname would emit
// "<ANY>:<port>" and could never be joined with the host record.
const VMAddrCIDAny uint32 = 0xFFFFFFFF

// SessionKey renders the correlatable VFS session identity for a vsock peer.
//
// The primary form is "cid:port", which both sides of one connection can derive:
// the host from the peer of the accepted connection and the guest from its own
// local identity. When the CID is unknown (zero) or the kernel-reported
// VMADDR_CID_ANY, the port-only form is used. That fallback keeps both sides
// equal when *neither* can resolve a CID (for example a guest kernel without
// IOCTL_VM_SOCKETS_GET_LOCAL_CID); a cid-prefixed key simply cannot join a
// port-only one, in which case the record stays self-describing instead of
// silently wrong.
//
// An unknown port yields the empty string, so a connection whose identity could
// not be resolved stays visibly empty rather than "0:0".
func SessionKey(cid, port uint32) string {
	if port == 0 {
		return ""
	}
	if cid == 0 || cid == VMAddrCIDAny {
		return strconv.FormatUint(uint64(port), 10)
	}
	return fmt.Sprintf("%d:%d", cid, port)
}
