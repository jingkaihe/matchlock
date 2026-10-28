//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jingkaihe/matchlock/internal/observe"
)

func TestParseBootConfig(t *testing.T) {
	dir := t.TempDir()
	cmdline := filepath.Join(dir, "cmdline")
	content := "console=hvc0 matchlock.workspace=/workspace/project matchlock.dns=1.1.1.1,8.8.8.8 matchlock.mtu=1200 matchlock.cpus=0.5 matchlock.disk.vdb=/var/lib/buildkit matchlock.add_host.0=api.internal,10.0.0.10"
	require.NoError(t, os.WriteFile(cmdline, []byte(content), 0644))

	cfg, err := parseBootConfig(cmdline)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, "/workspace/project", cfg.Workspace)
	assert.Equal(t, []string{"1.1.1.1", "8.8.8.8"}, cfg.DNSServers)
	assert.Equal(t, 1200, cfg.MTU)
	assert.Equal(t, 0.5, cfg.CPUs)
	require.Len(t, cfg.Disks, 1)
	assert.Equal(t, "vdb", cfg.Disks[0].Device)
	assert.Equal(t, "/var/lib/buildkit", cfg.Disks[0].Path)
	require.Len(t, cfg.AddHosts, 1)
	assert.Equal(t, hostIPMapping{Host: "api.internal", IP: "10.0.0.10"}, cfg.AddHosts[0])
}

func TestParseBootConfigDefaultsWithoutWorkspace(t *testing.T) {
	dir := t.TempDir()
	cmdline := filepath.Join(dir, "cmdline")
	require.NoError(t, os.WriteFile(cmdline, []byte("matchlock.dns=9.9.9.9"), 0644))

	cfg, err := parseBootConfig(cmdline)
	require.NoError(t, err)
	assert.Empty(t, cfg.Workspace)
	assert.Equal(t, []string{"9.9.9.9"}, cfg.DNSServers)
	assert.Equal(t, defaultNetworkMTU, cfg.MTU)
	assert.Equal(t, 1.0, cfg.CPUs)
}

func TestParseBootConfigRequiresDNS(t *testing.T) {
	dir := t.TempDir()
	cmdline := filepath.Join(dir, "cmdline")
	require.NoError(t, os.WriteFile(cmdline, []byte("matchlock.workspace=/workspace"), 0644))

	cfg, err := parseBootConfig(cmdline)
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.ErrorIs(t, err, ErrMissingDNS)
}

func TestParseBootConfigRejectsInvalidMTU(t *testing.T) {
	dir := t.TempDir()
	cmdline := filepath.Join(dir, "cmdline")
	require.NoError(t, os.WriteFile(cmdline, []byte("matchlock.dns=1.1.1.1 matchlock.mtu=not-a-number"), 0644))

	cfg, err := parseBootConfig(cmdline)
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.ErrorIs(t, err, ErrInvalidMTU)
}

func TestParseBootConfigRejectsInvalidCPUs(t *testing.T) {
	dir := t.TempDir()
	cmdline := filepath.Join(dir, "cmdline")
	require.NoError(t, os.WriteFile(cmdline, []byte("matchlock.dns=1.1.1.1 matchlock.cpus=0"), 0644))

	cfg, err := parseBootConfig(cmdline)
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.ErrorIs(t, err, ErrInvalidCPUs)
}

func TestParseBootConfigRejectsNonFiniteCPUs(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{name: "NaN", value: "NaN"},
		{name: "PositiveInf", value: "Inf"},
		{name: "NegativeInf", value: "-Inf"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cmdline := filepath.Join(dir, "cmdline")
			content := "matchlock.dns=1.1.1.1 matchlock.cpus=" + tc.value
			require.NoError(t, os.WriteFile(cmdline, []byte(content), 0644))

			cfg, err := parseBootConfig(cmdline)
			require.Error(t, err)
			assert.Nil(t, cfg)
			assert.ErrorIs(t, err, ErrInvalidCPUs)
		})
	}
}

func TestParseBootConfigRejectsInvalidAddHost(t *testing.T) {
	dir := t.TempDir()
	cmdline := filepath.Join(dir, "cmdline")
	require.NoError(t, os.WriteFile(cmdline, []byte("matchlock.dns=1.1.1.1 matchlock.add_host.0=invalid"), 0644))

	cfg, err := parseBootConfig(cmdline)
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.ErrorIs(t, err, ErrInvalidAddHost)
}

func TestParseBootConfigNoNetwork(t *testing.T) {
	dir := t.TempDir()
	cmdline := filepath.Join(dir, "cmdline")
	require.NoError(t, os.WriteFile(cmdline, []byte("matchlock.dns=1.1.1.1 matchlock.no_network=1"), 0644))

	cfg, err := parseBootConfig(cmdline)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.True(t, cfg.NoNetwork)
}

func TestParseBootConfigDiskReadonly(t *testing.T) {
	dir := t.TempDir()
	cmdline := filepath.Join(dir, "cmdline")
	require.NoError(t, os.WriteFile(cmdline, []byte("matchlock.dns=1.1.1.1 matchlock.disk.vdb=/var/lib/buildkit,ro"), 0644))

	cfg, err := parseBootConfig(cmdline)
	require.NoError(t, err)
	require.Len(t, cfg.Disks, 1)
	assert.Equal(t, "vdb", cfg.Disks[0].Device)
	assert.Equal(t, "/var/lib/buildkit", cfg.Disks[0].Path)
	assert.True(t, cfg.Disks[0].ReadOnly)
}

func TestParseBootConfigDiskOwner(t *testing.T) {
	dir := t.TempDir()
	cmdline := filepath.Join(dir, "cmdline")
	require.NoError(t, os.WriteFile(cmdline, []byte("matchlock.dns=1.1.1.1 matchlock.disk.vdb=/var/lib/postgresql,uid=999,gid=999"), 0644))

	cfg, err := parseBootConfig(cmdline)
	require.NoError(t, err)
	require.Len(t, cfg.Disks, 1)
	require.NotNil(t, cfg.Disks[0].OwnerUID)
	require.NotNil(t, cfg.Disks[0].OwnerGID)
	assert.Equal(t, uint32(999), *cfg.Disks[0].OwnerUID)
	assert.Equal(t, uint32(999), *cfg.Disks[0].OwnerGID)
}

func TestParseBootConfigDiskReadonlyOwnerRejected(t *testing.T) {
	dir := t.TempDir()
	cmdline := filepath.Join(dir, "cmdline")
	require.NoError(t, os.WriteFile(cmdline, []byte("matchlock.dns=1.1.1.1 matchlock.disk.vdb=/var/lib/postgresql,ro,uid=999"), 0644))

	cfg, err := parseBootConfig(cmdline)
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.ErrorIs(t, err, ErrInvalidDiskMount)
}

func TestChownDiskMountRoot(t *testing.T) {
	dir := t.TempDir()
	mountPath := filepath.Join(dir, "mnt")
	require.NoError(t, os.Mkdir(mountPath, 0755))

	uid := uint32(os.Geteuid())
	gid := uint32(os.Getegid())
	require.NoError(t, chownDiskMountRoot(diskMount{Path: mountPath, OwnerUID: &uid, OwnerGID: &gid}))

	info, err := os.Stat(mountPath)
	require.NoError(t, err)
	st, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	assert.Equal(t, uid, st.Uid)
	assert.Equal(t, gid, st.Gid)
}

func TestParseBootConfigDiskInvalidOption(t *testing.T) {
	dir := t.TempDir()
	cmdline := filepath.Join(dir, "cmdline")
	require.NoError(t, os.WriteFile(cmdline, []byte("matchlock.dns=1.1.1.1 matchlock.disk.vdb=/var/lib/buildkit,wat"), 0644))

	cfg, err := parseBootConfig(cmdline)
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.ErrorIs(t, err, ErrInvalidDiskMount)
}

func TestParseBootConfigOverlayRoot(t *testing.T) {
	dir := t.TempDir()
	cmdline := filepath.Join(dir, "cmdline")
	content := "matchlock.dns=1.1.1.1 matchlock.overlay=1 matchlock.overlay.lower=vdb,vdc matchlock.overlay.lowerfs=erofs,erofs matchlock.overlay.upper=vdd"
	require.NoError(t, os.WriteFile(cmdline, []byte(content), 0644))

	cfg, err := parseBootConfig(cmdline)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.True(t, cfg.Overlay.Enabled)
	assert.Equal(t, []string{"vdb", "vdc"}, cfg.Overlay.LowerDevices)
	assert.Equal(t, []string{"erofs", "erofs"}, cfg.Overlay.LowerFSTypes)
	assert.Equal(t, "vdd", cfg.Overlay.UpperDevice)
}

func TestParseBootConfigOverlayRequiresBothDevices(t *testing.T) {
	dir := t.TempDir()
	cmdline := filepath.Join(dir, "cmdline")
	content := "matchlock.dns=1.1.1.1 matchlock.overlay=1 matchlock.overlay.lower=vdb"
	require.NoError(t, os.WriteFile(cmdline, []byte(content), 0644))

	cfg, err := parseBootConfig(cmdline)
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.ErrorIs(t, err, ErrInvalidOverlayCfg)
}

func TestParseBootConfigOverlayLowerFSMismatch(t *testing.T) {
	dir := t.TempDir()
	cmdline := filepath.Join(dir, "cmdline")
	content := "matchlock.dns=1.1.1.1 matchlock.overlay=1 matchlock.overlay.lower=vdb,vdc matchlock.overlay.lowerfs=erofs matchlock.overlay.upper=vdd"
	require.NoError(t, os.WriteFile(cmdline, []byte(content), 0644))

	cfg, err := parseBootConfig(cmdline)
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.ErrorIs(t, err, ErrInvalidOverlayCfg)
}

func TestParseAddHostField(t *testing.T) {
	mapping, err := parseAddHostField("api.internal,10.0.0.10")
	require.NoError(t, err)
	assert.Equal(t, hostIPMapping{Host: "api.internal", IP: "10.0.0.10"}, mapping)
}

func TestParseAddHostFieldRejectsInvalidIP(t *testing.T) {
	_, err := parseAddHostField("api.internal,not-an-ip")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidAddHost)
}

func TestRenderEtcHosts(t *testing.T) {
	got := renderEtcHosts("override.internal", nil)

	assert.Contains(t, got, "127.0.0.1 localhost localhost.localdomain override.internal\n")
	assert.Contains(t, got, "::1 localhost ip6-localhost ip6-loopback\n")
	assert.Contains(t, got, "ff02::1 ip6-allnodes\n")
	assert.Contains(t, got, "ff02::2 ip6-allrouters\n")
}

func TestRenderEtcHostsIncludesAddHosts(t *testing.T) {
	got := renderEtcHosts("override.internal", []hostIPMapping{{Host: "api.internal", IP: "10.0.0.10"}, {Host: "db.internal", IP: "2001:db8::10"}})

	assert.Contains(t, got, "10.0.0.10 api.internal\n")
	assert.Contains(t, got, "2001:db8::10 db.internal\n")
}

func TestWriteEtcHostsCreatesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosts")

	err := writeEtcHosts(path, "vm-12345678", []hostIPMapping{{Host: "api.internal", IP: "10.0.0.10"}})
	require.NoError(t, err)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, renderEtcHosts("vm-12345678", []hostIPMapping{{Host: "api.internal", IP: "10.0.0.10"}}), string(data))
}

func TestConfigureCPULimitWritesInitCgroupFirst(t *testing.T) {
	base := t.TempDir()
	initDir := filepath.Join(base, "sys", "fs", "cgroup", "init")
	rootDir := filepath.Join(base, "sys", "fs", "cgroup")
	require.NoError(t, os.MkdirAll(initDir, 0755))
	require.NoError(t, os.MkdirAll(rootDir, 0755))

	oldPaths := cpuMaxPaths
	cpuMaxPaths = []string{
		filepath.Join(initDir, "cpu.max"),
		filepath.Join(rootDir, "cpu.max"),
	}
	t.Cleanup(func() { cpuMaxPaths = oldPaths })

	configureCPULimit(0.1)

	data, err := os.ReadFile(filepath.Join(initDir, "cpu.max"))
	require.NoError(t, err)
	assert.Equal(t, "10000 100000", strings.TrimSpace(string(data)))
}

func TestParseBootConfigExactMounts(t *testing.T) {
	dir := t.TempDir()
	cmdline := filepath.Join(dir, "cmdline")
	content := "matchlock.dns=1.1.1.1 matchlock.workspace=/workspace matchlock.exact.mounts=/opt/project,/home/u/wt,/root/.tamandua/worktrees/x"
	require.NoError(t, os.WriteFile(cmdline, []byte(content), 0644))

	cfg, err := parseBootConfig(cmdline)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, []string{"/opt/project", "/home/u/wt", "/root/.tamandua/worktrees/x"}, cfg.ExactMounts)
}

func TestParseBootConfigExactMountsRejectsUnsafePath(t *testing.T) {
	dir := t.TempDir()
	cmdline := filepath.Join(dir, "cmdline")
	content := "matchlock.dns=1.1.1.1 matchlock.exact.mounts=/opt/../etc,/opt/project"
	require.NoError(t, os.WriteFile(cmdline, []byte(content), 0644))

	cfg, err := parseBootConfig(cmdline)
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.ErrorIs(t, err, ErrInvalidExactMount)
}

func TestValidExactMountChar(t *testing.T) {
	assert.True(t, validExactMountChar("/opt/project"))
	assert.True(t, validExactMountChar("/home/u/.tamandua/worktrees/x"))
	assert.True(t, validExactMountChar("/workspace/runs/1/progress.txt"))

	assert.False(t, validExactMountChar("/opt/../etc"))
	assert.False(t, validExactMountChar("/opt/project;rm -rf /"))
	assert.False(t, validExactMountChar("/opt/project \"x\""))
	assert.False(t, validExactMountChar("relative"))
}

func TestEnsureExactMountDirCreatesMissingParents(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "opt", "project")
	err := ensureExactMountDir(target)
	require.NoError(t, err)

	fi, err := os.Stat(target)
	require.NoError(t, err)
	assert.True(t, fi.IsDir())
}

func TestEnsureExactMountDirRefusesSymlinkComponent(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.MkdirAll(outside, 0755))
	// Create a symlinked component in an existing path.
	dir := filepath.Join(base, "opt")
	require.NoError(t, os.MkdirAll(dir, 0755))
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "link")))

	err := ensureExactMountDir(filepath.Join(dir, "link", "project"))
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrExactMountPrep)
}

func TestEnsureExactMountDirRefusesNonEmptyLeaf(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "opt", "project")
	require.NoError(t, os.MkdirAll(target, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(target, "existing.txt"), []byte("x"), 0644))

	err := ensureExactMountDir(target)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrExactMountPrep)
}

func TestEnsureExactMountDirAllowsEmptyLeaf(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "opt", "project")
	require.NoError(t, os.MkdirAll(target, 0755))

	err := ensureExactMountDir(target)
	require.NoError(t, err)
}

func TestEnsureExactMountDirRefusesTrustedGuestRuntime(t *testing.T) {
	// The trusted guest runtime (where guest-init/agent/fused are injected) must
	// never be shadowed by an exact-destination host mount, including its
	// subpaths. This is rejected purely on the path, before touching the fs, so
	// it holds whether or not /opt/matchlock exists in the test environment.
	for _, p := range []string{"/opt/matchlock", "/opt/matchlock/sub", "/opt/matchlock/guest-agent"} {
		err := ensureExactMountDir(p)
		require.Error(t, err, "expected %q to be rejected as the trusted guest runtime", p)
		assert.ErrorIs(t, err, ErrExactMountPrep)
	}
}

func TestEnsureExactMountDirAllowsTrustedRuntimeSiblings(t *testing.T) {
	// /opt/matchlock is reserved but sibling /opt project dirs remain valid.
	base := t.TempDir()
	target := filepath.Join(base, "opt", "project")
	require.NoError(t, os.MkdirAll(target, 0755))

	err := ensureExactMountDir(target)
	require.NoError(t, err)
}

func TestParseBootConfigSwapDevice(t *testing.T) {
	for _, dev := range []string{"vdc", "vdaa"} {
		t.Run(dev, func(t *testing.T) {
			dir := t.TempDir()
			cmdline := filepath.Join(dir, "cmdline")
			content := "matchlock.dns=1.1.1.1 matchlock.swap=" + dev
			require.NoError(t, os.WriteFile(cmdline, []byte(content), 0644))

			cfg, err := parseBootConfig(cmdline)
			require.NoError(t, err)
			require.NotNil(t, cfg)
			assert.Equal(t, dev, cfg.SwapDevice)
		})
	}
}

func TestParseBootConfigSwapDeviceDefaultsOff(t *testing.T) {
	dir := t.TempDir()
	cmdline := filepath.Join(dir, "cmdline")
	require.NoError(t, os.WriteFile(cmdline, []byte("matchlock.dns=1.1.1.1"), 0644))

	cfg, err := parseBootConfig(cmdline)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Empty(t, cfg.SwapDevice)
}

func TestParseBootConfigRejectsInvalidSwapDevice(t *testing.T) {
	// "vdC" (uppercase), "../etc" (path traversal), "vdc,foo" (no comma
	// allowed), "" (empty) and a non-vd name must all be rejected before the
	// device ever reaches swapon(2).
	for _, tc := range []string{"vdC", "../etc", "vdc,foo", "", "sda", "vd/../etc"} {
		t.Run("swap="+tc, func(t *testing.T) {
			dir := t.TempDir()
			cmdline := filepath.Join(dir, "cmdline")
			content := "matchlock.dns=1.1.1.1 matchlock.swap=" + tc
			require.NoError(t, os.WriteFile(cmdline, []byte(content), 0644))

			cfg, err := parseBootConfig(cmdline)
			require.Error(t, err)
			assert.Nil(t, cfg)
			assert.ErrorIs(t, err, ErrInvalidSwap)
		})
	}
}

func TestIsBlockDevice(t *testing.T) {
	assert.True(t, isBlockDevice(fakeFileInfo{mode: os.ModeDevice}))
	// os.ModeDevice alone matches character devices too; the char bit must be
	// excluded explicitly.
	assert.False(t, isBlockDevice(fakeFileInfo{mode: os.ModeDevice | os.ModeCharDevice}))
	assert.False(t, isBlockDevice(fakeFileInfo{mode: 0}))
	assert.False(t, isBlockDevice(fakeFileInfo{mode: os.ModeDir}))
}

func TestValidateSwapDeviceRejectsMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "does-not-exist")
	err := validateSwapDevice(path)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidSwap)
}

func TestValidateSwapDeviceRejectsRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "regular")
	require.NoError(t, os.WriteFile(path, []byte("not swap"), 0600))

	err := validateSwapDevice(path)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidSwap)
}

func TestValidateSwapDeviceRejectsCharacterDevice(t *testing.T) {
	if _, err := os.Stat("/dev/null"); err != nil {
		t.Skipf("/dev/null unavailable: %v", err)
	}
	err := validateSwapDevice("/dev/null")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidSwap)
}

func TestEnableSwapRejectsMissingDeviceBeforeSyscall(t *testing.T) {
	if _, err := os.Stat("/dev/vdzz"); err == nil {
		t.Skip("/dev/vdzz unexpectedly exists")
	}
	err := enableSwap("vdzz")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidSwap)
}

func TestSwapDeviceModeIsRootOnly(t *testing.T) {
	// A block device is DAC-governed, so the swap node must be readable only by
	// root; 0640/0660 would leave it reachable by the group (e.g. disk) and
	// anything the workload can chgrp to.
	assert.Equal(t, os.FileMode(0o600), swapDeviceMode)
}

func TestRestrictDeviceNodeAppliesOwnerAndMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "swapnode")
	require.NoError(t, os.WriteFile(path, []byte("swap"), 0o666))

	uid := os.Geteuid()
	gid := os.Getegid()
	require.NoError(t, restrictDeviceNode(path, uid, gid, swapDeviceMode))

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	st, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	assert.Equal(t, uint32(uid), st.Uid)
	assert.Equal(t, uint32(gid), st.Gid)
}

func TestRestrictSwapDeviceRestrictsToRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("chown to root requires privilege; covered structurally by TestSwapDeviceModeIsRootOnly")
	}
	path := filepath.Join(t.TempDir(), "swapnode")
	require.NoError(t, os.WriteFile(path, []byte("swap"), 0o666))
	require.NoError(t, os.Chown(path, 1234, 1234))

	require.NoError(t, restrictSwapDevice(path))

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	st, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	assert.Equal(t, uint32(0), st.Uid)
	assert.Equal(t, uint32(0), st.Gid)
}

func TestRestrictSwapDeviceWrapsError(t *testing.T) {
	err := restrictSwapDevice(filepath.Join(t.TempDir(), "missing"))
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrEnableSwap)
}

// fakeFileInfo lets the block-device predicate be exercised for modes that are
// impractical to create in a test (a real block device node).
type fakeFileInfo struct {
	mode os.FileMode
}

func (f fakeFileInfo) Name() string       { return "fake" }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() os.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return nil }

func TestParseBootConfigLogPaths(t *testing.T) {
	tests := []struct {
		name    string
		cmdline string
		want    string
	}{
		{name: "absent keeps the guest default", cmdline: "matchlock.dns=9.9.9.9", want: ""},
		{name: "empty is the default", cmdline: "matchlock.dns=9.9.9.9 matchlock.log_paths=", want: string(observe.PathModePrefix)},
		{name: "full", cmdline: "matchlock.dns=9.9.9.9 matchlock.log_paths=full", want: string(observe.PathModeFull)},
		{name: "hash", cmdline: "matchlock.dns=9.9.9.9 matchlock.log_paths=hash", want: string(observe.PathModeHash)},
		{name: "invalid falls back to prefix", cmdline: "matchlock.dns=9.9.9.9 matchlock.log_paths=bogus", want: string(observe.PathModePrefix)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cmdline := filepath.Join(dir, "cmdline")
			require.NoError(t, os.WriteFile(cmdline, []byte(tt.cmdline), 0644))

			cfg, err := parseBootConfig(cmdline)
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.LogPaths)
		})
	}
}

func TestExportLogPaths(t *testing.T) {
	t.Run("sets the documented environment variable", func(t *testing.T) {
		t.Setenv(observe.LogPathsEnvVar, "")
		exportLogPaths(string(observe.PathModeHash))
		assert.Equal(t, string(observe.PathModeHash), os.Getenv(observe.LogPathsEnvVar))
	})

	t.Run("empty leaves the guest default untouched", func(t *testing.T) {
		t.Setenv(observe.LogPathsEnvVar, "")
		exportLogPaths("")
		assert.Empty(t, os.Getenv(observe.LogPathsEnvVar))
	})
}
