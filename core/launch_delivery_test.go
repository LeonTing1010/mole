package core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Why: both checks need the same cold HY2 session. Starting the second
// only after the first response pays another round trip before readiness.
func TestLaunchDeliveryOverlapsAndRequiresBoth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const keeper, exit = 330 * time.Millisecond, 465 * time.Millisecond
		var finished atomic.Int32
		probe := func(d time.Duration) func(context.Context) (time.Duration, error) {
			return func(ctx context.Context) (time.Duration, error) {
				select {
				case <-ctx.Done():
					return 0, ctx.Err()
				case <-time.After(d):
					finished.Add(1)
					return d, nil
				}
			}
		}
		start := time.Now()
		delay, err := checkLaunchDelivery(t.Context(), nil, probe(keeper), probe(exit))
		if err != nil || delay != exit || finished.Load() != 2 || time.Since(start) != exit {
			t.Fatalf("both checks required, delay=%v elapsed=%v completed=%d err=%v", delay, time.Since(start), finished.Load(), err)
		}
	})
}

// Why: keep the real error and join the in-flight sibling before changing
// selectors. A local success alone must never qualify a dead public exit.
func TestLaunchDeliveryFailsClosed(t *testing.T) {
	for _, tc := range []string{"keeper", "exit", "stop", "cancel", "success after cancel"} {
		t.Run(tc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				stop := make(chan struct{})
				problem := errors.New("delivery failed")
				want := problem
				if tc == "cancel" || tc == "success after cancel" {
					want = context.Canceled
				}
				if tc == "stop" {
					want = errObsoleteLegDecision
				}
				var entered, finished atomic.Int32
				both := make(chan struct{})
				check := func(kind string) func(context.Context) (time.Duration, error) {
					return func(ctx context.Context) (time.Duration, error) {
						defer finished.Add(1)
						if entered.Add(1) == 2 {
							close(both)
						}
						select {
						case <-both:
						case <-time.After(time.Second):
							return 0, errors.New("sibling not started")
						}
						if kind == tc {
							return time.Millisecond, problem
						}
						if kind == "keeper" {
							switch tc {
							case "cancel", "success after cancel":
								cancel()
							case "stop":
								close(stop)
							}
						}
						select {
						case <-ctx.Done():
							if tc == "success after cancel" {
								return time.Millisecond, nil
							}
							return 0, ctx.Err()
						case <-time.After(time.Second):
							return 0, errors.New("sibling not canceled")
						}
					}
				}
				_, err := checkLaunchDelivery(ctx, stop, check("keeper"), check("exit"))
				if !errors.Is(err, want) || finished.Load() != 2 {
					t.Fatalf("err %v want %v, finished %d", err, want, finished.Load())
				}
			})
		})
	}
}

func TestLaunchDeliveryAlreadyObsolete(t *testing.T) {
	for _, stopped := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		stop := make(chan struct{})
		if stopped {
			close(stop)
		} else {
			cancel()
		}
		fail := func(context.Context) (time.Duration, error) { t.Error("started obsolete check"); return 0, nil }
		_, err := checkLaunchDelivery(ctx, stop, fail, fail)
		cancel()
		if err == nil {
			t.Fatal("obsolete launch qualified")
		}
	}
}

// Why: older keepers only offer /health. Both requests must honor the
// caller's lifetime when a failed exit check cancels the launch.
func TestLaunchKeeperContextAndLegacyHealth(t *testing.T) {
	for _, reject := range []bool{true, false} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.URL.Path == "/reachable" {
				http.NotFound(w, r)
				return
			}
			if r.URL.Path != "/health" {
				t.Error("unexpected request", r.URL.Path)
			}
			if reject {
				http.Error(w, "unavailable", 503)
				return
			}
			fmt.Fprint(w, "rate=200\ngain=15\napplied=1\npeers=1\n")
		}))
		port := srv.Listener.Addr().(*net.TCPAddr).Port
		_, err := legProbeContext(t.Context(), port, 1000)
		if reject != (err != nil) || calls.Load() != 2 {
			t.Errorf("fallback failed for %d, reject=%t, err=%v count=%d", port, reject, err, calls.Load())
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := legProbeContext(ctx, port, 1000); !errors.Is(err, context.Canceled) || calls.Load() != 2 {
			t.Errorf("canceled keeper: %v", err)
		}
		if _, err := legEgressProbeContext(ctx, LegGatePort, 1000); !errors.Is(err, context.Canceled) {
			t.Errorf("canceled egress: %v", err)
		}
		srv.Close()
	}
}
