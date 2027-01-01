package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log"
	"math/big"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const miningReportURL = "https://explorer.rasterchain.org/api/v1/mining-report"

type miningReport struct {
	ChainID        int    `json:"chainId"`
	Session        string `json:"session"`
	Sequence       uint64 `json:"sequence"`
	Mode           string `json:"mode"`
	Attempts       string `json:"attempts"`
	Seconds        int    `json:"seconds"`
	ExpectedStrong string `json:"expectedStrong"`
	FoundStrong    uint64 `json:"foundStrong"`
}

type attemptCounter struct {
	mu      sync.Mutex
	counts  map[*attemptJob]uint64
	found   uint64
	started time.Time
}

type attemptJob struct {
	counter *attemptCounter
	strong  *big.Int
	bound   [32]byte
	all     bool
}

func (c *attemptCounter) job(strong *big.Int) *attemptJob {
	j := &attemptJob{counter: c, strong: new(big.Int).Set(strong), all: strong.BitLen() > 256}
	if !j.all {
		strong.FillBytes(j.bound[:])
	}
	return j
}

// Count every successfully read GPU row, including drained lanes, stale jobs
// and rows following an earlier candidate. These are unverified observations,
// independent of the search bound, CPU seal checks, acceptance and rewards.
func (j *attemptJob) record(rows [][2][32]byte) {
	var found uint64
	for i := range rows {
		if j.all || bytes.Compare(rows[i][1][:], j.bound[:]) < 0 {
			found++
		}
	}
	c := j.counter
	c.mu.Lock()
	if c.counts != nil {
		c.counts[j] += uint64(len(rows))
		c.found += found
	}
	c.mu.Unlock()
}

// One consumer rotates the complete window. Network I/O and arithmetic
// never hold the counter lock. Drop overlong windows and partial shutdowns.
func (c *attemptCounter) rotate(now time.Time) (miningReport, bool) {
	next := make(map[*attemptJob]uint64)
	c.mu.Lock()
	counts, found, start := c.counts, c.found, c.started
	c.counts, c.found, c.started = next, 0, now
	c.mu.Unlock()

	seconds := int(now.Sub(start).Round(time.Second) / time.Second)
	if seconds < 1 || seconds > 180 || found > 1<<31-1 {
		return miningReport{}, false
	}
	var total uint64
	var sum, term big.Int
	for j, n := range counts {
		total += n
		sum.Add(&sum, term.Mul(term.SetUint64(n), j.strong))
	}
	if total == 0 {
		return miningReport{}, false
	}
	// E[hits] = sum(rows per job * strict strong target) / 2^256.
	expected := new(big.Float).SetInt(&sum)
	expected.SetMantExp(expected, -256)
	return miningReport{
		ChainID:        45780,
		Attempts:       strconv.FormatUint(total, 10),
		Seconds:        seconds,
		ExpectedStrong: expected.Text('g', 32),
		FoundStrong:    found,
	}, true
}

func startAttemptReports(ctx context.Context, pooled bool) *attemptCounter {
	c := &attemptCounter{counts: make(map[*attemptJob]uint64), started: time.Now()}
	go func() {
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			c.mu.Lock()
			c.counts = nil
			c.mu.Unlock()
			log.Print("Mining reports disabled: could not create a random session")
			return
		}
		session := hex.EncodeToString(id[:])
		mode := "solo"
		if pooled {
			mode = "pool"
		}
		client := miningReportClient()
		defer client.CloseIdleConnections()
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		var sequence uint64
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if r, ok := c.rotate(time.Now()); ok {
					sequence++
					r.Session, r.Sequence, r.Mode = session, sequence, mode
					postMiningReport(ctx, client, r)
				}
			}
		}
	}()
	return c
}

func miningReportClient() *http.Client {
	return &http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true},
		Timeout:       3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func postMiningReport(ctx context.Context, client *http.Client, report miningReport) {
	body, err := json.Marshal(report)
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, miningReportURL, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if resp, err := client.Do(req); err == nil {
		resp.Body.Close()
	}
}
