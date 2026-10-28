package sdk

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jingkaihe/matchlock/pkg/api"
)

func newScriptedClient(t *testing.T, handle func(request) response) (*Client, func()) {
	t.Helper()

	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()

	done := make(chan struct{})
	go func() {
		defer close(done)
		scanner := bufio.NewScanner(stdinR)
		for scanner.Scan() {
			var req request
			if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
				continue
			}
			resp := handle(req)
			data, err := json.Marshal(resp)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintln(stdoutW, string(data))
		}
		_ = stdoutW.Close()
	}()

	c := &Client{
		stdin:   stdinW,
		stdout:  bufio.NewReader(stdoutR),
		pending: make(map[uint64]*pendingRequest),
	}

	cleanup := func() {
		_ = stdinW.Close()
		_ = stdoutW.Close()
		<-done
	}
	return c, cleanup
}

func TestCreateReturnsVMIDWhenPostCreatePortForwardFails(t *testing.T) {
	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			return response{
				JSONRPC: "2.0",
				Result:  json.RawMessage(`{"id":"vm-created"}`),
				ID:      &req.ID,
			}
		case "port_forward":
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeVMFailed,
					Message: "bind: address already in use",
				},
				ID: &req.ID,
			}
		default:
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeMethodNotFound,
					Message: "Method not found",
				},
				ID: &req.ID,
			}
		}
	})
	defer cleanup()

	vmID, err := client.Create(CreateOptions{
		Image: "alpine:latest",
		PortForwards: []api.PortForward{
			{LocalPort: 18080, RemotePort: 8080},
		},
	})

	require.Error(t, err)
	assert.Equal(t, "vm-created", vmID)
	assert.Equal(t, "vm-created", client.VMID())

	var rpcErr *RPCError
	require.ErrorAs(t, err, &rpcErr)
	assert.Equal(t, ErrCodeVMFailed, rpcErr.Code)
	assert.Contains(t, rpcErr.Message, "address already in use")
}

func TestLaunchSetsLaunchEntrypoint(t *testing.T) {
	var launchEntrypoint bool

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if v, ok := params["launch_entrypoint"].(bool); ok {
						launchEntrypoint = v
					}
				}
			}
			return response{
				JSONRPC: "2.0",
				Result:  json.RawMessage(`{"id":"vm-launch"}`),
				ID:      &req.ID,
			}
		default:
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeMethodNotFound,
					Message: "Method not found",
				},
				ID: &req.ID,
			}
		}
	})
	defer cleanup()

	vmID, err := client.Launch(New("alpine:latest"))
	require.NoError(t, err)
	assert.Equal(t, "vm-launch", vmID)
	assert.True(t, launchEntrypoint)
}

func TestCreateSendsNetworkMTU(t *testing.T) {
	var capturedMTU float64
	var capturedBlockPrivateIPs bool
	var hasNetworkConfig bool

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if network, ok := params["network"].(map[string]interface{}); ok {
						hasNetworkConfig = true
						if mtu, ok := network["mtu"].(float64); ok {
							capturedMTU = mtu
						}
						if blockPrivate, ok := network["block_private_ips"].(bool); ok {
							capturedBlockPrivateIPs = blockPrivate
						}
					}
				}
			}
			return response{
				JSONRPC: "2.0",
				Result:  json.RawMessage(`{"id":"vm-mtu"}`),
				ID:      &req.ID,
			}
		default:
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeMethodNotFound,
					Message: "Method not found",
				},
				ID: &req.ID,
			}
		}
	})
	defer cleanup()

	vmID, err := client.Create(CreateOptions{
		Image:      "alpine:latest",
		NetworkMTU: 1200,
	})

	require.NoError(t, err)
	assert.Equal(t, "vm-mtu", vmID)
	assert.True(t, hasNetworkConfig)
	assert.Equal(t, 1200.0, capturedMTU)
	assert.True(t, capturedBlockPrivateIPs)
}

func TestCreateSendsSecretPlaceholder(t *testing.T) {
	var capturedSecrets map[string]interface{}

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if network, ok := params["network"].(map[string]interface{}); ok {
						if secrets, ok := network["secrets"].(map[string]interface{}); ok {
							capturedSecrets = secrets
						}
					}
				}
			}
			return response{
				JSONRPC: "2.0",
				Result:  json.RawMessage(`{"id":"vm-secret-placeholder"}`),
				ID:      &req.ID,
			}
		default:
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeMethodNotFound,
					Message: "Method not found",
				},
				ID: &req.ID,
			}
		}
	})
	defer cleanup()

	vmID, err := client.Create(CreateOptions{
		Image: "alpine:latest",
		Secrets: []Secret{
			{
				Name:        "GH_TOKEN",
				Value:       "gho_real_token",
				Placeholder: "gho_sandbox_placeholder",
				Hosts:       []string{"httpbin.org"},
			},
		},
	})

	require.NoError(t, err)
	assert.Equal(t, "vm-secret-placeholder", vmID)
	require.Contains(t, capturedSecrets, "GH_TOKEN")
	secret := capturedSecrets["GH_TOKEN"].(map[string]interface{})
	assert.Equal(t, "gho_real_token", secret["value"])
	assert.Equal(t, "gho_sandbox_placeholder", secret["placeholder"])
	assert.Equal(t, []interface{}{"httpbin.org"}, secret["hosts"])
}

func TestCreateSendsKernelRef(t *testing.T) {
	var capturedKernel map[string]interface{}

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if kernel, ok := params["kernel"].(map[string]interface{}); ok {
						capturedKernel = kernel
					}
				}
			}
			return response{
				JSONRPC: "2.0",
				Result:  json.RawMessage(`{"id":"vm-kernel"}`),
				ID:      &req.ID,
			}
		default:
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeMethodNotFound,
					Message: "Method not found",
				},
				ID: &req.ID,
			}
		}
	})
	defer cleanup()

	vmID, err := client.Create(CreateOptions{
		Image:     "alpine:latest",
		KernelRef: "file:///tmp/vmlinux",
	})

	require.NoError(t, err)
	assert.Equal(t, "vm-kernel", vmID)
	assert.Equal(t, map[string]interface{}{"ref": "file:///tmp/vmlinux"}, capturedKernel)
}

func TestCreateSendsExactDestinations(t *testing.T) {
	var capturedExact interface{}
	var sawVFS bool

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if vfs, ok := params["vfs"].(map[string]interface{}); ok {
						sawVFS = true
						capturedExact = vfs["exact_destinations"]
					}
				}
			}
			return response{
				JSONRPC: "2.0",
				Result:  json.RawMessage(`{"id":"vm-exact"}`),
				ID:      &req.ID,
			}
		default:
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeMethodNotFound,
					Message: "Method not found",
				},
				ID: &req.ID,
			}
		}
	})
	defer cleanup()

	vmID, err := client.Create(CreateOptions{
		Image:             "alpine:latest",
		ExactDestinations: true,
		Mounts: map[string]MountConfig{
			"/opt/project": {Type: api.MountTypeHostFS, HostPath: "/host/project"},
		},
	})

	require.NoError(t, err)
	assert.Equal(t, "vm-exact", vmID)
	require.True(t, sawVFS, "create must send the vfs section for exact destinations")
	assert.Equal(t, true, capturedExact, "exact_destinations must be on the wire")
}

func TestCreateOmitsExactDestinationsByDefault(t *testing.T) {
	var sawVFS bool
	var exact interface{}

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if vfs, ok := params["vfs"].(map[string]interface{}); ok {
						sawVFS = true
						exact = vfs["exact_destinations"]
					}
				}
			}
			return response{
				JSONRPC: "2.0",
				Result:  json.RawMessage(`{"id":"vm-legacy"}`),
				ID:      &req.ID,
			}
		default:
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeMethodNotFound,
					Message: "Method not found",
				},
				ID: &req.ID,
			}
		}
	})
	defer cleanup()

	vmID, err := client.Create(CreateOptions{
		Image:     "alpine:latest",
		Workspace: "/workspace",
		Mounts: map[string]MountConfig{
			"/workspace/data": {Type: api.MountTypeHostFS, HostPath: "/host/data"},
		},
	})

	require.NoError(t, err)
	assert.Equal(t, "vm-legacy", vmID)
	require.True(t, sawVFS)
	assert.Nil(t, exact, "exact_destinations must stay off the wire by default")
}

func TestCreateSendsMountOwner(t *testing.T) {
	var capturedMount map[string]interface{}

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if vfs, ok := params["vfs"].(map[string]interface{}); ok {
						if mounts, ok := vfs["mounts"].(map[string]interface{}); ok {
							if mount, ok := mounts["/workspace/data"].(map[string]interface{}); ok {
								capturedMount = mount
							}
						}
					}
				}
			}
			return response{
				JSONRPC: "2.0",
				Result:  json.RawMessage(`{"id":"vm-mount-owner"}`),
				ID:      &req.ID,
			}
		default:
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeMethodNotFound,
					Message: "Method not found",
				},
				ID: &req.ID,
			}
		}
	})
	defer cleanup()

	uid := uint32(1000)
	gid := uint32(2000)
	vmID, err := client.Create(CreateOptions{
		Image:     "alpine:latest",
		Workspace: "/workspace",
		Mounts: map[string]MountConfig{
			"/workspace/data": {
				Type:     api.MountTypeHostFS,
				HostPath: "/host/data",
				OwnerUID: &uid,
				OwnerGID: &gid,
			},
		},
	})

	require.NoError(t, err)
	assert.Equal(t, "vm-mount-owner", vmID)
	assert.Equal(t, "host_fs", capturedMount["type"])
	assert.Equal(t, "/host/data", capturedMount["host_path"])
	assert.Equal(t, float64(1000), capturedMount["owner_uid"])
	assert.Equal(t, float64(2000), capturedMount["owner_gid"])
}

func TestCreateSendsAddHosts(t *testing.T) {
	var capturedAddHosts []map[string]interface{}

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if network, ok := params["network"].(map[string]interface{}); ok {
						if addHosts, ok := network["add_hosts"].([]interface{}); ok {
							capturedAddHosts = make([]map[string]interface{}, 0, len(addHosts))
							for _, item := range addHosts {
								if hostMap, ok := item.(map[string]interface{}); ok {
									capturedAddHosts = append(capturedAddHosts, hostMap)
								}
							}
						}
					}
				}
			}
			return response{
				JSONRPC: "2.0",
				Result:  json.RawMessage(`{"id":"vm-add-hosts"}`),
				ID:      &req.ID,
			}
		default:
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeMethodNotFound,
					Message: "Method not found",
				},
				ID: &req.ID,
			}
		}
	})
	defer cleanup()

	vmID, err := client.Create(CreateOptions{
		Image: "alpine:latest",
		AddHosts: []api.HostIPMapping{
			{Host: "api.internal", IP: "10.0.0.10"},
			{Host: "db.internal", IP: "10.0.0.11"},
		},
	})

	require.NoError(t, err)
	assert.Equal(t, "vm-add-hosts", vmID)
	require.Len(t, capturedAddHosts, 2)
	assert.Equal(t, "api.internal", capturedAddHosts[0]["host"])
	assert.Equal(t, "10.0.0.10", capturedAddHosts[0]["ip"])
	assert.Equal(t, "db.internal", capturedAddHosts[1]["host"])
	assert.Equal(t, "10.0.0.11", capturedAddHosts[1]["ip"])
}

func TestCreateNetworkDefaultsBlockPrivateIPsWhenAllowHostsSet(t *testing.T) {
	var capturedBlockPrivateIPs bool
	var hasNetworkConfig bool

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if network, ok := params["network"].(map[string]interface{}); ok {
						hasNetworkConfig = true
						if blockPrivate, ok := network["block_private_ips"].(bool); ok {
							capturedBlockPrivateIPs = blockPrivate
						}
					}
				}
			}
			return response{
				JSONRPC: "2.0",
				Result:  json.RawMessage(`{"id":"vm-hosts"}`),
				ID:      &req.ID,
			}
		default:
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeMethodNotFound,
					Message: "Method not found",
				},
				ID: &req.ID,
			}
		}
	})
	defer cleanup()

	vmID, err := client.Create(CreateOptions{
		Image:        "alpine:latest",
		AllowedHosts: []string{"api.openai.com"},
	})

	require.NoError(t, err)
	assert.Equal(t, "vm-hosts", vmID)
	assert.True(t, hasNetworkConfig)
	assert.True(t, capturedBlockPrivateIPs)
}

func TestCreateRespectsExplicitDisableBlockPrivateIPs(t *testing.T) {
	var capturedBlockPrivateIPs bool
	var hasNetworkConfig bool

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if network, ok := params["network"].(map[string]interface{}); ok {
						hasNetworkConfig = true
						if blockPrivate, ok := network["block_private_ips"].(bool); ok {
							capturedBlockPrivateIPs = blockPrivate
						}
					}
				}
			}
			return response{
				JSONRPC: "2.0",
				Result:  json.RawMessage(`{"id":"vm-private-off"}`),
				ID:      &req.ID,
			}
		default:
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeMethodNotFound,
					Message: "Method not found",
				},
				ID: &req.ID,
			}
		}
	})
	defer cleanup()

	vmID, err := client.Create(CreateOptions{
		Image:              "alpine:latest",
		NetworkMTU:         1200,
		BlockPrivateIPs:    false,
		BlockPrivateIPsSet: true,
	})

	require.NoError(t, err)
	assert.Equal(t, "vm-private-off", vmID)
	assert.True(t, hasNetworkConfig)
	assert.False(t, capturedBlockPrivateIPs)
}

func TestCreateOmitsNetworkWhenNoNetworkOverrides(t *testing.T) {
	var hasNetworkConfig bool

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					_, hasNetworkConfig = params["network"].(map[string]interface{})
				}
			}
			return response{
				JSONRPC: "2.0",
				Result:  json.RawMessage(`{"id":"vm-default-net"}`),
				ID:      &req.ID,
			}
		default:
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeMethodNotFound,
					Message: "Method not found",
				},
				ID: &req.ID,
			}
		}
	})
	defer cleanup()

	vmID, err := client.Create(CreateOptions{
		Image: "alpine:latest",
	})

	require.NoError(t, err)
	assert.Equal(t, "vm-default-net", vmID)
	assert.False(t, hasNetworkConfig)
}

func TestCreateRejectsNegativeNetworkMTU(t *testing.T) {
	client := &Client{}
	vmID, err := client.Create(CreateOptions{
		Image:      "alpine:latest",
		NetworkMTU: -1,
	})
	require.ErrorIs(t, err, ErrInvalidNetworkMTU)
	assert.Empty(t, vmID)
}

func TestCreateRejectsInvalidCPUCount(t *testing.T) {
	client := &Client{}
	vmID, err := client.Create(CreateOptions{
		Image: "alpine:latest",
		CPUs:  -0.5,
	})
	require.ErrorIs(t, err, ErrInvalidCPUCount)
	assert.Empty(t, vmID)
}

func TestCreateRejectsNonFiniteCPUCount(t *testing.T) {
	tests := []struct {
		name string
		cpus float64
	}{
		{name: "NaN", cpus: math.NaN()},
		{name: "PositiveInf", cpus: math.Inf(1)},
		{name: "NegativeInf", cpus: math.Inf(-1)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &Client{}
			vmID, err := client.Create(CreateOptions{
				Image: "alpine:latest",
				CPUs:  tc.cpus,
			})
			require.ErrorIs(t, err, ErrInvalidCPUCount)
			assert.Empty(t, vmID)
		})
	}
}

func TestCreateRejectsCPUCountAboveHost(t *testing.T) {
	client := &Client{}
	vmID, err := client.Create(CreateOptions{
		Image: "alpine:latest",
		CPUs:  float64(runtime.NumCPU()) + 0.1,
	})
	require.ErrorIs(t, err, ErrInvalidCPUCount)
	assert.Empty(t, vmID)
}

func TestCreateSendsFractionalCPUs(t *testing.T) {
	var capturedCPUs float64

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if resources, ok := params["resources"].(map[string]interface{}); ok {
						if cpus, ok := resources["cpus"].(float64); ok {
							capturedCPUs = cpus
						}
					}
				}
			}
			return response{JSONRPC: "2.0", Result: json.RawMessage(`{"id":"vm-cpu"}`), ID: &req.ID}
		default:
			return response{JSONRPC: "2.0", Error: &rpcError{Code: ErrCodeMethodNotFound, Message: "Method not found"}, ID: &req.ID}
		}
	})
	defer cleanup()

	vmID, err := client.Create(CreateOptions{Image: "alpine:latest", CPUs: 0.5})
	require.NoError(t, err)
	assert.Equal(t, "vm-cpu", vmID)
	assert.Equal(t, 0.5, capturedCPUs)
}

func TestCreateSendsSwapMB(t *testing.T) {
	var capturedSwapMB float64
	var capturedResources map[string]interface{}

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if resources, ok := params["resources"].(map[string]interface{}); ok {
						capturedResources = resources
						if swapMB, ok := resources["swap_mb"].(float64); ok {
							capturedSwapMB = swapMB
						}
					}
				}
			}
			return response{JSONRPC: "2.0", Result: json.RawMessage(`{"id":"vm-swap"}`), ID: &req.ID}
		default:
			return response{JSONRPC: "2.0", Error: &rpcError{Code: ErrCodeMethodNotFound, Message: "Method not found"}, ID: &req.ID}
		}
	})
	defer cleanup()

	vmID, err := client.Create(CreateOptions{Image: "alpine:latest", SwapMB: 512})
	require.NoError(t, err)
	assert.Equal(t, "vm-swap", vmID)
	require.NotNil(t, capturedResources)
	assert.Equal(t, 512.0, capturedSwapMB)
}

func TestCreateSendsSwapMBOffByDefault(t *testing.T) {
	var capturedResources map[string]interface{}

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if resources, ok := params["resources"].(map[string]interface{}); ok {
						capturedResources = resources
					}
				}
			}
			return response{JSONRPC: "2.0", Result: json.RawMessage(`{"id":"vm-noswap"}`), ID: &req.ID}
		default:
			return response{JSONRPC: "2.0", Error: &rpcError{Code: ErrCodeMethodNotFound, Message: "Method not found"}, ID: &req.ID}
		}
	})
	defer cleanup()

	vmID, err := client.Create(CreateOptions{Image: "alpine:latest"})
	require.NoError(t, err)
	assert.Equal(t, "vm-noswap", vmID)
	require.NotNil(t, capturedResources)
	// The key is always present so the RPC side sees an explicit 0 (off).
	require.Contains(t, capturedResources, "swap_mb")
	assert.Equal(t, 0.0, capturedResources["swap_mb"])
}

func TestCreateSendsNoNetwork(t *testing.T) {
	var capturedNetwork map[string]interface{}

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if network, ok := params["network"].(map[string]interface{}); ok {
						capturedNetwork = network
					}
				}
			}
			return response{
				JSONRPC: "2.0",
				Result:  json.RawMessage(`{"id":"vm-no-network"}`),
				ID:      &req.ID,
			}
		default:
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeMethodNotFound,
					Message: "Method not found",
				},
				ID: &req.ID,
			}
		}
	})
	defer cleanup()

	vmID, err := client.Create(CreateOptions{
		Image:     "alpine:latest",
		NoNetwork: true,
	})

	require.NoError(t, err)
	assert.Equal(t, "vm-no-network", vmID)
	require.NotNil(t, capturedNetwork)
	assert.Equal(t, true, capturedNetwork["no_network"])
	_, hasBlockPrivate := capturedNetwork["block_private_ips"]
	assert.False(t, hasBlockPrivate)
}

func TestCreateSendsForceInterception(t *testing.T) {
	var capturedNetwork map[string]interface{}

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if network, ok := params["network"].(map[string]interface{}); ok {
						capturedNetwork = network
					}
				}
			}
			return response{
				JSONRPC: "2.0",
				Result:  json.RawMessage(`{"id":"vm-intercept"}`),
				ID:      &req.ID,
			}
		default:
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeMethodNotFound,
					Message: "Method not found",
				},
				ID: &req.ID,
			}
		}
	})
	defer cleanup()

	vmID, err := client.Create(CreateOptions{
		Image:             "alpine:latest",
		ForceInterception: true,
	})

	require.NoError(t, err)
	assert.Equal(t, "vm-intercept", vmID)
	require.NotNil(t, capturedNetwork)
	assert.Equal(t, true, capturedNetwork["intercept"])
	assert.Equal(t, true, capturedNetwork["block_private_ips"])
}

func TestCreateSendsNetworkInterceptionRules(t *testing.T) {
	var capturedNetwork map[string]interface{}

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if network, ok := params["network"].(map[string]interface{}); ok {
						capturedNetwork = network
					}
				}
			}
			return response{
				JSONRPC: "2.0",
				Result:  json.RawMessage(`{"id":"vm-intercept-rules"}`),
				ID:      &req.ID,
			}
		default:
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeMethodNotFound,
					Message: "Method not found",
				},
				ID: &req.ID,
			}
		}
	})
	defer cleanup()

	vmID, err := client.Create(CreateOptions{
		Image: "alpine:latest",
		NetworkInterception: &NetworkInterceptionConfig{
			Rules: []NetworkHookRule{
				{
					Phase:                 NetworkHookPhaseAfter,
					Action:                NetworkHookActionMutate,
					Hosts:                 []string{"api.openai.com"},
					SetResponseHeaders:    map[string]string{"X-Test": "ok"},
					BodyReplacements:      []NetworkBodyTransform{{Find: "foo", Replace: "bar"}},
					DeleteResponseHeaders: []string{"Server"},
				},
			},
		},
	})

	require.NoError(t, err)
	assert.Equal(t, "vm-intercept-rules", vmID)
	require.NotNil(t, capturedNetwork)
	assert.Equal(t, true, capturedNetwork["intercept"])
	interception, ok := capturedNetwork["interception"].(map[string]interface{})
	require.True(t, ok)
	rules, ok := interception["rules"].([]interface{})
	require.True(t, ok)
	require.Len(t, rules, 1)
}

func TestCreateSendsNetworkInterceptionCallbackRule(t *testing.T) {
	var capturedNetwork map[string]interface{}

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if network, ok := params["network"].(map[string]interface{}); ok {
						capturedNetwork = network
					}
				}
			}
			return response{
				JSONRPC: "2.0",
				Result:  json.RawMessage(`{"id":"vm-intercept-callback"}`),
				ID:      &req.ID,
			}
		default:
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeMethodNotFound,
					Message: "Method not found",
				},
				ID: &req.ID,
			}
		}
	})
	defer cleanup()

	vmID, err := client.Create(CreateOptions{
		Image: "alpine:latest",
		NetworkInterception: &NetworkInterceptionConfig{
			Rules: []NetworkHookRule{
				{
					Name:      "callback-after",
					Phase:     NetworkHookPhaseAfter,
					Hosts:     []string{"api.openai.com"},
					Path:      "/v1/*",
					Hook:      func(ctx context.Context, req NetworkHookRequest) (*NetworkHookResult, error) { return nil, nil },
					TimeoutMS: 1500,
				},
			},
		},
	})

	require.NoError(t, err)
	assert.Equal(t, "vm-intercept-callback", vmID)
	require.NotNil(t, capturedNetwork)
	assert.Equal(t, true, capturedNetwork["intercept"])

	interception, ok := capturedNetwork["interception"].(map[string]interface{})
	require.True(t, ok)
	callbackSocket, ok := interception["callback_socket"].(string)
	require.True(t, ok)
	assert.NotEmpty(t, strings.TrimSpace(callbackSocket))

	rules, ok := interception["rules"].([]interface{})
	require.True(t, ok)
	require.Len(t, rules, 1)
	rule, ok := rules[0].(map[string]interface{})
	require.True(t, ok)
	callbackID, ok := rule["callback_id"].(string)
	require.True(t, ok)
	assert.NotEmpty(t, strings.TrimSpace(callbackID))
}

func TestCreateRejectsNetworkCallbackWithActionBlock(t *testing.T) {
	client := &Client{}
	vmID, err := client.Create(CreateOptions{
		Image: "alpine:latest",
		NetworkInterception: &NetworkInterceptionConfig{
			Rules: []NetworkHookRule{
				{
					Name:   "bad-callback",
					Phase:  NetworkHookPhaseAfter,
					Action: NetworkHookActionBlock,
					Hook:   func(ctx context.Context, req NetworkHookRequest) (*NetworkHookResult, error) { return nil, nil },
				},
			},
		},
	})
	require.ErrorIs(t, err, ErrInvalidNetworkHook)
	assert.Empty(t, vmID)
}

func TestCreateRejectsNoNetworkWithAllowedHosts(t *testing.T) {
	client := &Client{}
	vmID, err := client.Create(CreateOptions{
		Image:        "alpine:latest",
		NoNetwork:    true,
		AllowedHosts: []string{"api.openai.com"},
	})
	require.ErrorIs(t, err, ErrNoNetworkConflict)
	assert.Empty(t, vmID)
}

func TestCreateRejectsNoNetworkWithForceInterception(t *testing.T) {
	client := &Client{}
	vmID, err := client.Create(CreateOptions{
		Image:             "alpine:latest",
		NoNetwork:         true,
		ForceInterception: true,
	})
	require.ErrorIs(t, err, ErrNoNetworkConflict)
	assert.Empty(t, vmID)
}

func TestCreateRejectsNoNetworkWithNetworkInterceptionRules(t *testing.T) {
	client := &Client{}
	vmID, err := client.Create(CreateOptions{
		Image:     "alpine:latest",
		NoNetwork: true,
		NetworkInterception: &NetworkInterceptionConfig{
			Rules: []NetworkHookRule{
				{
					Phase:  NetworkHookPhaseBefore,
					Action: NetworkHookActionBlock,
				},
			},
		},
	})
	require.ErrorIs(t, err, ErrNoNetworkConflict)
	assert.Empty(t, vmID)
}

func TestCreateRejectsInvalidAddHost(t *testing.T) {
	client := &Client{}
	vmID, err := client.Create(CreateOptions{
		Image: "alpine:latest",
		AddHosts: []api.HostIPMapping{
			{Host: "bad host", IP: "10.0.0.10"},
		},
	})
	require.ErrorIs(t, err, ErrInvalidAddHost)
	assert.Empty(t, vmID)
}

func TestWithAllowPrivateRecordsEntries(t *testing.T) {
	builder := New("alpine:latest").
		WithAllowPrivate("192.168.107.74:8888").
		WithAllowPrivate("ai.internal", "10.0.0.0/8")

	opts := builder.Options()
	assert.Equal(t, []string{
		"192.168.107.74:8888",
		"ai.internal",
		"10.0.0.0/8",
	}, opts.AllowPrivate)
	// WithAllowPrivate is an exception list on top of the private block; it is
	// NOT the same as AllowPrivateIPs (which disables block_private_ips).
	assert.False(t, opts.BlockPrivateIPsSet)
	assert.False(t, opts.BlockPrivateIPs)
}

func TestWithAllowPrivateReplacesNothingWhenCalledWithoutEntries(t *testing.T) {
	builder := New("alpine:latest").WithAllowPrivate()
	assert.Empty(t, builder.Options().AllowPrivate)
}

func TestCreateSendsAllowPrivate(t *testing.T) {
	var capturedNetwork map[string]interface{}

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if network, ok := params["network"].(map[string]interface{}); ok {
						capturedNetwork = network
					}
				}
			}
			return response{
				JSONRPC: "2.0",
				Result:  json.RawMessage(`{"id":"vm-allow-private"}`),
				ID:      &req.ID,
			}
		default:
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeMethodNotFound,
					Message: "Method not found",
				},
				ID: &req.ID,
			}
		}
	})
	defer cleanup()

	vmID, err := client.Create(New("alpine:latest").
		WithBlockPrivateIPs(true).
		WithAllowPrivate("192.168.107.74:8888", "ai.internal", "[200::1]:8888").
		Options())

	require.NoError(t, err)
	assert.Equal(t, "vm-allow-private", vmID)
	require.NotNil(t, capturedNetwork)
	assert.Equal(t, []interface{}{"192.168.107.74:8888", "ai.internal", "[200::1]:8888"}, capturedNetwork["allow_private"])
	assert.Equal(t, true, capturedNetwork["block_private_ips"])
}

func TestCreateSendsAllowPrivateWithoutOtherNetworkConfig(t *testing.T) {
	var hasNetworkConfig bool
	var capturedAllowPrivate []interface{}

	client, cleanup := newScriptedClient(t, func(req request) response {
		switch req.Method {
		case "create":
			if req.Params != nil {
				if params, ok := req.Params.(map[string]interface{}); ok {
					if network, ok := params["network"].(map[string]interface{}); ok {
						hasNetworkConfig = true
						capturedAllowPrivate, _ = network["allow_private"].([]interface{})
					}
				}
			}
			return response{
				JSONRPC: "2.0",
				Result:  json.RawMessage(`{"id":"vm-allow-private-only"}`),
				ID:      &req.ID,
			}
		default:
			return response{
				JSONRPC: "2.0",
				Error: &rpcError{
					Code:    ErrCodeMethodNotFound,
					Message: "Method not found",
				},
				ID: &req.ID,
			}
		}
	})
	defer cleanup()

	// Only AllowPrivate is set: includeNetwork must still emit a network block.
	vmID, err := client.Create(CreateOptions{
		Image:        "alpine:latest",
		AllowPrivate: []string{"10.0.0.5"},
	})
	require.NoError(t, err)
	assert.Equal(t, "vm-allow-private-only", vmID)
	require.True(t, hasNetworkConfig)
	assert.Equal(t, []interface{}{"10.0.0.5"}, capturedAllowPrivate)
}

func TestCreateRejectsNoNetworkWithAllowPrivate(t *testing.T) {
	client := &Client{}
	vmID, err := client.Create(CreateOptions{
		Image:        "alpine:latest",
		NoNetwork:    true,
		AllowPrivate: []string{"192.168.1.1"},
	})
	require.ErrorIs(t, err, ErrNoNetworkConflict)
	assert.Empty(t, vmID)
}
