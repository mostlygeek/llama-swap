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

type gpuInventoryState struct {
	known         bool
	online        bool
	recoveryPolls int
}

type gpuInventoryMonitor struct {
	uuids         []string
	probe         gpuInventoryProbe
	probeMu       sync.Mutex
	mu            sync.RWMutex
	states        map[string]gpuInventoryState
	everAvailable bool
}

func newGPUInventoryMonitor(uuids []string, probe gpuInventoryProbe) *gpuInventoryMonitor {
	return &gpuInventoryMonitor{uuids: append([]string(nil), uuids...), probe: probe, states: make(map[string]gpuInventoryState, len(uuids))}
}

func probeConfiguredNvidia(ctx context.Context, uuids []string) (map[string]bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	globalCtx, cancel := context.WithTimeout(ctx, 900*time.Millisecond)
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
			probeCtx, probeCancel := context.WithTimeout(ctx, 900*time.Millisecond)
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
	if m.probe == nil {
		return false, errors.New("GPU inventory probe is not configured")
	}
	present, available, err := m.probe(ctx)
	if err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !available {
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
		if !present[uuid] {
			if !state.known || state.online {
				changed = true
			}
			state.known, state.online, state.recoveryPolls = true, false, 0
		} else if !state.known {
			state.known, state.online, state.recoveryPolls = true, true, 0
			changed = true
		} else if !state.online {
			state.recoveryPolls++
			if state.recoveryPolls >= 3 {
				state.online, state.recoveryPolls = true, 0
				changed = true
			}
		}
		m.states[uuid] = state
	}
	return changed, nil
}

func (m *gpuInventoryMonitor) Online(uuid string) (known, online bool) {
	m.mu.RLock()
	state, ok := m.states[uuid]
	m.mu.RUnlock()
	if !ok || !state.known {
		return false, true
	}
	return true, state.online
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
			if err != nil {
				return
			}
			if changed && onChange != nil {
				onChange()
			}
		}
		poll()
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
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
	monitor := newGPUInventoryMonitor(uuids, func(ctx context.Context) (map[string]bool, bool, error) {
		return probeConfiguredNvidia(ctx, uuids)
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
