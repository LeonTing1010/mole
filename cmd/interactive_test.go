package cmd

import (
	"encoding/json"
	"github.com/LeonTing1010/mole/config"
	"github.com/LeonTing1010/mole/core"
	"github.com/LeonTing1010/mole/utils"
	"os"
	"path/filepath"
	"testing"
)

// Why: The switch must work on the installed engine, including its cache,
// and leave legacy, pinned and standby-only setups alone. (Safety / startup, P0)
func TestInteractiveStartup(t *testing.T) {
	hasEngine := testStartupHome(t)
	srv := testDualNode()
	srv.DownMbps = 150
	srv.UpMbps = 20
	srv.PeakDownMbps = 600
	srv.PeakUpMbps = 80
	if err := utils.WriteLeg(utils.LegAdaptive); err != nil {
		t.Fatal(err)
	}
	if err := utils.WriteCeilingSetting(utils.CeilingSetting{Down: 200, Tune: true}); err != nil {
		t.Fatal(err)
	}
	paths := startupPaths{hy2: nodeEndpoint{uri: srv.URI()}, reality: nodeEndpoint{uri: srv.StandbyURI()}}
	if paths.interactiveTag(srv.Schedule()) != "" {
		t.Fatal("must be opt in")
	}
	if err := runInteractive(nil, []string{"on"}); err != nil {
		t.Fatal(err)
	}
	paths.webTag = paths.interactiveTag(srv.Schedule())
	if paths.webTag == "" || paths.webTag == paths.interactiveTag(srv.Schedule()) {
		t.Fatal("must start with a fresh tag")
	}
	path := filepath.Join(utils.MoleDir(), "test.json")
	check := func(string) error { return nil }
	if hasEngine {
		check = core.PreflightEngine
		t.Log("using native sing-box check")
	}
	if err := saveStartupConfig(paths, path, check); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg config.SingboxConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	tags := map[string]bool{}
	for _, o := range cfg.Outbounds {
		tags[o.Tag] = true
	}
	for _, tag := range []string{paths.webTag, core.WebSelector, "proxy-bw-200-u26", "proxy-bw-200-u13", core.StartupTuneSelector} {
		if !tags[tag] {
			t.Fatal(tag)
		}
	}
	if err := utils.WriteCeiling(200); err != nil {
		t.Fatal(err)
	}
	if paths.interactiveTag(srv.Schedule()) != "" {
		t.Fatal("manual pin must win")
	}
	if err := runInteractive(nil, []string{"off"}); err != nil || utils.InteractiveEnabled() {
		t.Fatal("off", err)
	}
}
