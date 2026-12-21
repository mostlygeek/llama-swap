package router

import (
	"context"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/hw"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
)

type placementDriverQuery func(context.Context, []string) ([]hw.NvidiaPlacementGPU, error)

type placementDriverSource struct {
	base        func() []scheduler.GPU
	query       placementDriverQuery
	instanceIDs func() map[int]string
	warnf       func(string, ...any)
	mu          sync.Mutex
	lastWarning time.Time
	instances   map[string]map[string]int64
}

const placementDriverMaxAge = 5 * time.Second

// placementGPUsWithDriver refreshes capacity and external memory at each
// scheduling snapshot. Driver process records are reconciled by PID, so VRAM
// allocated by llama-swap residents is already represented by scheduler
// reservations and is not charged a second time as external memory.
func placementGPUsWithDriver(
	base func() []scheduler.GPU,
	query placementDriverQuery,
	instanceIDs func() map[int]string,
	warnf func(string, ...any),
) func() []scheduler.GPU {
	source := &placementDriverSource{base: base, query: query, instanceIDs: instanceIDs, warnf: warnf}
	return source.GPUs
}

func (s *placementDriverSource) warn(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.warnf != nil && (s.lastWarning.IsZero() || time.Since(s.lastWarning) >= 30*time.Second) {
		s.warnf("GPU placement blocked: %s", reason)
		s.lastWarning = time.Now()
	}
}

func (s *placementDriverSource) GPUs() []scheduler.GPU {
	gpus := append([]scheduler.GPU(nil), s.base()...)
	uuidList := make([]string, len(gpus))
	for i, gpu := range gpus {
		uuidList[i] = gpu.UUID
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	observed, err := s.query(ctx, uuidList)
	cancel()
	if err != nil {
		s.warn("NVIDIA driver sample failed: " + err.Error())
		s.mu.Lock()
		s.instances = nil
		s.mu.Unlock()
		for i := range gpus {
			gpus[i].Offline = true
			gpus[i].UnavailableReason = "driver sample failed: " + err.Error()
			gpus[i].MemoryFresh = false
		}
		return gpus
	}
	byUUID := make(map[string]hw.NvidiaPlacementGPU, len(observed))
	for _, device := range observed {
		byUUID[device.UUID] = device
	}
	instancesByPID := s.instanceIDs()
	instanceMemory := make(map[string]map[string]int64)
	for i := range gpus {
		device, ok := byUUID[gpus[i].UUID]
		if !ok {
			s.warn("GPU UUID " + gpus[i].UUID + " is absent from the current driver inventory")
			gpus[i].Offline = true
			gpus[i].UnavailableReason = "GPU UUID is absent from the current driver inventory"
			gpus[i].MemoryFresh = false
			continue
		}
		if device.Err != "" {
			s.warn("GPU " + gpus[i].UUID + " driver sample failed: " + device.Err)
			gpus[i].Offline = true
			gpus[i].UnavailableReason = "driver sample failed: " + device.Err
			gpus[i].MemoryFresh = false
			continue
		}
		age := time.Since(device.SampledAt)
		if device.SampledAt.IsZero() || age < 0 || age > placementDriverMaxAge {
			s.warn("GPU " + gpus[i].UUID + " driver memory sample is stale")
			gpus[i].Offline = true
			gpus[i].UnavailableReason = "driver memory sample is stale"
			gpus[i].MemoryFresh = false
			continue
		}
		if gpus[i].AutoCapacity {
			gpus[i].Capacity = (device.TotalMiB - device.ReservedMiB) * (1 << 20)
		}
		ownUsedMiB := int64(0)
		for _, process := range device.Processes {
			if instanceID := instancesByPID[process.PID]; instanceID != "" {
				ownUsedMiB += process.UsedMiB
				if instanceMemory[instanceID] == nil {
					instanceMemory[instanceID] = make(map[string]int64)
				}
				instanceMemory[instanceID][device.UUID] += process.UsedMiB * (1 << 20)
			}
		}
		externalMiB := device.UsedMiB - ownUsedMiB
		if externalMiB < 0 {
			externalMiB = 0
		}
		measuredExternal := externalMiB * (1 << 20)
		if gpus[i].External > measuredExternal {
			measuredExternal = gpus[i].External
		}
		gpus[i].External = measuredExternal
		gpus[i].Offline = false
		gpus[i].UnavailableReason = ""
		gpus[i].MemoryFresh = true
	}
	s.mu.Lock()
	s.instances = instanceMemory
	s.mu.Unlock()
	return gpus
}

func (s *placementDriverSource) InstanceMemory() map[string]map[string]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]map[string]int64, len(s.instances))
	for instance, byGPU := range s.instances {
		copyByGPU := make(map[string]int64, len(byGPU))
		for uuid, used := range byGPU {
			copyByGPU[uuid] = used
		}
		out[instance] = copyByGPU
	}
	return out
}
