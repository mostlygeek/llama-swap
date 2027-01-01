package usage

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUsage_ReadResults_Fixtures(t *testing.T) {
	image, video := hint.TaskImageGeneration, hint.TaskVideoGeneration
	for _, tt := range []struct {
		fixture string
		task    hint.Task
		want    store.TaskResults
	}{
		{"radiance_images_generations", image, store.ImageResults{Count: 1, Width: 512, Height: 512}},
		{"sdcpp_images_generations", image, store.ImageResults{Count: 1, Width: 512, Height: 512, Steps: 12}},
		// The prompt has a line that looks like the number of steps.
		{"sdcpp_images_generations_multi", image, store.ImageResults{Count: 2, Width: 320, Height: 256, Steps: 12}},
		{"sdcpp_sdapi_txt2img", image, store.ImageResults{Count: 1, Width: 512, Height: 512, Steps: 4}},
		{"sdcpp_job_img_gen", image, store.ImageResults{Count: 1, Width: 512, Height: 512, Steps: 4}},
		{"sdcpp_job_vid_gen", video, store.VideoResults{Width: 512, Height: 320, Steps: 4, Frames: 25, FPS: 24, Seconds: 1.04}},
		{"radiance_video", video, store.VideoResults{Width: 512, Height: 320, Steps: 8, Seconds: 1.04}},
	} {
		t.Run(tt.fixture, func(t *testing.T) {
			body, err := os.ReadFile(filepath.Join("testdata", "results", tt.fixture+".json"))
			require.NoError(t, err)
			assert.Equal(t, tt.want, ReadResults(tt.task, body))
		})
	}
}

func TestUsage_ReadResults_Embedding(t *testing.T) {
	want := store.EmbeddingResults{Count: 2, Dimensions: 4}
	assert.Equal(t, want, ReadResults(hint.TaskEmbedding, []byte(`{"data":[{"embedding":[1,2,3,4]},{"embedding":[1,2,3,4]}]}`)))
	// 16 bytes, which is 4 floats
	assert.Equal(t, want, ReadResults(hint.TaskEmbedding, []byte(`{"data":[{"embedding":"AAAAAAAAAAAAAAAAAAAAAA=="},{"embedding":"AAAAAAAAAAAAAAAAAAAAAA=="}]}`)))
}

func TestUsage_ReadResults_LeavesOutUnknown(t *testing.T) {
	for name, tt := range map[string]struct {
		task hint.Task
		body string
		want store.TaskResults
	}{
		"other task":              {hint.TaskChat, `{"data":[{}],"size":"512x512"}`, nil},
		"not JSON":                {hint.TaskImageGeneration, `oops`, nil},
		"image by URL":            {hint.TaskImageGeneration, `{"data":[{"url":"http://x/y.png"}]}`, store.ImageResults{Count: 1}},
		"not a PNG":               {hint.TaskImageGeneration, `{"images":["/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDAAgGBgcG"]}`, store.ImageResults{Count: 1}},
		"PNG cut off at 22 bytes": {hint.TaskImageGeneration, `{"images":["iVBORw0KGgoAAAANSUhEUgAAAgAAAA=="]}`, store.ImageResults{Count: 1}},
		"PNG cut off at 23 bytes": {hint.TaskImageGeneration, `{"images":["iVBORw0KGgoAAAANSUhEUgAAAgAAAAE="]}`, store.ImageResults{Count: 1}},
		"automatic size":          {hint.TaskImageGeneration, `{"data":[{}],"size":"auto"}`, store.ImageResults{Count: 1}},
		"not a number":            {hint.TaskVideoGeneration, `{"seconds":"NaN","steps_total":"Inf"}`, nil},
		"cut off after the height": {hint.TaskImageGeneration,
			`{"size":"512x320","data":[{"generation_info":"var {\n    height = 320\n    steps = 4\n    width = 51"}]}`,
			store.ImageResults{Count: 1, Width: 512, Height: 320, Steps: 4}},
		"cut off": {hint.TaskVideoGeneration, `{"result":{"generation_info":"var {\n    height = 320\n    steps = 4\n    width = 51"}}`,
			store.VideoResults{Steps: 4}},
	} {
		assert.Equal(t, tt.want, ReadResults(tt.task, []byte(tt.body)), name)
	}
}
