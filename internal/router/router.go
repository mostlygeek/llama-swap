package router

import (
	"context"
	"net/http"
	"time"

	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// Eviction describes what starting a model would stop right now. It is an
// alias for scheduler.Eviction so callers need not import the scheduler.
type Eviction = scheduler.Eviction

var (
	ErrNoRouterFound     = swaputil.ErrNoRouterFound
	ErrNoPeerModelFound  = swaputil.ErrNoPeerModelFound
	ErrNoLocalModelFound = swaputil.ErrNoLocalModelFound
)

type Router interface {
	// Shutdown blocks until the router has shutdown returning nil
	// when the router has shutdown successfully.
	//
	// timeout controls how long to wait for inflight requests to finish. After
	// the timeout all inflight requests will be cancelled.
	Shutdown(timeout time.Duration) error

	// ServeHTTP implements the http.Handler and requests coming in will
	// trigger any model swapping and routing logic.
	ServeHTTP(http.ResponseWriter, *http.Request)

	// Handles reports whether this router can serve requests for the given model.
	Handles(model string) bool
}

// PeerRouter is a Router that forwards to remote peers and reports the state
// of model discovery from their catalogs.
type PeerRouter interface {
	Router

	// CatalogStatus returns the discovery status of each peer with a
	// catalog, sorted by peer ID.
	CatalogStatus() []PeerCatalogStatus

	// RefreshCatalog fetches a peer's catalog now and waits for the result.
	// It reports false without fetching when the peer has no model
	// discovery, and returns ErrPeerNotFound for an unknown peer.
	RefreshCatalog(ctx context.Context, peerID string) (bool, error)
}

// LocalRouter is a Router backed by local processes whose state can be
// inspected and which can be individually stopped. Peer routers, which only
// forward to remote hosts, do not implement it.
type LocalRouter interface {
	Router

	// RunningModels returns the current state of every process that is not
	// stopped or shut down, keyed by model ID.
	RunningModels() map[string]process.ProcessState

	// RunningStatus is RunningModels with each model's ready time, read
	// together with its state so the two never disagree.
	RunningStatus() map[string]process.Status

	// Unload stops the named models, or every running model when none are
	// named. It blocks until each targeted process has stopped. A timeout <= 0
	// gives each process its configured unloadTimeout to stop gracefully:
	// models sharing a timeout stop in parallel, smaller timeouts before
	// larger ones. A positive timeout overrides the configured values for
	// every target.
	Unload(timeout time.Duration, models ...string)

	// ProcessLogger returns the log monitor for the named model's process.
	// modelID must be a real (non-alias) config key. Returns false when the
	// model is not known to this router.
	ProcessLogger(modelID string) (*logmon.Monitor, bool)

	// Evictions reports, for each target, the models that would be stopped
	// to start it, their total evict_cost, and the target's state, using the
	// scheduler's live view including swaps it has committed to. Targets this
	// router does not handle are omitted. It never starts or stops anything.
	// ctx bounds the wait for the router's run loop.
	Evictions(ctx context.Context, targets ...string) (map[string]Eviction, error)

	// SetStartGate installs a check that runs before the router starts any
	// process. While it returns an error no model starts, and the requests
	// that needed one get that error.
	SetStartGate(gate func() error)
}

// ManualPlacementRouter exposes operator controls only when the local router
// has placement scheduling enabled.
type ManualPlacementRouter interface {
	PlacementStatus(context.Context) (scheduler.ManualPlacementStatus, error)
	UpdatePlacementPolicy(context.Context, string, scheduler.PlacementPolicy) error
	ReassignPlacementRequest(context.Context, string, uint64, string, string, []string) (scheduler.ManualRequestStatus, error)
	PreviewPlacementMove(context.Context, string, []string) (map[string]any, error)
	ApplyPlacementMove(context.Context, string, []string) error
	CancelPlacementMove(context.Context, string) error
}
