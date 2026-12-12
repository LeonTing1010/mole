package core

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

func TestPendingProbeCannotPublishAfterUplinkChange(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, `{"delay":37}`)
	}))
	defer server.Close()

	s := &Supervisor{state: &utils.State{}, clash: NewClashClient(server.Listener.Addr().String()), probeTimeMs: 1000}
	done := make(chan struct{})
	go func() {
		s.probeOnce()
		close(done)
	}()
	select {
	case <-started:
		s.invalidateLocalLink()
		close(release)
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("probe never reached the loopback server")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("probe did not finish")
	}
	if !s.state.LastProbeAt.IsZero() || s.state.ConsecutiveOK != 0 {
		t.Fatalf("old path published a probe on the new link: verdict=%q, successful=%d",
			s.state.LastProbeVerdict, s.state.ConsecutiveOK)
	}
}
