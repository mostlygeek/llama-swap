package config

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfig_ModelConfigSanitizedCommand(t *testing.T) {
	config := &ModelConfig{
		Cmd: `python model1.py \
    --arg1 value1 \
    --arg2 value2`,
	}

	args, err := config.SanitizedCommand()
	assert.NoError(t, err)
	assert.Equal(t, []string{"python", "model1.py", "--arg1", "value1", "--arg2", "value2"}, args)
}

func TestConfig_ModelFilters(t *testing.T) {
	content := `
macros:
  default_strip: "temperature, top_p"
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    filters:
      # macros inserted and list is cleaned of duplicates and empty strings
      stripParams: "model, top_k, top_k, temperature, ${default_strip}, , ,"
  # check for strip_params (legacy field name) compatibility
  legacy:
    cmd: path/to/cmd --port ${PORT}
    filters:
      strip_params: "model, top_k, top_k, temperature, ${default_strip}, , ,"
`
	config, err := LoadConfigFromReader(strings.NewReader(content))
	assert.NoError(t, err)
	for modelId, modelConfig := range config.Models {
		t.Run(fmt.Sprintf("Testing macros in filters for model %s", modelId), func(t *testing.T) {
			assert.Equal(t, "model, top_k, top_k, temperature, temperature, top_p, , ,", modelConfig.Filters.StripParams)
			sanitized, err := modelConfig.Filters.SanitizedStripParams()
			if assert.NoError(t, err) {
				// model has been removed
				// empty strings have been removed
				// duplicates have been removed
				assert.Equal(t, []string{"temperature", "top_k", "top_p"}, sanitized)
			}
		})
	}
}

func TestConfig_ModelSendLoadingState(t *testing.T) {
	content := `
sendLoadingState: true
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    sendLoadingState: false
  model2:
    cmd: path/to/cmd --port ${PORT}
`
	config, err := LoadConfigFromReader(strings.NewReader(content))
	assert.NoError(t, err)
	assert.True(t, config.SendLoadingState)
	if assert.NotNil(t, config.Models["model1"].SendLoadingState) {
		assert.False(t, *config.Models["model1"].SendLoadingState)
	}
	if assert.NotNil(t, config.Models["model2"].SendLoadingState) {
		assert.True(t, *config.Models["model2"].SendLoadingState)
	}
}

func TestConfig_ComfyUIOverrides(t *testing.T) {
	if ComfyUIModelID != "comfyui_auto" {
		t.Fatalf("ComfyUIModelID=%q want comfyui_auto", ComfyUIModelID)
	}

	tests := []struct {
		name             string
		concurrencyLimit int
		wantLimit        int
	}{
		{name: "unset limit", wantLimit: 999},
		{name: "lower limit", concurrencyLimit: 10, wantLimit: 999},
		{name: "minimum limit", concurrencyLimit: 999, wantLimit: 999},
		{name: "higher limit", concurrencyLimit: 1500, wantLimit: 1500},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := fmt.Sprintf(`
models:
  %s:
    cmd: comfyui --port ${PORT}
    concurrencyLimit: %d
    compat:
      ignoreWebsockets: false
  regular:
    cmd: regular --port ${PORT}
    concurrencyLimit: 10
`, ComfyUIModelID, tt.concurrencyLimit)
			cfg, err := LoadConfigFromReader(strings.NewReader(content))
			assert.NoError(t, err)
			assert.Equal(t, tt.wantLimit, cfg.Models[ComfyUIModelID].ConcurrencyLimit)
			assert.True(t, cfg.Models[ComfyUIModelID].Compat.IgnoreWebsockets)
			assert.Equal(t, 10, cfg.Models["regular"].ConcurrencyLimit)
			assert.False(t, cfg.Models["regular"].Compat.IgnoreWebsockets)
		})
	}
}

func TestConfig_ModelCompat(t *testing.T) {
	content := `
models:
  enabled:
    cmd: enabled --port ${PORT}
    compat:
      ignoreWebsockets: true
  default:
    cmd: default --port ${PORT}
`

	cfg, err := LoadConfigFromReader(strings.NewReader(content))
	assert.NoError(t, err)
	assert.True(t, cfg.Models["enabled"].Compat.IgnoreWebsockets)
	assert.False(t, cfg.Models["default"].Compat.IgnoreWebsockets)
}

func TestConfig_SetParamsByIDAutoAlias(t *testing.T) {
	content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    filters:
      setParamsByID:
        "${MODEL_ID}:high":
          reasoning_effort: high
        "${MODEL_ID}:low":
          reasoning_effort: low
`
	cfg, err := LoadConfigFromReader(strings.NewReader(content))
	assert.NoError(t, err)

	// Keys (other than the model's own ID) should be registered as aliases
	realName, found := cfg.RealModelName("model1:high")
	assert.True(t, found, "model1:high should be an auto-registered alias")
	assert.Equal(t, "model1", realName)

	realName, found = cfg.RealModelName("model1:low")
	assert.True(t, found, "model1:low should be an auto-registered alias")
	assert.Equal(t, "model1", realName)

	// Auto-aliases should also appear in modelConfig.Aliases
	aliases := cfg.Models["model1"].Aliases
	assert.Contains(t, aliases, "model1:high")
	assert.Contains(t, aliases, "model1:low")
}

func TestConfig_SetParamsByIDAutoAliasConflictWithModelID(t *testing.T) {
	content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    filters:
      setParamsByID:
        model2:
          reasoning_effort: high
  model2:
    cmd: path/to/cmd --port ${PORT}
`
	_, err := LoadConfigFromReader(strings.NewReader(content))
	assert.ErrorContains(t, err, "conflicts with an existing model ID")
}

func TestConfig_SetParamsByIDAutoAliasConflictWithOtherModel(t *testing.T) {
	content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    filters:
      setParamsByID:
        "shared-alias":
          reasoning_effort: high
  model2:
    cmd: path/to/cmd --port ${PORT}
    filters:
      setParamsByID:
        "shared-alias":
          reasoning_effort: low
`
	_, err := LoadConfigFromReader(strings.NewReader(content))
	assert.ErrorContains(t, err, "duplicate alias")
}

func TestConfig_ModelFiltersWithSetParams(t *testing.T) {
	content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    filters:
      stripParams: "top_k"
      setParams:
        temperature: 0.7
        top_p: 0.9
        stop:
          - "<|end|>"
          - "<|stop|>"
 `
	config, err := LoadConfigFromReader(strings.NewReader(content))
	assert.NoError(t, err)

	modelConfig := config.Models["model1"]

	// Check stripParams
	stripParams, err := modelConfig.Filters.SanitizedStripParams()
	assert.NoError(t, err)
	assert.Equal(t, []string{"top_k"}, stripParams)

	// Check setParams
	setParams, keys, _ := modelConfig.Filters.SanitizedSetParams()
	assert.NotNil(t, setParams)
	assert.Equal(t, []string{"stop", "temperature", "top_p"}, keys)
	assert.Equal(t, 0.7, setParams["temperature"])
	assert.Equal(t, 0.9, setParams["top_p"])
}

func TestConfig_ModelCapabilities(t *testing.T) {
	t.Run("all fields", func(t *testing.T) {
		content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      in:
        - text
        - audio
        - image
      out:
        - text
        - audio
        - image
      tools: true
      context: 32000
      max_output_tokens: 4096
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)

		mc := config.Models["model1"]
		assert.False(t, mc.Capabilities.Empty())
		assert.Equal(t, []string{"text", "audio", "image"}, mc.Capabilities.In)
		assert.Equal(t, []string{"text", "audio", "image"}, mc.Capabilities.Out)
		assert.True(t, mc.Capabilities.Tools)
		assert.Equal(t, 32000, mc.Capabilities.Context)
		assert.Equal(t, 4096, mc.Capabilities.MaxOutputTokens)
	})

	t.Run("partial fields", func(t *testing.T) {
		content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      tools: true
      context: 8192
      max_output_tokens: 1024
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)

		mc := config.Models["model1"]
		assert.False(t, mc.Capabilities.Empty())
		assert.Nil(t, mc.Capabilities.In)
		assert.Nil(t, mc.Capabilities.Out)
		assert.True(t, mc.Capabilities.Tools)
		assert.Equal(t, 8192, mc.Capabilities.Context)
		assert.Equal(t, 1024, mc.Capabilities.MaxOutputTokens)
	})

	t.Run("not set", func(t *testing.T) {
		content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)

		mc := config.Models["model1"]
		assert.True(t, mc.Capabilities.Empty())
	})

	t.Run("tools false is empty", func(t *testing.T) {
		content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      tools: false
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)

		mc := config.Models["model1"]
		assert.True(t, mc.Capabilities.Empty())
	})

	t.Run("reranker true is not empty", func(t *testing.T) {
		content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      reranker: true
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)

		mc := config.Models["model1"]
		assert.False(t, mc.Capabilities.Empty())
		assert.True(t, mc.Capabilities.Reranker)
	})

	t.Run("reranker false is empty", func(t *testing.T) {
		content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      reranker: false
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)

		mc := config.Models["model1"]
		assert.True(t, mc.Capabilities.Empty())
	})
}

func TestConfig_ModelCapabilities_Validate(t *testing.T) {
	t.Run("valid_modalities", func(t *testing.T) {
		caps := ModelCapConfig{
			In:      []string{"text", "image"},
			Out:     []string{"text", "audio"},
			Tools:   true,
			Context: 100000,
		}
		assert.NoError(t, caps.Validate())
	})

	t.Run("video_input_modality", func(t *testing.T) {
		caps := ModelCapConfig{
			In:      []string{"text", "image", "video"},
			Out:     []string{"text", "audio"},
			Tools:   true,
			Context: 100000,
		}
		assert.NoError(t, caps.Validate())
	})

	t.Run("video_output_modality", func(t *testing.T) {
		// `video` is added to the shared modality set, so it is valid on `out`
		// as well as `in`. Asserted explicitly so that stays a decision rather
		// than a side effect of the two lists sharing one map.
		caps := ModelCapConfig{Out: []string{"video"}}
		assert.NoError(t, caps.Validate())
	})

	t.Run("decisions_output_modality", func(t *testing.T) {
		caps := ModelCapConfig{In: []string{"text", "image"}, Out: []string{"decisions"}}
		assert.NoError(t, caps.Validate())
	})

	t.Run("decisions_is_output_only", func(t *testing.T) {
		caps := ModelCapConfig{In: []string{"decisions"}}
		err := caps.Validate()
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "capabilities.in")
		assert.Contains(t, err.Error(), "decisions")
	})

	t.Run("video_with_other_modalities", func(t *testing.T) {
		caps := ModelCapConfig{
			In:  []string{"text", "image", "video"},
			Out: []string{"text", "video"},
		}
		assert.NoError(t, caps.Validate())
	})

	t.Run("empty_is_valid", func(t *testing.T) {
		caps := ModelCapConfig{}
		assert.NoError(t, caps.Validate())
	})

	t.Run("invalid_in_modality", func(t *testing.T) {
		caps := ModelCapConfig{In: []string{"foo"}}
		err := caps.Validate()
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "capabilities.in")
		assert.Contains(t, err.Error(), "foo")
	})

	t.Run("invalid_out_modality", func(t *testing.T) {
		caps := ModelCapConfig{Out: []string{"foo"}}
		err := caps.Validate()
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "capabilities.out")
		assert.Contains(t, err.Error(), "foo")
	})

	t.Run("negative_context", func(t *testing.T) {
		caps := ModelCapConfig{Context: -1}
		err := caps.Validate()
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "capabilities.context")
	})

	t.Run("negative_max_output_tokens", func(t *testing.T) {
		caps := ModelCapConfig{MaxOutputTokens: -1}
		err := caps.Validate()
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "capabilities.max_output_tokens")
	})

	t.Run("reasoning", func(t *testing.T) {
		valid := ModelCapConfig{
			Context:         32000,
			MaxOutputTokens: 4096,
			Reasoning: ModelReasoningConfig{
				Default: "medium",
				Efforts: map[string]int{"none": 0, "low": 512, "medium": 1024, "high": 2048},
			},
		}
		assert.NoError(t, valid.Validate())

		for _, tc := range []struct {
			name string
			caps ModelCapConfig
		}{
			{"default_without_efforts", ModelCapConfig{Reasoning: ModelReasoningConfig{Default: "low"}}},
			{"invalid_default", ModelCapConfig{MaxOutputTokens: 10, Reasoning: ModelReasoningConfig{Default: "invalid", Efforts: map[string]int{"low": 1}}}},
			{"default_not_configured", ModelCapConfig{MaxOutputTokens: 10, Reasoning: ModelReasoningConfig{Default: "high", Efforts: map[string]int{"low": 1}}}},
			{"unknown_effort", ModelCapConfig{MaxOutputTokens: 10, Reasoning: ModelReasoningConfig{Default: "low", Efforts: map[string]int{"low": 1, "max": 2}}}},
			{"none_with_budget", ModelCapConfig{MaxOutputTokens: 10, Reasoning: ModelReasoningConfig{Default: "none", Efforts: map[string]int{"none": 1}}}},
			{"enabled_effort_without_budget", ModelCapConfig{MaxOutputTokens: 10, Reasoning: ModelReasoningConfig{Default: "low", Efforts: map[string]int{"low": 0}}}},
			{"budget_at_output_limit", ModelCapConfig{MaxOutputTokens: 10, Reasoning: ModelReasoningConfig{Default: "low", Efforts: map[string]int{"low": 10}}}},
			{"reasoning_without_output_limit", ModelCapConfig{Reasoning: ModelReasoningConfig{Default: "low", Efforts: map[string]int{"low": 1}}}},
			{"output_exceeds_context", ModelCapConfig{Context: 10, MaxOutputTokens: 11}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				assert.Error(t, tc.caps.Validate())
			})
		}
	})

	t.Run("rejects_invalid_at_load", func(t *testing.T) {
		content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      in:
        - text
        - foo
`
		_, err := LoadConfigFromReader(strings.NewReader(content))
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "foo")
	})

	t.Run("video_accepted_at_load", func(t *testing.T) {
		content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      in:
        - text
        - image
        - video
      out:
        - text
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)

		mc := config.Models["model1"]
		assert.Equal(t, []string{"text", "image", "video"}, mc.Capabilities.In)
		assert.Equal(t, []string{"text"}, mc.Capabilities.Out)
	})
}

func TestConfig_ModelCapabilities_MacroResolution(t *testing.T) {
	t.Run("reasoning budgets from macros", func(t *testing.T) {
		content := `
macros:
  output_tokens: 4096
  medium_budget: 1024
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      max_output_tokens: ${output_tokens}
      reasoning:
        default: medium
        efforts:
          none: 0
          medium: ${medium_budget}
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)
		assert.Equal(t, 1024, config.Models["model1"].Capabilities.Reasoning.Efforts["medium"])
	})

	t.Run("max output tokens from macro", func(t *testing.T) {
		content := `
macros:
  max_output: 4096
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      max_output_tokens: ${max_output}
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)
		assert.Equal(t, 4096, config.Models["model1"].Capabilities.MaxOutputTokens)
	})

	t.Run("context from global macro", func(t *testing.T) {
		content := `
macros:
  default_ctx: 98304
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      in:
        - text
        - image
      out:
        - text
      tools: true
      context: ${default_ctx}
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)

		mc := config.Models["model1"]
		assert.False(t, mc.Capabilities.Empty())
		assert.Equal(t, []string{"text", "image"}, mc.Capabilities.In)
		assert.Equal(t, []string{"text"}, mc.Capabilities.Out)
		assert.True(t, mc.Capabilities.Tools)
		assert.Equal(t, 98304, mc.Capabilities.Context)
	})

	t.Run("context from model macro overrides global", func(t *testing.T) {
		content := `
macros:
  default_ctx: 4096
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    macros:
      default_ctx: 65536
    capabilities:
      context: ${default_ctx}
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)

		mc := config.Models["model1"]
		assert.Equal(t, 65536, mc.Capabilities.Context)
	})

	t.Run("macro in modalities", func(t *testing.T) {
		content := `
macros:
  img_modality: image
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      in:
        - text
        - ${img_modality}
      out:
        - text
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)

		mc := config.Models["model1"]
		assert.Equal(t, []string{"text", "image"}, mc.Capabilities.In)
	})

	t.Run("macro in tools", func(t *testing.T) {
		content := `
macros:
  has_tools: true
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      tools: ${has_tools}
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)

		mc := config.Models["model1"]
		assert.True(t, mc.Capabilities.Tools)
	})

	t.Run("macro in reranker", func(t *testing.T) {
		content := `
macros:
  is_reranker: true
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      reranker: ${is_reranker}
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)

		mc := config.Models["model1"]
		assert.True(t, mc.Capabilities.Reranker)
	})

	t.Run("quoted direct macros preserve scalar types", func(t *testing.T) {
		content := `
macros:
  default_ctx: 32768
  has_tools: true
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      context: "${default_ctx}"
      tools: "${has_tools}"
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)

		mc := config.Models["model1"]
		assert.Equal(t, 32768, mc.Capabilities.Context)
		assert.True(t, mc.Capabilities.Tools)
	})

	t.Run("no capabilities block is unchanged", func(t *testing.T) {
		content := `
macros:
  default_ctx: 98304
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)

		mc := config.Models["model1"]
		assert.True(t, mc.Capabilities.Empty())
	})

	t.Run("unknown macro in capabilities errors", func(t *testing.T) {
		content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      context: ${undefined_macro}
`
		_, err := LoadConfigFromReader(strings.NewReader(content))
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "capabilities: unknown macro '${undefined_macro}'")
	})
}

func TestConfig_ModelCapabilities_Merge(t *testing.T) {
	auto := ModelCapConfig{
		In:       []string{"text", "image"},
		Out:      []string{"text"},
		Tools:    true,
		Reranker: true,
		Context:  4096,
	}

	t.Run("fills_every_unset_field", func(t *testing.T) {
		merged := ModelCapConfig{}.Merge(auto)
		assert.Equal(t, auto.In, merged.In)
		assert.Equal(t, auto.Out, merged.Out)
		assert.True(t, merged.Tools)
		assert.True(t, merged.Reranker)
		assert.Equal(t, 4096, merged.Context)
	})

	t.Run("configured_fields_win", func(t *testing.T) {
		configured := ModelCapConfig{
			In:      []string{"text"},
			Context: 32000,
		}
		merged := configured.Merge(auto)
		assert.Equal(t, []string{"text"}, merged.In, "configured in wins")
		assert.Equal(t, 32000, merged.Context, "configured context wins")
		assert.Equal(t, []string{"text"}, merged.Out, "unset out comes from auto")
		assert.True(t, merged.Tools, "unset tools comes from auto")
	})

	t.Run("per_field_not_whole_block", func(t *testing.T) {
		// The vllm case: only context is discoverable, and a hand written
		// tools flag must not suppress it.
		merged := ModelCapConfig{Tools: true}.Merge(ModelCapConfig{Context: 8192})
		assert.True(t, merged.Tools)
		assert.Equal(t, 8192, merged.Context)
	})

	t.Run("false_cannot_override_discovered_true", func(t *testing.T) {
		// Documented limitation: a zero value is indistinguishable from an
		// omitted one, so disableAuto is the escape hatch, not `tools: false`.
		merged := ModelCapConfig{Tools: false}.Merge(ModelCapConfig{Tools: true})
		assert.True(t, merged.Tools)
	})

	t.Run("empty_auto_changes_nothing", func(t *testing.T) {
		configured := ModelCapConfig{In: []string{"text"}, Context: 512}
		merged := configured.Merge(ModelCapConfig{})
		assert.Equal(t, configured, merged)
	})

	t.Run("keeps_disable_auto_from_config", func(t *testing.T) {
		merged := ModelCapConfig{DisableAuto: true}.Merge(auto)
		assert.True(t, merged.DisableAuto)
	})

	t.Run("does_not_mutate_the_receiver", func(t *testing.T) {
		configured := ModelCapConfig{}
		_ = configured.Merge(auto)
		assert.True(t, configured.Empty(), "Merge must return a copy")
	})
}

func TestConfig_ModelCapabilities_EmptyIgnoresDisableAuto(t *testing.T) {
	assert.True(t, ModelCapConfig{DisableAuto: true}.Empty(),
		"a block that only disables discovery advertises nothing")
	assert.False(t, ModelCapConfig{DisableAuto: true, Tools: true}.Empty())
}

func TestConfig_ModelCapabilities_DisableAutoParsesFromYAML(t *testing.T) {
	content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      disableAuto: true
`
	config, err := LoadConfigFromReader(strings.NewReader(content))
	assert.NoError(t, err)

	mc := config.Models["model1"]
	assert.True(t, mc.Capabilities.DisableAuto)
	assert.True(t, mc.Capabilities.Empty(), "disableAuto alone is still an empty block")
}

func TestConfig_ModelCapabilities_Voices(t *testing.T) {
	content := `
models:
  tts:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      voices: ["voicea", "voiceb", "voicec"]
`
	config, err := LoadConfigFromReader(strings.NewReader(content))
	assert.NoError(t, err)

	caps := config.Models["tts"].Capabilities
	assert.Equal(t, []string{"voicea", "voiceb", "voicec"}, caps.Voices)
	assert.True(t, caps.Empty(), "voices are not advertised in /v1/models")
	assert.Equal(t, caps.Voices, caps.Merge(ModelCapConfig{Tools: true}).Voices)
}

func TestConfig_DisabledModel(t *testing.T) {
	yml := `
models:
  off:
    cmd: serve --port ${PORT}
    disabled: true
  on:
    cmd: serve --port ${PORT}
`
	cfg, err := LoadConfigFromReader(strings.NewReader(yml))
	require.NoError(t, err)
	assert.True(t, cfg.Models["off"].Disabled, "disabled: true should parse")
	assert.False(t, cfg.Models["on"].Disabled, "disabled defaults to false")
}

func TestConfig_ModelBusyCheck(t *testing.T) {
	content := `
models:
  comfy:
    cmd: path/to/cmd --port ${PORT}
    busyCheck:
      endpoint: /queue
      fields: [queue_running, queue_pending]
      hold: 30
  plain:
    cmd: path/to/cmd --port ${PORT}
`
	cfg, err := LoadConfigFromReader(strings.NewReader(content))
	assert.NoError(t, err)
	assert.True(t, cfg.Models["comfy"].BusyCheck.Enabled())
	assert.Equal(t, "/queue", cfg.Models["comfy"].BusyCheck.Endpoint)
	assert.Equal(t, []string{"queue_running", "queue_pending"}, cfg.Models["comfy"].BusyCheck.Fields)
	assert.Equal(t, 30, cfg.Models["comfy"].BusyCheck.Hold)
	assert.False(t, cfg.Models["plain"].BusyCheck.Enabled())
}

func TestConfig_ModelBusyCheckInvalid(t *testing.T) {
	tests := []struct {
		name  string
		check string
		err   string
	}{
		{"relative endpoint", "endpoint: queue\n      fields: [a]", "must start with /"},
		{"no fields", "endpoint: /queue", "at least one field"},
		{"empty field name", "endpoint: /queue\n      fields: [\"\"]", "empty names"},
		{"fields without endpoint", "fields: [a]", "require busyCheck.endpoint"},
		{"hold without endpoint", "hold: 10", "require busyCheck.endpoint"},
		{"negative hold", "endpoint: /queue\n      fields: [a]\n      hold: -1", "hold must be >= 0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			content := `
models:
  comfy:
    cmd: path/to/cmd --port ${PORT}
    busyCheck:
      ` + tc.check + "\n"
			_, err := LoadConfigFromReader(strings.NewReader(content))
			assert.Error(t, err)
			assert.Contains(t, err.Error(), tc.err)
		})
	}
}
