package core

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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
