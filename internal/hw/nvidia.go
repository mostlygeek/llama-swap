package hw

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
)

var errNvidiaSMINotAvailable = errors.New("nvidia-smi not available")

func IsNvidiaSMIUnavailable(err error) bool { return errors.Is(err, errNvidiaSMINotAvailable) }

// gb10NominalPowerWatts is the vendor-documented TDP of the GB10 SoC, which
// covers its CPU and GPU together. GB10 (DGX Spark class) systems expose no
// power limit (nvidia-smi reports N/A for every limit field), so the nominal
// figure is reported as nominal_power_watts rather than as a limit.
const gb10NominalPowerWatts = 140

// isGB10 reports whether an nvidia-smi device name identifies a GB10
// (DGX Spark class) SoC.
func isGB10(name string) bool {
	return strings.Contains(strings.ToUpper(name), "GB10")
}

// nvidiaMemory builds the accelerator memory block for an nvidia-smi record.
// Unified-memory SoCs such as the GB10 report no dedicated memory size
// (memory.total is [N/A]); there the GPU can address system memory.
func nvidiaMemory(gb10 bool, memoryBytes, systemBytes uint64) AcceleratorMemory {
	if memoryBytes > 0 {
		return AcceleratorMemory{Kind: "dedicated", CapacityBytes: uint64Ptr(memoryBytes)}
	}
	if gb10 {
		memory := AcceleratorMemory{Kind: "shared_system"}
		if systemBytes > 0 {
			memory.CapacityBytes = uint64Ptr(systemBytes)
		}
		return memory
	}
	return AcceleratorMemory{Kind: "dedicated"}
}

// nvidiaPowerLimit resolves the power limit for an nvidia-smi record.
// Drivers that report no limit (GB10 among them) leave it unset.
func nvidiaPowerLimit(powerLimit float64) *float64 {
	if powerLimit > 0 {
		return float64Ptr(powerLimit)
	}
	return nil
}

// nvidiaNominalPower resolves the vendor-documented nominal power figure for
// an nvidia-smi record. GB10 systems expose no power limit, so the nominal
// SoC TDP is reported separately as a design figure.
func nvidiaNominalPower(name string) *float64 {
	if isGB10(name) {
		return float64Ptr(gb10NominalPowerWatts)
	}
	return nil
}

type cpuModelCount struct {
	name  string
	count int
}

// gb10CPUModelLabel builds a descriptive model name for a GB10 Grace CPU.
// The GB10 CPU is a hybrid of Cortex-X925 performance and Cortex-A725
// efficiency cores, and the first core reported is an efficiency core, so a
// single core name is misleading. An empty result leaves the model name
// unchanged.
func gb10CPUModelLabel(models []cpuModelCount) string {
	if len(models) <= 1 {
		return ""
	}
	x925, a725 := 0, 0
	for _, model := range models {
		switch {
		case strings.EqualFold(model.name, "Cortex-X925"):
			x925 = model.count
		case strings.EqualFold(model.name, "Cortex-A725"):
			a725 = model.count
		}
	}
	if len(models) == 2 && x925 > 0 && a725 > 0 {
		return fmt.Sprintf("NVIDIA GB10 Grace CPU (%d Cortex-X925 + %d Cortex-A725 cores)", x925, a725)
	}
	parts := make([]string, 0, len(models))
	for _, model := range models {
		parts = append(parts, fmt.Sprintf("%d %s", model.count, model.name))
	}
	return strings.Join(parts, " + ")
}

type nvidiaRecord struct {
	index        int
	name         string
	uuid         string
	busID        string
	architecture string
	memoryBytes  uint64
	driver       string
	powerLimit   float64
}

// NvidiaPlacementGPU is one direct, timestamped driver reading for capacity
// placement. Process memory is grouped by GPU UUID so the router can subtract
// its own children without counting their allocations as external pressure.
type NvidiaPlacementGPU struct {
	UUID              string
	TotalMiB          int64
	ReservedMiB       int64
	UsedMiB           int64
	MemoryUnavailable bool
	Processes         []NvidiaPlacementProcess
	SampledAt         time.Time
	Err               string
}

type NvidiaPlacementProcess struct {
	PID     int
	UsedMiB int64
}

// QueryNvidiaPlacement reads both device capacity and per-process allocations
// directly from nvidia-smi. Any failed or malformed query is an error so
// callers can fail closed instead of treating a missing reading as free VRAM.
func QueryNvidiaPlacement(ctx context.Context) ([]NvidiaPlacementGPU, error) {
	if _, err := exec.LookPath("nvidia-smi"); err != nil {
		return nil, errNvidiaSMINotAvailable
	}
	sampledAt := time.Now()
	deviceOutput, err := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=uuid,memory.total,memory.used,memory.reserved", "--format=csv,noheader,nounits").CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("querying NVIDIA placement devices: %w: %s", err, strings.TrimSpace(string(deviceOutput)))
	}
	gpus, err := parseNvidiaPlacementDevices(string(deviceOutput))
	if err != nil {
		return nil, err
	}
	processOutput, err := exec.CommandContext(ctx, "nvidia-smi", "--query-compute-apps=gpu_uuid,pid,used_memory", "--format=csv,noheader,nounits").CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("querying NVIDIA compute processes: %w: %s", err, strings.TrimSpace(string(processOutput)))
	}
	if err := applyNvidiaPlacementProcesses(gpus, string(processOutput)); err != nil {
		return nil, err
	}
	for i := range gpus {
		gpus[i].SampledAt = sampledAt
	}
	return gpus, nil
}

// QueryNvidiaPlacementFor refreshes configured devices independently. A lost
// card does not hide healthy siblings when a global nvidia-smi query fails.
func QueryNvidiaPlacementFor(ctx context.Context, uuids []string) ([]NvidiaPlacementGPU, error) {
	if len(uuids) == 0 {
		return QueryNvidiaPlacement(ctx)
	}
	if _, err := exec.LookPath("nvidia-smi"); err != nil {
		return nil, errNvidiaSMINotAvailable
	}
	const deviceFields = "uuid,memory.total,memory.used,memory.reserved"
	const processFields = "gpu_uuid,pid,used_memory"
	result := make([]NvidiaPlacementGPU, len(uuids))
	var wg sync.WaitGroup
	for i, uuid := range uuids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result[i] = queryNvidiaPlacementGPU(ctx, uuid, deviceFields, processFields)
		}()
	}
	wg.Wait()
	return result, nil
}

func queryNvidiaPlacementGPU(ctx context.Context, uuid, deviceFields, processFields string) NvidiaPlacementGPU {
	sampledAt := time.Now()
	deviceOutput, err := exec.CommandContext(ctx, "nvidia-smi", "-i", uuid, "--query-gpu="+deviceFields, "--format=csv,noheader,nounits").CombinedOutput()
	if err != nil {
		return NvidiaPlacementGPU{UUID: uuid, Err: fmt.Sprintf("querying GPU: %v: %s", err, strings.TrimSpace(string(deviceOutput)))}
	}
	devices, err := parseNvidiaPlacementDevices(string(deviceOutput))
	if err != nil || len(devices) != 1 || devices[0].UUID != uuid {
		if err == nil {
			err = fmt.Errorf("driver returned an unexpected GPU identity")
		}
		return NvidiaPlacementGPU{UUID: uuid, Err: err.Error()}
	}
	processOutput, err := exec.CommandContext(ctx, "nvidia-smi", "-i", uuid, "--query-compute-apps="+processFields, "--format=csv,noheader,nounits").CombinedOutput()
	if err != nil {
		devices[0].Err = fmt.Sprintf("querying GPU processes: %v: %s", err, strings.TrimSpace(string(processOutput)))
	} else if err := applyNvidiaPlacementProcesses(devices, string(processOutput)); err != nil {
		devices[0].Err = err.Error()
	}
	if devices[0].Err == "" {
		devices[0].SampledAt = sampledAt
	}
	return devices[0]
}

func parseNvidiaPlacementDevices(output string) ([]NvidiaPlacementGPU, error) {
	records, err := csv.NewReader(strings.NewReader(output)).ReadAll()
	if err != nil {
		return nil, fmt.Errorf("parsing NVIDIA placement devices: %w", err)
	}
	var result []NvidiaPlacementGPU
	seen := make(map[string]bool, len(records))
	for i, row := range records {
		if len(row) != 4 {
			return nil, fmt.Errorf("parsing NVIDIA placement device row %d: expected 4 columns", i+1)
		}
		uuid := strings.TrimSpace(row[0])
		if !strings.HasPrefix(uuid, "GPU-") || seen[uuid] {
			return nil, fmt.Errorf("parsing NVIDIA placement device row %d: invalid or duplicate UUID %q", i+1, uuid)
		}
		seen[uuid] = true
		values := make([]int64, 3)
		memoryUnavailable := false
		for j := range values {
			value := strings.TrimSpace(row[j+1])
			if isNvidiaMemoryUnavailable(value) {
				memoryUnavailable = true
				continue
			}
			v, parseErr := strconv.ParseInt(value, 10, 64)
			if parseErr != nil || v < 0 {
				return nil, fmt.Errorf("parsing NVIDIA placement device row %d: invalid memory value %q", i+1, row[j+1])
			}
			values[j] = v
		}
		if memoryUnavailable {
			result = append(result, NvidiaPlacementGPU{UUID: uuid, MemoryUnavailable: true})
			continue
		}
		if values[0] <= values[2] || values[1] > values[0] {
			return nil, fmt.Errorf("parsing NVIDIA placement device row %d: invalid total, used, or reserved memory", i+1)
		}
		result = append(result, NvidiaPlacementGPU{UUID: uuid, TotalMiB: values[0], UsedMiB: values[1], ReservedMiB: values[2]})
	}
	if len(result) == 0 {
		return nil, errors.New("NVIDIA driver returned no placement devices")
	}
	return result, nil
}

func isNvidiaMemoryUnavailable(value string) bool {
	value = strings.TrimSpace(value)
	return strings.EqualFold(value, "N/A") || strings.EqualFold(strings.Trim(value, "[]"), "N/A")
}

func applyNvidiaPlacementProcesses(gpus []NvidiaPlacementGPU, output string) error {
	byUUID := make(map[string]int, len(gpus))
	for i := range gpus {
		byUUID[gpus[i].UUID] = i
	}
	if strings.TrimSpace(output) == "" || strings.EqualFold(strings.TrimSpace(output), "No running processes found.") {
		return nil
	}
	records, err := csv.NewReader(strings.NewReader(output)).ReadAll()
	if err != nil {
		return fmt.Errorf("parsing NVIDIA compute processes: %w", err)
	}
	for i, row := range records {
		if len(row) != 3 {
			return fmt.Errorf("parsing NVIDIA compute process row %d: expected 3 columns", i+1)
		}
		uuid := strings.TrimSpace(row[0])
		idx, ok := byUUID[uuid]
		if !ok {
			return fmt.Errorf("parsing NVIDIA compute process row %d: unknown GPU %q", i+1, uuid)
		}
		pid, pidErr := strconv.Atoi(strings.TrimSpace(row[1]))
		used, usedErr := strconv.ParseInt(strings.TrimSpace(row[2]), 10, 64)
		if pidErr != nil || pid <= 0 || usedErr != nil || used < 0 {
			return fmt.Errorf("parsing NVIDIA compute process row %d: invalid PID or memory", i+1)
		}
		gpus[idx].Processes = append(gpus[idx].Processes, NvidiaPlacementProcess{PID: pid, UsedMiB: used})
	}
	return nil
}

func detectNvidia(ctx context.Context, snapshot *HardwareSnapshot) ([]detectedAccelerator, error) {
	if _, err := exec.LookPath("nvidia-smi"); err != nil {
		return nil, errNvidiaSMINotAvailable
	}

	const fields = "index,name,uuid,pci.bus_id,memory.total,driver_version,power.limit"
	output, err := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu="+fields, "--format=csv,noheader,nounits").Output()
	if err != nil {
		return nil, fmt.Errorf("querying nvidia-smi: %w", err)
	}
	records, err := parseNvidiaCSV(string(output))
	if err != nil {
		return nil, err
	}

	architectureOutput, architectureErr := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=index,architecture", "--format=csv,noheader,nounits").Output()
	if architectureErr == nil {
		applyNvidiaArchitectures(records, string(architectureOutput))
	}
	if hasMissingNvidiaArchitecture(records) {
		computeOutput, computeErr := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=index,compute_cap", "--format=csv,noheader,nounits").Output()
		if computeErr == nil {
			applyNvidiaComputeCapabilities(records, string(computeOutput))
		}
	}

	result := make([]detectedAccelerator, 0, len(records))
	for _, record := range records {
		var driver *Driver
		if version := nonEmptyStringPtr(record.driver); version != nil {
			driver = &Driver{Name: stringPtr("NVIDIA"), Version: version}
		}
		identity := normalizePCIIdentity(record.busID)
		if identity == "" {
			identity = strings.TrimSpace(record.uuid)
		}
		gb10 := isGB10(record.name)
		accelerator := Accelerator{
			Kind:              "gpu",
			UUID:              strings.TrimSpace(record.uuid),
			Vendor:            stringPtr("NVIDIA"),
			Model:             nonEmptyStringPtr(record.name),
			Architecture:      nonEmptyStringPtr(record.architecture),
			Memory:            nvidiaMemory(gb10, record.memoryBytes, snapshot.Memory.CapacityBytes),
			Driver:            driver,
			PowerLimitWatts:   nvidiaPowerLimit(record.powerLimit),
			NominalPowerWatts: nvidiaNominalPower(record.name),
		}
		if gb10 {
			applyGB10CPUModel(ctx, snapshot)
		}
		result = append(result, detectedAccelerator{identity: identity, value: accelerator})
	}
	return result, nil
}

// DetectNvidiaGPUUUIDs queries only the current NVIDIA device inventory. A
// missing or failing nvidia-smi is an unavailable inventory, not an empty one.
func DetectNvidiaGPUUUIDs(ctx context.Context) ([]string, error) {
	if _, err := exec.LookPath("nvidia-smi"); err != nil {
		return nil, errNvidiaSMINotAvailable
	}
	output, err := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=uuid", "--format=csv,noheader,nounits").CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("querying current NVIDIA GPU inventory: %w: %s", err, strings.TrimSpace(string(output)))
	}
	var uuids []string
	for _, line := range strings.Split(string(output), "\n") {
		uuid := strings.TrimSpace(line)
		if uuid == "" {
			continue
		}
		if !strings.HasPrefix(uuid, "GPU-") {
			return nil, fmt.Errorf("nvidia-smi returned invalid GPU UUID %q", uuid)
		}
		uuids = append(uuids, uuid)
	}
	return uuids, nil
}

// ProbeNvidiaGPUUUID verifies one device independently, which can still work
// when a single lost PCI device makes the global nvidia-smi query fail.
func ProbeNvidiaGPUUUID(ctx context.Context, uuid string) error {
	if !strings.HasPrefix(uuid, "GPU-") || strings.ContainsAny(uuid, " \t\r\n") {
		return fmt.Errorf("invalid NVIDIA GPU UUID %q", uuid)
	}
	if _, err := exec.LookPath("nvidia-smi"); err != nil {
		return errNvidiaSMINotAvailable
	}
	output, err := exec.CommandContext(ctx, "nvidia-smi", "-i", uuid, "--query-gpu=uuid", "--format=csv,noheader,nounits").CombinedOutput()
	if err != nil {
		return fmt.Errorf("probing NVIDIA GPU %s: %w: %s", uuid, err, strings.TrimSpace(string(output)))
	}
	for _, line := range strings.Split(string(output), "\n") {
		if strings.TrimSpace(line) == uuid {
			return nil
		}
	}
	return fmt.Errorf("probing NVIDIA GPU %s: device did not return its UUID", uuid)
}

// applyGB10CPUModel replaces the CPU model name on a GB10 system with a
// description of its hybrid Grace CPU. The first core reported by the CPU
// info is an efficiency core, so the name alone is misleading.
func applyGB10CPUModel(ctx context.Context, snapshot *HardwareSnapshot) {
	infos, err := cpu.InfoWithContext(ctx)
	if err != nil || len(infos) == 0 {
		return
	}
	counts := make(map[string]int)
	order := make([]string, 0)
	for _, info := range infos {
		name := strings.TrimSpace(info.ModelName)
		if name == "" {
			continue
		}
		if counts[name] == 0 {
			order = append(order, name)
		}
		counts[name]++
	}
	models := make([]cpuModelCount, 0, len(order))
	for _, name := range order {
		models = append(models, cpuModelCount{name: name, count: counts[name]})
	}
	if label := gb10CPUModelLabel(models); label != "" {
		snapshot.CPU.Model = stringPtr(label)
	}
}

func parseNvidiaCSV(output string) ([]nvidiaRecord, error) {
	reader := csv.NewReader(strings.NewReader(output))
	reader.TrimLeadingSpace = true
	rows, err := reader.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("parsing nvidia-smi output: %w", err)
	}
	result := make([]nvidiaRecord, 0, len(rows))
	for _, row := range rows {
		if len(row) != 7 {
			return nil, fmt.Errorf("parsing nvidia-smi output: expected 7 columns, got %d", len(row))
		}
		index, err := strconv.Atoi(strings.TrimSpace(row[0]))
		if err != nil {
			return nil, fmt.Errorf("parsing nvidia-smi index: %w", err)
		}
		memoryMiB, _ := parseOptionalFloat(row[4])
		powerLimit, _ := parseOptionalFloat(row[6])
		result = append(result, nvidiaRecord{
			index:       index,
			name:        strings.TrimSpace(row[1]),
			uuid:        strings.TrimSpace(row[2]),
			busID:       strings.TrimSpace(row[3]),
			memoryBytes: uint64(memoryMiB * 1024 * 1024),
			driver:      strings.TrimSpace(row[5]),
			powerLimit:  powerLimit,
		})
	}
	return result, nil
}

func applyNvidiaArchitectures(records []nvidiaRecord, output string) {
	applyNvidiaIndexedValues(records, output, func(record *nvidiaRecord, value string) {
		record.architecture = value
	})
}

func applyNvidiaComputeCapabilities(records []nvidiaRecord, output string) {
	applyNvidiaIndexedValues(records, output, func(record *nvidiaRecord, value string) {
		if record.architecture == "" {
			record.architecture = nvidiaArchitectureForComputeCapability(value)
		}
	})
}

func applyNvidiaIndexedValues(records []nvidiaRecord, output string, apply func(*nvidiaRecord, string)) {
	reader := csv.NewReader(strings.NewReader(output))
	reader.TrimLeadingSpace = true
	rows, err := reader.ReadAll()
	if err != nil {
		return
	}
	byIndex := make(map[int]*nvidiaRecord, len(records))
	for i := range records {
		byIndex[records[i].index] = &records[i]
	}
	for _, row := range rows {
		if len(row) != 2 {
			continue
		}
		index, err := strconv.Atoi(strings.TrimSpace(row[0]))
		record := byIndex[index]
		value := strings.TrimSpace(row[1])
		if err == nil && record != nil && nonEmptyStringPtr(value) != nil {
			apply(record, value)
		}
	}
}

func hasMissingNvidiaArchitecture(records []nvidiaRecord) bool {
	for i := range records {
		if records[i].architecture == "" {
			return true
		}
	}
	return false
}

func nvidiaArchitectureForComputeCapability(value string) string {
	switch strings.TrimSpace(value) {
	case "2.0", "2.1":
		return "Fermi"
	case "3.0", "3.2", "3.5", "3.7":
		return "Kepler"
	case "5.0", "5.2", "5.3":
		return "Maxwell"
	case "6.0", "6.1", "6.2":
		return "Pascal"
	case "7.0", "7.2":
		return "Volta"
	case "7.5":
		return "Turing"
	case "8.0", "8.6", "8.7":
		return "Ampere"
	case "8.9":
		return "Ada Lovelace"
	case "9.0":
		return "Hopper"
	case "10.0", "10.3", "11.0", "12.0", "12.1":
		return "Blackwell"
	default:
		return ""
	}
}

func parseOptionalFloat(value string) (float64, bool) {
	value = strings.TrimSpace(value)
	if value == "" || strings.EqualFold(value, "n/a") || strings.EqualFold(value, "[not supported]") {
		return 0, false
	}
	parsed, err := strconv.ParseFloat(value, 64)
	return parsed, err == nil
}

func normalizePCIIdentity(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" || strings.EqualFold(value, "n/a") {
		return ""
	}
	parts := strings.Split(value, ":")
	if len(parts) == 2 {
		value = "0000:" + value
		parts = strings.Split(value, ":")
	}
	if len(parts) == 3 {
		if domain, err := strconv.ParseUint(parts[0], 16, 32); err == nil {
			parts[0] = fmt.Sprintf("%04x", domain)
			value = strings.Join(parts, ":")
		}
	}
	return value
}
