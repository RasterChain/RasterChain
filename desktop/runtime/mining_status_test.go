package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestMiningStatusWaitingPollDrains(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	status := startMiningStatus(context.Background(), []string{"gpu"}, time.Now(), func(ctx context.Context) map[string]miningDeviceReading {
		close(started)
		<-ctx.Done()
		close(stopped)
		return nil
	})
	defer status.close()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("waiting telemetry did not start")
	}
	status.stopWaiting()
	select {
	case <-stopped:
	default:
		t.Fatal("waiting telemetry was still running")
	}
	if got := status.MiningStatus(); got.Phase != "preparing" || got.Devices[0].HashesPerSecond != nil {
		t.Fatalf("unexpected status after waiting: %+v", got)
	}
}

func TestMiningStatusWaitingTemperatureExpires(t *testing.T) {
	now := time.Unix(100, 0)
	status := miningStatus{
		ctx: context.Background(), started: now, ids: []string{"gpu-a", "gpu-b"},
		waiting: map[string]miningDeviceReading{"gpu-a": {temperature: 42, sample: now}},
	}
	got := status.snapshot(now.Add(time.Second))
	if got.Phase != "waiting" || got.ElapsedSeconds != 1 || got.HashesPerSecond != nil ||
		got.Devices[0].TemperatureC == nil || *got.Devices[0].TemperatureC != 42 || got.Devices[1].State != "unavailable" {
		t.Fatalf("unexpected waiting snapshot: %+v", got)
	}
	stale := status.snapshot(now.Add(waitingGPUMaxAge))
	data, err := json.Marshal(stale.Devices[0])
	if err != nil || !strings.Contains(string(data), `"temperatureC":null,"hashesPerSecond":null`) {
		t.Fatalf("unexpected stale telemetry: %s, %v", data, err)
	}
}

func TestMiningStatusRatesRequireRecentCompletedRows(t *testing.T) {
	now := time.Unix(100, 0)
	reads := map[string]miningDeviceReading{
		"gpu-a": {temperature: 51, sample: now, completed: 200},
		"gpu-b": {temperature: 60, sample: now, completed: 800},
	}
	status := miningStatus{
		ctx: context.Background(), started: now, ids: []string{"gpu-a", "gpu-b"},
		readActive: func(time.Time) map[string]miningDeviceReading { return reads },
	}
	status.sampleRates(now, reads)
	if got := status.snapshot(now); got.Phase != "preparing" || got.HashesPerSecond != nil {
		t.Fatalf("baseline yielded rate: %+v", got)
	}
	now = now.Add(time.Second)
	reads = map[string]miningDeviceReading{
		"gpu-a": {temperature: 52, sample: now, completed: 500},
		"gpu-b": {temperature: 61, sample: now, completed: 900},
	}
	status.sampleRates(now, reads)
	got := status.snapshot(now)
	if got.Phase != "mining" || got.HashesPerSecond == nil || *got.HashesPerSecond != 400 ||
		got.Devices[0].HashesPerSecond == nil || *got.Devices[0].HashesPerSecond != 300 ||
		got.Devices[1].HashesPerSecond == nil || *got.Devices[1].HashesPerSecond != 100 {
		t.Fatalf("unexpected rates: %+v", got)
	}
	if got := status.snapshot(now.Add(miningRateMaxAge)); got.Phase != "preparing" || got.HashesPerSecond != nil || got.Devices[0].TemperatureC != nil {
		t.Fatalf("stale snapshot retained rate or temperature: %+v", got)
	}
	status.sampleRates(now.Add(time.Second), reads)
	if got := status.snapshot(now.Add(time.Second)); got.Phase != "preparing" || got.HashesPerSecond != nil {
		t.Fatalf("idle interval retained rate: %+v", got)
	}
	reads = map[string]miningDeviceReading{"gpu-a": {paused: true}, "gpu-b": {completed: 950}}
	status.sampleRates(now.Add(miningRateMaxAge), reads)
	if got := status.snapshot(now.Add(miningRateMaxAge)); got.Phase != "paused" || got.HashesPerSecond != nil || got.Devices[0].HashesPerSecond != nil {
		t.Fatalf("paused rig reported aggregate or paused-lane rate: %+v", got)
	}
}
