package capcompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/store"
)

const (
	// cacheTTL bounds how long a discovered value survives without being
	// rewritten. Every model start refreshes its entry, so this only sweeps
	// up models that were removed from the config.
	cacheTTL = 30 * 24 * time.Hour

	// probeTimeout caps one Refresh, retries included.
	probeTimeout = 10 * time.Second
)

// probeAttempts is how many times a refresh tries before giving up. A model
// configured with `checkEndpoint: none` is reported ready before it is
// listening, so the first attempt can legitimately be refused.
//
// probeRetryDelay separates those attempts. Both are variables so tests can
// run the retry paths without spending real seconds on them.
var (
	probeAttempts   = 3
	probeRetryDelay = time.Second
)

// Service reads and writes discovered capabilities, backed by a store cache
// and fronted by an in-memory memo.
//
// The memo is not an optimisation detail. Clients poll /v1/models, and every
// model in the listing is a lookup, so without it each listing would be a
// burst of SQLite reads. Misses are memoized too: a model whose upstream is
// not supported must not re-query the database on every request.
//
// All methods are safe on a nil *Service, which reports no capabilities and
// stores nothing. That keeps the /v1/models path working for callers that
// construct a Server without one.
type Service struct {
	cache  store.CacheRepository
	logger *logmon.Monitor

	mu      sync.RWMutex
	memo    map[string]memoEntry
	reading map[string]chan struct{}

	// inflight guards against stacking probes for the same key when a model
	// flaps between ready and stopped.
	inflightMu sync.Mutex
	inflight   map[string]struct{}
}

// memoEntry is a remembered lookup. found is false for a remembered miss.
type memoEntry struct {
	caps     config.ModelCapConfig
	upstream hint.Upstream
	found    bool
}

// New returns a Service backed by cache. A nil cache disables persistence;
// lookups then only ever see what this process discovered.
func New(cache store.CacheRepository, logger *logmon.Monitor) *Service {
	return &Service{
		cache:    cache,
		logger:   logger,
		memo:     make(map[string]memoEntry),
		reading:  make(map[string]chan struct{}),
		inflight: make(map[string]struct{}),
	}
}

// LocalKey returns the cache key for a local model.
//
// Editing a model's command invalidates its entry instead of serving values
// discovered from the old one.
func LocalKey(modelID string, mc config.ModelConfig) string {
	return "capcompat:v1:local:" + modelID + ":" + mc.Hash()
}

// UpstreamModelName returns the name the upstream knows this model by.
func UpstreamModelName(modelID string, mc config.ModelConfig) string {
	if mc.UseModelName != "" {
		return mc.UseModelName
	}
	return modelID
}

// Lookup returns the capabilities cached under key. The second return value
// is false when nothing has been discovered for it.
//
// The store is read at most once per key; later calls are answered from
// memory until Record replaces the entry.
func (s *Service) Lookup(ctx context.Context, key string) (config.ModelCapConfig, bool) {
	entry := s.lookup(ctx, key)
	return entry.caps, entry.found
}

// Upstream returns the server family cached under key, or hint.Unknown when
// nothing has been discovered for it.
func (s *Service) Upstream(ctx context.Context, key string) hint.Upstream {
	return s.lookup(ctx, key).upstream
}

func (s *Service) lookup(ctx context.Context, key string) memoEntry {
	if s == nil {
		return memoEntry{}
	}

	s.mu.RLock()
	entry, memoized := s.memo[key]
	s.mu.RUnlock()
	if memoized {
		return entry
	}

	// Multiple listings can hit the same cold key. Let one caller read
	// it while others wait without blocking lookups of unrelated models.
	s.mu.Lock()
	for {
		if current, ok := s.memo[key]; ok {
			s.mu.Unlock()
			return current
		}
		done := s.reading[key]
		if done == nil {
			break
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return memoEntry{}
		case <-done:
			// A cancelled or failed read leaves no memo. Try again with
			// this caller's context.
		}
		s.mu.Lock()
	}
	done := make(chan struct{})
	s.reading[key] = done
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.reading, key)
		close(done)
		s.mu.Unlock()
	}()

	info, found, err := s.read(ctx, key)
	if err != nil {
		// A failed read is not memoized: the next request should try again.
		s.logf("capcompat: reading cache for %s: %v", key, err)
		return memoEntry{}
	}

	// A detection can publish a new answer while the store read is in
	// flight. Only fill an empty slot, including when the read missed.
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.memo[key]; ok {
		return current
	}
	entry = memoEntry{caps: info.Capabilities, upstream: info.Upstream, found: found}
	s.memo[key] = entry
	return entry
}

// Refresh probes the upstream behind c and stores what it reports under key.
//
// It is the write half of the cache and is meant to be called when a model
// becomes ready. An unsupported upstream is recorded as a miss so the listing
// path stops asking the store about it.
func (s *Service) Refresh(ctx context.Context, key string, c *Client, modelName string) error {
	if s == nil {
		return nil
	}
	if !s.claim(key) {
		return nil
	}
	defer s.release(key)

	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	info, err := DetectWithRetry(ctx, c, modelName)
	return s.Record(ctx, key, info, err)
}

// Record stores the outcome of a detection under key: the Info on success,
// or a remembered miss when the upstream is not supported. Any other
// detection error is returned unchanged and nothing is stored.
//
// It is the write half of the cache. Processes detect their upstream when
// they become ready and publish a DetectedEvent; Listen feeds those here.
func (s *Service) Record(ctx context.Context, key string, info Info, detectErr error) error {
	if s == nil {
		return nil
	}
	if detectErr != nil {
		if errors.Is(detectErr, ErrUnsupportedUpstream) {
			// As with a successful detection, keep the new answer in
			// memory even if the store is temporarily unwritable.
			s.remember(key, Info{}, false)
			// Drop the persisted entry: a server can be replaced by one
			// llama-swap does not recognise without cmd, proxy or
			// useModelName changing, and the key would still be the same.
			// The memo would hide the old row for the life of the process,
			// but a restart starts with an empty memo and would serve it.
			if s.cache != nil {
				if err := s.cache.Delete(ctx, key); err != nil {
					return fmt.Errorf("capcompat: dropping stale %s: %w", key, err)
				}
			}
			s.logf("capcompat: %s: %v", key, detectErr)
			return nil
		}
		return detectErr
	}

	blob, err := json.Marshal(info)
	if err != nil {
		return fmt.Errorf("capcompat: encoding %s: %w", key, err)
	}

	// Remember before persisting. The probe succeeded either way, so a store
	// that cannot be written should cost durability across a restart, not the
	// value this process just learned.
	s.remember(key, info, true)
	s.logf("capcompat: %s reported by %s: %s", key, info.Upstream, describe(info.Capabilities))

	if s.cache != nil {
		if err := s.cache.Set(ctx, store.CacheEntry{
			Key:       key,
			Data:      blob,
			TTL:       cacheTTL,
			Timestamp: info.DetectedAt,
		}); err != nil {
			return fmt.Errorf("capcompat: caching %s: %w", key, err)
		}
	}

	return nil
}

// DetectWithRetry runs Detect, retrying a connection that is not answering
// yet. An upstream that answers and is simply not supported is returned
// immediately; retrying would not change the answer.
func DetectWithRetry(ctx context.Context, c *Client, modelName string) (Info, error) {
	var lastErr error
	for attempt := 0; attempt < probeAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return Info{}, ctx.Err()
			case <-time.After(probeRetryDelay):
			}
		}

		info, err := Detect(ctx, c, modelName)
		if err == nil {
			return info, nil
		}
		if errors.Is(err, ErrUnsupportedUpstream) || ctx.Err() != nil {
			return Info{}, err
		}
		lastErr = err
	}
	return Info{}, lastErr
}

// read loads and decodes one cache entry.
func (s *Service) read(ctx context.Context, key string) (Info, bool, error) {
	if s.cache == nil {
		return Info{}, false, nil
	}
	entry, found, err := s.cache.Get(ctx, key)
	if err != nil || !found {
		return Info{}, false, err
	}

	var info Info
	if err := json.Unmarshal(entry.Data, &info); err != nil {
		// A row we cannot read is worse than no row: drop it so the next
		// model start can write a good one.
		if delErr := s.cache.Delete(ctx, key); delErr != nil {
			s.logf("capcompat: dropping unreadable cache entry %s: %v", key, delErr)
		}
		return Info{}, false, fmt.Errorf("capcompat: decoding cached %s: %w", key, err)
	}
	if info.Capabilities.Empty() {
		return Info{}, false, nil
	}
	// Rows written before Info.Upstream was a hint.Upstream hold prober
	// names such as "default". Treat any value llama-swap does not know as
	// undetected rather than publish it.
	if !info.Upstream.Known() {
		info.Upstream = hint.Unknown
	}
	return info, true, nil
}

// Forget drops the memoized answer for key, so the next Lookup reads the
// store again. Used when the configuration behind a key may have changed.
func (s *Service) Forget(key string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	delete(s.memo, key)
	s.mu.Unlock()
}

func (s *Service) remember(key string, info Info, found bool) {
	entry := memoEntry{caps: info.Capabilities, upstream: info.Upstream, found: found}
	s.mu.Lock()
	s.memo[key] = entry
	s.mu.Unlock()
}

// claim reserves key for a probe, reporting false when one is already running.
func (s *Service) claim(key string) bool {
	s.inflightMu.Lock()
	defer s.inflightMu.Unlock()
	if _, busy := s.inflight[key]; busy {
		return false
	}
	s.inflight[key] = struct{}{}
	return true
}

func (s *Service) release(key string) {
	s.inflightMu.Lock()
	delete(s.inflight, key)
	s.inflightMu.Unlock()
}

func (s *Service) logf(format string, args ...any) {
	if s == nil || s.logger == nil {
		return
	}
	s.logger.Debugf(format, args...)
}

// describe renders capabilities for a log line.
func describe(caps config.ModelCapConfig) string {
	return fmt.Sprintf("in=%v out=%v tools=%t context=%d", caps.In, caps.Out, caps.Tools, caps.Context)
}
