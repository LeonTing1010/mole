package core

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

func TestUplinkChangeRequiresNewKeepaliveEvidence(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := &Supervisor{state: &utils.State{
		LastProbeVerdict: utils.ProbeAlive, KeepaliveFails: fallbackEnterFails - 1,
		ConsecutiveOK: 4, LastKeepaliveAt: time.Now(),
	}, hasReality: true, probeTimeMs: 100, stopCh: make(chan struct{})}
	for i := 0; i < utils.DialBadEnter; i++ {
		s.state.RecordDial(0, errors.New("old dial"))
	}
	fail := true
	s.tunnelClientOnce.Do(func() {
		s.tunnelHTTP = &http.Client{Transport: probeRoundTrip(func(r *http.Request) (*http.Response, error) {
			if fail {
				return nil, errors.New("new path failed once")
			}
			status, body := 200, "payload"
			if r.URL.Host == "www.gstatic.com" {
				status, body = 204, ""
			}
			return &http.Response{StatusCode: status, Header: make(http.Header),
				Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
	})
	s.invalidateLocalLink()
	if s.state.Health() != utils.HealthChecking || s.state.KeepaliveFails != 0 || len(s.state.DialSamples) != 0 {
		t.Fatal("retired evidence survived uplink transition")
	}
	// Only one new failure, not the previous path's six-failure trigger.
	s.keepaliveOnce()
	if s.state.Health() != utils.HealthChecking || s.state.KeepaliveFails != 1 || s.onFallback() {
		t.Fatal("first new failure used retired evidence")
	}
	// Replace the client only after the previous call; its losing race may
	// still be unwinding, so do not mutate its captured response policy.
	s.tunnelHTTP = &http.Client{Transport: probeRoundTrip(func(r *http.Request) (*http.Response, error) {
		status, body := 200, "payload"
		if r.URL.Host == "www.gstatic.com" {
			status, body = 204, ""
		}
		return &http.Response{StatusCode: status, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	s.keepaliveOnce()
	if s.state.PathRechecking || s.state.Health() != utils.HealthOK || s.state.KeepaliveFails != 0 {
		t.Fatal("fresh delivery did not establish current health")
	}
}
