//go:build linux

package qemu

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/pkg/vm"
)

func TestBootArgsAnnounceLogPathsMode(t *testing.T) {
	for _, mode := range []observe.PathMode{observe.PathModeFull, observe.PathModeHash} {
		m := &Machine{config: &vm.VMConfig{
			ID: "vm-log-paths", DNSServers: []string{"1.1.1.1"}, NoNetwork: true,
			CPUs: 1, MTU: 1500, LogPaths: mode,
		}}
		assert.Contains(t, m.bootArgs(), observe.LogPathsKernelArg+string(mode))
	}
}

func TestBootArgsOmitDefaultLogPathsMode(t *testing.T) {
	for _, mode := range []observe.PathMode{"", observe.PathModePrefix, observe.PathMode("bogus")} {
		m := &Machine{config: &vm.VMConfig{
			ID: "vm-log-paths", DNSServers: []string{"1.1.1.1"}, NoNetwork: true,
			CPUs: 1, MTU: 1500, LogPaths: mode,
		}}
		assert.NotContains(t, m.bootArgs(), observe.LogPathsKernelArg,
			"default/invalid mode must leave the command line byte-identical, mode=%q", mode)
	}
}
