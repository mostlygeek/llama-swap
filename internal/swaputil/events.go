package swaputil

import "time"

const ProcessStateChangeEventID = 0x01
const ConfigFileChangedEventID = 0x03
const ActivityLogEventID = 0x05
const ModelPreloadedEventID = 0x06
const InFlightRequestsEventID = 0x07
const ProfileChangedEventID = 0x08
const ModelCapabilitiesChangedEventID = 0x09
const ProcessLoadingEventID = 0x0A
const InferencePausedEventID = 0x0B
const UpstreamDetectedEventID = 0x0C
const PeerCatalogChangedEventID = 0x0D

// ProcessStateChangeEvent is emitted whenever a process transitions between
// lifecycle states. States are carried as strings so this package stays a leaf
// (no import of internal/process).
type ProcessStateChangeEvent struct {
	ProcessName string
	OldState    string
	NewState    string
}

func (e ProcessStateChangeEvent) Type() uint32 {
	return ProcessStateChangeEventID
}

type ReloadingState int

const (
	ReloadingStateStart ReloadingState = iota
	ReloadingStateEnd
)

// ProcessLoadingEvent is emitted while a process is starting, each time its
// upstream reports new loading progress through the health check endpoint.
type ProcessLoadingEvent struct {
	ProcessName string
	// Progress is the fraction loaded, from 0 to 1, or nil if not reported.
	Progress *float64
	Message  string
}

func (e ProcessLoadingEvent) Type() uint32 {
	return ProcessLoadingEventID
}

type ConfigFileChangedEvent struct {
	State ReloadingState
}

func (e ConfigFileChangedEvent) Type() uint32 {
	return ConfigFileChangedEventID
}

type ModelPreloadedEvent struct {
	ModelName string
	Success   bool
}

func (e ModelPreloadedEvent) Type() uint32 {
	return ModelPreloadedEventID
}

type InFlightRequestsEvent struct {
	Operation string                 `json:"operation"`
	Requests  []InflightRequestEntry `json:"requests,omitempty"`
	Request   *InflightRequestEntry  `json:"request,omitempty"`
	ID        string                 `json:"id,omitempty"`
}

func (e InFlightRequestsEvent) Type() uint32 {
	return InFlightRequestsEventID
}

type InflightRequestEntry struct {
	ID          string            `json:"id"`
	Timestamp   time.Time         `json:"timestamp"`
	Model       string            `json:"model"`
	ReqPath     string            `json:"req_path"`
	Method      string            `json:"method"`
	ReqHeaders  map[string]string `json:"req_headers"`
	RemoteIP    string            `json:"remote_ip"`
	RespHeaders map[string]string `json:"resp_headers"`
	RespBytes   int64             `json:"resp_bytes"`
	ElapsedMs   int64             `json:"elapsed_ms"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	// Job is set when the entry is a background job rather than an open
	// request. It must not be modified once shared.
	Job *InflightJob `json:"job,omitempty"`
}

// InflightJob describes work that continues after its request was answered.
type InflightJob struct {
	ID string `json:"id"`
	// State is "queued", "running", or "completed" while the job's result
	// waits to be downloaded.
	State string `json:"state"`
	// Progress is a percentage, nil when the server does not report one.
	Progress *int `json:"progress,omitempty"`
}

type ProfileChangedEvent struct {
	Active string
}

func (e ProfileChangedEvent) Type() uint32 {
	return ProfileChangedEventID
}

// ModelCapabilitiesChangedEvent is emitted when capability discovery changes
// what a model advertises. Discovery has to wait for the upstream to answer,
// so it finishes well after the process reported itself ready, and the model
// listing pushed on that state change is already stale by then. Without this
// the UI shows the pre-discovery view until something else makes it re-read.
type ModelCapabilitiesChangedEvent struct {
	ModelID string
}

func (e ModelCapabilitiesChangedEvent) Type() uint32 {
	return ModelCapabilitiesChangedEventID
}

// InferencePausedEvent is emitted when inference is paused or resumed.
// ModelID is empty for a global pause or resume.
type InferencePausedEvent struct {
	Paused  bool
	ModelID string
}

func (e InferencePausedEvent) Type() uint32 {
	return InferencePausedEventID
}

// PeerCatalogChangedEvent is emitted when catalog discovery changes the
// models a peer provides, so model listings are pushed again.
type PeerCatalogChangedEvent struct {
	PeerID string
}

func (e PeerCatalogChangedEvent) Type() uint32 {
	return PeerCatalogChangedEventID
}
