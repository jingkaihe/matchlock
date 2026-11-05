//go:build darwin

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"

	"github.com/jingkaihe/matchlock/internal/errx"
	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/pkg/api"
	"github.com/jingkaihe/matchlock/pkg/lifecycle"
	sandboxnet "github.com/jingkaihe/matchlock/pkg/net"
	"github.com/jingkaihe/matchlock/pkg/policy"
	"github.com/jingkaihe/matchlock/pkg/state"
	"github.com/jingkaihe/matchlock/pkg/vfs"
	"github.com/jingkaihe/matchlock/pkg/vm"
	"github.com/jingkaihe/matchlock/pkg/vm/darwin"
)

type Sandbox struct {
	id          string
	config      *api.Config
	machine     vm.Machine
	netStack    *sandboxnet.NetworkStack
	policy      *policy.Engine
	vfsRoot     vfs.Provider
	vfsHooks    *vfs.HookEngine
	vfsServer   *vfs.VFSServer
	vfsStopFunc func()
	// vfsListener is the redacted listener kind/address description recorded in
	// the persisted host VFS status document.
	vfsListener string
	// vfsProbe is the single-flight background host-side probe triggered by VFS
	// session transitions (see vfs_host_status.go).
	vfsProbe  vfsHostProbeState
	eventSink *observe.Sink
	// logPaths is the redaction mode for path-bearing event records. It is
	// carried on the sandbox so the exec relay can reuse it.
	logPaths         observe.PathMode
	events           chan api.Event
	stateMgr         *state.Manager
	caPool           *sandboxnet.CAPool
	subnetInfo       *state.SubnetInfo
	subnetAlloc      *state.SubnetAllocator
	workspace        string
	rootfsPath       string // Writable overlay upper disk
	bootstrapPath    string // Bootstrap root disk (vda)
	swapPath         string // Ephemeral swap backing image ("" when swap is off)
	overlaySnapshots []string
	lifecycle        *lifecycle.Store
}

type Options struct {
	KernelPath    string
	RootfsPaths   []string // Required: immutable lower image paths (base->top)
	RootfsFSTypes []string // Optional fs type per lower image (defaults to erofs).
	// LogPaths selects how paths appear in structured event records and is
	// announced to the guest; the zero value keeps the prefix default.
	LogPaths observe.PathMode
	// LogLevel gates the host structured event sink. The zero value is info;
	// observe.LevelOff disables recording.
	LogLevel slog.Level
}

// newDarwinVMBackend builds the backend a create attempt uses. It is a seam:
// unit tests substitute a stub so the create-failure rollback can be exercised
// without reaching the hypervisor. Production always builds the
// Virtualization.framework backend.
var newDarwinVMBackend = func() vm.Backend { return darwin.NewDarwinBackend() }

func New(ctx context.Context, config *api.Config, opts *Options) (sb *Sandbox, retErr error) {
	if opts == nil {
		opts = &Options{}
	}
	if len(opts.RootfsPaths) == 0 {
		return nil, fmt.Errorf("RootfsPaths is required")
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	vfsEnabled := config.HasVFSMounts()

	id := config.GetID()
	hostname := config.GetHostname()
	workspace := config.GetWorkspace()
	noNetwork := config.Network != nil && config.Network.NoNetwork

	if config.Resources == nil {
		config.Resources = &api.Resources{CPUs: api.DefaultCPUs, MemoryMB: api.DefaultMemoryMB}
	}
	vcpus, ok := api.VCPUCount(config.Resources.CPUs)
	if !ok {
		return nil, errx.With(ErrCreateVM, ": cpus must be a finite number > 0")
	}
	hostCPUs := runtime.NumCPU()
	if vcpus > hostCPUs {
		return nil, errx.With(ErrCreateVM, ": cpus must be <= host cpus (%d)", hostCPUs)
	}

	stateMgr := state.NewManager()
	if err := stateMgr.RegisterWithBackend(id, config, "virtualization.framework"); err != nil {
		return nil, errx.Wrap(ErrRegisterState, err)
	}
	// Any create failure before the backend machine exists must not leave a
	// permanent VM record: the attempt never produced a bootable VM, so its
	// registry row and state directory are removed. Commit the boundary just
	// before backend.Create, after which the existing (stopped-row) recovery
	// semantics for machine-related failures stay in force.
	rollback := newCreateRollback(stateMgr, id)
	defer func() { retErr = rollback.run(retErr) }()
	lifecycleStore := lifecycle.NewStore(stateMgr.Dir(id))
	if err := lifecycleStore.Init(id, "virtualization.framework", stateMgr.Dir(id)); err != nil {
		return nil, errx.Wrap(ErrLifecycleInit, err)
	}
	_ = lifecycleStore.SetResource(func(r *lifecycle.Resources) {
		r.StateDir = stateMgr.Dir(id)
		r.Workspace = workspace
	})
	defer func() {
		if retErr != nil {
			_ = lifecycleStore.SetLastError(retErr)
			_ = lifecycleStore.SetPhase(lifecycle.PhaseCreateFailed)
		}
	}()

	var (
		subnetAlloc *state.SubnetAllocator
		subnetInfo  *state.SubnetInfo
		err         error
	)
	releaseSubnet := func() {
		if subnetAlloc != nil {
			_ = subnetAlloc.Release(id)
		}
	}
	if !noNetwork {
		subnetAlloc = state.NewSubnetAllocator()
		subnetInfo, err = subnetAlloc.Allocate(id)
		if err != nil {
			return nil, errx.Wrap(ErrAllocateSubnet, err)
		}
		_ = lifecycleStore.SetResource(func(r *lifecycle.Resources) {
			r.GatewayIP = subnetInfo.GatewayIP
			r.GuestIP = subnetInfo.GuestIP
			r.SubnetCIDR = subnetInfo.Subnet
		})
	}

	backend := newDarwinVMBackend()

	kernelPath, err := resolveKernelForConfig(ctx, config, opts, lifecycleStore)
	if err != nil {
		releaseSubnet()
		return nil, errx.Wrap(ErrCreateVM, err)
	}
	rootfsPaths := opts.RootfsPaths
	rootfsFSTypes := normalizeOverlayLowerFSTypes(rootfsPaths, opts.RootfsFSTypes)
	bootstrapRootfsPath := filepath.Join(stateMgr.Dir(id), "bootstrap.ext4")
	upperRootfsPath := filepath.Join(stateMgr.Dir(id), "upper.ext4")
	var swapPath string
	cleanupRootDisks := func() {
		_ = os.Remove(bootstrapRootfsPath)
		_ = os.Remove(upperRootfsPath)
		if swapPath != "" {
			_ = os.Remove(swapPath)
		}
	}
	defer func() {
		if retErr != nil {
			cleanupRootDisks()
		}
	}()

	// Determine if we need network interception (calculated before VM creation)
	needsInterception := !noNetwork && config.Network != nil && (config.Network.Intercept || config.Network.Interception != nil || len(config.Network.AllowedHosts) > 0 || len(config.Network.Secrets) > 0)

	// Create CAPool early so we can inject the cert into rootfs before the VM sees the disk
	var caPool *sandboxnet.CAPool
	if needsInterception {
		caPool, err = sandboxnet.NewCAPool()
		if err != nil {
			releaseSubnet()
			return nil, errx.Wrap(ErrCreateCAPool, err)
		}
	}

	// Prepare bootstrap root disk (vda) and writable upper disk for overlay root.
	if err := createBootstrapRootfsFn(bootstrapRootfsPath); err != nil {
		releaseSubnet()
		return nil, errx.Wrap(ErrPrepareBootstrapRoot, err)
	}
	var diskSizeMB int64 = api.DefaultDiskSizeMB
	if config.Resources != nil && config.Resources.DiskSizeMB > 0 {
		diskSizeMB = int64(config.Resources.DiskSizeMB)
	}
	if err := createExt4ImageFn(upperRootfsPath, diskSizeMB); err != nil {
		releaseSubnet()
		return nil, errx.Wrap(ErrCreateRootfs, err)
	}
	if err := prepareOverlayUpperRootfsFn(upperRootfsPath); err != nil {
		releaseSubnet()
		return nil, errx.Wrap(ErrPrepareRootfs, err)
	}
	_ = lifecycleStore.SetResource(func(r *lifecycle.Resources) {
		r.RootfsPath = upperRootfsPath
	})

	// Inject CA cert into writable upper before backend.Create() attaches disks.
	if caPool != nil {
		if err := injectConfigFileIntoRootfs(upperRootfsPath, "/upper/etc/ssl/certs/matchlock-ca.crt", caPool.CACertPEM()); err != nil {
			releaseSubnet()
			return nil, errx.Wrap(ErrInjectCACert, err)
		}
	}

	extraDisks, err := buildExtraDiskConfigs(config.ExtraDisks)
	if err != nil {
		releaseSubnet()
		return nil, err
	}
	if config.Resources != nil && config.Resources.SwapMB > 0 {
		swapPath = filepath.Join(stateMgr.Dir(id), "swap.raw")
	}
	if err := validateOverlayDiskLayout(len(rootfsPaths), len(extraDisks), swapPath != ""); err != nil {
		releaseSubnet()
		return nil, err
	}
	if swapPath != "" {
		swapDisk, err := provisionSwapDisk(swapPath, config.Resources.SwapMB)
		if err != nil {
			cleanupRootDisks()
			releaseSubnet()
			return nil, err
		}
		extraDisks = append(extraDisks, swapDisk)
	}

	// networkLink carries the per-VM addressing both network consumers need:
	// the VMConfig (guest kernel arguments) and the interception stack's
	// Config. IPv6 fields are populated only for intercepted sandboxes,
	// mirroring the Linux interceptionWiring gate - a plain NAT guest keeps
	// the IPv4-only shape, and --no-network has no lease at all.
	networkLink := newSandboxNetLink(subnetInfo, needsInterception)

	vmConfig := &vm.VMConfig{
		ID:                  id,
		KernelPath:          kernelPath,
		RootfsPath:          bootstrapRootfsPath,
		OverlayEnabled:      true,
		OverlayLowerPaths:   rootfsPaths,
		OverlayLowerFSTypes: rootfsFSTypes,
		OverlayUpperPath:    upperRootfsPath,
		CPUs:                config.Resources.CPUs,
		MemoryMB:            config.Resources.MemoryMB,
		SocketPath:          stateMgr.SocketPath(id) + ".sock",
		LogPath:             stateMgr.LogPath(id),
		GatewayIP:           networkLink.GatewayIPv4,
		GuestIP:             networkLink.GuestIPv4,
		SubnetCIDR:          networkLink.SubnetCIDR,
		GatewayIPv6:         networkLink.GatewayIPv6,
		GuestIPv6:           networkLink.GuestIPv6,
		Subnet6CIDR:         networkLink.Subnet6CIDR,
		Workspace:           workspace,
		ExactMounts:         exactFUSEMountpoints(config),
		UseInterception:     needsInterception,
		Privileged:          config.Privileged,
		PrebuiltRootfs:      bootstrapRootfsPath,
		ExtraDisks:          extraDisks,
		LogPaths:            opts.LogPaths,
		DNSServers:          config.Network.GetDNSServers(),
		Hostname:            hostname,
		AddHosts:            config.Network.AddHosts,
		MTU:                 config.Network.GetMTU(),
		NoNetwork:           noNetwork,
	}
	_ = lifecycleStore.SetResource(func(r *lifecycle.Resources) {
		r.VsockPath = filepath.Join(stateMgr.Dir(id), VFSVsockSocketName)
	})

	// Prepare overlay snapshots before creating the VZ VM process.
	// On macOS, large snapshot work between Create() and Start() can cause
	// startup instability in Virtualization.framework.
	overlaySnapshots, err := prepareOverlaySnapshots(config, stateMgr.Dir(id))
	if err != nil {
		releaseSubnet()
		return nil, err
	}

	// Machine boundary: from here on a failure keeps the (stopped) record so
	// reconcile/gc can still find the host resources the machine may hold.
	rollback.commit()
	machine, err := backend.Create(ctx, vmConfig)
	if err != nil {
		releaseSubnet()
		stateMgr.Unregister(id)
		return nil, errx.Wrap(ErrCreateVM, err)
	}

	darwinMachine := machine.(*darwin.DarwinMachine)

	if config.Network != nil && len(config.Network.Secrets) > 0 {
		hostSet := make(map[string]bool)
		for _, h := range config.Network.AllowedHosts {
			hostSet[h] = true
		}
		for _, secret := range config.Network.Secrets {
			for _, h := range secret.Hosts {
				if !hostSet[h] {
					config.Network.AllowedHosts = append(config.Network.AllowedHosts, h)
					hostSet[h] = true
				}
			}
		}
	}

	policyEngine := policy.NewEngine(config.Network)
	events := make(chan api.Event, 100)

	var netStack *sandboxnet.NetworkStack

	if needsInterception {
		networkFile := darwinMachine.NetworkFile()
		if networkFile == nil {
			machine.Close(ctx)
			releaseSubnet()
			stateMgr.Unregister(id)
			return nil, ErrNetworkFile
		}

		netStack, err = sandboxnet.NewNetworkStack(&sandboxnet.Config{
			File:        networkFile,
			GatewayIP:   networkLink.GatewayIPv4,
			GuestIP:     networkLink.GuestIPv4,
			GatewayIPv6: networkLink.GatewayIPv6,
			GuestIPv6:   networkLink.GuestIPv6,
			Subnet6CIDR: networkLink.Subnet6CIDR,
			MTU:         uint32(config.Network.GetMTU()),
			Policy:      policyEngine,
			Events:      events,
			CAPool:      caPool,
			DNSServers:  config.Network.GetDNSServers(),
			// The DNS answer-mode contract (network.dns_priority) applies to
			// the darwin userspace resolver exactly as it does to the Linux
			// forwarder: "ipv4" (default) prefers IPv4, "ipv6" relays
			// verbatim; allow_private names are always verbatim. A stack
			// construction failure aborts sandbox creation (fail closed) -
			// never a silent fallback to VZ NAT or an IPv4-only stack.
			DNSPriority: config.Network.GetDNSPriority(),
		})
		if err != nil {
			machine.Close(ctx)
			releaseSubnet()
			stateMgr.Unregister(id)
			return nil, errx.Wrap(ErrNetworkStack, err)
		}
	}

	cleanupVM := func() {
		if netStack != nil {
			netStack.Close()
		}
		machine.Close(ctx)
		releaseSubnet()
		stateMgr.Unregister(id)
	}

	var vfsRoot vfs.Provider
	var vfsHooks *vfs.HookEngine
	var vfsServer *vfs.VFSServer
	var vfsStopFunc func()
	var vfsListenerDescription string
	var eventSink *observe.Sink
	if vfsEnabled {
		vfsProviders, err := buildVFSProviders(config)
		if err != nil {
			cleanupVM()
			return nil, err
		}
		vfsRouter := vfs.NewMountRouter(vfsProviders)
		vfsRoot = vfsRouter
		vfsHooks = buildVFSHookEngine(config)
		if vfsHooks != nil {
			attachVFSFileEvents(vfsHooks, events)
			vfsRoot = vfs.NewInterceptProvider(vfsRoot, vfsHooks)
		}

		vfsServer = vfs.NewVFSServer(vfsRoot)

		// Attach the structured event sink before the listener starts so no
		// accept or session record can be missed. NewSink never fails; a
		// broken write target is counted in the sink and never returned here.
		eventSink = newVFSHostEventSink(stateMgr.Dir(id), opts.LogLevel)
		attachVFSHostEventSink(vfsServer, vfsHooks, eventSink, opts.LogPaths, id)

		vfsListener, err := darwinMachine.SetupVFSListener()
		if err != nil {
			_ = eventSink.Close()
			cleanupVM()
			return nil, errx.Wrap(ErrVFSListener, err)
		}

		vfsStopCh := make(chan struct{})
		vfsStopFunc = func() {
			close(vfsStopCh)
			vfsListener.Close()
		}

		vfsListenerDescription = describeVFSListener(vfsListener, opts.LogPaths)
		emitVFSStartupEvents(eventSink, id, describeVFSMounts(config, opts.LogPaths),
			vfsListenerDescription, readResourceSnapshot())

		// Accept-loop instrumentation only: the same listener is served, and
		// net.ErrClosed still exits cleanly while other errors keep looping.
		go serveVFSConnections(vfsStopCh, vfsListener, vfsServer.HandleConnection, eventSink, id)
	}

	sb = &Sandbox{
		id:               id,
		config:           config,
		machine:          machine,
		netStack:         netStack,
		policy:           policyEngine,
		vfsRoot:          vfsRoot,
		vfsHooks:         vfsHooks,
		vfsServer:        vfsServer,
		vfsStopFunc:      vfsStopFunc,
		vfsListener:      vfsListenerDescription,
		eventSink:        eventSink,
		logPaths:         opts.LogPaths,
		events:           events,
		stateMgr:         stateMgr,
		caPool:           caPool,
		subnetInfo:       subnetInfo,
		subnetAlloc:      subnetAlloc,
		workspace:        workspace,
		rootfsPath:       upperRootfsPath,
		bootstrapPath:    bootstrapRootfsPath,
		swapPath:         swapPath,
		overlaySnapshots: overlaySnapshots,
		lifecycle:        lifecycleStore,
	}
	if err := lifecycleStore.SetPhase(lifecycle.PhaseCreated); err != nil {
		_ = sb.Close(ctx)
		return nil, errx.Wrap(ErrLifecycleUpdate, err)
	}
	// The host status document is written at startup and refreshed at every VFS
	// session transition. Attaching the observer and writing the initial
	// snapshot can never fail sandbox creation.
	if sb.vfsServer != nil {
		sb.vfsServer.SetSessionObserver(sb.onVFSSessionChange)
	}
	sb.onVFSSessionChange()
	if err := lifecycleStore.SetLastError(nil); err != nil {
		_ = sb.Close(ctx)
		return nil, errx.Wrap(ErrLifecycleUpdate, err)
	}
	return sb, nil
}

func (s *Sandbox) ID() string                 { return s.id }
func (s *Sandbox) Config() *api.Config        { return s.config }
func (s *Sandbox) Workspace() string          { return s.workspace }
func (s *Sandbox) Machine() vm.Machine        { return s.machine }
func (s *Sandbox) Policy() *policy.Engine     { return s.policy }
func (s *Sandbox) CAPool() *sandboxnet.CAPool { return s.caPool }

func (s *Sandbox) AddAllowedHosts(ctx context.Context, hosts []string) ([]string, error) {
	if s.netStack == nil {
		return nil, errx.With(ErrAllowListUnavailable, ": sandbox was started without network interception")
	}
	if len(hosts) == 0 {
		return nil, errx.With(ErrAllowListHosts, ": no hosts provided")
	}
	return s.policy.AddAllowedHosts(hosts...), nil
}

func (s *Sandbox) RemoveAllowedHosts(ctx context.Context, hosts []string) ([]string, error) {
	if s.netStack == nil {
		return nil, errx.With(ErrAllowListUnavailable, ": sandbox was started without network interception")
	}
	if len(hosts) == 0 {
		return nil, errx.With(ErrAllowListHosts, ": no hosts provided")
	}
	return s.policy.RemoveAllowedHosts(hosts...), nil
}

func (s *Sandbox) AllowedHosts(ctx context.Context) ([]string, error) {
	if s.netStack == nil {
		return nil, errx.With(ErrAllowListUnavailable, ": sandbox was started without network interception")
	}
	return s.policy.AllowedHosts(), nil
}

func (s *Sandbox) Start(ctx context.Context) error {
	if s.lifecycle != nil {
		if err := s.lifecycle.SetPhase(lifecycle.PhaseStarting); err != nil {
			return errx.Wrap(ErrLifecycleUpdate, err)
		}
	}
	if err := s.machine.Start(ctx); err != nil {
		if s.lifecycle != nil {
			_ = s.lifecycle.SetLastError(err)
			_ = s.lifecycle.SetPhase(lifecycle.PhaseStartFailed)
		}
		return err
	}
	if s.lifecycle != nil {
		if err := s.lifecycle.SetPhase(lifecycle.PhaseRunning); err != nil {
			return errx.Wrap(ErrLifecycleUpdate, err)
		}
		if err := s.lifecycle.SetLastError(nil); err != nil {
			return errx.Wrap(ErrLifecycleUpdate, err)
		}
	}
	return nil
}

func (s *Sandbox) Stop(ctx context.Context) error {
	if s.lifecycle != nil {
		if err := s.lifecycle.SetPhase(lifecycle.PhaseStopping); err != nil {
			return errx.Wrap(ErrLifecycleUpdate, err)
		}
	}
	if err := s.machine.Stop(ctx); err != nil {
		if s.lifecycle != nil {
			_ = s.lifecycle.SetLastError(err)
			_ = s.lifecycle.SetPhase(lifecycle.PhaseStopFailed)
		}
		return err
	}
	if s.lifecycle != nil {
		if err := s.lifecycle.SetPhase(lifecycle.PhaseStopped); err != nil {
			return errx.Wrap(ErrLifecycleUpdate, err)
		}
		if err := s.lifecycle.SetLastError(nil); err != nil {
			return errx.Wrap(ErrLifecycleUpdate, err)
		}
	}
	return nil
}

func (s *Sandbox) PrepareExecEnv() *api.ExecOptions {
	return prepareExecEnv(s.config, s.caPool, s.policy)
}

func (s *Sandbox) Exec(ctx context.Context, command string, opts *api.ExecOptions) (*api.ExecResult, error) {
	return execCommand(ctx, s.machine, s.config, s.caPool, s.policy, command, opts)
}

func (s *Sandbox) ExecInteractive(ctx context.Context, command string, opts *api.ExecOptions, rows, cols uint16, stdin io.Reader, stdout io.Writer, resizeCh <-chan [2]uint16) (int, error) {
	interactiveMachine, ok := s.machine.(vm.InteractiveMachine)
	if !ok {
		return 1, errx.With(ErrInteractiveUnsupported, ": VM backend does not support interactive exec")
	}

	opts = prepareExecOptions(s.config, s.caPool, s.policy, opts)
	return interactiveMachine.ExecInteractive(ctx, command, opts, rows, cols, stdin, stdout, resizeCh)
}

func (s *Sandbox) WriteFile(ctx context.Context, path string, content []byte, mode uint32) error {
	return s.machine.WriteFile(ctx, path, content, mode)
}

func (s *Sandbox) ReadFile(ctx context.Context, path string) ([]byte, error) {
	return s.machine.ReadFile(ctx, path)
}

func (s *Sandbox) ReadFileTo(ctx context.Context, path string, w io.Writer) (int64, error) {
	return readFileTo(ctx, s.machine, path, w)
}

func (s *Sandbox) ListFiles(ctx context.Context, path string) ([]api.FileInfo, error) {
	return s.machine.ListFiles(ctx, path)
}

func (s *Sandbox) Events() <-chan api.Event {
	return s.events
}

func (s *Sandbox) Close(ctx context.Context) error {
	var errs []error
	markCleanup := func(name string, opErr error) {
		if s.lifecycle == nil {
			return
		}
		if err := s.lifecycle.MarkCleanup(name, opErr); err != nil {
			errs = append(errs, errx.Wrap(ErrLifecycleUpdate, err))
		}
	}
	if s.lifecycle != nil {
		if err := s.lifecycle.SetPhase(lifecycle.PhaseStopping); err != nil {
			errs = append(errs, errx.Wrap(ErrLifecycleUpdate, err))
		}
		if err := s.lifecycle.SetPhase(lifecycle.PhaseCleaning); err != nil {
			errs = append(errs, errx.Wrap(ErrLifecycleUpdate, err))
		}
	}

	s.vfsProbe.stop()
	if s.vfsStopFunc != nil {
		s.vfsStopFunc()
		markCleanup("vfs_stop", nil)
	} else {
		markCleanup("vfs_stop", nil)
	}
	if s.eventSink != nil {
		_ = s.eventSink.Close()
		markCleanup("vfs_events", nil)
	} else {
		markCleanup("vfs_events", nil)
	}
	if s.vfsRoot != nil {
		if err := vfs.CloseProvider(s.vfsRoot); err != nil {
			errs = append(errs, errx.Wrap(ErrVFSServer, err))
			markCleanup("vfs_root_close", err)
		} else {
			markCleanup("vfs_root_close", nil)
		}
	} else {
		markCleanup("vfs_root_close", nil)
	}
	if s.vfsHooks != nil {
		s.vfsHooks.Close()
		markCleanup("vfs_hooks", nil)
	} else {
		markCleanup("vfs_hooks", nil)
	}
	if s.netStack != nil {
		if err := s.netStack.Close(); err != nil {
			errs = append(errs, errx.Wrap(ErrNetworkStack, err))
			markCleanup("netstack_close", err)
		} else {
			markCleanup("netstack_close", nil)
		}
	} else {
		markCleanup("netstack_close", nil)
	}

	if s.subnetAlloc != nil {
		if err := s.subnetAlloc.Release(s.id); err != nil {
			errs = append(errs, errx.Wrap(ErrReleaseSubnet, err))
			markCleanup("subnet_release", err)
		} else {
			markCleanup("subnet_release", nil)
		}
	} else {
		markCleanup("subnet_release", nil)
	}

	close(s.events)
	markCleanup("events_close", nil)

	flushGuestDisks(s.machine)
	markCleanup("guest_sync", nil)

	if err := s.stateMgr.Unregister(s.id); err != nil {
		errs = append(errs, errx.Wrap(ErrUnregisterState, err))
		markCleanup("state_unregister", err)
	} else {
		markCleanup("state_unregister", nil)
	}
	if err := s.machine.Close(ctx); err != nil {
		errs = append(errs, errx.Wrap(ErrMachineClose, err))
		markCleanup("machine_close", err)
	} else {
		markCleanup("machine_close", nil)
	}

	var overlayCleanupErr error
	for _, snapshotPath := range s.overlaySnapshots {
		if err := os.RemoveAll(snapshotPath); err != nil {
			errs = append(errs, errx.With(ErrRemoveOverlaySnapshot, " %s: %v", snapshotPath, err))
			overlayCleanupErr = err
		}
	}
	markCleanup("overlay_snapshot_remove", overlayCleanupErr)

	if err := os.Remove(s.rootfsPath); err != nil && !os.IsNotExist(err) {
		errs = append(errs, errx.Wrap(ErrRemoveRootfs, err))
		markCleanup("rootfs_remove", err)
	} else {
		markCleanup("rootfs_remove", nil)
	}
	if err := os.Remove(s.bootstrapPath); err != nil && !os.IsNotExist(err) {
		errs = append(errs, errx.Wrap(ErrRemoveRootfs, err))
		markCleanup("bootstrap_remove", err)
	} else {
		markCleanup("bootstrap_remove", nil)
	}
	if s.swapPath != "" {
		if err := os.Remove(s.swapPath); err != nil && !os.IsNotExist(err) {
			errs = append(errs, errx.Wrap(ErrRemoveRootfs, err))
			markCleanup("swap_remove", err)
		} else {
			markCleanup("swap_remove", nil)
		}
	} else {
		markCleanup("swap_remove", nil)
	}

	if len(errs) > 0 {
		joined := errors.Join(errs...)
		if s.lifecycle != nil {
			_ = s.lifecycle.SetLastError(joined)
			_ = s.lifecycle.SetPhase(lifecycle.PhaseCleanupFailed)
		}
		return joined
	}
	if s.lifecycle != nil {
		if err := s.lifecycle.SetPhase(lifecycle.PhaseCleaned); err != nil {
			return errx.Wrap(ErrLifecycleUpdate, err)
		}
		if err := s.lifecycle.SetLastError(nil); err != nil {
			return errx.Wrap(ErrLifecycleUpdate, err)
		}
	}
	return nil
}
