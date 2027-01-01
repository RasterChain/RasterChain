// Local, regenerable RasterPoW-Lab/1 data. Never used as evidence of a seal.
package main

/*
#include "raster.h"
*/
import "C"
import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const chunkPages = 4096 // 1 MiB, with cancellation between native calls.

// One local builder. A waiting lane rechecks the published file under the gate.
var datasetGate = make(chan struct{}, 1)

func acquireDataset(ctx context.Context, gpu *gpuBinding) error {
	tick := time.NewTicker(telemetryInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case datasetGate <- struct{}{}:
			return nil
		case <-tick.C:
			if !gpu.allowed(nil) {
				return errRigPause
			}
		}
	}
}

type datasetSpec struct {
	epoch uint64
	pages uint32
	seed  [32]byte
	pin   string
	fill  func(start uint32, data []byte) error
}

func datasetFor(height uint64) (datasetSpec, error) {
	var pages, items C.uint32_t
	var seed [32]byte
	if C.rp_params(C.uint64_t(height), &pages, &items, (*C.uint8_t)(&seed[0])) != 0 {
		return datasetSpec{}, errors.New("unsupported dataset height")
	}
	d := datasetSpec{epoch: height / 120960, pages: uint32(pages), seed: seed}
	switch d.epoch {
	case 0:
		d.pin = poclEpochZeroDigest
	case 128:
		d.pin = "cf10d9f711c280933c474a0a90fe493613f6a36b1fec7f175f121125c3bbaad0"
	}
	d.fill = func(start uint32, data []byte) error {
		if len(data) == 0 || len(data)%256 != 0 || C.rp_dataset(C.uint64_t(height), C.uint32_t(start),
			C.uint32_t(len(data)/256), (*C.uint8_t)(&data[0]), C.uint64_t(len(data))) != 0 {
			return errors.New("native dataset generation failed")
		}
		return nil
	}
	return d, nil
}

// Called only for explicit worker preparation. Progress is in completed pages.
func EnsureDataset(ctx context.Context, height uint64, dir string, progress func(uint32, uint32)) (string, string, error) {
	d, err := datasetFor(height)
	if err != nil {
		return "", "", err
	}
	return d.ensure(ctx, dir, nil, progress)
}

func (d datasetSpec) ensure(ctx context.Context, dir string, gpu *gpuBinding, progress func(uint32, uint32)) (string, string, error) {
	check := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !gpu.allowed(nil) {
			return errRigPause
		}
		return nil
	}
	if !filepath.IsAbs(dir) {
		return "", "", errors.New("expected a managed absolute dataset directory")
	}
	if err := acquireDataset(ctx, gpu); err != nil {
		return "", "", err
	}
	defer func() { <-datasetGate }()
	if err := check(); err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", "", err
	}
	// Bind metadata and data in one atomic rename. Equal sizes across epochs
	// never imply equal datasets. Verify actual bytes before reusing a file.
	prefix := fmt.Sprintf("raster-lab1-%d-%x-%d-", d.epoch, d.seed, d.pages)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", "", err
	}
	buf := make([]byte, chunkPages*256)
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".dag") || !entry.Type().IsRegular() {
			continue
		}
		want := strings.TrimSuffix(name[len(prefix):], ".dag")
		if len(want) != 64 || d.pin != "" && want != d.pin {
			continue
		}
		path := filepath.Join(dir, name)
		f, err := os.Open(path)
		if err != nil {
			return "", "", err
		}
		h := sha256.New()
		info, err := f.Stat()
		if err == nil && info.Mode().IsRegular() && info.Size() == int64(d.pages)*256 {
			for left := info.Size(); left > 0 && err == nil; {
				if err = check(); err != nil {
					break
				}
				part := buf[:min(left, int64(len(buf)))]
				_, err = io.ReadFull(f, part)
				h.Write(part)
				left -= int64(len(part))
			}
		}
		f.Close()
		if err != nil {
			return "", "", err
		}
		if info.Size() == int64(d.pages)*256 && hex.EncodeToString(h.Sum(nil)) == want {
			return path, want, check()
		}
	}
	tmp, err := os.CreateTemp(dir, ".raster-*.partial")
	if err != nil {
		return "", "", err
	}
	defer func() {
		tmp.Close()
		os.Remove(tmp.Name())
	}()
	h := sha256.New()
	out := io.MultiWriter(tmp, h)
	for start := uint32(0); start < d.pages; {
		if err := check(); err != nil {
			return "", "", err
		}
		n := min(uint32(chunkPages), d.pages-start)
		part := buf[:n*256]
		if err := d.fill(start, part); err != nil {
			return "", "", err
		}
		if _, err := out.Write(part); err != nil {
			return "", "", err
		}
		start += n
		if progress != nil {
			progress(start, d.pages)
		}
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if d.pin != "" && sum != d.pin {
		return "", "", errors.New("generated dataset differs from recorded digest")
	}
	if err := tmp.Sync(); err != nil {
		return "", "", err
	}
	if err := tmp.Close(); err != nil {
		return "", "", err
	}
	if err := check(); err != nil {
		return "", "", err
	}
	path := filepath.Join(dir, prefix+sum+".dag")
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", "", err
	}
	return path, sum, nil
}
