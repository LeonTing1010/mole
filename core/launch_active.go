package core

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

func (s *Supervisor) launchPlan(setting utils.CeilingSetting) *Launch {
	p := s.launch.Load()
	if p == nil || !setting.Tune || p.Limit != setting.Down || p.link != s.linkGeneration.Load() || !s.adaptiveEnabled() {
		return nil
	}
	return p
}

func (p Launch) member() string {
	if !p.HY2 {
		return RealityLegTag
	}
	return NativeMember(p.Down, p.Split)
}

func (s *Supervisor) matchesLaunch(ctx context.Context, p Launch) bool {
	if !s.clash.selected(ctx, ProxySelectorTag, p.member()) || !s.clash.selected(ctx, Hy2ProbeSelectorTag, NativeMember(p.Down, p.Split)) {
		return false
	}
	if s.webTag == "" {
		return !p.Split
	}
	want := ProxySelectorTag
	if p.Split {
		want = s.webTag
	}
	return s.clash.selected(ctx, WebSelector, want)
}

// The keeper and HTTPS forwarders use the same selected HY2 session.
// Start both while it is connecting. We need both successes, and a failure
// must release the other request before we choose a different member.
func checkLaunchDelivery(parent context.Context, stop <-chan struct{}, keeper, exit func(context.Context) (time.Duration, error)) (time.Duration, error) {
	select {
	case <-stop:
		return 0, errObsoleteLegDecision
	case <-parent.Done():
		return 0, parent.Err()
	default:
	}
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	results := make(chan legMeasurement, 2)
	for _, check := range []func(context.Context) (time.Duration, error){keeper, exit} {
		go func() {
			delay, err := check(ctx)
			results <- legMeasurement{delay: delay, err: err}
		}()
	}
	var delay time.Duration
	for remaining := 2; remaining > 0; {
		select {
		case <-stop:
			cancel(errObsoleteLegDecision)
			stop = nil
		case r := <-results:
			remaining--
			delay = max(delay, r.delay)
			if r.err != nil {
				cancel(r.err)
			}
		}
	}
	return delay, context.Cause(ctx)
}

// Activate only after the real selectors AND the actual engine exit have
// answered. The disposable engine cannot donate its live sockets. Cold QUIC
// establishment belongs here, before the parent sees a ready state.
func (s *Supervisor) activateLaunch(ctx context.Context, plan *Launch, link uint64) error {
	if plan == nil {
		return nil
	}
	p := *plan
	p.link = link
	generation := s.probeGeneration.Load()
	current := func() bool {
		select {
		case <-s.stopCh:
			return false
		default:
		}
		return ctx.Err() == nil && link == s.linkGeneration.Load() && generation == s.probeGeneration.Load() &&
			s.adaptiveEnabled() && utils.ReadCeilingSetting() == (utils.CeilingSetting{Down: p.Limit, Tune: true}) &&
			p.RequestedDown == s.schedule.RequestedStart(p.Limit) &&
			(!p.Split || utils.InteractiveEnabled())
	}
	if !current() {
		return errObsoleteLegDecision
	}
	if !s.matchesLaunch(ctx, p) {
		return fmt.Errorf("initial engine selection differs from startup config")
	}
	check := func(hy2 bool) (time.Duration, error) {
		if !hy2 {
			return s.probeLeg(BrutalKeeperPort)
		}
		if !s.verifyLegEgress || s.legProbeFn != nil {
			return s.probeLeg(LegGatePort)
		}
		return checkLaunchDelivery(ctx, s.stopCh, func(ctx context.Context) (time.Duration, error) {
			return legProbeContext(ctx, LegGatePort, s.probeTimeMs)
		}, func(ctx context.Context) (time.Duration, error) {
			return legEgressProbeContext(ctx, LegGatePort, s.probeTimeMs)
		})
	}
	delay, err := check(p.HY2)
	if !current() {
		return errObsoleteLegDecision
	}
	// A failed web lane releases its reservation before a shared session is
	// opened. The replacement HY2 connection must itself pass the exit gate.
	if p.Split {
		webOK := false
		if err == nil {
			d, e := s.clash.TestDelay(s.webTag, s.probeURL, min(s.probeTimeMs, 2000))
			webOK = e == nil && d > 0 && d <= utils.DialSlowMs
		}
		if !webOK {
			if e := s.selectSharedProbe(ctx, p.Down, current); e != nil {
				return e
			}
			p.Split, p.Proof = false, utils.StartupProfile{}
			p.Source = "shared-recovery"
			delay, err = check(true)
		}
	}
	if err != nil {
		if !current() {
			return errObsoleteLegDecision
		}
		p.Proof = utils.StartupProfile{}
		if alt, e := check(!p.HY2); e == nil {
			p.HY2, p.Source, delay, err = !p.HY2, "failover", alt, nil
		} else {
			// Keep monitoring during a temporary outage but do not declare
			// readiness until the normal monitor confirms delivery.
			p.Source = "checking"
		}
	}
	// Only local selector changes and publication are serialized. Remote
	// delivery checks may take several seconds or outlive this generation.
	s.legDecisionMu.Lock()
	defer s.legDecisionMu.Unlock()
	if !current() {
		return errObsoleteLegDecision
	}
	if p.member() != plan.member() {
		if e := s.clash.confirmAutomaticProxy(ctx, p.member()); e != nil {
			return e
		}
	}
	if !s.matchesLaunch(ctx, p) {
		return fmt.Errorf("engine did not confirm startup route")
	}
	s.stateMu.Lock()
	if !current() {
		s.stateMu.Unlock()
		return errObsoleteLegDecision
	}
	p.emergency = p.HY2 && (!plan.HY2 || plan.emergency)
	s.fallbackMu.Lock()
	if p.HY2 {
		s.fallback.enter(time.Now())
		s.fallback.elected = !p.emergency
	} else {
		s.fallback.leave(time.Now())
	}
	s.fallbackMu.Unlock()
	s.state.PathRechecking = err != nil
	if err == nil {
		s.state.LastKeepaliveAt = time.Now()
		s.state.RecordKeepaliveSuccess(int(delay.Milliseconds()))
	}
	s.state.AdaptiveLeg = true
	s.state.BandwidthDownMbps = p.Down
	s.state.BandwidthProfile = "reality/tuned"
	if p.HY2 {
		s.state.BandwidthProfile = "adaptive-hy2/tuned"
		if p.emergency {
			s.state.BandwidthProfile = "fallback-hy2/tuned"
		}
	}
	s.state.StartupMember, s.state.StartupSource = p.member(), p.Source
	s.state.StartupElapsedMs = 0
	if err == nil && !p.Began.IsZero() {
		s.state.StartupElapsedMs = time.Since(p.Began).Milliseconds()
	}
	proof := p.Proof
	p.Proof = utils.StartupProfile{}
	s.launch.Store(&p)
	s.stateMu.Unlock()
	if proof.Key != "" && current() {
		if e := utils.WriteStartupProfile(proof); e != nil {
			log.Printf("startup: cannot save measured path: %v", e)
		}
	}
	log.Printf("startup: production=%s source=%s exit_verified=%t", p.member(), p.Source, err == nil)
	return nil
}

func (s *Supervisor) verifyLaunch(ctx context.Context, plan *Launch, link uint64) error {
	if err := s.waitClashReady(ctx, 4*time.Second); err != nil {
		return err
	}
	return s.activateLaunch(ctx, plan, link)
}

func (s *Supervisor) selectSharedProbe(ctx context.Context, down int, current func() bool) error {
	s.legDecisionMu.Lock()
	defer s.legDecisionMu.Unlock()
	if !current() {
		return errObsoleteLegDecision
	}
	if err := s.clash.setWeb(ctx, ProxySelectorTag); err != nil {
		return err
	}
	if !current() {
		return errObsoleteLegDecision
	}
	shared := NativeMember(down, false)
	if err := s.clash.selectProxy(ctx, Hy2ProbeSelectorTag, shared); err != nil {
		return err
	}
	if !s.clash.selected(ctx, Hy2ProbeSelectorTag, shared) {
		return fmt.Errorf("shared HY2 probe not confirmed")
	}
	return nil
}

// The launch budget survives an in-service failover. Copy the live
// route and its recovery status together without mutating the published plan.
func (s *Supervisor) restartChoice() *Launch {
	p := s.launch.Load()
	if p == nil || s.launchPlan(utils.ReadCeilingSetting()) != p {
		return p
	}
	next := *p
	s.fallbackMu.Lock()
	next.HY2 = s.fallback.on
	next.emergency = next.HY2 && !s.fallback.elected
	s.fallbackMu.Unlock()
	next.Split = next.Split && next.HY2 && !next.emergency
	return &next
}

// The old engine no longer owns its cache. Rebuild the defaults from the
// current operator settings, then validate the replacement before allowing
// workers to write selectors or report successful delivery.
func (s *Supervisor) restartEngine(ctx context.Context) error {
	if s.primaryExit.Is4() {
		s.primaryBegan = time.Now()
	}
	link := s.linkGeneration.Load()
	p := s.pending
	if p == nil {
		p = s.restartChoice()
	}
	if s.replan != nil {
		var err error
		p, err = s.replan(ctx, p, p != nil && p.link != link)
		// Keep an unverified choice private to this worker through local
		// check, start and gate failures. Replan still checks the network,
		// generation, current ceiling and expiry on every attempt.
		s.pending = nil
		if p != nil {
			next := *p
			next.link = link
			s.pending = &next
		}
		if err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if link != s.linkGeneration.Load() {
		return errObsoleteLegDecision
	}
	if err := startEngine(s.configPath, s.masque != nil); err != nil {
		return err
	}
	if err := s.verifyPaths(ctx, p, link); err != nil {
		_ = Stop()
		return err
	}
	if p == nil && !s.primaryExit.Is4() {
		s.launch.Store(nil)
		s.stateMu.Lock()
		s.state.StartupMember, s.state.StartupSource, s.state.StartupElapsedMs = "", "", 0
		s.stateMu.Unlock()
	}
	s.pending = nil
	return nil
}

// Only a live, independently selected web route needs a health check.
// It can retire once. Re-enabling it requires new startup evidence.
func (s *Supervisor) checkLaunchWeb(ctx context.Context) {
	if s.launch.Load() == nil || s.rebuilding.Load() || ctx.Err() != nil {
		return
	}
	setting := utils.ReadCeilingSetting()
	p := s.launchPlan(setting)
	if p == nil || !p.Split || !s.electedHy2() {
		return
	}
	generation := s.probeGeneration.Load()
	if utils.InteractiveEnabled() {
		if !s.adaptiveHealthy() {
			return
		}
		d, err := s.clash.TestDelay(s.webTag, s.probeURL, min(s.probeTimeMs, 2000))
		if err == nil && d > 0 && d <= utils.DialSlowMs {
			return
		}
	}
	if ctx.Err() != nil || generation != s.probeGeneration.Load() || !s.electedHy2() || s.launchPlan(utils.ReadCeilingSetting()) != p {
		return
	}
	shared := *p
	shared.Split = false
	if s.launch.CompareAndSwap(p, &shared) {
		log.Print("startup: retiring dedicated web session until the next qualified launch")
	}
}

// An expired choice is not permission to run the legacy background tuners.
// Its listeners were intentionally omitted from this engine.
func (s *Supervisor) startupPolicy(set utils.CeilingSetting) bool {
	return s.launch.Load() != nil && set.Tune && s.adaptiveEnabled()
}

func (s *Supervisor) needsPathRestart(last, now, gateway string) bool {
	if now != last {
		return true
	}
	p := s.launch.Load()
	generation := s.linkGeneration.Load()
	stale := (p != nil && p.link != generation) || (s.masque != nil && s.masqueLink.Load() != generation)
	return now != "" && gateway != "" && stale && !s.rebuilding.Load()
}
