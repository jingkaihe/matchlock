package vm

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"

	"github.com/jingkaihe/matchlock/internal/errx"
	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/pkg/api"
)

// ErrSwapCustomKernelArgs reports a configuration that combines a swap disk
// with caller-supplied kernel arguments. Backends that honor KernelArgs return
// it verbatim, bypassing every generated matchlock.* argument (including
// matchlock.swap=), so the swap device would be attached but never enabled.
var ErrSwapCustomKernelArgs = errors.New("custom kernel args cannot be combined with a swap disk")

// DiskConfig describes an additional block device to attach to the VM.
type DiskConfig struct {
	HostPath   string // Path to the ext4 image on the host
	GuestMount string // Mount point inside the guest (e.g., "/var/lib/buildkit")
	ReadOnly   bool
	OwnerUID   *uint32
	OwnerGID   *uint32
	// Swap marks a raw swap backing device (pre-formatted with a version-1
	// swap header). It is attached read-write but never mounted, so GuestMount
	// stays empty and the backend emits matchlock.swap=<dev> instead of
	// matchlock.disk.<dev>= for it.
	Swap bool
}

type VMConfig struct {
	ID                  string
	KernelPath          string
	RootfsPath          string
	OverlayEnabled      bool     // Boot via overlay root assembly in guest-init
	OverlayLowerPaths   []string // Host paths to read-only lower images attached as extra disks
	OverlayLowerFSTypes []string // Filesystem type per lower image (erofs)
	OverlayUpperPath    string   // Host path to writable upper image attached as extra disk
	CPUs                float64
	MemoryMB            int
	NetworkFD           int
	VsockCID            uint32
	VsockPath           string
	SocketPath          string
	LogPath             string
	KernelArgs          string
	Env                 map[string]string
	GatewayIP           string              // Host TAP IP (e.g., 192.168.100.1)
	GuestIP             string              // Guest IP (e.g., 192.168.100.2)
	SubnetCIDR          string              // CIDR notation (e.g., 192.168.100.1/24)
	GatewayIPv6         string              // Host TAP IPv6 gateway, a per-VM unique-local address (e.g., fd00:100::1)
	GuestIPv6           string              // Guest IPv6 address (e.g., fd00:100::2)
	Subnet6CIDR         string              // IPv6 subnet prefix on the TAP (e.g., fd00:100::1/64); the TAP address is always GatewayIPv6
	Workspace           string              // Guest VFS mount point (empty when VFS is disabled)
	ExactMounts         []string            // Additional exact-destination guest paths to mount FUSE at (empty unless exact_destinations)
	UseInterception     bool                // Use network interception (MITM proxy)
	Privileged          bool                // Skip in-guest security restrictions (seccomp, cap drop, no_new_privs)
	DNSServers          []string            // DNS servers for the guest (default: 8.8.8.8, 8.8.4.4)
	Hostname            string              // Hostname for the guest (default: vm's ID)
	AddHosts            []api.HostIPMapping // Additional /etc/hosts entries injected at boot
	MTU                 int                 // Guest interface/network stack MTU (default: 1500)
	NoNetwork           bool                // Disable guest network interface entirely
	PrebuiltRootfs      string              // Pre-prepared rootfs path (skips internal copy if set)
	ExtraDisks          []DiskConfig        // Additional block devices to attach
	// LogPaths is the path redaction mode announced to the guest through
	// matchlock.log_paths=. The zero value (and prefix) emits no field, so an
	// unconfigured command line is byte-identical to before.
	LogPaths observe.PathMode
}

// ValidateSwapDisks rejects a VMConfig that requests a swap device while
// supplying a custom KernelArgs string. A backend that uses KernelArgs
// verbatim drops every generated matchlock.* argument, so the guest would
// never be told to enable the attached swap device. Failing fast here keeps
// that from becoming a silent no-op.
func ValidateSwapDisks(cfg *VMConfig) error {
	if cfg == nil || cfg.KernelArgs == "" {
		return nil
	}
	for _, disk := range cfg.ExtraDisks {
		if disk.Swap {
			return errx.With(ErrSwapCustomKernelArgs,
				": kernel args would drop the swap device at %q", disk.HostPath)
		}
	}
	return nil
}

type Backend interface {
	Create(ctx context.Context, config *VMConfig) (Machine, error)
	Name() string
}

type Machine interface {
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	Wait(ctx context.Context) error
	Exec(ctx context.Context, command string, opts *api.ExecOptions) (*api.ExecResult, error)
	WriteFile(ctx context.Context, path string, content []byte, mode uint32) error
	ReadFile(ctx context.Context, path string) ([]byte, error)
	ListFiles(ctx context.Context, path string) ([]api.FileInfo, error)
	NetworkFD() (int, error)
	VsockFD() (int, error)
	PID() int
	Close(ctx context.Context) error
	RootfsPath() string // Returns the path to the VM's rootfs (may be a temp copy)
}

type InteractiveMachine interface {
	Machine
	ExecInteractive(ctx context.Context, command string, opts *api.ExecOptions, rows, cols uint16, stdin io.Reader, stdout io.Writer, resizeCh <-chan [2]uint16) (int, error)
}

// VsockDialer is implemented by backends that can establish host-initiated
// vsock connections to guest service ports.
type VsockDialer interface {
	DialVsock(port uint32) (net.Conn, error)
}

// KernelIPDNSSuffix returns the DNS portion of the kernel ip= parameter.
// The ip= format only supports up to 2 DNS servers (`:dns0:dns1`) and is
// colon-delimited, so only entries without a colon (IPv4 literals) may travel
// in it: an IPv6 literal's colons would corrupt the fields that follow it in
// the ip= argument. Entries containing a colon are skipped here; the full
// resolver list — including IPv6 resolvers — still travels in matchlock.dns=
// (KernelDNSParam), which guest-init consumes. The default servers are IPv4,
// so an unconfigured or IPv4-only sandbox renders byte-identically to before.
func KernelIPDNSSuffix(dnsServers []string) string {
	var sb strings.Builder
	written := 0
	for _, s := range dnsServers {
		if written >= 2 {
			break
		}
		if strings.Contains(s, ":") {
			continue
		}
		sb.WriteByte(':')
		sb.WriteString(s)
		written++
	}
	return sb.String()
}

// KernelDNSParam returns a comma-separated DNS list for the matchlock.dns= cmdline param.
func KernelDNSParam(dnsServers []string) string {
	return strings.Join(dnsServers, ",")
}
