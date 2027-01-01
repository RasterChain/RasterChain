// Explicit local NVIDIA inventory and temperature monitoring.
package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"io"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	inventoryBytes    = 32 << 10
	telemetryInterval = 500 * time.Millisecond
)

var (
	gpuUUID      = regexp.MustCompile(`^GPU-[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
	gpuName      = regexp.MustCompile(`^[ -~]{1,128}$`)
	errInventory = errors.New("invalid NVIDIA device inventory")
	errNoGPU     = errors.New("no NVIDIA GPUs reported")
	errGPUQuery  = errors.New("NVIDIA inventory unavailable, check the installed driver and nvidia-smi")
	errRigBusy   = errors.New("device refresh requires an unused rig")
)

type inventoryOutput []byte

func (out *inventoryOutput) Write(p []byte) (int, error) {
	if len(p) > inventoryBytes-len(*out) {
		return 0, errInventory
	}
	*out = append(*out, p...)
	return len(p), nil
}

func readNVIDIA(ctx context.Context, command func(context.Context, string, ...string) *exec.Cmd) (*rig, error) {
	// Use the same Windows system path as tools/gpucheck. Never search PATH.
	path := "/usr/bin/nvidia-smi"
	switch runtime.GOOS {
	case "windows":
		path = `C:\Windows\System32\nvidia-smi.exe`
	case "linux":
	default:
		return nil, errGPUQuery
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := command(ctx, path, "--query-gpu=uuid,name,memory.total,temperature.gpu", "--format=csv,noheader,nounits")
	var out inventoryOutput
	cmd.Stdout = &out
	cmd.WaitDelay = 200 * time.Millisecond
	if err := cmd.Run(); err != nil || ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, errors.New("NVIDIA inventory timed out")
		}
		return nil, errGPUQuery
	}
	return parseNVIDIA(out, started)
}

func parseNVIDIA(data []byte, started time.Time) (*rig, error) {
	if len(data) > inventoryBytes {
		return nil, errInventory
	}
	reader := csv.NewReader(bytes.NewReader(data))
	reader.TrimLeadingSpace = true
	reader.FieldsPerRecord = 4
	var devices []rigDevice
	var rows [][]string
	for {
		row, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil || !gpuUUID.MatchString(row[0]) || !gpuName.MatchString(row[1]) {
			return nil, errInventory
		}
		row[0] = "GPU-" + strings.ToLower(row[0][4:])
		devices = append(devices, rigDevice{ID: row[0], LimitC: 84})
		rows = append(rows, row)
	}
	if len(devices) == 0 {
		return nil, errNoGPU
	}
	// Stage an entire inventory. newRig rejects duplicate identities.
	snapshot, err := newRig(0, 1, devices)
	if err != nil {
		return nil, errInventory
	}
	for _, row := range rows {
		lane := snapshot.lanes[row[0]]
		lane.model = row[1]
		lane.memoryMiB, err = strconv.ParseUint(row[2], 10, 32)
		if err != nil || lane.memoryMiB == 0 {
			return nil, errInventory
		}
		// Missing or expired telemetry leaves the reading unavailable.
		temp, err := strconv.Atoi(row[3])
		_ = snapshot.Sample(lane.ID, started, temp, err == nil)
		if !lane.hasTemp {
			// Propagate the original query time, including for stale results.
			lane.sample = started
		}
	}
	return snapshot, nil
}

func (m *miningSession) detectDevices(ctx context.Context) (rigStats, error) {
	m.telemetryMu.Lock()
	defer m.telemetryMu.Unlock()
	if m.telemetryActive() {
		return rigStats{}, errRigBusy
	}
	snapshot, err := readNVIDIA(ctx, exec.CommandContext)
	if err != nil {
		return rigStats{}, err
	}
	return m.applyInventory(snapshot)
}

func (m *miningSession) applyInventory(snapshot *rig) (rigStats, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.rig
	if r == nil || m.telemetry != nil || m.native != nil {
		return rigStats{}, errRigBusy
	}
	// Preserve the partition, nonce cursor, retired jobs and any accounting.
	r.mu.Lock()
	if r.job != ([32]byte{}) {
		r.mu.Unlock()
		return rigStats{}, errRigBusy
	}
	for _, lane := range r.lanes {
		if lane.selected || lane.assigned.Sign() != 0 {
			r.mu.Unlock()
			return rigStats{}, errRigBusy
		}
	}
	r.lanes, r.order = snapshot.lanes, snapshot.order
	r.mu.Unlock()
	return r.Stats(), nil
}

type telemetryMonitor struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (m *miningSession) startTelemetry() error {
	return m.startTelemetryWithQuery(func(ctx context.Context) (*rig, error) {
		return readNVIDIA(ctx, exec.CommandContext)
	})
}

func (m *miningSession) startTelemetryWithQuery(query func(context.Context) (*rig, error)) error {
	m.telemetryMu.Lock()
	defer m.telemetryMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.telemetry != nil {
		return nil
	}
	if m.rig == nil || len(m.rig.order) == 0 {
		return errNoGPU
	}
	ctx, cancel := context.WithCancel(context.Background())
	monitor := &telemetryMonitor{cancel: cancel, done: make(chan struct{})}
	m.telemetry = monitor
	go func() {
		defer close(monitor.done)
		tick := time.NewTicker(telemetryInterval)
		defer tick.Stop()
		for ctx.Err() == nil {
			snapshot, err := query(ctx)
			m.mu.Lock()
			if ctx.Err() == nil {
				if err != nil {
					snapshot = nil
				}
				m.sampleTelemetryLocked(snapshot)
			}
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	return nil
}

func (m *miningSession) telemetryActive() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.telemetryActiveLocked()
}

func (m *miningSession) telemetryActiveLocked() bool {
	if m.telemetry == nil {
		return false
	}
	select {
	case <-m.telemetry.done:
		return false
	default:
		return true
	}
}

func (m *miningSession) controlDevice(action, id string) (rigStats, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.rig
	if r == nil || r.lanes[id] == nil {
		return rigStats{}, errRigInput
	}
	var err error
	switch action {
	case "select-device", "resume-device":
		if !m.telemetryActiveLocked() {
			return rigStats{}, errRigPause
		}
		if action == "select-device" {
			err = r.Select(id, true)
		} else {
			err = r.Resume(id)
		}
	case "deselect-device":
		err = r.Select(id, false)
	case "pause-device":
		err = r.Pause(id)
	default:
		return rigStats{}, errRigInput
	}
	if err != nil {
		return rigStats{}, err
	}
	return r.Stats(), nil
}

// Inventory and telemetry are separate. Deliver samples using their original
// query-start timestamps without changing device identity, selection or jobs.
func (m *miningSession) sampleTelemetryLocked(snapshot *rig) {
	for _, id := range m.rig.order {
		var reading *rigLane
		if snapshot != nil {
			reading = snapshot.lanes[id]
		}
		if reading == nil {
			_ = m.rig.Sample(id, time.Time{}, 0, false)
			continue
		}
		_ = m.rig.Sample(id, reading.sample, reading.temp, reading.hasTemp)
	}
}

func (m *miningSession) stopTelemetry() {
	m.telemetryMu.Lock()
	defer m.telemetryMu.Unlock()
	m.stopTelemetryReader()
}

// Hold telemetryMu through the drain. The reader itself only takes m.mu.
func (m *miningSession) stopTelemetryReader() {
	m.mu.Lock()
	monitor := m.telemetry
	if monitor != nil {
		monitor.cancel()
		m.telemetry = nil
		m.sampleTelemetryLocked(nil)
	}
	m.mu.Unlock()
	if monitor != nil {
		<-monitor.done
	}
}
