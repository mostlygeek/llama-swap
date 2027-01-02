package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mostlygeek/llama-swap/internal/capcompat"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

var ErrStartAborted = fmt.Errorf("aborted")

// newProxyErrorHandler builds the ErrorHandler for a model's reverse proxy.
//
// httputil.ReverseProxy's default handler answers every failure with 502, so a
// client hanging up mid-generation is logged as a Bad Gateway and sends
// operators looking at an inference server that was healthy the whole time.
// Cancellation is classified here, where the error is actually known: the
// request is recorded with the client-closed sentinel rather than blamed on the
// upstream, and at debug level because an impatient caller is normal traffic.
// Real upstream failures keep the 502. See #1029.
func newProxyErrorHandler(id string, proxyLogger *logmon.Monitor) func(http.ResponseWriter, *http.Request, error) {
	return func(w http.ResponseWriter, r *http.Request, err error) {
		// Pick the log level first: a cancelled request is never an upstream
		// fault, whether or not the sentinel ends up applying below.
		if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
			proxyLogger.Debugf("<%s> request cancelled: %v", id, err)
		} else {
			proxyLogger.Warnf("<%s> proxy error: %v", id, err)
		}

		// Only a client that actually hung up gets the recorded-only sentinel.
		// A request cancelled server-side (an operator cancelling it from the
		// UI, or shutdown) still has a client waiting, and must be answered —
		// otherwise net/http finalizes it as an empty 200, telling the caller
		// the request succeeded.
		if swaputil.MarkClientClosed(w, r) || swaputil.ResponseStarted(w) {
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}
}

// cmdWaitDelay bounds the time spent draining a command's output when a
// descendant keeps the pipe open. It is separate from the graceful timeout.
const cmdWaitDelay = 10 * time.Second

// parentCancelGraceTimeout is the graceful timeout used when the process is
// torn down because parentCtx was cancelled (final router teardown or app
// shutdown). In the normal flow the process has already been stopped via
// Stop() by this point, so killProcess is a no-op kill; the short grace just
// bounds the rare case where a process is still alive when its context is cut.
const parentCancelGraceTimeout = time.Second

// startReq asks the run loop to bring the process up. Run and EnsureReady share
// this one request type — and therefore one code path — so there is only ever a
// single way to start a process. block selects the caller's semantics: Run parks
// its response until the process terminates, EnsureReady is answered as soon as
// the process is ready or the start fails.
type startReq struct {
	timeout time.Duration
	respond chan error
	block   bool
}

type stopReq struct {
	timeout time.Duration
	respond chan error
}

type waitReadyReq struct {
	respond chan error
}

type modelCommand struct {
	*exec.Cmd
	reader *os.File
	copied <-chan struct{}
}

// Keep stdout and stderr ordered on one pipe. If exec.Cmd copies the
// output itself, Wait can block on children holding the pipe open. The
// router needs to learn of the wrapper's exit before stopping them.
func (p *ProcessCommand) startLogged(cmd *exec.Cmd) (*modelCommand, error) {
	if runtime.GOOS == "windows" || p.config.CmdStop != "" {
		cmd.Stdout, cmd.Stderr = p.processLogger, p.processLogger
		return &modelCommand{Cmd: cmd}, cmd.Start()
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer w.Close()
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		r.Close()
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer r.Close()
		if _, err := io.Copy(p.processLogger, r); err != nil && !errors.Is(err, os.ErrClosed) {
			p.proxyLogger.Debugf("<%s> copying process output: %v", p.id, err)
		}
	}()
	return &modelCommand{Cmd: cmd, reader: r, copied: done}, nil
}

func (c *modelCommand) outputPending() bool {
	if c.copied == nil {
		return false
	}
	select {
	case <-c.copied:
		return false
	default:
		return true
	}
}

func (c *modelCommand) drain() {
	if !c.outputPending() {
		return
	}
	if c.WaitDelay == 0 {
		<-c.copied
		return
	}
	select {
	case <-c.copied:
	case <-time.After(c.WaitDelay):
		c.reader.Close()
	}
}

type startResult struct {
	cmd       *modelCommand
	cmdDone   chan struct{}
	cancel    context.CancelFunc
	handlerFn http.HandlerFunc
	err       error
}

type ProcessCommand struct {
	id        string
	config    config.ModelConfig
	parentCtx context.Context

	processLogger *logmon.Monitor
	proxyLogger   *logmon.Monitor

	// waitDelay is assigned to cmd.WaitDelay when starting the upstream
	// process. Defaults to cmdWaitDelay; tests override it to keep the
	// pipe-close backstop from dominating their runtime.
	waitDelay time.Duration

	startCh     chan startReq
	stopCh      chan stopReq
	waitReadyCh chan waitReadyReq

	// current Status. Written only by run(); read by State() and Status()
	// via atomic load.
	status atomic.Pointer[Status]

	// stores the active reverse-proxy handler when the process is running.
	// Written only by run(); read by ServeHTTP via atomic load.
	handler atomic.Pointer[http.HandlerFunc]

	// lastUse is the unix-nano timestamp of the most recent activity baseline.
	// It is initialized when the process becomes Ready and updated after ServeHTTP completes.
	lastUse  atomic.Int64
	inflight atomic.Int64 // current in-flight ServeHTTP calls and holds

	// detected is what capcompat.Detect found when the process last became
	// ready. Cleared at the start of each doStart; nil until detection
	// succeeds.
	detected atomic.Pointer[capcompat.Info]
}

var _ Process = (*ProcessCommand)(nil)

func New(
	parentCtx context.Context,
	id string,
	conf config.ModelConfig,
	processLogger *logmon.Monitor,
	proxyLogger *logmon.Monitor,
) (*ProcessCommand, error) {
	p := &ProcessCommand{
		id:            id,
		config:        conf,
		parentCtx:     parentCtx,
		processLogger: processLogger,
		proxyLogger:   proxyLogger,

		startCh:     make(chan startReq),
		stopCh:      make(chan stopReq),
		waitReadyCh: make(chan waitReadyReq),
		waitDelay:   cmdWaitDelay,
	}
	p.status.Store(&Status{State: StateStopped})

	go p.run()
	return p, nil
}

func (p *ProcessCommand) Logger() *logmon.Monitor { return p.processLogger }

// run is the single-writer goroutine that owns all mutable lifecycle state
// (current ProcessState, the running *exec.Cmd, the active reverse-proxy
// handler, and the list of WaitReady subscribers). Every public method
// (Run / Stop / State / WaitReady) is a thin client that sends a request on
// one of the channels below and waits for a response — this funnels concurrent
// callers through a single serialization point so the state machine never
// observes a race.
func (p *ProcessCommand) run() {
	// The monitor has the same lifetime as this process, across unloads and
	// restarts. Release it only when the parent router discards the process.
	defer p.processLogger.Close()
	// Mutable state — only read/written from this goroutine. ServeHTTP reads
	// p.handler concurrently, which is why handler is an atomic.Pointer.
	// p.status mirrors `state` so State() can observe transitions; setState
	// writes both.
	state := StateStopped
	setState := func(s ProcessState) {
		old := state
		state = s
		next := &Status{State: s}
		if s == StateReady {
			if old == StateReady {
				next.ReadySince = p.status.Load().ReadySince
			} else {
				next.ReadySince = time.Now()
			}
		}
		p.status.Store(next)
		if old != s {
			event.Emit(swaputil.ProcessStateChangeEvent{
				ProcessName: p.id,
				OldState:    string(old),
				NewState:    string(s),
			})
		}
	}
	var (
		cmd          *modelCommand
		cmdDone      <-chan struct{}
		cmdCancel    context.CancelFunc
		readyWaiters []waitReadyReq
		// runResp parks the in-flight Run caller's response channel. The
		// interface contract is that Run blocks until the process is
		// terminated, so we hold this until Stop, parentCtx, or an
		// upstream exit unblocks it via respondRun.
		runResp chan<- error
	)

	// notifyWaiters wakes every blocked WaitReady caller with the given result.
	// It must be called on every transition into a state that resolves the
	// "is it ready yet?" question — ready, failed, aborted, shutdown, stopped,
	// or exited. Missing one strands the subscriber forever (issue #946).
	notifyWaiters := func(err error) {
		for _, w := range readyWaiters {
			select {
			case w.respond <- err:
			default:
			}
		}
		readyWaiters = nil
	}

	// respondRun delivers the final Run result, if a Run caller is parked.
	respondRun := func(err error) {
		if runResp != nil {
			runResp <- err
			runResp = nil
		}
	}

	for {
		select {
		// Shutdown: parent context cancelled. Tear down any running process,
		// wake any pending WaitReady callers with an error, then exit the
		// goroutine permanently. Subsequent public-method calls will fail
		// because parentCtx.Done() unblocks their send-side selects.
		case <-p.parentCtx.Done():
			// Mark shutdown before killProcess so concurrent State() readers
			// stop treating this process as ready while the (possibly slow)
			// teardown is in progress.
			setState(StateShutdown)
			if cmd != nil {
				p.handler.Store(nil)
				p.killProcess(cmd, cmdCancel, cmdDone, parentCancelGraceTimeout)
				cmd = nil
				cmdDone = nil
				cmdCancel = nil
			}
			notifyWaiters(fmt.Errorf("[%s] shutdown", p.id))
			respondRun(fmt.Errorf("[%s] shutdown", p.id))
			return

		// Upstream exited on its own (not via Stop). Drop handler state,
		// transition to Stopped, and unblock the parked Run caller.
		// cmdDone is nil while no process is running, so this case is
		// dormant outside of StateReady.
		case <-cmdDone:
			if cmdCancel != nil {
				cmdCancel()
			}
			p.handler.Store(nil)
			if cmd.outputPending() || (p.config.CmdStop == "" && processGroupAlive(cmd.Cmd)) {
				setState(StateStopping)
				p.stopRemainingGroup(cmd.Cmd)
			}
			cmd.drain()
			cmd = nil
			cmdDone = nil
			cmdCancel = nil
			setState(StateStopped)
			p.proxyLogger.Warnf("<%s> upstream process exited unexpectedly", p.id)
			// Safety net: readyWaiters is normally empty here because
			// WaitReady is answered immediately while StateReady. Notifying
			// anyway keeps the invariant that no transition into a settled
			// state can leave a subscriber parked forever.
			notifyWaiters(fmt.Errorf("[%s] upstream exited unexpectedly", p.id))
			respondRun(fmt.Errorf("[%s] upstream exited unexpectedly", p.id))

		// WaitReady: if we're already in a terminal-for-this-question state,
		// respond immediately; otherwise queue the caller and let a future
		// state transition wake them via notifyWaiters.
		case req := <-p.waitReadyCh:
			switch state {
			case StateReady:
				req.respond <- nil
			case StateShutdown:
				req.respond <- fmt.Errorf("[%s] shutdown", p.id)
			default:
				readyWaiters = append(readyWaiters, req)
			}

		// Start the upstream process (Run or EnsureReady — see startReq).
		// doStart can take a long time (health-check polling), so it runs in
		// a separate goroutine and we wait on resultCh. While waiting we also
		// listen for an incoming Stop — that's how callers cancel an in-flight
		// start.
		case req := <-p.startCh:
			// EnsureReady answers straight from the current state when the
			// "is it ready?" question is already settled. There is deliberately
			// no StateStopping case: a stop keeps this loop parked inside
			// killProcess and out of the select, so a request can only ever be
			// received once the stop has finished and state is Stopped again.
			// Waiting on the channel IS the synchronisation — the caller never
			// has to guess the state from outside.
			if !req.block {
				switch state {
				case StateReady:
					req.respond <- nil
					continue
				case StateShutdown:
					req.respond <- fmt.Errorf("[%s] shutdown", p.id)
					continue
				}
			}
			// Only valid from StateStopped. For Run this is also the "second
			// Run while already running" rejection.
			if state != StateStopped {
				req.respond <- fmt.Errorf("[%s] could not be started in %s state", p.id, state)
				continue
			}
			setState(StateStarting)

			startCtx, cancelStart := context.WithCancel(context.Background())
			resultCh := make(chan startResult, 1)
			go func() {
				resultCh <- p.doStart(startCtx, req.timeout)
			}()

			// pendingStop holds a Stop request that arrived mid-start, so we
			// can respond to it AFTER we've finished tearing the start down.
			var pendingStop *stopReq
			select {
			// doStart finished on its own — either successfully (latch
			// cmd/handler and move to Ready) or with an error (back to
			// Stopped). Either way wake WaitReady subscribers and reply
			// to the Run caller.
			case res := <-resultCh:
				if res.err == nil {
					cmd = res.cmd
					cmdDone = res.cmdDone
					cmdCancel = res.cancel
					fn := res.handlerFn
					p.handler.Store(&fn)
					// A newly ready process starts a fresh idle window. Without this,
					// lastUse is zero on first start or stale after a restart, so TTL
					// can unload it on the first one-second ticker tick.
					p.lastUse.Store(time.Now().UnixNano())
					setState(StateReady)
					notifyWaiters(nil)
					if req.block {
						// Park the Run response — Run blocks until the process
						// terminates, so we only fire this when Stop, parentCtx,
						// or the upstream exit takes the process down.
						runResp = req.respond
					} else {
						// EnsureReady's question is answered: it's ready.
						req.respond <- nil
					}

					// Start TTL goroutine if configured — self-terminates
					// when state leaves StateReady.
					if p.config.UnloadAfter > 0 {
						ttlDuration := time.Duration(p.config.UnloadAfter) * time.Second
						go func() {
							ticker := time.NewTicker(time.Second)
							defer ticker.Stop()
							for range ticker.C {
								if p.State() != StateReady {
									return
								}
								if p.inflight.Load() != 0 {
									continue
								}
								if time.Since(time.Unix(0, p.lastUse.Load())) > ttlDuration {
									p.proxyLogger.Infof("<%s> Unloading model, TTL of %ds reached", p.id, p.config.UnloadAfter)
									p.Stop(time.Duration(p.config.UnloadTimeout) * time.Second)
									return
								}
							}
						}()
					}
				} else {
					setState(StateStopped)
					notifyWaiters(res.err)
					req.respond <- res.err
				}

			// Stop arrived while doStart was still running. Cancel the
			// start context to abort it, then wait for doStart to return.
			// If doStart had already crossed the finish line before
			// cancellation took effect, it returns a live cmd that we
			// must kill ourselves. The Run caller gets ErrAbort; the Stop
			// caller is parked in pendingStop and answered below.
			case stop := <-p.stopCh:
				cancelStart()
				res := <-resultCh
				if res.cmd != nil {
					p.killProcess(res.cmd, res.cancel, res.cmdDone, stop.timeout)
				}
				setState(StateStopped)
				notifyWaiters(ErrStartAborted)
				req.respond <- ErrStartAborted
				pendingStop = &stop

			// Parent context cancelled (e.g. config reload) while doStart
			// was still running. Stop() returns early when parentCtx is
			// done and never sends on stopCh, so we must handle shutdown
			// here to avoid leaving doStart running indefinitely.
			case <-p.parentCtx.Done():
				cancelStart()
				// Mark shutdown before tearing the process down: killProcess
				// may block (e.g. taskkill on Windows is slow to spawn), and
				// callers observing State() should see StateShutdown promptly
				// rather than a stale StateStarting.
				setState(StateShutdown)
				res := <-resultCh
				if res.cmd != nil {
					p.killProcess(res.cmd, res.cancel, res.cmdDone, parentCancelGraceTimeout)
				}
				notifyWaiters(fmt.Errorf("[%s] shutdown", p.id))
				respondRun(fmt.Errorf("[%s] shutdown", p.id))
				return
			}
			// cancelStart is idempotent; calling it again here ensures the
			// context is released even on the success path (govet leak check).
			cancelStart()
			if pendingStop != nil {
				pendingStop.respond <- nil
			}

		// Stop: tear down a running process.
		case stop := <-p.stopCh:
			toreDown := cmd != nil
			if cmd != nil {
				setState(StateStopping)
				p.killProcess(cmd, cmdCancel, cmdDone, stop.timeout)
				cmd = nil
				cmdDone = nil
				cmdCancel = nil
				p.handler.Store(nil)
			}
			// Stop is a no-op (and not an error) when already Stopped — this
			// is what makes it idempotent for callers that don't track state.
			setState(StateStopped)
			if toreDown {
				// A process we just killed is not going to become ready, so
				// release anyone parked on that question rather than leaving
				// them stranded (issue #946). Guarded on having actually torn
				// something down: an idempotent no-op Stop must not cancel a
				// subscriber waiting on a start that hasn't happened yet, which
				// is the legitimate `go Run(); WaitReady()` ordering.
				notifyWaiters(fmt.Errorf("[%s] stopped", p.id))
			}
			respondRun(nil)
			stop.respond <- nil
		}
	}
}

func (p *ProcessCommand) doStart(startCtx context.Context, healthCheckTimeout time.Duration) startResult {
	p.detected.Store(nil)
	if p.config.Proxy == "" {
		return startResult{err: fmt.Errorf("upstream proxy missing")}
	}

	args, err := p.config.SanitizedCommand()
	if err != nil {
		return startResult{err: fmt.Errorf("unable to get sanitized command: %w", err)}
	}

	proxyURL, err := url.Parse(p.config.Proxy)
	if err != nil {
		return startResult{err: fmt.Errorf("invalid proxy URL %q: %w", p.config.Proxy, err)}
	}

	reverseProxy := httputil.NewSingleHostReverseProxy(proxyURL)
	reverseProxy.Transport = &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   time.Duration(p.config.Timeouts.Connect) * time.Second,
			KeepAlive: time.Duration(p.config.Timeouts.KeepAlive) * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   time.Duration(p.config.Timeouts.TLSHandshake) * time.Second,
		ResponseHeaderTimeout: time.Duration(p.config.Timeouts.ResponseHeader) * time.Second,
		ExpectContinueTimeout: time.Duration(p.config.Timeouts.ExpectContinue) * time.Second,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       time.Duration(p.config.Timeouts.IdleConn) * time.Second,
		DisableKeepAlives:     p.config.DisableKeepAlives,
	}
	if p.config.DisablePassthroughAuth {
		director := reverseProxy.Director
		reverseProxy.Director = func(r *http.Request) {
			director(r)
			swaputil.StripAuthHeaders(r.Header)
		}
	}
	reverseProxy.ErrorHandler = newProxyErrorHandler(p.id, p.proxyLogger)
	reverseProxy.ModifyResponse = func(resp *http.Response) error {
		// Upstreams such as llama-server set their own CORS headers, and
		// ReverseProxy adds rather than replaces them, so both llama-swap's
		// and the upstream's would be sent. Keep only ours; see issue #85.
		swaputil.StripUpstreamCORSHeaders(resp.Header)

		if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
			resp.Header.Set("X-Accel-Buffering", "no")
		}
		return nil
	}
	// httputil.ReverseProxy panics with http.ErrAbortHandler when the upstream
	// disconnects after response headers have been sent. Recover here so the
	// streaming termination is treated as a normal client/upstream disconnect.
	// see: https://github.com/golang/go/issues/23643
	handlerFn := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					p.proxyLogger.Infof("<%s> recovered from upstream disconnection during streaming", p.id)
					swaputil.MarkAborted(w)
				} else {
					p.proxyLogger.Warnf("<%s> recovered from panic: %v", p.id, rec)
				}
			}
		}()
		reverseProxy.ServeHTTP(w, r)
	})

	// cmdCtx + cmd.Cancel are wired as a safety net: if the context is ever
	// cancelled while the process is alive, cmd.Cancel sends SIGTERM / CmdStop
	// and the runtime escalates to SIGKILL after cmd.WaitDelay. In the normal
	// teardown path killProcess sends the stop signal directly, so the
	// graceful timeout is independent of the output drain.
	cmdCtx, cmdCancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(cmdCtx, args[0], args[1:]...)
	cmd.Env = append(cmd.Environ(), p.config.Env...)
	cmd.Cancel = func() error { return p.sendStopSignal(cmd) }
	cmd.WaitDelay = p.waitDelay
	setProcAttributes(cmd)

	p.proxyLogger.Debugf("<%s> Executing start command: %s, env: %s", p.id, strings.Join(args, " "), strings.Join(p.config.Env, ", "))

	cmdDone := make(chan struct{})
	running, err := p.startLogged(cmd)
	if err != nil {
		cmdCancel()
		return startResult{err: fmt.Errorf("failed to start command '%s': %w", strings.Join(args, " "), err)}
	}

	// A proxy may keep responding after the command exits. Stop waiting
	// for its health and detection responses as soon as the command dies.
	probeCtx, cancelProbes := context.WithCancel(startCtx)
	defer cancelProbes()
	go func() {
		waitErr := cmd.Wait()
		switch st := p.State(); {
		case waitErr == nil:
			p.proxyLogger.Debugf("<%s> process exited cleanly", p.id)
		case st == StateStopping || st == StateShutdown:
			// Expected: we force-terminated the process. A forced kill exits
			// the child with a non-zero code (e.g. taskkill /f on Windows
			// yields exit status 1), so this is not an error.
			p.proxyLogger.Debugf("<%s> process stopped by llama-swap: %v", p.id, waitErr)
		default:
			if exitErr, ok := waitErr.(*exec.ExitError); ok {
				p.proxyLogger.Debugf("<%s> process exited: code=%d, err=%v", p.id, exitErr.ExitCode(), waitErr)
			} else {
				p.proxyLogger.Debugf("<%s> process exited with error: %v", p.id, waitErr)
			}
		}
		close(cmdDone)
		cancelProbes()
	}()

	abort := func(err error) startResult {
		p.killProcess(running, cmdCancel, cmdDone, 5*time.Second)
		return startResult{err: err}
	}
	prematureExit := func() startResult {
		cmdCancel()
		if p.config.CmdStop == "" {
			p.stopRemainingGroup(cmd)
		}
		running.drain()
		return startResult{err: fmt.Errorf("upstream command exited prematurely")}
	}

	if startCtx.Err() != nil {
		return abort(ErrStartAborted)
	}

	checkEndpoint := strings.TrimSpace(p.config.CheckEndpoint)
	if checkEndpoint == "none" {
		// Without a health check the upstream may not be listening yet, so
		// detection runs alongside serving, with retries, for as long as the
		// command runs.
		go p.detectUpstream(cmdCtx, true)
		return startResult{cmd: running, cmdDone: cmdDone, cancel: cmdCancel, handlerFn: handlerFn}
	}

	// Wait 250ms for the command to start up before health checking
	select {
	case <-startCtx.Done():
		return abort(ErrStartAborted)
	case <-time.After(250 * time.Millisecond):
	}

	// The deadline is pushed back each time the reported progress value
	// changes, so healthCheckTimeout bounds how long a load may go without
	// progress rather than how long it may take in total. A message alone does
	// not count: it can change while the load is stuck, e.g. a growing ETA.
	// Without a progress value, the deadline is fixed as before.
	deadline := time.Now().Add(healthCheckTimeout)
	var lastReport *LoadingProgress
	var lastProgress *float64
	for {
		select {
		case <-startCtx.Done():
			return abort(ErrStartAborted)
		case <-cmdDone:
			return prematureExit()
		default:
		}

		if time.Now().After(deadline) {
			if lastProgress != nil {
				return abort(fmt.Errorf("health check timed out after %v without loading progress", healthCheckTimeout))
			}
			return abort(fmt.Errorf("health check timed out after %v", healthCheckTimeout))
		}

		checkCtx, cancel := context.WithDeadline(probeCtx, deadline)
		status, body, err := probeHealth(checkCtx, proxyURL, p.config.CheckEndpoint, reverseProxy.Transport)
		cancel()
		if probeCtx.Err() != nil || !time.Now().Before(deadline) {
			continue
		}
		if err != nil {
			// An upstream still booting is expected to refuse connections.
			p.proxyLogger.Debugf("<%s> health check not ready: %v", p.id, err)
		} else if status == http.StatusOK {
			p.proxyLogger.Infof("<%s> Health check passed on %s%s", p.id, p.config.Proxy, p.config.CheckEndpoint)
			break
		} else if lp, ok := parseLoadingProgress(body); ok {
			if lp.Progress != nil && (lastProgress == nil || *lp.Progress != *lastProgress) {
				lastProgress = lp.Progress
				deadline = time.Now().Add(healthCheckTimeout)
			}
			if !lp.equal(lastReport) {
				lastReport = &lp
				p.setLoading(lp)
			}
		}

		select {
		case <-startCtx.Done():
			return abort(ErrStartAborted)
		case <-cmdDone:
			return prematureExit()
		case <-time.After(min(time.Second, time.Until(deadline))):
		}
	}

	// The health check has passed, so the upstream is listening: detect it
	// now, before the process is reported ready, so the first request
	// already knows which server it is talking to.
	p.detectUpstream(probeCtx, false)
	select {
	case <-cmdDone:
		return prematureExit()
	case <-startCtx.Done():
		return abort(ErrStartAborted)
	default:
	}

	return startResult{cmd: running, cmdDone: cmdDone, cancel: cmdCancel, handlerFn: handlerFn}
}

// Use the proxy's URL rewriting and transport, but read the reply directly.
// A ResponseRecorder keeps the 200 even when copying the body failed.
func probeHealth(ctx context.Context, target *url.URL, endpoint string, transport http.RoundTripper) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, nil, err
	}
	// Match NewSingleHostReverseProxy, which preserves the original Host.
	host := req.Host
	route := httputil.ProxyRequest{Out: req}
	route.SetURL(target)
	req.Host = host
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		_, err = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode, nil, err
	}
	// An oversized error cannot report progress. Read one byte beyond
	// the limit so a valid JSON prefix cannot extend the loading deadline.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProgressBodyLen+1))
	return resp.StatusCode, body, err
}

// sendStopSignal runs the configured CmdStop (if any) or sends SIGTERM to
// the upstream process. Wired up as cmd.Cancel so it fires whenever the
// cmd's context is cancelled.
func (p *ProcessCommand) sendStopSignal(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		p.processLogger.Debugf("<%s> sendStopSignal() called with nil cmd or process, nothing to stop", p.id)
		return nil
	}
	pid := cmd.Process.Pid
	if p.config.CmdStop != "" {
		p.processLogger.Debugf("<%s> sendStopSignal() using CmdStop %q for pid %d", p.id, p.config.CmdStop, pid)
		stopArgs, err := config.SanitizeCommand(
			strings.ReplaceAll(p.config.CmdStop, "${PID}", fmt.Sprintf("%d", pid)),
		)
		if err == nil {
			p.processLogger.Debugf("<%s> sendStopSignal() running stop command: %s", p.id, strings.Join(stopArgs, " "))
			stopCmd := exec.Command(stopArgs[0], stopArgs[1:]...)
			stopCmd.Stderr = p.processLogger
			stopCmd.Stdout = p.processLogger
			// Bound the pipe copy so a CmdStop that backgrounds a child
			// holding stdout/stderr cannot block Run() indefinitely.
			stopCmd.WaitDelay = p.waitDelay
			stopCmd.Env = cmd.Env
			setProcAttributes(stopCmd)
			runErr := stopCmd.Run()
			// ErrWaitDelay is only returned when the stop command itself
			// succeeded, so it is not a failure to stop the process.
			if errors.Is(runErr, exec.ErrWaitDelay) {
				p.processLogger.Warnf("<%s> sendStopSignal() stop command exited but a child held its output open; output may be truncated", p.id)
				runErr = nil
			}
			if runErr != nil {
				p.processLogger.Errorf("<%s> sendStopSignal() stop command failed: %v", p.id, runErr)
			} else {
				p.processLogger.Debugf("<%s> sendStopSignal() stop command completed for pid %d", p.id, pid)
			}
			return runErr
		}
		// fall through to SIGTERM if sanitize failed
		p.processLogger.Errorf("<%s> sendStopSignal() failed to sanitize CmdStop %q: %v, falling back to terminateProcessTree", p.id, p.config.CmdStop, err)
	}
	// On Unix this SIGTERMs the whole process group so a forked grandchild
	// (e.g. a shell wrapper that backgrounds the real binary) is taken down
	// with the parent rather than orphaned.
	p.processLogger.Debugf("<%s> sendStopSignal() no CmdStop configured, calling terminateProcessTree for pid %d", p.id, pid)
	termErr := terminateProcessTree(cmd)
	if termErr != nil {
		p.processLogger.Errorf("<%s> sendStopSignal() terminateProcessTree failed for pid %d: %v", p.id, pid, termErr)
	}
	return termErr
}

// A wrapper can exit before its server, even during startup. Give any
// remaining children the same grace period as a parent cancellation.
func (p *ProcessCommand) stopRemainingGroup(cmd *exec.Cmd) {
	if !processGroupAlive(cmd) {
		return
	}
	if err := terminateProcessTree(cmd); err != nil {
		p.proxyLogger.Warnf("[%s] stopping remaining process group: %v", p.id, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), parentCancelGraceTimeout)
	defer cancel()
	p.finishGroup(ctx, cmd)
}

// The wrapper can exit before its children. Keep the original deadline
// for the entire group, including children that redirected their output.
func (p *ProcessCommand) finishGroup(ctx context.Context, cmd *exec.Cmd) {
	if waitForGroup(ctx, cmd) || !processGroupAlive(cmd) {
		return
	}
	if err := killProcessTree(cmd); err != nil {
		p.proxyLogger.Warnf("[%s] killing remaining process group: %v", p.id, err)
		return
	}
	// Sending a signal does not mean the child's listener is closed yet.
	drain, finish := context.WithTimeout(context.Background(), parentCancelGraceTimeout)
	defer finish()
	if !waitForGroup(drain, cmd) {
		p.proxyLogger.Warnf("[%s] process group still present after wrapper exit", p.id)
	}
}

func waitForGroup(ctx context.Context, cmd *exec.Cmd) bool {
	for processGroupAlive(cmd) {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(20 * time.Millisecond):
		}
	}
	return true
}

// killProcess terminates the upstream process and waits for CmdStop to return.
// The process may only be a local client (e.g. `docker run`) that exits while
// CmdStop (`docker stop`) is still waiting for the container to release its
// GPU memory, name and port.
//
// The stop signal is sent directly rather than by cancelling the cmd context:
// that would start cmd.WaitDelay immediately and cap gracefulTimeout at
// WaitDelay. cancel must only be called once cmdDone is closed, so it never
// re-fires cmd.Cancel.
//
// Drain output after the group stops so that children can log their
// shutdown without delaying the signal they need to exit.
//
// A CmdStop that outlives gracefulTimeout is left running, because interrupting
// it could leave its container running.
func (p *ProcessCommand) killProcess(running *modelCommand, cancel context.CancelFunc, cmdDone <-chan struct{}, gracefulTimeout time.Duration) {
	if cancel == nil {
		return
	}

	cmd := running.Cmd
	defer running.drain()
	ctx, cancelTimeout := context.WithTimeout(context.Background(), gracefulTimeout)
	defer cancelTimeout()

	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		p.proxyLogger.Debugf("[%s] sending stop signal with timeout %v", p.id, gracefulTimeout)
		if err := p.sendStopSignal(cmd); err != nil {
			p.proxyLogger.Warnf("[%s] stop signal failed: %v", p.id, err)
		}
	}()

	select {
	case <-cmdDone:
	case <-ctx.Done():
		_ = killProcessTree(cmd)
		<-cmdDone
	}

	// Ends detection retries before the wait on CmdStop.
	cancel()

	select {
	case <-stopDone:
	case <-ctx.Done():
		// Both cases can be ready at once, so check again before warning.
		select {
		case <-stopDone:
		default:
			p.proxyLogger.Warnf("[%s] no longer waiting for the stop command after %v, the model's resources may still be in use", p.id, gracefulTimeout)
		}
	}
	if p.config.CmdStop == "" {
		p.finishGroup(ctx, cmd)
	}
}

func (p *ProcessCommand) ID() string {
	return p.id
}

func (p *ProcessCommand) Run(timeout time.Duration) error {
	req := startReq{
		timeout: timeout,
		respond: make(chan error, 1),
		block:   true,
	}
	select {
	case p.startCh <- req:
	case <-p.parentCtx.Done():
		return fmt.Errorf("[%s] shutdown", p.id)
	}
	select {
	case err := <-req.respond:
		return err
	case <-p.parentCtx.Done():
		return fmt.Errorf("[%s] shutdown", p.id)
	}
}

// EnsureReady brings the process to a ready state and blocks until it is
// serving. See the Process interface for the full state-by-state contract.
//
// The send on startCh is the synchronisation point: it can only be received
// when the run loop is back at its select, so a stop that is still in progress
// naturally holds the request until the process is really stopped. Callers must
// not inspect State() first — that read races the run loop and is what caused
// issue #946.
func (p *ProcessCommand) EnsureReady(ctx context.Context, timeout time.Duration) error {
	req := startReq{
		timeout: timeout,
		respond: make(chan error, 1),
	}
	select {
	case p.startCh <- req:
	case <-ctx.Done():
		return ctx.Err()
	case <-p.parentCtx.Done():
		return fmt.Errorf("[%s] shutdown", p.id)
	}
	select {
	case err := <-req.respond:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-p.parentCtx.Done():
		return fmt.Errorf("[%s] shutdown", p.id)
	}
}

func (p *ProcessCommand) WaitReady(ctx context.Context) error {
	req := waitReadyReq{respond: make(chan error, 1)}
	select {
	case p.waitReadyCh <- req:
	case <-ctx.Done():
		return ctx.Err()
	case <-p.parentCtx.Done():
		return fmt.Errorf("[%s] shutdown", p.id)
	}
	select {
	case err := <-req.respond:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *ProcessCommand) Stop(timeout time.Duration) error {
	req := stopReq{
		timeout: timeout,
		respond: make(chan error, 1),
	}
	select {
	case p.stopCh <- req:
	case <-p.parentCtx.Done():
		return fmt.Errorf("[%s] shutdown", p.id)
	}
	return <-req.respond
}

func (p *ProcessCommand) State() ProcessState {
	return p.Status().State
}

func (p *ProcessCommand) Status() Status {
	st := Status{State: StateStopped}
	if loaded := p.status.Load(); loaded != nil {
		st = *loaded
	}
	if st.State == StateReady {
		if info := p.detected.Load(); info != nil {
			st.Upstream = info.Upstream
		}
	}
	return st
}

// detectTimeout bounds detection for a model whose health check has just
// passed. The server is known to be listening, so one quick try is enough.
const detectTimeout = 2 * time.Second

// detectUpstream asks the upstream what it is with capcompat.Detect, keeps
// the result for Status, and publishes it as a capcompat.DetectedEvent so the
// capabilities cache can store it. retry is for models without a health
// check, which may not be listening yet when they are reported ready.
//
// Detection failing is normal (image, speech and transcription servers have
// no model listing) and never stops the process from serving.
func (p *ProcessCommand) detectUpstream(ctx context.Context, retry bool) {
	base, err := url.Parse(p.config.Proxy)
	if err != nil {
		return
	}
	client := capcompat.NewClient(base, p.config.Timeouts, p.proxyLogger)
	name := capcompat.UpstreamModelName(p.id, p.config)

	var info capcompat.Info
	if retry {
		info, err = capcompat.DetectWithRetry(ctx, client, name)
	} else {
		detectCtx, cancel := context.WithTimeout(ctx, detectTimeout)
		info, err = capcompat.Detect(detectCtx, client, name)
		cancel()
	}
	if ctx.Err() != nil {
		// The process stopped mid-detection; a result now would describe a
		// process that is gone.
		return
	}
	if err == nil {
		p.detected.Store(&info)
		p.proxyLogger.Debugf("<%s> detected upstream %s", p.id, info.Upstream)
	} else {
		p.proxyLogger.Debugf("<%s> upstream detection failed: %v", p.id, err)
	}
	event.Emit(capcompat.DetectedEvent{
		ModelID: p.id,
		Key:     capcompat.LocalKey(p.id, p.config),
		Info:    info,
		Err:     err,
	})
}

func (p *ProcessCommand) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fn := p.handler.Load()
	if fn == nil {
		swaputil.SendResponse(w, r, http.StatusServiceUnavailable, fmt.Sprintf("[%s] process is not ready", p.id))
		return
	}
	if p.config.Compat.IgnoreWebsockets && swaputil.IsWebSocketUpgrade(r) {
		(*fn)(w, r)
		return
	}
	defer p.Hold()()
	(*fn)(w, r)
}

func (p *ProcessCommand) Hold() func() {
	p.inflight.Add(1)
	return sync.OnceFunc(func() {
		p.lastUse.Store(time.Now().UnixNano())
		p.inflight.Add(-1)
	})
}
