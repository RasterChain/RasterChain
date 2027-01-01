// Native OpenCL operations. The caller owns serialization and device authorization.
package main

/*
#include "worker.h"
*/
import "C"
import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
)

// Mirror program.py. All draws and intermediate sums wrap at 32 bits.
func poclSource(period, segments uint32) []byte {
	fnv := func(a, b uint32) uint32 { return (a ^ b) * 16777619 }
	z := fnv(0x811c9dc5, period)
	w := fnv(z, 0)
	x := fnv(w, period)
	c := fnv(x, 0)
	draw := func() uint32 {
		z = 36969*(z&65535) + (z >> 16)
		w = 18000*(w&65535) + (w >> 16)
		c = 69069*c + 1234567
		x ^= x << 17
		x ^= x >> 13
		x ^= x << 5
		return (((z << 16) + w) ^ c) + x
	}
	var dst, src [32]int
	for i := range dst {
		dst[i], src[i] = i, i
	}
	for i := 31; i > 0; i-- {
		for _, order := range []*[32]int{&dst, &src} {
			j := draw() % uint32(i+1)
			order[i], order[j] = order[j], order[i]
		}
	}
	reg := func(i int) string { return "regs[" + strconv.Itoa(i) + "]" }
	ops := make([]string, 0, 33)
	merge := func(d int, term string) {
		s := draw()
		r := int(s>>16)%31 + 1
		v := reg(d)
		variants := [...]string{
			"(" + v + "*33u)+(" + term + ")", "(" + v + "^(" + term + "))*33u",
			"rotate(" + v + "," + strconv.Itoa(r) + "u)^(" + term + ")",
			"rotate(" + v + "," + strconv.Itoa(32-r) + "u)^(" + term + ")",
		}
		ops = append(ops, v+"="+variants[s%4]+";")
	}
	for i := 0; i < 18; i++ {
		if i < 11 {
			merge(dst[len(ops)], "cache["+reg(src[i])+"&4095u]")
		}
		pair := int(draw() % (32 * 31))
		a, b := pair%32, pair/32
		if b >= a {
			b++
		}
		u, v := reg(a), reg(b)
		terms := [...]string{
			u + "+" + v, u + "*" + v, "mul_hi(" + u + "," + v + ")", "min(" + u + "," + v + ")",
			"rotate(" + u + "," + v + ")", "rotate(" + u + ",0u-" + v + ")", u + "&" + v, u + "|" + v,
			u + "^" + v, "clz(" + u + ")+clz(" + v + ")", "popcount(" + u + ")+popcount(" + v + ")",
		}
		merge(dst[len(ops)], terms[draw()%11])
	}
	merge(0, "words.x")
	for i, component := range "yzw" {
		merge(dst[29+i], "words."+string(component))
	}
	return []byte(strings.Replace(C.GoString(C.rp_template(C.uint32_t(segments))), "/*PROGRAM*/", strings.Join(ops, "\n        "), 1))
}

func openCLPrepare(p *C.rp_worker, period uint32, src []byte) error {
	if len(src) == 0 || C.rp_prepare(p, C.uint32_t(period), (*C.uint8_t)(&src[0]), C.uint32_t(len(src))) != 0 {
		return errors.New("OpenCL period compilation or binding failed")
	}
	return nil
}

func validOpenCLBatch(first, count uint64) bool {
	return count > 0 && count <= 4 && first <= ^uint64(0)-(count-1)
}

func openCLBatch(p *C.rp_worker, height uint64, job [32]byte, first uint64, rows [][2][32]byte) error {
	count := uint64(len(rows))
	if !validOpenCLBatch(first, count) {
		return errors.New("invalid OpenCL batch range")
	}
	if C.rp_batch(p, C.uint64_t(height), (*C.uint8_t)(&job[0]), C.uint64_t(first), C.uint32_t(count), (*C.uint8_t)(&rows[0][0][0])) != 0 {
		return errors.New("OpenCL evaluation failed or unsupported height")
	}
	return nil
}

type poclWorker struct {
	gpu      *gpuBinding // nil only for the isolated PoCL CPU adapter
	run      sync.Mutex
	mu       sync.Mutex
	p        *C.rp_worker
	period   uint64
	epoch    uint64
	segments uint32
}

type gpuBinding struct {
	owner   *miningSession
	rig     *rig
	monitor *telemetryMonitor
	lane    *rigLane
	id      string
	uuid    [16]byte
}

func bindSelectedGPU(m *miningSession, lane string) (*gpuBinding, error) {
	if m == nil || !gpuUUID.MatchString(lane) {
		return nil, errRigInput
	}
	raw, err := hex.DecodeString(strings.ReplaceAll(lane[4:], "-", ""))
	if err != nil || [16]byte(raw) == ([16]byte{}) {
		return nil, errRigInput
	}
	m.mu.Lock()
	if m.telemetry == nil || m.rig == nil {
		m.mu.Unlock()
		return nil, errRigPause
	}
	m.rig.mu.Lock()
	g := &gpuBinding{m, m.rig, m.telemetry, m.rig.lanes[lane], lane, [16]byte(raw)}
	m.rig.mu.Unlock()
	m.mu.Unlock()
	if !g.allowed(nil) {
		return nil, errRigPause
	}
	return g, nil
}

func (g *gpuBinding) matches(m *miningSession, lane string) bool {
	return g == nil || (g.owner == m && g.id == lane)
}

// A monitor restart or inventory replacement requires a new binding.
func (g *gpuBinding) allowed(lease *rigLease) bool {
	if g == nil {
		return true
	}
	g.owner.mu.Lock()
	defer g.owner.mu.Unlock()
	if g.owner.rig != g.rig || g.owner.telemetry != g.monitor {
		return false
	}
	select {
	case <-g.monitor.done:
		return false
	default:
	}
	g.rig.mu.Lock()
	defer g.rig.mu.Unlock()
	d := g.lane
	if d == nil || g.rig.lanes[g.id] != d || d.ID != g.id || d.LimitC > 84 ||
		!d.selected || d.needsSample || d.paused != "" || !d.safe(g.rig.now()) {
		return false
	}
	if lease == nil {
		return d.stop == nil
	}
	return d.stop != nil && d.lease == *lease && lease.Device == g.id && g.rig.job == lease.Job
}

func prepareSelectedGPU(ctx context.Context, m *miningSession, lane, dir string, height uint64, progress func(uint32, uint32)) (*poclWorker, error) {
	g, err := bindSelectedGPU(m, lane)
	if err != nil {
		return nil, err
	}
	d, err := datasetFor(height)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Reject unsupported devices before committing CPU time or disk space.
	// Resolve again at context creation after the potentially long cache build.
	uuid := g.uuid
	if C.rp_find_gpu((*C.uint8_t)(&uuid[0])) == nil {
		return nil, errNoGPU
	}
	path, digest, err := d.ensure(ctx, dir, g, progress)
	if err != nil {
		return nil, err
	}
	return prepareOpenCLGPU(ctx, path, height, digest, g)
}

// Precompile outside the lease. A physical device still requires telemetry.
func (w *poclWorker) PrepareHeight(height uint64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.prepareLocked(height)
}

func (w *poclWorker) prepareLocked(height uint64) error {
	if w.p == nil || height == 0 || height/120960 != w.epoch || height/60 > 214748364 {
		return errors.New("unsupported height or wrong OpenCL dataset epoch")
	}
	period := height / 60
	if w.period != period {
		src := poclSource(uint32(period), w.segments)
		if !w.gpu.allowed(nil) {
			return errRigPause
		}
		if err := openCLPrepare(w.p, uint32(period), src); err != nil {
			return err
		}
		w.period = period
	}
	return nil
}

func (w *poclWorker) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	C.rp_close(w.p)
	w.p = nil
}

// The caller serializes access. Only real rows come back from the four tiles.
func (w *poclWorker) batch(height uint64, lease rigLease) ([][2][32]byte, error) {
	first, count, job := lease.First, lease.Count, lease.Job
	if !validOpenCLBatch(first, count) {
		return nil, errRigLease
	}
	rows := make([][2][32]byte, count)
	if !w.gpu.allowed(&lease) {
		return nil, errRigPause
	}
	if err := openCLBatch(w.p, height, job, first, rows); err != nil {
		return nil, err
	}
	return rows, nil
}

const poclEpochZeroDigest = "93ec6e928e70ecb1a4e96762735b9619e75a963a75ca028abf83533130fe9da7"

func prepareOpenCLGPU(ctx context.Context, path string, height uint64, expectedDigest string, gpu *gpuBinding) (*poclWorker, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if gpu == nil || !gpu.allowed(nil) {
		return nil, errRigPause
	}
	uuid := gpu.uuid
	device := C.rp_find_gpu((*C.uint8_t)(&uuid[0]))
	if device == nil {
		return nil, errNoGPU
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !gpu.allowed(nil) {
		return nil, errRigPause
	}
	var size C.uint64_t
	p := C.rp_open_gpu(C.uint64_t(height), &size, device)
	return loadOpenCL(ctx, path, height, expectedDigest, gpu, p, size)
}

func loadOpenCL(ctx context.Context, path string, height uint64, expectedDigest string, gpu *gpuBinding, p *C.rp_worker, bytes C.uint64_t) (*poclWorker, error) {
	w := &poclWorker{gpu: gpu, p: p, period: ^uint64(0), epoch: height / 120960}
	if w.p == nil {
		return nil, errors.New("invalid dataset height or selected OpenCL device unavailable")
	}
	ready := false
	defer func() {
		if !ready {
			w.Close()
		}
	}()
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	size := int(bytes)
	if s, err := f.Stat(); err != nil || !s.Mode().IsRegular() || s.Size() != int64(size) {
		return nil, errors.New("unexpected OpenCL dataset size")
	}
	digest := sha256.New()
	buf := make([]byte, 256<<20)
	for left := size; left > 0; {
		part := buf[:min(left, len(buf))]
		if _, err := io.ReadFull(f, part); err != nil {
			return nil, err
		}
		digest.Write(part)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !gpu.allowed(nil) {
			return nil, errRigPause
		}
		if C.rp_upload(w.p, (*C.uint8_t)(&part[0]), C.uint32_t(len(part))) != 0 {
			return nil, errors.New("OpenCL dataset upload failed")
		}
		w.segments++
		left -= len(part)
	}
	if hex.EncodeToString(digest.Sum(nil)) != expectedDigest {
		return nil, errors.New("wrong OpenCL dataset digest")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := w.PrepareHeight(height); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !gpu.allowed(nil) {
		return nil, errRigPause
	}
	ready = true
	return w, nil
}
