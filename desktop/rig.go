// Research-only scheduler. This file never discovers devices, starts workers,
// searches nonces or evaluates proofs. All policy limits are trial settings.
package main

import (
	"encoding/hex"
	"errors"
	"math/big"
	"math/bits"
	"strings"
	"sync"
	"time"
)

const (
	rigSlice       = 100 * time.Millisecond
	rigLeaseLimit  = 250 * time.Millisecond
	rigSampleLimit = time.Second
	rigFirstBatch  = uint64(4096)
	rigMaxBatch    = uint64(1 << 32)
	rigJobLimit    = 65536
)

var (
	errRigInput = errors.New("invalid rig setting or unknown device")
	errRigPause = errors.New("device requires opt-in and a fresh, safe reading")
	errRigJob   = errors.New("job unavailable, expired or exhausted")
	errRigLease = errors.New("inactive or inconsistent rig lease")
)

type rigDevice struct {
	ID     string
	LimitC int
}

// A worker owns [lo,hi] for the entire job. Floor boundaries use a 128-bit
// numerator and never materialize the exclusive upper bound 2^64 in uint64.
func rigPartition(slot, workers uint32) (lo, hi uint64, err error) {
	if workers == 0 || slot >= workers {
		return 0, 0, errRigInput
	}
	lo, _ = bits.Div64(uint64(slot), 0, uint64(workers))
	if slot == workers-1 {
		return lo, ^uint64(0), nil
	}
	end, _ := bits.Div64(uint64(slot+1), 0, uint64(workers))
	return lo, end - 1, nil
}

// The job ID stands for the entire immutable, independently checked template.
// Work is First+i for 0 <= i < Count. The caller must also honor both stop
// signals independently, even when the coordinator is idle or unreachable.
type rigLease struct {
	Job      [32]byte
	Device   string
	First    uint64
	Count    uint64
	Deadline time.Time
	Done     <-chan struct{}
}

type rigLane struct {
	rigDevice
	model                         string
	memoryMiB                     uint64
	selected                      bool
	paused                        string
	needsSample                   bool
	hasTemp                       bool
	temp                          int
	fault                         string
	sample                        time.Time
	resumeAfter                   time.Time
	rate                          uint64
	lease                         rigLease
	start                         time.Time
	stop                          chan struct{}
	timer                         *time.Timer
	assigned, completed, canceled big.Int
}

type rig struct {
	mu            sync.Mutex
	now           func() time.Time
	slot, workers uint32
	lo, hi, next  uint64
	exhausted     bool
	job           [32]byte
	seen          map[[32]byte]struct{}
	lanes         map[string]*rigLane
	order         []string
}

func newRig(slot, workers uint32, devices []rigDevice) (*rig, error) {
	lo, hi, err := rigPartition(slot, workers)
	if err != nil {
		return nil, err
	}
	r := &rig{now: time.Now, slot: slot, workers: workers, lo: lo, hi: hi,
		lanes: make(map[string]*rigLane), seen: make(map[[32]byte]struct{})}
	for _, info := range devices {
		if strings.TrimSpace(info.ID) != info.ID || info.ID == "" || len(info.ID) > 128 ||
			r.lanes[info.ID] != nil || info.LimitC <= 1 || info.LimitC > 125 {
			return nil, errRigInput
		}
		r.lanes[info.ID] = &rigLane{rigDevice: info}
		r.order = append(r.order, info.ID)
	}
	return r, nil
}

func (d *rigLane) release(done uint64) {
	if d.stop == nil {
		return
	}
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	close(d.stop)
	d.completed.Add(&d.completed, new(big.Int).SetUint64(done))
	d.canceled.Add(&d.canceled, new(big.Int).SetUint64(d.lease.Count-done))
	d.stop, d.lease = nil, rigLease{}
}

func (d *rigLane) pause(reason string, at time.Time) {
	d.release(0)
	if d.paused == "" || reason == "" {
		d.paused = reason
	}
	if reason != "" {
		// Repeated status reads while paused must not keep moving this
		// boundary past a sensor query that started after the fault.
		if !d.needsSample || reason == "paused" {
			d.resumeAfter = at
		}
		d.needsSample = true
	}
	d.rate = 0
}

func (d *rigLane) safe(now time.Time) bool {
	if !d.hasTemp || now.Before(d.sample) || now.Sub(d.sample) >= rigSampleLimit {
		if d.hasTemp && d.paused == "" {
			d.fault = "stale"
		}
		pauseAt := now
		if d.hasTemp && !now.Before(d.sample) {
			// A delayed poll detects expiry at the end of the sample's lifetime.
			pauseAt = d.sample.Add(rigSampleLimit)
		}
		d.hasTemp = false
		if d.selected {
			d.pause("telemetry", pauseAt)
		}
		return false
	}
	if d.temp >= d.LimitC {
		if d.paused == "" {
			d.fault = "hot"
		}
		if d.selected {
			d.pause("hot", now)
		}
		return false
	}
	if d.stop != nil && !now.Before(d.lease.Deadline) {
		d.fault = "timeout"
		d.pause("timeout", now)
		return false
	}
	return true
}

// started comes from the local monotonic clock at the start of the query.
// Delivery delay consumes the telemetry budget, including for the first lease.
func (r *rig) Sample(id string, started time.Time, tempC int, valid bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.lanes[id]
	if d == nil {
		return errRigInput
	}
	now := r.now()
	d.safe(now)
	d.hasTemp = valid && tempC > 0 && tempC <= 125 &&
		started.After(d.sample) && started.After(d.resumeAfter) &&
		!started.After(now) && now.Sub(started) < rigSampleLimit
	if !d.hasTemp && d.paused == "" {
		d.fault = "missing"
		if !started.IsZero() && now.Sub(started) >= rigSampleLimit {
			d.fault = "stale"
		}
	}
	if d.hasTemp {
		d.temp, d.sample = tempC, started
	}
	if !d.safe(now) {
		d.resumeAfter = now
		return errRigPause
	}
	d.needsSample = false
	if d.paused == "" {
		d.fault = ""
	}
	return nil
}

func (r *rig) Select(id string, enabled bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.lanes[id]
	if d == nil {
		return errRigInput
	}
	if !enabled {
		d.safe(r.now())
		d.selected = false
		d.pause("", time.Time{})
		return nil
	}
	if !d.safe(r.now()) || d.needsSample || d.paused != "" {
		return errRigPause
	}
	d.selected = true
	return nil
}

func (r *rig) Pause(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.lanes[id]
	if d == nil || !d.selected {
		return errRigInput
	}
	now := r.now()
	d.safe(now)
	d.pause("paused", now)
	return nil
}

func (r *rig) Resume(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.lanes[id]
	if d == nil || !d.selected || !d.safe(r.now()) || d.needsSample || d.paused == "" {
		return errRigPause
	}
	d.paused = ""
	d.fault = ""
	return nil
}

func (r *rig) cancel() {
	now := r.now()
	for _, d := range r.lanes {
		if d.stop != nil {
			// A job change must not erase an expiry while its timer waits for mu.
			d.safe(now)
			d.release(0)
		}
	}
	r.job = [32]byte{}
	r.exhausted = false
}

func (r *rig) Cancel() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancel()
}

// Re-announcing the current job is idempotent. Never reset the cursor of an
// old job. Bounded session history fails closed instead of evicting IDs.
func (r *rig) Activate(job [32]byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if job == ([32]byte{}) {
		r.cancel()
		return errRigJob
	}
	if r.job == job {
		return nil
	}
	if _, used := r.seen[job]; used || len(r.seen) >= rigJobLimit {
		return errRigJob
	}
	r.cancel()
	r.job, r.next = job, r.lo
	r.seen[job] = struct{}{}
	return nil
}

func (r *rig) Assign(id string, job [32]byte) (rigLease, error) {
	return r.AssignBounded(id, job, rigMaxBatch)
}

// Reserve only the positions the worker can consume in one dispatch.
func (r *rig) AssignBounded(id string, job [32]byte, maxCount uint64) (rigLease, error) {
	if maxCount == 0 || maxCount > rigMaxBatch {
		return rigLease{}, errRigInput
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.exhausted || job == ([32]byte{}) || job != r.job {
		return rigLease{}, errRigJob
	}
	now := r.now()
	d := r.lanes[id]
	if d == nil || !d.selected || !d.safe(now) || d.paused != "" {
		return rigLease{}, errRigPause
	}
	if d.stop != nil {
		return rigLease{}, errRigLease
	}
	count := rigFirstBatch
	if d.rate != 0 {
		count = max(uint64(1), d.rate/uint64(time.Second/rigSlice))
	}
	count = min(count, maxCount)
	// hi-next+1 overflows for a full space. Compare offsets before adding.
	if count-1 >= r.hi-r.next {
		count = r.hi - r.next + 1
		r.exhausted = true
	}
	deadline := now.Add(rigLeaseLimit)
	if stale := d.sample.Add(rigSampleLimit); stale.Before(deadline) {
		deadline = stale
	}
	d.stop = make(chan struct{})
	d.lease = rigLease{job, id, r.next, count, deadline, d.stop}
	// Stop cannot retract a callback already queued. Only the lease that
	// created this timer may be canceled, even after a rapid job change.
	stop := d.stop
	d.timer = time.AfterFunc(deadline.Sub(r.now()), func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if d.stop == stop {
			d.safe(deadline)
		}
	})
	d.start = now
	d.assigned.Add(&d.assigned, new(big.Int).SetUint64(count))
	if !r.exhausted {
		r.next += count
	}
	return d.lease, nil
}

// Complete accepts one matching report per lease. The unprocessed suffix is
// discarded permanently. No report here can confer consensus work or rewards.
func (r *rig) Complete(lease rigLease, done uint64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.lanes[lease.Device]
	if d == nil || d.stop == nil || d.lease != lease || r.job != lease.Job {
		return errRigLease
	}
	now := r.now()
	if !d.safe(now) || d.paused != "" || done > lease.Count || now.Before(d.start) {
		return errRigLease
	}
	elapsed := now.Sub(d.start)
	// A completion can share the assignment's clock tick.
	if done > 0 && elapsed > 0 {
		// Count <= 2^32, so the product and the filtered sum fit in uint64.
		rate := done * uint64(time.Second) / uint64(elapsed)
		if d.rate == 0 {
			d.rate = rate
		} else {
			d.rate = (3*d.rate + rate) / 4
		}
	}
	d.release(done)
	return nil
}

type rigDeviceStats struct {
	ID           string `json:"id"`
	Model        string `json:"model,omitempty"`
	MemoryMiB    uint64 `json:"memoryMiB,omitempty"`
	Selected     bool   `json:"selected"`
	State        string `json:"state"`
	TemperatureC *int   `json:"temperatureC"`
	NeedsReading bool  `json:"needsReading"`
	LimitC       int    `json:"limitC"`
	Rate         uint64 `json:"rate"`
	Assigned     string `json:"assigned"`
	Completed    string `json:"completed"`
	Canceled     string `json:"canceled"`
	Active       bool   `json:"active"`
}

type rigStats struct {
	Slot      uint32           `json:"slot"`
	Workers   uint32           `json:"workers"`
	Job       string           `json:"job"`
	Exhausted bool             `json:"exhausted"`
	Devices   []rigDeviceStats `json:"devices"`
}

func (r *rig) Stats() rigStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := rigStats{Slot: r.slot, Workers: r.workers, Exhausted: r.exhausted,
		Devices: make([]rigDeviceStats, 0, len(r.order))}
	if r.job != ([32]byte{}) {
		s.Job = hex.EncodeToString(r.job[:])
	}
	now := r.now()
	for _, id := range r.order {
		d := r.lanes[id]
		d.safe(now)
		state := d.paused
		switch {
		case !d.selected:
			state = "off"
		case d.paused != "":
		case d.stop != nil:
			state = "busy"
		case s.Job == "":
			state = "idle"
		case r.exhausted:
			state = "exhausted"
		default:
			state = "ready"
		}
		var temperature *int
		if d.hasTemp {
			v := d.temp
			temperature = &v
		}
		s.Devices = append(s.Devices, rigDeviceStats{
			Model: d.model, MemoryMiB: d.memoryMiB,
			ID: id, Selected: d.selected, State: state, TemperatureC: temperature, NeedsReading: d.needsSample,
			LimitC: d.LimitC, Rate: d.rate, Assigned: d.assigned.String(),
			Completed: d.completed.String(), Canceled: d.canceled.String(), Active: d.stop != nil,
		})
	}
	return s
}
