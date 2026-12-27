package core

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

// Quality/what-x-what
func TestBackgroundOnlyDownloadsAfterQuietTrafficAndLocalRecovery(t *testing.T) {
	// Why: a backup download must not compete with an upload, a call, or a recovering gateway.
	const quiet = "{\"up\":2000,\"down\":3000}\n"
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{"quiet", quiet + quiet, true},
		{"download", quiet + `{"up":0,"down":65536}`, false},
		{"upload", `{"up":100000,"down":0}` + quiet, false},
		{"combined", quiet + `{"up":35000,"down":35000}`, false},
		{"missing", quiet + `{"up":0}`, false}, {"lost", quiet, false}, {"invalid", quiet + `{"up":-3,"down":1}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/traffic" {
					http.NotFound(w, r)
					return
				}
				fmt.Fprint(w, tc.body)
			}))
			defer api.Close()
			s := &Supervisor{state: &utils.State{}, clash: NewClashClient(api.Listener.Addr().String())}
			if got := s.backgroundIdle(context.Background()); got != tc.want {
				t.Fatalf("idle=%t", got)
			}
			if !tc.want {
				return
			}
			s.state.LinkBad = true
			if s.backgroundIdle(context.Background()) {
				t.Fatal("started on a bad link")
			}
			s.lastHealth = utils.HealthLocalLink
			s.state.LinkBad = false
			s.noteHealthLocked()
			if s.backgroundIdle(context.Background()) {
				t.Fatal("started immediately after recovery")
			}
			s.bulkAfter = time.Now().Add(-time.Second)
			if !s.backgroundIdle(context.Background()) {
				t.Fatal("idle link did not recover")
			}
			s.state.LinkGateway = "gateway"
			for range utils.LinkWindow {
				s.state.RecordLink(150, true)
			}
			if s.backgroundIdle(context.Background()) {
				t.Fatal("started with a slow gateway")
			}
		})
	}
}

// Quality/what
func TestBackgroundStandbyBudgetSurvivesFlaps(t *testing.T) {
	// Why: repeated Wi-Fi recoveries must not keep saturating the active HY2 connection.
	now := time.Now()
	b := backgroundBudget{}
	if !b.tcpDue(now, true) {
		t.Fatal("first standby sample blocked")
	}
	b.tcpAt = now
	if b.tcpDue(now.Add(59*time.Minute), true) || !b.tcpDue(now.Add(time.Hour), true) {
		t.Fatal("standby interval")
	}
	if !b.tcpDue(now.Add(time.Minute), false) {
		t.Fatal("active TCP blocked by standby budget")
	}
}
