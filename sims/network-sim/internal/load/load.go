// Package load paces taps at a fixed rate and summarises how long each took. It knows nothing of ISO 8583: the caller
// supplies the function that sends one tap and reports what came back (ADR 0049).
package load

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"
)

const (
	// MaxRate and MaxSeconds bound a run. MaxSeconds is longer than the control API's ordinary stale-claim window, so the
	// API extends the window by MaxSeconds for a load run (Handler.staleFor): a live run is never mistaken for a crashed one.
	MaxRate    = 1000
	MaxSeconds = 600
)

// Config is the shape of a run: Rate taps a second for Seconds seconds.
type Config struct {
	Rate    int
	Seconds int
}

// Validate refuses a run outside the bounds.
func (c Config) Validate() error {
	switch {
	case c.Rate < 1 || c.Rate > MaxRate:
		return fmt.Errorf("rate must be 1 to %d taps a second", MaxRate)
	case c.Seconds < 1 || c.Seconds > MaxSeconds:
		return fmt.Errorf("duration must be 1 to %d seconds", MaxSeconds)
	}
	return nil
}

// Sample is one tap. Latency is the time from sending the 0100 to reading the 0110.
type Sample struct {
	Latency time.Duration
	// Code is DE39 of the reply, empty when there was none.
	Code string
	// Failed means no reply came back: a timeout or a broken connection.
	Failed bool
}

// LatencyMs are percentiles in milliseconds, nearest rank, so each is a latency that really happened.
type LatencyMs struct {
	P50 float64 `json:"p50"`
	P95 float64 `json:"p95"`
	P99 float64 `json:"p99"`
	Max float64 `json:"max"`
}

// Result is the JSON a run reports.
type Result struct {
	RatePerSecond   int `json:"rate_per_second"`
	DurationSeconds int `json:"duration_seconds"`
	Planned         int `json:"planned"`
	Sent            int `json:"sent"`
	Approved        int `json:"approved"`
	Declined        int `json:"declined"`
	// Errors counts taps with no reply and taps answered 91, the issuer's own deadline.
	Errors        int            `json:"errors"`
	ResponseCodes map[string]int `json:"response_codes"`
	Latency       LatencyMs      `json:"latency_ms"`
	ElapsedMs     int64          `json:"elapsed_ms"`
	// MaxLagMs is how far behind its schedule the generator ever fell, measured when the Run loop dispatches a tap. Each tap
	// then makes database calls before its 0100 goes out, so a late 0100 does not show here; the caller also checks
	// ElapsedMs against the run's length.
	MaxLagMs int64 `json:"max_lag_ms"`
}

// Run sends Planned taps, one every 1/Rate seconds, each in its own goroutine so a slow reply never holds back the next
// tap, and waits for them all. It stops sending when ctx ends and reports what it sent with ctx's error.
func Run(ctx context.Context, cfg Config, fire func(ctx context.Context, i int) Sample) (Result, error) {
	if err := cfg.Validate(); err != nil {
		return Result{}, err
	}
	planned := cfg.Rate * cfg.Seconds
	interval := time.Second / time.Duration(cfg.Rate)
	samples := make([]Sample, planned)
	var wg sync.WaitGroup
	var lag time.Duration
	sent := 0
	// Pacing is wall-clock by nature, so this reads real time rather than the service clock.
	start := time.Now()
loop:
	for i := range planned {
		at := start.Add(time.Duration(i) * interval)
		if wait := time.Until(at); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				break loop
			case <-timer.C:
			}
		} else if ctx.Err() != nil {
			break
		}
		lag = max(lag, time.Since(at))
		sent++
		wg.Add(1)
		go func() {
			defer wg.Done()
			samples[i] = fire(ctx, i)
		}()
	}
	wg.Wait()
	res := summarize(samples[:sent])
	res.RatePerSecond, res.DurationSeconds, res.Planned, res.Sent = cfg.Rate, cfg.Seconds, planned, sent
	res.ElapsedMs, res.MaxLagMs = time.Since(start).Milliseconds(), lag.Milliseconds()
	return res, ctx.Err()
}

func summarize(samples []Sample) Result {
	res := Result{ResponseCodes: map[string]int{}}
	latencies := make([]time.Duration, 0, len(samples))
	for _, s := range samples {
		if !s.Failed {
			latencies = append(latencies, s.Latency)
		}
		switch {
		case s.Failed || s.Code == "91":
			res.Errors++
		case s.Code == "00":
			res.Approved++
		default:
			res.Declined++
		}
		if s.Code != "" {
			res.ResponseCodes[s.Code]++
		}
	}
	slices.Sort(latencies)
	toMs := func(p float64) float64 { return float64(percentile(latencies, p)) / float64(time.Millisecond) }
	res.Latency = LatencyMs{P50: toMs(0.50), P95: toMs(0.95), P99: toMs(0.99), Max: toMs(1)}
	return res
}

// percentile is the nearest-rank percentile of an ascending slice; 0 for an empty one.
func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(p * float64(len(sorted))))
	return sorted[min(max(rank, 1), len(sorted))-1]
}
