package capcompat

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/logmon"
)

// The fixtures under testdata/ are built from the documented response shapes:
// llama.cpp's tools/server/README.md for /props and /v1/models, its
// common/jinja/caps.h for the chat_template_caps key names, and vLLM's
// OpenAI-compatible model listing. They are not captures from a live server.
// Before relying on the tools mapping in production, re-capture props.json and
// props_vision.json from real builds and confirm supports_tools actually
// differs between a tool-capable model and a plain completion model; several
// of those flags are initialised to true in llama.cpp's C++ struct.
//
// The exceptions are real captures. props_capture.json,
// v1_models_capture.json and v1_models_capture_qwen.json come from running
// llama-servers, and confirm the modality key set (vision, video, audio).
//
// The first two are from DIFFERENT servers and are only paired in a test to
// exercise the code path: 262144 in that listing is not an integer multiple
// of 220160 in that /props, so llama.cpp could not have produced both from
// one process. Do not read a conclusion about one server out of that pair.
// v1_models_capture.json was also truncated in transit inside its meta
// block; the fields after n_params were dropped rather than invented, and
// the prober does not read them.
//
// v1_models_capture_qwen.json is complete and self-consistent, which is why
// the n_ctx assertions live there.
//
// vllm/v1_models_capture.json is also a verbatim capture. The other vllm
// file, with its LoRA adapter entry, is still synthetic.
//
// The halogen fixtures are the exception: v1_models.json and health.json are
// verbatim captures from a running halogen-flash-server. The two other
// halogen files are that same capture with vision turned off, and with the
// supported list and tool-call block removed, to cover builds configured
// differently. Their derivation is noted where they are used.
//
// gufo/v1_models.json is a verbatim capture from a running Gufo instance
// (qwen4-35B-gufo).
//
// yamz/v1_models.json is a verbatim /v1/models capture from a running kyojin
// server (qwen-3.8-next-kyojin).
//
// radiance/v1_models.json is a verbatim /v1/models capture from a running
// radiance server (qwen3.8-27b).
//
// v1_models_capture_clef.json and props_capture_clef.json are one capture from
// a single llama-server (b11429) serving the Clef-Flash decision model. The
// listing is verbatim; the /props file keeps only modalities,
// default_generation_settings and chat_template_caps.

// props_capture_b12017.json is a /props from a newer llama-server (b12017),
// keeping only modalities, default_generation_settings and
// chat_template_caps. Its chat_template_caps mixes types: the supports_*
// keys are booleans, but reasoning_effort_levels is a list. Older code that
// decoded chat_template_caps as map[string]bool rejected the whole response.
// props_capture_gptoss120b.json is a live capture from a reasoning-capable
// llama-server, trimmed to the same three blocks; it confirms the non-empty
// reasoning_effort_levels list.
//
// neuralwatt/v1_models.json is a capture from https://api.neuralwatt.com/v1/models,
// trimmed to the deepseek-v4.1-flash entry and its top-level metadata shape.

// fixture reads a testdata file.
func fixture(t *testing.T, parts ...string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(append([]string{"testdata"}, parts...)...))
	require.NoError(t, err)
	return data
}

// upstream is a fake inference server. routes maps a path to a fixture body;
// any path not in the map answers 404.
type upstream struct {
	server *httptest.Server
	hits   map[string]int
}

func newUpstream(t *testing.T, routes map[string][]byte) *upstream {
	t.Helper()
	u := &upstream{hits: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		u.hits[r.URL.Path]++
		body, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
	})
	u.server = httptest.NewServer(mux)
	t.Cleanup(u.server.Close)
	return u
}

func (u *upstream) client(t *testing.T) *Client {
	t.Helper()
	base, err := url.Parse(u.server.URL)
	require.NoError(t, err)
	return NewClient(base, config.TimeoutsConfig{}, nil)
}

// clientWithLogger is like client but with the warnings a probe logs for a
// degraded /props captured in log, for tests that assert on them.
func (u *upstream) clientWithLogger(t *testing.T, log *logmon.Monitor) *Client {
	t.Helper()
	base, err := url.Parse(u.server.URL)
	require.NoError(t, err)
	return NewClient(base, config.TimeoutsConfig{}, log)
}

func TestCapcompat_DetectLlamaServer(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "llama-server", "v1_models.json"),
		"/props":     fixture(t, "llama-server", "props.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "model-a")
	require.NoError(t, err)

	assert.Equal(t, hint.LlamaServer, info.Upstream)
	assert.Equal(t, []string{"text"}, info.Capabilities.In)
	assert.Equal(t, []string{"text"}, info.Capabilities.Out)
	assert.True(t, info.Capabilities.Tools)
	assert.Equal(t, 32768, info.Capabilities.Context, "uses the loaded n_ctx, not n_ctx_train")
	assert.False(t, info.Capabilities.Reranker, "reranker is not discoverable")
	assert.False(t, info.DetectedAt.IsZero())
}

func TestCapcompat_DetectLlamaServerVision(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "llama-server", "v1_models.json"),
		"/props":     fixture(t, "llama-server", "props_vision.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "model-a")
	require.NoError(t, err)

	assert.Equal(t, []string{"text", "image"}, info.Capabilities.In)
	assert.Equal(t, []string{"text"}, info.Capabilities.Out)
	assert.False(t, info.Capabilities.Tools, "template reports no tool support")
	assert.Equal(t, 8192, info.Capabilities.Context)
}

// A decision model answers /v1/systemone and generates no text. Only the
// listing says so, through output_modalities; /props looks like a chat model
// and even reports tool support from its chat template.
func TestCapcompat_DetectLlamaServerDecisionModel(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "llama-server", "v1_models_capture_clef.json"),
		"/props":     fixture(t, "llama-server", "props_capture_clef.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "Clef-Flash-Q8_0")
	require.NoError(t, err)

	assert.Equal(t, []string{"text", "image", "video"}, info.Capabilities.In)
	assert.Equal(t, []string{"decisions"}, info.Capabilities.Out)
	assert.False(t, info.Capabilities.Tools, "no text output, so no tool calls")
	assert.Equal(t, 16384, info.Capabilities.Context)
}

// A speech to speech model (LFM3 Audio on build b12063) accepts audio, which
// /props reports, and also speaks, which only the listing's
// output_modalities says. The capture's chat_template is elided and its model
// paths shortened.
func TestCapcompat_DetectLlamaServerAudioOutput(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "llama-server", "v1_models_capture_lfm_audio.json"),
		"/props":     fixture(t, "llama-server", "props_capture_lfm_audio.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "liquidfm-2B")
	require.NoError(t, err)

	assert.Equal(t, hint.LlamaServer, info.Upstream)
	assert.Equal(t, []string{"text", "audio"}, info.Capabilities.In)
	assert.Equal(t, []string{"text", "audio"}, info.Capabilities.Out)
	assert.True(t, info.Capabilities.Tools, "text is still an output, so tools stay")
	assert.Equal(t, 128000, info.Capabilities.Context)
	require.NoError(t, info.Capabilities.Validate())
}

func TestCapcompat_DetectLlamaServerAudioOnlyOutput(t *testing.T) {
	// A speech-only model reports output_modalities ["audio"]. It must not be
	// credited with text, or with tools, which need text out.
	listing := regexp.MustCompile(`"output_modalities": \[[^\]]*\]`).ReplaceAll(
		fixture(t, "llama-server", "v1_models_capture_lfm_audio.json"),
		[]byte(`"output_modalities": ["audio"]`))
	up := newUpstream(t, map[string][]byte{
		"/v1/models": listing,
		"/props":     fixture(t, "llama-server", "props_capture_lfm_audio.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "liquidfm-2B")
	require.NoError(t, err)

	assert.Equal(t, []string{"audio"}, info.Capabilities.Out)
	assert.False(t, info.Capabilities.Tools)
	require.NoError(t, info.Capabilities.Validate())
}

func TestCapcompat_DetectLlamaServerIgnoresUnmappedModalities(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "llama-server", "v1_models.json"),
		"/props":     fixture(t, "llama-server", "props_omni.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "model-a")
	require.NoError(t, err)

	// This fixture reports the three real modality keys plus a made up one.
	// All three map; the unrecognised key must be dropped rather than passed
	// through, where it would fail ModelCapConfig.Validate.
	assert.Equal(t, []string{"text", "image", "audio", "video"}, info.Capabilities.In)
	require.NoError(t, info.Capabilities.Validate())
}

func TestCapcompat_DetectLlamaServerCapture(t *testing.T) {
	// Verbatim from running llama-servers. A text-only build reports all
	// three modality keys as false, which is what confirmed their names.
	//
	// These two files are from different servers, so the only thing the
	// context assertion below shows is that the prober reads /props and not
	// the listing. It is not evidence about any one deployment.
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "llama-server", "v1_models_capture.json"),
		"/props":     fixture(t, "llama-server", "props_capture.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "gemma")
	require.NoError(t, err)

	assert.Equal(t, hint.LlamaServer, info.Upstream)
	assert.Equal(t, []string{"text"}, info.Capabilities.In)
	assert.Equal(t, 220160, info.Capabilities.Context, "context comes from /props")
}

func TestCapcompat_LlamaServerListingNeverUsesTrainingContext(t *testing.T) {
	// A complete capture where the two listing fields disagree: the server
	// loaded 220160 tokens for a model trained at 262144. Nothing may ever
	// advertise the training limit, which is the model's ceiling rather than
	// anything this server will serve.
	var models ModelsResponse
	require.NoError(t, json.Unmarshal(fixture(t, "llama-server", "v1_models_capture_qwen.json"), &models))
	require.Len(t, models.Data, 1)

	entry := models.Data[0]
	require.Equal(t, 220160, int(entry.Meta.NCtx))
	require.Equal(t, 262144, int(entry.Meta.NCtxTrain))
	assert.Equal(t, 220160, entry.ContextTokens())
}

func TestCapcompat_DetectLlamaServerIgnoresListingCapabilities(t *testing.T) {
	// The listing carries an Ollama-style models[] block whose capabilities
	// array says "multimodal" for this model, while /props reports every
	// modality false. /props describes what this server will accept, so it
	// wins and nothing reads that array.
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "llama-server", "v1_models_capture.json"),
		"/props":     fixture(t, "llama-server", "props_capture.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "gemma")
	require.NoError(t, err)
	assert.Equal(t, []string{"text"}, info.Capabilities.In,
		"a multimodal model served without a projector accepts text only")
}

func TestCapcompat_DetectLlamaServerAudioAndVideo(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "llama-server", "v1_models.json"),
		"/props":     fixture(t, "llama-server", "props_omni.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "model-a")
	require.NoError(t, err)

	// Order is fixed so the cached blob is byte-stable across probes.
	assert.Equal(t, []string{"text", "image", "audio", "video"}, info.Capabilities.In)
}

// Builds predating chat_template_caps give no signal for tools. The
// template source is not consulted at all, so the answer is false even
// though this fixture's template mentions tools.
func TestCapcompat_DetectLlamaServerNoTemplateCaps(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "llama-server", "v1_models.json"),
		"/props":     fixture(t, "llama-server", "props_no_template_caps.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "model-a")
	require.NoError(t, err)
	assert.False(t, info.Capabilities.Tools)
	assert.Equal(t, 16384, info.Capabilities.Context)
}

// Newer builds added reasoning_effort_levels, a list, to
// chat_template_caps. The prober must decode the caps without rejecting the
// whole response, and still read the boolean keys from it.
func TestCapcompat_DetectLlamaServerNewBuildProps(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "llama-server", "v1_models.json"),
		"/props":     fixture(t, "llama-server", "props_capture_b12017.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "model-a")
	require.NoError(t, err)

	assert.Equal(t, hint.LlamaServer, info.Upstream)
	assert.Equal(t, []string{"text", "image", "audio", "video"}, info.Capabilities.In)
	assert.Equal(t, []string{"text"}, info.Capabilities.Out)
	assert.True(t, info.Capabilities.Tools, "caps report supports_tools and supports_tool_calls")
	assert.Equal(t, 262144, info.Capabilities.Context)
}

// A /props that is not valid JSON must not fail the probe: the server is
// answering, so the model is usable. Every field reads as its zero value
// and one warning says why; the per-field warnings stay suppressed.
func TestCapcompat_DetectLlamaServerInvalidPropsJSON(t *testing.T) {
	tests := map[string]string{
		"garbage body": "this is not json",
		// gjson can still read fields that appear before a truncation,
		// so these readable fields must not make it into the result.
		"truncated body": `{"modalities": {"vision": true, "audio": true}, "default_generation_settings": {"n_ctx": 4096}`,
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			log := logmon.NewWriter(&buf)
			up := newUpstream(t, map[string][]byte{
				"/v1/models": fixture(t, "llama-server", "v1_models.json"),
				"/props":     []byte(body),
			})

			info, err := Detect(context.Background(), up.clientWithLogger(t, log), "model-a")
			require.NoError(t, err)

			assert.Equal(t, hint.LlamaServer, info.Upstream)
			assert.Equal(t, []string{"text"}, info.Capabilities.In)
			assert.Equal(t, []string{"text"}, info.Capabilities.Out)
			assert.False(t, info.Capabilities.Tools)
			assert.Equal(t, 0, info.Capabilities.Context)
			assert.Contains(t, buf.String(), "not valid JSON")
			assert.NotContains(t, buf.String(), "is not a boolean", "one warning explains the whole body")
		})
	}
}

// A field that is present but of the wrong type logs a WARN and reads as
// its zero value; the rest of the probe continues.
func TestCapcompat_DetectLlamaServerContextWrongType(t *testing.T) {
	var buf bytes.Buffer
	log := logmon.NewWriter(&buf)
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "llama-server", "v1_models.json"),
		"/props":     []byte(`{"modalities":{"vision":true},"default_generation_settings":{"n_ctx":"262144"},"chat_template_caps":{"supports_tools":true,"supports_tool_calls":true}}`),
	})

	info, err := Detect(context.Background(), up.clientWithLogger(t, log), "model-a")
	require.NoError(t, err)

	assert.Equal(t, []string{"text", "image"}, info.Capabilities.In, "the other fields still read")
	assert.True(t, info.Capabilities.Tools)
	assert.Equal(t, 0, info.Capabilities.Context)
	assert.Contains(t, buf.String(), "n_ctx is not a number")
}

// A caps value that is not a boolean logs a WARN and reads as false;
// the rest of the probe continues.
func TestCapcompat_DetectLlamaServerCapsWrongType(t *testing.T) {
	var buf bytes.Buffer
	log := logmon.NewWriter(&buf)
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "llama-server", "v1_models.json"),
		"/props":     []byte(`{"modalities":{},"chat_template_caps":{"supports_tools":"yes","supports_tool_calls":true},"default_generation_settings":{"n_ctx":4096}}`),
	})

	info, err := Detect(context.Background(), up.clientWithLogger(t, log), "model-a")
	require.NoError(t, err)

	assert.False(t, info.Capabilities.Tools)
	assert.Equal(t, 4096, info.Capabilities.Context)
	assert.Contains(t, buf.String(), "supports_tools is not a boolean")
}

// A /props that omits a block entirely: the probe continues, the fields
// read as their zero values, and a warning names the missing block.
func TestCapcompat_DetectLlamaServerNoModalities(t *testing.T) {
	var buf bytes.Buffer
	log := logmon.NewWriter(&buf)
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "llama-server", "v1_models.json"),
		"/props":     []byte(`{"default_generation_settings":{"n_ctx":4096}}`),
	})

	info, err := Detect(context.Background(), up.clientWithLogger(t, log), "model-a")
	require.NoError(t, err)

	assert.Equal(t, []string{"text"}, info.Capabilities.In)
	assert.False(t, info.Capabilities.Tools, "no caps and no template, so no tool signal")
	assert.Equal(t, 4096, info.Capabilities.Context)
	assert.Contains(t, buf.String(), "has no modalities")
}

func TestCapcompat_DetectNestedEffort(t *testing.T) {
	for _, tc := range []struct {
		name, caps string
		supported  bool
		levels     []string
	}{
		{"thinking", `{"thinking":{"supported":true}}`, true, nil},
		{"effort", `{"effort":{"supported":true}}`, true, nil},
		{"levels", `{"effort":{"high":{"supported":true},"medium":{"supported":false},"low":{"supported":true}}}`, true, []string{"low", "high"}},
		{"extended", `{"effort":{"xhigh":{"supported":true},"max":{"supported":true},"medium":{"supported":true}}}`, true, []string{"medium", "max", "xhigh"}},
		{"preserve list", `{"reasoning_efforts":["deep","light"],"effort":{"low":{"supported":true}}}`, true, []string{"deep", "light"}},
		{"off", `{"thinking":{"supported":false},"effort":{"supported":false}}`, false, nil},
		{"invalid", `{"thinking":{"supported":1},"effort":{"high":true,"medium":{"supported":"true"},"other":{"supported":true}}}`, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newUpstream(t, map[string][]byte{
				"/v1/models": []byte(`{"data":[{"id":"other","capabilities":{"reasoning":true}},{"id":"m","context_length":8192,"capabilities":` + tc.caps + `}]}`),
			})
			info, err := Detect(context.Background(), up.client(t), "m")
			require.NoError(t, err)
			assert.Equal(t, 8192, info.Capabilities.Context)
			assert.Equal(t, tc.supported, info.Capabilities.Reasoning)
			assert.Equal(t, tc.levels, info.Capabilities.ReasoningEfforts)
			assert.Equal(t, 1, up.hits["/v1/models"])
		})
	}
}

func TestCapcompat_DetectReasoningMetadata(t *testing.T) {
	t.Run("radiance capabilities", func(t *testing.T) {
		up := newUpstream(t, map[string][]byte{
			"/v1/models": fixture(t, "radiance", "v1_models.json"),
		})
		info, err := Detect(context.Background(), up.client(t), "qwen3.8-27b")
		require.NoError(t, err)
		assert.True(t, info.Capabilities.Reasoning)
		assert.Equal(t, []string{"none", "minimal", "low", "medium", "xhigh"}, info.Capabilities.ReasoningEfforts)
	})

	t.Run("fastflowlm parameter list", func(t *testing.T) {
		up := newUpstream(t, map[string][]byte{
			"/v1/models": fixture(t, "fastflowlm", "v1_models.json"),
		})
		info, err := Detect(context.Background(), up.client(t), "qwen3.5:9b")
		require.NoError(t, err)
		assert.True(t, info.Capabilities.Reasoning)
	})

	t.Run("tensorfold capability flag", func(t *testing.T) {
		up := newUpstream(t, map[string][]byte{
			"/v1/models": fixture(t, "tensorfold", "v1_models.json"),
		})
		info, err := Detect(context.Background(), up.client(t), "qwen3.8-flash-next")
		require.NoError(t, err)
		assert.True(t, info.Capabilities.Reasoning)
	})

	t.Run("halogen levels", func(t *testing.T) {
		up := newUpstream(t, map[string][]byte{
			"/v1/models": fixture(t, "halogen", "v1_models.json"),
			"/health":    fixture(t, "halogen", "health.json"),
		})
		info, err := Detect(context.Background(), up.client(t), "halogen-qwen3.8-flash-next")
		require.NoError(t, err)
		assert.True(t, info.Capabilities.Reasoning)
		assert.Equal(t, []string{"high", "low", "max", "medium", "minimal", "none", "xhigh"}, info.Capabilities.ReasoningEfforts)
	})

	t.Run("halogen listing fills missing health efforts", func(t *testing.T) {
		up := newUpstream(t, map[string][]byte{
			"/v1/models": []byte(`{"object":"list","data":[{"id":"m","owned_by":"halogen","capabilities":{"reasoning":true,"reasoning_efforts":["low","high"]}}]}`),
			"/health":    []byte(`{"context":8192,"supported":["reasoning_effort"],"vision":{"enabled":false}}`),
		})
		info, err := Detect(context.Background(), up.client(t), "m")
		require.NoError(t, err)
		assert.True(t, info.Capabilities.Reasoning)
		assert.Equal(t, []string{"low", "high"}, info.Capabilities.ReasoningEfforts)
	})

	t.Run("halogen listing support without health reasoning", func(t *testing.T) {
		up := newUpstream(t, map[string][]byte{
			"/v1/models": []byte(`{"object":"list","data":[{"id":"m","owned_by":"halogen","capabilities":{"reasoning":true}}]}`),
			"/health":    []byte(`{"context":8192,"vision":{"enabled":false}}`),
		})
		info, err := Detect(context.Background(), up.client(t), "m")
		require.NoError(t, err)
		assert.True(t, info.Capabilities.Reasoning)
		assert.Empty(t, info.Capabilities.ReasoningEfforts)
	})

	t.Run("halogen health efforts win over listing", func(t *testing.T) {
		up := newUpstream(t, map[string][]byte{
			"/v1/models": []byte(`{"object":"list","data":[{"id":"m","owned_by":"halogen","capabilities":{"reasoning":true,"reasoning_efforts":["low","high"]}}]}`),
			"/health":    []byte(`{"context":8192,"supported":["reasoning_effort"],"reasoning_effort_values":["medium","xhigh"],"vision":{"enabled":false}}`),
		})
		info, err := Detect(context.Background(), up.client(t), "m")
		require.NoError(t, err)
		assert.True(t, info.Capabilities.Reasoning)
		assert.Equal(t, []string{"medium", "xhigh"}, info.Capabilities.ReasoningEfforts)
	})

	t.Run("gufo advertises no reasoning metadata", func(t *testing.T) {
		up := newUpstream(t, map[string][]byte{
			"/v1/models": fixture(t, "gufo", "v1_models.json"),
		})
		info, err := Detect(context.Background(), up.client(t), "qwen4-35B-gufo")
		require.NoError(t, err)
		assert.False(t, info.Capabilities.Reasoning)
		assert.Empty(t, info.Capabilities.ReasoningEfforts)
	})

	t.Run("kyojin advertises no reasoning metadata", func(t *testing.T) {
		up := newUpstream(t, map[string][]byte{
			"/v1/models": fixture(t, "yamz", "v1_models.json"),
		})
		info, err := Detect(context.Background(), up.client(t), "qwen-3.8-next-kyojin")
		require.NoError(t, err)
		assert.False(t, info.Capabilities.Reasoning)
		assert.Empty(t, info.Capabilities.ReasoningEfforts)
	})

	t.Run("neuralwatt metadata reasoning", func(t *testing.T) {
		up := newUpstream(t, map[string][]byte{
			"/v1/models": fixture(t, "neuralwatt", "v1_models.json"),
		})
		info, err := Detect(context.Background(), up.client(t), "deepseek-v4.1-flash")
		require.NoError(t, err)
		assert.True(t, info.Capabilities.Reasoning)
		assert.Equal(t, []string{"max", "xhigh", "high", "low", "none"}, info.Capabilities.ReasoningEfforts)
	})

	t.Run("llama-server chat template levels", func(t *testing.T) {
		up := newUpstream(t, map[string][]byte{
			"/v1/models": fixture(t, "llama-server", "v1_models.json"),
			"/props":     fixture(t, "llama-server", "props_capture_gptoss120b.json"),
		})
		info, err := Detect(context.Background(), up.client(t), "model-a")
		require.NoError(t, err)
		assert.True(t, info.Capabilities.Reasoning)
		assert.Equal(t, []string{"minimal", "low", "medium", "high", "xhigh", "max"}, info.Capabilities.ReasoningEfforts)
	})
}

func TestCapcompat_DetectListingNames(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		supported    bool
		levels       []string
	}{
		{"efforts", `"reasoning_efforts":[" light ","deep","light","",7]`, true, []string{"light", "deep"}},
		{"parameters", `"supported_parameters":["temperature",{"name":"tools"},"reasoning"]`, true, nil},
		{"thinking", `"supported_parameters":[false,"THINKING",true]`, true, nil},
		{"nested", `"supported_parameters":[["thinking"],{"name":"reasoning"}],"reasoning_efforts":[true,null,3]`, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newUpstream(t, map[string][]byte{
				"/v1/models": []byte(`{"data":[{"id":"m","context_length":4096,` + tc.fields + `}]}`),
			})
			info, err := Detect(context.Background(), up.client(t), "m")
			require.NoError(t, err)
			assert.Equal(t, 4096, info.Capabilities.Context)
			assert.Equal(t, tc.supported, info.Capabilities.Reasoning)
			assert.Equal(t, tc.levels, info.Capabilities.ReasoningEfforts)
			assert.Equal(t, 1, up.hits["/v1/models"])
		})
	}
	t.Run("sibling", func(t *testing.T) {
		up := newUpstream(t, map[string][]byte{
			"/v1/models": []byte(`{"data":[{"id":"other","supported_parameters":[42],"reasoning_efforts":["high",false]},{"id":"m","context_length":4096}]}`),
		})
		info, err := Detect(context.Background(), up.client(t), "m")
		require.NoError(t, err)
		assert.Equal(t, 4096, info.Capabilities.Context)
		assert.False(t, info.Capabilities.Reasoning)
	})
	var entry ModelEntry
	assert.Error(t, json.Unmarshal([]byte(`{"supported_parameters":"reasoning"}`), &entry))
	assert.Error(t, json.Unmarshal([]byte(`{"id":false,"reasoning_efforts":["high"]}`), &entry))
}

func TestCapcompat_DetectVLLM(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "vllm", "v1_models.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "meta-llama/Llama-3.1-8B-Instruct")
	require.NoError(t, err)

	assert.Equal(t, hint.VLLM, info.Upstream)
	assert.Equal(t, 131072, info.Capabilities.Context)
	assert.Equal(t, []string{"text"}, info.Capabilities.In)
	assert.Equal(t, []string{"text"}, info.Capabilities.Out)
	assert.False(t, info.Capabilities.Tools, "vllm exposes nothing about tool support")
	assert.Equal(t, 0, up.hits["/props"], "vllm has no /props to read")
}

func TestCapcompat_DetectEffortLists(t *testing.T) {
	for _, tt := range []struct {
		name, fields string
		want         []string
	}{
		{"router", `"reasoning":{"supported_efforts":["low","medium","high"]}`, []string{"low", "medium", "high"}},
		{"options", `"reasoning_options":[{"type":"budget","values":["auto"]},false,{"type":"effort","values":[" "]},{"type":"effort","values":[" light ","deep","light","",7]}]`, []string{"light", "deep"}},
		{"prefer router", `"reasoning":{"supported_efforts":["none","xhigh"]},"reasoning_options":[{"type":"effort","values":["low"]}]`, []string{"none", "xhigh"}},
		{"empty router", `"reasoning":{"supported_efforts":[" "]},"reasoning_options":[{"type":"effort","values":["low"]}]`, []string{"low"}},
		{"existing levels", `"reasoning_efforts":["high"],"reasoning":{"supported_efforts":["low"]}`, []string{"high"}},
		{"provider levels", `"capabilities":{"reasoning_efforts":["medium"]},"reasoning_options":[{"type":"effort","values":["high"]}]`, []string{"medium"}},
		{"unrelated option", `"reasoning_options":[{"type":"budget","values":["auto"]}]`, nil},
		{"no levels", `"reasoning":{"mandatory":false}`, nil},
		{"malformed", `"reasoning":true,"reasoning_options":"auto"`, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			up := newUpstream(t, map[string][]byte{
				"/v1/models": []byte(`{"data":[{"id":"other","context_length":2048,"reasoning":{"supported_efforts":["other"]}},{"id":"m","context_length":8192,` + tt.fields + `}]}`),
			})
			info, err := Detect(context.Background(), up.client(t), "m")
			require.NoError(t, err)
			assert.Equal(t, 8192, info.Capabilities.Context)
			assert.Equal(t, tt.want, info.Capabilities.ReasoningEfforts)
			assert.Equal(t, len(tt.want) > 0, info.Capabilities.Reasoning)
			assert.Equal(t, 1, up.hits["/v1/models"])
		})
	}
}

func TestCapcompat_DetectVLLMCapture(t *testing.T) {
	// Verbatim from a running vLLM. Note the served id differs from root,
	// which is the checkpoint path, and parent is JSON null rather than
	// absent: this is a base model, not an adapter.
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "vllm", "v1_models_capture.json"),
	})

	t.Run("exact served name", func(t *testing.T) {
		info, err := Detect(context.Background(), up.client(t), "qwen3-4b-vllm")
		require.NoError(t, err)

		assert.Equal(t, hint.VLLM, info.Upstream)
		assert.Equal(t, 40960, info.Capabilities.Context)
		assert.Equal(t, []string{"text"}, info.Capabilities.In)
		assert.Equal(t, []string{"text"}, info.Capabilities.Out)
		assert.False(t, info.Capabilities.Tools, "vllm exposes nothing about tool support")
		assert.Equal(t, 0, up.hits["/props"], "vllm has no /props to read")
	})

	t.Run("llama-swap model id that vllm does not know", func(t *testing.T) {
		// A model llama-swap calls something else, with no useModelName set.
		// parent is null, so this entry is still the base model to read.
		info, err := Detect(context.Background(), up.client(t), "my-local-name")
		require.NoError(t, err)
		assert.Equal(t, 40960, info.Capabilities.Context)
	})
}

func TestCapcompat_VLLMNullParentIsNotAnAdapter(t *testing.T) {
	// vLLM sends parent as JSON null for a base model. Decoding that into a
	// string has to leave it empty, or Find would treat every base model as
	// an adapter and skip it.
	var models ModelsResponse
	require.NoError(t, json.Unmarshal(fixture(t, "vllm", "v1_models_capture.json"), &models))
	require.Len(t, models.Data, 1)
	assert.Empty(t, models.Data[0].Parent)
	assert.Equal(t, "/models/qwen-4b", models.Data[0].Root)
}

func TestCapcompat_VLLMSkipsLoRAAdapters(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "vllm", "v1_models_lora.json"),
	})

	t.Run("unknown name falls back to the base model", func(t *testing.T) {
		info, err := Detect(context.Background(), up.client(t), "a-name-vllm-never-heard-of")
		require.NoError(t, err)
		assert.Equal(t, 131072, info.Capabilities.Context,
			"the adapter is listed first but its max_model_len is not the base model's")
	})

	t.Run("exact adapter name is honoured", func(t *testing.T) {
		info, err := Detect(context.Background(), up.client(t), "sql-lora")
		require.NoError(t, err)
		assert.Equal(t, 4096, info.Capabilities.Context)
	})
}

func TestCapcompat_DetectGufo(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "gufo", "v1_models.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "qwen4-35B-gufo")
	require.NoError(t, err)

	assert.Equal(t, hint.Gufo, info.Upstream)
	assert.Equal(t, 1048576, info.Capabilities.Context)
	assert.Equal(t, []string{"text"}, info.Capabilities.In)
	assert.Equal(t, []string{"text"}, info.Capabilities.Out)
	assert.False(t, info.Capabilities.Tools, "gufo exposes nothing about tool support in /v1/models")
	assert.Equal(t, 0, up.hits["/props"], "gufo has no /props to read")
	require.NoError(t, info.Capabilities.Validate())
}

func TestCapcompat_DetectRadiance(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "radiance", "v1_models.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "qwen35")
	require.NoError(t, err)

	assert.Equal(t, hint.Radiance, info.Upstream)
	assert.Equal(t, 200000, info.Capabilities.Context)
	assert.Equal(t, 0, up.hits["/props"], "radiance has no /props to read")
	require.NoError(t, info.Capabilities.Validate())
}

func TestCapcompat_DetectHipfire(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "hipfire", "v1_models.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "deepseek-v4-flash-mtp.mq2lloyd")
	require.NoError(t, err)
	assert.Equal(t, hint.Hipfire, info.Upstream)
	assert.Zero(t, info.Capabilities.Context, "Hipfire does not publish the loaded context")
	assert.Equal(t, []string{"text"}, info.Capabilities.In)
	assert.Equal(t, []string{"text"}, info.Capabilities.Out)
	assert.False(t, info.Capabilities.Tools, "tool support is not advertised by the listing")
	assert.Len(t, up.hits, 1, "only /v1/models is needed")
	require.NoError(t, info.Capabilities.Validate())
}

func TestCapcompat_DetectFastFlowLM(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "fastflowlm", "v1_models.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "qwen3.5:9b")
	require.NoError(t, err)

	assert.Equal(t, hint.FastFlowLM, info.Upstream)
	assert.True(t, info.Upstream.Known())
	assert.Equal(t, 8192, info.Capabilities.Context)
	assert.Equal(t, []string{"text"}, info.Capabilities.In)
	assert.Equal(t, []string{"text"}, info.Capabilities.Out)
	assert.Len(t, up.hits, 1, "only /v1/models is needed")
	require.NoError(t, info.Capabilities.Validate())
}

func TestCapcompat_DetectFastFlowLMWithoutContext(t *testing.T) {
	// Before FastFlowLM 35fe4252, the listing included owned_by but no context length.
	up := newUpstream(t, map[string][]byte{
		"/v1/models": []byte(`{"object":"list","data":[{"id":"qwen3.5:9b","object":"model","owned_by":"FastFlowLM"}]}`),
	})

	info, err := Detect(context.Background(), up.client(t), "qwen3.5:9b")
	require.NoError(t, err)

	assert.Equal(t, hint.FastFlowLM, info.Upstream)
	assert.Zero(t, info.Capabilities.Context)
	assert.Len(t, up.hits, 1, "only /v1/models is needed")
}

func TestCapcompat_DetectYamz(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "yamz", "v1_models.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "qwen-3.8-next-kyojin")
	require.NoError(t, err)

	assert.Equal(t, hint.Kyojin, info.Upstream, "kyojin lists its models as owned_by yamz")
	assert.Equal(t, 262144, info.Capabilities.Context)
	assert.Equal(t, []string{"text"}, info.Capabilities.In)
	assert.Equal(t, []string{"text"}, info.Capabilities.Out)
	assert.False(t, info.Capabilities.Tools, "yamz exposes nothing about tool support in /v1/models")
	require.NoError(t, info.Capabilities.Validate())
}

func TestCapcompat_DetectTensorFold(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "tensorfold", "v1_models.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "qwen3.8-flash-next")
	require.NoError(t, err)

	assert.Equal(t, hint.TensorFold, info.Upstream, "tensorfold lists its models as owned_by tensorfold")
	assert.Equal(t, 262144, info.Capabilities.Context)
	assert.Equal(t, []string{"text"}, info.Capabilities.In)
	assert.Equal(t, []string{"text"}, info.Capabilities.Out)
	assert.False(t, info.Capabilities.Tools, "the capabilities object is not read")
	assert.Len(t, up.hits, 1, "only /v1/models is needed")
	require.NoError(t, info.Capabilities.Validate())
}

func TestCapcompat_DetectTensorFoldWithoutContext(t *testing.T) {
	// A build that leaves the window unspecified omits both context fields;
	// the owner match must still name it.
	up := newUpstream(t, map[string][]byte{
		"/v1/models": []byte(`{"object":"list","data":[{"id":"m","object":"model","owned_by":"tensorfold"}]}`),
	})

	info, err := Detect(context.Background(), up.client(t), "m")
	require.NoError(t, err)

	assert.Equal(t, hint.TensorFold, info.Upstream)
	assert.Zero(t, info.Capabilities.Context, "a listing without a window advertises none")
	require.NoError(t, info.Capabilities.Validate())
}

// crucible/v1_models.json is a Crucible 0.46.8 nemochonk /v1/models capture.
// A synthetic variant enables the explicit vision flag.
func TestCapcompat_DetectCrucible(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "crucible", "v1_models.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "nemochonk")
	require.NoError(t, err)

	assert.Equal(t, hint.Crucible, info.Upstream)
	assert.True(t, info.Upstream.Known())
	assert.Equal(t, 1048576, info.Capabilities.Context)
	assert.Equal(t, []string{"text"}, info.Capabilities.In)
	assert.Equal(t, []string{"text"}, info.Capabilities.Out)
	assert.False(t, info.Capabilities.Tools, "Crucible does not report tool support in /v1/models")
	assert.False(t, info.Capabilities.SupportsReasoning(), "enable_thinking is a sampling default, not a reported capability")
	assert.Len(t, up.hits, 1, "only /v1/models is needed")
	require.NoError(t, info.Capabilities.Validate())
}

func TestCapcompat_DetectCrucibleVision(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": []byte(`{"object":"list","data":[{"id":"m","owned_by":"crucible","context_length":8192,"capabilities":{"vision":true}}]}`),
	})

	info, err := Detect(context.Background(), up.client(t), "m")
	require.NoError(t, err)

	assert.Equal(t, hint.Crucible, info.Upstream)
	assert.Equal(t, []string{"text", "image"}, info.Capabilities.In)
	assert.Equal(t, 8192, info.Capabilities.Context)
	require.NoError(t, info.Capabilities.Validate())
}

func TestCapcompat_DetectOneCatRT(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "onecat", "v1_models.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "qwen4")
	require.NoError(t, err)

	assert.Equal(t, hint.VLLM, info.Upstream, "1CatRT lists its models as owned_by 1cat-vllm")
	assert.Equal(t, 1048576, info.Capabilities.Context, "max_model_len is the KV-resolved limit")
	assert.Equal(t, []string{"text"}, info.Capabilities.In)
	assert.Equal(t, []string{"text"}, info.Capabilities.Out)
	assert.False(t, info.Capabilities.Tools, "1cat-vllm exposes nothing about tool support in /v1/models")
	require.NoError(t, info.Capabilities.Validate())
}

func TestCapcompat_DetectHalogen(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "halogen", "v1_models.json"),
		"/health":    fixture(t, "halogen", "health.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "halogen-qwen3.8-flash-next")
	require.NoError(t, err)

	assert.Equal(t, hint.Halogen, info.Upstream)
	assert.Equal(t, []string{"text", "image"}, info.Capabilities.In, "this build has a vision tower")
	assert.Equal(t, []string{"text"}, info.Capabilities.Out)
	assert.True(t, info.Capabilities.Tools)
	assert.Equal(t, 262144, info.Capabilities.Context)
	assert.False(t, info.Capabilities.Reranker, "not reported anywhere")
	require.NoError(t, info.Capabilities.Validate())
}

func TestCapcompat_DetectHalogenVisionDisabled(t *testing.T) {
	// The real capture with the vision tower turned off. Images are off
	// unless the server is started with one, so this is the default build.
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "halogen", "v1_models.json"),
		"/health":    fixture(t, "halogen", "health_no_vision.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "halogen-qwen3.8-flash-next")
	require.NoError(t, err)

	assert.Equal(t, []string{"text"}, info.Capabilities.In)
	assert.True(t, info.Capabilities.Tools)
	assert.Equal(t, 262144, info.Capabilities.Context)
}

func TestCapcompat_DetectHalogenWithoutToolSignals(t *testing.T) {
	// The real capture with the supported list and the tool-call block
	// removed, standing in for a build that publishes neither.
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "halogen", "v1_models.json"),
		"/health":    fixture(t, "halogen", "health_no_tools.json"),
	})

	info, err := Detect(context.Background(), up.client(t), "halogen-qwen3.8-flash-next")
	require.NoError(t, err)

	assert.False(t, info.Capabilities.Tools, "nothing in /health claims tool support")
	assert.Equal(t, 262144, info.Capabilities.Context)
}

func TestCapcompat_DetectHalogenFallsBackToListingContext(t *testing.T) {
	// A build whose /health omits context still has three names for it in
	// the model listing.
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "halogen", "v1_models.json"),
		"/health":    []byte(`{"status":"ok","vision":{"enabled":false},"supported":["tools"]}`),
	})

	info, err := Detect(context.Background(), up.client(t), "halogen-qwen3.8-flash-next")
	require.NoError(t, err)
	assert.Equal(t, 262144, info.Capabilities.Context)
}

func TestCapcompat_DetectHalogenHealthUnreachable(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "halogen", "v1_models.json"),
	})

	_, err := Detect(context.Background(), up.client(t), "halogen-qwen3.8-flash-next")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "halogen")
}

func TestCapcompat_DetectOptionalLimits(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		want       int
	}{
		{"sibling", `{"id":"other","context_length":"auto"},{"id":"m","context_length":4096}`, 4096},
		{"length", `{"id":"m","context_length":"auto","max_context":8192}`, 8192},
		{"max length", `{"id":"m","max_model_len":false,"context_length":4096}`, 4096},
		{"max context", `{"id":"m","max_context":1.5,"meta":{"n_ctx":2048}}`, 2048},
		{"loaded", `{"id":"m","context_length":4096,"meta":{"n_ctx":{},"n_ctx_train":65536}}`, 4096},
		{"training", `{"id":"m","meta":{"n_ctx":2048,"n_ctx_train":"unknown"}}`, 2048},
		{"overflow", `{"id":"m","max_model_len":18446744073709551616,"context_length":4096}`, 4096},
		{"numeric string", `{"id":"m","max_model_len":"7214","context_length":4096}`, 4096},
		{"no loaded limit", `{"id":"m","context_length":"auto","meta":{"n_ctx_train":65536}}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newUpstream(t, map[string][]byte{"/v1/models": []byte(`{"data":[` + tc.data + `]}`)})
			info, err := Detect(context.Background(), up.client(t), "m")
			if tc.want == 0 {
				require.ErrorIs(t, err, ErrUnsupportedUpstream)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, info.Capabilities.Context)
			assert.Equal(t, 1, up.hits["/v1/models"])
		})
	}
	var models ModelsResponse
	assert.Error(t, json.Unmarshal([]byte(`{"data":[{"id":false,"context_length":4096}]}`), &models))
}

func TestCapcompat_ModelEntryContextTokens(t *testing.T) {
	// Servers spell the context length differently, and n_ctx_train is the
	// training limit rather than the loaded window, so it is never used.
	tests := []struct {
		name  string
		entry ModelEntry
		want  int
	}{
		{"max_model_len wins", ModelEntry{MaxModelLen: 1, ContextLength: 2}, 1},
		{"context_length next", ModelEntry{ContextLength: 2}, 2},
		{"max_context after context_length", ModelEntry{MaxContext: 4, ContextLength: 2}, 2},
		{"max_context next", ModelEntry{MaxContext: 4}, 4},
		{"meta n_ctx last", func() ModelEntry {
			var e ModelEntry
			e.Meta.NCtx = 3
			return e
		}(), 3},
		{"n_ctx_train is never used", func() ModelEntry {
			var e ModelEntry
			e.Meta.NCtxTrain = 999
			return e
		}(), 0},
		{"negative loaded context is unavailable", func() ModelEntry {
			var e ModelEntry
			e.Meta.NCtx = -1
			return e
		}(), 0},
		{"nothing reported", ModelEntry{}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.entry.ContextTokens())
		})
	}
}

func TestCapcompat_DetectContextWindow(t *testing.T) {
	for _, tt := range []struct {
		name, data string
		want       int
	}{
		{"window only", `{"id":"m","context_window":7214}`, 7214},
		{"selected entry", `{"id":"other","context_length":2048},{"id":"m","context_window":7214}`, 7214},
		{"max model length", `{"id":"m","max_model_len":4096,"context_window":7214}`, 4096},
		{"length", `{"id":"m","context_length":4096,"context_window":7214}`, 4096},
		{"max context", `{"id":"m","max_context":4096,"context_window":7214}`, 4096},
		{"loaded", `{"id":"m","meta":{"n_ctx":4096},"context_window":7214}`, 4096},
		{"unavailable loaded context", `{"id":"m","meta":{"n_ctx":-1},"context_window":7214}`, 7214},
		{"ignore malformed sibling", `{"id":"other","context_window":"auto"},{"id":"m","context_length":4096}`, 4096},
		{"ignore malformed fallback", `{"id":"m","context_length":4096,"context_window":1.5}`, 4096},
		{"training only", `{"id":"m","meta":{"n_ctx_train":65536}}`, 0},
		{"nested metadata", `{"id":"m","meta":{"llamaswap":{"context_window":7214}}}`, 0},
		{"negative", `{"id":"m","context_window":-1}`, 0},
		{"zero", `{"id":"m","context_window":0}`, 0},
		{"string", `{"id":"m","context_window":"7214"}`, 0},
		{"fractional", `{"id":"m","context_window":7214.5}`, 0},
		{"overflow", `{"id":"m","context_window":18446744073709551616}`, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			up := newUpstream(t, map[string][]byte{
				"/v1/models": []byte(`{"object":"list","data":[` + tt.data + `]}`),
			})
			info, err := Detect(context.Background(), up.client(t), "m")
			if tt.want == 0 {
				require.ErrorIs(t, err, ErrUnsupportedUpstream)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, hint.OpenAICompatible, info.Upstream)
			assert.Equal(t, tt.want, info.Capabilities.Context)
			assert.Equal(t, []string{"text"}, info.Capabilities.In)
			assert.False(t, info.Capabilities.Tools)
		})
	}
}

func TestCapcompat_DetectUnsupportedUpstream(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "unsupported_v1_models.json"),
	})

	_, err := Detect(context.Background(), up.client(t), "model-a")
	require.ErrorIs(t, err, ErrUnsupportedUpstream)
	assert.Contains(t, err.Error(), "some-other-server")
}

func TestCapcompat_DetectEmptyListing(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": []byte(`{"object":"list","data":[]}`),
	})

	_, err := Detect(context.Background(), up.client(t), "model-a")
	require.ErrorIs(t, err, ErrUnsupportedUpstream)
	assert.Contains(t, err.Error(), "unknown")
}

func TestCapcompat_DetectModelListUnreachable(t *testing.T) {
	up := newUpstream(t, map[string][]byte{})

	_, err := Detect(context.Background(), up.client(t), "model-a")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrUnsupportedUpstream,
		"a server that will not answer is a different problem from one that is unsupported")
	assert.Contains(t, err.Error(), "404")
}

func TestCapcompat_DetectPropsUnreachable(t *testing.T) {
	up := newUpstream(t, map[string][]byte{
		"/v1/models": fixture(t, "llama-server", "v1_models.json"),
	})

	_, err := Detect(context.Background(), up.client(t), "model-a")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "llama-server")
}

func TestCapcompat_ClientJoinsBasePathPrefix(t *testing.T) {
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Write(fixture(t, "llama-server", "v1_models.json"))
	}))
	defer server.Close()

	base, err := url.Parse(server.URL + "/upstream/prefix")
	require.NoError(t, err)

	var models ModelsResponse
	require.NoError(t, NewClient(base, config.TimeoutsConfig{}, nil).GetJSON(context.Background(), "/v1/models", &models))
	assert.Equal(t, "/upstream/prefix/v1/models", gotPath)
}

func TestCapcompat_ClientSendsHeaders(t *testing.T) {
	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer server.Close()

	base, err := url.Parse(server.URL)
	require.NoError(t, err)
	c := NewClient(base, config.TimeoutsConfig{}, nil)
	c.SetHeader("Authorization", "Bearer secret")

	var models ModelsResponse
	require.NoError(t, c.GetJSON(context.Background(), "/v1/models", &models))
	assert.Equal(t, "Bearer secret", gotAuth)
}

func TestCapcompat_ModelsResponseFind(t *testing.T) {
	models := ModelsResponse{Data: []ModelEntry{
		{ID: "adapter", Parent: "base", MaxModelLen: 1},
		{ID: "base", MaxModelLen: 2},
	}}

	tests := []struct {
		name   string
		search string
		wantID string
	}{
		{"exact match wins", "adapter", "adapter"},
		{"exact base match", "base", "base"},
		{"unknown name skips adapters", "unknown", "base"},
		{"empty name skips adapters", "", "base"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entry, found := models.Find(tt.search)
			require.True(t, found)
			assert.Equal(t, tt.wantID, entry.ID)
		})
	}

	t.Run("no entries", func(t *testing.T) {
		_, found := ModelsResponse{}.Find("anything")
		assert.False(t, found)
	})

	t.Run("only adapters falls back to the first entry", func(t *testing.T) {
		only := ModelsResponse{Data: []ModelEntry{{ID: "a", Parent: "gone"}}}
		entry, found := only.Find("unknown")
		require.True(t, found)
		assert.Equal(t, "a", entry.ID)
	})
}
