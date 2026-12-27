package cmd

import (
	"os"
	"strings"
	"testing"

	"github.com/LeonTing1010/mole/core"
	"github.com/LeonTing1010/mole/utils"
)

// Quality/what-x-what
func TestAdaptiveCeilingDistinguishesInstalledFromRunning(t *testing.T) {
	// Why: an upgraded CLI cannot promise a running older supervisor is already tuning.
	t.Setenv("HOME", t.TempDir())
	if err := utils.WriteLeg(utils.LegAdaptive); err != nil {
		t.Fatal(err)
	}
	if err := utils.WriteCeilingSetting(utils.CeilingSetting{Down: 80, Tune: true}); err != nil {
		t.Fatal(err)
	}
	if err := utils.WritePID(); err != nil {
		t.Fatal(err)
	}
	srv := &Server{Name: "node"}
	sched := core.BandwidthSchedule{OffDown: 150, OffUp: 100}
	st := &utils.State{PID: os.Getpid(), Server: srv.Name, AdaptiveLeg: true, BandwidthDownMbps: 65}
	for _, profile := range []string{"adaptive-hy2/pinned", "adaptive-hy2/tuned", "reality/tuned"} {
		st.BandwidthProfile = profile
		if err := utils.WriteState(st); err != nil {
			t.Fatal(err)
		}
		out := captureStdout(t, func() { printCeiling(srv, sched, sched.Rungs()) })
		if !strings.Contains(out, "limit 80 Mbps") || strings.Contains(out, "next mole up") != (profile == "adaptive-hy2/pinned") || strings.Contains(out, "selected 65 Mbps") != (profile == "adaptive-hy2/tuned") {
			t.Fatal(out)
		}
	}
}
