// Explicitly selected NVIDIA devices for the guarded headless client.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/big"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// The runtime owns one fixed inventory. The shared device controller refuses
// inventory replacement while the native backend owns it.
type miningSession struct {
	mu          sync.Mutex
	telemetryMu sync.Mutex
	telemetry   *telemetryMonitor
	rig         *rig
	native      *gpuMiner
}

type gpuMiner struct {
	ctx     context.Context
	cancel  context.CancelFunc
	run     sync.Mutex
	close   sync.Once
	session miningSession
	dir     string
	ids     []string
	workers []*poclWorker
	attempts *attemptCounter
}

func miningDeviceID(id string) string {
	if !gpuUUID.MatchString(id) {
		return ""
	}
	return "GPU-" + strings.ToLower(id[4:])
}

func readWaitingMiningDevices(ctx context.Context) map[string]miningDeviceReading {
	r, err := readNVIDIA(ctx, exec.CommandContext)
	if err != nil {
		return nil
	}
	readings := make(map[string]miningDeviceReading, len(r.lanes))
	for id, lane := range r.lanes {
		if lane.hasTemp {
			readings[id] = miningDeviceReading{temperature: lane.temp, sample: lane.sample}
		}
	}
	return readings
}

// Observe the guarded rig without invoking Stats or safe, which can revoke a lease.
func (g *gpuMiner) miningReadings(now time.Time) map[string]miningDeviceReading {
	r := g.session.rig
	r.mu.Lock()
	defer r.mu.Unlock()
	readings := make(map[string]miningDeviceReading, len(g.ids))
	for _, id := range g.ids {
		lane := r.lanes[id]
		fresh := lane.hasTemp && !now.Before(lane.sample) && now.Sub(lane.sample) < rigSampleLimit
		reading := miningDeviceReading{
			completed: lane.completed.Uint64(),
			paused: g.ctx.Err() != nil || !lane.selected || lane.paused != "" ||
				!fresh || lane.temp >= lane.LimitC || lane.stop != nil && !now.Before(lane.lease.Deadline),
		}
		if fresh {
			reading.temperature, reading.sample = lane.temp, lane.sample
		}
		readings[id] = reading
	}
	return readings
}

// The caller must check the launch guard and operator opt-in before opening.
// No GPU context, dataset or work is started by inventory or polling.
func openGPUMiner(ctx context.Context, ids []string, cacheDir string, cutoff int) (*gpuMiner, error) {
	if ctx == nil || len(ids) == 0 || cutoff < 2 || cutoff > 84 || !filepath.IsAbs(cacheDir) {
		return nil, errRigInput
	}
	g := &gpuMiner{dir: cacheDir}
	seen := make(map[string]bool)
	for _, id := range ids {
		id = miningDeviceID(id)
		if id == "" || seen[id] || id == "GPU-00000000-0000-0000-0000-000000000000" {
			return nil, errRigInput
		}
		g.ids = append(g.ids, id)
		seen[id] = true
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r, err := readNVIDIA(ctx, exec.CommandContext)
	if err != nil {
		return nil, err
	}
	// The first driver query may include driver startup. Collect a fresh
	// inventory before selecting anything. A paused worker never auto-resumes.
	retry := false
	for _, id := range g.ids {
		lane := r.lanes[id]
		if lane == nil || lane.fault == "missing" || lane.temp >= cutoff {
			retry = false
			break
		}
		if lane.fault == "stale" || time.Since(lane.sample) >= rigSampleLimit {
			retry = true
		}
	}
	if retry {
		log.Print("First NVIDIA temperature sample expired. Reading the selected GPUs again before starting")
		r, err = readNVIDIA(ctx, exec.CommandContext)
		if err != nil {
			return nil, err
		}
	}
	for _, id := range g.ids {
		if r.lanes[id] == nil {
			return nil, fmt.Errorf("%s was not detected. List available UUIDs with nvidia-smi -L", id)
		}
		r.lanes[id].LimitC = cutoff
		if err := r.Select(id, true); err != nil {
			return nil, deviceFailure(r, id, err)
		}
		log.Printf("Selected %s (%s), %d °C, cutoff %d °C", id, r.lanes[id].model, r.lanes[id].temp, cutoff)
	}
	g.ctx, g.cancel = context.WithCancel(ctx)
	g.session.rig, g.session.native = r, g
	g.workers = make([]*poclWorker, len(g.ids))
	if err := g.session.startTelemetry(); err != nil {
		g.cancel()
		return nil, err
	}
	context.AfterFunc(g.ctx, g.Close)
	return g, nil
}

func deviceFailure(r *rig, id string, cause error) error {
	if !errors.Is(cause, errRigPause) && !errors.Is(cause, errRigLease) {
		return fmt.Errorf("%s: %w", id, cause)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.lanes[id]
	if d == nil {
		return fmt.Errorf("%s is missing from the NVIDIA inventory", id)
	}
	reason := "device monitoring is no longer active"
	switch d.fault {
	case "stale":
		reason = "temperature sample expired (one-second limit). Check nvidia-smi response time"
	case "missing":
		reason = "no valid temperature reading. Check the NVIDIA driver and nvidia-smi"
	case "hot":
		reason = fmt.Sprintf("temperature reached the %d °C cutoff. Let the card cool", d.LimitC)
	case "timeout":
		reason = "GPU dispatch exceeded its deadline. Check device load and driver availability"
	}
	return fmt.Errorf("%s: %s. Restart mining explicitly after resolving the issue", id, reason)
}

func (g *gpuMiner) Close() {
	g.close.Do(func() {
		g.cancel()
		g.session.rig.Cancel()
		g.session.stopTelemetry()
		g.run.Lock()
		defer g.run.Unlock()
		for _, w := range g.workers {
			if w != nil {
				w.Close()
			}
		}
	})
}

// Prepare can run before taking a head snapshot, so normal block arrivals
// don't repeatedly interrupt the much longer first dataset generation.
func (g *gpuMiner) Prepare(ctx context.Context, height uint64) error {
	if ctx == nil || height == 0 {
		return errRigInput
	}
	if !g.run.TryLock() {
		return errRigBusy
	}
	defer g.run.Unlock()
	if err := g.ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(g.ctx, cancel)
	defer stop()
	return g.prepareLocked(ctx, height)
}

// Serialize preparation to bound host memory during uploads. Never keep both
// an old and a new epoch resident on a device at the same time.
func (g *gpuMiner) prepareLocked(ctx context.Context, height uint64) error {
	for i, id := range g.ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		w := g.workers[i]
		if w != nil && w.epoch != height/120960 {
			w.Close()
			w, g.workers[i] = nil, nil
		}
		if w == nil {
			next, err := prepareSelectedGPU(ctx, &g.session, id, g.dir, height, nil)
			if err != nil {
				return deviceFailure(g.session.rig, id, err)
			}
			g.workers[i] = next
		} else {
			if !w.gpu.allowed(nil) {
				return deviceFailure(g.session.rig, id, errRigPause)
			}
			if err := w.PrepareHeight(height); err != nil {
				return deviceFailure(g.session.rig, id, err)
			}
		}
	}
	// An earlier device may have gone stale during a later upload.
	if err := g.ready(); err != nil {
		return err
	}
	return ctx.Err()
}

func (g *gpuMiner) ready() error {
	if err := g.ctx.Err(); err != nil {
		return err
	}
	for _, w := range g.workers {
		if !w.gpu.allowed(nil) {
			return deviceFailure(g.session.rig, w.gpu.id, errRigPause)
		}
	}
	return nil
}

type gpuResult struct {
	nonce uint64
	mix   common.Hash
	err   error
}

// Search returns a candidate only. The caller independently checks the seal
// and current head before accepting it. A repeat with a tighter bound on the
// same job continues at the rig's next unassigned nonce.
func (g *gpuMiner) Search(ctx context.Context, height uint64, workID common.Hash, bound, strong *big.Int) (uint64, common.Hash, error) {
	if ctx == nil || height == 0 || workID == (common.Hash{}) || bound == nil || bound.Sign() <= 0 ||
		bound.Cmp(new(big.Int).Lsh(big.NewInt(1), 256)) > 0 {
		return 0, common.Hash{}, errRigInput
	}
	if !g.run.TryLock() {
		return 0, common.Hash{}, errRigBusy
	}
	defer g.run.Unlock()
	if err := g.ctx.Err(); err != nil {
		return 0, common.Hash{}, err
	}
	job, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(g.ctx, cancel)
	defer stop()
	if err := g.prepareLocked(job, height); err != nil {
		return 0, common.Hash{}, err
	}
	if err := job.Err(); err != nil {
		return 0, common.Hash{}, err
	}
	if err := g.session.rig.Activate(workID); err != nil {
		return 0, common.Hash{}, err
	}
	target := new(big.Int).Set(bound)
	var observation *attemptJob
	if g.attempts != nil {
		observation = g.attempts.job(strong)
	}
	results := make(chan gpuResult, len(g.workers))
	for _, w := range g.workers {
		go func(worker *poclWorker) {
			results <- worker.searchGPU(job, height, workID, target, observation)
		}(w)
	}
	first := <-results
	cancel()
	// A queued OpenCL dispatch cannot be retracted. Drain every lane before
	// another job, epoch change or shutdown may touch these handles.
	for i := 1; i < len(g.workers); i++ {
		<-results
	}
	if err := ctx.Err(); err != nil {
		return 0, common.Hash{}, err
	}
	if err := g.ready(); err != nil {
		return 0, common.Hash{}, err
	}
	return first.nonce, first.mix, first.err
}

// Search owns this handle until all lanes return. Every dispatch consumes a
// distinct lease from the shared rig, including discarded partial batches.
func (w *poclWorker) searchGPU(ctx context.Context, height uint64, workID common.Hash, target *big.Int, observation *attemptJob) gpuResult {
	r := w.gpu.rig
	var value big.Int
	for ctx.Err() == nil {
		lease, err := r.AssignBounded(w.gpu.id, workID, 4)
		if err != nil {
			return gpuResult{err: deviceFailure(r, w.gpu.id, err)}
		}
		if err := ctx.Err(); err != nil {
			_ = r.Complete(lease, 0)
			return gpuResult{err: err}
		}
		rows, err := w.batch(height, lease)
		if err != nil || ctx.Err() != nil {
			_ = r.Complete(lease, 0)
			if err == nil {
				if observation != nil {
					observation.record(rows)
				}
				err = ctx.Err()
			}
			return gpuResult{err: deviceFailure(r, w.gpu.id, err)}
		}
		err = r.Complete(lease, uint64(len(rows)))
		if observation != nil {
			observation.record(rows)
		}
		if err != nil {
			return gpuResult{err: deviceFailure(r, w.gpu.id, err)}
		}
		for i, row := range rows {
			if value.SetBytes(row[1][:]).Cmp(target) < 0 {
				return gpuResult{nonce: lease.First + uint64(i), mix: row[0]}
			}
		}
	}
	return gpuResult{err: ctx.Err()}
}
