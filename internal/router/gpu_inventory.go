package router

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/hw"
)

type gpuInventoryProbe func(context.Context) (map[string]bool, bool, error)
type gpuProbeStatus uint8

const (
	gpuProbeOnline gpuProbeStatus = iota
	gpuProbeExplicitError
	gpuProbeTimeout
)

type gpuInventoryDetailedProbe func(context.Context) (map[string]gpuProbeStatus, bool, error)

type gpuInventoryState struct {
	known         bool
	online        bool
	suspect       bool
	explicitFails int
	timeoutFails  int
	recoveryPolls int
}

type gpuInventoryMonitor struct {
	uuids         []string
	probe         gpuInventoryProbe
	detailedProbe gpuInventoryDetailedProbe
	probeMu       sync.Mutex
	mu            sync.RWMutex
	states        map[string]gpuInventoryState
	everAvailable bool
}

func newDetailedGPUInventoryMonitor(uuids []string, probe gpuInventoryDetailedProbe) *gpuInventoryMonitor {
	return &gpuInventoryMonitor{uuids: append([]string(nil), uuids...), detailedProbe: probe, states: make(map[string]gpuInventoryState, len(uuids))}
}

func probeConfiguredNvidiaDetailed(ctx context.Context, uuids []string) (map[string]gpuProbeStatus, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	globalCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	present, err := hw.DetectNvidiaGPUUUIDs(globalCtx)
	cancel()
	if err == nil {
		found := make(map[string]gpuProbeStatus, len(uuids))
		available := make(map[string]bool, len(present))
		for _, uuid := range present {
			available[uuid] = true
		}
		for _, uuid := range uuids {
			if available[uuid] {
				found[uuid] = gpuProbeOnline
			} else {
				found[uuid] = gpuProbeExplicitError
			}
		}
		return found, true, nil
	}
	if hw.IsNvidiaSMIUnavailable(err) {
		return nil, false, nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, false, context.DeadlineExceeded
	}
	type result struct {
		uuid   string
		status gpuProbeStatus
	}
	results := make(chan result, len(uuids))
	for _, uuid := range uuids {
		go func(uuid string) {
			probeCtx, stop := context.WithTimeout(ctx, 3*time.Second)
			defer stop()
			probeErr := hw.ProbeNvidiaGPUUUID(probeCtx, uuid)
			status := gpuProbeOnline
			if probeErr != nil {
				status = gpuProbeExplicitError
				if errors.Is(probeErr, context.DeadlineExceeded) {
					status = gpuProbeTimeout
				}
			}
			results <- result{uuid, status}
		}(uuid)
	}
	found := make(map[string]gpuProbeStatus, len(uuids))
	for range uuids {
		r := <-results
		found[r.uuid] = r.status
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return found, true, nil
}

func newGPUInventoryMonitor(uuids []string, probe gpuInventoryProbe) *gpuInventoryMonitor {
	return &gpuInventoryMonitor{uuids: append([]string(nil), uuids...), probe: probe, states: make(map[string]gpuInventoryState, len(uuids))}
}

func probeConfiguredNvidia(ctx context.Context, uuids []string) (map[string]bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	globalCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	present, err := hw.DetectNvidiaGPUUUIDs(globalCtx)
	cancel()
	if err == nil {
		found := make(map[string]bool, len(present))
		for _, uuid := range present {
			found[uuid] = true
		}
		return found, true, nil
	}
	if hw.IsNvidiaSMIUnavailable(err) {
		return nil, false, nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, false, context.DeadlineExceeded
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	// A global query may fail because one GPU is gone. Probe every configured
	// UUID independently so the surviving cards remain schedulable.
	type result struct {
		uuid string
		err  error
	}
	results := make(chan result, len(uuids))
	for _, uuid := range uuids {
		go func(uuid string) {
			probeCtx, probeCancel := context.WithTimeout(ctx, 3*time.Second)
			defer probeCancel()
			results <- result{uuid: uuid, err: hw.ProbeNvidiaGPUUUID(probeCtx, uuid)}
		}(uuid)
	}
	found := make(map[string]bool, len(uuids))
	for range uuids {
		result := <-results
		found[result.uuid] = result.err == nil
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return found, true, nil
}

func (m *gpuInventoryMonitor) Poll(ctx context.Context) (bool, error) {
	m.probeMu.Lock()
	defer m.probeMu.Unlock()
	if m.probe == nil && m.detailedProbe == nil {
		return false, errors.New("GPU inventory probe is not configured")
	}
	var present map[string]bool
	var detailed map[string]gpuProbeStatus
	var available bool
	var err error
	if m.detailedProbe != nil {
		detailed, available, err = m.detailedProbe(ctx)
	} else {
		present, available, err = m.probe(ctx)
	}
	timedOut := errors.Is(err, context.DeadlineExceeded)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil && !timedOut {
		return false, err
	}
	if !available && !timedOut {
		if !m.everAvailable {
			return false, nil
		}
		present = map[string]bool{}
	} else {
		m.everAvailable = true
	}
	changed := false
	for _, uuid := range m.uuids {
		state := m.states[uuid]
		status, hasStatus := detailed[uuid]
		failed := timedOut || (hasStatus && status != gpuProbeOnline) || (!hasStatus && !present[uuid])
		if failed {
			if !state.suspect {
				changed = true
			}
			if !state.known {
				state.known, state.online = true, true
			}
			state.suspect = true
			isTimeout := timedOut || status == gpuProbeTimeout
			if isTimeout {
				state.timeoutFails++
				state.explicitFails = 0
			} else {
				state.explicitFails++
				state.timeoutFails = 0
			}
			if state.explicitFails >= 2 || state.timeoutFails >= 4 {
				if state.online {
					changed = true
				}
				state.online, state.suspect, state.recoveryPolls = false, false, 0
			}
		} else if !state.known || state.suspect {
			state.known, state.online, state.suspect = true, true, false
			state.explicitFails, state.timeoutFails, state.recoveryPolls = 0, 0, 0
			changed = true
		} else if !state.online {
			state.recoveryPolls++
			if state.recoveryPolls >= 3 {
				state.online, state.suspect, state.recoveryPolls = true, false, 0
				changed = true
			}
		}
		m.states[uuid] = state
	}
	return changed, err
}

func (m *gpuInventoryMonitor) Online(uuid string) (known, online bool) {
	m.mu.RLock()
	state, ok := m.states[uuid]
	m.mu.RUnlock()
	if !ok || !state.known {
		return false, true
	}
	return true, state.online && !state.suspect
}

func (m *gpuInventoryMonitor) Suspect(uuid string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s := m.states[uuid]
	return s.known && s.suspect
}

func (m *gpuInventoryMonitor) Snapshot() map[string]bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	offline := make(map[string]bool)
	for uuid, state := range m.states {
		if state.known && !state.online {
			offline[uuid] = true
		}
	}
	return offline
}

func (m *gpuInventoryMonitor) Start(ctx context.Context, onChange func()) {
	go func() {
		poll := func() {
			changed, err := m.Poll(ctx)
			if changed && onChange != nil {
				onChange()
			}
			_ = err
		}
		poll()
		for {
			interval := 5 * time.Second
			m.mu.RLock()
			for _, state := range m.states {
				if state.suspect {
					interval = time.Second
					break
				}
			}
			m.mu.RUnlock()
			timer := time.NewTimer(interval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				poll()
			}
		}
	}()
}

func (b *baseRouter) startGPUInventoryMonitor() {
	var uuids []string
	for _, gpu := range b.placementGPUs {
		if strings.HasPrefix(gpu.UUID, "GPU-") {
			uuids = append(uuids, gpu.UUID)
		}
	}
	if len(uuids) == 0 {
		return
	}
	monitor := newDetailedGPUInventoryMonitor(uuids, func(ctx context.Context) (map[string]gpuProbeStatus, bool, error) {
		return probeConfiguredNvidiaDetailed(ctx, uuids)
	})
	b.gpuMonitor.Store(monitor)
	monitor.Start(b.shutdownCtx, func() { b.handleGPUInventoryChange() })
}

func (b *baseRouter) handleGPUInventoryChange() {
	ctx, cancel := context.WithTimeout(b.shutdownCtx, 30*time.Second)
	defer cancel()
	if err := b.runControl(ctx, func() {
		if scheduler, ok := b.schedule.(interface{ OnPlacementInventoryChanged() }); ok {
			scheduler.OnPlacementInventoryChanged()
		}
	}); err != nil && ctx.Err() == nil {
		b.logger.Warnf("%s: unable to replan after GPU inventory change: %v", b.name, err)
	}
}

func (b *baseRouter) logicalPlacementID(physicalID string) string {
	if logical := b.logicalByProcess[physicalID]; logical != "" {
		return logical
	}
	return physicalID
}

func (b *baseRouter) gpuStartBlocked(modelID, uuid string) bool {
	b.placementMu.Lock()
	defer b.placementMu.Unlock()
	entry, ok := b.gpuStartCircuits[modelID][uuid]
	if !ok {
		return false
	}
	if entry.failures < 3 {
		return false
	}
	if time.Now().Before(entry.until) {
		return true
	}
	delete(b.gpuStartCircuits[modelID], uuid)
	return false
}

func (b *baseRouter) resetGPUStartFailures(modelID string, uuids []string) {
	b.placementMu.Lock()
	defer b.placementMu.Unlock()
	for _, uuid := range uuids {
		delete(b.gpuStartCircuits[modelID], uuid)
	}
}

func (b *baseRouter) recordGPUStartFailure(modelID string, uuids []string) {
	opened := make([]string, 0)
	b.placementMu.Lock()
	if b.gpuStartCircuits == nil {
		b.gpuStartCircuits = make(map[string]map[string]gpuStartCircuit)
	}
	if b.gpuStartCircuits[modelID] == nil {
		b.gpuStartCircuits[modelID] = make(map[string]gpuStartCircuit)
	}
	for _, uuid := range uuids {
		entry := b.gpuStartCircuits[modelID][uuid]
		if time.Now().Before(entry.until) {
			continue
		}
		entry.failures++
		if entry.failures >= 3 {
			entry.until = time.Now().Add(60 * time.Second)
			opened = append(opened, uuid)
		}
		b.gpuStartCircuits[modelID][uuid] = entry
	}
	b.placementMu.Unlock()
	for _, uuid := range opened {
		if b.logger != nil {
			b.logger.Warnf("%s: opening 60-second start circuit for model %s on GPU %s", b.name, modelID, uuid)
		}
		if b.shutdownCtx != nil {
			time.AfterFunc(60*time.Second, func() { b.handleGPUInventoryChange() })
		}
	}
}
