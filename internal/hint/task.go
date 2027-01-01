package hint

// Task is the kind of inference a request performs. It is derived from the
// endpoint path and stored with each activity record.
type Task string

const (
	TaskUnknown         Task = ""
	TaskChat            Task = "chat" // chat and text completion endpoints
	TaskEmbedding       Task = "embedding"
	TaskRerank          Task = "rerank"
	TaskTokenCount      Task = "token_count"
	TaskImageGeneration Task = "image_generation"
	TaskImageEdit       Task = "image_edit"
	TaskVideoGeneration Task = "video_generation"
	TaskSpeech          Task = "speech"
	TaskTranscription   Task = "transcription"
	TaskDecision        Task = "decision"
	TaskAudio           Task = "audio"
	TaskRealtime        Task = "realtime" // a /v1/realtime websocket session
)

// TaskStatus is where a task is in its life. Most tasks are recorded when they
// end. Background jobs are recorded when they are created and then updated.
type TaskStatus string

const (
	StatusQueued    TaskStatus = "queued"
	StatusRunning   TaskStatus = "running"
	StatusCompleted TaskStatus = "completed"
	StatusFailed    TaskStatus = "failed"
	StatusCancelled TaskStatus = "cancelled"
	// StatusInterrupted tasks were lost before they ended, for example
	// because their model was unloaded or llama-swap stopped.
	StatusInterrupted TaskStatus = "interrupted"
)
