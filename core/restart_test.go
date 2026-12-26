package core

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

func TestRestartRestoresPinBeforePromptingKeepalive(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := utils.WriteCeiling(20); err != nil {
		t.Fatal(err)
	}
	clash, selected := networkFixSelector(t, BandwidthRungTag(100))
	s := NewSupervisor("", "fixture", SupervisorOpts{Schedule: BandwidthSchedule{OffDown: 100, OffUp: 20}})
	s.clash = clash
	s.schedulerPoke = make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { s.runBandwidthScheduler(ctx) })
	defer func() { cancel(); wg.Wait() }()
	deadline := time.Now().Add(2 * time.Second)
	for s.snapshot().BandwidthDownMbps != 20 {
		if time.Now().After(deadline) {
			t.Fatal("initial pin missing")
		}
		time.Sleep(time.Millisecond)
	}

	// A new engine loads its configured default, losing the live pin.
	selected.Store(BandwidthRungTag(100))
	s.invalidateLocalLink()
	s.afterEngineRestart()
	select {
	case <-s.linkPoke:
		if selected.Load() != BandwidthRungTag(20) || !s.snapshot().PathRechecking {
			t.Fatal("restart did not restore the pin or invented delivery evidence")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("restart left reconciliation until the next minute tick")
	}
}

func TestInternalStopCancelsContextOnlyWatchers(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	clash, _ := networkFixSelector(t, RealityLegTag)
	s := NewSupervisor("", "fixture", SupervisorOpts{
		OnRulesChanged: func() (int, error) { return 0, nil },
		DirectDomains:  func() utils.DirectDomainSet { return utils.DirectDomainSet{} },
	})
	s.clash = clash
	var stops sync.WaitGroup
	for range 4 {
		stops.Go(s.Stop)
	}
	stops.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s.runWorkers(ctx, false)
	if ctx.Err() != nil {
		t.Fatal("workers waited for an external cancellation")
	}
}

func TestRestartWithoutSchedulerCoalescesPokes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := NewSupervisor("", "fixture", SupervisorOpts{})
	s.afterEngineRestart()
	s.afterEngineRestart()
	if len(s.linkPoke) != 1 {
		t.Fatal("no immediate keepalive on single-leg restart")
	}
}
