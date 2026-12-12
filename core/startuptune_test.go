package core

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestStartupTuneRequiresRepeatableDownloadImprovement(t *testing.T) {
	// Why: one fast burst or an incomplete transfer cannot justify moving
	// real traffic. A mathematically eliminated candidate cannot win later.
	for _, test := range []struct {
		name  string
		rates []float64
		order []int
		want  int
	}{
		{"repeatable gain", []float64{100, 130, 108, 132, 101}, []int{600, 300, 200, 300, 600}, 300},
		{"one fast burst", []float64{100, 180, 108, 104, 101}, []int{600, 300, 200, 300, 600}, 600},
		{"failed candidate", []float64{100, 180, 108, 0}, []int{600, 300, 200, 300}, 600},
		{"failed baseline", []float64{0}, []int{600}, 600},
		{"no qualifying candidate", []float64{100, 120, 119}, []int{600, 300, 200}, 600},
		{"both qualify", []float64{100, 130, 150, 155, 135, 100}, []int{600, 300, 200, 200, 300, 600}, 200},
		{"failed second baseline", []float64{100, 130, 108, 132, 0}, []int{600, 300, 200, 300, 600}, 600},
		{"tie preserves order", []float64{100, 140, 140, 140, 140, 100}, []int{600, 300, 200, 200, 300, 600}, 300},
	} {
		t.Run(test.name, func(t *testing.T) {
			var order []int
			got := measureStartupCeiling(context.Background(), []int{600, 300, 200}, func(_ context.Context, rung int) (float64, error) {
				if len(order) >= len(test.rates) {
					t.Fatal("unexpected extra download")
				}
				rate := test.rates[len(order)]
				order = append(order, rung)
				if rate == 0 {
					return 0, errors.New("incomplete transfer")
				}
				return rate, nil
			})
			if got != test.want || !slices.Equal(order, test.order) {
				t.Fatalf("selected %d with order %v, want %d order %v", got, order, test.want, test.order)
			}
		})
	}
}

func TestStartupTuneCancellationKeepsSavedRung(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := measureStartupCeiling(ctx, []int{600, 300}, func(_ context.Context, rung int) (float64, error) {
		if rung != 600 {
			t.Fatal("probed a candidate after cancellation")
		}
		cancel()
		return 100, nil
	})
	if got != 600 {
		t.Fatalf("selected %d after cancellation", got)
	}
}

func TestStartupTuneRestoresOnlyAvailableRungs(t *testing.T) {
	schedule := BandwidthSchedule{OffDown: 150, PeakDown: 600}
	now := time.Now()
	_, _, clock := schedule.Profile(now)
	for _, test := range []struct{ seed, cached, want int }{
		{600, 300, 300},
		{600, 999, 600},
		{999, 0, clock},
	} {
		if got := schedule.StartupTuneBaseline(test.seed, test.cached, now); got != test.want {
			t.Fatalf("seed %d, cached %d: got %d, want %d", test.seed, test.cached, got, test.want)
		}
	}
	if got := startupTuneCandidates(schedule.Rungs(), 600); !slices.Equal(got, []int{600, 300, 200}) {
		t.Fatalf("top rung comparison got %v", got)
	}
}
