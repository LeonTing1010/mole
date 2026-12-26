package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"time"

	"github.com/LeonTing1010/mole/core"
	"github.com/LeonTing1010/mole/utils"
	"github.com/spf13/cobra"
)

var gainCandidates = []int{10, 15, 20, 25, 30}

const (
	gainSweepStreams  = 8
	gainABClearWinner = 0.15
	gainABTieNoise    = 0.08
	gainABRounds      = 3
)

type gainResult struct {
	best           int
	mbps, verified float64
	sweep, medians map[int]float64
}

// Use the same payload for the sweep, interleaved comparisons and final
// verification. Six seconds at the initial rate leaves room for losses
// within the 20 s bulk timeout. Fast links keep the original 64 MiB cap.
func gainStreamBytes(rate int) int {
	return min(8<<20, rate*125000*6/gainSweepStreams)
}

func initialGain(ctx context.Context, url string, startup bool) (core.BrutalResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		state, err := core.KeeperGain(ctx, url, 0)
		if err == nil || !startup {
			return state, err
		}
		select {
		case <-ctx.Done():
			return state, fmt.Errorf("waiting for keeper: %w", ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// A missing bulk sample is tolerable. Losing control of the rate or gain
// invalidates the comparison, including any previous successful samples.
func tuneGain(ctx context.Context, url string, srv *Server, startup bool) (out gainResult, err error) {
	lock, err := core.TryRealityTune()
	if err != nil {
		return out, fmt.Errorf("cannot reserve the REALITY measurement path: %w", err)
	}
	defer lock.Close()
	initial, err := initialGain(ctx, url, startup)
	if err != nil {
		return out, fmt.Errorf("keeper not ready: %w", err)
	}
	defer func() {
		if err != nil {
			// The user may have interrupted the test. Give the restore its
			// own bounded request even when the sweep context is cancelled.
			if _, restoreErr := core.KeeperGain(context.WithoutCancel(ctx), url, initial.Gain); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("restore gain %d: %w", initial.Gain, restoreErr))
			}
		}
	}()
	bytes := gainStreamBytes(initial.Rate)
	sample := func(g int, download bool) (float64, error) {
		state, err := core.KeeperGain(ctx, url, g)
		if err != nil {
			return 0, err
		}
		if state.Rate != initial.Rate {
			return 0, fmt.Errorf("pacing changed from %d to %d Mbps", initial.Rate, state.Rate)
		}
		if !download {
			return 0, nil
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
		speed, bulkErr := core.BulkConcurrentContext(ctx, url, gainSweepStreams, bytes)
		state, err = core.KeeperGain(ctx, url, 0)
		if err != nil {
			return 0, err
		}
		if state.Rate != initial.Rate || state.Gain != g {
			return 0, fmt.Errorf("pacing changed during gain %d sample", g)
		}
		if bulkErr != nil {
			return 0, nil
		}
		return speed, nil
	}

	out, err = compareGains(func(g int) (float64, error) { return sample(g, true) })
	if err != nil {
		return out, err
	}
	// Only persist an acknowledged winner. The manual command includes
	// one more full verification sample, as before.
	out.verified, err = sample(out.best, !startup)
	if err != nil {
		return out, err
	}
	if !startup && out.verified == 0 {
		return out, fmt.Errorf("final gain sample failed")
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if err := changeServer(srv.InstanceID, srv.Name, func(s *Server) { s.BrutalGain = out.best }); err != nil {
		return out, fmt.Errorf("save gain: %w", err)
	}
	return out, nil
}

// Interleave the finalists when a single measurement could reverse the
// outcome. Keep the initial order on ties so lower gains win consistently.
func compareGains(sample func(int) (float64, error)) (gainResult, error) {
	var out gainResult
	out.sweep = make(map[int]float64)
	var measured []int
	for _, g := range gainCandidates {
		speed, err := sample(g)
		if err != nil {
			return out, err
		}
		if speed > 0 {
			out.sweep[g] = speed
			measured = append(measured, g)
		}
	}
	if len(measured) == 0 {
		return out, fmt.Errorf("no complete gain sample")
	}
	sort.SliceStable(measured, func(i, j int) bool { return out.sweep[measured[i]] > out.sweep[measured[j]] })
	out.best = measured[0]
	out.mbps = out.sweep[out.best]
	if len(measured) > 1 && out.mbps-out.sweep[measured[1]] < out.mbps*gainABClearWinner {
		a, b := measured[0], measured[1]
		samples := map[int][]float64{}
		for range gainABRounds {
			for _, g := range measured[:2] {
				speed, err := sample(g)
				if err != nil {
					return out, err
				}
				if speed > 0 {
					samples[g] = append(samples[g], speed)
				}
			}
		}
		if len(samples[a]) > 0 && len(samples[b]) > 0 {
			out.medians = map[int]float64{a: medianFloat64(samples[a]), b: medianFloat64(samples[b])}
			out.best = pickByMedian(a, b, out.medians[a], out.medians[b])
			out.mbps = out.medians[out.best]
		}
	}

	return out, nil
}

// pickByMedian chooses between two gains by their A/B medians. A lead below
// gainABTieNoise is treated as indistinguishable, in which case the smaller
// gain wins: a smaller cwnd is the conservative choice on lossy/congested
// paths, where an over-large window turns surplus queueing into drops.
func pickByMedian(a, b int, medA, medB float64) int {
	switch {
	case medA > medB && medA-medB >= medA*gainABTieNoise:
		return a
	case medB > medA && medB-medA >= medB*gainABTieNoise:
		return b
	}
	if a < b {
		return a
	}
	return b
}

func medianFloat64(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	cp := make([]float64, len(xs))
	copy(cp, xs)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return (cp[mid-1] + cp[mid]) / 2
}

func runGainTune(_ *cobra.Command, args []string) error {
	var srv *Server
	var err error
	if len(args) > 0 {
		servers, err2 := loadServers()
		if err2 != nil {
			return err2
		}
		if idx := indexByName(servers, args[0]); idx >= 0 {
			srv = &servers[idx]
		} else {
			return fmt.Errorf("no server named %q", args[0])
		}
	} else {
		srv, err = ActiveServer()
		if err != nil {
			return err
		}
	}

	st, stateErr := utils.ReadState()
	if stateErr != nil || st.PID <= 0 || !utils.IsRunning(st.PID) || st.Server != srv.Name {
		return fmt.Errorf("gain-tune: requested node %q must match the running daemon; use it and run mole up first", srv.Name)
	}
	if !srv.hasStandbyLeg() {
		return fmt.Errorf("gain-tune requires a dual-transport node with a REALITY keeper forwarder")
	}
	keeperURL := fmt.Sprintf("http://127.0.0.1:%d", core.BrutalKeeperPort)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	fmt.Printf("📊 Scanning Brutal cwnd_gain on %s (%s)...\n", srv.Name, srv.IP)
	result, err := tuneGain(ctx, keeperURL, srv, false)
	if err != nil {
		return err
	}
	fmt.Println("   gain   Mbps")
	for _, g := range gainCandidates {
		if speed, ok := result.sweep[g]; ok {
			fmt.Printf("   %2d     %6.1f Mbps\n", g, speed)
		} else {
			fmt.Printf("   %2d     — (failed)\n", g)
		}
	}
	if len(result.medians) > 0 {
		fmt.Printf("Alternating A/B medians (%d rounds each)\n", gainABRounds)
		for _, g := range gainCandidates {
			if speed, ok := result.medians[g]; ok {
				fmt.Printf("   %2d     %6.1f Mbps\n", g, speed)
			}
		}
	}
	fmt.Printf("✅ Selected gain=%d at %.1f Mbps, verified live at %.1f Mbps\n", result.best, result.mbps, result.verified)
	fmt.Printf("📝 Written brutal_gain=%d to %s\n", result.best, utils.ServersPath())
	return nil
}
