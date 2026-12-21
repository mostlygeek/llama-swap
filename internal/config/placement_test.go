package config

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/hw"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestPlacementConfig_AutoGPUCapacityFromDriver(t *testing.T) {
	oldQuery := placementDriverQuery
	placementDriverQuery = func(context.Context) ([]hw.NvidiaPlacementGPU, error) {
		return []hw.NvidiaPlacementGPU{{UUID: "GPU-11111111-1111-1111-1111-111111111111", TotalMiB: 24576, ReservedMiB: 384}}, nil
	}
	t.Cleanup(func() { placementDriverQuery = oldQuery })

	placement := &PlacementConfig{}
	require.NoError(t, ResolveAutomaticPlacementGPUs(placement))
	require.Equal(t, []PlacementGPU{{UUID: "GPU-11111111-1111-1111-1111-111111111111", CapacityMiB: 24192, CapacityExplicitZero: false, AutoCapacity: true}}, placement.GPUs)
}

func TestPlacementConfig_LoadDetectsGPUsAndOmittedCapacity(t *testing.T) {
	oldQuery := placementDriverQuery
	placementDriverQuery = func(context.Context) ([]hw.NvidiaPlacementGPU, error) {
		return []hw.NvidiaPlacementGPU{
			{UUID: "GPU-11111111-1111-1111-1111-111111111111", TotalMiB: 24576, ReservedMiB: 576},
			{UUID: "GPU-22222222-2222-2222-2222-222222222222", TotalMiB: 12288, ReservedMiB: 288},
		}, nil
	}
	t.Cleanup(func() { placementDriverQuery = oldQuery })

	routing := strings.Replace(placementRouting, "          gpus:\n            - uuid: GPU-11111111-1111-1111-1111-111111111111\n              capacityMiB: 24000\n              marginMiB: 1000\n              externalMiB: 1000\n            - uuid: GPU-22222222-2222-2222-2222-222222222222\n              capacityMiB: 12000\n              marginMiB: 500\n              externalMiB: 500\n", "          queueTimeoutSeconds: 120\n", 1)
	cfg, err := LoadConfigFromReader(strings.NewReader(placementModels + routing))
	require.NoError(t, err)
	require.Equal(t, []PlacementGPU{
		{UUID: "GPU-11111111-1111-1111-1111-111111111111", CapacityMiB: 24000, AutoCapacity: true},
		{UUID: "GPU-22222222-2222-2222-2222-222222222222", CapacityMiB: 12000, AutoCapacity: true},
	}, cfg.Routing.Router.Settings.Capacity.Placement.GPUs)
}

func TestPlacementConfig_LoadEmptyGPUsDetectsGPUs(t *testing.T) {
	oldQuery := placementDriverQuery
	placementDriverQuery = func(context.Context) ([]hw.NvidiaPlacementGPU, error) {
		return []hw.NvidiaPlacementGPU{
			{UUID: "GPU-11111111-1111-1111-1111-111111111111", TotalMiB: 24576, ReservedMiB: 576},
			{UUID: "GPU-22222222-2222-2222-2222-222222222222", TotalMiB: 12288, ReservedMiB: 288},
		}, nil
	}
	t.Cleanup(func() { placementDriverQuery = oldQuery })

	routing := strings.Replace(placementRouting, "          gpus:\n            - uuid: GPU-11111111-1111-1111-1111-111111111111\n              capacityMiB: 24000\n              marginMiB: 1000\n              externalMiB: 1000\n            - uuid: GPU-22222222-2222-2222-2222-222222222222\n              capacityMiB: 12000\n              marginMiB: 500\n              externalMiB: 500\n", "          gpus: []\n", 1)
	cfg, err := LoadConfigFromReader(strings.NewReader(placementModels + routing))
	require.NoError(t, err)
	require.Equal(t, []PlacementGPU{
		{UUID: "GPU-11111111-1111-1111-1111-111111111111", CapacityMiB: 24000, AutoCapacity: true},
		{UUID: "GPU-22222222-2222-2222-2222-222222222222", CapacityMiB: 12000, AutoCapacity: true},
	}, cfg.Routing.Router.Settings.Capacity.Placement.GPUs)
}

const placementModels = `models:
  alpha:
    cmd: echo alpha
    proxy: http://localhost:8080
    aliases: [alpha-alias]
    placement:
      singleMiB: 8000
      splitMiB:
        GPU-11111111-1111-1111-1111-111111111111: 9000
        GPU-22222222-2222-2222-2222-222222222222: 5000
      protected: true
  dual:
    cmd: echo dual
    proxy: http://localhost:8081
    ttl: 30
    placement:
      splitMiB:
        GPU-11111111-1111-1111-1111-111111111111: 18000
        GPU-22222222-2222-2222-2222-222222222222: 9000
`

const placementRouting = `globalTTL: 300
routing:
  router:
    use: capacity
    settings:
      capacity:
        placement:
          gpus:
            - uuid: GPU-11111111-1111-1111-1111-111111111111
              capacityMiB: 24000
              marginMiB: 1000
              externalMiB: 1000
            - uuid: GPU-22222222-2222-2222-2222-222222222222
              capacityMiB: 12000
              marginMiB: 500
              externalMiB: 500
`

func TestConfig_PlacementValidAliasHeterogeneousGPUs(t *testing.T) {
	cfg, err := LoadConfigFromReader(strings.NewReader(placementModels + placementRouting))
	require.NoError(t, err)

	require.Equal(t, "capacity", cfg.Routing.Router.Use)
	capacity := cfg.Routing.Router.Settings.Capacity
	require.NotNil(t, capacity)
	require.Nil(t, capacity.Pools)
	require.NotNil(t, capacity.Placement)
	require.Equal(t, "lru", capacity.Placement.EvictionPolicy)
	require.Equal(t, 120, capacity.Placement.QueueTimeoutSeconds)
	require.Equal(t, 5, capacity.Placement.LoadMaxAgeSeconds)
	require.Equal(t, []PlacementGPU{
		{
			UUID:        "GPU-11111111-1111-1111-1111-111111111111",
			CapacityMiB: 24000,
			MarginMiB:   1000,
			ExternalMiB: 1000,
		},
		{
			UUID:        "GPU-22222222-2222-2222-2222-222222222222",
			CapacityMiB: 12000,
			MarginMiB:   500,
			ExternalMiB: 500,
		},
	}, capacity.Placement.GPUs)

	alpha := cfg.Models["alpha"]
	require.NotNil(t, alpha.Placement)
	require.Equal(t, int64(8000), alpha.Placement.SingleMiB)
	require.Equal(t, map[string]int64{
		"GPU-11111111-1111-1111-1111-111111111111": 9000,
		"GPU-22222222-2222-2222-2222-222222222222": 5000,
	}, alpha.Placement.SplitMiB)
	require.True(t, alpha.Placement.Protected)
	require.Equal(t, 300, alpha.UnloadAfter)
	alphaID, found := cfg.RealModelName("alpha-alias")
	require.True(t, found)
	require.Equal(t, "alpha", alphaID)

	dual := cfg.Models["dual"]
	require.NotNil(t, dual.Placement)
	require.Zero(t, dual.Placement.SingleMiB)
	require.Equal(t, 30, dual.UnloadAfter)
}

func TestConfig_PlacementEvictionPolicy(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		want string
		bad  bool
	}{
		{name: "default lru", want: "lru"},
		{name: "demand", text: "          evictionPolicy: demand\n", want: "demand"},
		{name: "invalid", text: "          evictionPolicy: fifo\n", bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := placementModels + strings.Replace(placementRouting, "        placement:\n", "        placement:\n"+tc.text, 1)
			cfg, err := LoadConfigFromReader(strings.NewReader(input))
			if tc.bad {
				require.ErrorContains(t, err, "evictionPolicy")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.Routing.Router.Settings.Capacity.Placement.EvictionPolicy)
		})
	}
}

func TestConfig_PlacementTimeoutDefaultsAndOverrides(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		settings                 string
		queueTimeout, loadMaxAge int
	}{
		{
			name:         "omitted",
			settings:     "",
			queueTimeout: 120,
			loadMaxAge:   5,
		},
		{
			name:         "explicit zero",
			settings:     "          queueTimeoutSeconds: 0\n          loadMaxAgeSeconds: 0\n",
			queueTimeout: 120,
			loadMaxAge:   5,
		},
		{
			name:         "custom",
			settings:     "          queueTimeoutSeconds: 45\n          loadMaxAgeSeconds: 9\n",
			queueTimeout: 45,
			loadMaxAge:   9,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := placementModels + strings.Replace(placementRouting, "        placement:\n", "        placement:\n"+tc.settings, 1)
			cfg, err := LoadConfigFromReader(strings.NewReader(input))
			require.NoError(t, err)
			placement := cfg.Routing.Router.Settings.Capacity.Placement
			require.Equal(t, tc.queueTimeout, placement.QueueTimeoutSeconds)
			require.Equal(t, tc.loadMaxAge, placement.LoadMaxAgeSeconds)
		})
	}
}

func TestConfig_PlacementDualOnly(t *testing.T) {
	const dualOnlyModels = `models:
  dual:
    cmd: echo dual
    proxy: http://localhost:8080
    placement:
      splitMiB:
        GPU-11111111-1111-1111-1111-111111111111: 20000
        GPU-22222222-2222-2222-2222-222222222222: 10000
`
	cfg, err := LoadConfigFromReader(strings.NewReader(dualOnlyModels + placementRouting))
	require.NoError(t, err)
	require.Nil(t, cfg.Routing.Router.Settings.Capacity.Pools)
	placement := cfg.Models["dual"].Placement
	require.NotNil(t, placement)
	require.Zero(t, placement.SingleMiB)
	require.Len(t, placement.SplitMiB, 2)
}

func TestConfig_PlacementInactiveLeavesLegacyConfigUnchanged(t *testing.T) {
	const legacyModels = `models:
  legacy:
    cmd: echo legacy
    proxy: http://localhost:8080
    capacities: {ram: 4}
    evict_cost: 1
`
	inactive := strings.Replace(placementRouting, "use: capacity", "use: group", 1)
	cfg, err := LoadConfigFromReader(strings.NewReader(legacyModels + inactive))
	require.NoError(t, err)
	require.Equal(t, "group", cfg.Routing.Router.Use)
	require.Equal(t, map[string]int64{"ram": 4}, cfg.Models["legacy"].Capacities)
	require.Equal(t, int64(1), cfg.Models["legacy"].EvictCost)
	require.Nil(t, cfg.Models["legacy"].Placement)
}

func TestConfig_PlacementValidation(t *testing.T) {
	const alphaSplitBlock = `      splitMiB:
        GPU-11111111-1111-1111-1111-111111111111: 9000
        GPU-22222222-2222-2222-2222-222222222222: 5000
`
	const dualPlacementBlock = `    placement:
      splitMiB:
        GPU-11111111-1111-1111-1111-111111111111: 18000
        GPU-22222222-2222-2222-2222-222222222222: 9000
`
	const gpusBlock = `          gpus:
            - uuid: GPU-11111111-1111-1111-1111-111111111111
              capacityMiB: 24000
              marginMiB: 1000
              externalMiB: 1000
            - uuid: GPU-22222222-2222-2222-2222-222222222222
              capacityMiB: 12000
              marginMiB: 500
              externalMiB: 500
`
	for _, tc := range []struct {
		name, from, to, want string
	}{
		{
			"unknown capacity placement setting",
			"        placement:\n",
			"        placement:\n          bogus: 1\n",
			"unknown capacity placement setting",
		},
		{
			"unknown GPU placement setting",
			"              capacityMiB: 24000\n",
			"              capacityMiB: 24000\n              bogus: 1\n",
			"unknown GPU placement setting",
		},
		{
			"unknown model placement setting",
			"      singleMiB: 8000\n",
			"      bogus: true\n      singleMiB: 8000\n",
			"unknown model placement setting",
		},
		{
			"fractional capacityMiB",
			"capacityMiB: 24000",
			"capacityMiB: 24000.5",
			"must be an integer",
		},
		{
			"quoted capacityMiB",
			"capacityMiB: 24000",
			"capacityMiB: '24000'",
			"must be an integer",
		},
		{
			"fractional marginMiB",
			"marginMiB: 1000",
			"marginMiB: 1000.5",
			"must be an integer",
		},
		{
			"fractional externalMiB",
			"externalMiB: 1000",
			"externalMiB: 1000.5",
			"must be an integer",
		},
		{
			"fractional singleMiB",
			"singleMiB: 8000",
			"singleMiB: 8000.5",
			"must be an integer",
		},
		{
			"fractional splitMiB",
			"        GPU-11111111-1111-1111-1111-111111111111: 9000\n",
			"        GPU-11111111-1111-1111-1111-111111111111: 9000.5\n",
			"must be an integer",
		},
		{
			"fractional queue timeout",
			"        placement:\n",
			"        placement:\n          queueTimeoutSeconds: 1.5\n",
			"must be an integer",
		},
		{
			"fractional load max age",
			"        placement:\n",
			"        placement:\n          loadMaxAgeSeconds: 1.5\n",
			"must be an integer",
		},
		{
			"overflow capacity bytes",
			"capacityMiB: 24000",
			"capacityMiB: 8796093022208",
			"overflows byte conversion",
		},
		{
			"overflow margin bytes",
			"marginMiB: 1000",
			"marginMiB: 8796093022208",
			"overflows byte conversion",
		},
		{
			"overflow external bytes",
			"externalMiB: 1000",
			"externalMiB: 8796093022208",
			"overflows byte conversion",
		},
		{
			"overflow single bytes",
			"singleMiB: 8000",
			"singleMiB: 8796093022208",
			"overflows byte conversion",
		},
		{
			"overflow split bytes",
			"        GPU-11111111-1111-1111-1111-111111111111: 9000\n",
			"        GPU-11111111-1111-1111-1111-111111111111: 8796093022208\n",
			"overflows byte conversion",
		},
		{
			"overflow queue timeout",
			"        placement:\n",
			"        placement:\n          queueTimeoutSeconds: 9223372037\n",
			"overflows time.Duration",
		},
		{
			"overflow load max age",
			"        placement:\n",
			"        placement:\n          loadMaxAgeSeconds: 9223372037\n",
			"overflows time.Duration",
		},
		{
			"negative queue timeout",
			"        placement:\n",
			"        placement:\n          queueTimeoutSeconds: -1\n",
			"nonnegative integer",
		},
		{
			"negative load max age",
			"        placement:\n",
			"        placement:\n          loadMaxAgeSeconds: -1\n",
			"nonnegative integer",
		},
		{
			"duplicate GPU uuid",
			"            - uuid: GPU-22222222-2222-2222-2222-222222222222\n",
			"            - uuid: GPU-11111111-1111-1111-1111-111111111111\n",
			"duplicate GPU uuid",
		},
		{
			"blank GPU uuid",
			"            - uuid: GPU-11111111-1111-1111-1111-111111111111\n",
			"            - uuid: ' '\n",
			"nonempty string",
		},
		{
			"non-string GPU uuid",
			"            - uuid: GPU-11111111-1111-1111-1111-111111111111\n",
			"            - uuid: 123\n",
			"uuid must be a string",
		},
		{
			"GPU uuid without GPU- prefix",
			"            - uuid: GPU-11111111-1111-1111-1111-111111111111\n",
			"            - uuid: 11111111-1111-1111-1111-111111111111\n",
			"must match format",
		},
		{
			"GPU uuid uppercase hex",
			"            - uuid: GPU-11111111-1111-1111-1111-111111111111\n",
			"            - uuid: GPU-4D3F2A1B-8C7E-4F2A-9B1D-3E5F7A9C1B2D\n",
			"must match format",
		},
		{
			"GPU uuid truncated prefix",
			"            - uuid: GPU-11111111-1111-1111-1111-111111111111\n",
			"            - uuid: GPU-11111111\n",
			"must match format",
		},
		{
			"GPU uuid is an index",
			"            - uuid: GPU-11111111-1111-1111-1111-111111111111\n",
			"            - uuid: '0'\n",
			"must match format",
		},
		{
			"GPU uuid trailing whitespace",
			"            - uuid: GPU-11111111-1111-1111-1111-111111111111\n",
			"            - uuid: 'GPU-11111111-1111-1111-1111-111111111111 '\n",
			"must match format",
		},
		{
			"zero GPU capacity",
			"capacityMiB: 12000",
			"capacityMiB: 0",
			"positive integer",
		},
		{
			"negative GPU margin",
			"marginMiB: 500",
			"marginMiB: -1",
			"nonnegative integer",
		},
		{
			"negative GPU external",
			"externalMiB: 500",
			"externalMiB: -1",
			"nonnegative integer",
		},
		{
			"invalid GPU budget",
			"capacityMiB: 24000",
			"capacityMiB: 2000",
			"invalid budget",
		},
		{
			"negative singleMiB",
			"singleMiB: 8000",
			"singleMiB: -1",
			"nonnegative integer",
		},
		{
			"maxReplicas invalid value",
			"      singleMiB: 8000\n",
			"      maxReplicas: 3\n      singleMiB: 8000\n",
			"must be 0, 1 or 2",
		},
		{
			"maxReplicas negative",
			"      singleMiB: 8000\n",
			"      maxReplicas: -1\n      singleMiB: 8000\n",
			"must be 0, 1 or 2",
		},
		{
			"maxReplicas non-integer",
			"      singleMiB: 8000\n",
			"      maxReplicas: '2'\n      singleMiB: 8000\n",
			"must be an integer",
		},
		{
			"maxReplicas boolean",
			"      singleMiB: 8000\n",
			"      maxReplicas: true\n      singleMiB: 8000\n",
			"must be an integer",
		},
		{
			"maxReplicas two requires singleMiB",
			"      singleMiB: 8000\n",
			"      maxReplicas: 2\n      singleMiB: 0\n",
			"requires a positive singleMiB",
		},
		{
			"maxReplicas two requires two GPU budgets",
			"      singleMiB: 8000\n",
			"      maxReplicas: 2\n      singleMiB: 12000\n",
			"at least 2 GPU budgets",
		},
		{
			"maxContextTokens negative",
			"      singleMiB: 8000\n",
			"      maxContextTokens: -1\n      singleMiB: 8000\n",
			"between 0 and 2147483647",
		},
		{
			"maxContextTokens overflow",
			"      singleMiB: 8000\n",
			"      maxContextTokens: 2147483648\n      singleMiB: 8000\n",
			"between 0 and 2147483647",
		},
		{
			"maxContextTokens non-integer",
			"      singleMiB: 8000\n",
			"      maxContextTokens: '1024'\n      singleMiB: 8000\n",
			"must be an integer",
		},
		{
			"zero split participant",
			"GPU-22222222-2222-2222-2222-222222222222: 5000",
			"GPU-22222222-2222-2222-2222-222222222222: 0",
			"must be a positive integer",
		},
		{
			"split with one participant",
			"        GPU-22222222-2222-2222-2222-222222222222: 5000\n",
			"",
			"at least 2 GPU participants",
		},
		{
			"empty split map",
			alphaSplitBlock,
			"      splitMiB: {}\n",
			"at least 2 GPU participants",
		},
		{
			"duplicate split UUID",
			"        GPU-22222222-2222-2222-2222-222222222222: 5000\n",
			"        GPU-22222222-2222-2222-2222-222222222222: 5000\n        GPU-22222222-2222-2222-2222-222222222222: 5000\n",
			"already defined",
		},
		{
			"split UUID without GPU- prefix",
			"        GPU-11111111-1111-1111-1111-111111111111: 9000\n",
			"        11111111-1111-1111-1111-111111111111: 9000\n",
			"must match format",
		},
		{
			"split UUID uppercase hex",
			"        GPU-11111111-1111-1111-1111-111111111111: 9000\n",
			"        GPU-4D3F2A1B-8C7E-4F2A-9B1D-3E5F7A9C1B2D: 9000\n",
			"must match format",
		},
		{
			"unknown split UUID",
			"        GPU-22222222-2222-2222-2222-222222222222: 5000\n",
			"        GPU-22222222-2222-2222-2222-222222222222: 5000\n        GPU-33333333-3333-3333-3333-333333333333: 5000\n",
			"unknown GPU uuid",
		},
		{
			"no viable single plan",
			dualPlacementBlock,
			"    placement:\n      singleMiB: 23000\n",
			"no viable plan",
		},
		{
			"no viable split plan",
			"GPU-11111111-1111-1111-1111-111111111111: 18000\n",
			"GPU-11111111-1111-1111-1111-111111111111: 23000\n",
			"no viable plan",
		},
		{
			"missing model placement",
			dualPlacementBlock,
			"",
			"placement is required",
		},
		{
			"mixed legacy capacities",
			"    ttl: 30\n",
			"    ttl: 30\n    capacities: {ram: 4}\n",
			"legacy capacities",
		},
		{
			"mixed legacy evict cost",
			"    ttl: 30\n",
			"    ttl: 30\n    evict_cost: 1\n",
			"legacy capacities",
		},
		{
			"pools and placement mutually exclusive",
			"      capacity:\n        placement:\n",
			"      capacity:\n        pools: {ram: 10}\n        placement:\n",
			"mutually exclusive",
		},
		{
			"empty GPUs",
			gpusBlock,
			"          gpus: []\n",
			"healthy NVIDIA driver",
		},
		{
			"missing GPUs",
			gpusBlock,
			"          queueTimeoutSeconds: 10\n",
			"healthy NVIDIA driver",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "empty GPUs" || tc.name == "missing GPUs" {
				oldQuery := placementDriverQuery
				placementDriverQuery = func(context.Context) ([]hw.NvidiaPlacementGPU, error) {
					return nil, fmt.Errorf("simulated NVIDIA driver failure")
				}
				t.Cleanup(func() { placementDriverQuery = oldQuery })
			}
			input := placementModels + placementRouting
			require.Contains(t, input, tc.from)
			input = strings.Replace(input, tc.from, tc.to, 1)
			_, err := LoadConfigFromReader(strings.NewReader(input))
			require.Error(t, err)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

const alphaSplitBlockForTest = `      splitMiB:
        GPU-11111111-1111-1111-1111-111111111111: 9000
        GPU-22222222-2222-2222-2222-222222222222: 5000
`

func TestConfig_PlacementThreeHeterogeneousGPUs(t *testing.T) {
	const threeGPURouting = `routing:
  router:
    use: capacity
    settings:
      capacity:
        placement:
          gpus:
            - uuid: GPU-11111111-1111-1111-1111-111111111111
              capacityMiB: 24000
              marginMiB: 1000
              externalMiB: 1000
            - uuid: GPU-22222222-2222-2222-2222-222222222222
              capacityMiB: 12000
              marginMiB: 500
              externalMiB: 500
            - uuid: GPU-33333333-3333-3333-3333-333333333333
              capacityMiB: 18000
              marginMiB: 500
              externalMiB: 500
`
	const threeGPUModels = `models:
  three-gpu-test:
    cmd: echo test
    proxy: http://localhost:8080
    placement:
      singleMiB: 0
      splitMiB:
        GPU-11111111-1111-1111-1111-111111111111: 9000
        GPU-22222222-2222-2222-2222-222222222222: 6000
        GPU-33333333-3333-3333-3333-333333333333: 3000
      protected: false
`
	cfg, err := LoadConfigFromReader(strings.NewReader(threeGPUModels + threeGPURouting))
	require.NoError(t, err)
	placement := cfg.Models["three-gpu-test"].Placement
	require.NotNil(t, placement)
	require.Equal(t, int64(0), placement.SingleMiB)
	require.Len(t, placement.SplitMiB, 3)
	require.Equal(t, map[string]int64{
		"GPU-11111111-1111-1111-1111-111111111111": 9000,
		"GPU-22222222-2222-2222-2222-222222222222": 6000,
		"GPU-33333333-3333-3333-3333-333333333333": 3000,
	}, placement.SplitMiB)
}

func TestConfig_PlacementMaxReplicas(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings string
		want     int
	}{
		{"omitted", "", 0},
		{"zero", "      maxReplicas: 0\n", 0},
		{"one", "      maxReplicas: 1\n", 1},
		{"two", "      maxReplicas: 2\n", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := strings.Replace(placementModels, "      singleMiB: 8000\n", tc.settings+"      singleMiB: 8000\n", 1) + placementRouting
			cfg, err := LoadConfigFromReader(strings.NewReader(input))
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.Models["alpha"].Placement.MaxReplicas)
		})
	}
}

func TestConfig_PlacementStrictPoliciesRequireTheirOwnFeasiblePlan(t *testing.T) {
	budgets := map[string]int64{
		"GPU-11111111-1111-1111-1111-111111111111": 12000,
		"GPU-22222222-2222-2222-2222-222222222222": 8000,
	}
	force := &ModelPlacement{SingleMiB: 10000, Policy: &ManualPlacementPolicy{
		Mode: "force", GPUs: []string{"GPU-22222222-2222-2222-2222-222222222222"},
	}}
	require.ErrorContains(t, validateModelPlacement("force", force, budgets), "no viable plan")

	split := &ModelPlacement{SingleMiB: 9000,
		SplitMiB: map[string]int64{
			"GPU-11111111-1111-1111-1111-111111111111": 5000,
			"GPU-22222222-2222-2222-2222-222222222222": 9000,
		},
		Policy: &ManualPlacementPolicy{Mode: "split", GPUs: []string{
			"GPU-11111111-1111-1111-1111-111111111111",
			"GPU-22222222-2222-2222-2222-222222222222",
		}},
	}
	require.ErrorContains(t, validateModelPlacement("split", split, budgets), "no viable plan")
}

func TestConfig_PlacementForceRejectsSplitFallback(t *testing.T) {
	budgets := map[string]int64{
		"GPU-11111111-1111-1111-1111-111111111111": 12000,
		"GPU-22222222-2222-2222-2222-222222222222": 8000,
	}
	p := &ModelPlacement{
		SingleMiB: 10000,
		SplitMiB: map[string]int64{
			"GPU-11111111-1111-1111-1111-111111111111": 5000,
			"GPU-22222222-2222-2222-2222-222222222222": 5000,
		},
		Policy: &ManualPlacementPolicy{Mode: "force", GPUs: []string{"GPU-22222222-2222-2222-2222-222222222222"}},
	}
	require.ErrorContains(t, validateModelPlacement("forced", p, budgets), "no viable plan")
}

func TestConfig_PlacementElasticReplicaOptions(t *testing.T) {
	settings := "      maxReplicas: 2\n      replicaMinSavingsSeconds: 4\n      replicaQueueThreshold: 3\n      replicaTTLSeconds: 60\n"
	input := strings.Replace(placementModels, "      singleMiB: 8000\n", settings+"      singleMiB: 8000\n", 1) + placementRouting
	cfg, err := LoadConfigFromReader(strings.NewReader(input))
	require.NoError(t, err)
	p := cfg.Models["alpha"].Placement
	require.Equal(t, 4, p.ReplicaMinSavingsSeconds)
	require.Equal(t, 3, p.ReplicaQueueThreshold)
	require.Equal(t, 60, p.ReplicaTTLSeconds)

	for _, setting := range []string{"replicaMinSavingsSeconds: -1", "replicaQueueThreshold: -1", "replicaTTLSeconds: -1"} {
		bad := strings.Replace(placementModels, "      singleMiB: 8000\n", "      "+setting+"\n      singleMiB: 8000\n", 1) + placementRouting
		_, err := LoadConfigFromReader(strings.NewReader(bad))
		require.Error(t, err, setting)
	}
	withoutOptIn := strings.Replace(placementModels, "      singleMiB: 8000\n", "      replicaQueueThreshold: 2\n      singleMiB: 8000\n", 1) + placementRouting
	_, err = LoadConfigFromReader(strings.NewReader(withoutOptIn))
	require.Error(t, err, "replica controls require maxReplicas: 2")
}

func TestConfig_PlacementMaxReplicasLegacy(t *testing.T) {
	cfg, err := LoadConfigFromReader(strings.NewReader(placementModels + placementRouting))
	require.NoError(t, err)
	require.Zero(t, cfg.Models["alpha"].Placement.MaxReplicas)
	require.Zero(t, cfg.Models["dual"].Placement.MaxReplicas)

	const legacyModels = `models:
  legacy:
    cmd: echo legacy
    proxy: http://localhost:8080
    capacities: {ram: 4}
    evict_cost: 1
`
	inactive := strings.Replace(placementRouting, "use: capacity", "use: group", 1)
	cfg, err = LoadConfigFromReader(strings.NewReader(legacyModels + inactive))
	require.NoError(t, err)
	require.Nil(t, cfg.Models["legacy"].Placement)
}

func TestConfig_PlacementMaxReplicasYAMLRoundTrip(t *testing.T) {
	original := ModelPlacement{SingleMiB: 8000, MaxReplicas: 2}
	encoded, err := yaml.Marshal(original)
	require.NoError(t, err)
	require.Contains(t, string(encoded), "maxReplicas: 2")

	var decoded ModelPlacement
	require.NoError(t, yaml.Unmarshal(encoded, &decoded))
	require.Equal(t, original, decoded)

	encoded, err = yaml.Marshal(ModelPlacement{SingleMiB: 8000})
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "maxReplicas")
}

func TestConfig_PlacementMaxContextTokens(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings string
		want     int
	}{
		{"omitted", "", 0},
		{"zero", "      maxContextTokens: 0\n", 0},
		{"set", "      maxContextTokens: 65536\n", 65536},
		{"maximum", "      maxContextTokens: 2147483647\n", 2147483647},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := strings.Replace(placementModels, "      singleMiB: 8000\n", tc.settings+"      singleMiB: 8000\n", 1) + placementRouting
			cfg, err := LoadConfigFromReader(strings.NewReader(input))
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.Models["alpha"].Placement.MaxContextTokens)
		})
	}
}

func TestConfig_PlacementMaxContextTokensYAMLRoundTrip(t *testing.T) {
	original := ModelPlacement{SingleMiB: 8000, MaxContextTokens: 65536}
	encoded, err := yaml.Marshal(original)
	require.NoError(t, err)
	require.Contains(t, string(encoded), "maxContextTokens: 65536")

	var decoded ModelPlacement
	require.NoError(t, yaml.Unmarshal(encoded, &decoded))
	require.Equal(t, original, decoded)

	encoded, err = yaml.Marshal(ModelPlacement{SingleMiB: 8000})
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "maxContextTokens")
}

func TestConfig_PlacementTTLBounds(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("per-model TTL is stored in int; time.Duration overflow needs 64-bit int")
	}
	boundary := maxPlacementDurationSeconds
	overflow := maxPlacementDurationSeconds + 1

	t.Run("boundary accepted", func(t *testing.T) {
		input := strings.Replace(placementRouting, "globalTTL: 300", fmt.Sprintf("globalTTL: %d", boundary), 1)
		cfg, err := LoadConfigFromReader(strings.NewReader(placementModels + input))
		require.NoError(t, err)
		require.Equal(t, int(boundary), cfg.Models["alpha"].UnloadAfter)
	})

	t.Run("global ttl overflow rejected", func(t *testing.T) {
		input := strings.Replace(placementRouting, "globalTTL: 300", fmt.Sprintf("globalTTL: %d", overflow), 1)
		_, err := LoadConfigFromReader(strings.NewReader(placementModels + input))
		require.ErrorContains(t, err, "overflows time.Duration")
	})

	t.Run("model ttl overflow rejected", func(t *testing.T) {
		input := strings.Replace(placementModels, "    ttl: 30\n", fmt.Sprintf("    ttl: %d\n", overflow), 1)
		_, err := LoadConfigFromReader(strings.NewReader(input + placementRouting))
		require.ErrorContains(t, err, "overflows time.Duration")
	})

	t.Run("legacy mode keeps unbounded ttl", func(t *testing.T) {
		legacy := fmt.Sprintf("models:\n  legacy:\n    cmd: echo legacy\n    proxy: http://localhost:8080\n    ttl: %d\n", overflow)
		cfg, err := LoadConfigFromReader(strings.NewReader(legacy))
		require.NoError(t, err)
		require.Equal(t, int(overflow), cfg.Models["legacy"].UnloadAfter)
	})
}

func TestConfig_PlacementOptionalFieldsOmittedFromYAML(t *testing.T) {
	capacity, err := yaml.Marshal(CapacityConfig{Pools: map[string]int64{"ram": 10}})
	require.NoError(t, err)
	require.NotContains(t, string(capacity), "placement")

	modelPlacement, err := yaml.Marshal(ModelPlacement{SingleMiB: 8000})
	require.NoError(t, err)
	require.NotContains(t, string(modelPlacement), "splitMiB")

	model, err := yaml.Marshal(ModelConfig{Cmd: "echo m"})
	require.NoError(t, err)
	require.NotContains(t, string(model), "placement")
}

func TestConfig_CapacityPlacementYAMLRoundTrip(t *testing.T) {
	original := CapacityConfig{
		Placement: &PlacementConfig{
			EvictionPolicy: "lru",
			GPUs: []PlacementGPU{
				{UUID: "GPU-11111111-1111-1111-1111-111111111111", CapacityMiB: 24000, MarginMiB: 1000, ExternalMiB: 1000},
				{UUID: "GPU-22222222-2222-2222-2222-222222222222", CapacityMiB: 12000, MarginMiB: 500, ExternalMiB: 500},
			},
			QueueTimeoutSeconds: 45,
			LoadMaxAgeSeconds:   9,
		},
	}

	encoded, err := yaml.Marshal(original)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "pools")

	var decoded CapacityConfig
	require.NoError(t, yaml.Unmarshal(encoded, &decoded))
	require.Nil(t, decoded.Pools)
	require.Equal(t, original, decoded)
	require.NoError(t, ValidateCapacity(&decoded, map[string]ModelConfig{}))
}

func TestConfig_CapacityPoolsYAMLRoundTrip(t *testing.T) {
	original := CapacityConfig{Pools: map[string]int64{"ram": 10, "vram": 20}}

	encoded, err := yaml.Marshal(original)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "placement")

	var decoded CapacityConfig
	require.NoError(t, yaml.Unmarshal(encoded, &decoded))
	require.Nil(t, decoded.Placement)
	require.Equal(t, original, decoded)
	require.NoError(t, ValidateCapacity(&decoded, map[string]ModelConfig{}))
}

func TestConfig_CapacityEmptyYAMLOmitsOptionalFields(t *testing.T) {
	encoded, err := yaml.Marshal(CapacityConfig{})
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "pools")
	require.NotContains(t, string(encoded), "placement")
}

func TestConfig_PlacementShapeErrors(t *testing.T) {
	nullCapacityRouting := `routing:
  router:
    use: capacity
    settings:
      capacity:
        placement: null
`
	arrayCapacityRouting := `routing:
  router:
    use: capacity
    settings:
      capacity:
        placement: []
`
	nullGPUsRouting := `routing:
  router:
    use: capacity
    settings:
      capacity:
        placement:
          gpus: null
`
	for _, tc := range []struct {
		name, input, want string
	}{
		{
			"null capacity placement",
			placementModels + nullCapacityRouting,
			"capacity.placement must be a mapping",
		},
		{
			"array capacity placement",
			placementModels + arrayCapacityRouting,
			"capacity.placement must be a mapping",
		},
		{
			"null GPUs",
			placementModels + nullGPUsRouting,
			"gpus must be a sequence",
		},
		{
			"null model placement",
			"models:\n  m:\n    cmd: echo m\n    proxy: http://localhost:8080\n    placement: null\n" + placementRouting,
			"placement must be a mapping",
		},
		{
			"array model placement",
			"models:\n  m:\n    cmd: echo m\n    proxy: http://localhost:8080\n    placement: []\n" + placementRouting,
			"placement must be a mapping",
		},
		{
			"array splitMiB",
			strings.Replace(placementModels, alphaSplitBlockForTest, "      splitMiB: [1, 2]\n", 1) + placementRouting,
			"splitMiB must be a mapping",
		},
		{
			"nonboolean protected",
			strings.Replace(placementModels, "      protected: true\n", "      protected: 'yes'\n", 1) + placementRouting,
			"protected must be a boolean",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadConfigFromReader(strings.NewReader(tc.input))
			require.Error(t, err)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestConfig_PlacementManualPolicy(t *testing.T) {
	base := strings.Replace(placementModels, "      singleMiB: 8000\n", "      singleMiB: 8000\n      policy: {mode: prefer, gpus: [GPU-11111111-1111-1111-1111-111111111111]}\n", 1)
	cfg, err := LoadConfigFromReader(strings.NewReader(base + placementRouting))
	require.NoError(t, err)
	require.Equal(t, "prefer", cfg.Models["alpha"].Placement.Policy.Mode)
	require.Equal(t, []string{"GPU-11111111-1111-1111-1111-111111111111"}, cfg.Models["alpha"].Placement.Policy.GPUs)
	for _, policy := range []string{
		"{mode: force, gpus: [GPU-99999999-9999-9999-9999-999999999999]}",
		"{mode: prefer}",
		"{mode: split, gpus: [GPU-11111111-1111-1111-1111-111111111111]}",
		"{mode: unknown}",
	} {
		input := strings.Replace(placementModels, "      singleMiB: 8000\n", "      singleMiB: 8000\n      policy: "+policy+"\n", 1)
		_, err := LoadConfigFromReader(strings.NewReader(input + placementRouting))
		require.Error(t, err, "policy %s", policy)
	}
}
