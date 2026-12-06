package clock_test

import (
	"sync"
	"testing"
	"time"

	"github.com/Dentsun/drizzle-and-pour/platform/clock"
)

func TestSystemIsUTC(t *testing.T) {
	before := time.Now()
	got := clock.System().Now()
	if got.Location() != time.UTC {
		t.Fatalf("location = %v, want UTC", got.Location())
	}
	if got.Before(before) {
		t.Fatalf("System().Now() = %v, before %v", got, before)
	}
}

func TestFakeReturnsUTC(t *testing.T) {
	zone := time.FixedZone("UTC+9", 9*3600)
	start := time.Date(2026, 12, 4, 9, 0, 0, 0, zone)
	f := clock.NewFake(start)
	got := f.Now()
	if got.Location() != time.UTC || !got.Equal(start) {
		t.Fatalf("Now() = %v, want %v in UTC", got, start)
	}
}

func TestFakeSetAndAdvance(t *testing.T) {
	start := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	f := clock.NewFake(start)
	f.Advance(90 * time.Minute)
	if want := start.Add(90 * time.Minute); !f.Now().Equal(want) {
		t.Fatalf("after Advance Now() = %v, want %v", f.Now(), want)
	}
	reset := start.AddDate(0, 1, 0)
	f.Set(reset)
	if !f.Now().Equal(reset) {
		t.Fatalf("after Set Now() = %v, want %v", f.Now(), reset)
	}
}

func TestFakeSetReturnsUTC(t *testing.T) {
	zone := time.FixedZone("X", 3600)
	f := clock.NewFake(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))
	at := time.Date(2026, 12, 5, 10, 0, 0, 0, zone)
	f.Set(at)
	if got := f.Now(); got.Location() != time.UTC || !got.Equal(at) {
		t.Fatalf("after Set Now() = %v, want %v in UTC", got, at)
	}
}

func TestFakeConcurrentUse(t *testing.T) {
	f := clock.NewFake(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))
	const goroutines, steps = 8, 100
	var wg sync.WaitGroup
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range steps {
				f.Advance(time.Second)
				_ = f.Now()
			}
		}()
	}
	wg.Wait()
	want := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC).Add(goroutines * steps * time.Second)
	if !f.Now().Equal(want) {
		t.Fatalf("Now() = %v, want %v", f.Now(), want)
	}
}

var _ clock.Clock = (*clock.Fake)(nil)

func TestEndOfDate_IsTheLastMicrosecondOfTheUTCDate(t *testing.T) {
	zone := time.FixedZone("UTC-8", -8*3600)
	for name, in := range map[string]time.Time{
		"midnight": time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC),
		"midday":   time.Date(2026, 12, 5, 10, 30, 15, 0, time.UTC),
		"last":     time.Date(2026, 12, 5, 23, 59, 59, 999_999_000, time.UTC),
		"zoned":    time.Date(2026, 12, 4, 20, 0, 0, 0, zone), // 04:00 UTC on the 5th
	} {
		if got, want := clock.EndOfDate(in), time.Date(2026, 12, 5, 23, 59, 59, 999_999_000, time.UTC); !got.Equal(want) || got.Location() != time.UTC {
			t.Errorf("%s: EndOfDate = %v, want %v", name, got, want)
		}
	}
}
