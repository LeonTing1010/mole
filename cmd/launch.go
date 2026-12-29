package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/LeonTing1010/mole/config"
	"github.com/LeonTing1010/mole/core"
	"github.com/LeonTing1010/mole/utils"
)

func (p startupPaths) launchKey(instance, network string, limit int) string {
	if network == "" || p.hy2.uri == "" || p.reality.uri == "" {
		return ""
	}
	// URIs already include the concrete address family, credentials, pin
	// and schedule. Never log the input or persist network identifiers.
	// v1 could cache a minimum rung chosen from only two serial pilots.
	keyVersion := "native-up-v2"
	if p.masque != nil {
		keyVersion += "/" + core.MasqueRelease
	}
	data, _ := json.Marshal([]any{keyVersion, instance, network, p.hy2.uri, p.reality.uri, limit, p.webTag != ""})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func pickLaunch(ctx context.Context, s core.BandwidthSchedule, limit int, web bool, key string, prev utils.StartupProfile, warm func(int, bool) time.Duration, trial func(int, bool) core.LaunchSample) *core.Launch {
	p := &core.Launch{HY2: true, Limit: limit, Down: s.SafeStart(limit), Source: "conservative"}
	if ctx.Err() != nil {
		return p
	}
	if s.ReuseLaunch(prev, key, limit, web, warm) && ctx.Err() == nil {
		p.Down, p.Split, p.Source, p.Measured = prev.Down, prev.Split, "cached", prev.Measured
		return p
	}
	var last core.LaunchSample
	down, split, ok := core.CalibrateLaunch(s, limit, web, func(down int, split bool) core.LaunchSample {
		if ctx.Err() != nil {
			return core.LaunchSample{}
		}
		last = trial(down, split)
		return last
	})
	if ctx.Err() != nil {
		return p
	}
	p.Down, p.Split = down, split
	if ok {
		p.Source, p.Measured = "measured", time.Now()
		if key != "" {
			p.Proof = utils.StartupProfile{Key: key, Measured: p.Measured, Down: down, Split: split, Idle: last.Idle, Loaded: last.Loaded, Web: last.Web, Delivery: last.Delivery, Goodput: last.Goodput, WebWins: last.WebWins}
		}
	}
	return p
}

func (paths startupPaths) launchOutbounds() (*config.OutboundConfig, *config.OutboundConfig, error) {
	h, err := config.ParseOutbound(paths.hy2.uri)
	if err != nil || h.Type != "hysteria2" || h.TLS == nil || h.TLS.Insecure || len(h.TLS.Certificate) == 0 {
		return nil, nil, fmt.Errorf("adaptive startup requires pinned HY2")
	}
	r, err := config.ParseOutbound(paths.reality.uri)
	if err != nil || r.Type != "vless" || r.TLS == nil || r.TLS.Reality == nil {
		return nil, nil, fmt.Errorf("adaptive startup requires REALITY")
	}
	return h, r, nil
}

// The temporary engine has no TUN, DNS, control socket or persisted state.
// It can only dial fixed synthetic endpoints through authenticated transports.
func newLaunchProbe(ctx context.Context, srv Server, paths startupPaths, limit int) (*protocolProbe, error) {
	h, r, err := paths.launchOutbounds()
	if err != nil {
		return nil, err
	}
	r.Tag, r.Multiplex = core.RealityRateLegTag, nil
	targets := []probeTarget{{group: r.Tag, endpoint: paths.reality, out: *r, keeper: true, egress: true}}
	add := func(tag string, down int, egress bool) {
		out := *h
		out.DownMbps, out.UpMbps, out.Tag = down, 0, tag
		targets = append(targets, probeTarget{group: tag, endpoint: paths.hy2, out: out, keeper: true, egress: egress})
	}
	for _, d := range srv.Schedule().Rungs() {
		if d <= limit {
			add(core.NativeMember(d, false), d, d == limit)
		}
	}
	if paths.webTag != "" && limit >= 4*core.WebDown {
		add(core.NativeMember(limit, true), limit-core.WebDown, false)
		add(paths.webTag, core.WebDown, false)
	}
	var bin string
	if paths.masque != nil {
		bin, err = core.QualifiedMasqueEngine()
	} else {
		bin, err = core.QualifiedEngine(ctx)
	}
	if err != nil {
		return nil, err
	}
	return newProbeEngine(ctx, srv, bin, targets)
}

func (p startupPaths) launchLimit(s core.BandwidthSchedule) int {
	setting := utils.ReadCeilingSetting()
	if p.hy2.uri != "" && p.reality.uri != "" && setting.Tune && utils.ReadLegMode() == utils.LegAdaptive && len(s.Rungs()) >= 2 && s.HasRung(setting.Down) {
		return setting.Down
	}
	return 0
}

func preferLaunchHY2(h, r time.Duration) bool {
	return h > 0 && (r <= 0 || h <= time.Duration(utils.DialSlowMs)*time.Millisecond && 2*h <= 3*r)
}

// Compare independent TLS exits, never UDP reachability against a TCP
// handshake. A healthy HY2 response that finishes first needs no grace
// period for a slower or unreachable standby.
func (p *protocolProbe) launchHY2(parent context.Context, limit int) bool {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	check := func(tag string) time.Duration {
		d, err := core.StartupEgress(ctx, p.paths[tag][0].egress)
		if err != nil {
			return 0
		}
		return d
	}
	tcp := make(chan time.Duration, 1)
	go func() { tcp <- check(core.RealityRateLegTag) }()
	h := check(core.NativeMember(limit, false))
	if h > 0 && h <= time.Duration(utils.DialSlowMs)*time.Millisecond {
		select {
		case r := <-tcp:
			return preferLaunchHY2(h, r)
		default:
			return true
		}
	}
	return preferLaunchHY2(h, <-tcp)
}

func (p *protocolProbe) keeper(tag string) string {
	return fmt.Sprintf("http://127.0.0.1:%d", p.paths[tag][0].tuningPort)
}

func (paths startupPaths) prepareLaunch(parent context.Context, srv Server, network string, limit int) *core.Launch {
	sched := srv.Schedule()
	// An explicit first rung needs neither an isolated engine nor a
	// throughput estimate. activateLaunch still checks the production exit.
	if rate := sched.RequestedStart(limit); rate > 0 {
		return &core.Launch{Limit: limit, Down: rate, RequestedDown: rate, HY2: true, Source: "requested"}
	}
	plan := &core.Launch{Limit: limit, Down: sched.SafeStart(limit), Source: "standby"}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	probe, err := newLaunchProbe(ctx, srv, paths, limit)
	if err != nil {
		// Diagnostics can include credentials from a rejected configuration.
		log.Print("startup: isolated probe unavailable, retaining TCP default")
		return plan
	}
	defer probe.Close()
	if !probe.launchHY2(ctx, limit) {
		return plan
	}
	plan.HY2, plan.Source = true, "conservative"
	lock, err := core.TryRealityTune()
	if err != nil {
		return plan
	}
	defer lock.Close()
	key := paths.launchKey(srv.InstanceID, network, limit)
	warm := func(down int, split bool) time.Duration {
		return core.WarmLaunchRTT(ctx, probe.keeper(core.NativeMember(down, split)))
	}
	trial := func(down int, split bool) core.LaunchSample {
		web := ""
		rate := down
		if paths.webTag != "" && down == limit && limit >= 4*core.WebDown {
			web = probe.keeper(paths.webTag)
		}
		if split {
			rate -= core.WebDown
		}
		m := core.MeasureLaunch(ctx, probe.keeper(core.NativeMember(down, split)), web, rate)
		log.Printf("startup: HY2 down=%d split=%t pilot=%.1f parallel=%.1f delivery=%.1f goodput=%.1f Mbps idle=%d loaded=%d web=%d ms", down, split, m.Pilot, m.Parallel, m.Delivery, m.Goodput, m.Idle.Milliseconds(), m.Loaded.Milliseconds(), m.Web.Milliseconds())
		return m
	}
	plan = pickLaunch(ctx, sched, limit, paths.webTag != "", key, utils.ReadStartupProfile(), warm, trial)
	if network != "" && core.StartupNetworkKey(ctx) != network {
		log.Print("startup: link changed during measurement, discarding selection")
		return &core.Launch{Limit: limit, Down: sched.SafeStart(limit), Source: "changed-link"}
	}
	log.Printf("startup: HY2 %s limit=%d selected=%d Mbps upload=native split=%t", plan.Source, limit, plan.Down, plan.Split)
	return plan
}

func restartLaunch(prev *core.Launch, limit int, changed, web bool, oldNetwork, network string, measure func() *core.Launch) *core.Launch {
	if limit == 0 {
		return nil
	}
	if prev == nil || changed || limit != prev.Limit || oldNetwork != network {
		return measure()
	}
	next := *prev
	next.Proof = utils.StartupProfile{}
	if next.RequestedDown > 0 {
		// Keep the live transport (including a failover) on a process
		// restart. The rate is independent of network identification.
		return &next
	}
	if network == "" {
		// Keep the live recovery state without reusing a high rate or
		// turning a crash loop into repeated downloads.
		next.Down, next.Split = min(prev.Down, core.DefaultDownMbps), false
		next.Source = "unknown-link"
		return &next
	}
	if age := time.Since(prev.Measured); !prev.Measured.IsZero() && (age < 0 || age >= core.LaunchLifetime) {
		return measure()
	}
	next.Source = "restart"
	next.Split = prev.Split && web
	return &next
}

func (p startupPaths) replanEngine(srv Server, cfgPath, network string) core.ReplanFunc {
	return func(ctx context.Context, prev *core.Launch, changed bool) (*core.Launch, error) {
		began := time.Now()
		next := p
		sched := srv.Schedule()
		limit := next.launchLimit(sched)
		if prev != nil && prev.RequestedDown != sched.RequestedStart(limit) {
			prev = nil
		}
		current := ""
		if limit > 0 {
			current = core.StartupNetworkKey(ctx)
		}
		next.launch = restartLaunch(prev, limit, changed, utils.InteractiveEnabled(), network, current, func() *core.Launch {
			candidate := next
			if !utils.InteractiveEnabled() {
				candidate.webTag = ""
			}
			return candidate.prepareLaunch(ctx, srv, current, limit)
		})
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if next.launch != nil {
			next.launch.Began = began
		}
		network = current
		return next.launch, saveStartupConfig(next, cfgPath, core.PreflightEngine, srv.IP, srv.IPv6)
	}
}
