package sdk

import "github.com/jingkaihe/matchlock/pkg/api"

// SandboxBuilder provides a fluent API for configuring and creating sandboxes.
//
// Usage:
//
//	sandbox := sdk.New("python:3.12-alpine").
//		WithCPUs(2).
//		WithMemory(1024).
//		AllowHost("api.openai.com").
//		AddSecret("API_KEY", os.Getenv("API_KEY"), "api.openai.com").
//		BlockPrivateIPs()
//
//	vmID, err := client.Launch(sandbox)
type SandboxBuilder struct {
	opts CreateOptions
}

// New creates a SandboxBuilder for the given container image.
func New(image string) *SandboxBuilder {
	return &SandboxBuilder{
		opts: CreateOptions{Image: image},
	}
}

// WithPrivileged enables privileged mode, skipping in-guest security restrictions.
func (b *SandboxBuilder) WithPrivileged() *SandboxBuilder {
	b.opts.Privileged = true
	return b
}

// WithKernel selects the guest kernel to boot.
// Supports empty (default), file:///absolute/path, or OCI image refs.
func (b *SandboxBuilder) WithKernel(ref string) *SandboxBuilder {
	b.opts.KernelRef = ref
	return b
}

// WithCPUs sets the number of vCPUs.
func (b *SandboxBuilder) WithCPUs(cpus float64) *SandboxBuilder {
	b.opts.CPUs = cpus
	return b
}

// WithMemory sets memory in megabytes.
func (b *SandboxBuilder) WithMemory(mb int) *SandboxBuilder {
	b.opts.MemoryMB = mb
	return b
}

// WithDiskSize sets disk size in megabytes.
func (b *SandboxBuilder) WithDiskSize(mb int) *SandboxBuilder {
	b.opts.DiskSizeMB = mb
	return b
}

// WithSwapMB sets the guest swap device size in megabytes (default 0 = off).
// Swap is enabled by guest-init at boot, so the workload does not need
// WithPrivileged to use it.
func (b *SandboxBuilder) WithSwapMB(mb int) *SandboxBuilder {
	b.opts.SwapMB = mb
	return b
}

// WithTimeout sets the maximum execution time in seconds.
func (b *SandboxBuilder) WithTimeout(seconds int) *SandboxBuilder {
	b.opts.TimeoutSeconds = seconds
	return b
}

// WithWorkspace sets the VFS mount point in the guest.
func (b *SandboxBuilder) WithWorkspace(path string) *SandboxBuilder {
	b.opts.Workspace = path
	return b
}

// WithVFSInterception sets host-side VFS interception rules.
func (b *SandboxBuilder) WithVFSInterception(cfg *VFSInterceptionConfig) *SandboxBuilder {
	b.opts.VFSInterception = cfg
	return b
}

// WithExactDestinations admits host mounts at arbitrary absolute guest paths
// instead of confining every mount beneath the workspace. Each destination is
// served by its own guest FUSE daemon, so a lost VFS session affects only that
// mount.
func (b *SandboxBuilder) WithExactDestinations() *SandboxBuilder {
	b.opts.ExactDestinations = true
	return b
}

// WithEnv sets a non-secret environment variable available to commands.
func (b *SandboxBuilder) WithEnv(name, value string) *SandboxBuilder {
	if b.opts.Env == nil {
		b.opts.Env = make(map[string]string)
	}
	b.opts.Env[name] = value
	return b
}

// WithEnvMap merges non-secret environment variables into the sandbox config.
func (b *SandboxBuilder) WithEnvMap(env map[string]string) *SandboxBuilder {
	if b.opts.Env == nil {
		b.opts.Env = make(map[string]string)
	}
	for k, v := range env {
		b.opts.Env[k] = v
	}
	return b
}

// AllowHost adds one or more hosts to the network allowlist (supports glob patterns).
func (b *SandboxBuilder) AllowHost(hosts ...string) *SandboxBuilder {
	b.opts.AllowedHosts = append(b.opts.AllowedHosts, hosts...)
	return b
}

// AddHost injects a static host-to-IP mapping into guest /etc/hosts.
func (b *SandboxBuilder) AddHost(host, ip string) *SandboxBuilder {
	b.opts.AddHosts = append(b.opts.AddHosts, api.HostIPMapping{Host: host, IP: ip})
	return b
}

// BlockPrivateIPs blocks access to private IP ranges (10.x, 172.16.x, 192.168.x).
func (b *SandboxBuilder) BlockPrivateIPs() *SandboxBuilder {
	return b.WithBlockPrivateIPs(true)
}

// WithBlockPrivateIPs explicitly configures private IP range blocking.
func (b *SandboxBuilder) WithBlockPrivateIPs(enabled bool) *SandboxBuilder {
	b.opts.BlockPrivateIPs = enabled
	b.opts.BlockPrivateIPsSet = true
	return b
}

// AllowPrivateIPs explicitly allows access to private IP ranges.
func (b *SandboxBuilder) AllowPrivateIPs() *SandboxBuilder {
	return b.WithBlockPrivateIPs(false)
}

// UnsetBlockPrivateIPs resets private IP blocking to API defaults.
func (b *SandboxBuilder) UnsetBlockPrivateIPs() *SandboxBuilder {
	b.opts.BlockPrivateIPs = false
	b.opts.BlockPrivateIPsSet = false
	return b
}

// WithAllowPrivate exempts otherwise-blocked private destinations from
// BlockPrivateIPs. Each entry is a host name, IP literal or CIDR, optionally
// scoped with :port (or [v6]:port); a bare entry matches any port. Unlike
// AllowPrivateIPs, this keeps the private-IP block enabled and only lifts it for
// the listed destinations. Calls accumulate.
func (b *SandboxBuilder) WithAllowPrivate(entries ...string) *SandboxBuilder {
	b.opts.AllowPrivate = append(b.opts.AllowPrivate, entries...)
	return b
}

// AddSecret registers a secret for MITM injection. The secret is exposed as a
// placeholder environment variable inside the VM, and the real value is injected
// into HTTP requests to the specified hosts.
func (b *SandboxBuilder) AddSecret(name, value string, hosts ...string) *SandboxBuilder {
	b.opts.Secrets = append(b.opts.Secrets, Secret{
		Name:  name,
		Value: value,
		Hosts: hosts,
	})
	return b
}

// AddSecretWithPlaceholder registers a secret with a caller-provided placeholder
// value exposed inside the VM.
func (b *SandboxBuilder) AddSecretWithPlaceholder(name, value, placeholder string, hosts ...string) *SandboxBuilder {
	b.opts.Secrets = append(b.opts.Secrets, Secret{
		Name:        name,
		Value:       value,
		Placeholder: placeholder,
		Hosts:       hosts,
	})
	return b
}

// WithDNSServers overrides the default DNS servers (8.8.8.8, 8.8.4.4).
func (b *SandboxBuilder) WithDNSServers(servers ...string) *SandboxBuilder {
	b.opts.DNSServers = append(b.opts.DNSServers, servers...)
	return b
}

// WithHostname sets the sandbox's hostname
func (b *SandboxBuilder) WithHostname(hostname string) *SandboxBuilder {
	b.opts.Hostname = hostname
	return b
}

// WithNetworkMTU overrides the guest interface/network stack MTU.
func (b *SandboxBuilder) WithNetworkMTU(mtu int) *SandboxBuilder {
	b.opts.NetworkMTU = mtu
	return b
}

// WithNoNetwork disables guest network egress entirely (no guest NIC).
func (b *SandboxBuilder) WithNoNetwork() *SandboxBuilder {
	b.opts.NoNetwork = true
	return b
}

// WithNetworkInterception enables network interception.
// With no args, it only forces interception for runtime allow-list mutation.
// With one config arg, it also installs network interception rules.
func (b *SandboxBuilder) WithNetworkInterception(cfg ...*NetworkInterceptionConfig) *SandboxBuilder {
	b.opts.ForceInterception = true
	if len(cfg) > 0 {
		b.opts.NetworkInterception = cfg[0]
	}
	return b
}

// WithPortForward adds a host-to-guest port mapping.
func (b *SandboxBuilder) WithPortForward(localPort, remotePort int) *SandboxBuilder {
	b.opts.PortForwards = append(b.opts.PortForwards, api.PortForward{
		LocalPort:  localPort,
		RemotePort: remotePort,
	})
	return b
}

// WithPortForwardAddresses sets host bind addresses for configured mappings.
func (b *SandboxBuilder) WithPortForwardAddresses(addresses ...string) *SandboxBuilder {
	b.opts.PortForwardAddresses = append(b.opts.PortForwardAddresses, addresses...)
	return b
}

// Mount adds a VFS mount at the given guest path.
func (b *SandboxBuilder) Mount(guestPath string, cfg MountConfig) *SandboxBuilder {
	if b.opts.Mounts == nil {
		b.opts.Mounts = make(map[string]MountConfig)
	}
	b.opts.Mounts[guestPath] = cfg
	return b
}

// MountHostDir is a convenience for mounting a host directory into the guest.
func (b *SandboxBuilder) MountHostDir(guestPath, hostPath string) *SandboxBuilder {
	return b.Mount(guestPath, MountConfig{Type: api.MountTypeHostFS, HostPath: hostPath})
}

// MountHostDirReadonly mounts a host directory into the guest as read-only.
func (b *SandboxBuilder) MountHostDirReadonly(guestPath, hostPath string) *SandboxBuilder {
	return b.Mount(guestPath, MountConfig{Type: api.MountTypeHostFS, HostPath: hostPath, Readonly: true})
}

// MountHostDirAs is a convenience for mounting a host directory into the guest
// with a fixed UID/GID reported for all files in the mount.
func (b *SandboxBuilder) MountHostDirAs(guestPath, hostPath string, uid, gid uint32) *SandboxBuilder {
	return b.Mount(guestPath, MountConfig{Type: api.MountTypeHostFS, HostPath: hostPath, OwnerUID: &uid, OwnerGID: &gid})
}

// MountHostDirReadonlyAs mounts a host directory into the guest as read-only
// with a fixed UID/GID reported for all files in the mount.
func (b *SandboxBuilder) MountHostDirReadonlyAs(guestPath, hostPath string, uid, gid uint32) *SandboxBuilder {
	return b.Mount(guestPath, MountConfig{Type: api.MountTypeHostFS, HostPath: hostPath, Readonly: true, OwnerUID: &uid, OwnerGID: &gid})
}

// MountMemory creates an in-memory filesystem at the given guest path.
func (b *SandboxBuilder) MountMemory(guestPath string) *SandboxBuilder {
	return b.Mount(guestPath, MountConfig{Type: api.MountTypeMemory})
}

// MountOverlay creates an isolated snapshot mount at the given guest path.
func (b *SandboxBuilder) MountOverlay(guestPath, hostPath string) *SandboxBuilder {
	return b.Mount(guestPath, MountConfig{Type: api.MountTypeOverlay, HostPath: hostPath})
}

// WithUser sets the user to run commands as (uid, uid:gid, or username).
func (b *SandboxBuilder) WithUser(user string) *SandboxBuilder {
	if b.opts.ImageConfig == nil {
		b.opts.ImageConfig = &ImageConfig{}
	}
	b.opts.ImageConfig.User = user
	return b
}

// WithEntrypoint sets the image entrypoint override.
func (b *SandboxBuilder) WithEntrypoint(entrypoint ...string) *SandboxBuilder {
	if b.opts.ImageConfig == nil {
		b.opts.ImageConfig = &ImageConfig{}
	}
	b.opts.ImageConfig.Entrypoint = entrypoint
	return b
}

// WithImageConfig merges the given image configuration into any existing config.
// Fields set in cfg override existing values; zero-value fields are left unchanged.
func (b *SandboxBuilder) WithImageConfig(cfg *ImageConfig) *SandboxBuilder {
	if cfg == nil {
		return b
	}
	if b.opts.ImageConfig == nil {
		b.opts.ImageConfig = &ImageConfig{}
	}
	if cfg.User != "" {
		b.opts.ImageConfig.User = cfg.User
	}
	if cfg.WorkingDir != "" {
		b.opts.ImageConfig.WorkingDir = cfg.WorkingDir
	}
	if cfg.Entrypoint != nil {
		b.opts.ImageConfig.Entrypoint = cfg.Entrypoint
	}
	if cfg.Cmd != nil {
		b.opts.ImageConfig.Cmd = cfg.Cmd
	}
	if cfg.Env != nil {
		b.opts.ImageConfig.Env = cfg.Env
	}
	return b
}

// Options returns the underlying CreateOptions. Useful when you need to pass
// the options to Client.Create directly.
func (b *SandboxBuilder) Options() CreateOptions {
	return b.opts
}

// Launch creates and starts the sandbox using the given client.
// This is a convenience that calls client.Create(b.Options()) and starts the
// image ENTRYPOINT/CMD in detached mode.
func (c *Client) Launch(b *SandboxBuilder) (string, error) {
	opts := b.Options()
	opts.LaunchEntrypoint = true
	return c.Create(opts)
}
