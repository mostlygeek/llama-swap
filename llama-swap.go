package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mostlygeek/llama-swap/docs"
	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/docagent"
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/hw"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/mcptools/sourcecode"
	"github.com/mostlygeek/llama-swap/internal/modelmanager"
	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/mostlygeek/llama-swap/internal/perf/monitor"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/server"
	"github.com/mostlygeek/llama-swap/internal/store/sqlite"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/mostlygeek/llama-swap/internal/tailcat"
	"github.com/mostlygeek/llama-swap/internal/watcher"
)

var (
	version = "0"
	commit  = "abcd1234"
	date    = "unknown"
)

const shutdownTimeout = 30 * time.Second

// logTimeFormats maps the cfg.LogTimeFormat value to a Go time layout. An
// unset or unrecognised value yields "" — no timestamp prefix.
var logTimeFormats = map[string]string{
	"ansic":       time.ANSIC,
	"unixdate":    time.UnixDate,
	"rubydate":    time.RubyDate,
	"rfc822":      time.RFC822,
	"rfc822z":     time.RFC822Z,
	"rfc850":      time.RFC850,
	"rfc1123":     time.RFC1123,
	"rfc1123z":    time.RFC1123Z,
	"rfc3339":     time.RFC3339,
	"rfc3339nano": time.RFC3339Nano,
	"kitchen":     time.Kitchen,
	"stamp":       time.Stamp,
	"stampmilli":  time.StampMilli,
	"stampmicro":  time.StampMicro,
	"stampnano":   time.StampNano,
}

// storePaths are the database files a store is opened with. An empty path
// is an in-memory database. A reload reopens the store only when they change.
type storePaths struct {
	activity string
	captures string
}

func configStorePaths(cfg config.Config) storePaths {
	if cfg.Store == nil {
		return storePaths{}
	}
	return storePaths{
		activity: strings.TrimSpace(cfg.Store.Path),
		captures: cfg.Store.CapturesPath(),
	}
}

func openStore(paths storePaths) (*sqlite.Store, error) {
	return sqlite.New(paths.activity, paths.captures)
}

func configureTailcatListener(cfg *config.Config, keyPath string) error {
	enabled := keyPath != ""
	cfg.SetTailcatEnabled(enabled)
	if !enabled {
		return nil
	}
	if cfg.Tailcat == nil || len(cfg.Tailcat.Models) == 0 {
		return fmt.Errorf("-listen-tailcat requires tailcat.models to define at least one exposed model")
	}
	if len(cfg.Tailcat.Allow) == 0 {
		slog.Warn(`tailcat.allow is empty: every Tailcat client will get 403 Forbidden; add client node keys, or "*" to allow any client`)
	}
	return nil
}

func loadTailcatListenerKey(keyPath string, enabled bool) (*tailcat.PrivateKey, error) {
	if !enabled {
		return nil, nil
	}
	privateKey, err := tailcat.LoadPrivateKey(keyPath, true)
	if err != nil {
		return nil, fmt.Errorf("load -listen-tailcat key: %w", err)
	}
	return privateKey, nil
}

func serveUnixHTTP(srv *http.Server, path, certFile, keyFile string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("expected an absolute Unix socket path, got %q", path)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	defer listener.Close() // ServeTLS can fail before it takes ownership of the listener.
	if err := os.Chmod(path, 0600); err != nil {
		return err
	}
	if certFile != "" || keyFile != "" {
		return srv.ServeTLS(listener, certFile, keyFile)
	}
	return srv.Serve(listener)
}

// listenURL formats a listen address as a URL for the startup log. An empty
// host (the ":8080" default listens on every interface) would print
// "http://:8080", which is not a valid URL, so it is shown as localhost.
func listenURL(scheme, addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return scheme + "://" + addr
	}
	if host == "" {
		host = "localhost"
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

type reloadableServer interface {
	Shutdown(timeout time.Duration) error
	StartPreload()
}

// finalizeReload tears down the previous server (and store, when reopened)
// before starting preloads on the replacement server so old upstream processes
// release their ports and GPUs first.
func finalizeReload(old, next reloadableServer, oldStore io.Closer, timeout time.Duration, proxyLog *logmon.Monitor, afterShutdown func()) {
	if old != nil {
		if err := old.Shutdown(timeout); err != nil && proxyLog != nil {
			proxyLog.Warnf("error shutting down old server during reload: %v", err)
		}
	}
	if afterShutdown != nil {
		afterShutdown()
	}
	if oldStore != nil {
		if err := oldStore.Close(); err != nil && proxyLog != nil {
			proxyLog.Warnf("error closing old store during reload: %v", err)
		}
	}
	if next != nil {
		next.StartPreload()
	}
}

// runValidate loads the configuration from the given sources and prints a
// short human-readable result to out. It returns 0 when the config loads
// without error and 1 otherwise. It also builds the auth hooks, as startup
// does, since a hook such as authFile reads its own file and stops startup
// when that file is missing or invalid. It does not start the server, detect
// hardware, or open a listener.
func runValidate(configPath, configDir string, out io.Writer) int {
	cfg, err := config.LoadConfigSources(configPath, configDir)
	if err != nil {
		fmt.Fprintf(out, "config validation failed: %v\n", err)
		return 1
	}
	if _, err := auth.NewHooks(cfg.EffectiveAuth(), nil); err != nil {
		fmt.Fprintf(out, "config validation failed: building auth hooks: %v\n", err)
		return 1
	}
	capacity := cfg.Routing.Router.Settings.Capacity
	if cfg.Routing.Router.Use == "capacity" && capacity != nil && capacity.Placement != nil {
		for _, id := range slices.Sorted(maps.Keys(cfg.Models)) {
			if err := process.ValidateGPUCommandForGPUs(cfg.Models[id], len(capacity.Placement.GPUs)); err != nil {
				fmt.Fprintf(out, "config validation failed: model %q: %v\n", id, err)
				return 1
			}
			model := cfg.Models[id]
			args, _ := model.SanitizedCommand()
			if len(args) > 0 && !process.IsLlamaServerCommand(args) && model.Placement != nil && (len(model.Placement.SplitMiB) > 0 || model.Placement.MaxReplicas > 1 || model.Placement.MaxContextTokens > 0) {
				fmt.Fprintf(out, "config validation failed: model %q: non-llama placement supports one GPU only; splitMiB, replicas, and context overrides are unsupported\n", id)
				return 1
			}
		}
		if _, err := config.PlacementReplicaCommands(cfg.Models, cfg.StartPort); err != nil {
			fmt.Fprintf(out, "config validation failed: %v\n", err)
			return 1
		}
	}
	fmt.Fprintf(out, "config is valid: %d model(s), %d peer(s)\n", len(cfg.Models), len(cfg.Peers))
	return 0
}

func main() {
	flagConfig := flag.String("config", "", "path to config file")
	flagConfigDir := flag.String("config-dir", "", "directory of *.yml/*.yaml config files (additive to -config)")
	flagListen := flag.String("listen", "", "TCP address or unix:///absolute/path (default :8080 or :8443 for TLS)")
	flagCertFile := flag.String("tls-cert-file", "", "TLS certificate file")
	flagKeyFile := flag.String("tls-key-file", "", "TLS key file")
	flagListenTailcat := flag.String("listen-tailcat", "", "path to Tailcat server PrivateKey JSON file")
	flagVersion := flag.Bool("version", false, "show version and exit")
	flagWatchConfig := flag.Bool("watch-config", false, "reload config on file change")
	flagValidate := flag.Bool("validate", false, "validate the config file and exit (without starting the server)")
	flag.Parse()

	if *flagVersion {
		fmt.Printf("version: %s (%s), built at %s\n", version, commit, date)
		os.Exit(0)
	}

	if *flagConfig == "" && *flagConfigDir == "" {
		slog.Error("at least one of -config or -config-dir must be provided")
		os.Exit(1)
	}

	if *flagValidate {
		code := runValidate(*flagConfig, *flagConfigDir, os.Stdout)
		os.Exit(code)
	}

	useTLS := *flagCertFile != "" || *flagKeyFile != ""
	if (*flagCertFile != "" && *flagKeyFile == "") || (*flagCertFile == "" && *flagKeyFile != "") {
		slog.Error("both -tls-cert-file and -tls-key-file must be provided for TLS")
		os.Exit(1)
	}

	listenAddr := *flagListen
	if listenAddr == "" {
		if useTLS {
			listenAddr = ":8443"
		} else {
			listenAddr = ":8080"
		}
	}

	cfg, err := config.LoadConfigSources(*flagConfig, *flagConfigDir)
	if err != nil {
		slog.Error("failed to load config", "config", *flagConfig, "config-dir", *flagConfigDir, "error", err)
		os.Exit(1)
	}
	initialConfigHash, err := hashConfigSources(*flagConfig, *flagConfigDir)
	if err != nil {
		slog.Error("failed to hash config sources", "error", err)
		os.Exit(1)
	}
	var reloadHashes reloadHashTracker
	reloadHashes.markApplied(initialConfigHash)
	if err := configureTailcatListener(&cfg, *flagListenTailcat); err != nil {
		slog.Error("invalid Tailcat listener configuration", "error", err)
		os.Exit(1)
	}
	tailcatPrivateKey, err := loadTailcatListenerKey(*flagListenTailcat, cfg.TailcatEnabled())
	if err != nil {
		slog.Error("failed to load -listen-tailcat key", "error", err)
		os.Exit(1)
	}

	// Loggers are wired per cfg.LogToStdout: the selected streams feed
	// logs.MuxLogs, which owns the combined history served by /logs. They
	// outlive config reloads, so a LogToStdout change requires a restart to
	// take effect.
	logs, err := server.NewLoggers(cfg.LogToStdout)
	if err != nil {
		slog.Error("failed to create loggers", "error", err)
		os.Exit(1)
	}
	proxyLog := logs.ProxyLogs

	applyLogSettings := func(cfg config.Config) {
		level := logmon.LevelInfo
		switch strings.ToLower(strings.TrimSpace(cfg.LogLevel)) {
		case "debug":
			level = logmon.LevelDebug
		case "warn":
			level = logmon.LevelWarn
		case "error":
			level = logmon.LevelError
		}
		timeFormat := logTimeFormats[strings.ToLower(strings.TrimSpace(cfg.LogTimeFormat))]
		logs.SetLogLevel(level)
		logs.SetLogTimeFormat(timeFormat)
	}

	applyLogSettings(cfg)
	proxyLog.Debugf("PID: %d", os.Getpid())

	// Hardware describes the inference host and remains stable for the life of
	// this process, including config reloads. Detection is best effort so an
	// unavailable platform probe never prevents llama-swap from starting.
	var hardwareSnapshot *hw.HardwareSnapshot
	detectCtx, detectCancel := context.WithTimeout(context.Background(), 10*time.Second)
	detectedHardware, detectErr := hw.Detect(detectCtx, version)
	detectCancel()
	if detectErr != nil {
		proxyLog.Warnf("hardware detection unavailable: %v", detectErr)
	} else {
		hardwareSnapshot = &detectedHardware
	}

	// On Windows, bind the process tree to a Job Object so every upstream
	// process is reaped when llama-swap exits — even on a forced kill. No-op
	// elsewhere. Non-fatal: a failure just falls back to per-process teardown.
	if err := process.SetupTreeCleanup(); err != nil {
		proxyLog.Warnf("failed to set up process tree cleanup: %v", err)
	}

	// perfMon outlives config reloads; its config is updated in place, so a
	// reload can also turn monitoring on or off.
	perfMon, err := perf.NewController(cfg.Performance, monitor.New, proxyLog)
	if err != nil {
		slog.Error("failed to create performance monitor", "error", err)
		os.Exit(1)
	}
	if cfg.Performance.Disabled {
		proxyLog.Info("performance monitoring is disabled")
	}
	perfMon.Start()
	defer perf.WatchProcesses(perfMon)()

	buildInfo := server.BuildInfo{Version: version, Commit: commit, Date: date}

	// Indexed once and shared by every Server instance, including the ones a
	// hot config reload creates: the documentation is immutable and does not
	// depend on cfg.
	referenceDocs := docagent.NewWithSchema(docs.Files, docs.ConfigSchema)

	// Shared the same way. The source behind the code__* MCP tools is
	// embedded only in builds with the embed_src tag.
	sourceCode := sourcecode.NewProvider(sourcecode.Options{
		Source: sourcecode.Embedded,
		Ref:    sourcecode.RefForVersion(version),
	})

	// Shared the same way, so a config reload while inference is paused
	// keeps it paused (issue #1268).
	pauseState := server.NewPauseState()

	// Shared the same way: downloads keep running across config reloads.
	reloadRequests := make(chan struct{}, 1)
	modelManager := modelmanager.New(*flagConfig, *flagConfigDir, func() {
		select {
		case reloadRequests <- struct{}{}:
		default:
		}
	})
	modelManager.SetHardware(hardwareSnapshot)
	modelManager.SetLogger(proxyLog)
	modelManager.SetStartup(modelmanager.Startup{
		Config: *flagConfig, ConfigDir: *flagConfigDir, Listen: listenAddr,
		TLSCertFile: *flagCertFile, TLSKeyFile: *flagKeyFile,
		ListenTailcat: *flagListenTailcat, WatchConfig: *flagWatchConfig,
	})

	initialStorePaths := configStorePaths(cfg)
	initialStore, err := openStore(initialStorePaths)
	if err != nil {
		slog.Error("failed to create store", "error", err)
		os.Exit(1)
	}

	initialSrv, err := server.New(cfg, logs, perfMon, initialStore, buildInfo, hardwareSnapshot, referenceDocs, sourceCode, pauseState)
	if err != nil {
		slog.Error("failed to create server", "error", err)
		initialStore.Close()
		os.Exit(1)
	}
	initialSrv.SetModelManager(modelManager)
	modelManager.Attach(cfg, initialSrv)

	// activeSrv is swapped atomically during hot reload.
	var activeMu sync.RWMutex
	activeSrv := initialSrv
	activeStore := initialStore
	activeStorePaths := initialStorePaths
	requestGate := newRequestDrainGate()

	tailcatHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		release, err := requestGate.enter(r.Context())
		if err != nil {
			return
		}
		defer release()
		activeMu.RLock()
		srv := activeSrv
		activeMu.RUnlock()
		srv.ServeTailcatHTTP(w, r)
	})
	tailcatLogger := func(cfg config.Config) tailcat.Logger {
		if cfg.Tailcat != nil && cfg.Tailcat.Debug {
			return proxyLog
		}
		return nil
	}
	startTailcat := func(cfg config.Config) (*tailcat.Server, error) {
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		return tailcat.Start(ctx, tailcat.ServerOptions{
			PrivateKey: tailcatPrivateKey,
			Handler:    tailcatHandler,
			Logger:     tailcatLogger(cfg),
		})
	}

	var activeTailcat *tailcat.Server
	if cfg.TailcatEnabled() {
		activeTailcat, err = startTailcat(cfg)
		if err != nil {
			slog.Error("failed to start Tailcat server", "error", err)
			initialSrv.Shutdown(shutdownTimeout)
			initialStore.Close()
			os.Exit(1)
		}
	}
	if activeTailcat != nil {
		initialSrv.SetTailcatAddress(activeTailcat.Address())
		proxyLog.Infof("Tailcat listening on virtual TCP port 80: %s", activeTailcat.Address())
	}
	initialSrv.StartPreload()

	httpServer := &http.Server{
		Addr: listenAddr,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			release, err := requestGate.enter(r.Context())
			if err != nil {
				return
			}
			defer release()
			activeMu.RLock()
			srv := activeSrv
			activeMu.RUnlock()
			srv.ServeHTTP(w, r)
		}),
	}

	// reload guards against overlapping reloads triggered by concurrent signals
	// or file-watcher callbacks.

	var reloadMu sync.Mutex

	reload := func(force bool) {
		reloadMu.Lock()
		defer reloadMu.Unlock()

		configHash, err := hashConfigSources(*flagConfig, *flagConfigDir)
		if err != nil {
			proxyLog.Warnf("failed to hash config sources before reload: %v", err)
			return
		}
		if !force && !reloadHashes.needsReload(configHash) {
			proxyLog.Debug("ignoring duplicate config watcher event")
			return
		}

		proxyLog.Info("reloading configuration")

		newCfg, err := config.LoadConfigSources(*flagConfig, *flagConfigDir)
		if err != nil {
			proxyLog.Warnf("failed to reload config: %v", err)
			return
		}
		if err := configureTailcatListener(&newCfg, *flagListenTailcat); err != nil {
			proxyLog.Warnf("failed to reload config: %v", err)
			return
		}

		newStorePaths := configStorePaths(newCfg)
		activeMu.RLock()
		currentStore := activeStore
		currentStorePaths := activeStorePaths
		currentTailcat := activeTailcat
		activeMu.RUnlock()

		newStore := currentStore
		storeChanged := newStorePaths != currentStorePaths
		if storeChanged {
			newStore, err = openStore(newStorePaths)
			if err != nil {
				proxyLog.Warnf("failed to create new store during reload: %v", err)
				return
			}
		}

		newSrv, err := server.New(newCfg, logs, perfMon, newStore, buildInfo, hardwareSnapshot, referenceDocs, sourceCode, pauseState)
		if err != nil {
			proxyLog.Warnf("failed to build new server during reload: %v", err)
			if storeChanged {
				newStore.Close()
			}
			return
		}
		newSrv.SetModelManager(modelManager)

		if currentTailcat != nil {
			newSrv.SetTailcatAddress(currentTailcat.Address())
			// The listener is never restarted: connected Tailcat clients do not
			// reconnect to a restarted server. tailcat.allow is enforced by
			// newSrv per request; only the debug logger needs updating here.
			currentTailcat.SetLogger(tailcatLogger(newCfg))
		}

		drainDeadline := time.Now().Add(shutdownTimeout)
		drainCtx, cancelDrain := context.WithDeadline(context.Background(), drainDeadline)
		drained := requestGate.beginDrain(drainCtx)
		cancelDrain()
		if !drained {
			proxyLog.Warnf("in-flight requests did not drain within %v; stopping the old server", shutdownTimeout)
		}

		activeMu.Lock()
		old := activeSrv
		oldStore := activeStore
		modelManager.AttachRetiring(newCfg, newSrv, old)
		activeSrv = newSrv
		activeStore = newStore
		activeStorePaths = newStorePaths
		activeMu.Unlock()

		applyLogSettings(newCfg)
		perfMon.UpdateConfig(newCfg.Performance)

		var storeToClose io.Closer
		if storeChanged {
			storeToClose = oldStore
		}
		remaining := time.Until(drainDeadline)
		if remaining <= 0 {
			remaining = time.Millisecond
		}
		finalizeReload(old, newSrv, storeToClose, remaining, proxyLog, modelManager.Retired)
		requestGate.endDrain()
		reloadHashes.markApplied(configHash)

		// Notify UI after a short delay so it can refresh model state.
		time.AfterFunc(3*time.Second, func() {
			event.Emit(swaputil.ConfigFileChangedEvent{State: swaputil.ReloadingStateEnd})
		})

		proxyLog.Info("configuration reloaded")
	}

	watcherCtx, watcherCancel := context.WithCancel(context.Background())
	defer watcherCancel()
	go func() {
		for {
			select {
			case <-watcherCtx.Done():
				return
			case <-reloadRequests:
				reload(true)
			}
		}
	}()

	if *flagWatchConfig {
		proxyLog.Info("watching configuration for changes (poll-based, 2s interval)")

		if *flagConfig != "" {
			absConfigPath, err := filepath.Abs(*flagConfig)
			if err != nil {
				slog.Error("watch-config: failed to resolve config path", "error", err)
				os.Exit(1)
			}
			go func() {
				(&configwatcher.Watcher{
					Path:     absConfigPath,
					Interval: configwatcher.DefaultInterval,
					OnChange: func() { reload(false) },
				}).Run(watcherCtx)
			}()
		}

		if *flagConfigDir != "" {
			absConfigDir, err := filepath.Abs(*flagConfigDir)
			if err != nil {
				slog.Error("watch-config: failed to resolve config-dir path", "error", err)
				os.Exit(1)
			}
			go func() {
				(&configwatcher.DirWatcher{
					Path:     absConfigDir,
					Interval: configwatcher.DefaultInterval,
					OnChange: func() { reload(false) },
				}).Run(watcherCtx)
			}()
		}
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	socketPath, useUnix := strings.CutPrefix(listenAddr, "unix://")
	go func() {
		var startErr error
		switch {
		case useUnix:
			proxyLog.Infof("llama-swap listening on Unix socket %s (TLS=%t)", socketPath, useTLS)
			startErr = serveUnixHTTP(httpServer, socketPath, *flagCertFile, *flagKeyFile)
		case useTLS:
			proxyLog.Infof("llama-swap listening with TLS on %s", listenURL("https", listenAddr))
			startErr = httpServer.ListenAndServeTLS(*flagCertFile, *flagKeyFile)
		default:
			proxyLog.Infof("llama-swap listening on %s", listenURL("http", listenAddr))
			startErr = httpServer.ListenAndServe()
		}
		if startErr != nil && !errors.Is(startErr, http.ErrServerClosed) {
			slog.Error("http server error", "error", startErr)
			os.Exit(1)
		}
	}()

	if !useUnix && !swaputil.IsLoopbackAddr(listenAddr) {
		_, port, _ := net.SplitHostPort(listenAddr)
		proxyLog.Infof("llama-swap is reachable by all hosts on the network, use -listen localhost:%s to restrict to loopback only", port)
	}

	exitChan := make(chan struct{})

	go func() {
		for {
			sig := <-sigChan
			switch sig {
			case syscall.SIGHUP:
				proxyLog.Info("received SIGHUP, reloading config")
				go reload(true)
			case syscall.SIGINT, syscall.SIGTERM:
				proxyLog.Infof("received signal %v, shutting down", sig)
				watcherCancel()

				// Backstop against a stalled shutdown: force the process to
				// exit once the whole graceful sequence has had its full budget.
				// On Windows the Job Object reaps upstream processes on exit, so
				// a forced exit still cleans up rather than orphaning children.
				go func() {
					time.Sleep(shutdownTimeout + 5*time.Second)
					proxyLog.Warnf("graceful shutdown exceeded %v, forcing exit", shutdownTimeout)
					os.Exit(1)
				}()

				activeMu.RLock()
				srv := activeSrv
				st := activeStore
				tailcatRuntime := activeTailcat
				activeMu.RUnlock()

				// Close long-lived SSE streams first so httpServer.Shutdown can
				// drain without blocking on them for the full timeout.
				srv.CloseStreams()

				// Both phases share a single deadline so total shutdown is
				// bounded by shutdownTimeout rather than 2x it.
				deadline := time.Now().Add(shutdownTimeout)
				shutdownCtx, cancel := context.WithDeadline(context.Background(), deadline)
				defer cancel()
				if err := httpServer.Shutdown(shutdownCtx); err != nil {
					proxyLog.Warnf("http server shutdown error: %v", err)
				}
				if tailcatRuntime != nil {
					if err := tailcatRuntime.Close(shutdownCtx); err != nil {
						proxyLog.Warnf("Tailcat server shutdown error: %v", err)
					}
				}

				// Clamp the remaining budget to a small positive value: a
				// non-positive timeout makes the router fall back to its own
				// healthCheckTimeout, which would defeat the shared deadline.
				remaining := time.Until(deadline)
				if remaining <= 0 {
					remaining = time.Millisecond
				}
				if err := srv.Shutdown(remaining); err != nil {
					proxyLog.Warnf("router shutdown error: %v", err)
				}

				perfMon.Stop()
				if err := st.Close(); err != nil {
					proxyLog.Warnf("store shutdown error: %v", err)
				}

				close(exitChan)
				return
			}
		}
	}()

	<-exitChan
	proxyLog.Info("shutdown complete")
}
