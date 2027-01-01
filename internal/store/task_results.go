package store

import (
	"encoding/json"

	"github.com/mostlygeek/llama-swap/internal/hint"
)

// TaskResults is what a task made, in the type for its kind of task:
// ImageResults, VideoResults or EmbeddingResults. It is nil if nothing is
// known. In each type a zero means that the server did not report it.
type TaskResults interface{ taskResults() }

// ImageResults has the size of the first image. Width and height are pixels.
type ImageResults struct {
	Count  int `json:"count,omitempty"`
	Width  int `json:"width,omitempty"`
	Height int `json:"height,omitempty"`
	Steps  int `json:"steps,omitempty"` // sampling steps
}

// VideoResults describes one video. Width and height are pixels.
type VideoResults struct {
	Width   int     `json:"width,omitempty"`
	Height  int     `json:"height,omitempty"`
	Steps   int     `json:"steps,omitempty"` // sampling steps
	Frames  int     `json:"frames,omitempty"`
	FPS     float64 `json:"fps,omitempty"`
	Seconds float64 `json:"seconds,omitempty"`
}

type EmbeddingResults struct {
	Count      int `json:"count,omitempty"`
	Dimensions int `json:"dimensions,omitempty"` // length of one embedding
}

func (ImageResults) taskResults()     {}
func (VideoResults) taskResults()     {}
func (EmbeddingResults) taskResults() {}

// UnmarshalTaskResults reads the JSON of the type that belongs to task. Tasks
// without a type have no results.
func UnmarshalTaskResults(task string, data []byte) (TaskResults, error) {
	switch hint.Task(task) {
	case hint.TaskImageGeneration, hint.TaskImageEdit:
		return unmarshalResults[ImageResults](data)
	case hint.TaskVideoGeneration:
		return unmarshalResults[VideoResults](data)
	case hint.TaskEmbedding:
		return unmarshalResults[EmbeddingResults](data)
	}
	return nil, nil
}

func unmarshalResults[T TaskResults](data []byte) (TaskResults, error) {
	var r T
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	return r, nil
}
