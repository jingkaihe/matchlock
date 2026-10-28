package darwin

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/jingkaihe/matchlock/internal/observe"
	"github.com/jingkaihe/matchlock/pkg/vm"
)

// TestBuildKernelArgsAnnounceLogPathsMode pins the guest announcement on every
// darwin network mode. The field is purely additive and only appears for a
// non-default mode, so an unconfigured command line stays byte-identical.
func TestBuildKernelArgsAnnounceLogPathsMode(t *testing.T) {
	modes := []struct {
		name   string
		config *vm.VMConfig
	}{
		{name: "no network", config: &vm.VMConfig{ID: "vm-1", DNSServers: []string{"1.1.1.1"}, NoNetwork: true, CPUs: 1}},
		{name: "interception", config: &vm.VMConfig{ID: "vm-2", DNSServers: []string{"1.1.1.1"}, CPUs: 1, UseInterception: true, GuestIP: "192.168.100.2", GatewayIP: "192.168.100.1"}},
		{name: "nat", config: &vm.VMConfig{ID: "vm-3", DNSServers: []string{"1.1.1.1"}, CPUs: 1}},
	}

	for _, tt := range modes {
		t.Run(tt.name+" full", func(t *testing.T) {
			tt.config.LogPaths = observe.PathModeFull
			assert.Contains(t, NewDarwinBackend().buildKernelArgs(tt.config), observe.LogPathsKernelArg+"full")
		})
		t.Run(tt.name+" hash", func(t *testing.T) {
			tt.config.LogPaths = observe.PathModeHash
			assert.Contains(t, NewDarwinBackend().buildKernelArgs(tt.config), observe.LogPathsKernelArg+"hash")
		})
		t.Run(tt.name+" default omitted", func(t *testing.T) {
			tt.config.LogPaths = ""
			assert.NotContains(t, NewDarwinBackend().buildKernelArgs(tt.config), observe.LogPathsKernelArg)
		})
	}
}
