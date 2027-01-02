package main

import (
	"context"
	"sync"
	"time"
)

const (
	miningRateInterval = time.Second
	miningRateMaxAge   = 2 * miningRateInterval
	waitingGPUInterval = 2 * time.Second
	waitingGPUMaxAge   = 3 * time.Second
)

type miningDeviceReading struct {
	temperature int
	sample      time.Time
	completed   uint64
	paused      bool
}

type miningDeviceStatus struct {
	ID              string   `json:"id"`
	TemperatureC    *int     `json:"temperatureC"`
	HashesPerSecond *float64 `json:"hashesPerSecond"`
	State           string   `json:"state"`
}

type miningStatusSnapshot struct {
	Phase           string               `json:"phase"`
	Devices         []miningDeviceStatus `json:"devices"`
	HashesPerSecond *float64             `json:"hashesPerSecond"`
	ElapsedSeconds  int64                `json:"elapsedSeconds"`
}

type miningStatus struct {
	mu          sync.Mutex
	ctx         context.Context
	cancel      context.CancelFunc
	started     time.Time
	ids         []string
	waitCancel  context.CancelFunc
	waitDone    chan struct{}
	waiting     map[string]miningDeviceReading
	readActive  func(time.Time) map[string]miningDeviceReading
	activeDone  chan struct{}
	previous    map[string]miningDeviceReading
	sampled     time.Time
	rates       map[string]float64
	preparing   bool
}

func newMiningStatus(ctx context.Context, ids []string) *miningStatus {
	devices := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		id = miningDeviceID(id)
		if id != "" && !seen[id] {
			devices = append(devices, id)
			seen[id] = true
		}
	}
	return startMiningStatus(ctx, devices, time.Now(), readWaitingMiningDevices)
}

func startMiningStatus(ctx context.Context, ids []string, now time.Time, query func(context.Context) map[string]miningDeviceReading) *miningStatus {
	ctx, cancel := context.WithCancel(ctx)
	wait, stop := context.WithCancel(ctx)
	s := &miningStatus{
		ctx: ctx, cancel: cancel, started: now, ids: ids,
		waitCancel: stop, waitDone: make(chan struct{}),
	}
	go func() {
		defer close(s.waitDone)
		if len(ids) == 0 {
			return
		}
		tick := time.NewTicker(waitingGPUInterval)
		defer tick.Stop()
		for wait.Err() == nil {
			limit, cancel := context.WithTimeout(wait, time.Second)
			reading := query(limit)
			cancel()
			s.mu.Lock()
			if wait.Err() == nil {
				s.waiting = reading
			}
			s.mu.Unlock()
			select {
			case <-wait.Done():
				return
			case <-tick.C:
			}
		}
	}()
	return s
}

func (s *miningStatus) stopWaiting() {
	s.waitCancel()
	<-s.waitDone
	s.mu.Lock()
	s.preparing = true
	s.mu.Unlock()
}

func (s *miningStatus) attach(g *gpuMiner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil || s.activeDone != nil {
		return
	}
	s.readActive = g.miningReadings
	s.activeDone = make(chan struct{})
	now := time.Now()
	s.sampleRates(now, s.readActive(now))
	go func() {
		defer close(s.activeDone)
		tick := time.NewTicker(miningRateInterval)
		defer tick.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-tick.C:
				s.mu.Lock()
				now := time.Now()
				s.sampleRates(now, s.readActive(now))
				s.mu.Unlock()
			}
		}
	}()
}

func (s *miningStatus) close() {
	s.cancel()
	<-s.waitDone
	s.mu.Lock()
	done := s.activeDone
	s.mu.Unlock()
	if done != nil {
		<-done
	}
}

// A baseline alone and an interval with no completed rows have no rate.
func (s *miningStatus) sampleRates(now time.Time, readings map[string]miningDeviceReading) {
	s.rates = make(map[string]float64, len(readings))
	elapsed := now.Sub(s.sampled)
	if elapsed > 0 && elapsed <= miningRateMaxAge {
		for id, reading := range readings {
			if previous, ok := s.previous[id]; ok && !previous.paused && !reading.paused && reading.completed > previous.completed {
				s.rates[id] = float64(reading.completed-previous.completed) / elapsed.Seconds()
			}
		}
	}
	s.sampled, s.previous = now, readings
}

func (s *miningStatus) MiningStatus() miningStatusSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshot(time.Now())
}

func (s *miningStatus) snapshot(now time.Time) miningStatusSnapshot {
	snapshot := miningStatusSnapshot{
		Phase: "waiting", ElapsedSeconds: int64(max(now.Sub(s.started), 0) / time.Second),
		Devices: make([]miningDeviceStatus, 0, len(s.ids)),
	}
	if s.preparing {
		snapshot.Phase = "preparing"
	}
	readings, maxAge := s.waiting, waitingGPUMaxAge
	active := s.readActive != nil
	if active {
		readings, maxAge = s.readActive(now), time.Second
		snapshot.Phase = "preparing"
	}
	var total float64
	paused := s.ctx.Err() != nil
	for _, id := range s.ids {
		device := miningDeviceStatus{ID: id, State: snapshot.Phase}
		reading, found := readings[id]
		age := now.Sub(reading.sample)
		if !reading.sample.IsZero() && age >= 0 && age < maxAge {
			device.TemperatureC = &reading.temperature
		}
		switch {
		case active && (!found || reading.paused || paused):
			device.State = "paused"
		case active && s.rates[id] > 0 && !now.Before(s.sampled) && now.Sub(s.sampled) < miningRateMaxAge:
			rate := s.rates[id]
			device.State, device.HashesPerSecond = "mining", &rate
			total += rate
		case !active && device.TemperatureC == nil:
			device.State = "unavailable"
		}
		snapshot.Devices = append(snapshot.Devices, device)
	}
	for _, device := range snapshot.Devices {
		paused = paused || device.State == "paused"
	}
	if paused {
		snapshot.Phase = "paused"
	} else if total > 0 {
		snapshot.Phase, snapshot.HashesPerSecond = "mining", &total
	}
	return snapshot
}
