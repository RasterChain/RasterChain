package main

import (
	"context"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAttemptWindows(t *testing.T) {
	start := time.Now()
	c := &attemptCounter{counts: make(map[*attemptJob]uint64), started: start}
	target := new(big.Int).Lsh(big.NewInt(1), 255)
	half := c.job(target)
	quarter := c.job(target.Rsh(target, 1))
	rows := make([][2][32]byte, 4)
	for i, b := range []byte{128, 127, 64, 63} {
		rows[i][1][0] = b
	}
	half.record(rows)
	quarter.record(rows[2:])
	r, ok := c.rotate(start.Add(time.Minute))
	if !ok || r.Seconds != 60 || r.Attempts != "6" || r.FoundStrong != 4 || r.ExpectedStrong != "2.5" {
		t.Fatalf("strict thresholds, target snapshots or partial batch: %+v", r)
	}
	if _, ok := c.rotate(start.Add(2 * time.Minute)); ok {
		t.Fatal("repeated an empty interval")
	}
	half.record(rows)
	if _, ok := c.rotate(start.Add(6 * time.Minute)); ok {
		t.Fatal("reported a suspended interval")
	}
	c.job(new(big.Int).Lsh(big.NewInt(1), 256)).record(rows)
	r, ok = c.rotate(start.Add(7 * time.Minute))
	if !ok || r.Attempts != "4" || r.FoundStrong != 4 || r.ExpectedStrong != "4" {
		t.Fatalf("full range or carryover: %+v", r)
	}
}

func TestAttemptConcurrentLanes(t *testing.T) {
	start := time.Now()
	c := &attemptCounter{counts: make(map[*attemptJob]uint64), started: start}
	j := c.job(big.NewInt(1))
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 100; n++ {
				j.record(make([][2][32]byte, 4))
			}
		}()
	}
	wg.Wait()
	r, ok := c.rotate(start.Add(time.Minute))
	if !ok || r.Attempts != "3200" || r.FoundStrong != 3200 || !strings.Contains(r.ExpectedStrong, "e-") {
		t.Fatalf("lost attempts or tiny expectation: %+v", r)
	}
}

type attemptTransport func(*http.Request) (*http.Response, error)

func (f attemptTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAttemptPrivatePayload(t *testing.T) {
	client := miningReportClient()
	if client.Timeout != 3*time.Second || client.Jar != nil {
		t.Fatal("timeout or cookie policy changed")
	}
	calls := 0
	client.Transport = attemptTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls > 1 || req.Method != "POST" || req.URL.String() != "https://explorer.rasterchain.org/api/v1/mining-report" ||
			req.Header.Get("Content-Type") != "application/json" || len(req.Header) != 1 {
			t.Fatal("unexpected destination, headers or redirect")
		}
		defer req.Body.Close()
		body, err := io.ReadAll(req.Body)
		if err != nil || string(body) != `{"chainId":45780,"session":"0123456789abcdef0123456789abcdef","sequence":1,"mode":"solo","attempts":"4","seconds":60,"expectedStrong":"0.5","foundStrong":1}` {
			t.Fatalf("unexpected report %s", body)
		}
		return &http.Response{StatusCode: 307, Header: http.Header{"Location": {"https://example.invalid/"}}, Body: http.NoBody}, nil
	})
	postMiningReport(context.Background(), client, miningReport{45780, "0123456789abcdef0123456789abcdef", 1, "solo", "4", 60, "0.5", 1})
	if calls != 1 {
		t.Fatalf("sent %d requests", calls)
	}
}

func TestAttemptFlagMineOnly(t *testing.T) {
	for _, cmd := range []string{"node", "import", "export", "status", "mine"} {
		err := runClient(context.Background(), []string{cmd, "--report-mining"})
		want := "invalid command options"
		if cmd == "mine" {
			want = "mine requires --beneficiary"
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s flag handling: %v", cmd, err)
		}
	}
}
