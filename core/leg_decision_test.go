package core

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

func TestLegRecoveryDoesNotUseObsoleteUplink(t *testing.T) {
	for _, routine := range []bool{true, false} {
		for _, probeError := range []error{nil, errors.New("old path failed")} {
			t.Run(fmtLegRecoveryCase(routine, probeError), func(t *testing.T) {
				t.Setenv("HOME", t.TempDir())
				clash, selected := networkFixSelector(t, "proxy-bw-400")
				s := &Supervisor{hasReality: true, clash: clash, state: &utils.State{}, stopCh: make(chan struct{})}
				s.fallback.enter(time.Now().Add(-2 * fallbackMinDwell))
				since := s.fallback.since
				calls := 0
				s.legProbeFn = func(int, int) (time.Duration, error) {
					calls++
					s.invalidateLocalLink()
					return 50 * time.Millisecond, probeError
				}
				if routine {
					s.tryReturnToPrimary()
				} else {
					s.recoverPrimary(s.probeGeneration.Load())
				}
				if calls != 1 || !s.onFallback() || selected.Load() != "proxy-bw-400" || !s.fallback.since.Equal(since) {
					t.Fatalf("obsolete recovery: calls=%d selected=%v fallback=%v", calls, selected.Load(), s.onFallback())
				}
			})
		}
	}
}

func fmtLegRecoveryCase(routine bool, probeError error) string {
	name := "rescue"
	if routine {
		name = "routine"
	}
	if probeError != nil {
		return name + "/failed"
	}
	return name + "/success"
}

func TestPairedComparisonStopsWhenUplinkChanges(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	clash, selected := networkFixSelector(t, RealityLegTag)
	s := &Supervisor{hasReality: true, clash: clash, state: &utils.State{}, stopCh: make(chan struct{}),
		schedule: BandwidthSchedule{OffDown: 400}}
	calls := 0
	s.legProbeFn = func(port, _ int) (time.Duration, error) {
		calls++
		s.invalidateLocalLink()
		return 5 * time.Second, errors.New("old primary failed")
	}
	s.considerLegFailover(s.probeGeneration.Load())
	if calls != 1 || s.onFallback() || selected.Load() != RealityLegTag {
		t.Fatalf("obsolete comparison: calls=%d fallback=%v selected=%v", calls, s.onFallback(), selected.Load())
	}
}

func TestFallbackPrewarmCannotCommitRetiredDecision(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var writes atomic.Int32
	s := &Supervisor{hasReality: true, state: &utils.State{}, stopCh: make(chan struct{}),
		schedule: BandwidthSchedule{OffDown: 400}, probeTimeMs: 100}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			writes.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		s.invalidateLocalLink()
		_, _ = io.WriteString(w, `{"delay":50}`)
	}))
	defer api.Close()
	s.clash = NewClashClient(api.Listener.Addr().String())
	s.enterFallback(s.probeGeneration.Load(), "old path failed")
	if writes.Load() != 0 || s.onFallback() {
		t.Fatal("retired pre-warm committed a fallback")
	}
}

func TestStaleTriggerCannotWriteSelector(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	clash, selected := networkFixSelector(t, RealityLegTag)
	s := &Supervisor{hasReality: true, clash: clash, state: &utils.State{}, stopCh: make(chan struct{}),
		schedule: BandwidthSchedule{OffDown: 400}}
	generation := s.probeGeneration.Load()
	s.invalidateLocalLink()
	s.enterFallback(generation, "old keepalive")
	if s.onFallback() || selected.Load() != RealityLegTag {
		t.Fatal("retired trigger moved the selector")
	}
}

func TestSuccessfulAutomaticWriteWithLostACKUsesReadback(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var selected atomic.Value
	selected.Store("proxy-bw-400")
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"now":"`+selected.Load().(string)+`"}`)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		selected.Store(RealityLegTag)
		<-r.Context().Done()
	}))
	defer api.Close()
	s := &Supervisor{hasReality: true, clash: NewClashClient(api.Listener.Addr().String()), state: &utils.State{}}
	s.fallback.enter(time.Now())
	s.handoffToPrimary(s.probeGeneration.Load(), "confirmed recovery")
	if s.onFallback() {
		t.Fatal("selector was already on REALITY, but supervisor retained fallback")
	}
}

func TestIdleUplinkInvalidationDoesNotWaitForSelectorPUT(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	started, release := make(chan struct{}), make(chan struct{})
	var selected atomic.Value
	selected.Store("proxy-bw-400")
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			var body struct{ Name string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			select {
			case <-started:
			default:
				close(started)
			}
			<-release
			selected.Store(body.Name)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer api.Close()
	s := &Supervisor{hasReality: true, clash: NewClashClient(api.Listener.Addr().String()), state: &utils.State{},
		schedule: BandwidthSchedule{OffDown: 400}}
	s.fallback.enter(time.Now())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handoffToPrimary(s.probeGeneration.Load(), "recovering")
	}()
	<-started
	invalidated := make(chan struct{})
	go func() {
		defer close(invalidated)
		s.invalidateLocalLink()
	}()
	select {
	case <-invalidated:
	case <-time.After(350 * time.Millisecond):
		t.Error("uplink evidence retirement waited behind the slow PUT")
	}
	close(release)
	<-done
	<-invalidated
	if !s.onFallback() || selected.Load() != "proxy-bw-400" {
		t.Error("handoff based on a retired uplink committed")
	}
}

func TestManualPinWinsWhenAnAutomaticPUTFinishesLate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := os.MkdirAll(utils.MoleDir(), 0700); err != nil {
		t.Fatal(err)
	}
	var selected atomic.Value
	var writes atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Name string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if writes.Add(1) == 1 {
			if err := utils.WriteLeg(utils.LegHy2); err != nil {
				t.Error(err)
			}
		}
		selected.Store(body.Name)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer api.Close()
	s := &Supervisor{hasReality: true, clash: NewClashClient(api.Listener.Addr().String()), state: &utils.State{},
		schedule: BandwidthSchedule{OffDown: 400}}
	s.fallback.enter(time.Now())
	s.handoffToPrimary(s.probeGeneration.Load(), "late automatic recovery")
	if !s.onFallback() || selected.Load() != "proxy-bw-400" || writes.Load() != 2 {
		t.Fatalf("manual pin did not win: selector=%v fallback=%v writes=%d", selected.Load(), s.onFallback(), writes.Load())
	}
}
