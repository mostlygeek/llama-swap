package config

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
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

func TestConfig_ModelConcurrencyLimitValidation(t *testing.T) {
	tests := []struct {
		name             string
		modelID          string
		concurrencyLimit int
		wantLimit        int
		wantErr          string
	}{
		{
			name:             "regular zero keeps default sentinel",
			modelID:          "regular",
			concurrencyLimit: 0,
			wantLimit:        0,
		},
		{
			name:             "comfyui_auto zero applies override",
			modelID:          ComfyUIModelID,
			concurrencyLimit: 0,
			wantLimit:        999,
		},
		{
			name:             "regular negative rejected",
			modelID:          "regular",
			concurrencyLimit: -1,
			wantErr:          "model regular: invalid concurrencyLimit value -1",
		},
		{
			name:             "comfyui_auto negative rejected",
			modelID:          ComfyUIModelID,
			concurrencyLimit: -1,
			wantErr:          "model comfyui_auto: invalid concurrencyLimit value -1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := fmt.Sprintf(`
models:
  %s:
    cmd: serve --port ${PORT}
    concurrencyLimit: %d
`, tt.modelID, tt.concurrencyLimit)
			cfg, err := LoadConfigFromReader(strings.NewReader(content))
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.wantLimit, cfg.Models[tt.modelID].ConcurrencyLimit)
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

func TestConfig_SetParamsByIDKeyIsTrimmed(t *testing.T) {
	cfg, err := LoadConfigFromReader(strings.NewReader(`
models:
  model1:
    cmd: echo ${PORT}
    filters:
      setParamsByID:
        " model1:high ":
          reasoning_effort: high
`))
	assert.NoError(t, err)
	model := cfg.Models["model1"]
	assert.Contains(t, model.Filters.SetParamsByID, "model1:high")
	assert.NotContains(t, model.Filters.SetParamsByID, " model1:high ")
	assert.Contains(t, model.Aliases, "model1:high")
	realName, found := cfg.RealModelName("model1:high")
	assert.True(t, found)
	assert.Equal(t, "model1", realName)
	params, _, _ := model.Filters.SanitizedSetParamsByID("model1:high")
	assert.Equal(t, map[string]any{"reasoning_effort": "high"}, params)
}

func TestConfig_SetParamsByIDKeyCollisionAfterTrim(t *testing.T) {
	tests := []struct {
		name    string
		entries string
		wantErr string
	}{
		{
			name: "duplicate after trim",
			entries: `        " public ":
          temperature: 0.1
        "public":
          temperature: 0.2`,
			wantErr: "key 'public' is repeated after trimming",
		},
		{
			name: "empty after trim",
			entries: `        "   ":
          temperature: 0.1`,
			wantErr: `key "   " is empty`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadConfigFromReader(strings.NewReader(`
models:
  model1:
    cmd: echo ${PORT}
    filters:
      setParamsByID:
` + tc.entries + `
`))
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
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
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)

		mc := config.Models["model1"]
		assert.False(t, mc.Capabilities.Empty())
		assert.Equal(t, []string{"text", "audio", "image"}, mc.Capabilities.In)
		assert.Equal(t, []string{"text", "audio", "image"}, mc.Capabilities.Out)
		assert.True(t, mc.Capabilities.Tools)
		assert.Equal(t, 32000, mc.Capabilities.Context)
	})

	t.Run("partial fields", func(t *testing.T) {
		content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      tools: true
      context: 8192
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)

		mc := config.Models["model1"]
		assert.False(t, mc.Capabilities.Empty())
		assert.Nil(t, mc.Capabilities.In)
		assert.Nil(t, mc.Capabilities.Out)
		assert.True(t, mc.Capabilities.Tools)
		assert.Equal(t, 8192, mc.Capabilities.Context)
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

	t.Run("embeddings true is not empty", func(t *testing.T) {
		content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      embeddings: true
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)

		mc := config.Models["model1"]
		assert.False(t, mc.Capabilities.Empty())
		assert.True(t, mc.Capabilities.Embeddings)
	})

	t.Run("embeddings false is empty", func(t *testing.T) {
		content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      embeddings: false
`
		config, err := LoadConfigFromReader(strings.NewReader(content))
		assert.NoError(t, err)

		mc := config.Models["model1"]
		assert.True(t, mc.Capabilities.Empty())
	})
}

func TestConfig_ModelCapabilities_Reasoning(t *testing.T) {
	content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      reasoning: true
      reasoning_efforts: [low, medium, high]
  model2:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      reasoning:
        supported: true
        efforts: [low, high]
`
	config, err := LoadConfigFromReader(strings.NewReader(content))
	assert.NoError(t, err)
	m1 := config.Models["model1"].Capabilities
	assert.True(t, m1.Reasoning)
	assert.Equal(t, []string{"low", "medium", "high"}, m1.ReasoningEfforts)
	m2 := config.Models["model2"].Capabilities
	assert.True(t, m2.Reasoning)
	assert.Equal(t, []string{"low", "high"}, m2.ReasoningEfforts)
}

func TestConfig_ModelCapabilities_ReasoningRejectsPaddedEffort(t *testing.T) {
	content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
    capabilities:
      reasoning: true
      reasoning_efforts: [" low "]
`
	_, err := LoadConfigFromReader(strings.NewReader(content))
	if err == nil {
		t.Fatal("expected error for padded reasoning effort")
	}
	assert.Contains(t, err.Error(), "capabilities.reasoning_efforts")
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

func TestConfig_ModelAsyncWait(t *testing.T) {
	load := func(model string) (int, error) {
		cfg, err := LoadConfigFromReader(strings.NewReader("models:\n  m:\n    cmd: serve --port ${PORT}\n" + model))
		return cfg.Models["m"].Async.Wait, err
	}
	for name, tc := range map[string]struct {
		yaml string
		want int
	}{
		"default":       {"", 60},
		"empty section": {"    async: {}\n", 60},
		"set":           {"    async:\n      wait: 300\n", 300},
		"zero":          {"    async:\n      wait: 0\n", 0},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := load(tc.yaml)
			assert.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	_, err := load("    async:\n      wait: -1\n")
	assert.ErrorContains(t, err, "invalid async.wait value -1")
}
