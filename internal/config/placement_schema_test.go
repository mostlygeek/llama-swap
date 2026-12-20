package config

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func resolvePlacementSchema(t *testing.T) *jsonschema.Resolved {
	t.Helper()
	schemaBytes, err := os.ReadFile("../../docs/config-schema.json")
	require.NoError(t, err)
	var schema jsonschema.Schema
	require.NoError(t, json.Unmarshal(schemaBytes, &schema))
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{
		BaseURI: "https://github.com/mostlygeek/llama-swap/",
	})
	require.NoError(t, err)
	return resolved
}

func placementSchemaInstance(t *testing.T, yamlDoc string) any {
	t.Helper()
	var yamlValue any
	require.NoError(t, yaml.Unmarshal([]byte(yamlDoc), &yamlValue))
	jsonBytes, err := json.Marshal(yamlValue)
	require.NoError(t, err)
	var instance any
	require.NoError(t, json.Unmarshal(jsonBytes, &instance))
	return instance
}

const placementLegacyPools = `models:
  legacy:
    cmd: echo legacy
    proxy: http://localhost:8080
    capacities: {ram: 4}
    evict_cost: 1
routing:
  router:
    use: capacity
    settings:
      capacity:
        pools:
          ram: 10
`

func TestConfig_PlacementSchemaAcceptsGoConfig(t *testing.T) {
	resolved := resolvePlacementSchema(t)

	for _, tc := range []struct {
		name, doc string
	}{
		{"single and split plans", placementModels + placementRouting},
		{"legacy pools", placementLegacyPools},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, resolved.Validate(placementSchemaInstance(t, tc.doc)))
			cfg, err := LoadConfigFromReader(strings.NewReader(tc.doc))
			require.NoError(t, err)
			require.NotNil(t, cfg)
		})
	}

	t.Run("maxContextTokens", func(t *testing.T) {
		doc := strings.Replace(
			placementModels,
			"      protected: true\n",
			"      protected: true\n      maxContextTokens: 65536\n",
			1,
		)
		doc += placementRouting

		require.NoError(t, resolved.Validate(placementSchemaInstance(t, doc)))
		cfg, err := LoadConfigFromReader(strings.NewReader(doc))
		require.NoError(t, err)
		require.NotNil(t, cfg.Models["alpha"].Placement)
		require.Equal(t, 65536, cfg.Models["alpha"].Placement.MaxContextTokens)
	})

	t.Run("timeouts and maxReplicas", func(t *testing.T) {
		doc := placementModels + placementRouting
		withTimeouts := strings.Replace(
			doc,
			"        placement:\n",
			"        placement:\n          queueTimeoutSeconds: 45\n          loadMaxAgeSeconds: 9\n",
			1,
		)
		require.NotEqual(t, doc, withTimeouts)
		withTimeouts = strings.Replace(
			withTimeouts,
			"      protected: true\n",
			"      protected: true\n      maxReplicas: 2\n",
			1,
		)

		require.NoError(t, resolved.Validate(placementSchemaInstance(t, withTimeouts)))
		cfg, err := LoadConfigFromReader(strings.NewReader(withTimeouts))
		require.NoError(t, err)
		capacity := cfg.Routing.Router.Settings.Capacity
		require.NotNil(t, capacity)
		require.NotNil(t, capacity.Placement)
		require.Equal(t, 45, capacity.Placement.QueueTimeoutSeconds)
		require.Equal(t, 9, capacity.Placement.LoadMaxAgeSeconds)
		require.NotNil(t, cfg.Models["alpha"].Placement)
		require.Equal(t, 2, cfg.Models["alpha"].Placement.MaxReplicas)
	})
}

func TestConfig_PlacementSchemaRejectsInvalid(t *testing.T) {
	resolved := resolvePlacementSchema(t)
	base := placementModels + placementRouting
	gpuBlock := `          gpus:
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
		name, input string
	}{
		{
			"pools and placement",
			strings.Replace(base, "      capacity:\n        placement:\n", "      capacity:\n        pools: {ram: 10}\n        placement:\n", 1),
		},
		{
			"empty gpus",
			strings.Replace(base, gpuBlock, "          gpus: []\n", 1),
		},
		{
			"missing gpus",
			strings.Replace(base, gpuBlock, "          queueTimeoutSeconds: 10\n", 1),
		},
		{
			"invalid gpu uuid",
			strings.Replace(base, "            - uuid: GPU-11111111-1111-1111-1111-111111111111\n", "            - uuid: GPU-11111111\n", 1),
		},
		{
			"uppercase gpu uuid",
			strings.Replace(base, "            - uuid: GPU-11111111-1111-1111-1111-111111111111\n", "            - uuid: GPU-4D3F2A1B-8C7E-4F2A-9B1D-3E5F7A9C1B2D\n", 1),
		},
		{
			"zero gpu capacity",
			strings.Replace(base, "capacityMiB: 24000", "capacityMiB: 0", 1),
		},
		{
			"fractional gpu capacity",
			strings.Replace(base, "capacityMiB: 24000", "capacityMiB: 24000.5", 1),
		},
		{
			"quoted gpu capacity",
			strings.Replace(base, "capacityMiB: 24000", "capacityMiB: '24000'", 1),
		},
		{
			"overflow gpu capacity",
			strings.Replace(base, "capacityMiB: 24000", "capacityMiB: 8796093022208", 1),
		},
		{
			"negative gpu margin",
			strings.Replace(base, "marginMiB: 1000", "marginMiB: -1", 1),
		},
		{
			"overflow gpu margin",
			strings.Replace(base, "marginMiB: 1000", "marginMiB: 8796093022208", 1),
		},
		{
			"negative gpu external",
			strings.Replace(base, "externalMiB: 1000", "externalMiB: -1", 1),
		},
		{
			"overflow gpu external",
			strings.Replace(base, "externalMiB: 1000", "externalMiB: 8796093022208", 1),
		},
		{
			"unknown gpu setting",
			strings.Replace(base, "              capacityMiB: 24000\n", "              capacityMiB: 24000\n              bogus: 1\n", 1),
		},
		{
			"unknown capacity placement setting",
			strings.Replace(base, "        placement:\n", "        placement:\n          bogus: 1\n", 1),
		},
		{
			"negative queue timeout",
			strings.Replace(base, "        placement:\n", "        placement:\n          queueTimeoutSeconds: -1\n", 1),
		},
		{
			"fractional queue timeout",
			strings.Replace(base, "        placement:\n", "        placement:\n          queueTimeoutSeconds: 1.5\n", 1),
		},
		{
			"overflow queue timeout",
			strings.Replace(base, "        placement:\n", "        placement:\n          queueTimeoutSeconds: 9223372037\n", 1),
		},
		{
			"negative load max age",
			strings.Replace(base, "        placement:\n", "        placement:\n          loadMaxAgeSeconds: -1\n", 1),
		},
		{
			"fractional load max age",
			strings.Replace(base, "        placement:\n", "        placement:\n          loadMaxAgeSeconds: 1.5\n", 1),
		},
		{
			"overflow load max age",
			strings.Replace(base, "        placement:\n", "        placement:\n          loadMaxAgeSeconds: 9223372037\n", 1),
		},
		{
			"maxReplicas above range",
			strings.Replace(base, "      singleMiB: 8000\n", "      maxReplicas: 3\n      singleMiB: 8000\n", 1),
		},
		{
			"maxReplicas negative",
			strings.Replace(base, "      singleMiB: 8000\n", "      maxReplicas: -1\n      singleMiB: 8000\n", 1),
		},
		{
			"maxReplicas boolean",
			strings.Replace(base, "      singleMiB: 8000\n", "      maxReplicas: true\n      singleMiB: 8000\n", 1),
		},
		{
			"maxReplicas two without singleMiB",
			strings.Replace(base, "      singleMiB: 8000\n", "      maxReplicas: 2\n      singleMiB: 0\n", 1),
		},
		{
			"maxReplicas two with split only",
			strings.Replace(base, "    placement:\n      splitMiB:\n        GPU-11111111-1111-1111-1111-111111111111: 18000\n", "    placement:\n      maxReplicas: 2\n      splitMiB:\n        GPU-11111111-1111-1111-1111-111111111111: 18000\n", 1),
		},
		{
			"maxContextTokens negative",
			strings.Replace(base, "      singleMiB: 8000\n", "      maxContextTokens: -1\n      singleMiB: 8000\n", 1),
		},
		{
			"maxContextTokens overflow",
			strings.Replace(base, "      singleMiB: 8000\n", "      maxContextTokens: 2147483648\n      singleMiB: 8000\n", 1),
		},
		{
			"maxContextTokens non-integer",
			strings.Replace(base, "      singleMiB: 8000\n", "      maxContextTokens: 1.5\n      singleMiB: 8000\n", 1),
		},
		{
			"negative singleMiB",
			strings.Replace(base, "singleMiB: 8000", "singleMiB: -1", 1),
		},
		{
			"overflow singleMiB",
			strings.Replace(base, "singleMiB: 8000", "singleMiB: 8796093022208", 1),
		},
		{
			"empty splitMiB",
			strings.Replace(base, alphaSplitBlockForTest, "      splitMiB: {}\n", 1),
		},
		{
			"splitMiB with one participant",
			strings.Replace(base, "        GPU-22222222-2222-2222-2222-222222222222: 5000\n", "", 1),
		},
		{
			"zero splitMiB participant",
			strings.Replace(base, "        GPU-22222222-2222-2222-2222-222222222222: 5000\n", "        GPU-22222222-2222-2222-2222-222222222222: 0\n", 1),
		},
		{
			"overflow splitMiB participant",
			strings.Replace(base, "        GPU-11111111-1111-1111-1111-111111111111: 9000\n", "        GPU-11111111-1111-1111-1111-111111111111: 8796093022208\n", 1),
		},
		{
			"invalid splitMiB uuid",
			strings.Replace(base, "        GPU-11111111-1111-1111-1111-111111111111: 9000\n", "        11111111-1111-1111-1111-111111111111: 9000\n", 1),
		},
		{
			"splitMiB array",
			strings.Replace(base, alphaSplitBlockForTest, "      splitMiB: [1, 2]\n", 1),
		},
		{
			"nonboolean protected",
			strings.Replace(base, "      protected: true\n", "      protected: 'yes'\n", 1),
		},
		{
			"unknown model placement setting",
			strings.Replace(base, "      singleMiB: 8000\n", "      bogus: true\n      singleMiB: 8000\n", 1),
		},
		{
			"empty model placement",
			"models:\n  empty:\n    cmd: echo empty\n    proxy: http://localhost:8080\n    placement: {}\n" + placementRouting,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Error(t, resolved.Validate(placementSchemaInstance(t, tc.input)))
			_, err := LoadConfigFromReader(strings.NewReader(tc.input))
			require.Error(t, err)
		})
	}
}
