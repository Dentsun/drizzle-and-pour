package load

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }

func TestPercentile_NearestRank(t *testing.T) {
	sorted := make([]time.Duration, 100)
	for i := range sorted {
		sorted[i] = ms(i + 1)
	}
	for _, c := range []struct {
		p    float64
		want time.Duration
	}{{0.50, ms(50)}, {0.95, ms(95)}, {0.99, ms(99)}, {1, ms(100)}} {
		if got := percentile(sorted, c.p); got != c.want {
			t.Errorf("p%.0f = %v, want %v", c.p*100, got, c.want)
		}
	}
	if got := percentile(nil, 0.99); got != 0 {
		t.Errorf("an empty set has percentile %v, want 0", got)
	}
}

func TestSummarize_CountsAndLatency(t *testing.T) {
	samples := []Sample{
		{Latency: ms(10), Code: "00"}, {Latency: ms(20), Code: "00"}, {Latency: ms(30), Code: "51"},
		{Latency: ms(40), Code: "91"}, {Latency: ms(500), Failed: true}, {Failed: true},
	}
	r := summarize(samples)
	if r.Approved != 2 || r.Declined != 1 || r.Errors != 3 {
		t.Errorf("approved %d declined %d errors %d, want 2, 1, 3 (91 and no reply are errors)", r.Approved, r.Declined, r.Errors)
	}
	if r.ResponseCodes["00"] != 2 || r.ResponseCodes["51"] != 1 || r.ResponseCodes["91"] != 1 || len(r.ResponseCodes) != 3 {
		t.Errorf("codes %v", r.ResponseCodes)
	}
	if r.Latency.P50 != 20 || r.Latency.Max != 40 {
		t.Errorf("latency %+v, want p50 20 ms and max 40 ms over the four answered taps", r.Latency)
	}
}

func TestRun_FiresTheRateTimesTheDuration(t *testing.T) {
	var calls atomic.Int64
	res, err := Run(context.Background(), Config{Rate: 50, Seconds: 1}, func(_ context.Context, _ int) Sample {
		calls.Add(1)
		return Sample{Latency: ms(1), Code: "00"}
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 50 || res.Planned != 50 || res.Sent != 50 || res.Approved != 50 {
		t.Errorf("fired %d, planned %d sent %d approved %d, want 50 each", calls.Load(), res.Planned, res.Sent, res.Approved)
	}
	if res.ElapsedMs < 900 {
		t.Errorf("the run took %d ms, want about 1000: the taps are spread over the second, not sent at once", res.ElapsedMs)
	}
}

func TestRun_SlowTapsDoNotSlowThePace(t *testing.T) {
	// Open loop: a tap that takes 300 ms must not hold back the next ones.
	res, err := Run(context.Background(), Config{Rate: 20, Seconds: 1}, func(_ context.Context, _ int) Sample {
		time.Sleep(300 * time.Millisecond)
		return Sample{Latency: 300 * time.Millisecond, Code: "00"}
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.MaxLagMs > 150 {
		t.Errorf("the generator ran %d ms behind its schedule, want it open loop", res.MaxLagMs)
	}
}

func TestRun_CancelledStopsEarlyAndReportsWhatWasSent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int64
	res, err := Run(ctx, Config{Rate: 100, Seconds: 5}, func(_ context.Context, _ int) Sample {
		if calls.Add(1) == 10 {
			cancel()
		}
		return Sample{Code: "00"}
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error %v, want context.Canceled", err)
	}
	if res.Sent >= res.Planned || res.Sent < 10 {
		t.Errorf("sent %d of %d, want a short run of at least 10", res.Sent, res.Planned)
	}
}

func TestConfig_Validate(t *testing.T) {
	for name, c := range map[string]Config{
		"no rate": {Rate: 0, Seconds: 1}, "rate too high": {Rate: MaxRate + 1, Seconds: 1},
		"no duration": {Rate: 1, Seconds: 0}, "duration too long": {Rate: 1, Seconds: MaxSeconds + 1},
	} {
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := (Config{Rate: 100, Seconds: 300}).Validate(); err != nil {
		t.Errorf("the target run is refused: %v", err)
	}
}
